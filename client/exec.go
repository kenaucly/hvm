package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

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
// upgrade: a malformed Exit or Error frame, or a frame the host never
// receives.
var ErrProtocol = errors.New("exec: protocol error")

// Exec runs req in the workspace name, feeding stdin (nil: none) to the
// command and its output to stdout and stderr, and returns the exit code. A
// non-101 answer is an *Error as for every other call. An Error frame is an
// *ExecError; a stream that ends without Exit or Error is ErrConnectionLost,
// or ctx.Err() when ctx is done, which closes the stream; a stream that breaks
// the protocol is ErrProtocol. Exec does not wait
// for a stdin read under way when it returns: the goroutine feeding stdin ends
// at its next write, which fails on the closed stream.
func (c *Client) Exec(ctx context.Context, name string, req wire.ExecRequest, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return 0, fmt.Errorf("exec: encode request: %w", err)
	}
	hreq, err := c.newRequest(ctx, http.MethodPost, workspacePath(name, "exec"), nil, bytes.NewReader(body), "application/json")
	if err != nil {
		return 0, err
	}
	hreq.Header.Set("Connection", "Upgrade")
	hreq.Header.Set("Upgrade", api.ExecUpgrade)
	resp, err := c.http.Do(hreq)
	if err != nil {
		return 0, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return 0, readError(resp)
		}
		return 0, fmt.Errorf("exec: unexpected status %d", resp.StatusCode)
	}
	// On a 101 the transport hands over the connection as the body; closing
	// it closes the connection, which never returns to the pool.
	stream, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		_ = resp.Body.Close()
		return 0, errors.New("exec: upgraded response body is not writable")
	}
	defer stream.Close()
	if up := resp.Header.Get("Upgrade"); up != api.ExecUpgrade {
		return 0, fmt.Errorf("exec: upgraded to %q, want %q", up, api.ExecUpgrade)
	}
	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stop()

	enc := wire.NewEncoder(stream)
	go sendStdin(enc, stdin)

	code, err := readSession(wire.NewDecoder(stream), stdout, stderr)
	if errors.Is(err, ErrConnectionLost) && ctx.Err() != nil {
		return 0, ctx.Err()
	}
	return code, err
}

// sendStdin copies stdin, unless nil, to enc as Stdin frames of at most
// wire.MaxPayload bytes, then sends StdinEOF. A read error other than io.EOF
// also ends the input with StdinEOF. A write error ends it silently: the
// session is over and Exec reports why.
func sendStdin(enc *wire.Encoder, stdin io.Reader) {
	if stdin != nil {
		buf := make([]byte, wire.MaxPayload)
		for {
			n, err := stdin.Read(buf)
			if n > 0 {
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
// payloads to stdout and stderr, until Exit, whose code it returns, or Error,
// returned as an *ExecError. A stream that ends otherwise is
// ErrConnectionLost, wrapped with the cause unless it ended at or inside a
// frame with EOF; a malformed Exit or Error frame or a frame of another type
// is ErrProtocol.
func readSession(dec *wire.Decoder, stdout, stderr io.Writer) (int, error) {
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
