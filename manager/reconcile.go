package manager

import (
	"context"
	"fmt"
	"log/slog"
	"time"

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
// snapshot kept. Every other row is killed if its unit is still active,
// cleaned up and recorded stopped with the reason as its last error:
// "interrupted during suspend" for any other suspending row, whatever its VM
// reports, since the snapshot may be partial, and "interrupted during
// restore" for any other resume, since the guest may have written to its
// disks; a suspending row without a unit records "unit not found after
// restart". The snapshot of a suspending or resuming row recorded stopped is
// removed and its columns cleared. A unit that outlives the kill is left with
// its jail and tap, and its row is recorded stopped with last error "still
// active after kill", its snapshot removed first. Reconcile returns only the
// store's error listing the rows; a failure on one row is logged and the next
// row is tried.
func (m *Manager) Reconcile(ctx context.Context) error {
	rows, err := m.st.NotStopped(ctx)
	if err != nil {
		return err
	}
	for _, w := range rows {
		m.reconcile(ctx, w)
	}
	return nil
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
		default:
			state, err := m.instanceState(ctx, w)
			switch {
			case err == nil && state == "Running" &&
				(w.State == store.StateRunning || w.State == store.StateStopping):
				if err := m.st.SetState(bg, w.ID, store.StateRunning, ""); err != nil {
					slog.Warn("reconcile workspace: adopt", "workspace", w.ID, "err", err)
					return
				}
				// The policy outlives hvmd, but not a host upgraded from an
				// hvmd without it; re-applying it is idempotent.
				if err := m.allowOwner(bg, r, w); err != nil {
					slog.Warn("reconcile workspace: network policy", "workspace", w.ID, "err", err)
				}
				slog.Info("reconcile workspace: adopted running", "workspace", w.ID, "name", w.Name, "owner", w.OwnerUID)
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
