package vmm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/kenaucly/hvm/vmm/fcapi"
)

// readyTimeout bounds how long Start waits for the Firecracker API socket.
const readyTimeout = 5 * time.Second

// Machine is a running jailed Firecracker process. The jailer execs into
// Firecracker in the same process, so cmd.Process is the VMM itself.
type Machine struct {
	cmd    *exec.Cmd
	api    *fcapi.Client
	jail   *Jail
	stdin  *os.File      // write end of the console pipe, nil if none
	exited chan struct{} // closed once cmd.Wait has returned
	err    error         // cmd.Wait's result, valid after exited is closed
}

// newMachine wraps the already started cmd and starts the goroutine that
// owns cmd.Wait. stdin, if not nil, is closed once the process has exited.
func newMachine(cmd *exec.Cmd, api *fcapi.Client, jail *Jail, stdin *os.File) *Machine {
	m := &Machine{cmd: cmd, api: api, jail: jail, stdin: stdin, exited: make(chan struct{})}
	go func() {
		m.err = cmd.Wait()
		if m.stdin != nil {
			_ = m.stdin.Close()
		}
		close(m.exited)
	}()
	return m
}

// Start lays out the jail, starts the jailer with console as the VM's serial
// input and out receiving its serial output, waits for the API and boots the
// VM. On failure nothing is left behind: the process is killed and reaped and
// the jail removed.
//
// A console that is not an *os.File is copied to the VM by a goroutine of
// Start's own, not by os/exec, so Wait and Stop never wait on console.Read and
// may be called from inside it. After the VM exits, that goroutine stays
// blocked in Read until the console's next input, which it then discards.
func Start(ctx context.Context, cfg MachineConfig, console io.Reader, out io.Writer) (*Machine, error) {
	j, err := PrepareJail(cfg.Jail)
	if err != nil {
		_ = RemoveJail(cfg.Jail.jail())
		return nil, err
	}
	args, err := JailerArgs(cfg.Jail)
	if err != nil {
		_ = RemoveJail(j)
		return nil, err
	}
	cmd := exec.Command(args[0], args[1:]...)
	// Firecracker makes its stdout non-blocking. On a file that would change
	// the caller's open file description, which a terminal shares with stdin,
	// so a file gets its output through a pipe that os/exec copies from.
	if f, ok := out.(*os.File); ok {
		out = struct{ io.Writer }{f}
	}
	cmd.Stdout = out
	cmd.Stderr = out
	// os/exec's own stdin copier would make cmd.Wait wait for console.Read,
	// so any reader but a file goes through a pipe this function feeds.
	var childEnd, stdin *os.File
	switch c := console.(type) {
	case nil:
	case *os.File:
		cmd.Stdin = c
	default:
		if childEnd, stdin, err = os.Pipe(); err != nil {
			_ = RemoveJail(j)
			return nil, fmt.Errorf("console pipe: %w", err)
		}
		cmd.Stdin = childEnd
	}
	err = cmd.Start()
	if childEnd != nil {
		_ = childEnd.Close() // the child has its own copy now
	}
	if err != nil {
		if stdin != nil {
			_ = stdin.Close()
		}
		_ = RemoveJail(j)
		return nil, fmt.Errorf("start jailer: %w", err)
	}
	if stdin != nil {
		go func() {
			_, _ = io.Copy(stdin, console) // ends with an error once the VM exits
		}()
	}
	m := newMachine(cmd, fcapi.New(j.SocketPath), j, stdin)
	if err := m.boot(ctx, cfg); err != nil {
		m.kill()
		return nil, errors.Join(err, RemoveJail(j))
	}
	return m, nil
}

// boot waits for the API, giving up early if the process exits, then
// configures and starts the VM.
func (m *Machine) boot(ctx context.Context, cfg MachineConfig) error {
	readyCtx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	go func() {
		select {
		case <-m.exited:
			cancel()
		case <-readyCtx.Done():
		}
	}()
	if err := m.api.WaitReady(readyCtx); err != nil {
		select {
		case <-m.exited:
			return fmt.Errorf("firecracker exited before its API was ready: %w", m.err)
		default:
			return fmt.Errorf("wait for firecracker API: %w", err)
		}
	}
	return Configure(ctx, m.api, cfg)
}

// Wait blocks until the VMM exits and returns its exit error, nil on a clean
// exit. It is safe to call from several goroutines and alongside Stop.
func (m *Machine) Wait() error {
	<-m.exited
	return m.err
}

// Stop asks the guest to shut down and gives it grace to do so before killing
// the VMM; cancelling ctx kills it at once. It always removes the jail and is
// safe to call more than once.
func (m *Machine) Stop(ctx context.Context, grace time.Duration) error {
	select {
	case <-m.exited:
		return RemoveJail(m.jail)
	default:
	}
	graceCtx, cancel := context.WithTimeout(ctx, grace)
	defer cancel()
	_ = m.api.SendCtrlAltDel(graceCtx) // the guest may already be gone
	select {
	case <-m.exited:
	case <-graceCtx.Done():
		m.kill()
	}
	return RemoveJail(m.jail)
}

// kill sends SIGKILL to the VMM and waits until it has been reaped.
func (m *Machine) kill() {
	_ = m.cmd.Process.Kill() // fails only if it has already exited
	<-m.exited
}
