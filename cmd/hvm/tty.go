package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"syscall"

	xterm "golang.org/x/term"

	"github.com/kenaucly/hvm/agent/wire"
)

// terminal is how exec reaches the controlling terminal; tests replace it.
type terminal interface {
	IsTerminal(fd int) bool
	MakeRaw(fd int) (restore func(), err error)
	Size(fd int) (wire.Size, error)
	Resizes(ctx context.Context) <-chan wire.Size // SIGWINCH, each delivering the new size
}

// term is the controlling terminal, reached through golang.org/x/term and
// SIGWINCH.
var term terminal = realTerminal{}

// realTerminal is the process's own terminal.
type realTerminal struct{}

// IsTerminal reports whether fd is a terminal.
func (realTerminal) IsTerminal(fd int) bool { return xterm.IsTerminal(fd) }

// MakeRaw puts fd in raw mode and returns the function that restores its
// previous state.
func (realTerminal) MakeRaw(fd int) (func(), error) {
	old, err := xterm.MakeRaw(fd)
	if err != nil {
		return nil, err
	}
	return func() { _ = xterm.Restore(fd, old) }, nil
}

// Size returns the rows and columns of the terminal fd.
func (realTerminal) Size(fd int) (wire.Size, error) {
	cols, rows, err := xterm.GetSize(fd)
	if err != nil {
		return wire.Size{}, err
	}
	return wire.Size{Rows: uint16(rows), Cols: uint16(cols)}, nil
}

// Resizes delivers the size of stdout after each SIGWINCH until ctx is done.
// A size not yet taken is replaced by a newer one, so the last always gets
// through and a slow reader never blocks the signal.
func (r realTerminal) Resizes(ctx context.Context) <-chan wire.Size {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGWINCH)
	out := make(chan wire.Size, 1)
	go func() {
		defer signal.Stop(sig)
		for {
			select {
			case <-ctx.Done():
				return
			case <-sig:
			}
			s, err := r.Size(int(os.Stdout.Fd()))
			if err != nil {
				continue
			}
			select {
			case <-out: // drop the stale size
			default:
			}
			out <- s
		}
	}()
	return out
}

// ttyReadWriter joins the terminal's input and output into the one
// io.ReadWriter ExecTTY takes.
type ttyReadWriter struct {
	io.Reader
	io.Writer
}
