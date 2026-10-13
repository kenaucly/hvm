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
// host; hvmd runs it once at startup, before it accepts requests. A row
// whose unit is still active and whose VM reports Running is adopted as
// running and nothing else is touched. Every other row is killed if its unit
// is still active, cleaned up and recorded stopped with the reason as its
// last error; a unit that outlives the kill is left with its jail and tap,
// and its row is recorded stopped with last error "still active after
// kill". Reconcile returns only the store's error listing the rows; a
// failure on one row is logged and the next row is tried.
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
	var lastErr string
	switch {
	case status.Active:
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
		// Wait for the unit to die so cleanup's reset-failed can unload it.
		if st, err := killAndWait(bg, r, unit); err != nil || st.Active {
			slog.Warn("reconcile workspace: unit outlived its kill; leaving its jail and tap",
				"workspace", w.ID, "unit", unit, "status_err", err)
			if err := m.keepStuck(bg, r, w); err != nil {
				slog.Warn("reconcile workspace: record stopped", "workspace", w.ID, "err", err)
				return
			}
			slog.Info("reconcile workspace: recorded stopped", "workspace", w.ID, "name", w.Name, "owner", w.OwnerUID, "last_error", stuckLastError)
			return
		}
	case status.Loaded:
		lastErr = lastError(status)
	default:
		lastErr = "unit not found after restart"
	}
	m.cleanup(bg, w)
	if err := m.st.SetState(bg, w.ID, store.StateStopped, lastErr); err != nil {
		slog.Warn("reconcile workspace: record stopped", "workspace", w.ID, "err", err)
		return
	}
	slog.Info("reconcile workspace: recorded stopped", "workspace", w.ID, "name", w.Name, "owner", w.OwnerUID, "last_error", lastErr)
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
