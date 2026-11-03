package manager

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/internal/fscopy"
	"github.com/kenaucly/hvm/store"
)

// Restore replaces ownerUID's stopped workspace name's disks with copies of
// the owner's snapshot labelled label: the root disk, the data disk when the
// snapshot has one, a data disk the snapshot lacks being removed. The row
// takes the snapshot's disk sizes, data mount, default user, hooks, context
// and build-secrets digests, agent protocol, image ENV and WORKDIR, env and
// workdir and whether on_create and on_data_create are pending, all in the one
// UpdateSpec that reserves the sizes, and keeps its own vCPUs, memory, DNS and
// secrets. The ssh host key pair is replaced with the snapshot's like the
// disks, so the key hvm ssh expects is the one the restored root disk carries.
//
// A workspace in any state but stopped fails with ErrState as "workspace is
// <state>; run hvm stop first"; one whose previous unit outlived its kill
// and is still active with ErrStuck, and one whose unit is gone by now is
// released first. A label the owner does not have, or whose snapshot is
// still being taken, fails as "snapshot <label> not found"; the snapshot's
// sizes past the owner's quota, the workspace's own current sizes left out,
// with ErrQuota, the disks untouched. The quota check and the write of the
// new sizes run together under createMu.
//
// The copies are made beside the files they replace as <name>.new and
// renamed over them, the host key pair and the data disk first, the root
// disk last; temporaries a crashed restore left are removed first. A failed
// copy removes the copies, leaves the old files in place, writes the
// workspace's spec and its two pending flags back and fails as
// "copy: <error>". The restore runs to the end even if ctx is cancelled.
func (m *Manager) Restore(ctx context.Context, ownerUID int, name, label string) (api.Workspace, error) {
	unlock, err := m.lock(ownerUID, name)
	if err != nil {
		return api.Workspace{}, err
	}
	defer unlock()
	w, err := m.st.Get(ctx, ownerUID, name)
	if err != nil {
		return api.Workspace{}, err
	}
	if w.State != store.StateStopped {
		return api.Workspace{}, fmt.Errorf("%w: workspace is %s; run hvm stop first", ErrState, w.State)
	}
	if w, err = m.releaseStuck(ctx, w); err != nil {
		return api.Workspace{}, fmt.Errorf("restore: %w", err)
	}
	sn, err := m.readySnapshot(ctx, ownerUID, label)
	if err != nil {
		return api.Workspace{}, err
	}
	// Detach from the request: a client that goes away must not leave the
	// reservation without the disks it stands for.
	bg := context.WithoutCancel(ctx)
	// Whether on_create is pending goes with the root disk, and whether
	// on_data_create is with the data disk.
	pending, dataPending := sn.CreatePending, sn.DataCreatePending
	u := store.SpecUpdate{
		VCPUs: w.VCPUs, MemoryMiB: w.MemoryMiB, DNS: w.DNS,
		DiskGiB: sn.DiskGiB, DataMount: sn.DataMount, DataGiB: sn.DataGiB,
		DefaultUser: sn.DefaultUser, Hooks: sn.Hooks, ContextDigest: sn.ContextDigest,
		BuildSecretsDigest: sn.BuildSecretsDigest, AgentProtocol: intPtr(sn.AgentProtocol),
		ImageEnv: sn.ImageEnv, ImageWorkdir: sn.ImageWorkdir, Env: sn.Env, Workdir: sn.Workdir,
		CreatePending: &pending, DataCreatePending: &dataPending,
	}
	if err := m.reserve(ctx, bg, w, u); err != nil {
		return api.Workspace{}, err
	}
	dir := m.dir(w.ID)
	if err := replaceDisks(m.snapshotDir(sn.ID), dir, sn.DataMount != ""); err != nil {
		back := specUpdateOf(w)
		back.CreatePending, back.DataCreatePending = &w.CreatePending, &w.DataCreatePending
		return api.Workspace{}, m.writeBack(bg, w.ID, back, err)
	}
	if sn.DataMount == "" {
		if err := os.Remove(filepath.Join(dir, "data.ext4")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return api.Workspace{}, err
		}
	}
	w, err = m.st.GetByID(bg, w.ID)
	if err != nil {
		return api.Workspace{}, err
	}
	return m.toAPI(bg, w), nil
}

// restoreLeftovers are the names under vms/<id>/ that a restore, or the
// fscopy.Clone under it, writes before renaming its copies into place:
// <name>.new and <name>.new.tmp for every file snapshotFiles names.
var restoreLeftovers = func() []string {
	var names []string
	for _, name := range snapshotFiles(true) {
		names = append(names, name+".new", name+".new.tmp")
	}
	return names
}()

// replaceDisks copies src's snapshotFiles, the data disk only when
// withData, to <name>.new in dir and renames the copies over dir's files,
// the root disk last. It removes the restoreLeftovers a crashed run left in
// dir first. A failed copy removes the copies and fails as "copy: <error>".
func replaceDisks(src, dir string, withData bool) error {
	for _, stale := range restoreLeftovers {
		if err := os.Remove(filepath.Join(dir, stale)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	names := snapshotFiles(withData)
	for _, name := range names {
		if err := fscopy.Clone(filepath.Join(dir, name+".new"), filepath.Join(src, name)); err != nil {
			for _, n := range names {
				os.Remove(filepath.Join(dir, n+".new"))
			}
			return fmt.Errorf("copy: %w", err)
		}
	}
	for _, name := range names {
		if name == "rootfs.ext4" {
			continue
		}
		if err := os.Rename(filepath.Join(dir, name+".new"), filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return os.Rename(filepath.Join(dir, "rootfs.ext4.new"), filepath.Join(dir, "rootfs.ext4"))
}
