package manager

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

// configureTimeout bounds a boot's configure stage, the configuration calls
// and the start sent to a Firecracker that already answered /version, and a
// resume's snapshot load, as well as a suspend's pause and its resume in
// place, and a squeeze's or an inspect's reads of a VM's memory and every
// patch of its balloon. A VMM that accepts a call and never answers must not
// hold the workspace lock, a squeeze or a request for good.
var configureTimeout = 10 * time.Second

// agentReadyTimeout bounds the wait for a booted guest's agent to answer
// and then its sshd to accept a connection, the two together.
var agentReadyTimeout = 30 * time.Second

// Start boots ownerUID's stopped workspace called name, or resumes its
// suspended one from its snapshot, as the transient unit hvm-vm-<id> and
// returns it running, which it is once the guest agent answered with the
// protocol hvmd speaks, answered a Thaw of the data mount on a resume,
// answered its Setup, which mounts the data disk if the workspace has one and
// writes the workspace's secrets, and the guest's sshd accepted a connection
// through it. A workspace in any other state fails with ErrState. For a
// stopped one the checks run in this order: one whose previous unit outlived
// its kill and is still active fails with ErrStuck, and one whose unit is
// gone by now is released first; one without <dir>/ssh_host_ed25519_key.pub,
// such as one created before phase 4a-2, whose image has no sshd to wait for,
// fails with ErrState, and so does one whose row has a data disk but whose
// data.ext4 is missing. For a suspended one: one missing either file under
// <dir>/snapshot fails with ErrState, and so does one whose snapshot was
// taken by another Firecracker version or on another host kernel release;
// then the host key and data disk checks apply as for a stopped one. A
// suspended row is never stuck, so no unit is consulted. In these cases
// nothing is touched (see Stop). Once the workspace is recorded starting, the
// start runs to the end even if ctx is cancelled: it is bounded, and the VM
// outlives the request. A failed boot is undone, the workspace is left
// stopped with the error, prefixed by its stage, as its last error, and that
// error is returned. A stopped workspace whose row still records a snapshot,
// or that has a <dir>/snapshot, has it dropped before the boot. A resume that
// fails before Firecracker loaded the snapshot is undone the same way but
// leaves the workspace suspended, its snapshot untouched; once the load
// succeeded, or failed in a way that may have let the guest run, the snapshot
// is spent, and a failure ends as a failed boot does.
//
// Once the workspace is running, still under its lock, the hooks run as
// runHooks runs them, their marker lines and output going to log: a pending
// on_create, a pending on_data_create, then on_start unless the start
// resumed. When they all succeeded and the row's SecretsPending flag is set,
// a delivery whose on_secrets hook has still to succeed, on_secrets runs
// next, on a boot and on a resume alike, with the same log, and the flag is
// cleared once every command exited 0; a failed or interrupted on_secrets
// leaves it set, and a failed earlier hook runs no on_secrets. The hooks take
// ctx: a client that goes away terminates the command that runs. Start
// returns the workspace as it is after the hooks. A hook error leaves it
// running with no last error: a *HookError is returned as "<error>; workspace
// is running", on_secrets' too, an interrupted or unreachable hook's error as
// runHook words it.
func (m *Manager) Start(ctx context.Context, ownerUID int, name string, log io.Writer) (api.Workspace, error) {
	unlock, err := m.lock(ownerUID, name)
	if err != nil {
		return api.Workspace{}, err
	}
	defer unlock()
	w, err := m.st.Get(ctx, ownerUID, name)
	if err != nil {
		return api.Workspace{}, err
	}
	resuming := false
	switch w.State {
	case store.StateStopped:
		if w, err = m.releaseStuck(ctx, w); err != nil {
			return api.Workspace{}, fmt.Errorf("start: %w", err)
		}
	case store.StateSuspended:
		resuming = true
		if err := m.checkSnapshot(w); err != nil {
			return api.Workspace{}, err
		}
	default:
		return api.Workspace{}, stateError(w.State)
	}
	if err := m.checkBootFiles(w); err != nil {
		return api.Workspace{}, err
	}
	if !resuming {
		if w, err = m.clearStaleSnapshot(ctx, w); err != nil {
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
	var launched bool
	failed := store.StateStopped // the state a failed start leaves
	if resuming {
		var spent bool
		launched, spent, err = m.resume(bg, r, w)
		if !spent {
			// The guest never ran: the snapshot still holds it.
			failed = store.StateSuspended
		}
	} else {
		launched, err = m.boot(bg, r, w)
	}
	if err != nil {
		// An agent too old to talk to records its protocol, so hvm apply
		// plans the rebuild that fixes it.
		var pe *guest.ProtocolError
		if errors.As(err, &pe) {
			err = errors.Join(err, m.st.SetAgentProtocol(bg, w.ID, pe.Protocol))
		}
		if launched {
			// Wait for the unit to die so cleanup's reset-failed can unload
			// it; a unit left loaded would block the next launch.
			_, _ = killAndWait(bg, r, vmunit.UnitName(w.ID))
		}
		m.cleanup(bg, w)
		return api.Workspace{}, errors.Join(err, m.st.SetState(bg, w.ID, failed, oneLine(err)))
	}
	if err := m.st.SetState(bg, w.ID, store.StateRunning, ""); err != nil {
		return api.Workspace{}, err
	}
	w, err = m.st.GetByID(bg, w.ID)
	if err != nil {
		return api.Workspace{}, err
	}
	// One writer for every hook, so on_secrets' first marker knows where
	// the previous hook's output ended.
	log = trackLines(log)
	herr := m.runHooks(ctx, w, log, resuming)
	if w, err = m.st.GetByID(bg, w.ID); err != nil {
		return api.Workspace{}, errors.Join(herr, err)
	}
	if herr == nil && w.SecretsPending {
		// The Setup above delivered the stored rows; the hook of a delivery
		// that has still to succeed runs now.
		if herr = m.runHook(ctx, w, hookOnSecrets, w.Hooks.OnSecrets, log); herr == nil {
			if err := m.st.SetSecretsPending(bg, w.ID, false); err != nil {
				return api.Workspace{}, err
			}
		}
		if w, err = m.st.GetByID(bg, w.ID); err != nil {
			return api.Workspace{}, errors.Join(herr, err)
		}
	}
	var he *HookError
	switch {
	case errors.As(herr, &he):
		return m.toAPI(bg, w), fmt.Errorf("%w; workspace is running", herr)
	case herr != nil:
		if ctx.Err() != nil {
			slog.Info("start: hook interrupted", "workspace", w.ID, "err", herr)
		}
		return m.toAPI(bg, w), herr
	}
	return m.toAPI(bg, w), nil
}

// checkSnapshot checks, touching nothing, that suspended w can be resumed:
// both files under <dir>/snapshot exist, and the row's snapshot was taken by
// this Firecracker version on this host kernel release. Either failure is
// ErrState, the version named without the "Firecracker " that
// firecracker --version prints before it; another stat error is returned as
// "start: <err>".
func (m *Manager) checkSnapshot(w store.Workspace) error {
	state, memory := vmm.SnapshotFiles(m.dir(w.ID))
	for _, p := range []string{state, memory} {
		if _, err := os.Stat(p); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("%w: snapshot is missing; run hvm stop, then hvm start", ErrState)
			}
			return fmt.Errorf("start: %w", err)
		}
	}
	if w.SnapshotFirecracker != m.cfg.FirecrackerVersion || w.SnapshotKernel != kernelRelease() {
		return fmt.Errorf("%w: snapshot was taken with firecracker %s on kernel %s; run hvm stop, then hvm start",
			ErrState, strings.TrimPrefix(w.SnapshotFirecracker, "Firecracker "), w.SnapshotKernel)
	}
	return nil
}

// clearStaleSnapshot drops the snapshot a stopped w should not have, its
// row's columns set or a <dir>/snapshot left behind, as a removal or a
// column write that failed after a resume or a reconcile leaves, and returns
// the row as it is then. A boot never loads a snapshot, and a stale one
// would count against the owner's snapshot quota for good. Only the store's
// error is returned; a removal error is logged.
func (m *Manager) clearStaleSnapshot(ctx context.Context, w store.Workspace) (store.Workspace, error) {
	_, err := os.Lstat(vmm.SnapshotDir(m.dir(w.ID)))
	if !hasSnapshot(w) && err != nil {
		return w, nil
	}
	slog.Info("clearing stale snapshot", "workspace", w.ID)
	if err := m.dropSnapshot(ctx, w); err != nil {
		return w, err
	}
	return m.st.GetByID(ctx, w.ID)
}

// checkBootFiles checks, touching nothing, the files any start of w needs:
// <dir>/ssh_host_ed25519_key.pub and, when the row has a data disk,
// data.ext4. A missing one is ErrState; another stat error is returned as
// "start: <err>".
func (m *Manager) checkBootFiles(w store.Workspace) error {
	if _, err := os.Stat(hostKeyPath(m.dir(w.ID)) + ".pub"); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: workspace has no host key; run hvm rebuild", ErrState)
		}
		return fmt.Errorf("start: %w", err)
	}
	if hasData(w) {
		if _, err := os.Stat(filepath.Join(m.dir(w.ID), "data.ext4")); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("%w: data disk is missing; run hvm rebuild", ErrState)
			}
			return fmt.Errorf("start: %w", err)
		}
	}
	return nil
}

// launch runs the start stages a boot and a resume share: it prepares w's
// jail, places w's snapshot in it when resuming, sets up the network,
// rotates the console log, launches the unit and waits for Firecracker's
// API. It returns the jail, the network plan and the API client, or the
// first error prefixed with its stage, and whether the unit was launched by
// then.
func (m *Manager) launch(ctx context.Context, r run.Runner, w store.Workspace, resuming bool) (jail *vmm.Jail, plan network.Plan, client *fcapi.Client, launched bool, err error) {
	jc := m.jailConfig(w)
	jail, err = vmm.PrepareJail(jc)
	if err != nil {
		return nil, plan, nil, false, fmt.Errorf("prepare jail: %w", err)
	}
	if resuming {
		if err := vmm.PlaceSnapshot(jail, m.dir(w.ID), jc.UID, jc.GID); err != nil {
			return nil, plan, nil, false, fmt.Errorf("place snapshot: %w", err)
		}
	}
	plan, err = network.PlanFor(w.Idx)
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
		return nil, plan, nil, false, fmt.Errorf("network: %w", err)
	}
	if err := rotateConsoleLog(m.dir(w.ID)); err != nil {
		return nil, plan, nil, false, fmt.Errorf("console log: %w", err)
	}

	argv, err := vmm.JailerArgs(jc)
	if err != nil {
		return nil, plan, nil, false, fmt.Errorf("launch: %w", err)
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
		return nil, plan, nil, true, fmt.Errorf("launch: %w", err)
	}

	client = fcapi.New(m.cfg.APISocket(jail))
	if err := waitForAPI(ctx, r, unit, client); err != nil {
		return nil, plan, nil, true, fmt.Errorf("wait for api: %w", err)
	}
	return jail, plan, client, true, nil
}

// boot runs w's start stages in order, returning the first error prefixed
// with its stage, and whether the unit was launched by then.
func (m *Manager) boot(ctx context.Context, r run.Runner, w store.Workspace) (launched bool, err error) {
	jail, plan, client, launched, err := m.launch(ctx, r, w, false)
	if err != nil {
		return launched, err
	}
	cfgCtx, cancel := context.WithTimeout(ctx, configureTimeout)
	defer cancel()
	if err := vmm.Configure(cfgCtx, client, vmm.MachineConfig{
		VCPUs:     w.VCPUs,
		MemoryMiB: w.MemoryMiB,
		BootArgs:  vmm.BootArgs(runtime.GOARCH, plan.GuestAddr, plan.Gateway),
		Tap:       plan.Tap,
		MAC:       plan.MAC,
		VsockPath: vmm.VsockInJail,
		DataDisk:  hasData(w),
	}); err != nil {
		return true, fmt.Errorf("configure: %w", err)
	}
	if err := m.st.SetBalloon(ctx, w.ID, true); err != nil {
		return true, fmt.Errorf("configure: %w", err)
	}
	req, err := m.setupRequest(ctx, w)
	if err != nil {
		return true, fmt.Errorf("agent: %w", err)
	}
	path, owner := m.cfg.VsockSocket(jail, m.jailConfig(w).UID)
	if err := waitForAgent(ctx, r, w.ID, vmunit.UnitName(w.ID), path, owner, req, nil); err != nil {
		return true, fmt.Errorf("agent: %w", err)
	}
	return true, nil
}

// resume brings suspended w back from its snapshot: launch, then a snapshot
// load under configureTimeout that resumes the VM, with no configuration
// call, the snapshot carrying the machine, and with clock_realtime when
// clockRealtimeSupported, then resetBalloon, then the agent wait with a Thaw
// of w's data mount between the probe and the Setup. A successful load
// spends the snapshot at once: <dir>/snapshot is removed and the row's
// snapshot columns are cleared, the jail's links keeping the memory file
// Firecracker maps for the VM's life. A failed load after which the guest
// may have run, as loadMayHaveRun decides, spends it too. It returns the
// first error prefixed with its stage, whether the unit was launched by then
// and whether the snapshot was spent, after which the guest may have run and
// a failure cannot leave w suspended.
func (m *Manager) resume(ctx context.Context, r run.Runner, w store.Workspace) (launched, spent bool, err error) {
	jail, _, client, launched, err := m.launch(ctx, r, w, true)
	if err != nil {
		return launched, false, err
	}
	loadCtx, cancel := context.WithTimeout(ctx, configureTimeout)
	err = client.LoadSnapshot(loadCtx, fcapi.SnapshotLoad{
		SnapshotPath: vmm.SnapshotStateInJail,
		MemBackend:   fcapi.MemBackend{BackendType: "File", BackendPath: vmm.SnapshotMemoryInJail},
		ResumeVM:     true,
		// kvmclock jumps by the time spent suspended.
		ClockRealtime: clockRealtimeSupported(),
	})
	cancel()
	if err != nil {
		err = fmt.Errorf("restore: %w", err)
		if !m.loadMayHaveRun(ctx, w, err) {
			return true, false, err
		}
		if serr := m.spendSnapshot(ctx, w); serr != nil {
			err = errors.Join(err, fmt.Errorf("spend snapshot: %w", serr))
		}
		return true, true, err
	}
	// A snapshot taken by a hvmd without the settle may hold a squeeze's
	// target.
	m.resetBalloon(ctx, w)
	if err := m.spendSnapshot(ctx, w); err != nil {
		return true, true, fmt.Errorf("spend snapshot: %w", err)
	}
	req, err := m.setupRequest(ctx, w)
	if err != nil {
		return true, true, fmt.Errorf("agent: %w", err)
	}
	path, owner := m.cfg.VsockSocket(jail, m.jailConfig(w).UID)
	thaw := thawRequest(w)
	if err := waitForAgent(ctx, r, w.ID, vmunit.UnitName(w.ID), path, owner, req, &thaw); err != nil {
		return true, true, fmt.Errorf("agent: %w", err)
	}
	return true, true, nil
}

// loadMayHaveRun reports whether the guest of w may have run from its
// snapshot although the load failed with err. A fault reply means Firecracker
// refused the load, so the guest never ran. Any other failure, a timeout or a
// lost connection, leaves it open, and w's Firecracker is asked: only "Not
// started" says the guest never ran; any other state, or no answer, counts as
// run, as Reconcile counts an interrupted resume. The decision is logged.
func (m *Manager) loadMayHaveRun(ctx context.Context, w store.Workspace, err error) bool {
	var apiErr *fcapi.APIError
	if errors.As(err, &apiErr) {
		return false
	}
	state, serr := m.instanceState(ctx, w)
	if serr == nil && state == "Not started" {
		slog.Warn("snapshot load failed before the guest ran; keeping the snapshot",
			"workspace", w.ID, "instance_state", state, "err", err)
		return false
	}
	slog.Warn("snapshot load failed and the guest may have run; spending the snapshot",
		"workspace", w.ID, "instance_state", state, "state_err", serr, "err", err)
	return true
}

// clocksourcePath is the host's current clocksource, read by
// clockRealtimeSupported.
var clocksourcePath = "/sys/devices/system/clocksource/clocksource0/current_clocksource"

// clockRealtimeSupported reports whether a snapshot load may ask for
// clock_realtime: on x86_64 only, and only when the host clocksource is tsc,
// since Firecracker records a realtime clock in the snapshot only when KVM's
// master clock is TSC based and refuses the load otherwise. A read error
// counts as no.
func clockRealtimeSupported() bool {
	if runtime.GOARCH != "amd64" {
		return false
	}
	b, err := os.ReadFile(clocksourcePath)
	if err != nil {
		slog.Debug("clocksource unreadable; resuming without clock_realtime", "path", clocksourcePath, "err", err)
		return false
	}
	return strings.TrimSpace(string(b)) == "tsc"
}

// spendSnapshot removes w's <dir>/snapshot and clears the row's snapshot
// columns, trying both and returning their errors joined.
func (m *Manager) spendSnapshot(ctx context.Context, w store.Workspace) error {
	return errors.Join(
		os.RemoveAll(vmm.SnapshotDir(m.dir(w.ID))),
		m.st.SetSnapshot(ctx, w.ID, "", ""),
	)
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

// waitForAgent waits up to agentReadyTimeout for the guest agent of workspace
// id behind the vsock socket at path, owned by owner, to answer a probe, then
// to answer thaw when it is not nil, as on a resume, then to answer req, and
// then for the guest's sshd to accept a connection through it, giving up
// early as waitWithUnit does. The waits share the one budget. A refused or
// failed probe, thaw or setup is retried every statusPoll; an agent speaking
// another protocol fails at once, and so does one that answers the thaw or
// the setup with an error, as "thaw failed: <message>" or "setup failed:
// <message>". Giving up on the deadline fails with "<stage> did not answer
// within <timeout>", stage being "guest agent", "thaw", "setup" or "sshd",
// and logs the last attempt's error, which the returned error leaves out.
func waitForAgent(ctx context.Context, r run.Runner, id, unit, path string, owner int, req wire.Setup, thaw *wire.Thaw) error {
	err := waitWithUnit(ctx, r, unit, agentReadyTimeout, func(ctx context.Context) error {
		if err := probeLoop(ctx, path, owner); err != nil {
			return err
		}
		if thaw != nil {
			if err := thawLoop(ctx, path, owner, *thaw); err != nil {
				return err
			}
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
			case stageThaw:
				msg = "agent: thaw request failed"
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
	stageThaw  = "thaw"
	stageSetup = "setup"
	stageSSHD  = "sshd"
)

// probeError is probeLoop's, thawLoop's, setupLoop's or connectLoop's error
// when ctx ends before the stage answered: ctx's error, which it wraps, the
// stage and the last probe's error.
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

// thawLoop sends the agent req at once and then every statusPoll until it
// answers Done, answers an error (returned at once as "thaw failed:
// <message>"), announces another protocol (that error is returned as is),
// or ctx is done (a *probeError is returned). A Thaw whose reply was lost
// can be sent again: the agent thaws a filesystem that is not frozen
// without an error. Each attempt carries the host's time as it is sent, so
// a retry never steps the guest's clock to the time of an earlier one.
func thawLoop(ctx context.Context, path string, owner int, req wire.Thaw) error {
	tick := time.NewTicker(statusPoll)
	defer tick.Stop()
	for {
		req.Now = time.Now().UnixNano()
		err := guest.Thaw(ctx, path, owner, req)
		var te *guest.ThawError
		switch {
		case err == nil, errors.Is(err, guest.ErrProtocol):
			return err
		case errors.As(err, &te):
			return fmt.Errorf("thaw failed: %s", te.Message)
		}
		select {
		case <-ctx.Done():
			return &probeError{ctxErr: ctx.Err(), stage: stageThaw, last: err}
		case <-tick.C:
		}
	}
}

// setupLoop sends the agent req at once and then every statusPoll until it
// answers Done, answers an error (returned at once as "setup failed:
// <message>"), announces another protocol (that error is returned as is), or
// ctx is done (a *probeError is returned). A Setup whose reply was lost can
// be sent again: the agent answers a repeated one with Done.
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
