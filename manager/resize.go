package manager

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/storage"
	"github.com/kenaucly/hvm/store"
)

// Resize applies cs's resources, dns, disk sizes, hooks, env and workdir to
// ownerUID's stopped workspace name without a build, growing each disk whose
// filesystem is smaller than the request, so a resize cut off halfway
// completes when run again. A suspended workspace fails with ErrState as
// "workspace is suspended; run hvm stop first", a workspace in any other state
// with ErrState; one whose previous unit outlived its kill and is still active
// with ErrStuck, and one whose unit is gone by now is released first; one
// whose row has a data disk but whose data.ext4 is missing with ErrState; an
// invalid spec, a spec naming another workspace, a shrink of either disk, a
// spec without the workspace's data disk or one adding a data disk, which
// needs a build to seed, with an error wrapping ErrInvalid; a spec past the
// owner's quota, the workspace's own current sizes left out, with ErrQuota. A
// spec matching the workspace, its filesystems at size, changes nothing. A
// failed grow writes back what is on disk: a root disk grown before it keeps
// its new size, the rest of the record is as it was. cs.Secrets is ignored:
// secrets change through SetSecrets and Rebuild. The root disk is kept, and
// with it whether on_create is pending. A spec whose Setup, with the stored
// secrets, does not fit one wire frame fails with ErrInvalid before anything
// is written, as checkSetupFrame measures it.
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
	if w.State == store.StateSuspended {
		return api.Workspace{}, fmt.Errorf("%w: workspace is suspended; run hvm stop first", ErrState)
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
	sp, err := specFromCreate(cs, m.cfg.DefaultDNS)
	if err != nil {
		return api.Workspace{}, err
	}
	u, seed, _, err := planUpdate(w, sp, false)
	if err != nil {
		return api.Workspace{}, err
	}
	if seed {
		return api.Workspace{}, fmt.Errorf("%w: hvm.yaml adds a data disk; run hvm rebuild", ErrInvalid)
	}
	// The filesystems, not the row, say what must grow: a grow cut off by an
	// hvmd restart leaves a row that already reserves the new size.
	root, data := filepath.Join(dir, "rootfs.ext4"), filepath.Join(dir, "data.ext4")
	growRoot, err := needsGrow(root, u.DiskGiB, "disk_gib")
	if err != nil {
		return api.Workspace{}, err
	}
	growData := false
	if hasData(w) {
		if growData, err = needsGrow(data, u.DataGiB, "size_gib"); err != nil {
			return api.Workspace{}, err
		}
	}
	if !growRoot && !growData && u.VCPUs == w.VCPUs && u.MemoryMiB == w.MemoryMiB && u.DiskGiB == w.DiskGiB &&
		slices.Equal(u.DNS, w.DNS) && u.DataMount == w.DataMount && u.DataGiB == w.DataGiB &&
		hooksEqual(u.Hooks, w.Hooks) && maps.Equal(u.Env, w.Env) && u.Workdir == w.Workdir {
		return m.toAPI(ctx, w), nil
	}
	// Detach from the request: a client that goes away must not kill e2fsck
	// or resize2fs halfway through a disk.
	bg := context.WithoutCancel(ctx)
	u.DefaultUser = w.DefaultUser
	rows, err := m.st.Secrets(ctx, w.ID)
	if err != nil {
		return api.Workspace{}, fmt.Errorf("secrets: %w", err)
	}
	if err := checkSetupFrame(applyUpdate(w, u), rows); err != nil {
		return api.Workspace{}, err
	}
	if err := m.reserve(ctx, bg, w, u); err != nil {
		return api.Workspace{}, err
	}
	// The grows run outside createMu: they take minutes on a large disk, and
	// the row already holds the reservation. A failed grow writes back what
	// is on disk: a root disk at its new size keeps it, the rest goes back.
	r := m.cfg.NewRunner(nil)
	kept := specUpdateOf(w)
	if growRoot {
		if err := storage.Grow(bg, r, root, int64(u.DiskGiB)<<30); err != nil {
			return api.Workspace{}, m.writeBack(bg, w.ID, kept, err)
		}
	}
	kept.DiskGiB = u.DiskGiB
	if growData {
		if err := storage.Grow(bg, r, data, int64(u.DataGiB)<<30); err != nil {
			return api.Workspace{}, m.writeBack(bg, w.ID, kept, err)
		}
	}
	w, err = m.st.GetByID(bg, w.ID)
	if err != nil {
		return api.Workspace{}, err
	}
	return m.toAPI(bg, w), nil
}
