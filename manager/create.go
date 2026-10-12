package manager

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/buildctx"
	"github.com/kenaucly/hvm/image"
	"github.com/kenaucly/hvm/network"
	"github.com/kenaucly/hvm/spec"
	"github.com/kenaucly/hvm/storage"
	"github.com/kenaucly/hvm/store"
)

// Create builds ownerUID's workspace cs from the build context tar stream
// buildCtx and registers it stopped. The output of the build commands goes to
// log, and nothing else does. An invalid spec, build context or Dockerfile
// fails with an error wrapping ErrInvalid; an existing name with
// store.ErrExists. A failure after the workspace is registered removes it
// and its directory again.
func (m *Manager) Create(ctx context.Context, ownerUID int, cs api.CreateSpec, buildCtx io.Reader, log io.Writer) (api.Workspace, error) {
	sp := spec.Workspace{
		Name:      cs.Name,
		Build:     spec.Build{Dockerfile: cs.Dockerfile},
		Resources: spec.Resources{VCPUs: cs.Resources.VCPUs, MemoryMiB: cs.Resources.MemoryMiB, DiskGiB: cs.Resources.DiskGiB},
		Network:   spec.Network{DNS: cs.Network.DNS},
	}
	sp.ApplyDefaults()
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

	w, err := m.st.Create(ctx, store.Workspace{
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
	if err := m.build(ctx, w, sp.Build.Dockerfile, buildCtx, log); err != nil {
		// Clean up even when the request's context is what failed.
		cleanup := context.WithoutCancel(ctx)
		return api.Workspace{}, errors.Join(err, os.RemoveAll(m.dir(w.ID)), m.st.Delete(cleanup, w.ID))
	}
	return toAPI(w), nil
}

// build turns the build context into w's root disk at <dir>/rootfs.ext4,
// working in <dir>/build and removing it when done.
func (m *Manager) build(ctx context.Context, w store.Workspace, dockerfile string, buildCtx io.Reader, log io.Writer) error {
	dir := m.dir(w.ID)
	work := filepath.Join(dir, "build")
	ctxDir := filepath.Join(work, "context")
	if err := os.MkdirAll(ctxDir, 0o700); err != nil {
		return err
	}
	if err := buildctx.Extract(buildCtx, ctxDir, m.cfg.MaxContext); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := checkDockerfile(ctxDir, dockerfile); err != nil {
		return err
	}
	tarPath := filepath.Join(work, "rootfs.tar")
	builder := image.DockerBuildx{Run: m.cfg.NewRunner(log), WorkDir: work}
	if err := builder.Build(ctx, image.BuildRequest{
		ContextDir: ctxDir,
		Dockerfile: filepath.Join(ctxDir, dockerfile),
		Tag:        w.ImageTag,
		OutputTar:  tarPath,
	}); err != nil {
		return err
	}
	plan, err := network.PlanFor(w.Idx)
	if err != nil {
		return err
	}
	root := filepath.Join(work, "root")
	if err := os.Mkdir(root, 0o700); err != nil {
		return err
	}
	r := m.cfg.NewRunner(log)
	if err := storage.ExtractTar(ctx, r, tarPath, root); err != nil {
		return err
	}
	if err := storage.Finalize(root, storage.GuestIdentity{
		Hostname: w.Name, Addr: plan.GuestAddr, Gateway: plan.Gateway, DNS: w.DNS,
	}); err != nil {
		return err
	}
	if err := storage.MakeExt4(ctx, r, root, filepath.Join(dir, "rootfs.ext4"), int64(w.DiskGiB)<<30); err != nil {
		return err
	}
	return os.RemoveAll(work)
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
