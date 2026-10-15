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
// takes the snapshot's disk sizes, data mount and default user and keeps its
// own vCPUs, memory, DNS and secrets. The host key stays the workspace's
// own, so a restore from another workspace's snapshot shows ssh a changed
// host key until the next rebuild.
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
// The copies are made beside the disks as rootfs.ext4.new and data.ext4.new
// and renamed over them, data first, then root; temporaries a crashed
// restore left are removed first. A failed copy removes the copies, leaves
// the old disks in place, writes the workspace's spec back and fails as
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
	u := store.SpecUpdate{
		VCPUs: w.VCPUs, MemoryMiB: w.MemoryMiB, DNS: w.DNS,
		DiskGiB: sn.DiskGiB, DataMount: sn.DataMount, DataGiB: sn.DataGiB,
		DefaultUser: w.DefaultUser,
	}
	if err := m.reserve(ctx, bg, w, u); err != nil {
		return api.Workspace{}, err
	}
	dir := m.dir(w.ID)
	if err := replaceDisks(m.snapshotDir(sn.ID), dir, sn.DataMount != ""); err != nil {
		return api.Workspace{}, m.writeBack(bg, w.ID, specUpdateOf(w), err)
	}
	if sn.DataMount == "" {
		if err := os.Remove(filepath.Join(dir, "data.ext4")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return api.Workspace{}, err
		}
	}
	if err := m.st.SetDefaultUser(bg, w.ID, sn.DefaultUser); err != nil {
		return api.Workspace{}, err
	}
	w, err = m.st.GetByID(bg, w.ID)
	if err != nil {
		return api.Workspace{}, err
	}
	return m.toAPI(bg, w), nil
}

// replaceDisks copies src's rootfs.ext4, and data.ext4 when withData, to
// <name>.new in dir and renames the copies over dir's disks, data first,
// then root. It removes the temporaries a crashed run left in dir first. A
// failed copy removes the copies and fails as "copy: <error>".
func replaceDisks(src, dir string, withData bool) error {
	names := []string{"rootfs.ext4"}
	if withData {
		names = append(names, "data.ext4")
	}
	for _, name := range []string{"rootfs.ext4", "data.ext4"} {
		for _, stale := range []string{name + ".new", name + ".new.tmp"} {
			if err := os.Remove(filepath.Join(dir, stale)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	for _, name := range names {
		if err := fscopy.Clone(filepath.Join(dir, name+".new"), filepath.Join(src, name)); err != nil {
			for _, n := range names {
				os.Remove(filepath.Join(dir, n+".new"))
			}
			return fmt.Errorf("copy: %w", err)
		}
	}
	if withData {
		if err := os.Rename(filepath.Join(dir, "data.ext4.new"), filepath.Join(dir, "data.ext4")); err != nil {
			return err
		}
	}
	return os.Rename(filepath.Join(dir, "rootfs.ext4.new"), filepath.Join(dir, "rootfs.ext4"))
}
