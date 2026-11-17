package manager

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm"
	"github.com/kenaucly/hvm/vmm/fcapi"
	"github.com/kenaucly/hvm/vmunit"
)

// reclaimInflateTimeout bounds the wait for a squeeze's balloon to reach its
// target, reclaimPoll is how often the wait reads the balloon's statistics,
// and reclaimRest is how long a squeezed workspace is left alone by hvmd's
// own squeezes.
var (
	reclaimInflateTimeout = 10 * time.Second
	reclaimPoll           = 200 * time.Millisecond
	reclaimRest           = 60 * time.Second
)

// reclaimMinMiB is the least target and expected gain, in MiB, worth a
// squeeze.
const reclaimMinMiB = 64

// registration is a squeeze registered for a workspace: cancel ends it and
// done is closed once it has gone, its balloon patched back to 0.
type registration struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// Reclaim squeezes ownerUID's running workspace name and reports the MiB of
// host memory its VM gave back. It fails with ErrState for a workspace that
// is not running or whose VM has no balloon device, and with ErrBusy for one
// an action holds; a squeeze already running on it is waited for, and then
// Reclaim runs its own.
func (m *Manager) Reclaim(ctx context.Context, ownerUID int, name string) (api.Reclaim, error) {
	w, err := m.runningWorkspace(ctx, ownerUID, name)
	if err != nil {
		return api.Reclaim{}, err
	}
	if !w.Balloon {
		return api.Reclaim{}, fmt.Errorf("%w: no balloon device: stop and start %s", ErrState, name)
	}
	freed, reclaimed, err := m.squeeze(ctx, w, true)
	if err != nil {
		return api.Reclaim{}, err
	}
	return api.Reclaim{Name: name, FreedMiB: freed, Reclaimed: reclaimed}, nil
}

// planSqueeze returns the balloon target, in MiB, for a guest of memoryMiB
// whose VM holds hostMiB of the host's memory and whose balloon reports st,
// and the MiB the host is expected to get back. The target is the guest's
// available memory, never more than memoryMiB, less a reserve of an eighth
// of memoryMiB and at least 128 MiB; the gain is hostMiB less what the VM
// holds with the balloon at the target. Both are 0 when the guest has
// reported no statistics.
func planSqueeze(memoryMiB, hostMiB int, st fcapi.BalloonStats) (targetMiB, gainMiB int) {
	if st.TotalMemory == 0 {
		return 0, 0
	}
	reserve := max(128, memoryMiB/8)
	targetMiB = min(st.AvailableMiB(), memoryMiB) - reserve
	return targetMiB, hostMiB - (memoryMiB - targetMiB)
}

// measure reads w's VM: the main process of its unit, the anonymous resident
// memory of that process in MiB, and its balloon's statistics, and returns
// the client of its Firecracker API with the pid, the host figure and the
// target and gain planSqueeze gives. A unit without a main process fails as
// "unit has no main process" before any memory is read.
func (m *Manager) measure(ctx context.Context, w store.Workspace) (client *fcapi.Client, pid, hostMiB, targetMiB, gainMiB int, err error) {
	status, err := vmunit.GetStatus(ctx, m.cfg.NewRunner(nil), vmunit.UnitName(w.ID))
	if err != nil {
		return nil, 0, 0, 0, 0, err
	}
	if status.MainPID == 0 {
		return nil, 0, 0, 0, 0, errors.New("unit has no main process")
	}
	hostMiB, err = m.cfg.ProcessMemory(status.MainPID)
	if err != nil {
		return nil, 0, 0, 0, 0, err
	}
	jail, err := vmm.JailFor(m.jailConfig(w))
	if err != nil {
		return nil, 0, 0, 0, 0, err
	}
	client = fcapi.New(m.cfg.APISocket(jail))
	st, err := client.GetBalloonStats(ctx)
	if err != nil {
		return nil, 0, 0, 0, 0, err
	}
	targetMiB, gainMiB = planSqueeze(w.MemoryMiB, hostMiB, st)
	return client, status.MainPID, hostMiB, targetMiB, gainMiB, nil
}

// squeeze returns w's cold guest cache to the host: it inflates the balloon
// to the target measure gives, waits up to reclaimInflateTimeout for the
// balloon to reach it, and always patches it back to 0, detached from ctx,
// then reports the MiB the host figure fell by, never below 0, and whether
// it patched the balloon at all. A target or gain under reclaimMinMiB leaves
// the balloon alone. It runs without the workspace lock: it registers itself
// for the workspace instead, failing with ErrBusy while an action holds the
// workspace, and with ErrState once the row is no longer running; while
// another squeeze is registered it waits for that one when wait is set, and
// fails with ErrBusy otherwise. A failed Firecracker call is returned after
// the patch back to 0, and so is ctx's error when ctx ends or settleSqueeze
// cancels the squeeze during the inflation.
func (m *Manager) squeeze(ctx context.Context, w store.Workspace, wait bool) (freedMiB int, reclaimed bool, err error) {
	ctx, release, err := m.registerSqueeze(ctx, w, wait)
	if err != nil {
		return 0, false, err
	}
	defer release()
	w, err = m.st.GetByID(ctx, w.ID)
	if err != nil {
		return 0, false, err
	}
	if w.State != store.StateRunning {
		return 0, false, stateError(w.State)
	}
	client, pid, before, target, gain, err := m.measure(ctx, w)
	if err != nil {
		return 0, false, err
	}
	if target < reclaimMinMiB || gain < reclaimMinMiB {
		return 0, false, nil
	}

	err = inflate(ctx, client, target)
	relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), configureTimeout)
	if rerr := client.PatchBalloon(relCtx, 0); rerr != nil {
		err = errors.Join(err, fmt.Errorf("release balloon: %w", rerr))
	}
	cancel()
	m.mu.Lock()
	m.squeezed[w.ID] = time.Now()
	m.mu.Unlock()
	if err != nil {
		return 0, true, err
	}

	after, err := m.cfg.ProcessMemory(pid)
	if err != nil {
		return 0, true, err
	}
	return max(0, before-after), true, nil
}

// inflate patches client's balloon to targetMiB and polls its statistics
// every reclaimPoll until the balloon reaches the target or
// reclaimInflateTimeout runs out, which is not an error. It returns ctx's
// error when ctx ends first, and a failed call's otherwise.
func inflate(ctx context.Context, client *fcapi.Client, targetMiB int) error {
	if err := client.PatchBalloon(ctx, targetMiB); err != nil {
		return err
	}
	waitCtx, cancel := context.WithTimeout(ctx, reclaimInflateTimeout)
	defer cancel()
	tick := time.NewTicker(reclaimPoll)
	defer tick.Stop()
	for {
		st, err := client.GetBalloonStats(waitCtx)
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case waitCtx.Err() != nil:
			return nil // out of time: release what the balloon holds
		case err != nil:
			return err
		case st.ActualMiB >= targetMiB:
			return nil
		}
		select {
		case <-waitCtx.Done():
		case <-tick.C:
		}
	}
}

// registerSqueeze registers a squeeze of w under m.mu and returns ctx with
// the cancel settleSqueeze calls, and the release that ends the
// registration. It fails with ErrBusy while an action holds w; while
// another squeeze is registered it fails with ErrBusy, or with wait set
// waits for that one to go, or for ctx, and tries again.
func (m *Manager) registerSqueeze(ctx context.Context, w store.Workspace, wait bool) (context.Context, func(), error) {
	key := workspaceKey(w.OwnerUID, w.Name)
	for {
		m.mu.Lock()
		if m.busy[key] {
			m.mu.Unlock()
			return nil, nil, fmt.Errorf("%w: %s", ErrBusy, w.Name)
		}
		other := m.squeezes[key]
		if other == nil {
			sctx, cancel := context.WithCancel(ctx)
			reg := &registration{cancel: cancel, done: make(chan struct{})}
			m.squeezes[key] = reg
			m.mu.Unlock()
			return sctx, func() {
				m.mu.Lock()
				delete(m.squeezes, key)
				m.mu.Unlock()
				cancel()
				close(reg.done)
			}, nil
		}
		m.mu.Unlock()
		if !wait {
			return nil, nil, fmt.Errorf("%w: %s", ErrBusy, w.Name)
		}
		select {
		case <-other.done:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
}

// settleSqueeze cancels the squeeze registered for ownerUID's workspace name
// and returns once it has gone, its balloon patched back to 0; without one
// it returns at once. The caller must hold the workspace lock for the settle
// to keep a new squeeze out, since registerSqueeze refuses only while an
// action holds the workspace.
func (m *Manager) settleSqueeze(ownerUID int, name string) {
	m.mu.Lock()
	reg := m.squeezes[workspaceKey(ownerUID, name)]
	m.mu.Unlock()
	if reg == nil {
		return
	}
	reg.cancel()
	<-reg.done
}

// resetBalloon patches the balloon of w's VM back to 0, waiting at most
// configureTimeout, for a VM that may have been left with a squeeze's
// target: one hvmd adopted or one resumed from a snapshot. A row without a
// balloon device is left alone. A failure is logged and never returned.
func (m *Manager) resetBalloon(ctx context.Context, w store.Workspace) {
	if !w.Balloon {
		return
	}
	jail, err := vmm.JailFor(m.jailConfig(w))
	if err == nil {
		pctx, cancel := context.WithTimeout(ctx, configureTimeout)
		err = fcapi.New(m.cfg.APISocket(jail)).PatchBalloon(pctx, 0)
		cancel()
	}
	if err != nil {
		slog.Warn("reset balloon", "workspace", w.ID, "err", err)
	}
}
