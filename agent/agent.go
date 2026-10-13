// Package agent is the guest agent's session logic: one connection, one
// command. Serve greets the host with Hello, takes one ExecRequest, starts it
// through a Runner and pumps stdin, stdout and stderr as frames until the
// command exits, then sends Exit. cmd/hvm-agent supplies the vsock listener
// and the real Runner; tests drive Serve with a fake one over net.Pipe.
package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
)

var (
	// requestTimeout bounds the wait for the ExecRequest after Hello.
	requestTimeout = 10 * time.Second
	// killDelay is the time between SIGTERM and SIGKILL after a disconnect.
	killDelay = 5 * time.Second
)

// errDisconnected ends a session whose peer went away while the command ran.
var errDisconnected = errors.New("peer closed before the command exited")

// Process is a started command: its three pipes, its end, and a way to
// signal its process group.
type Process interface {
	// Stdin is the command's standard input.
	Stdin() io.WriteCloser
	// Stdout is the command's standard output.
	Stdout() io.Reader
	// Stderr is the command's standard error.
	Stderr() io.Reader
	// Wait returns the exit code, or 128+signal when a signal killed the
	// command; err only when waiting itself failed. Serve calls it once
	// Stdout and Stderr have both ended. On the disconnect path Serve calls
	// Wait while Stdout and Stderr may still be open, once the command group
	// has been killed; Wait must then close the pipes it gave out, as os/exec
	// does, so a descendant that kept them cannot hold the session.
	Wait() (code int, err error)
	// Signal delivers sig to the command's process group.
	Signal(sig syscall.Signal) error
}

// Runner starts the command of an ExecRequest whose shape Serve has already
// checked (argv non-empty, Dir absolute or empty). An error means the command
// did not start (unknown user, missing dir, not executable) and becomes an
// Error frame.
type Runner interface {
	Start(ctx context.Context, req wire.ExecRequest) (Process, error)
}

// Serve runs one session on conn: Hello carrying version, one ExecRequest
// within requestTimeout, the pump, then Exit. It always closes conn, and ctx
// ending closes it early. It returns nil after a normal Exit, after a probe
// (the peer closed without a request) and after a request it answered with
// an Error frame; otherwise it returns why the session ended early.
func Serve(ctx context.Context, conn io.ReadWriteCloser, r Runner, version string) error {
	var closeOnce sync.Once
	closeConn := func() { closeOnce.Do(func() { conn.Close() }) }
	defer closeConn()
	stop := context.AfterFunc(ctx, closeConn)
	defer stop()

	enc, dec := wire.NewEncoder(conn), wire.NewDecoder(conn)
	if err := enc.WriteJSON(wire.TypeHello, wire.Hello{Protocol: wire.Protocol, Version: version}); err != nil {
		return fmt.Errorf("write hello: %w", err)
	}

	req, err := readRequest(ctx, enc, dec, closeConn)
	if err != nil || req == nil {
		return err
	}

	if msg := checkRequest(*req); msg != "" {
		return sendError(enc, msg)
	}
	p, err := r.Start(ctx, *req)
	if err != nil {
		return sendError(enc, err.Error())
	}
	return pump(enc, dec, p, closeConn)
}

// readRequest reads the first frame within requestTimeout and decodes it as
// an ExecRequest. A nil request with a nil error is a probe. A first frame
// that is not a valid Exec is answered with an Error frame and returned as an
// error.
func readRequest(ctx context.Context, enc *wire.Encoder, dec *wire.Decoder, closeConn func()) (*wire.ExecRequest, error) {
	var timedOut atomic.Bool
	timer := time.AfterFunc(requestTimeout, func() {
		timedOut.Store(true)
		closeConn()
	})
	f, err := dec.Read()
	timer.Stop()
	switch {
	case timedOut.Load():
		return nil, fmt.Errorf("no exec request within %s", requestTimeout)
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case errors.Is(err, io.EOF):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("read request: %w", err)
	}

	if f.Type != wire.TypeExec {
		msg := fmt.Sprintf("expected exec, got %s", f.Type)
		_ = sendError(enc, msg)
		return nil, errors.New(msg)
	}
	var req wire.ExecRequest
	if err := f.Unmarshal(&req); err != nil {
		_ = sendError(enc, "bad exec request: "+err.Error())
		return nil, fmt.Errorf("bad exec request: %w", err)
	}
	return &req, nil
}

// checkRequest returns why req cannot be run, or "" when its shape is fine.
func checkRequest(req wire.ExecRequest) string {
	if len(req.Argv) == 0 {
		return "argv must not be empty"
	}
	if req.Dir != "" && !filepath.IsAbs(req.Dir) {
		return fmt.Sprintf("dir must be absolute: %q", req.Dir)
	}
	return ""
}

// sendError writes an Error frame; the caller closes the connection.
func sendError(enc *wire.Encoder, msg string) error {
	if err := enc.WriteJSON(wire.TypeError, wire.Error{Message: msg}); err != nil {
		return fmt.Errorf("write error frame: %w", err)
	}
	return nil
}

// pump streams the running process p over the connection until it exits,
// then sends Exit. A disconnect terminates p and returns errDisconnected.
// Every goroutine it starts has ended when it returns.
func pump(enc *wire.Encoder, dec *wire.Decoder, p Process, closeConn func()) error {
	var (
		all, outputs sync.WaitGroup
		exited       = make(chan struct{}) // closed once Wait has returned
		disconnected = make(chan struct{}) // closed when the peer went away first
		outputsDone  = make(chan struct{}) // closed once both outputs ended
		reap         = make(chan struct{}) // closed by terminate to call Wait before the outputs end
		code         int
		waitErr      error
		input        = newStdinQueue(p.Stdin())
	)
	defer all.Wait()

	outputs.Add(2)
	all.Add(6)
	go func() {
		defer all.Done()
		defer outputs.Done()
		copyOutput(enc, wire.TypeStdout, p.Stdout())
	}()
	go func() {
		defer all.Done()
		defer outputs.Done()
		copyOutput(enc, wire.TypeStderr, p.Stderr())
	}()
	go func() {
		defer all.Done()
		outputs.Wait()
		close(outputsDone)
	}()
	// The waiter calls Wait once both outputs ended: an os/exec command
	// closes its pipes in Wait, which would cut the readers short. Only
	// after a disconnect, when terminate has killed the group and the
	// outputs still have not ended, does reap make it call Wait early: a
	// descendant that left the group may hold the pipes forever, and Wait
	// closing them is what ends the readers then.
	go func() {
		defer all.Done()
		select {
		case <-outputsDone:
		case <-reap:
		}
		code, waitErr = p.Wait()
		close(exited)
	}()
	go func() {
		defer all.Done()
		input.write()
	}()
	go func() {
		defer all.Done()
		readInput(dec, input)
		// The reader only returns once the connection failed or carried a
		// frame that has no place here: drop what stdin has not taken yet
		// and close it, which also ends a write blocked on a command that
		// does not read.
		input.abort()
		select {
		case <-exited:
		default:
			close(disconnected)
		}
	}()

	select {
	case <-exited:
	case <-disconnected:
		// Close first: after an unexpected frame the peer may still be
		// connected but not reading, and blocked output writes would keep
		// Wait from ever being called.
		closeConn()
		terminate(p, exited, reap)
		return errDisconnected
	}

	if waitErr != nil {
		_ = sendError(enc, waitErr.Error())
		closeConn()
		return fmt.Errorf("wait: %w", waitErr)
	}
	err := enc.WriteJSON(wire.TypeExit, wire.Exit{Code: code})
	closeConn()
	if err != nil {
		return fmt.Errorf("write exit: %w", err)
	}
	return nil
}

// readInput hands Stdin frames to in and ends it on StdinEOF, until the
// connection fails or a frame of another type arrives. It never waits on
// the command, so a command that does not read its input cannot hide a
// disconnect.
func readInput(dec *wire.Decoder, in *stdinQueue) {
	for {
		f, err := dec.Read()
		if err != nil {
			return
		}
		switch f.Type {
		case wire.TypeStdin:
			in.push(f.Payload)
		case wire.TypeStdinEOF:
			in.end()
		default:
			return
		}
	}
}

// stdinQueue carries Stdin payloads from the frame reader to the command's
// stdin without ever blocking the reader. It is unbounded: its only writer
// is hvmd relaying the workspace owner's own bytes into the owner's own VM.
type stdinQueue struct {
	stdin     io.WriteCloser
	closeOnce sync.Once

	mu     sync.Mutex
	cond   *sync.Cond
	chunks [][]byte
	ended  bool // no more chunks: close stdin once the queue is drained
}

func newStdinQueue(stdin io.WriteCloser) *stdinQueue {
	q := &stdinQueue{stdin: stdin}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// push queues b for stdin unless the input has already ended.
func (q *stdinQueue) push(b []byte) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.ended {
		q.chunks = append(q.chunks, b)
		q.cond.Signal()
	}
}

// end marks the end of the input: stdin is closed after the queued chunks.
func (q *stdinQueue) end() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.ended = true
	q.cond.Signal()
}

// abort drops the queued chunks and closes stdin now, which makes a pending
// write return.
func (q *stdinQueue) abort() {
	q.mu.Lock()
	q.chunks, q.ended = nil, true
	q.cond.Signal()
	q.mu.Unlock()
	q.close()
}

// close closes stdin once.
func (q *stdinQueue) close() {
	q.closeOnce.Do(func() { _ = q.stdin.Close() })
}

// write feeds the queued chunks to stdin in order and closes it when the
// input ends. Write errors are ignored: a command that stopped reading its
// input still runs to its end.
func (q *stdinQueue) write() {
	for {
		q.mu.Lock()
		for len(q.chunks) == 0 && !q.ended {
			q.cond.Wait()
		}
		if len(q.chunks) == 0 {
			q.mu.Unlock()
			q.close()
			return
		}
		b := q.chunks[0]
		q.chunks[0] = nil
		q.chunks = q.chunks[1:]
		q.mu.Unlock()
		_, _ = q.stdin.Write(b)
	}
}

// copyOutput sends what r yields as frames of type t, each at most
// wire.MaxPayload long. Once the connection fails it keeps draining r so the
// command never blocks on a full pipe.
func copyOutput(enc *wire.Encoder, t wire.Type, r io.Reader) {
	buf := make([]byte, wire.MaxPayload)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if werr := enc.Write(wire.Frame{Type: t, Payload: buf[:n]}); werr != nil {
				_, _ = io.Copy(io.Discard, r)
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// terminate sends SIGTERM to p's process group, SIGKILL killDelay later if p
// has not exited by then, closes reap another killDelay after that if p has
// still not exited, and returns once p has exited.
func terminate(p Process, exited <-chan struct{}, reap chan<- struct{}) {
	_ = p.Signal(syscall.SIGTERM)
	timer := time.NewTimer(killDelay)
	defer timer.Stop()
	select {
	case <-exited:
		return
	case <-timer.C:
	}
	_ = p.Signal(syscall.SIGKILL)
	timer.Reset(killDelay)
	select {
	case <-exited:
		return
	case <-timer.C:
	}
	close(reap)
	<-exited
}
