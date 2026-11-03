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

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/spec"
	"github.com/kenaucly/hvm/storage"
	"github.com/kenaucly/hvm/store"
)

// Rebuild replaces ownerUID's stopped workspace name's root disk from a fresh
// build of cs and applies every change in cs, its secrets replacing the
// workspace's; the data disk is kept, grown when cs asks, created and seeded
// when the workspace gains one, removed when cs has none and dropData is set.
// The data disk's mount path is left empty in the new root disk. A workspace
// whose row has a data disk but whose data.ext4 is missing, as a create
// interrupted after its row was written leaves it, has the disk created and
// seeded too. The host key is kept, or generated when the workspace has none.
// The hooks are cs's, and on_create is pending again for the new root disk,
// written in the same UpdateSpec as the spec, as is on_data_create when the
// data disk is created and seeded, a kept or dropped disk leaving that flag as
// it was. The row records the digest of buildCtx with cs's Dockerfile,
// wire.Protocol as its agent protocol and the new image's ENV and WORKDIR; a
// failed build keeps the old ones and both flags. A workspace whose row names
// no data disk before the rebuild loses a data.ext4 left in its directory
// before the build, an orphan the row does not name; the removal is logged,
// and a failed one fails the rebuild as "remove orphan data disk: <error>"
// before anything is built.
//
// A suspended workspace fails with ErrState as "workspace is suspended; run
// hvm stop first", a workspace in any other state with ErrState; one whose
// previous unit outlived its kill and is still active with ErrStuck, and one
// whose unit is gone by now is released first. An invalid spec, a spec
// naming another workspace, a shrink of either disk, a data size below
// data.ext4's size on disk, a spec without the workspace's data disk unless
// dropData is set, a secret list secrets.Check refuses or a mount path that
// is not a directory in the new image fails with an error wrapping
// ErrInvalid; a spec past the owner's quota, the workspace's own current
// sizes left out, with ErrQuota. The quota is checked before the build and
// again after it, under createMu held through UpdateSpec, so a reservation
// made during the build is counted. The data disk grows after that, outside
// createMu, when its filesystem is smaller than the request; a failed grow
// writes the old size back. Secrets and environment whose Setup does not fit
// one wire frame, measured after the build by checkSetupFrame, fail with
// ErrInvalid before the commit, leaving everything as a failed build does.
//
// A failed build removes <dir>/build and leaves the record, both disks and
// the image the workspace runs from as they were. A dropped data disk is
// removed only once the row no longer names it; a failed removal is logged
// and the rebuild goes on. UpdateSpec and ReplaceSecrets are two writes, not
// one transaction; a rerun repairs a failure between them.
func (m *Manager) Rebuild(ctx context.Context, ownerUID int, name string, cs api.CreateSpec, buildCtx io.Reader, log io.Writer, dropData bool) (api.Workspace, error) {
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
		return api.Workspace{}, fmt.Errorf("rebuild: %w", err)
	}
	sp, err := specFromCreate(cs, m.cfg.DefaultDNS)
	if err != nil {
		return api.Workspace{}, err
	}
	secretList, err := secretRows(cs.Secrets)
	if err != nil {
		return api.Workspace{}, err
	}
	u, seed, drop, err := planUpdate(w, sp, dropData)
	if err != nil {
		return api.Workspace{}, err
	}
	if drop {
		// The dropped data disk takes its pending on_data_create with it.
		f := false
		u.DataCreatePending = &f
	}
	dir := m.dir(w.ID)
	data := filepath.Join(dir, "data.ext4")
	if !hasData(w) {
		switch err := os.Remove(data); {
		case err == nil:
			slog.Info("removed orphan data disk", "workspace", w.ID)
		case !errors.Is(err, fs.ErrNotExist):
			return api.Workspace{}, fmt.Errorf("remove orphan data disk: %w", err)
		}
	}
	growData := false
	if hasData(w) && !seed && !drop {
		_, err := os.Stat(data)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			seed = true
		case err != nil:
			return api.Workspace{}, err
		default:
			// Before the build: a row lagging the file, as an interrupted
			// resize leaves it, would otherwise fail after the commit.
			if growData, err = needsGrow(data, u.DataGiB, "size_gib"); err != nil {
				return api.Workspace{}, err
			}
		}
	}
	if seed {
		// The new data disk has yet to run on_data_create.
		p := true
		u.DataCreatePending = &p
	}
	next := applyUpdate(w, u)
	if err := m.checkQuota(ctx, next, w.ID); err != nil {
		return api.Workspace{}, err
	}
	// The old image is not dropped on failure: the root disk still in place
	// was built from it.
	work := filepath.Join(dir, "build")
	res, _, err := m.build(ctx, next, sp.Build.Dockerfile, cs.Secrets, buildCtx, log, seed)
	if err != nil {
		return api.Workspace{}, errors.Join(err, os.RemoveAll(work))
	}
	// Detach from the request: a client that goes away must not kill
	// resize2fs halfway through the data disk.
	bg := context.WithoutCancel(ctx)
	u.DefaultUser, u.ContextDigest = res.DefaultUser, res.ContextDigest
	u.BuildSecretsDigest, u.AgentProtocol = res.BuildSecretsDigest, intPtr(wire.Protocol)
	u.ImageEnv, u.ImageWorkdir = res.ImageEnv, res.ImageWorkdir
	// The setup frame can only be measured once the image's ENV is known.
	next = applyUpdate(w, u)
	next.DefaultUser = u.DefaultUser
	if err := checkSetupFrame(next, secretList); err != nil {
		return api.Workspace{}, errors.Join(err, os.RemoveAll(work))
	}
	// The new root disk has yet to run on_create.
	pending := true
	u.CreatePending = &pending
	err = func() error {
		m.createMu.Lock()
		defer m.createMu.Unlock()
		if err := m.checkQuota(bg, next, w.ID); err != nil {
			return errors.Join(err, os.RemoveAll(work))
		}
		if err := m.commit(dir, res); err != nil {
			return err
		}
		return m.st.UpdateSpec(bg, w.ID, u)
	}()
	if err != nil {
		return api.Workspace{}, err
	}
	if drop {
		// The row no longer names the disk, so a failure leaves only a stray
		// file behind.
		if err := os.Remove(data); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("rebuild: remove data disk", "workspace", w.ID, "err", err)
		}
	}
	// A store failure here leaves the new data size reserved and the disk
	// at its old size, as a crash does; a rerun completes the grow.
	if err := m.st.ReplaceSecrets(bg, w.ID, secretList); err != nil {
		return api.Workspace{}, err
	}
	// The data disk grows outside createMu, as in Resize; a failed grow
	// writes the old size back, since the rest of the row is on disk.
	if growData {
		if err := storage.Grow(bg, m.cfg.NewRunner(log), data, int64(u.DataGiB)<<30); err != nil {
			kept := u
			kept.DataGiB = w.DataGiB
			return api.Workspace{}, m.writeBack(bg, w.ID, kept, err)
		}
	}
	w, err = m.st.GetByID(bg, w.ID)
	if err != nil {
		return api.Workspace{}, err
	}
	return m.toAPI(bg, w), nil
}

// planUpdate diffs sp against w: the SpecUpdate to write, which keeps w's
// default user, context digest, build-secrets digest, agent protocol and image
// ENV and WORKDIR, takes sp's env and workdir and leaves both pending flags
// nil; whether the data disk must be seeded (sp has one, w has none); and
// whether it must be dropped (sp has none, w has one and dropData is set, the
// update then naming no data disk). Whether a disk must grow is the
// filesystem's to say, not the row's: see storage.NeedsGrow. Errors wrap
// ErrInvalid with the shrink, dropped-disk and name-mismatch messages of the
// global constraints.
func planUpdate(w store.Workspace, sp spec.Workspace, dropData bool) (u store.SpecUpdate, seed, drop bool, err error) {
	if sp.Name != w.Name {
		return store.SpecUpdate{}, false, false, fmt.Errorf("%w: spec name %s does not match workspace %s", ErrInvalid, sp.Name, w.Name)
	}
	if sp.Resources.DiskGiB < w.DiskGiB {
		return store.SpecUpdate{}, false, false, fmt.Errorf("%w: root disk is %d GiB; %d GiB would shrink it", ErrInvalid, w.DiskGiB, sp.Resources.DiskGiB)
	}
	u = store.SpecUpdate{
		VCPUs:              sp.Resources.VCPUs,
		MemoryMiB:          sp.Resources.MemoryMiB,
		DiskGiB:            sp.Resources.DiskGiB,
		DNS:                sp.Network.DNS,
		DefaultUser:        w.DefaultUser,
		Hooks:              sp.Hooks,
		ContextDigest:      w.ContextDigest,
		BuildSecretsDigest: w.BuildSecretsDigest,
		AgentProtocol:      intPtr(w.AgentProtocol),
		ImageEnv:           w.ImageEnv,
		ImageWorkdir:       w.ImageWorkdir,
		Env:                sp.Env,
		Workdir:            sp.Workdir,
	}
	switch {
	case sp.Data == nil && hasData(w) && dropData:
		return u, false, true, nil
	case sp.Data == nil && hasData(w):
		return store.SpecUpdate{}, false, false, fmt.Errorf("%w: hvm.yaml has no data disk but the workspace has one; run hvm rebuild --drop-data to lose %s, or hvm apply --dry-run to see the plan", ErrInvalid, w.DataMount)
	case sp.Data == nil:
		return u, false, false, nil
	case hasData(w) && sp.Data.SizeGiB < w.DataGiB:
		return store.SpecUpdate{}, false, false, fmt.Errorf("%w: data disk is %d GiB; %d GiB would shrink it", ErrInvalid, w.DataGiB, sp.Data.SizeGiB)
	}
	u.DataMount, u.DataGiB = sp.Data.Mount, sp.Data.SizeGiB
	return u, !hasData(w), false, nil
}

// needsGrow is storage.NeedsGrow for the disk at path asked to be gib GiB by
// the hvm.yaml key key. A file already larger is refused as invalid with the
// smallest size that keeps it, rounded up to a whole GiB; any other error is
// returned wrapped with the disk's file name.
func needsGrow(path string, gib int, key string) (bool, error) {
	need, err := storage.NeedsGrow(path, int64(gib)<<30)
	var se *storage.ShrinkError
	if errors.As(err, &se) {
		return false, fmt.Errorf("%w: %w; set %s to at least %d", ErrInvalid, err, key, (se.Size+(1<<30)-1)>>30)
	}
	return need, err
}

// intPtr returns a pointer to n.
func intPtr(n int) *int { return &n }

// specUpdateOf is the SpecUpdate that writes w's own spec back, its image
// ENV and WORKDIR and its env and workdir included.
func specUpdateOf(w store.Workspace) store.SpecUpdate {
	return store.SpecUpdate{VCPUs: w.VCPUs, MemoryMiB: w.MemoryMiB, DiskGiB: w.DiskGiB, DNS: w.DNS,
		DataMount: w.DataMount, DataGiB: w.DataGiB, DefaultUser: w.DefaultUser, Hooks: w.Hooks,
		ContextDigest: w.ContextDigest, BuildSecretsDigest: w.BuildSecretsDigest,
		AgentProtocol: intPtr(w.AgentProtocol), ImageEnv: w.ImageEnv, ImageWorkdir: w.ImageWorkdir,
		Env: w.Env, Workdir: w.Workdir}
}

// reserve checks w updated by u against the owner's quota and writes u, both
// under createMu, so no other reservation lands between them. The check
// takes ctx, the request's, and the write bg, so a client that goes away
// after the check cannot leave it half done.
func (m *Manager) reserve(ctx, bg context.Context, w store.Workspace, u store.SpecUpdate) error {
	m.createMu.Lock()
	defer m.createMu.Unlock()
	if err := m.checkQuota(ctx, applyUpdate(w, u), w.ID); err != nil {
		return err
	}
	return m.st.UpdateSpec(bg, w.ID, u)
}

// writeBack writes u, the spec that matches what is on disk after a failed
// grow or restore, under createMu, and returns err joined with the store's
// error.
func (m *Manager) writeBack(ctx context.Context, id string, u store.SpecUpdate, err error) error {
	m.createMu.Lock()
	defer m.createMu.Unlock()
	return errors.Join(err, m.st.UpdateSpec(ctx, id, u))
}

// applyUpdate returns w with u's resources, DNS, data disk fields, image ENV
// and WORKDIR and env and workdir.
func applyUpdate(w store.Workspace, u store.SpecUpdate) store.Workspace {
	w.VCPUs, w.MemoryMiB, w.DiskGiB, w.DNS = u.VCPUs, u.MemoryMiB, u.DiskGiB, u.DNS
	w.DataMount, w.DataGiB = u.DataMount, u.DataGiB
	w.ImageEnv, w.ImageWorkdir, w.Env, w.Workdir = u.ImageEnv, u.ImageWorkdir, u.Env, u.Workdir
	return w
}
