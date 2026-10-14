package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
)

// ExecError is the agent's refusal to run the command (an Error frame):
// unknown user, missing directory, command not found.
type ExecError struct {
	Message string // the message of the agent's wire.Error
}

// Error returns the agent's message.
func (e *ExecError) Error() string {
	return e.Message
}

// ErrConnectionLost reports a stream that ended with neither Exit nor Error.
var ErrConnectionLost = errors.New("connection to guest lost")

// ErrProtocol reports a stream that broke the wire protocol after the
// upgrade: a malformed Exit, Error or Credit frame, or a frame the host never
// receives.
var ErrProtocol = errors.New("exec: protocol error")

// Exec runs req in the workspace name, feeding stdin (nil: none) to the
// command and its output to stdout and stderr, and returns the exit code. A
// non-101 answer is an *Error as for every other call. An Error frame is an
// *ExecError; a stream that ends without Exit or Error is ErrConnectionLost,
// or ctx.Err() when ctx is done, which closes the stream; a stream that breaks
// the protocol is ErrProtocol. Stdin is sent only as far as the agent's
// Credit frames allow. Exec does not wait for a stdin read under way when it
// returns: the goroutine feeding stdin ends at its next write, which fails on
// the closed stream.
func (c *Client) Exec(ctx context.Context, name string, req wire.ExecRequest, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	stream, err := c.execUpgrade(ctx, name, req)
	if err != nil {
		return 0, err
	}
	return runSession(ctx, stream, stdin, stdout, stderr, nil)
}

// ExecTTY runs req on a pseudo-terminal in the workspace name: it sets
// req.Pty, feeds what it reads from tty to the command, writes the command's
// output to tty, and sends a Resize frame for each size received from resize
// (nil: none) until the session ends. Errors, ctx and stdin reads are as for
// Exec.
func (c *Client) ExecTTY(ctx context.Context, name string, req wire.ExecRequest, tty io.ReadWriter, resize <-chan wire.Size) (int, error) {
	req.Pty = true
	stream, err := c.execUpgrade(ctx, name, req)
	if err != nil {
		return 0, err
	}
	return runSession(ctx, stream, tty, tty, tty, resize)
}

// execUpgrade posts req to the exec endpoint of the workspace name and
// returns the upgraded stream, as upgrade does.
func (c *Client) execUpgrade(ctx context.Context, name string, req wire.ExecRequest) (io.ReadWriteCloser, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("exec: encode request: %w", err)
	}
	return c.upgrade(ctx, workspacePath(name, "exec"), api.ExecUpgrade, body)
}

// upgrade posts the JSON body to path with "Upgrade: token" and returns the
// upgraded connection. A non-101 answer is an *Error, or an error naming the
// status when it is a 2xx; a 101 to another token is an error too. Its error
// texts start with the last element of path, the action.
func (c *Client) upgrade(ctx context.Context, path, token string, body []byte) (io.ReadWriteCloser, error) {
	action := path[strings.LastIndexByte(path, '/')+1:]
	hreq, err := c.newRequest(ctx, http.MethodPost, path, nil, bytes.NewReader(body), "application/json")
	if err != nil {
		return nil, err
	}
	hreq.Header.Set("Connection", "Upgrade")
	hreq.Header.Set("Upgrade", token)
	resp, err := c.http.Do(hreq)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return nil, readError(resp)
		}
		return nil, fmt.Errorf("%s: unexpected status %d", action, resp.StatusCode)
	}
	// On a 101 the transport hands over the connection as the body; closing
	// it closes the connection, which never returns to the pool.
	stream, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("%s: upgraded response body is not writable", action)
	}
	if up := resp.Header.Get("Upgrade"); up != token {
		_ = stream.Close()
		return nil, fmt.Errorf("%s: upgraded to %q, want %q", action, up, token)
	}
	return stream, nil
}

// runSession runs an exec session on stream, which it closes on return, as
// does ctx being done. It feeds stdin within the agent's credit, sends a
// Resize frame for each size from resize (nil: none), and reads the guest's
// frames until Exit or Error as readSession does. A size already waiting on
// resize is sent before any stdin. A stream lost once ctx is done is
// ctx.Err().
func runSession(ctx context.Context, stream io.ReadWriteCloser, stdin io.Reader, stdout, stderr io.Writer, resize <-chan wire.Size) (int, error) {
	defer stream.Close()
	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stop()

	enc := wire.NewEncoder(stream)
	win := newWindow()
	defer win.close()
	done := make(chan struct{})
	defer close(done)
	if resize != nil {
		select {
		case s, ok := <-resize:
			if ok {
				_ = enc.WriteJSON(wire.TypeResize, s)
				go sendResizes(enc, resize, done)
			}
		default:
			go sendResizes(enc, resize, done)
		}
	}
	go sendStdin(enc, stdin, win)

	code, err := readSession(wire.NewDecoder(stream), stdout, stderr, win)
	if errors.Is(err, ErrConnectionLost) && ctx.Err() != nil {
		return 0, ctx.Err()
	}
	return code, err
}

// sendResizes sends each size from resize to enc as a Resize frame until done
// is closed, resize is closed or a write fails.
func sendResizes(enc *wire.Encoder, resize <-chan wire.Size, done <-chan struct{}) {
	for {
		select {
		case <-done:
			return
		case s, ok := <-resize:
			if !ok {
				return
			}
			if err := enc.WriteJSON(wire.TypeResize, s); err != nil {
				return
			}
		}
	}
}

// window is the count of Stdin bytes the agent has granted and the host not
// yet sent. Credit frames add to it, the stdin sender spends it, and the end
// of the session closes it, which releases a sender waiting for credit.
type window struct {
	mu     sync.Mutex
	cond   *sync.Cond
	n      int
	closed bool
}

// newWindow returns an open window holding no credit.
func newWindow() *window {
	w := &window{}
	w.cond = sync.NewCond(&w.mu)
	return w
}

// grant adds n bytes of credit and reports whether it did. It refuses a
// negative n and one that would take the credit held past wire.StdinWindow,
// which the agent never grants, since it only gives back what was consumed.
func (w *window) grant(n int) bool {
	w.mu.Lock()
	if n < 0 || n > wire.StdinWindow-w.n {
		w.mu.Unlock()
		return false
	}
	w.n += n
	w.mu.Unlock()
	w.cond.Broadcast()
	return true
}

// wait blocks until the window holds credit or is closed, and returns the
// credit, at most max, or false once the window is closed.
func (w *window) wait(max int) (int, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for w.n == 0 && !w.closed {
		w.cond.Wait()
	}
	if w.closed {
		return 0, false
	}
	return min(w.n, max), true
}

// spend takes n bytes of credit, which a wait has shown to be there.
func (w *window) spend(n int) {
	w.mu.Lock()
	w.n -= n
	w.mu.Unlock()
}

// close ends the window: every wait returns false from now on.
func (w *window) close() {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	w.cond.Broadcast()
}

// sendStdin copies stdin, unless nil, to enc as Stdin frames, each at most
// wire.MaxPayload bytes and within the credit win holds, then sends
// StdinEOF. It waits for credit before each read, so a reader is not read
// further than the agent accepts. A read error other than io.EOF also ends
// the input with StdinEOF. A write error or the window closing ends it
// silently: the session is over and Exec reports why.
func sendStdin(enc *wire.Encoder, stdin io.Reader, win *window) {
	if stdin != nil {
		buf := make([]byte, wire.MaxPayload)
		for {
			k, ok := win.wait(len(buf))
			if !ok {
				return
			}
			n, err := stdin.Read(buf[:k])
			if n > 0 {
				win.spend(n)
				if werr := enc.Write(wire.Frame{Type: wire.TypeStdin, Payload: buf[:n]}); werr != nil {
					return
				}
			}
			if err != nil {
				break
			}
		}
	}
	_ = enc.Write(wire.Frame{Type: wire.TypeStdinEOF})
}

// readSession decodes the guest's frames from dec, writing Stdout and Stderr
// payloads to stdout and stderr and adding each Credit to win, until Exit,
// whose code it returns, or Error, returned as an *ExecError. A Credit within
// the window is never an error, even with stdin nil or at its end. A stream that
// ends otherwise is ErrConnectionLost, wrapped with the cause unless it ended
// at or inside a frame with EOF; a malformed Exit, Error or Credit frame, a
// negative Credit, a Credit that takes the window past wire.StdinWindow or a
// frame of another type is ErrProtocol.
func readSession(dec *wire.Decoder, stdout, stderr io.Writer, win *window) (int, error) {
	for {
		f, err := dec.Read()
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return 0, ErrConnectionLost
			}
			return 0, fmt.Errorf("%w: %v", ErrConnectionLost, err)
		}
		switch f.Type {
		case wire.TypeStdout:
			if _, err := stdout.Write(f.Payload); err != nil {
				return 0, fmt.Errorf("exec: write stdout: %w", err)
			}
		case wire.TypeStderr:
			if _, err := stderr.Write(f.Payload); err != nil {
				return 0, fmt.Errorf("exec: write stderr: %w", err)
			}
		case wire.TypeCredit:
			var cr wire.Credit
			if err := f.Unmarshal(&cr); err != nil {
				return 0, fmt.Errorf("%w: malformed credit frame: %w", ErrProtocol, err)
			}
			if cr.Bytes < 0 {
				return 0, fmt.Errorf("%w: malformed credit frame: negative credit %d", ErrProtocol, cr.Bytes)
			}
			if !win.grant(cr.Bytes) {
				return 0, fmt.Errorf("%w: malformed credit frame: credit %d over window", ErrProtocol, cr.Bytes)
			}
		case wire.TypeExit:
			var e wire.Exit
			if err := f.Unmarshal(&e); err != nil {
				return 0, fmt.Errorf("%w: malformed exit frame: %w", ErrProtocol, err)
			}
			return e.Code, nil
		case wire.TypeError:
			var e wire.Error
			if err := f.Unmarshal(&e); err != nil {
				return 0, fmt.Errorf("%w: malformed error frame: %w", ErrProtocol, err)
			}
			return 0, &ExecError{Message: e.Message}
		default:
			return 0, fmt.Errorf("%w: unexpected frame %s", ErrProtocol, f.Type)
		}
	}
}
