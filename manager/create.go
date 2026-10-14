package manager

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/buildctx"
	"github.com/kenaucly/hvm/image"
	"github.com/kenaucly/hvm/internal/sshkey"
	"github.com/kenaucly/hvm/network"
	"github.com/kenaucly/hvm/spec"
	"github.com/kenaucly/hvm/storage"
	"github.com/kenaucly/hvm/store"
)

// Create builds ownerUID's workspace cs from the build context tar stream
// buildCtx and registers it stopped, recording the image's default user. The
// output of the build commands goes to log, and nothing else does. An invalid spec, build context or Dockerfile
// fails with an error wrapping ErrInvalid; an existing name with
// store.ErrExists. A failure after the workspace is registered removes it
// and its directory again.
func (m *Manager) Create(ctx context.Context, ownerUID int, cs api.CreateSpec, buildCtx io.Reader, log io.Writer) (api.Workspace, error) {
	sp := spec.Workspace{
		Name:    cs.Name,
		Build:   spec.Build{Dockerfile: cs.Dockerfile},
		Network: spec.Network{DNS: cs.Network.DNS},
	}
	sp.ApplyDefaults()
	// Resources given in the request replace the defaults, a 0 included, so
	// that Validate sees exactly what the caller asked for.
	for _, r := range []struct {
		given *int
		dst   *int
	}{{cs.Resources.VCPUs, &sp.Resources.VCPUs}, {cs.Resources.MemoryMiB, &sp.Resources.MemoryMiB}, {cs.Resources.DiskGiB, &sp.Resources.DiskGiB}} {
		if r.given != nil {
			*r.dst = *r.given
		}
	}
	if err := sp.Validate(); err != nil {
		return api.Workspace{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if !filepath.IsLocal(sp.Build.Dockerfile) {
		return api.Workspace{}, fmt.Errorf("%w: dockerfile: must be a relative path inside the context, got %q", ErrInvalid, sp.Build.Dockerfile)
	}

	unlock, err := m.lock(ownerUID, sp.Name)
	if err != nil {
		return api.Workspace{}, err
	}
	defer unlock()

	w, err := m.insert(ctx, store.Workspace{
		Name:               sp.Name,
		OwnerUID:           ownerUID,
		VCPUs:              sp.Resources.VCPUs,
		MemoryMiB:          sp.Resources.MemoryMiB,
		DiskGiB:            sp.Resources.DiskGiB,
		DNS:                sp.Network.DNS,
		ImageTag:           "hvm/" + strconv.Itoa(ownerUID) + "/" + sp.Name,
		FirecrackerVersion: m.cfg.FirecrackerVersion,
		KernelPath:         m.cfg.Kernel,
	})
	if err != nil {
		return api.Workspace{}, err
	}
	user, imaged, err := m.build(ctx, w, sp.Build.Dockerfile, buildCtx, log)
	if err == nil {
		err = m.st.SetDefaultUser(ctx, w.ID, user)
	}
	if err != nil {
		// Clean up even when the request's context is what failed.
		cleanup := context.WithoutCancel(ctx)
		if imaged {
			// The user image may exist by now; a Remove would drop it, so
			// drop it here. Missing is the usual failure and not worth more
			// than a debug line.
			if err := m.cfg.NewRunner(nil).Run(cleanup, "docker", "rmi", w.ImageTag+":user"); err != nil {
				slog.Debug("remove image of failed create", "workspace", w.ID, "image", w.ImageTag+":user", "err", err)
			}
		}
		return api.Workspace{}, errors.Join(err, os.RemoveAll(m.dir(w.ID)), m.st.Delete(cleanup, w.ID))
	}
	w.DefaultUser = user
	return m.toAPI(w), nil
}

// insert records w once its owner's quota allows it, holding createMu
// across the check and the insert.
func (m *Manager) insert(ctx context.Context, w store.Workspace) (store.Workspace, error) {
	m.createMu.Lock()
	defer m.createMu.Unlock()
	if err := m.checkQuota(ctx, w); err != nil {
		return store.Workspace{}, err
	}
	return m.st.Create(ctx, w)
}

// checkQuota fails with ErrQuota if adding w to its owner's workspaces would
// pass a limit of the Manager's Quota.
func (m *Manager) checkQuota(ctx context.Context, w store.Workspace) error {
	q := m.cfg.Quota
	if q == (Quota{}) {
		return nil
	}
	rows, err := m.st.List(ctx, w.OwnerUID, false)
	if err != nil {
		return err
	}
	var used Quota
	for _, r := range rows {
		used.Workspaces++
		used.VCPUs += r.VCPUs
		used.MemoryMiB += r.MemoryMiB
		used.DiskGiB += r.DiskGiB
	}
	for _, l := range []struct {
		name                 string
		limit, used, request int
	}{
		{"workspaces", q.Workspaces, used.Workspaces, 1},
		{"vcpus", q.VCPUs, used.VCPUs, w.VCPUs},
		{"memory_mib", q.MemoryMiB, used.MemoryMiB, w.MemoryMiB},
		{"disk_gib", q.DiskGiB, used.DiskGiB, w.DiskGiB},
	} {
		if l.limit > 0 && l.used+l.request > l.limit {
			return fmt.Errorf("%w: %s: %d in use, %d requested, limit %d", ErrQuota, l.name, l.used, l.request, l.limit)
		}
	}
	return nil
}

// build turns the build context into w's root disk at <dir>/rootfs.ext4,
// working in <dir>/build and removing it when done. The image carries w's
// ssh host key, generated at hostKeyPath(dir), and authorizes its owner's
// key, generated at keyPath on the owner's first create. defaultUser is the
// image's default user as image.DockerBuildx.Build reports it. imaged reports
// whether the image build was started, after which <ImageTag>:user may exist.
func (m *Manager) build(ctx context.Context, w store.Workspace, dockerfile string, buildCtx io.Reader, log io.Writer) (defaultUser string, imaged bool, err error) {
	dir := m.dir(w.ID)
	work := filepath.Join(dir, "build")
	ctxDir := filepath.Join(work, "context")
	if err := os.MkdirAll(ctxDir, 0o700); err != nil {
		return "", false, err
	}
	if err := buildctx.Extract(buildCtx, ctxDir, m.cfg.MaxContext); err != nil {
		return "", false, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := checkDockerfile(ctxDir, dockerfile); err != nil {
		return "", false, err
	}
	_, ownerPub, err := sshkey.Ensure(m.keyPath(w.OwnerUID), ownerKeyComment(w.OwnerUID))
	if err != nil {
		return "", false, err
	}
	hostKey, hostPub, err := sshkey.Ensure(hostKeyPath(dir), "hvm host "+w.ID)
	if err != nil {
		return "", false, err
	}
	tarPath := filepath.Join(work, "rootfs.tar")
	builder := image.DockerBuildx{Run: m.cfg.NewRunner(log), WorkDir: work, Agent: m.cfg.Agent}
	defaultUser, err = builder.Build(ctx, image.BuildRequest{
		ContextDir:    ctxDir,
		Dockerfile:    filepath.Join(ctxDir, dockerfile),
		Tag:           w.ImageTag,
		OutputTar:     tarPath,
		HostKey:       hostKey,
		HostKeyPub:    hostPub,
		AuthorizedKey: ownerPub,
	})
	if err != nil {
		return "", true, err
	}
	plan, err := network.PlanFor(w.Idx)
	if err != nil {
		return "", true, err
	}
	root := filepath.Join(work, "root")
	if err := os.Mkdir(root, 0o700); err != nil {
		return "", true, err
	}
	r := m.cfg.NewRunner(log)
	if err := storage.ExtractTar(ctx, r, tarPath, root); err != nil {
		return "", true, err
	}
	if err := storage.Finalize(root, storage.GuestIdentity{
		Hostname: w.Name, Addr: plan.GuestAddr, Gateway: plan.Gateway, DNS: w.DNS,
	}); err != nil {
		return "", true, err
	}
	if err := storage.MakeExt4(ctx, r, root, filepath.Join(dir, "rootfs.ext4"), int64(w.DiskGiB)<<30, storage.RootOptions); err != nil {
		return "", true, err
	}
	return defaultUser, true, os.RemoveAll(work)
}

// checkDockerfile requires dockerfile to be a regular file inside the
// extracted context ctxDir. Extract stores symlinks verbatim, so a symlinked
// Dockerfile could otherwise make docker read a file outside the context.
func checkDockerfile(ctxDir, dockerfile string) error {
	root, err := os.OpenRoot(ctxDir)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Lstat(dockerfile)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("%w: dockerfile %s: not a regular file in the context", ErrInvalid, dockerfile)
	}
	return nil
}
