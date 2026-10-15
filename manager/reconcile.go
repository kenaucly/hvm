package manager

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/kenaucly/hvm/guest"
	"github.com/kenaucly/hvm/internal/run"
	"github.com/kenaucly/hvm/network"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm"
	"github.com/kenaucly/hvm/vmm/fcapi"
	"github.com/kenaucly/hvm/vmunit"
)

// instanceInfoTimeout bounds Reconcile's question to a surviving VM's API.
const instanceInfoTimeout = 2 * time.Second

// Reconcile brings every workspace that is not stopped back in step with the
// host; hvmd runs it once at startup, before it accepts requests. A suspended
// row is left alone without a look at its unit, which it does not have; this
// includes the rows found after a host reboot. A running or stopping row
// whose unit is still active and whose VM reports Running is adopted as
// running and nothing else is touched. A suspending row whose two snapshot
// columns are set and whose two snapshot files exist completed its suspend
// up to the kill: its unit is killed if still active, it is cleaned up and
// recorded suspended with an empty last error, its snapshot kept. A starting
// row with a snapshot is an interrupted resume: if its unit is active and its
// VM reports Not started, the guest never ran, so it is killed, cleaned up
// and recorded suspended with last error "interrupted before restore", its
// snapshot kept. A snapshotting row whose unit is active is an interrupted
// take: if its VM reports Paused, it is resumed in place; if it reports
// Running, the pause never happened or was undone; either way its guest is
// thawed best effort, since the take may have frozen its data mount, and it
// is adopted as running. Every other row is killed if
// its unit is still active, cleaned up and recorded stopped with the reason
// as its last error: "interrupted during suspend" for any other suspending
// row, whatever its VM reports, since the snapshot may be partial,
// "interrupted during restore" for any other resume, since the guest may
// have written to its disks, and "interrupted during snapshot" for any
// other snapshotting row; a suspending or snapshotting row without a unit
// records "unit not found after restart". The snapshot of a suspending or
// resuming row recorded stopped is removed and its columns cleared. A unit
// that outlives the kill is left with its jail and tap, and its row is
// recorded stopped with last error "still active after kill", its snapshot
// removed first. Once the rows are done, every creating labelled snapshot,
// which an interrupted take left, is deleted with its directory, and every
// directory under <DataDir>/snapshots without a row is removed, each logged
// as "dropping interrupted snapshot"; the copies an interrupted restore left
// beside the disks of a stopped workspace are removed. Reconcile returns
// only the store's error listing the rows; a failure on one row, or in the
// sweep, is logged and the rest is tried.
func (m *Manager) Reconcile(ctx context.Context) error {
	rows, err := m.st.NotStopped(ctx)
	if err != nil {
		return err
	}
	for _, w := range rows {
		m.reconcile(ctx, w)
	}
	m.sweepSnapshots(ctx)
	return nil
}

// restoreLeftovers are the names under vms/<id>/ that a restore, or the
// fscopy.Clone under it, writes before renaming its copies into place.
var restoreLeftovers = []string{"rootfs.ext4.new", "rootfs.ext4.new.tmp", "data.ext4.new", "data.ext4.new.tmp"}

// sweepSnapshots removes what an interrupted take or restore left: the
// restoreLeftovers of every stopped workspace, every creating snapshot row
// with its directory and every directory under <DataDir>/snapshots without
// a row. It logs every failure and goes on.
func (m *Manager) sweepSnapshots(ctx context.Context) {
	rows, err := m.st.List(ctx, 0, true)
	if err != nil {
		slog.Warn("reconcile snapshots: list workspaces", "err", err)
	}
	for _, w := range rows {
		if w.State != store.StateStopped {
			continue
		}
		for _, name := range restoreLeftovers {
			path := filepath.Join(m.dir(w.ID), name)
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				slog.Warn("reconcile workspace: remove restore leftover", "workspace", w.ID, "path", path, "err", err)
			}
		}
	}

	snapshots, err := m.st.ListSnapshots(ctx, 0, true)
	if err != nil {
		slog.Warn("reconcile snapshots: list", "err", err)
		return
	}
	known := make(map[string]bool, len(snapshots))
	for _, sn := range snapshots {
		if sn.State != store.SnapshotStateCreating {
			known[sn.ID] = true
			continue
		}
		slog.Info("dropping interrupted snapshot", "snapshot", sn.ID, "label", sn.Label, "owner", sn.OwnerUID)
		if err := m.discardSnapshot(ctx, sn); err != nil {
			slog.Warn("reconcile snapshots: delete", "snapshot", sn.ID, "err", err)
		}
	}
	root := filepath.Join(m.cfg.DataDir, "snapshots")
	entries, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("reconcile snapshots: read directory", "path", root, "err", err)
	}
	for _, e := range entries {
		if known[e.Name()] {
			continue
		}
		slog.Info("dropping interrupted snapshot", "snapshot", e.Name())
		if err := os.RemoveAll(filepath.Join(root, e.Name())); err != nil {
			slog.Warn("reconcile snapshots: remove", "snapshot", e.Name(), "err", err)
		}
	}
}

// reconcile is Reconcile for one row, logging every failure.
func (m *Manager) reconcile(ctx context.Context, w store.Workspace) {
	unlock, err := m.lock(w.OwnerUID, w.Name)
	if err != nil {
		slog.Warn("reconcile workspace", "workspace", w.ID, "err", err)
		return
	}
	defer unlock()
	if w.State == store.StateSuspended {
		slog.Debug("reconcile workspace: suspended, left alone", "workspace", w.ID)
		return
	}
	r := m.cfg.NewRunner(nil)
	unit := vmunit.UnitName(w.ID)
	status, err := vmunit.GetStatus(ctx, r, unit)
	if err != nil {
		slog.Warn("reconcile workspace: read unit status", "workspace", w.ID, "unit", unit, "err", err)
		return
	}

	// Whatever is decided below, finish it: a half-reconciled row is what
	// Reconcile exists to repair.
	bg := context.WithoutCancel(ctx)
	resume := w.State == store.StateStarting && hasSnapshot(w)
	// A suspending row whose snapshot was recorded lacked only the kill and
	// the cleanup: the files are whole and the guest has not run since.
	suspended := w.State == store.StateSuspending && m.snapshotComplete(w)
	// An incomplete suspending row's snapshot may be partial and a resumed
	// guest may have written to its disks, so either row's snapshot goes
	// unless the row is recorded suspended.
	snapshot := resume || w.State == store.StateSuspending
	next := store.StateStopped
	var lastErr string
	switch {
	case status.Active:
		switch {
		case suspended:
			next = store.StateSuspended
		case w.State == store.StateSuspending:
			lastErr = "interrupted during suspend"
		case resume:
			if state, err := m.instanceState(ctx, w); err == nil && state == "Not started" {
				next, lastErr = store.StateSuspended, "interrupted before restore"
			} else {
				lastErr = "interrupted during restore"
			}
		case w.State == store.StateSnapshotting:
			if m.reconcileSnapshotting(ctx, bg, r, w) {
				return
			}
			lastErr = "interrupted during snapshot"
		default:
			state, err := m.instanceState(ctx, w)
			switch {
			case err == nil && state == "Running" &&
				(w.State == store.StateRunning || w.State == store.StateStopping):
				m.adopt(bg, r, w)
				return
			case w.State == store.StateStarting:
				lastErr = "interrupted before configure"
			case err == nil && (state == "Not started" || state == "Paused"):
				lastErr = "interrupted before configure"
			default:
				if err == nil {
					err = fmt.Errorf("unexpected instance state %q", state)
				}
				slog.Warn("reconcile workspace: instance info", "workspace", w.ID, "err", err)
				lastErr = "api socket unreachable"
			}
		}
		// Wait for the unit to die so cleanup's reset-failed can unload it.
		if st, err := killAndWait(bg, r, unit); err != nil || st.Active {
			slog.Warn("reconcile workspace: unit outlived its kill; leaving its jail and tap",
				"workspace", w.ID, "unit", unit, "status_err", err)
			if snapshot {
				m.reconcileDropSnapshot(bg, w)
			}
			if err := m.keepStuck(bg, r, w); err != nil {
				slog.Warn("reconcile workspace: record stopped", "workspace", w.ID, "err", err)
				return
			}
			slog.Info("reconcile workspace: recorded stopped", "workspace", w.ID, "name", w.Name, "owner", w.OwnerUID, "last_error", stuckLastError)
			return
		}
	case suspended:
		next = store.StateSuspended
	case resume:
		lastErr = "interrupted during restore"
	case status.Loaded && w.State == store.StateSuspending:
		lastErr = "interrupted during suspend"
	case status.Loaded && w.State == store.StateSnapshotting:
		lastErr = "interrupted during snapshot"
	case status.Loaded:
		lastErr = lastError(status)
	default:
		lastErr = "unit not found after restart"
	}
	m.cleanup(bg, w)
	if snapshot && next == store.StateStopped {
		m.reconcileDropSnapshot(bg, w)
	}
	if err := m.st.SetState(bg, w.ID, next, lastErr); err != nil {
		slog.Warn("reconcile workspace: record "+next, "workspace", w.ID, "err", err)
		return
	}
	slog.Info("reconcile workspace: recorded "+next, "workspace", w.ID, "name", w.Name, "owner", w.OwnerUID, "last_error", lastErr)
}

// adopt records w, whose VM was found running, running with an empty last
// error and makes sure the network policy admits its owner.
func (m *Manager) adopt(ctx context.Context, r run.Runner, w store.Workspace) {
	if err := m.st.SetState(ctx, w.ID, store.StateRunning, ""); err != nil {
		slog.Warn("reconcile workspace: adopt", "workspace", w.ID, "err", err)
		return
	}
	// The policy outlives hvmd, but not a host upgraded from an hvmd
	// without it; re-applying it is idempotent.
	if err := m.allowOwner(ctx, r, w); err != nil {
		slog.Warn("reconcile workspace: network policy", "workspace", w.ID, "err", err)
	}
	slog.Info("reconcile workspace: adopted running", "workspace", w.ID, "name", w.Name, "owner", w.OwnerUID)
}

// reconcileSnapshotting handles a snapshotting row w whose unit is active:
// a VM that reports Paused is resumed in place, one that reports Running is
// left running, then the guest is thawed best effort, w is adopted and true
// is returned. Any other answer, none or a failed resume is logged and false
// is returned, for the caller to kill the unit. bg is ctx without its
// cancellation.
func (m *Manager) reconcileSnapshotting(ctx, bg context.Context, r run.Runner, w store.Workspace) bool {
	state, err := m.instanceState(ctx, w)
	switch {
	case err == nil && state == "Paused":
		if err := m.resumeInPlace(bg, w); err != nil {
			slog.Warn("reconcile workspace: resume after snapshot", "workspace", w.ID, "err", err)
			return false
		}
	case err == nil && state == "Running":
	default:
		if err == nil {
			err = fmt.Errorf("unexpected instance state %q", state)
		}
		slog.Warn("reconcile workspace: instance info", "workspace", w.ID, "err", err)
		return false
	}
	m.thawAfterSnapshot(bg, w)
	m.adopt(bg, r, w)
	return true
}

// resumeInPlace resumes w's VM, paused for a take's copy, waiting at most
// configureTimeout, and fails as "resume: <error>".
func (m *Manager) resumeInPlace(ctx context.Context, w store.Workspace) error {
	jail, err := vmm.JailFor(m.jailConfig(w))
	if err != nil {
		return fmt.Errorf("resume: %w", err)
	}
	resumeCtx, cancel := context.WithTimeout(ctx, configureTimeout)
	defer cancel()
	if err := fcapi.New(m.cfg.APISocket(jail)).PatchVMState(resumeCtx, fcapi.StateResumed); err != nil {
		return fmt.Errorf("resume: %w", err)
	}
	return nil
}

// thawAfterSnapshot thaws the guest of w, whose take may have frozen its
// data mount, best effort: the agent takes a thaw of a mount that is not
// frozen as done, and a failure is logged, the guest running anyway with a
// data mount a reboot thaws.
func (m *Manager) thawAfterSnapshot(ctx context.Context, w store.Workspace) {
	jc := m.jailConfig(w)
	jail, err := vmm.JailFor(jc)
	if err == nil {
		path, owner := m.cfg.VsockSocket(jail, jc.UID)
		err = guest.Thaw(ctx, path, owner, thawRequest(w))
	}
	if err != nil {
		slog.Warn("reconcile workspace: thaw after snapshot", "workspace", w.ID, "err", err)
	}
}

// reconcileDropSnapshot is dropSnapshot for reconcile, which logs the
// store's error and goes on to record the row's state, so that one failed
// column clear never leaves a row suspending or starting.
func (m *Manager) reconcileDropSnapshot(ctx context.Context, w store.Workspace) {
	if err := m.dropSnapshot(ctx, w); err != nil {
		slog.Warn("reconcile workspace: clear snapshot", "workspace", w.ID, "err", err)
	}
}

// allowOwner makes sure the network policy exists and admits w's owner to
// its VM.
func (m *Manager) allowOwner(ctx context.Context, r run.Runner, w store.Workspace) error {
	plan, err := network.PlanFor(w.Idx)
	if err != nil {
		return err
	}
	if err := network.EnsurePolicy(ctx, r); err != nil {
		return err
	}
	return network.AllowOwner(ctx, r, plan, w.OwnerUID)
}

// instanceState asks w's Firecracker for its instance state, waiting at most
// instanceInfoTimeout.
func (m *Manager) instanceState(ctx context.Context, w store.Workspace) (string, error) {
	j, err := vmm.JailFor(m.jailConfig(w))
	if err != nil {
		return "", err
	}
	reqCtx, cancel := context.WithTimeout(ctx, instanceInfoTimeout)
	defer cancel()
	info, err := fcapi.New(m.cfg.APISocket(j)).GetInstanceInfo(reqCtx)
	return info.State, err
}
