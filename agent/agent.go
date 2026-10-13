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
	// Stdout and Stderr have both ended.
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
		code         int
		waitErr      error
	)
	defer all.Wait()

	outputs.Add(2)
	all.Add(4)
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
	// The waiter calls Wait only after both outputs ended: an os/exec
	// command closes its pipes in Wait, which would cut the readers short.
	go func() {
		defer all.Done()
		outputs.Wait()
		code, waitErr = p.Wait()
		close(exited)
	}()
	go func() {
		defer all.Done()
		readInput(dec, p.Stdin())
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
		terminate(p, exited)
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

// readInput feeds Stdin frames to stdin and closes it on StdinEOF, until the
// connection fails or a frame of another type arrives. Write errors are
// ignored: a command that stopped reading its input still runs to its end.
func readInput(dec *wire.Decoder, stdin io.WriteCloser) {
	closed := false
	for {
		f, err := dec.Read()
		if err != nil {
			return
		}
		switch f.Type {
		case wire.TypeStdin:
			if !closed {
				_, _ = stdin.Write(f.Payload)
			}
		case wire.TypeStdinEOF:
			if !closed {
				_ = stdin.Close()
				closed = true
			}
		default:
			return
		}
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
// has not exited by then, and returns once p has exited.
func terminate(p Process, exited <-chan struct{}) {
	_ = p.Signal(syscall.SIGTERM)
	timer := time.NewTimer(killDelay)
	defer timer.Stop()
	select {
	case <-exited:
		return
	case <-timer.C:
	}
	_ = p.Signal(syscall.SIGKILL)
	<-exited
}
