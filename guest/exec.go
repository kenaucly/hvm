package guest

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/kenaucly/hvm/agent/wire"
)

// ExecError is the agent's Error answer to an Exec, as in
// `unknown user "x"`.
type ExecError struct{ Message string }

// Error returns the agent's message.
func (e *ExecError) Error() string { return e.Message }

// errLost is the error of an exec stream that ends without Exit or Error.
var errLost = errors.New("exec: connection to guest lost")

// Exec runs req in the guest and waits for it, for hvmd's own sessions such
// as hooks: Dial and Hello on wire.Port, the Exec frame, a StdinEOF at once,
// then frames until Exit, whose code it returns, or Error, returned as an
// *ExecError. Stdout and Stderr payloads go to stdout and stderr, Credit is
// ignored, any other frame is "exec: unexpected frame <type>" and a stream
// that ends without Exit or Error is "exec: connection to guest lost". A
// failed write to stdout or stderr ends the call with that error. Dial and
// Hello errors are returned as they are. When ctx ends before Exit or Error
// is read, the connection is closed, which the agent takes as a disconnect
// and terminates the command on, and the return is ctx.Err().
func Exec(ctx context.Context, socketPath string, uid int, req wire.ExecRequest, stdout, stderr io.Writer) (int, error) {
	conn, err := Dial(ctx, socketPath, uid, wire.Port)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	if _, err := Hello(ctx, conn); err != nil {
		return 0, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	enc := wire.NewEncoder(conn)
	if err := enc.WriteJSON(wire.TypeExec, req); err != nil {
		return 0, execFailed(ctx, err)
	}
	if err := enc.Write(wire.Frame{Type: wire.TypeStdinEOF}); err != nil {
		return 0, execFailed(ctx, err)
	}
	dec := wire.NewDecoder(conn)
	for {
		f, err := dec.Read()
		if err != nil {
			return 0, execFailed(ctx, err)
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
		case wire.TypeExit:
			var e wire.Exit
			if err := f.Unmarshal(&e); err != nil {
				return 0, fmt.Errorf("exec: malformed exit frame: %w", err)
			}
			return e.Code, nil
		case wire.TypeError:
			var e wire.Error
			if err := f.Unmarshal(&e); err != nil {
				return 0, fmt.Errorf("exec: malformed error frame: %w", err)
			}
			return 0, &ExecError{Message: e.Message}
		default:
			return 0, fmt.Errorf("exec: unexpected frame %s", f.Type)
		}
	}
}

// execFailed is the error for a failure to send the request or read a frame:
// ctx's error once ctx is done, since its AfterFunc closed the connection,
// else errLost, wrapped with the cause unless the stream ended with EOF.
func execFailed(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return errLost
	}
	return fmt.Errorf("%w: %v", errLost, err)
}
