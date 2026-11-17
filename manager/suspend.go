package manager

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/guest"
	"github.com/kenaucly/hvm/internal/run"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm"
	"github.com/kenaucly/hvm/vmm/fcapi"
	"github.com/kenaucly/hvm/vmunit"
	"golang.org/x/sys/unix"
)

// snapshotTimeout bounds the snapshot create for a VM of memoryMiB: 60 s plus
// 10 s per GiB of memory, rounded up, since the memory file is written and
// fsynced at disk speed. A variable only so that tests can shorten it.
var snapshotTimeout = func(memoryMiB int) time.Duration {
	return 60*time.Second + time.Duration(snapshotGiB(memoryMiB))*10*time.Second
}

// Suspend snapshots ownerUID's running workspace called name to
// <dir>/snapshot and returns it suspended, which it is once the guest
// flushed its filesystems and froze its data mount, Firecracker paused the
// VM and wrote its state and memory, the two files left the jail and the row
// recorded the Firecracker version and host kernel release that took them,
// all while the VM was paused, and then the VM was killed and cleaned up.
// The checks run in this order: a workspace in any other state fails with
// ErrState; one whose snapshot would take its owner past
// Quota.SnapshotGiB fails with ErrQuota. In these cases nothing is touched
// but a squeeze of a running workspace, which is cancelled and waited for
// until its balloon is back at 0 before the quota is checked.
// Once the workspace is recorded suspending, the suspend runs to the end
// even if ctx is cancelled. A failed freeze leaves the workspace running as
// it was, after a best-effort thaw, and fails as "freeze: <message>". A
// failed pause, create, move or column write removes the partial files,
// resumes the VM in place if it was paused, thaws the guest and leaves the
// workspace running with the error, prefixed by its stage, returned; if the
// resume or the thaw fails, the VM is killed and cleaned up and the
// workspace left stopped with the errors as its last error, and the error is
// returned. A unit still active after the kill, or whose status cannot be
// read by then, fails with ErrStuck as in Stop: the snapshot is removed and
// its columns cleared, and the workspace is recorded stopped with last error
// "still active after kill", its jail and tap left in place for the operator.
func (m *Manager) Suspend(ctx context.Context, ownerUID int, name string) (api.Workspace, error) {
	unlock, err := m.lock(ownerUID, name)
	if err != nil {
		return api.Workspace{}, err
	}
	defer unlock()
	w, err := m.st.Get(ctx, ownerUID, name)
	if err != nil {
		return api.Workspace{}, err
	}
	if w.State != store.StateRunning {
		return api.Workspace{}, stateError(w.State)
	}
	m.settleSqueeze(ownerUID, name)
	jc := m.jailConfig(w)
	jail, err := vmm.JailFor(jc)
	if err != nil {
		return api.Workspace{}, fmt.Errorf("suspend: %w", err)
	}
	if err := m.reserveSnapshot(ctx, w); err != nil {
		return api.Workspace{}, err
	}

	// Detach from the request: a client that goes away must not leave a
	// paused VM or a frozen data mount behind, and the row says suspending
	// so only this call can move it on.
	bg := context.WithoutCancel(ctx)
	r := m.cfg.NewRunner(nil)
	path, owner := m.cfg.VsockSocket(jail, jc.UID)
	if err := guest.Freeze(bg, path, owner, freezeRequest(w)); err != nil {
		// The agent may have frozen the mount and then missed the reply
		// deadline in the sync, so thaw it anyway.
		if terr := guest.Thaw(bg, path, owner, thawRequest(w)); terr != nil {
			slog.Warn("thaw after a failed freeze", "workspace", w.ID, "err", terr)
		}
		err = fmt.Errorf("freeze: %w", err)
		return api.Workspace{}, errors.Join(err, m.st.SetState(bg, w.ID, store.StateRunning, ""))
	}

	client := fcapi.New(m.cfg.APISocket(jail))
	pauseCtx, cancel := context.WithTimeout(bg, configureTimeout)
	err = client.PatchVMState(pauseCtx, fcapi.StatePaused)
	cancel()
	if err != nil {
		return api.Workspace{}, m.abandonSuspend(bg, r, w, jail, client, false, fmt.Errorf("pause: %w", err))
	}
	if err := createSnapshot(bg, client, jail, jc, w.MemoryMiB); err != nil {
		return api.Workspace{}, m.abandonSuspend(bg, r, w, jail, client, true, fmt.Errorf("snapshot: %w", err))
	}
	// Firecracker has written, synced and closed both files and touches
	// them no more, so they leave the jail while the VM is still paused
	// and can be resumed in place should the move fail.
	if err := m.keepSnapshot(bg, jail, w); err != nil {
		return api.Workspace{}, m.abandonSuspend(bg, r, w, jail, client, true, fmt.Errorf("keep snapshot: %w", err))
	}

	// The snapshot is kept; Firecracker has no cleaner exit than the kill.
	unit := vmunit.UnitName(w.ID)
	if st, err := killAndWait(bg, r, unit); err != nil || st.Active {
		stuck := fmt.Errorf("suspend: %s: %w", unit, ErrStuck)
		if err != nil {
			stuck = fmt.Errorf("suspend: %s: %w: unit status: %w", unit, ErrStuck, err)
		}
		slog.Warn("workspace unit outlived its kill; leaving its jail and tap", "workspace", w.ID, "err", stuck)
		// A stopped row keeps no snapshot.
		return api.Workspace{}, errors.Join(stuck, m.dropSnapshot(bg, w), m.keepStuck(bg, r, w))
	}
	m.cleanup(bg, w)
	if err := m.st.SetState(bg, w.ID, store.StateSuspended, ""); err != nil {
		return api.Workspace{}, err
	}
	w, err = m.st.GetByID(bg, w.ID)
	if err != nil {
		return api.Workspace{}, err
	}
	return m.toAPI(bg, w), nil
}

// reserveSnapshot checks w's snapshot against its owner's quota and records
// w suspending, both under createMu, so that the suspending row holds its
// place in the quota against a concurrent Suspend by the same owner.
func (m *Manager) reserveSnapshot(ctx context.Context, w store.Workspace) error {
	m.createMu.Lock()
	defer m.createMu.Unlock()
	if err := m.checkSnapshotQuota(ctx, w, snapshotGiB(w.MemoryMiB)); err != nil {
		return err
	}
	return m.st.SetState(ctx, w.ID, store.StateSuspending, "")
}

// createSnapshot makes the jail's root/snapshot for the VM's uid and asks
// client, whose VM is paused, for a full snapshot into it, bounded by
// snapshotTimeout(memoryMiB).
func createSnapshot(ctx context.Context, client *fcapi.Client, jail *vmm.Jail, jc vmm.JailConfig, memoryMiB int) error {
	if err := vmm.PrepareSnapshotDir(jail, jc.UID, jc.GID); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, snapshotTimeout(memoryMiB))
	defer cancel()
	return client.CreateSnapshot(ctx, fcapi.SnapshotCreate{
		SnapshotType: "Full",
		SnapshotPath: vmm.SnapshotStateInJail,
		MemFilePath:  vmm.SnapshotMemoryInJail,
	})
}

// keepSnapshot moves the snapshot out of w's jail into <dir>/snapshot and
// then records the Firecracker version and host kernel release that took it,
// so that a failure of either leaves the row's snapshot columns empty.
func (m *Manager) keepSnapshot(ctx context.Context, jail *vmm.Jail, w store.Workspace) error {
	if err := vmm.TakeSnapshot(jail, m.dir(w.ID)); err != nil {
		return err
	}
	return m.st.SetSnapshot(ctx, w.ID, m.cfg.FirecrackerVersion, kernelRelease())
}

// abandonSuspend undoes a suspend of w that failed with cause after the
// freeze and before the kill, the snapshot columns being still empty. It
// removes the partial snapshot files in the jail and in <dir>, resumes the VM
// through client if paused is set, and thaws the guest. When both succeed w
// is recorded running with an empty last error and cause is returned.
// Otherwise the VM is killed and cleaned up, w is recorded stopped with cause
// and the second error on one line, separated by "; ", as its last error, and
// the two errors joined are returned. The thaw is not sent after a failed
// resume: a paused guest cannot answer it, and the VM is killed either way.
func (m *Manager) abandonSuspend(ctx context.Context, r run.Runner, w store.Workspace, jail *vmm.Jail, client *fcapi.Client, paused bool, cause error) error {
	m.removeSnapshotFiles(w, jail)
	var err error
	if paused {
		resumeCtx, cancel := context.WithTimeout(ctx, configureTimeout)
		if rerr := client.PatchVMState(resumeCtx, fcapi.StateResumed); rerr != nil {
			err = fmt.Errorf("resume: %w", rerr)
		}
		cancel()
	}
	if err == nil {
		path, owner := m.cfg.VsockSocket(jail, m.jailConfig(w).UID)
		if terr := guest.Thaw(ctx, path, owner, thawRequest(w)); terr != nil {
			err = fmt.Errorf("thaw: %w", terr)
		}
	}
	if err == nil {
		return errors.Join(cause, m.st.SetState(ctx, w.ID, store.StateRunning, ""))
	}
	slog.Warn("suspend could not resume the workspace; killing it", "workspace", w.ID, "err", err)
	_, _ = killAndWait(ctx, r, vmunit.UnitName(w.ID))
	m.cleanup(ctx, w)
	joined := errors.Join(cause, err)
	return errors.Join(joined, m.st.SetState(ctx, w.ID, store.StateStopped, oneLine(joined)))
}

// removeSnapshotFiles removes whatever a suspend of w left in its jail's
// root/snapshot and in <dir>/snapshot, logging any error.
func (m *Manager) removeSnapshotFiles(w store.Workspace, jail *vmm.Jail) {
	for _, d := range []string{
		filepath.Join(jail.Root, filepath.Dir(vmm.SnapshotStateInJail)),
		vmm.SnapshotDir(m.dir(w.ID)),
	} {
		if err := os.RemoveAll(d); err != nil {
			slog.Warn("remove partial snapshot", "workspace", w.ID, "path", d, "err", err)
		}
	}
}

// kernelRelease returns the host kernel's release string from uname(2), or
// "unknown" when uname fails.
func kernelRelease() string {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		return "unknown"
	}
	return unix.ByteSliceToString(u.Release[:])
}

// freezeRequest builds the Freeze for w: its data mount's path when it has
// one, else no path, the root filesystem being flushed but never frozen.
func freezeRequest(w store.Workspace) wire.Freeze {
	return wire.Freeze{Paths: dataPaths(w)}
}

// thawRequest builds the Thaw that undoes freezeRequest(w), with the host's
// time now, so that a guest whose clock stood still while it was paused or
// suspended steps it forward. thawLoop sets the time again at every attempt.
func thawRequest(w store.Workspace) wire.Thaw {
	return wire.Thaw{Paths: dataPaths(w), Now: time.Now().UnixNano()}
}

// dataPaths returns w's data mount path as a list, nil when w has no data
// disk.
func dataPaths(w store.Workspace) []string {
	if !hasData(w) {
		return nil
	}
	return []string{w.DataMount}
}

// hasSnapshot reports whether w's row records a snapshot.
func hasSnapshot(w store.Workspace) bool { return w.SnapshotFirecracker != "" }

// snapshotComplete reports whether w's suspend got as far as recording its
// snapshot: both snapshot columns are set and both files under
// <dir>/snapshot are regular files. keepSnapshot sets the columns only after
// both files left the jail, and the VM was paused before the create and
// never resumed, so the snapshot is whole and the guest has not run since.
func (m *Manager) snapshotComplete(w store.Workspace) bool {
	if w.SnapshotFirecracker == "" || w.SnapshotKernel == "" {
		return false
	}
	state, memory := vmm.SnapshotFiles(m.dir(w.ID))
	for _, p := range []string{state, memory} {
		if info, err := os.Lstat(p); err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}

// dropSnapshot removes w's <dir>/snapshot and clears its snapshot columns.
// A removal error is logged and otherwise ignored, as cleanup does; the
// store's error is returned.
func (m *Manager) dropSnapshot(ctx context.Context, w store.Workspace) error {
	dir := vmm.SnapshotDir(m.dir(w.ID))
	if err := os.RemoveAll(dir); err != nil {
		slog.Warn("remove workspace snapshot", "workspace", w.ID, "path", dir, "err", err)
	}
	return m.st.SetSnapshot(ctx, w.ID, "", "")
}

// discard drops the snapshot of w, a suspended workspace whose lock the
// caller holds, records it stopped with an empty last error and returns the
// updated record. There is no unit to signal: a suspended workspace has none.
// It runs to the end even if ctx is cancelled, as stop does.
func (m *Manager) discard(ctx context.Context, w store.Workspace) (store.Workspace, error) {
	ctx = context.WithoutCancel(ctx)
	if err := m.dropSnapshot(ctx, w); err != nil {
		return w, err
	}
	if err := m.st.SetState(ctx, w.ID, store.StateStopped, ""); err != nil {
		return w, err
	}
	return m.st.GetByID(ctx, w.ID)
}
