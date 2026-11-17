package manager

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/guest"
	"github.com/kenaucly/hvm/internal/fscopy"
	"github.com/kenaucly/hvm/spec"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm"
	"github.com/kenaucly/hvm/vmm/fcapi"
	"github.com/kenaucly/hvm/vmunit"
)

// TakeSnapshot copies ownerUID's workspace called name to a snapshot labelled
// label and returns it ready, which it is once the root disk, the data disk
// when the workspace has one and the ssh host key pair are copied to
// <DataDir>/snapshots/<id> and the row, holding the workspace's spec, default
// user, secrets, hooks, context digest, image ENV and WORKDIR, env and workdir
// and whether on_create and on_data_create are pending, is recorded ready. The
// checks run in this order: a label that does not match spec.NamePattern fails
// with ErrInvalid; a workspace other than running, stopped or suspended fails
// with ErrState, and a stopped one whose previous unit outlived its kill and
// is still active with ErrStuck, one whose unit is gone by now being released
// first; a snapshot that would take the owner past Quota.SnapshotGiB fails
// with ErrQuota; a label the owner already has fails as "snapshot <label>
// already exists". In these cases nothing is touched. The take runs to the end
// even if ctx is cancelled.
//
// A stopped or suspended workspace is copied as it is on disk, the memory of
// a suspended one left out, and its row is not changed. For a running one a
// squeeze is cancelled and waited for until its balloon is back at 0, then
// the workspace is recorded snapshotting, its guest flushes its filesystems
// and freezes its data mount and its VM is paused for the copy, then resumed
// and thawed and recorded running again. A failed freeze or pause thaws the
// guest, leaves the workspace running and fails as "freeze: <message>" or
// "pause: <error>".
// A failed copy removes the partial snapshot, resumes and thaws a running
// workspace and fails as "copy: <error>". If the resume or the thaw fails,
// the VM is killed and cleaned up, the workspace is recorded stopped with the
// errors on one line as its last error and the errors are returned; a
// complete copy is kept and recorded ready all the same. A failure to record
// the snapshot ready leaves it creating, with its files, for Reconcile to
// drop, and fails as "keep snapshot: <error>".
func (m *Manager) TakeSnapshot(ctx context.Context, ownerUID int, name, label string) (api.Snapshot, error) {
	if err := checkLabel(label); err != nil {
		return api.Snapshot{}, err
	}
	unlock, err := m.lock(ownerUID, name)
	if err != nil {
		return api.Snapshot{}, err
	}
	defer unlock()
	// Detach from the request: a client that goes away must not leave a
	// paused VM, a frozen data mount or a creating row behind.
	ctx = context.WithoutCancel(ctx)
	w, err := m.st.Get(ctx, ownerUID, name)
	if err != nil {
		return api.Snapshot{}, err
	}
	switch w.State {
	case store.StateRunning, store.StateStopped, store.StateSuspended:
	default:
		return api.Snapshot{}, stateError(w.State)
	}
	if w, err = m.releaseStuck(ctx, w); err != nil {
		return api.Snapshot{}, fmt.Errorf("snapshot: %w", err)
	}
	sn, err := m.reserveLabel(ctx, w, label)
	if err != nil {
		return api.Snapshot{}, err
	}

	var resume func() error
	if w.State == store.StateRunning {
		m.settleSqueeze(ownerUID, name)
		if err := m.st.SetState(ctx, w.ID, store.StateSnapshotting, ""); err != nil {
			return api.Snapshot{}, errors.Join(err, m.discardSnapshot(ctx, sn))
		}
		if resume, err = m.pauseForCopy(ctx, w); err != nil {
			return api.Snapshot{}, errors.Join(err, m.st.SetState(ctx, w.ID, store.StateRunning, ""), m.discardSnapshot(ctx, sn))
		}
	}
	err = copyDisks(m.dir(w.ID), m.snapshotDir(sn.ID), hasData(w))
	copied := err == nil
	if !copied {
		err = errors.Join(fmt.Errorf("copy: %w", err), m.discardSnapshot(ctx, sn))
	}
	if resume != nil {
		err = m.resumeAfterCopy(ctx, w, resume, err)
	}
	if !copied {
		return api.Snapshot{}, err
	}
	if serr := m.st.SetSnapshotState(ctx, sn.ID, store.SnapshotStateReady); serr != nil {
		return api.Snapshot{}, errors.Join(err, fmt.Errorf("keep snapshot: %w", serr))
	}
	if err != nil {
		return api.Snapshot{}, err
	}
	sn.State = store.SnapshotStateReady
	return snapshotToAPI(sn), nil
}

// reserveLabel checks a snapshot of w against its owner's quota and inserts
// its row, creating, under label, both under createMu, so that the row
// holds its place in the quota against a concurrent take or suspend by the
// same owner. The row carries w's spec, default user, secrets, hooks,
// context and build-secrets digests, agent protocol, image ENV and WORKDIR,
// env and workdir and whether on_create and on_data_create are pending.
func (m *Manager) reserveLabel(ctx context.Context, w store.Workspace, label string) (store.Snapshot, error) {
	secrets, err := m.st.Secrets(ctx, w.ID)
	if err != nil {
		return store.Snapshot{}, err
	}
	m.createMu.Lock()
	defer m.createMu.Unlock()
	// Only Suspend leaves out the workspace it snapshots: the memory of a
	// suspended w is held on the host beside the copy taken here.
	if err := m.checkSnapshotQuota(ctx, store.Workspace{OwnerUID: w.OwnerUID}, w.DiskGiB+w.DataGiB); err != nil {
		return store.Snapshot{}, err
	}
	sn, err := m.st.CreateSnapshot(ctx, store.Snapshot{
		OwnerUID: w.OwnerUID, Label: label, Source: w.Name,
		VCPUs: w.VCPUs, MemoryMiB: w.MemoryMiB, DiskGiB: w.DiskGiB, DNS: w.DNS,
		DataMount: w.DataMount, DataGiB: w.DataGiB, DefaultUser: w.DefaultUser,
		Hooks: w.Hooks, CreatePending: w.CreatePending, DataCreatePending: w.DataCreatePending,
		ContextDigest: w.ContextDigest, BuildSecretsDigest: w.BuildSecretsDigest, AgentProtocol: w.AgentProtocol,
		ImageEnv: w.ImageEnv, ImageWorkdir: w.ImageWorkdir, Env: w.Env, Workdir: w.Workdir,
	}, secrets)
	if err != nil {
		return store.Snapshot{}, labelled(label, err)
	}
	return sn, nil
}

// pauseForCopy freezes w's guest as Suspend does and pauses its VM, and
// returns the resume that undoes both: it resumes the VM and then thaws the
// guest, failing as "resume: <error>" or "thaw: <error>". A failed freeze or
// pause thaws the guest, best effort, and fails as "freeze: <message>" or
// "pause: <error>".
func (m *Manager) pauseForCopy(ctx context.Context, w store.Workspace) (resume func() error, err error) {
	jc := m.jailConfig(w)
	jail, err := vmm.JailFor(jc)
	if err != nil {
		return nil, fmt.Errorf("pause: %w", err)
	}
	path, owner := m.cfg.VsockSocket(jail, jc.UID)
	thaw := func() error { return guest.Thaw(ctx, path, owner, thawRequest(w)) }
	if err := guest.Freeze(ctx, path, owner, freezeRequest(w)); err != nil {
		// The agent may have frozen the mount and then missed the reply
		// deadline in the sync, so thaw it anyway.
		if terr := thaw(); terr != nil {
			slog.Warn("thaw after a failed freeze", "workspace", w.ID, "err", terr)
		}
		return nil, fmt.Errorf("freeze: %w", err)
	}
	client := fcapi.New(m.cfg.APISocket(jail))
	pauseCtx, cancel := context.WithTimeout(ctx, configureTimeout)
	err = client.PatchVMState(pauseCtx, fcapi.StatePaused)
	cancel()
	if err != nil {
		if terr := thaw(); terr != nil {
			slog.Warn("thaw after a failed pause", "workspace", w.ID, "err", terr)
		}
		return nil, fmt.Errorf("pause: %w", err)
	}
	return func() error {
		resumeCtx, cancel := context.WithTimeout(ctx, configureTimeout)
		defer cancel()
		if err := client.PatchVMState(resumeCtx, fcapi.StateResumed); err != nil {
			return fmt.Errorf("resume: %w", err)
		}
		if err := thaw(); err != nil {
			return fmt.Errorf("thaw: %w", err)
		}
		return nil
	}, nil
}

// resumeAfterCopy runs resume on w, paused for a take whose copy ended with
// cause, nil when it completed. When the resume succeeds w is recorded
// running with an empty last error and cause is returned. Otherwise the VM
// is killed and cleaned up, w is recorded stopped with cause and the
// resume's error on one line as its last error, and the two errors joined
// are returned, as abandonSuspend ends.
func (m *Manager) resumeAfterCopy(ctx context.Context, w store.Workspace, resume func() error, cause error) error {
	err := resume()
	if err == nil {
		return errors.Join(cause, m.st.SetState(ctx, w.ID, store.StateRunning, ""))
	}
	slog.Warn("snapshot could not resume the workspace; killing it", "workspace", w.ID, "err", err)
	_, _ = killAndWait(ctx, m.cfg.NewRunner(nil), vmunit.UnitName(w.ID))
	m.cleanup(ctx, w)
	joined := errors.Join(cause, err)
	return errors.Join(joined, m.st.SetState(ctx, w.ID, store.StateStopped, oneLine(joined)))
}

// discardSnapshot removes sn's directory, logging a failure, and its row,
// returning the store's error.
func (m *Manager) discardSnapshot(ctx context.Context, sn store.Snapshot) error {
	dir := m.snapshotDir(sn.ID)
	if err := os.RemoveAll(dir); err != nil {
		slog.Warn("remove partial snapshot", "snapshot", sn.ID, "path", dir, "err", err)
	}
	return m.st.DeleteSnapshot(ctx, sn.ID)
}

// ListSnapshots returns ownerUID's snapshots, or every snapshot when all is
// set, ordered by owner and label; an empty list, not nil, when there are
// none.
func (m *Manager) ListSnapshots(ctx context.Context, ownerUID int, all bool) ([]api.Snapshot, error) {
	rows, err := m.st.ListSnapshots(ctx, ownerUID, all)
	if err != nil {
		return nil, err
	}
	out := make([]api.Snapshot, 0, len(rows))
	for _, sn := range rows {
		out = append(out, snapshotToAPI(sn))
	}
	return out, nil
}

// RemoveSnapshot deletes ownerUID's snapshot labelled label: its row, then
// its directory. A label the owner does not have fails as "snapshot <label>
// not found", and a snapshot still being taken with ErrBusy as "busy:
// <label>". A directory that cannot be removed once the row is gone is
// logged and left for Reconcile to sweep. It takes no workspace lock: a
// clone or restore of the label in flight fails cleanly with "copy:" and
// leaves nothing.
func (m *Manager) RemoveSnapshot(ctx context.Context, ownerUID int, label string) error {
	sn, err := m.st.GetSnapshot(ctx, ownerUID, label)
	if err != nil {
		return labelled(label, err)
	}
	if sn.State == store.SnapshotStateCreating {
		return fmt.Errorf("%w: %s", ErrBusy, label)
	}
	if err := m.st.DeleteSnapshot(ctx, sn.ID); err != nil {
		return labelled(label, err)
	}
	dir := m.snapshotDir(sn.ID)
	if err := os.RemoveAll(dir); err != nil {
		slog.Warn("remove snapshot", "snapshot", sn.ID, "path", dir, "err", err)
	}
	return nil
}

// snapshotDir returns the directory holding snapshot id's files.
func (m *Manager) snapshotDir(id string) string {
	return filepath.Join(m.cfg.DataDir, "snapshots", id)
}

// snapshotToAPI converts a snapshot record to its API form, its size the
// root and data disks' together.
func snapshotToAPI(sn store.Snapshot) api.Snapshot {
	return api.Snapshot{
		Label: sn.Label, OwnerUID: sn.OwnerUID, Source: sn.Source, State: sn.State,
		SizeGiB: sn.DiskGiB + sn.DataGiB, CreatedAt: sn.CreatedAt,
		VCPUs: sn.VCPUs, MemoryMiB: sn.MemoryMiB, DiskGiB: sn.DiskGiB, DNS: sn.DNS,
		DataMount: sn.DataMount, DataGiB: sn.DataGiB, DefaultUser: sn.DefaultUser,
		ContextDigest: sn.ContextDigest,
	}
}

// checkLabel fails with ErrInvalid unless label is a valid snapshot label,
// which follows the workspace name rules.
func checkLabel(label string) error {
	if !spec.NamePattern.MatchString(label) {
		return fmt.Errorf("%w: label: must match %s, got %q", ErrInvalid, spec.NamePattern, label)
	}
	return nil
}

// copyDisks clones rootfs.ext4, data.ext4 when withData, and the host key
// pair from src to dst, making dst 0700 first if it does not exist.
func copyDisks(src, dst string, withData bool) error {
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	for _, name := range snapshotFiles(withData) {
		if err := fscopy.Clone(filepath.Join(dst, name), filepath.Join(src, name)); err != nil {
			return err
		}
	}
	return nil
}

// snapshotFiles returns the names copyDisks copies for a snapshot or
// workspace with or without a data disk.
func snapshotFiles(withData bool) []string {
	key := filepath.Base(hostKeyPath(""))
	names := []string{"rootfs.ext4"}
	if withData {
		names = append(names, "data.ext4")
	}
	return append(names, key, key+".pub")
}

// labelled puts label into err when it is one of the store's snapshot
// errors, "snapshot clean not found" for store.ErrSnapshotNotFound, and
// returns any other err as it is.
func labelled(label string, err error) error {
	if !errors.Is(err, store.ErrSnapshotNotFound) && !errors.Is(err, store.ErrSnapshotExists) {
		return err
	}
	return &labelError{label: label, err: err}
}

// labelError is a store snapshot error with its label put in.
type labelError struct {
	label string
	err   error
}

func (e *labelError) Error() string {
	return "snapshot " + e.label + strings.TrimPrefix(e.err.Error(), "snapshot")
}

func (e *labelError) Unwrap() error { return e.err }
