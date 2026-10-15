package manager

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/storage"
	"github.com/kenaucly/hvm/store"
)

// Resize applies cs's resources, dns and disk sizes to ownerUID's stopped
// workspace name without a build, growing each disk that grew. A workspace in
// any other state fails with ErrState; one whose previous unit outlived its
// kill and is still active with ErrStuck, and one whose unit is gone by now
// is released first; one whose row has a data disk but whose data.ext4 is
// missing with ErrState; an invalid spec, a spec naming another workspace, a
// shrink of either disk, a spec without the workspace's data disk or one
// adding a data disk, which needs a build to seed, with an error wrapping
// ErrInvalid; a spec past the owner's quota, the workspace's own current
// sizes left out, with ErrQuota. A spec matching the workspace changes
// nothing. A failed grow leaves the record as it was. cs.Secrets is ignored:
// secrets change through SetSecrets and Rebuild.
func (m *Manager) Resize(ctx context.Context, ownerUID int, name string, cs api.CreateSpec) (api.Workspace, error) {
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
		return api.Workspace{}, stateError(w.State)
	}
	if w, err = m.releaseStuck(ctx, w); err != nil {
		return api.Workspace{}, fmt.Errorf("resize: %w", err)
	}
	dir := m.dir(w.ID)
	if hasData(w) {
		if _, err := os.Stat(filepath.Join(dir, "data.ext4")); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return api.Workspace{}, fmt.Errorf("%w: data disk is missing; run hvm rebuild", ErrState)
			}
			return api.Workspace{}, fmt.Errorf("resize: %w", err)
		}
	}
	sp, err := specFromCreate(cs)
	if err != nil {
		return api.Workspace{}, err
	}
	u, seed, grow, err := planUpdate(w, sp)
	if err != nil {
		return api.Workspace{}, err
	}
	if seed {
		return api.Workspace{}, fmt.Errorf("%w: hvm.yaml adds a data disk; run hvm rebuild", ErrInvalid)
	}
	if u.VCPUs == w.VCPUs && u.MemoryMiB == w.MemoryMiB && u.DiskGiB == w.DiskGiB &&
		slices.Equal(u.DNS, w.DNS) && u.DataMount == w.DataMount && u.DataGiB == w.DataGiB {
		return m.toAPI(ctx, w), nil
	}
	next := w
	next.VCPUs, next.MemoryMiB, next.DiskGiB, next.DNS = u.VCPUs, u.MemoryMiB, u.DiskGiB, u.DNS
	next.DataMount, next.DataGiB = u.DataMount, u.DataGiB
	if err := m.checkQuota(ctx, next, w.ID); err != nil {
		return api.Workspace{}, err
	}
	// Detach from the request: a client that goes away must not kill e2fsck
	// or resize2fs halfway through a disk.
	bg := context.WithoutCancel(ctx)
	r := m.cfg.NewRunner(nil)
	if u.DiskGiB > w.DiskGiB {
		if err := storage.Grow(bg, r, filepath.Join(dir, "rootfs.ext4"), int64(u.DiskGiB)<<30); err != nil {
			return api.Workspace{}, err
		}
	}
	if grow {
		if err := storage.Grow(bg, r, filepath.Join(dir, "data.ext4"), int64(u.DataGiB)<<30); err != nil {
			return api.Workspace{}, err
		}
	}
	u.DefaultUser = w.DefaultUser
	if err := m.st.UpdateSpec(bg, w.ID, u); err != nil {
		return api.Workspace{}, err
	}
	w, err = m.st.GetByID(bg, w.ID)
	if err != nil {
		return api.Workspace{}, err
	}
	return m.toAPI(bg, w), nil
}
