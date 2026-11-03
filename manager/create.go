package manager

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/buildctx"
	"github.com/kenaucly/hvm/image"
	"github.com/kenaucly/hvm/internal/run"
	"github.com/kenaucly/hvm/internal/sshkey"
	"github.com/kenaucly/hvm/spec"
	"github.com/kenaucly/hvm/storage"
	"github.com/kenaucly/hvm/store"
)

// Create builds ownerUID's workspace cs from the build context tar stream
// buildCtx and registers it stopped, recording the image's default user. The
// output of the build commands goes to log, and nothing else does. With
// cs.Data, the workspace also gets a data disk seeded from the image's
// directory at its mount path; cs.Secrets are stored with the record, and
// cs.Hooks with on_create pending, and on_data_create pending with cs.Data,
// for the first start to run. cs.Env and cs.Workdir are stored as given, and
// the image's ENV and WORKDIR as the build reports them. The record carries
// the buildctx.Digest of buildCtx with cs's Dockerfile and the
// image.SecretsDigest of the secrets the Dockerfile mounts, and wire.Protocol
// as the protocol of the agent baked into the image. An invalid spec, secret
// list, build context or Dockerfile, or a data mount path that is not a
// directory in the image, fails with an error wrapping ErrInvalid; a disk too
// small for its contents with storage.ErrDiskTooSmall; an existing name with
// store.ErrExists. Secrets and environment whose Setup does not fit one wire
// frame, measured after the build by checkSetupFrame, fail with ErrInvalid.
// A failure after the workspace is registered removes it and its directory
// again.
func (m *Manager) Create(ctx context.Context, ownerUID int, cs api.CreateSpec, buildCtx io.Reader, log io.Writer) (api.Workspace, error) {
	sp, err := specFromCreate(cs, m.cfg.DefaultDNS)
	if err != nil {
		return api.Workspace{}, err
	}
	secretList, err := secretRows(cs.Secrets)
	if err != nil {
		return api.Workspace{}, err
	}

	unlock, err := m.lock(ownerUID, sp.Name)
	if err != nil {
		return api.Workspace{}, err
	}
	defer unlock()

	row := store.Workspace{
		Name:               sp.Name,
		OwnerUID:           ownerUID,
		VCPUs:              sp.Resources.VCPUs,
		MemoryMiB:          sp.Resources.MemoryMiB,
		DiskGiB:            sp.Resources.DiskGiB,
		DNS:                sp.Network.DNS,
		ImageTag:           "hvm/" + strconv.Itoa(ownerUID) + "/" + sp.Name,
		FirecrackerVersion: m.cfg.FirecrackerVersion,
		KernelPath:         m.cfg.Kernel,
		Hooks:              sp.Hooks,
		Env:                sp.Env,
		Workdir:            sp.Workdir,
		// The new root disk has yet to run on_create, and the new data
		// disk, when there is one, on_data_create.
		CreatePending:     true,
		DataCreatePending: sp.Data != nil,
	}
	if sp.Data != nil {
		row.DataMount, row.DataGiB = sp.Data.Mount, sp.Data.SizeGiB
	}
	w, err := m.insert(ctx, row, secretList)
	if err != nil {
		return api.Workspace{}, err
	}
	res, imaged, err := m.build(ctx, w, sp.Build.Dockerfile, cs.Secrets, buildCtx, log, hasData(w))
	if err == nil {
		// The row is inserted before the build, which is what reads the
		// upload, so the default user, the digests and the image's ENV and
		// WORKDIR are written after it; the setup frame can only be measured
		// once the image's ENV is known.
		w.DefaultUser, w.ContextDigest = res.DefaultUser, res.ContextDigest
		w.BuildSecretsDigest, w.AgentProtocol = res.BuildSecretsDigest, wire.Protocol
		w.ImageEnv, w.ImageWorkdir = res.ImageEnv, res.ImageWorkdir
		err = checkSetupFrame(w, secretList)
	}
	if err == nil {
		err = m.commit(m.dir(w.ID), res)
	}
	if err == nil {
		err = m.st.UpdateSpec(ctx, w.ID, specUpdateOf(w))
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
	return m.toAPI(ctx, w), nil
}

// specFromCreate validates cs as Create always has and returns the spec with
// defaults applied, data, env and workdir included; an empty dns list gets
// a copy of defaultDNS. Errors wrap ErrInvalid.
func specFromCreate(cs api.CreateSpec, defaultDNS []string) (spec.Workspace, error) {
	sp := spec.Workspace{
		Name:    cs.Name,
		Build:   spec.Build{Dockerfile: cs.Dockerfile},
		Network: spec.Network{DNS: cs.Network.DNS},
		Hooks:   cs.Hooks,
		Env:     cs.Env,
		Workdir: cs.Workdir,
	}
	if cs.Data != nil {
		sp.Data = &spec.Data{Mount: cs.Data.Mount}
	}
	sp.ApplyDefaults()
	if len(sp.Network.DNS) == 0 {
		sp.Network.DNS = slices.Clone(defaultDNS)
	}
	// Sizes given in the request replace the defaults, a 0 included, so
	// that Validate sees exactly what the caller asked for.
	type size struct{ given, dst *int }
	sizes := []size{{cs.Resources.VCPUs, &sp.Resources.VCPUs}, {cs.Resources.MemoryMiB, &sp.Resources.MemoryMiB}, {cs.Resources.DiskGiB, &sp.Resources.DiskGiB}}
	if cs.Data != nil {
		sizes = append(sizes, size{cs.Data.SizeGiB, &sp.Data.SizeGiB})
	}
	for _, s := range sizes {
		if s.given != nil {
			*s.dst = *s.given
		}
	}
	if err := sp.Validate(); err != nil {
		return spec.Workspace{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if !filepath.IsLocal(sp.Build.Dockerfile) {
		return spec.Workspace{}, fmt.Errorf("%w: dockerfile: must be a relative path inside the context, got %q", ErrInvalid, sp.Build.Dockerfile)
	}
	return sp, nil
}

// insert records w with the secrets list once its owner's quota allows it,
// holding createMu across the check and the insert.
func (m *Manager) insert(ctx context.Context, w store.Workspace, list []store.Secret) (store.Workspace, error) {
	m.createMu.Lock()
	defer m.createMu.Unlock()
	if err := m.checkQuota(ctx, w, ""); err != nil {
		return store.Workspace{}, err
	}
	return m.st.Create(ctx, w, list)
}

// checkQuota fails with ErrQuota if adding w to its owner's workspaces would
// pass a limit of the Manager's Quota. A workspace's disk usage is its root
// disk and its data disk together. exclude is the id of a workspace whose
// current sizes are left out of the usage, "" for a create.
func (m *Manager) checkQuota(ctx context.Context, w store.Workspace, exclude string) error {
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
		if r.ID == exclude {
			continue
		}
		used.Workspaces++
		used.VCPUs += r.VCPUs
		used.MemoryMiB += r.MemoryMiB
		used.DiskGiB += r.DiskGiB + r.DataGiB
	}
	for _, l := range []struct {
		name                 string
		limit, used, request int
	}{
		{"workspaces", q.Workspaces, used.Workspaces, 1},
		{"vcpus", q.VCPUs, used.VCPUs, w.VCPUs},
		{"memory_mib", q.MemoryMiB, used.MemoryMiB, w.MemoryMiB},
		{"disk_gib", q.DiskGiB, used.DiskGiB, w.DiskGiB + w.DataGiB},
	} {
		if l.limit > 0 && l.used+l.request > l.limit {
			return fmt.Errorf("%w: %s: %d in use, %d requested, limit %d", ErrQuota, l.name, l.used, l.request, l.limit)
		}
	}
	return nil
}

// snapshotGiB is the GiB a snapshot's memory file of memoryMiB takes in the
// snapshot quota, rounded up.
func snapshotGiB(memoryMiB int) int {
	return (memoryMiB + 1023) / 1024
}

// checkSnapshotQuota fails with ErrQuota if request more GiB of snapshots
// would take w's owner past the Manager's Quota.SnapshotGiB. The usage
// counts every labelled snapshot of the owner, creating or ready, at its
// disk and data sizes, and the memory of every other workspace of the owner
// that holds a snapshot or is being suspended, w's own left out. The caller
// holds createMu, so that the usage does not change before the request is
// recorded.
func (m *Manager) checkSnapshotQuota(ctx context.Context, w store.Workspace, request int) error {
	limit := m.cfg.Quota.SnapshotGiB
	if limit == 0 {
		return nil
	}
	rows, err := m.st.List(ctx, w.OwnerUID, false)
	if err != nil {
		return err
	}
	snapshots, err := m.st.ListSnapshots(ctx, w.OwnerUID, false)
	if err != nil {
		return err
	}
	used := 0
	for _, r := range rows {
		if (hasSnapshot(r) || r.State == store.StateSuspending) && r.ID != w.ID {
			used += snapshotGiB(r.MemoryMiB)
		}
	}
	for _, sn := range snapshots {
		used += sn.DiskGiB + sn.DataGiB
	}
	if used+request > limit {
		return fmt.Errorf("%w: snapshot_gib: %d in use, %d requested, limit %d", ErrQuota, used, request, limit)
	}
	return nil
}

// buildResult is what build leaves in <dir>/build.
type buildResult struct {
	DefaultUser   string
	Rootfs        string // <dir>/build/rootfs.ext4
	Data          string // <dir>/build/data.ext4, "" when not seeded
	ContextDigest string // buildctx.Digest of the upload with the Dockerfile
	// BuildSecretsDigest is image.SecretsDigest of the secrets and ssh ids
	// the Dockerfile mounts, "" when it mounts none that has a value.
	BuildSecretsDigest string
	// ImageEnv and ImageWorkdir are the image's ENV, as NAME=value in its
	// order, and its WORKDIR, as image.DockerBuildx.Build reports them.
	ImageEnv     []string
	ImageWorkdir string
}

// build builds w's image and root disk into <dir>/build, seeding a data disk
// there too when seedData is set (w.DataMount and w.DataGiB say where and how
// big). It leaves <dir>/build in place for commit or the caller to remove, and
// makes it afresh, replacing any left by an earlier build. It reads buildCtx
// once, extracting it and taking its buildctx.Digest with dockerfile as
// res.ContextDigest. Every one of secrets, build-only ones included, is
// passed to the user build as a BuildKit secret, in order, and each ssh id
// the Dockerfile mounts that names one of them is offered with --ssh. When
// the Dockerfile mounts a secret or an ssh id, the user build skips the
// cache for the closure of stages image.SecretMounts reports, the mounting
// stages and those that take from them, since BuildKit serves a COPY --from
// of a rerun stage from the cache keyed by the step's definition; a mount
// it cannot pin to a stage name runs the whole user build without the
// cache. res.BuildSecretsDigest is image.SecretsDigest of the mounted
// secrets and ssh ids. The image carries w's ssh host key, generated at
// hostKeyPath(dir), and authorizes its owner's key, generated at keyPath on
// the owner's first create. res.DefaultUser is the image's default user and
// res.ImageEnv and res.ImageWorkdir its ENV and WORKDIR as
// image.DockerBuildx.Build reports them, and the family Build detects from the
// image's os-release is written to log as "family: <name>"; an image no family
// supports fails with an error wrapping ErrInvalid and image.ErrUnsupported.
// When w has a data disk, seeded or not, the image's directory at w.DataMount
// is left empty in the root disk as the mount point, its contents seeding the
// data disk when seedData is set and dropped otherwise; a mount path that is
// not a directory in the image fails with an error wrapping ErrInvalid and
// storage.ErrSeed before any disk is made. imaged reports whether the image
// build was started, after which <ImageTag>:user may exist.
func (m *Manager) build(ctx context.Context, w store.Workspace, dockerfile string, secrets []api.Secret, buildCtx io.Reader, log io.Writer, seedData bool) (res buildResult, imaged bool, err error) {
	dir := m.dir(w.ID)
	work := filepath.Join(dir, "build")
	ctxDir := filepath.Join(work, "context")
	if err := os.RemoveAll(work); err != nil {
		return buildResult{}, false, err
	}
	if err := os.MkdirAll(ctxDir, 0o700); err != nil {
		return buildResult{}, false, err
	}
	digest, err := buildctx.ExtractDigest(buildCtx, ctxDir, m.cfg.MaxContext, dockerfile)
	if err != nil {
		return buildResult{}, false, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	content, err := readDockerfile(ctxDir, dockerfile)
	if err != nil {
		return buildResult{}, false, err
	}
	mounts := image.SecretMounts(content)
	values := make(map[string][]byte, len(secrets))
	buildSecrets := make([]image.BuildSecret, 0, len(secrets))
	for _, s := range secrets {
		values[s.Name] = s.Value
		buildSecrets = append(buildSecrets, image.BuildSecret{Name: s.Name, Value: s.Value})
	}
	_, ownerPub, err := sshkey.Ensure(m.keyPath(w.OwnerUID), ownerKeyComment(w.OwnerUID))
	if err != nil {
		return buildResult{}, false, err
	}
	hostKey, hostPub, err := sshkey.Ensure(hostKeyPath(dir), "hvm host "+w.ID)
	if err != nil {
		return buildResult{}, false, err
	}
	tarPath := filepath.Join(work, "rootfs.tar")
	builder := image.DockerBuildx{Run: m.cfg.NewRunner(log), WorkDir: work, Agent: m.cfg.Agent}
	info, err := builder.Build(ctx, image.BuildRequest{
		ContextDir:    ctxDir,
		Dockerfile:    filepath.Join(ctxDir, dockerfile),
		Tag:           w.ImageTag,
		OutputTar:     tarPath,
		HostKey:       hostKey,
		HostKeyPub:    hostPub,
		AuthorizedKey: ownerPub,
		Secrets:       buildSecrets,
		SSH:           mounts.SSH,
		NoCache:       mounts.Unnamed,
		NoCacheStages: mounts.Stages,
	})
	if errors.Is(err, image.ErrUnsupported) {
		return buildResult{}, true, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err != nil {
		return buildResult{}, true, err
	}
	fmt.Fprintf(log, "family: %s\n", info.Family)
	root := filepath.Join(work, "root")
	if err := os.Mkdir(root, 0o700); err != nil {
		return buildResult{}, true, err
	}
	r := m.cfg.NewRunner(log)
	if err := storage.ExtractTar(ctx, r, tarPath, root); err != nil {
		return buildResult{}, true, err
	}
	if err := storage.Finalize(root, storage.GuestIdentity{Hostname: w.Name, DNS: w.DNS}); err != nil {
		return buildResult{}, true, err
	}
	res = buildResult{DefaultUser: info.DefaultUser, Rootfs: filepath.Join(work, "rootfs.ext4"), ContextDigest: digest,
		BuildSecretsDigest: image.SecretsDigest(mounts.Mounted(), values)}
	res.ImageEnv, res.ImageWorkdir = info.Env, info.WorkDir
	if hasData(w) {
		// The mount path's contents leave root before the root disk is made:
		// they seed the data disk, or are dropped when the disk is kept.
		// work was made afresh above, so work/seed does not exist yet.
		seedDir := filepath.Join(work, "seed")
		// A kept data disk discards the seed and its owner, so a default
		// user missing from the new image's passwd must not fail it.
		owner := func() (string, error) { return "0:0", nil }
		if seedData {
			owner = seedOwner(root, info.DefaultUser)
		}
		seed, err := storage.PrepareSeed(root, seedDir, w.DataMount, owner)
		if errors.Is(err, storage.ErrSeed) {
			return buildResult{}, true, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		if err != nil {
			return buildResult{}, true, err
		}
		if seedData {
			data, err := m.makeDataDisk(ctx, r, w, seed, work)
			if err != nil {
				return buildResult{}, true, err
			}
			res.Data = data
		} else if err := os.RemoveAll(seedDir); err != nil {
			return buildResult{}, true, err
		}
	}
	if err := storage.MakeExt4(ctx, r, root, res.Rootfs, int64(w.DiskGiB)<<30, storage.RootExt4Options()); err != nil {
		return buildResult{}, true, err
	}
	return res, true, nil
}

// seedOwner returns the owner func PrepareSeed calls for a mount path absent
// from the image at root: defaultUser's "uid:gid", a defaultUser missing from
// the image's passwd being ErrInvalid.
func seedOwner(root, defaultUser string) func() (string, error) {
	return func() (string, error) {
		o, err := storage.LookupUser(root, defaultUser)
		if errors.Is(err, storage.ErrNoUser) {
			return "", fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		return o, err
	}
}

// makeDataDisk makes the data disk work/data.ext4 from seed, as PrepareSeed
// left it, and returns its path.
func (m *Manager) makeDataDisk(ctx context.Context, r run.Runner, w store.Workspace, seed storage.Seed, work string) (string, error) {
	out := filepath.Join(work, "data.ext4")
	opts := storage.Ext4Options{Label: storage.DataLabel, Owner: seed.Owner}
	if err := storage.MakeExt4(ctx, r, seed.Dir, out, int64(w.DataGiB)<<30, opts); err != nil {
		return "", err
	}
	return out, nil
}

// commit renames the built disks into <dir> and removes <dir>/build, which
// a rename failing part-way removes too.
func (m *Manager) commit(dir string, res buildResult) error {
	work := filepath.Join(dir, "build")
	if err := os.Rename(res.Rootfs, filepath.Join(dir, "rootfs.ext4")); err != nil {
		return errors.Join(err, os.RemoveAll(work))
	}
	if res.Data != "" {
		if err := os.Rename(res.Data, filepath.Join(dir, "data.ext4")); err != nil {
			return errors.Join(err, os.RemoveAll(work))
		}
	}
	return os.RemoveAll(work)
}

// readDockerfile returns the contents of dockerfile, which must be a regular
// file inside the extracted context ctxDir. Extract stores symlinks verbatim,
// so a symlinked Dockerfile could otherwise make docker read a file outside
// the context.
func readDockerfile(ctxDir, dockerfile string) ([]byte, error) {
	root, err := os.OpenRoot(ctxDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	info, err := root.Lstat(dockerfile)
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: dockerfile %s: not a regular file in the context", ErrInvalid, dockerfile)
	}
	f, err := root.Open(dockerfile)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}
