// Package run is the single seam through which HVM executes host commands.
package run

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
)

// stderrTailBytes bounds how much of a failed command's stderr is kept for its error.
const stderrTailBytes = 4096

// waitDelay bounds how long Exec waits, after its context ends or the
// command exits, for a child that keeps the command's pipes open; see
// exec.Cmd.WaitDelay.
var waitDelay = 10 * time.Second

// Runner executes a host command.
type Runner interface {
	// Run executes name with args and waits for it to finish.
	Run(ctx context.Context, name string, args ...string) error
	// Output executes name with args and returns its stdout.
	Output(ctx context.Context, name string, args ...string) ([]byte, error)
}

// Exec runs commands on the host. Run sends the child's stdout to Stdout;
// nil discards it. Stderr, when set, receives a copy of the child's stderr.
// A failed command's error includes the last 4 KiB of stderr; one that failed
// because its context ended also wraps the context's error, so errors.Is
// reports context.Canceled or context.DeadlineExceeded. A command is given
// 10 s after its context ends to die, and 10 s after it exits for any child
// it left holding its stdout or stderr to let go; past that the pipes are
// closed, and a command that had otherwise succeeded fails with
// exec.ErrWaitDelay.
type Exec struct{ Stdout, Stderr io.Writer }

// Run executes name with args and waits for it to finish.
func (e Exec) Run(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = e.Stdout
	return e.wait(ctx, cmd, join(name, args))
}

// Output executes name with args and returns its stdout; Stdout is not used.
func (e Exec) Output(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	err := e.wait(ctx, cmd, join(name, args))
	return out.Bytes(), err
}

// wait runs cmd, copying its stderr to e.Stderr, and wraps a failure as
// "<call>: <err>: <stderr tail>", leaving the tail out when it is empty. When
// ctx has ended by then, the kill that exec.CommandContext reports as an
// *exec.ExitError is not the whole story: ctx's error is wrapped too, as
// "<call>: <ctx err>: <err>: <stderr tail>".
func (e Exec) wait(ctx context.Context, cmd *exec.Cmd, call string) error {
	cmd.WaitDelay = waitDelay
	tail := &tailBuffer{max: stderrTailBytes}
	cmd.Stderr = tail
	if e.Stderr != nil {
		cmd.Stderr = io.MultiWriter(e.Stderr, tail)
	}
	if err := cmd.Run(); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			err = fmt.Errorf("%w: %w", cerr, err)
		}
		if msg := strings.TrimSpace(string(tail.buf)); msg != "" {
			return fmt.Errorf("%s: %w: %s", call, err, msg)
		}
		return fmt.Errorf("%s: %w", call, err)
	}
	return nil
}

// tailBuffer keeps only the last max bytes written to it.
type tailBuffer struct {
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

// Fake records calls instead of executing them.
type Fake struct {
	Calls   []string          // each entry: name and args joined by single spaces
	Fail    map[string]error  // a call fails if its joined string has this key as a prefix
	Outputs map[string]string // Output returns the value whose key prefixes the joined call
}

// Run records the call and returns the error of the first matching Fail prefix.
func (f *Fake) Run(_ context.Context, name string, args ...string) error {
	call := join(name, args)
	f.Calls = append(f.Calls, call)
	err, _ := matchPrefix(f.Fail, call)
	return err
}

// Output records the call and returns the error of the first matching Fail
// prefix, else the value of the first matching Outputs prefix. No match
// returns empty output and a nil error.
func (f *Fake) Output(_ context.Context, name string, args ...string) ([]byte, error) {
	call := join(name, args)
	f.Calls = append(f.Calls, call)
	if err, ok := matchPrefix(f.Fail, call); ok {
		return nil, err
	}
	out, _ := matchPrefix(f.Outputs, call)
	return []byte(out), nil
}

// matchPrefix returns the value of the first key in m that prefixes call.
func matchPrefix[V any](m map[string]V, call string) (V, bool) {
	for prefix, v := range m {
		if strings.HasPrefix(call, prefix) {
			return v, true
		}
	}
	var zero V
	return zero, false
}

func join(name string, args []string) string {
	return strings.Join(append([]string{name}, args...), " ")
}
