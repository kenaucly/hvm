package manager

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/guest"
	"github.com/kenaucly/hvm/internal/run"
	"github.com/kenaucly/hvm/network"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm"
	"github.com/kenaucly/hvm/vmm/fcapi"
	"github.com/kenaucly/hvm/vmunit"
)

const (
	// apiReadyTimeout bounds the wait for a launched Firecracker's API.
	apiReadyTimeout = 5 * time.Second
	// statusPoll is how often a VM's unit is polled while starting or stopping.
	statusPoll = 200 * time.Millisecond
)

// configureTimeout bounds a boot's configure stage: five API calls to a
// Firecracker that already answered /version. A VMM that accepts them and
// never answers must not hold the workspace lock for good.
var configureTimeout = 10 * time.Second

// agentReadyTimeout bounds the wait for a booted guest's agent to answer
// and then its sshd to accept a connection, the two together.
var agentReadyTimeout = 30 * time.Second

// Start boots ownerUID's stopped workspace called name as the transient unit
// hvm-vm-<id> and returns it running, which it is once the guest agent
// answered with the protocol hvmd speaks, answered its Setup, which mounts
// the data disk if the workspace has one and writes the workspace's secrets,
// and the guest's sshd accepted a connection through it. The checks run in
// this order: a workspace in any other state fails with ErrState; one whose
// previous unit outlived its kill and is still active fails with ErrStuck,
// and one whose unit is gone by now is released first; one without
// <dir>/ssh_host_ed25519_key.pub, such as one created before phase 4a-2,
// whose image has no sshd to wait for, fails with ErrState, and so does one
// whose row has a data disk but whose data.ext4 is missing. In these cases
// nothing is touched (see Stop). Once the workspace is recorded starting, the
// boot runs to the end even if ctx is cancelled: it is bounded, and the VM
// outlives the request. A failed start is undone, the workspace is left
// stopped with the error, prefixed by its stage, as its last error, and that
// error is returned.
func (m *Manager) Start(ctx context.Context, ownerUID int, name string) (api.Workspace, error) {
	unlock, err := m.lock(ownerUID, name)
	if err != nil {
		return api.Workspace{}, err
	}
	defer unlock()
	w, err := m.st.Get(ctx, ownerUID, name)
	if err != nil {
		return api.Workspace{}, err
	}
	if w.State != store.StateStopped {
		return api.Workspace{}, stateError(w.State)
	}
	if w, err = m.releaseStuck(ctx, w); err != nil {
		return api.Workspace{}, fmt.Errorf("start: %w", err)
	}
	if _, err := os.Stat(hostKeyPath(m.dir(w.ID)) + ".pub"); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return api.Workspace{}, fmt.Errorf("%w: workspace has no host key; run hvm rebuild", ErrState)
		}
		return api.Workspace{}, fmt.Errorf("start: %w", err)
	}
	if hasData(w) {
		if _, err := os.Stat(filepath.Join(m.dir(w.ID), "data.ext4")); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return api.Workspace{}, fmt.Errorf("%w: data disk is missing; run hvm rebuild", ErrState)
			}
			return api.Workspace{}, fmt.Errorf("start: %w", err)
		}
	}
	if err := m.st.SetState(ctx, w.ID, store.StateStarting, ""); err != nil {
		return api.Workspace{}, err
	}

	// Detach from the request: a client that goes away or hvmd shutting
	// down must not kill a VM that is coming up fine, and the row says
	// starting so only this call can move it on.
	bg := context.WithoutCancel(ctx)
	r := m.cfg.NewRunner(nil)
	launched, err := m.boot(bg, r, w)
	if err != nil {
		if launched {
			// Wait for the unit to die so cleanup's reset-failed can unload
			// it; a unit left loaded would block the next launch.
			_, _ = killAndWait(bg, r, vmunit.UnitName(w.ID))
		}
		m.cleanup(bg, w)
		return api.Workspace{}, errors.Join(err, m.st.SetState(bg, w.ID, store.StateStopped, err.Error()))
	}
	if err := m.st.SetState(bg, w.ID, store.StateRunning, ""); err != nil {
		return api.Workspace{}, err
	}
	w, err = m.st.GetByID(bg, w.ID)
	if err != nil {
		return api.Workspace{}, err
	}
	return m.toAPI(bg, w), nil
}

// boot runs w's start stages in order, returning the first error prefixed
// with its stage, and whether the unit was launched by then.
func (m *Manager) boot(ctx context.Context, r run.Runner, w store.Workspace) (launched bool, err error) {
	jc := m.jailConfig(w)
	jail, err := vmm.PrepareJail(jc)
	if err != nil {
		return false, fmt.Errorf("prepare jail: %w", err)
	}
	plan, err := network.PlanFor(w.Idx)
	if err == nil {
		err = network.Setup(ctx, r, plan, jc.UID)
	}
	if err == nil {
		err = network.EnsurePolicy(ctx, r)
	}
	if err == nil {
		err = network.AllowOwner(ctx, r, plan, w.OwnerUID)
	}
	if err == nil {
		err = network.AllowForwardThroughDocker(ctx, r)
	}
	if err != nil {
		return false, fmt.Errorf("network: %w", err)
	}
	if err := rotateConsoleLog(m.dir(w.ID)); err != nil {
		return false, fmt.Errorf("console log: %w", err)
	}

	argv, err := vmm.JailerArgs(jc)
	if err != nil {
		return false, fmt.Errorf("launch: %w", err)
	}
	// From here on, the unit may exist even if a stage fails.
	unit := vmunit.UnitName(w.ID)
	// Unload a failed unit of the same name left by anything else, which
	// would make systemd-run refuse the name; usually there is none.
	_ = vmunit.ResetFailed(ctx, r, unit)
	if err := vmunit.Launch(ctx, r, vmunit.Spec{
		Unit:        unit,
		Description: fmt.Sprintf("HVM workspace %s (%s)", w.Name, w.ID),
		ConsoleLog:  filepath.Join(m.dir(w.ID), "console.log"),
		Argv:        append(argv, "--log-path", vmm.LogInJail, "--level", "Warning"),
	}); err != nil {
		return true, fmt.Errorf("launch: %w", err)
	}

	client := fcapi.New(m.cfg.APISocket(jail))
	if err := waitForAPI(ctx, r, unit, client); err != nil {
		return true, fmt.Errorf("wait for api: %w", err)
	}
	cfgCtx, cancel := context.WithTimeout(ctx, configureTimeout)
	defer cancel()
	if err := vmm.Configure(cfgCtx, client, vmm.MachineConfig{
		VCPUs:     w.VCPUs,
		MemoryMiB: w.MemoryMiB,
		BootArgs:  vmm.DefaultBootArgs(runtime.GOARCH),
		Tap:       plan.Tap,
		MAC:       plan.MAC,
		VsockPath: vmm.VsockInJail,
		DataDisk:  hasData(w),
	}); err != nil {
		return true, fmt.Errorf("configure: %w", err)
	}
	req, err := m.setupRequest(ctx, w)
	if err != nil {
		return true, fmt.Errorf("agent: %w", err)
	}
	path, owner := m.cfg.VsockSocket(jail, jc.UID)
	if err := waitForAgent(ctx, r, w.ID, unit, path, owner, req); err != nil {
		return true, fmt.Errorf("agent: %w", err)
	}
	return true, nil
}

// rotateConsoleLog moves dir's console.log, the previous boot's, to
// console.log.1, replacing it, so the log holds one boot and the directory
// at most two. A missing console.log is fine.
func rotateConsoleLog(dir string) error {
	err := os.Rename(filepath.Join(dir, "console.log"), filepath.Join(dir, "console.log.1"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// waitForAPI waits up to apiReadyTimeout for client's API to answer, giving
// up early as waitWithUnit does.
func waitForAPI(ctx context.Context, r run.Runner, unit string, client *fcapi.Client) error {
	return waitWithUnit(ctx, r, unit, apiReadyTimeout, client.WaitReady)
}

// waitForAgent waits up to agentReadyTimeout for the guest agent of
// workspace id behind the vsock socket at path, owned by owner, to answer a
// probe, then to answer req, and then for the guest's sshd to accept a
// connection through it, giving up early as waitWithUnit does. The waits
// share the one budget. A refused or failed probe or setup is retried every
// statusPoll; an agent speaking another protocol fails at once, and so does
// one that answers the setup with an error, as "setup failed: <message>".
// Giving up on the deadline fails with "<stage> did not answer within
// <timeout>", stage being "guest agent", "setup" or "sshd", and logs the
// last attempt's error, which the returned error leaves out.
func waitForAgent(ctx context.Context, r run.Runner, id, unit, path string, owner int, req wire.Setup) error {
	err := waitWithUnit(ctx, r, unit, agentReadyTimeout, func(ctx context.Context) error {
		if err := probeLoop(ctx, path, owner); err != nil {
			return err
		}
		if err := setupLoop(ctx, path, owner, req); err != nil {
			return err
		}
		return connectLoop(ctx, path, owner)
	})
	if errors.Is(err, context.DeadlineExceeded) {
		stage := stageAgent
		var pe *probeError
		if errors.As(err, &pe) {
			stage = pe.stage
			msg := "agent: readiness probe failed"
			switch stage {
			case stageSetup:
				msg = "agent: setup request failed"
			case stageSSHD:
				msg = "agent: sshd probe failed"
			}
			slog.Warn(msg, "workspace", id, "err", pe.last)
		}
		return fmt.Errorf("%s did not answer within %v", stage, agentReadyTimeout)
	}
	return err
}

// The stages of waitForAgent, as its deadline error names them.
const (
	stageAgent = "guest agent"
	stageSetup = "setup"
	stageSSHD  = "sshd"
)

// probeError is probeLoop's, setupLoop's or connectLoop's error when ctx
// ends before the stage answered: ctx's error, which it wraps, the stage and
// the last probe's error.
type probeError struct {
	ctxErr error
	stage  string
	last   error
}

func (e *probeError) Error() string { return e.ctxErr.Error() }
func (e *probeError) Unwrap() error { return e.ctxErr }

// probeLoop probes the agent at once and then every statusPoll until it
// answers, announces another protocol (that error is returned as is), or ctx
// is done (a *probeError is returned).
func probeLoop(ctx context.Context, path string, owner int) error {
	tick := time.NewTicker(statusPoll)
	defer tick.Stop()
	for {
		err := guest.Probe(ctx, path, owner)
		if err == nil || errors.Is(err, guest.ErrProtocol) {
			return err
		}
		select {
		case <-ctx.Done():
			return &probeError{ctxErr: ctx.Err(), stage: stageAgent, last: err}
		case <-tick.C:
		}
	}
}

// setupLoop sends the agent req at once and then every
// statusPoll until it answers Done, answers an error (returned at once as
// "setup failed: <message>"), announces another protocol (that error is
// returned as is), or ctx is done (a *probeError is returned). A Setup whose
// reply was lost can be sent again: the agent answers a repeated one with
// Done.
func setupLoop(ctx context.Context, path string, owner int, req wire.Setup) error {
	tick := time.NewTicker(statusPoll)
	defer tick.Stop()
	for {
		err := guest.Setup(ctx, path, owner, req)
		var se *guest.SetupError
		switch {
		case err == nil, errors.Is(err, guest.ErrProtocol):
			return err
		case errors.As(err, &se):
			return fmt.Errorf("setup failed: %s", se.Message)
		}
		select {
		case <-ctx.Done():
			return &probeError{ctxErr: ctx.Err(), stage: stageSetup, last: err}
		case <-tick.C:
		}
	}
}

// connectLoop asks the agent to connect to the guest's port 22 at once and
// then every statusPoll until sshd accepts, or ctx is done (a *probeError is
// returned).
func connectLoop(ctx context.Context, path string, owner int) error {
	tick := time.NewTicker(statusPoll)
	defer tick.Stop()
	for {
		err := guest.ProbeConnect(ctx, path, owner, sshPort)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return &probeError{ctxErr: ctx.Err(), stage: stageSSHD, last: err}
		case <-tick.C:
		}
	}
}

// waitWithUnit waits up to timeout for ready to return. Meanwhile it polls
// unit every statusPoll and gives up as soon as the unit is no longer active,
// reporting how it exited, or its status cannot be read; otherwise it returns
// ready's error. ready gets a context that is cancelled when it gives up.
func waitWithUnit(ctx context.Context, r run.Runner, unit string, timeout time.Duration, ready func(ctx context.Context) error) error {
	readyCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var (
		exited    *vmunit.Status // set by the poller before it cancels readyCtx
		statusErr error
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(statusPoll)
		defer tick.Stop()
		for {
			select {
			case <-readyCtx.Done():
				return
			case <-tick.C:
			}
			st, err := vmunit.GetStatus(readyCtx, r, unit)
			if readyCtx.Err() != nil {
				return
			}
			if err != nil {
				statusErr = err
				cancel()
				return
			}
			if !st.Active {
				exited = &st
				cancel()
				return
			}
		}
	}()
	err := ready(readyCtx)
	cancel()
	<-done // the poller has returned; exited and statusErr are safe to read
	switch {
	case err == nil:
		return nil
	case exited != nil:
		return fmt.Errorf("unit exited: %s", exitString(*exited))
	case statusErr != nil:
		return fmt.Errorf("unit status: %w", statusErr)
	}
	return err
}
