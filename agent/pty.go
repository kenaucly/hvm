package agent

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// Default terminal size when the request leaves either dimension zero.
const (
	defaultRows = 24
	defaultCols = 80
)

// openPty opens a new pty pair: the master, and the slave owned by uid and
// gid with mode 0620 so the command's user can use its terminal. Both are
// close-on-exec and neither becomes the agent's controlling terminal.
func openPty(uid, gid int) (master, slave *os.File, err error) {
	master, err = os.OpenFile("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open pty: %w", err)
	}
	var n uint32
	err = control(master, func(fd int) error {
		if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
			return fmt.Errorf("unlock pty: %w", err)
		}
		var err error
		if n, err = unix.IoctlGetUint32(fd, unix.TIOCGPTN); err != nil {
			return fmt.Errorf("pty number: %w", err)
		}
		return nil
	})
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	name := fmt.Sprintf("/dev/pts/%d", n)
	slave, err = os.OpenFile(name, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		master.Close()
		return nil, nil, fmt.Errorf("open pty: %w", err)
	}
	if err := slave.Chown(uid, gid); err != nil {
		master.Close()
		slave.Close()
		return nil, nil, fmt.Errorf("pty %s: %w", name, err)
	}
	if err := slave.Chmod(0o620); err != nil {
		master.Close()
		slave.Close()
		return nil, nil, fmt.Errorf("pty %s: %w", name, err)
	}
	return master, slave, nil
}

// control runs fn with f's descriptor without taking it out of the
// runtime poller, as f.Fd would, and returns fn's error or the one of
// reaching the descriptor.
func control(f *os.File, fn func(fd int) error) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var fnErr error
	if err := rc.Control(func(fd uintptr) { fnErr = fn(int(fd)) }); err != nil {
		return err
	}
	return fnErr
}

// setSize sets the terminal size of the pty whose master is f.
func setSize(f *os.File, rows, cols uint16) error {
	return control(f, func(fd int) error {
		return unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: cols})
	})
}

// startPty starts cmd, whose credential and environment are already set,
// as a session leader with a new pty sized rows by cols (24 by 80 when
// either is zero) as its controlling terminal and its three descriptors.
// The slave is owned by uid and gid; the agent keeps only the master.
func startPty(cmd *exec.Cmd, uid, gid int, rows, cols uint16) (*ptyProcess, error) {
	master, slave, err := openPty(uid, gid)
	if err != nil {
		return nil, err
	}
	defer slave.Close()
	if rows == 0 || cols == 0 {
		rows, cols = defaultRows, defaultCols
	}
	if err := setSize(master, rows, cols); err != nil {
		master.Close()
		return nil, fmt.Errorf("pty size: %w", err)
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr.Setsid = true
	cmd.SysProcAttr.Setctty = true
	cmd.SysProcAttr.Ctty = 0
	if err := cmd.Start(); err != nil {
		master.Close()
		return nil, err
	}
	return &ptyProcess{cmd: cmd, master: master}, nil
}

// ptyProcess is a command started by ExecRunner on a pty.
type ptyProcess struct {
	cmd    *exec.Cmd
	master *os.File
}

// Stdin writes to the master; its Close does nothing, since the master
// also carries the output and Wait closes it.
func (p *ptyProcess) Stdin() io.WriteCloser { return ptyInput{p.master} }

// Stdout reads the master, ending with io.EOF once the slave is closed.
func (p *ptyProcess) Stdout() io.Reader { return ptyOutput{p.master} }

// Stderr is empty: the command's standard error is the pty too.
func (p *ptyProcess) Stderr() io.Reader { return strings.NewReader("") }

// Resize sets the terminal size, which sends the foreground group SIGWINCH.
func (p *ptyProcess) Resize(rows, cols uint16) error {
	return setSize(p.master, rows, cols)
}

// Wait waits for the command, then closes the master, which ends a read of
// it that a descendant holding the slave would otherwise keep open.
func (p *ptyProcess) Wait() (int, error) {
	err := p.cmd.Wait()
	p.master.Close()
	return exitCode(err)
}

// Signal sends sig to the terminal's foreground process group, which is
// what a key such as Ctrl-C reaches, or to the command's own group when
// the terminal has none; a group that is already gone is not an error.
func (p *ptyProcess) Signal(sig syscall.Signal) error {
	pgrp := p.cmd.Process.Pid
	_ = control(p.master, func(fd int) error {
		g, err := unix.IoctlGetUint32(fd, unix.TIOCGPGRP)
		// A terminal whose session leader is gone reports no group, and
		// signalling group 0 would reach the agent itself.
		if err == nil && int32(g) > 0 {
			pgrp = int(int32(g))
		}
		return err
	})
	err := syscall.Kill(-pgrp, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

// ptyInput is the master as the command's input, with a Close that does
// nothing.
type ptyInput struct{ f *os.File }

func (w ptyInput) Write(b []byte) (int, error) { return w.f.Write(b) }
func (w ptyInput) Close() error                { return nil }

// ptyOutput is the master as the command's output. Linux fails a read of
// the master with EIO once every descriptor of the slave is closed, which
// is the end of the output, so it reads as io.EOF.
type ptyOutput struct{ f *os.File }

func (r ptyOutput) Read(b []byte) (int, error) {
	n, err := r.f.Read(b)
	if errors.Is(err, syscall.EIO) {
		err = io.EOF
	}
	return n, err
}
