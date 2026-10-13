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

// Process is a started command: its three pipes, its end, a way to signal
// its process group and, on a pty, a way to resize its terminal. A command
// on a pty has the pty slave as all three descriptors: all its output comes
// out of Stdout, which reads the pty master, Stderr is empty from the start,
// Close of Stdin does nothing since the master also carries the output, and
// Wait closes the master.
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
	// Signal delivers sig to the command's process group, on a pty the
	// group of the session leader, so that killing it ends the session
	// even when a job of an interactive shell holds the foreground.
	Signal(sig syscall.Signal) error
	// Resize sets the terminal size of a command on a pty, which also
	// sends it SIGWINCH; without a pty it does nothing and returns nil.
	Resize(rows, cols uint16) error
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
		input        = newStdinQueue(p.Stdin(), enc)
	)
	defer all.Wait()

	// The first frame after the command starts grants the stdin window. A
	// failed write is left to the input reader, which sees the same broken
	// connection and takes the disconnect path.
	_ = enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: wire.StdinWindow})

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
		readInput(dec, input, p)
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

	// No Credit may follow the Exit or Error frame that ends the session.
	input.stopCredits()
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

// readInput hands Stdin frames to in, ends it on StdinEOF and passes the
// size of each Resize to p, until the connection fails, a frame of another
// type arrives or the host sends more Stdin than in has granted, which it
// answers with an Error frame. It never waits on the command, so a command
// that does not read its input cannot hide a disconnect. A Resize whose
// payload does not decode, or that p cannot apply, is ignored.
func readInput(dec *wire.Decoder, in *stdinQueue, p Process) {
	for {
		f, err := dec.Read()
		if err != nil {
			return
		}
		switch f.Type {
		case wire.TypeStdin:
			if err := in.push(f.Payload); err != nil {
				in.stopCredits()
				_ = sendError(in.enc, err.Error())
				return
			}
		case wire.TypeStdinEOF:
			in.end()
		case wire.TypeResize:
			var size wire.Size
			if f.Unmarshal(&size) == nil {
				_ = p.Resize(size.Rows, size.Cols)
			}
		default:
			return
		}
	}
}

// errWindowExceeded ends a session whose host sent more Stdin than granted.
var errWindowExceeded = errors.New("stdin window exceeded")

// stdinQueue carries Stdin payloads from the frame reader to the command's
// stdin without ever blocking the reader. A credit window bounds it: the
// host may send wire.StdinWindow bytes up front, which pump grants, and
// write grants wire.CreditStep more each time that many bytes have reached
// the command, so the queue never holds more than the window.
type stdinQueue struct {
	stdin     io.WriteCloser
	enc       *wire.Encoder
	closeOnce sync.Once

	// sendMu serializes Credit writes with stopCredits; stopped is set
	// once the session's last frame is about to go out.
	sendMu  sync.Mutex
	stopped bool

	mu     sync.Mutex
	cond   *sync.Cond
	chunks [][]byte
	ended  bool // no more chunks: close stdin once the queue is drained
	// granted is the Stdin the host may send in all, received what it has
	// sent, written what has reached the command and lastGrant the value
	// of written when write last granted more.
	granted, received, written, lastGrant int
}

// newStdinQueue returns a queue feeding stdin that sends its further
// grants as Credit frames on enc; it starts with wire.StdinWindow granted.
func newStdinQueue(stdin io.WriteCloser, enc *wire.Encoder) *stdinQueue {
	q := &stdinQueue{stdin: stdin, enc: enc, granted: wire.StdinWindow}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// push queues b for stdin unless the input has already ended. It returns
// errWindowExceeded, queueing nothing, when b would take the Stdin received
// past what has been granted.
func (q *stdinQueue) push(b []byte) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.received+len(b) > q.granted {
		return errWindowExceeded
	}
	q.received += len(b)
	if !q.ended {
		q.chunks = append(q.chunks, b)
		q.cond.Signal()
	}
	return nil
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
// input still runs to its end. Each time wire.CreditStep more bytes have
// reached the command it sends a Credit for them, unless the input has
// ended and the host will send no more.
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
		n, _ := q.stdin.Write(b)
		q.credit(n)
	}
}

// credit counts n bytes as written and sends a Credit for each
// wire.CreditStep written since the last grant, raising granted before the
// frame goes out so the host can never use a grant the queue has not made.
// It sends nothing once stopCredits has been called.
func (q *stdinQueue) credit(n int) {
	q.mu.Lock()
	q.written += n
	grants := 0
	for !q.ended && q.written-q.lastGrant >= wire.CreditStep {
		q.lastGrant += wire.CreditStep
		q.granted += wire.CreditStep
		grants++
	}
	q.mu.Unlock()
	if grants == 0 {
		return
	}
	q.sendMu.Lock()
	defer q.sendMu.Unlock()
	for range grants {
		if q.stopped {
			return
		}
		_ = q.enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: wire.CreditStep})
	}
}

// stopCredits keeps credit from sending any further Credit frame. It
// returns once a Credit write in progress has finished, so a frame written
// after it, such as Exit or Error, is the last one on the connection.
func (q *stdinQueue) stopCredits() {
	q.sendMu.Lock()
	q.stopped = true
	q.sendMu.Unlock()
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
