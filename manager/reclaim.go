package manager

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm"
	"github.com/kenaucly/hvm/vmm/fcapi"
	"github.com/kenaucly/hvm/vmunit"
)

// reclaimInflateTimeout bounds the wait for a squeeze's balloon to reach its
// target, reclaimPoll is how often the wait reads the balloon's statistics,
// reclaimRest is how long a squeezed workspace is left alone by hvmd's own
// squeezes, and reclaimInterval is how often ReclaimLoop reads the host's
// available memory.
var (
	reclaimInflateTimeout = 10 * time.Second
	reclaimPoll           = 200 * time.Millisecond
	reclaimRest           = 60 * time.Second
	reclaimInterval       = 5 * time.Second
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
// an action holds, or one whose suspend or snapshot cancels the squeeze; a
// squeeze already running on it is waited for, and then Reclaim runs its
// own.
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

// ReclaimLoop runs a reclaim pass every reclaimInterval until ctx is done:
// each retries the patches back to 0 that failed and, unless
// Config.ReclaimBelowMiB is 0, squeezes guests while the host's available
// memory is below it.
func (m *Manager) ReclaimLoop(ctx context.Context) {
	tick := time.NewTicker(reclaimInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		m.reclaimOnce(ctx)
	}
}

// reclaimCandidate is a workspace a reclaim pass may squeeze and the MiB the
// host is expected to get back from it.
type reclaimCandidate struct {
	w       store.Workspace
	gainMiB int
}

// reclaimOnce is one pass of ReclaimLoop. It first retries the releases
// that failed, as retryReleases does, and does nothing more when
// Config.ReclaimBelowMiB is 0. While the host's available memory is below
// it, it measures every owner's running workspaces that have a balloon
// device, are held by no action and ended their last squeeze more than
// reclaimRest ago, and squeezes those whose target and gain reach
// reclaimMinMiB, largest gain first, reading the host's available memory
// after each and ending once it is back at or above the threshold. A
// squeeze that freed memory logs a line; a failed measure or squeeze logs a
// warning and the pass goes on. A squeeze refused with ErrBusy or ErrState,
// a row held or stopped since the list or a squeeze an action displaced,
// and a failed measure or squeeze of a row that is gone, stopped or held
// once it failed, are skipped without a word, and ctx ending ends the pass.
// The pass also forgets the squeezes of workspaces that are gone.
func (m *Manager) reclaimOnce(ctx context.Context) {
	m.retryReleases(ctx)
	below := m.cfg.ReclaimBelowMiB
	if below == 0 {
		return
	}
	_, avail, err := m.cfg.HostMemory()
	if err != nil {
		slog.Warn("reclaim memory: read host memory", "err", err)
		return
	}
	if avail >= below {
		return
	}
	rows, err := m.st.List(ctx, 0, true)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("reclaim memory: list", "err", err)
		}
		return
	}
	m.forgetSqueezes(rows)
	var queue []reclaimCandidate
	for _, w := range rows {
		if ctx.Err() != nil {
			return
		}
		if w.State != store.StateRunning || !w.Balloon || m.held(w.OwnerUID, w.Name) || m.resting(w.ID) {
			continue
		}
		ms, err := m.measure(ctx, w)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if !m.noLongerCandidate(ctx, w) {
				slog.Warn("reclaim memory: measure", "workspace", w.ID, "name", w.Name, "err", err)
			}
			continue
		}
		if ms.targetMiB >= reclaimMinMiB && ms.gainMiB >= reclaimMinMiB {
			queue = append(queue, reclaimCandidate{w: w, gainMiB: ms.gainMiB})
		}
	}
	slices.SortStableFunc(queue, func(a, b reclaimCandidate) int { return cmp.Compare(b.gainMiB, a.gainMiB) })
	for _, c := range queue {
		freed, reclaimed, err := m.squeeze(ctx, c.w, false)
		switch {
		case ctx.Err() != nil:
			return // a squeeze in flight released its balloon on the way out
		case errors.Is(err, ErrBusy), errors.Is(err, ErrState):
			continue // no longer a candidate
		case err != nil:
			if m.noLongerCandidate(ctx, c.w) {
				continue
			}
			slog.Warn("reclaim memory: squeeze", "workspace", c.w.ID, "name", c.w.Name, "err", err)
		}
		_, avail, herr := m.cfg.HostMemory()
		if herr != nil {
			slog.Warn("reclaim memory: read host memory", "err", herr)
			return
		}
		if err == nil && reclaimed && freed > 0 {
			slog.Info("reclaimed memory", "workspace", c.w.ID, "name", c.w.Name, "freed_mib", freed, "host_available_mib", avail)
		}
		if avail >= below {
			return
		}
	}
}

// noLongerCandidate reports whether w, re-read after a failed measure or
// squeeze, is no longer a workspace the pass would squeeze: its row is gone
// or not running, or an action holds it. A failed re-read reports false, so
// that the pass warns about the first failure.
func (m *Manager) noLongerCandidate(ctx context.Context, w store.Workspace) bool {
	cur, err := m.st.GetByID(ctx, w.ID)
	if errors.Is(err, store.ErrNotFound) {
		return true
	}
	if err != nil {
		return false
	}
	return cur.State != store.StateRunning || m.held(cur.OwnerUID, cur.Name)
}

// retryReleases patches back to 0, each patch bounded by configureTimeout,
// the balloon of every workspace in m.unreleased, whose squeeze failed to
// release it. It takes no squeeze registration, since a patch to 0 is safe
// beside anything. A workspace leaves the set once its patch succeeds, or
// with no call at all once its row is gone, is not running or has no
// balloon device. A failed retry logs a warning and stays for the next pass,
// and so, with no call, does a workspace whose VM a suspend or a snapshot
// has paused, since either may resume the VM as it is.
func (m *Manager) retryReleases(ctx context.Context) {
	m.mu.Lock()
	pending := maps.Clone(m.unreleased)
	m.mu.Unlock()
	for _, id := range slices.Sorted(maps.Keys(pending)) {
		if ctx.Err() != nil {
			return
		}
		w, err := m.st.GetByID(ctx, id)
		switch {
		case errors.Is(err, store.ErrNotFound), err == nil && !w.Balloon:
		case err != nil:
			if ctx.Err() == nil {
				slog.Warn("reclaim memory: release balloon", "workspace", id, "err", err)
			}
			continue
		case w.State == store.StateSuspending, w.State == store.StateSnapshotting:
			continue // paused: the VM may run again as it is
		case w.State == store.StateRunning:
			if err := m.patchBalloonZero(ctx, w); err != nil {
				if ctx.Err() == nil {
					slog.Warn("reclaim memory: release balloon", "workspace", id, "name", w.Name, "err", err)
				}
				continue
			}
		}
		m.mu.Lock()
		if m.unreleased[id].Equal(pending[id]) { // not failed again since
			delete(m.unreleased, id)
		}
		m.mu.Unlock()
	}
}

// resting reports whether the workspace with id ended a squeeze that patched
// its balloon no more than reclaimRest ago.
func (m *Manager) resting(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	end, ok := m.squeezed[id]
	return ok && time.Since(end) <= reclaimRest
}

// forgetSqueezes drops from m.squeezed every workspace that is not among
// rows, the rows of every owner, so that it does not grow with deleted
// workspaces.
func (m *Manager) forgetSqueezes(rows []store.Workspace) {
	ids := make(map[string]bool, len(rows))
	for _, w := range rows {
		ids[w.ID] = true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for id := range m.squeezed {
		if !ids[id] {
			delete(m.squeezed, id)
		}
	}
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

// measurement is what measure read of a VM: the client of its Firecracker
// API, the main process of its unit, that process's anonymous resident
// memory in MiB, and the target and gain planSqueeze gives.
type measurement struct {
	client             *fcapi.Client
	pid                int
	hostMiB            int
	targetMiB, gainMiB int
}

// measure reads w's VM under one bound of configureTimeout: the main process
// of its unit, the anonymous resident memory of that process in MiB, and its
// balloon's statistics. A unit without a main process fails as "unit has no
// main process" before any memory is read; a failed read is reported as
// boundErr gives it.
func (m *Manager) measure(ctx context.Context, w store.Workspace) (measurement, error) {
	rctx, cancel := context.WithTimeout(ctx, configureTimeout)
	defer cancel()
	pid, hostMiB, err := m.hostMemory(rctx, w)
	if err != nil {
		return measurement{}, boundErr(ctx, rctx, "read host memory", err)
	}
	client, err := m.apiClient(w)
	if err != nil {
		return measurement{}, err
	}
	st, err := client.GetBalloonStats(rctx)
	if err != nil {
		return measurement{}, boundErr(ctx, rctx, "read balloon statistics", err)
	}
	ms := measurement{client: client, pid: pid, hostMiB: hostMiB}
	ms.targetMiB, ms.gainMiB = planSqueeze(w.MemoryMiB, hostMiB, st)
	return ms, nil
}

// hostMemory returns the main process of w's unit and that process's
// anonymous resident memory in MiB. A unit without a main process fails as
// "unit has no main process" before any memory is read.
func (m *Manager) hostMemory(ctx context.Context, w store.Workspace) (pid, hostMiB int, err error) {
	status, err := vmunit.GetStatus(ctx, m.cfg.NewRunner(nil), vmunit.UnitName(w.ID))
	if err != nil {
		return 0, 0, err
	}
	if status.MainPID == 0 {
		return 0, 0, errors.New("unit has no main process")
	}
	hostMiB, err = m.cfg.ProcessMemory(status.MainPID)
	if err != nil {
		return 0, 0, err
	}
	return status.MainPID, hostMiB, nil
}

// boundErr returns the error for a read of what that failed with err under
// rctx, a bound of configureTimeout on ctx: ctx's own error when ctx ended,
// a deadline error naming what when the bound ran out first, and err
// otherwise. The caller calls it before it cancels rctx.
func boundErr(ctx, rctx context.Context, what string, err error) error {
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case rctx.Err() != nil:
		return fmt.Errorf("%s: %w", what, rctx.Err())
	}
	return err
}

// apiClient returns the client of the Firecracker API of w's VM.
func (m *Manager) apiClient(w store.Workspace) (*fcapi.Client, error) {
	jail, err := vmm.JailFor(m.jailConfig(w))
	if err != nil {
		return nil, err
	}
	return fcapi.New(m.cfg.APISocket(jail)), nil
}

// memoryOf reads what the host holds for w's VM: the host figure, whether
// the VM has a balloon device and, for one with it whose guest has reported
// its statistics, the guest's figures from them. It is nil for a row that is
// not running, and nil with a warning logged when a figure cannot be read,
// the reads running out of their bound of configureTimeout included. It only
// reads: it takes neither the workspace lock nor a squeeze registration and
// never patches the balloon.
func (m *Manager) memoryOf(ctx context.Context, w store.Workspace) *api.Memory {
	if w.State != store.StateRunning {
		return nil
	}
	mem, err := m.readMemory(ctx, w)
	if err != nil {
		slog.Warn("read memory", "workspace", w.ID, "err", err)
		return nil
	}
	return mem
}

// readMemory reads the figures memoryOf reports for w's VM under one bound
// of configureTimeout, a failed read reported as boundErr gives it.
func (m *Manager) readMemory(ctx context.Context, w store.Workspace) (*api.Memory, error) {
	rctx, cancel := context.WithTimeout(ctx, configureTimeout)
	defer cancel()
	_, hostMiB, err := m.hostMemory(rctx, w)
	if err != nil {
		return nil, boundErr(ctx, rctx, "read host memory", err)
	}
	mem := &api.Memory{HostMiB: hostMiB, Balloon: w.Balloon}
	if !w.Balloon {
		return mem, nil
	}
	client, err := m.apiClient(w)
	if err != nil {
		return nil, err
	}
	st, err := client.GetBalloonStats(rctx)
	if err != nil {
		return nil, boundErr(ctx, rctx, "read balloon statistics", err)
	}
	if st.TotalMemory == 0 {
		return mem, nil // no report yet, or a guest without the driver
	}
	mem.GuestTotalMiB = api.Int(st.TotalMiB())
	mem.GuestAvailableMiB = api.Int(st.AvailableMiB())
	mem.GuestCacheMiB = api.Int(st.CachesMiB())
	mem.GuestFreeMiB = api.Int(st.FreeMiB())
	return mem, nil
}

// squeeze returns w's cold guest cache to the host: it inflates the balloon
// to the target measure gives, waits up to reclaimInflateTimeout for the
// balloon to reach it, and always patches it back to 0, detached from ctx,
// then reports the MiB the host figure fell by, never below 0, and whether
// it patched the balloon at all. A target or gain under reclaimMinMiB leaves
// the balloon alone. It runs without the workspace lock: it registers itself
// for the workspace instead, failing with ErrBusy while an action holds the
// workspace, and with ErrState once the row is no longer running or has no
// balloon device; while another squeeze is registered it waits for that one
// when wait is set, and fails with ErrBusy otherwise. A failed Firecracker
// call is returned after the patch back to 0, and so is ctx's error when ctx
// ends during the inflation; a squeeze that settleSqueeze cancels, an action
// displacing it, fails with ErrBusy instead, after the patch back to 0 when
// it inflated. A read or the inflating patch that runs out of its bound of
// configureTimeout fails with a deadline error naming it. A failed patch back
// to 0 is joined to the error and records w in m.unreleased for ReclaimLoop
// to retry.
func (m *Manager) squeeze(ctx context.Context, w store.Workspace, wait bool) (freedMiB int, reclaimed bool, err error) {
	sctx, release, err := m.registerSqueeze(ctx, w, wait)
	if err != nil {
		return 0, false, err
	}
	defer release()
	cur, err := m.st.GetByID(sctx, w.ID)
	if err != nil {
		return 0, false, displaced(ctx, sctx, w.Name, err)
	}
	w = cur
	if w.State != store.StateRunning {
		return 0, false, stateError(w.State)
	}
	if !w.Balloon {
		return 0, false, fmt.Errorf("%w: no balloon device: stop and start %s", ErrState, w.Name)
	}
	ms, err := m.measure(sctx, w)
	if err != nil {
		return 0, false, displaced(ctx, sctx, w.Name, err)
	}
	if ms.targetMiB < reclaimMinMiB || ms.gainMiB < reclaimMinMiB {
		return 0, false, nil
	}

	err = displaced(ctx, sctx, w.Name, inflate(sctx, ms.client, ms.targetMiB))
	relCtx, cancel := context.WithTimeout(context.WithoutCancel(sctx), configureTimeout)
	rerr := ms.client.PatchBalloon(relCtx, 0)
	cancel()
	if rerr != nil {
		err = errors.Join(err, fmt.Errorf("release balloon: %w", rerr))
	}
	m.mu.Lock()
	now := time.Now()
	m.squeezed[w.ID] = now
	if rerr != nil {
		m.unreleased[w.ID] = now
	} else {
		delete(m.unreleased, w.ID)
	}
	m.mu.Unlock()
	if err != nil {
		return 0, true, err
	}

	after, err := m.cfg.ProcessMemory(ms.pid)
	if err != nil {
		return 0, true, err
	}
	return max(0, ms.hostMiB-after), true, nil
}

// displaced returns ErrBusy for the workspace name, as lock words it, when
// err is not nil because settleSqueeze cancelled sctx, a squeeze's
// registration, while ctx, its caller's, is still live, and err otherwise.
func displaced(ctx, sctx context.Context, name string, err error) error {
	if err != nil && sctx.Err() != nil && ctx.Err() == nil {
		return fmt.Errorf("%w: %s", ErrBusy, name)
	}
	return err
}

// inflate patches client's balloon to targetMiB, the patch bounded by
// configureTimeout, and polls its statistics every reclaimPoll until the
// balloon reaches the target or reclaimInflateTimeout runs out, which is not
// an error. It returns ctx's error when ctx ends first, a deadline error when
// the patch runs out of its bound, and a failed call's otherwise.
func inflate(ctx context.Context, client *fcapi.Client, targetMiB int) error {
	pctx, cancel := context.WithTimeout(ctx, configureTimeout)
	err := client.PatchBalloon(pctx, targetMiB)
	if err != nil {
		err = boundErr(ctx, pctx, "inflate balloon", err)
	}
	cancel()
	if err != nil {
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
	if err := m.patchBalloonZero(ctx, w); err != nil {
		slog.Warn("reset balloon", "workspace", w.ID, "err", err)
	}
}

// patchBalloonZero patches the balloon of w's VM to 0, waiting at most
// configureTimeout.
func (m *Manager) patchBalloonZero(ctx context.Context, w store.Workspace) error {
	client, err := m.apiClient(w)
	if err != nil {
		return err
	}
	pctx, cancel := context.WithTimeout(ctx, configureTimeout)
	defer cancel()
	return client.PatchBalloon(pctx, 0)
}
