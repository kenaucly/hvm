package manager

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/spec"
	"github.com/kenaucly/hvm/storage"
	"github.com/kenaucly/hvm/store"
)

// Rebuild replaces ownerUID's stopped workspace name's root disk from a
// fresh build of cs and applies every change in cs, its secrets replacing
// the workspace's; the data disk is kept, grown when cs asks, created and
// seeded when the workspace gains one. The data disk's mount path is left
// empty in the new root disk. A workspace whose row has a data disk but
// whose data.ext4 is missing, as a create interrupted after its row was
// written leaves it, has the disk created and seeded too. The host key is
// kept, or generated when the workspace has none.
//
// A workspace in any other state fails with ErrState; one whose previous
// unit outlived its kill and is still active with ErrStuck, and one whose
// unit is gone by now is released first. An invalid spec, a spec naming
// another workspace, a shrink of either disk, a data size below data.ext4's
// size on disk, a spec without the workspace's data disk, a secret list
// secrets.Check refuses or a mount path that is not a directory in the new
// image fails with an error wrapping ErrInvalid; a spec past the owner's
// quota, the workspace's own current sizes left out, with ErrQuota. The
// quota is checked before the build and again after it, under createMu held
// through UpdateSpec, so a reservation made during the build is counted.
//
// A failed build removes <dir>/build and leaves the record, both disks and
// the image the workspace runs from as they were. UpdateSpec and
// ReplaceSecrets are two writes, not one transaction; a rerun repairs a
// failure between them.
func (m *Manager) Rebuild(ctx context.Context, ownerUID int, name string, cs api.CreateSpec, buildCtx io.Reader, log io.Writer) (api.Workspace, error) {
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
		return api.Workspace{}, fmt.Errorf("rebuild: %w", err)
	}
	sp, err := specFromCreate(cs)
	if err != nil {
		return api.Workspace{}, err
	}
	secretList, err := secretRows(cs.Secrets)
	if err != nil {
		return api.Workspace{}, err
	}
	u, seed, grow, err := planUpdate(w, sp)
	if err != nil {
		return api.Workspace{}, err
	}
	dir := m.dir(w.ID)
	if hasData(w) && !seed {
		info, err := os.Stat(filepath.Join(dir, "data.ext4"))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			seed, grow = true, false
		case err != nil:
			return api.Workspace{}, err
		case int64(u.DataGiB)<<30 < info.Size():
			// A row lagging the file, as an interrupted resize leaves it,
			// would otherwise fail the grow after the commit. The remedy
			// rounds up, so a file not on a GiB boundary is covered.
			return api.Workspace{}, fmt.Errorf("%w: data.ext4 is %d GiB on disk; refusing to shrink it to %d GiB; set size_gib to at least %d",
				ErrInvalid, info.Size()>>30, u.DataGiB, (info.Size()+(1<<30)-1)>>30)
		}
	}
	next := applyUpdate(w, u)
	if err := m.checkQuota(ctx, next, w.ID); err != nil {
		return api.Workspace{}, err
	}
	// The old image is not dropped on failure: the root disk still in place
	// was built from it.
	work := filepath.Join(dir, "build")
	res, _, err := m.build(ctx, next, sp.Build.Dockerfile, buildCtx, log, seed)
	if err != nil {
		return api.Workspace{}, errors.Join(err, os.RemoveAll(work))
	}
	// Detach from the request: a client that goes away must not kill
	// resize2fs halfway through the data disk.
	bg := context.WithoutCancel(ctx)
	u.DefaultUser = res.DefaultUser
	err = func() error {
		m.createMu.Lock()
		defer m.createMu.Unlock()
		if err := m.checkQuota(bg, next, w.ID); err != nil {
			return errors.Join(err, os.RemoveAll(work))
		}
		if err := m.commit(dir, res); err != nil {
			return err
		}
		if grow {
			if err := storage.Grow(bg, m.cfg.NewRunner(log), filepath.Join(dir, "data.ext4"), int64(u.DataGiB)<<30); err != nil {
				return err
			}
		}
		return m.st.UpdateSpec(bg, w.ID, u)
	}()
	if err != nil {
		return api.Workspace{}, err
	}
	if err := m.st.ReplaceSecrets(bg, w.ID, secretList); err != nil {
		return api.Workspace{}, err
	}
	w, err = m.st.GetByID(bg, w.ID)
	if err != nil {
		return api.Workspace{}, err
	}
	return m.toAPI(bg, w), nil
}

// planUpdate diffs sp against w: the SpecUpdate to write, whether the data
// disk must be seeded (sp has one, w has none) and grown (both have one and
// sp's is bigger). Errors wrap ErrInvalid with the shrink, dropped-disk and
// name-mismatch messages of the global constraints.
func planUpdate(w store.Workspace, sp spec.Workspace) (u store.SpecUpdate, seed, grow bool, err error) {
	if sp.Name != w.Name {
		return store.SpecUpdate{}, false, false, fmt.Errorf("%w: spec name %s does not match workspace %s", ErrInvalid, sp.Name, w.Name)
	}
	if sp.Resources.DiskGiB < w.DiskGiB {
		return store.SpecUpdate{}, false, false, fmt.Errorf("%w: root disk is %d GiB; %d GiB would shrink it", ErrInvalid, w.DiskGiB, sp.Resources.DiskGiB)
	}
	u = store.SpecUpdate{
		VCPUs:       sp.Resources.VCPUs,
		MemoryMiB:   sp.Resources.MemoryMiB,
		DiskGiB:     sp.Resources.DiskGiB,
		DNS:         sp.Network.DNS,
		DefaultUser: w.DefaultUser,
	}
	switch {
	case sp.Data == nil && hasData(w):
		return store.SpecUpdate{}, false, false, fmt.Errorf("%w: hvm.yaml has no data disk but the workspace has one; remove the workspace instead", ErrInvalid)
	case sp.Data == nil:
		return u, false, false, nil
	case hasData(w) && sp.Data.SizeGiB < w.DataGiB:
		return store.SpecUpdate{}, false, false, fmt.Errorf("%w: data disk is %d GiB; %d GiB would shrink it", ErrInvalid, w.DataGiB, sp.Data.SizeGiB)
	}
	u.DataMount, u.DataGiB = sp.Data.Mount, sp.Data.SizeGiB
	return u, !hasData(w), hasData(w) && sp.Data.SizeGiB > w.DataGiB, nil
}

// applyUpdate returns w with u's resources, DNS and data disk fields.
func applyUpdate(w store.Workspace, u store.SpecUpdate) store.Workspace {
	w.VCPUs, w.MemoryMiB, w.DiskGiB, w.DNS = u.VCPUs, u.MemoryMiB, u.DiskGiB, u.DNS
	w.DataMount, w.DataGiB = u.DataMount, u.DataGiB
	return w
}
