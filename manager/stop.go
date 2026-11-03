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
	"strings"
	"syscall"
	"time"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/internal/run"
	"github.com/kenaucly/hvm/network"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm"
	"github.com/kenaucly/hvm/vmm/fcapi"
	"github.com/kenaucly/hvm/vmunit"
)

// ctrlAltDelTimeout bounds the shutdown request to the guest.
const ctrlAltDelTimeout = 2 * time.Second

// Stop's timings; variables only so that tests can shorten them.
var (
	// defaultStopGrace is how long Stop waits for a guest to shut down
	// before killing it, when the caller gives no grace period.
	defaultStopGrace = 10 * time.Second
	// killWait is how long a killed unit is given to exit.
	killWait = 5 * time.Second
)

// Stop shuts down ownerUID's workspace called name and returns it stopped.
// It asks the guest to shut down, waits up to grace (10 s when grace <= 0)
// for the unit to exit, then kills it; the unit's exit becomes the last
// error. A unit still active after the kill, or whose status cannot be read
// by then, fails with ErrStuck: the workspace is recorded stopped with last
// error "still active after kill" and its jail and tap are left in place
// for the operator. A stopped workspace is returned unchanged; a starting one
// fails with ErrState. A suspended workspace is discarded: its snapshot is
// removed and it is recorded stopped with an empty last error, without a
// unit to signal or a grace period to wait.
func (m *Manager) Stop(ctx context.Context, ownerUID int, name string, grace time.Duration) (api.Workspace, error) {
	unlock, err := m.lock(ownerUID, name)
	if err != nil {
		return api.Workspace{}, err
	}
	defer unlock()
	w, err := m.st.Get(ctx, ownerUID, name)
	if err != nil {
		return api.Workspace{}, err
	}
	switch w.State {
	case store.StateStopped:
		return m.toAPI(ctx, w), nil
	case store.StateStarting:
		return api.Workspace{}, stateError(w.State)
	case store.StateSuspended:
		w, err = m.discard(ctx, w)
	default:
		w, err = m.stop(ctx, w, grace)
	}
	if err != nil {
		return api.Workspace{}, err
	}
	return m.toAPI(context.WithoutCancel(ctx), w), nil
}

// stop is Stop for w, whose lock the caller holds, returning the updated
// record. It runs to the end even if ctx is cancelled. It fails only with
// ErrStuck or when the store cannot be updated; the workspace is recorded
// stopped either way, and cleaned up unless its unit is stuck.
func (m *Manager) stop(ctx context.Context, w store.Workspace, grace time.Duration) (store.Workspace, error) {
	ctx = context.WithoutCancel(ctx)
	if grace <= 0 {
		grace = defaultStopGrace
	}
	if err := m.st.SetState(ctx, w.ID, store.StateStopping, ""); err != nil {
		return w, err
	}
	r := m.cfg.NewRunner(nil)
	unit := vmunit.UnitName(w.ID)
	if j, err := vmm.JailFor(m.jailConfig(w)); err == nil {
		reqCtx, cancel := context.WithTimeout(ctx, ctrlAltDelTimeout)
		_ = fcapi.New(m.cfg.APISocket(j)).SendCtrlAltDel(reqCtx)
		cancel()
	}
	status, err := waitInactive(ctx, r, unit, grace)
	if err != nil || status.Active {
		status, err = killAndWait(ctx, r, unit)
	}
	if err != nil || status.Active {
		stuck := fmt.Errorf("stop: %s: %w", unit, ErrStuck)
		if err != nil {
			stuck = fmt.Errorf("stop: %s: %w: unit status: %w", unit, ErrStuck, err)
		}
		slog.Warn("workspace unit outlived its kill; leaving its jail and tap", "workspace", w.ID, "err", stuck)
		return w, errors.Join(stuck, m.keepStuck(ctx, r, w))
	}
	m.cleanup(ctx, w)
	if err := m.st.SetState(ctx, w.ID, store.StateStopped, lastError(status)); err != nil {
		return w, err
	}
	return m.st.GetByID(ctx, w.ID)
}

// stuckLastError is the last error of a workspace whose unit outlived its
// kill.
const stuckLastError = "still active after kill"

// keepStuck records w stopped with stuckLastError after its unit outlived
// SIGKILL. The VM may still be using its jail and tap, so they are left for
// the operator; only the unit's failed state is reset, which is harmless on
// a live unit. It returns the store's error.
func (m *Manager) keepStuck(ctx context.Context, r run.Runner, w store.Workspace) error {
	unit := vmunit.UnitName(w.ID)
	if err := vmunit.ResetFailed(ctx, r, unit); err != nil {
		slog.Debug("reset workspace unit", "workspace", w.ID, "unit", unit, "err", err)
	}
	return m.st.SetState(ctx, w.ID, store.StateStopped, stuckLastError)
}

// releaseStuck handles a stopped workspace whose unit outlived its kill, as
// recorded by keepStuck; any other workspace is returned unchanged. While
// that unit is still active, or its status cannot be read, it fails with
// ErrStuck and touches nothing: the VM may still be using the jail and tap.
// Once the unit is gone it releases them with cleanup, clears the last
// error and returns the updated record.
func (m *Manager) releaseStuck(ctx context.Context, w store.Workspace) (store.Workspace, error) {
	if w.State != store.StateStopped || w.LastError != stuckLastError {
		return w, nil
	}
	r := m.cfg.NewRunner(nil)
	unit := vmunit.UnitName(w.ID)
	status, err := vmunit.GetStatus(ctx, r, unit)
	if err != nil {
		return w, fmt.Errorf("%s: %w: unit status: %w", unit, ErrStuck, err)
	}
	if status.Active {
		return w, fmt.Errorf("%s: %w", unit, ErrStuck)
	}
	m.cleanup(ctx, w)
	if err := m.st.SetState(ctx, w.ID, store.StateStopped, ""); err != nil {
		return w, err
	}
	return m.st.GetByID(ctx, w.ID)
}

// killAndWait sends SIGKILL to unit, logging a failure, and waits up to
// killWait for it to exit, returning what waitInactive returns.
func killAndWait(ctx context.Context, r run.Runner, unit string) (vmunit.Status, error) {
	if err := vmunit.Kill(ctx, r, unit); err != nil {
		slog.Warn("kill workspace unit", "unit", unit, "err", err)
	}
	return waitInactive(ctx, r, unit, killWait)
}

// waitInactive polls unit at once and then every statusPoll until it is no
// longer active or timeout has passed. It returns the last status read, and
// the error of the last poll if that one failed; a failed poll is logged and
// counts as still active.
func waitInactive(ctx context.Context, r run.Runner, unit string, timeout time.Duration) (vmunit.Status, error) {
	deadline := time.Now().Add(timeout)
	var status vmunit.Status
	for {
		st, err := vmunit.GetStatus(ctx, r, unit)
		if err != nil {
			slog.Warn("read workspace unit status", "unit", unit, "err", err)
		} else {
			status = st
			if !st.Active {
				return st, nil
			}
		}
		left := time.Until(deadline)
		if left <= 0 {
			return status, err
		}
		time.Sleep(min(statusPoll, left))
	}
}

// cleanup releases what a started workspace holds on the host: it copies the
// jail's firecracker.log to <dir>/firecracker.log, removes the jail, the
// owner's entry in the network policy and the tap device, and resets the
// unit's failed state. Every error is logged and
// none is returned, so it is safe on a workspace that holds none of these.
func (m *Manager) cleanup(ctx context.Context, w store.Workspace) {
	r := m.cfg.NewRunner(nil)
	if j, err := vmm.JailFor(m.jailConfig(w)); err != nil {
		slog.Warn("clean up workspace jail", "workspace", w.ID, "err", err)
	} else {
		if err := copyLog(j.LogPath, filepath.Join(m.dir(w.ID), "firecracker.log")); err != nil {
			slog.Warn("keep firecracker log", "workspace", w.ID, "err", err)
		}
		if err := vmm.RemoveJail(j); err != nil {
			slog.Warn("remove workspace jail", "workspace", w.ID, "err", err)
		}
	}
	if plan, err := network.PlanFor(w.Idx); err != nil {
		slog.Warn("tear down workspace network", "workspace", w.ID, "err", err)
	} else {
		if err := network.RevokeOwner(ctx, r, plan, w.OwnerUID); err != nil {
			slog.Warn("revoke workspace owner", "workspace", w.ID, "tap", plan.Tap, "err", err)
		}
		if err := network.Teardown(ctx, r, plan); err != nil {
			slog.Warn("tear down workspace network", "workspace", w.ID, "tap", plan.Tap, "err", err)
		}
	}
	unit := vmunit.UnitName(w.ID)
	// A unit that exited cleanly is already unloaded, so this usually fails
	// with "not loaded"; that is not worth a warning.
	if err := vmunit.ResetFailed(ctx, r, unit); err != nil {
		slog.Debug("reset workspace unit", "workspace", w.ID, "unit", unit, "err", err)
	}
}

// copyLog copies src to dst, replacing dst, with mode 0600. A missing src is
// not an error. src lies in a directory the VM's uid owns, so a compromised
// Firecracker may have replaced it: it is opened without following a
// symbolic link (which fails) and without blocking on a FIFO, and anything
// but a regular file is skipped with a warning.
func copyLog(src, dst string) error {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		slog.Warn("skip firecracker log: not a regular file", "path", src, "type", info.Mode().Type().String())
		return nil
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Chmod(0o600); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// lastError describes how a unit exited, as recorded in last_error: empty
// for a clean exit, else "<Result>, exit status <ExitStatus>".
func lastError(s vmunit.Status) string {
	if s.Result == "success" && s.ExitStatus == 0 {
		return ""
	}
	return exitString(s)
}

// oneLine returns err's text for last_error on one line: the lines of a
// joined error are separated by "; ", so hvm ls and hvm status show one line.
func oneLine(err error) string {
	return strings.ReplaceAll(err.Error(), "\n", "; ")
}

// exitString describes how a unit exited, as "<Result>, exit status <N>".
func exitString(s vmunit.Status) string {
	return fmt.Sprintf("%s, exit status %d", s.Result, s.ExitStatus)
}
