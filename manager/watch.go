package manager

import (
	"context"
	"log/slog"
	"time"

	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmunit"
)

// Watch notices running workspaces whose unit has exited on its own, such as
// a guest that powered off or a Firecracker that crashed, and cleans each up
// and records it stopped with the unit's exit as its last error. It polls
// every Config.PollInterval, which must be positive, and returns when ctx is
// done. A workspace another action holds is left for the next poll.
func (m *Manager) Watch(ctx context.Context) {
	tick := time.NewTicker(m.cfg.PollInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		m.watchOnce(ctx)
	}
}

// watchOnce is one poll of Watch.
func (m *Manager) watchOnce(ctx context.Context) {
	rows, err := m.st.List(ctx, 0, true)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("watch workspaces: list", "err", err)
		}
		return
	}
	r := m.cfg.NewRunner(nil)
	for _, w := range rows {
		if ctx.Err() != nil {
			return
		}
		// Only running rows are reaped: a suspending or snapshotting row's
		// VM is paused by the action that holds it, not gone.
		if w.State != store.StateRunning {
			continue
		}
		unit := vmunit.UnitName(w.ID)
		status, err := vmunit.GetStatus(ctx, r, unit)
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("watch workspace: read unit status", "workspace", w.ID, "unit", unit, "err", err)
			}
			continue
		}
		if !status.Active {
			m.reap(ctx, w)
		}
	}
}

// reap cleans up w, whose unit was seen inactive, and records it stopped,
// unless another action holds it or it is no longer running.
func (m *Manager) reap(ctx context.Context, w store.Workspace) {
	unlock, err := m.lock(w.OwnerUID, w.Name)
	if err != nil {
		return // busy: the action holding it sees the exit itself
	}
	defer unlock()
	ctx = context.WithoutCancel(ctx)
	row, err := m.st.GetByID(ctx, w.ID)
	if err != nil {
		slog.Warn("watch workspace: re-read", "workspace", w.ID, "err", err)
		return
	}
	if row.State != store.StateRunning {
		return
	}
	w = row
	unit := vmunit.UnitName(w.ID)
	// Read the status again under the lock so the recorded exit is the final one.
	status, err := vmunit.GetStatus(ctx, m.cfg.NewRunner(nil), unit)
	if err != nil {
		slog.Warn("watch workspace: read unit status", "workspace", w.ID, "unit", unit, "err", err)
		return
	}
	if status.Active {
		return
	}
	m.cleanup(ctx, w)
	lastErr := lastError(status)
	if err := m.st.SetState(ctx, w.ID, store.StateStopped, lastErr); err != nil {
		slog.Warn("watch workspace: record stopped", "workspace", w.ID, "err", err)
		return
	}
	slog.Info("watch workspace: unit exited, recorded stopped", "workspace", w.ID, "name", w.Name, "owner", w.OwnerUID, "last_error", lastErr)
}
