// Package run is the single seam through which HVM executes host commands.
package run

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

// stderrTailBytes bounds how much of a failed command's stderr is kept for its error.
const stderrTailBytes = 4096

// Runner executes a host command.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) error
}

// Exec runs commands on the host. Stdout receives the child's stdout; nil
// discards it. A failed command's error includes the last 4 KiB of stderr.
type Exec struct{ Stdout io.Writer }

// Run executes name with args and waits for it to finish.
func (e Exec) Run(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = e.Stdout
	stderr := &tailBuffer{max: stderrTailBytes}
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w: %s", join(name, args), err, strings.TrimSpace(string(stderr.buf)))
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
	Calls []string         // each entry: name and args joined by single spaces
	Fail  map[string]error // a call fails if its joined string has this key as a prefix
}

// Run records the call and returns the error of the first matching Fail prefix.
func (f *Fake) Run(_ context.Context, name string, args ...string) error {
	call := join(name, args)
	f.Calls = append(f.Calls, call)
	for prefix, err := range f.Fail {
		if strings.HasPrefix(call, prefix) {
			return err
		}
	}
	return nil
}

func join(name string, args []string) string {
	return strings.Join(append([]string{name}, args...), " ")
}
