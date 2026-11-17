package manager_test

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/buildctx"
	"github.com/kenaucly/hvm/guest/guesttest"
	"github.com/kenaucly/hvm/image"
	"github.com/kenaucly/hvm/internal/sshkey/sshkeytest"
	. "github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/storage"
	"github.com/kenaucly/hvm/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateBuildsAndRegisters(t *testing.T) {
	f := newFixture(t)
	var log bytes.Buffer
	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo"}, contextTar(t), &log)
	require.NoError(t, err)
	assert.Equal(t, "demo", w.Name)
	assert.Equal(t, 1000, w.OwnerUID)
	assert.Equal(t, "stopped", w.State)
	assert.Equal(t, [3]int{2, 2048, 10}, [3]int{w.VCPUs, w.MemoryMiB, w.DiskGiB})
	assert.Equal(t, []string{"1.1.1.1"}, w.DNS)
	assert.Equal(t, "hvm/1000/demo", w.ImageTag)
	assert.Equal(t, "172.16.0.2/30", w.Address)
	assert.Equal(t, "172.16.0.1", w.Gateway)
	assert.Equal(t, "hvm-vm-"+w.ID+".service", w.Unit)
	assert.Equal(t, "root", w.DefaultUser)
	assert.NotEmpty(t, w.HostKey)
	dir := filepath.Join(f.data, "vms", w.ID)
	ctxDir := filepath.Join(dir, "build", "context")
	calls := f.r.calls()
	assert.Equal(t, "docker buildx build --builder default --load -t hvm/1000/demo:user -f "+filepath.Join(ctxDir, "Dockerfile.hvm")+" "+ctxDir, calls[0])
	assert.Equal(t, "docker image inspect --format {{json .Config}} hvm/1000/demo:user", calls[1])
	assert.Equal(t, "docker run --rm --network none --entrypoint cat hvm/1000/demo:user /etc/os-release", calls[2])
	assert.Contains(t, log.String(), "family: debian\n")
	assert.Contains(t, calls[3], "--output type=tar,dest="+filepath.Join(dir, "build", "rootfs.tar"))
	assert.Contains(t, calls[4], "tar --numeric-owner")
	assert.Contains(t, calls[5], "mkfs.ext4")
	assert.Contains(t, calls[5], filepath.Join(dir, "build", "rootfs.ext4"), "built in the work directory")
	assert.FileExists(t, filepath.Join(dir, "rootfs.ext4"), "then moved into place")
	assert.NoFileExists(t, filepath.Join(dir, "data.ext4"))
	assert.Empty(t, w.DataMount)
	assert.Zero(t, w.DataGiB)
	assert.NoDirExists(t, filepath.Join(dir, "build"))
	row, err := f.st.Get(ctx, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, w.ID, row.ID)
}

func TestCreateWithDataDisk(t *testing.T) {
	f := newFixture(t)
	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(20)}}, contextTar(t), io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "/home", w.DataMount)
	assert.Equal(t, 20, w.DataGiB)
	dir := filepath.Join(f.data, "vms", w.ID)
	assert.FileExists(t, filepath.Join(dir, "data.ext4"))
	assert.FileExists(t, filepath.Join(dir, "rootfs.ext4"))
	info, err := os.Stat(filepath.Join(dir, "data.ext4"))
	require.NoError(t, err)
	assert.Equal(t, int64(20)<<30, info.Size())
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	calls := f.r.calls()
	data := calls[len(calls)-2] // the data disk's mkfs comes before the root disk's
	assert.Contains(t, data, "mkfs.ext4")
	assert.Contains(t, data, "-L hvm-data -E root_owner=0:0 -d "+filepath.Join(dir, "build", "seed"))
	assert.Contains(t, calls[len(calls)-1], "-L hvm-root")
	assert.NoDirExists(t, filepath.Join(dir, "build"))
	row := storeRow(t, f, w.ID)
	assert.Equal(t, [2]any{"/home", 20}, [2]any{row.DataMount, row.DataGiB})
	got, err := f.m.Get(ctx, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, [2]any{"/home", 20}, [2]any{got.DataMount, got.DataGiB})
}

func TestCreateDataDefaults(t *testing.T) {
	f := newFixture(t)
	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "a", Data: &api.DataSpec{}}, contextTar(t), io.Discard)
	require.NoError(t, err)
	assert.Equal(t, [2]any{"/home", 10}, [2]any{w.DataMount, w.DataGiB})
	assert.FileExists(t, filepath.Join(f.data, "vms", w.ID, "data.ext4"))
	w, err = f.m.Create(ctx, 1000, api.CreateSpec{Name: "b"}, contextTar(t), io.Discard)
	require.NoError(t, err)
	assert.Equal(t, [2]any{"", 0}, [2]any{w.DataMount, w.DataGiB})
	assert.NoFileExists(t, filepath.Join(f.data, "vms", w.ID, "data.ext4"))
}

func TestCreateDataSeedsOwnerFromDefaultUser(t *testing.T) {
	tree := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tree, "etc"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tree, "etc", "passwd"), []byte("root:x:0:0::/root:/bin/sh\ndev:x:1001:1002::/srv/dev:/bin/sh\n"), 0o644))
	f := newFixture(t)
	f.r.tree = tree
	f.r.output("docker image inspect", imageConfig("dev\n"))
	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/srv/data"}}, contextTar(t), io.Discard)
	require.NoError(t, err)
	calls := f.r.calls()
	assert.Contains(t, calls[len(calls)-2], "-L hvm-data -E root_owner=1001:1002 -d "+filepath.Join(f.data, "vms", w.ID, "build", "seed"),
		"an absent mount path is owned by the default user")
}

// passwdWithoutDev is an image tree whose etc/passwd has no dev user.
func passwdWithoutDev(t *testing.T) string {
	t.Helper()
	tree := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tree, "etc"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tree, "etc", "passwd"), []byte("root:x:0:0::/root:/bin/sh\n"), 0o644))
	return tree
}

func TestCreateMissingUserIsInvalid(t *testing.T) {
	f := newFixture(t)
	f.r.tree = passwdWithoutDev(t)
	f.r.output("docker image inspect", imageConfig("dev\n"))
	_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/srv/data"}}, contextTar(t), io.Discard)
	assert.ErrorIs(t, err, ErrInvalid)
	assert.ErrorIs(t, err, storage.ErrNoUser)
	assert.ErrorContains(t, err, `default user "dev" not found in the image`)
	_, err = f.st.Get(ctx, 1000, "demo")
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestCreatePresentMountNeedsNoUser(t *testing.T) {
	tree := passwdWithoutDev(t)
	require.NoError(t, os.Mkdir(filepath.Join(tree, "home"), 0o755))
	f := newFixture(t)
	f.r.tree = tree
	f.r.output("docker image inspect", imageConfig("dev\n"))
	_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/home"}}, contextTar(t), io.Discard)
	require.NoError(t, err, "the mount point's own owner is used, so the user is never looked up")
}

func TestCreateDataSeedRefusesFile(t *testing.T) {
	tree := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tree, "data"), []byte("x"), 0o644))
	f := newFixture(t)
	f.r.tree = tree
	_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/data"}}, contextTar(t), io.Discard)
	assert.ErrorIs(t, err, ErrInvalid)
	assert.ErrorIs(t, err, storage.ErrSeed)
	assert.ErrorContains(t, err, "data mount /data is not a directory in the image")
	_, err = f.st.Get(ctx, 1000, "demo")
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.Contains(t, f.r.calls(), "docker rmi hvm/1000/demo:user", "the user image is dropped")
}

func TestCreateDataDiskTooSmallRegistersNothing(t *testing.T) {
	// The fixture's tar is faked, so the extracted tree is empty unless the
	// seqRunner's tree field names a directory to copy into tar's -C target.
	tree := t.TempDir()
	big := filepath.Join(tree, "home", "big")
	require.NoError(t, os.MkdirAll(filepath.Dir(big), 0o755))
	bf, err := os.Create(big)
	require.NoError(t, err)
	require.NoError(t, bf.Truncate(900<<20)) // sparse and hard-linked into the build, so it costs no disk, but counts as 900 MiB
	require.NoError(t, bf.Close())
	f := newFixture(t)
	f.r.tree = tree
	_, err = f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Data: &api.DataSpec{SizeGiB: api.Int(1)}}, contextTar(t), io.Discard)
	assert.ErrorIs(t, err, storage.ErrDiskTooSmall)
	_, err = f.st.Get(ctx, 1000, "demo")
	assert.ErrorIs(t, err, store.ErrNotFound)
	entries, _ := os.ReadDir(filepath.Join(f.data, "vms"))
	assert.Empty(t, entries)
}

func TestCreateQuotaCountsDataDisk(t *testing.T) {
	f := newFixture(t)
	f.m = New(f.cfgWith(func(c *Config) { c.Quota = Quota{DiskGiB: 25} }), f.st)
	_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "a", Resources: res(1, 256, 10), Data: &api.DataSpec{SizeGiB: api.Int(20)}}, contextTar(t), io.Discard)
	require.ErrorIs(t, err, ErrQuota)
	assert.EqualError(t, err, "quota exceeded: disk_gib: 0 in use, 30 requested, limit 25")
	_, err = f.m.Create(ctx, 1000, api.CreateSpec{Name: "a", Resources: res(1, 256, 10), Data: &api.DataSpec{SizeGiB: api.Int(10)}}, contextTar(t), io.Discard)
	require.NoError(t, err)
	_, err = f.m.Create(ctx, 1000, api.CreateSpec{Name: "b", Resources: res(1, 256, 5), Data: &api.DataSpec{SizeGiB: api.Int(1)}}, contextTar(t), io.Discard)
	require.ErrorIs(t, err, ErrQuota)
	assert.EqualError(t, err, "quota exceeded: disk_gib: 20 in use, 6 requested, limit 25", "the data disk counts as used too")
}

func TestCreateRejectsBadMount(t *testing.T) {
	f := newFixture(t)
	_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/usr"}}, contextTar(t), io.Discard)
	assert.ErrorIs(t, err, ErrInvalid)
	assert.ErrorContains(t, err, "data.mount: /usr is a path the image owns")
	_, err = f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Data: &api.DataSpec{SizeGiB: api.Int(0)}}, contextTar(t), io.Discard)
	assert.ErrorIs(t, err, ErrInvalid)
	assert.ErrorContains(t, err, "data.size_gib: must be 1-1024, got 0", "an explicit 0 is refused, not defaulted")
	assert.Empty(t, f.r.calls())
}

func TestHostKeyInAPIAndSSHKeyPerOwner(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "a")
	hostPub, _ := os.ReadFile(filepath.Join(f.data, "vms", w.ID, "ssh_host_ed25519_key.pub"))
	assert.Equal(t, strings.TrimSpace(string(hostPub)), w.HostKey)
	got, err := f.m.Get(ctx, 1000, "a")
	require.NoError(t, err)
	assert.Equal(t, w.HostKey, got.HostKey, "Get reads the key too")
	list, _ := f.m.List(ctx, 1000, false)
	assert.Equal(t, w.HostKey, list[0].HostKey)

	ownerPub, _ := os.ReadFile(filepath.Join(f.data, "keys", "1000", "id_ed25519.pub"))
	key, err := f.m.SSHKey(ctx, 1000)
	require.NoError(t, err)
	assert.Equal(t, string(ownerPub), key.Public)
	assert.True(t, strings.HasPrefix(key.Private, "-----BEGIN OPENSSH PRIVATE KEY-----\n"))
	other, err := f.m.SSHKey(ctx, 1001)
	require.NoError(t, err)
	assert.NotEqual(t, key.Public, other.Public, "one key per owner")
	info, err := os.Stat(filepath.Join(f.data, "keys", "1001"))
	require.NoError(t, err, "SSHKey creates the key of an owner without workspaces")
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
}

func TestCreateRecordsDefaultUser(t *testing.T) {
	for in, want := range map[string]string{"": "", "root\n": "root", "vscode\n": "vscode", "vscode:vscode\n": "vscode", "1001\n": "dev", "1002\n": "1002"} {
		f := newFixture(t)
		f.r.output("docker image inspect", imageConfig(in))
		f.r.output("docker run --rm --network none --entrypoint getent hvm/1000/demo:user passwd 1001", "dev:x:1001:1001::/home/dev:/bin/sh\n")
		f.r.fail("docker run --rm --network none --entrypoint getent hvm/1000/demo:user passwd 1002", errors.New("exit status 2"))
		w := f.create(t, 1000, "demo")
		row, err := f.st.Get(ctx, 1000, "demo")
		require.NoError(t, err)
		assert.Equal(t, want, row.DefaultUser, "%q", in)
		wantAPI := want
		if wantAPI == "" {
			wantAPI = "root"
		}
		assert.Equal(t, wantAPI, w.DefaultUser, "%q", in)
		assert.Contains(t, f.r.calls(), "docker image inspect --format {{json .Config}} hvm/1000/demo:user")
	}
}

func TestCreateBakesKeys(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "a")
	ownerKey := filepath.Join(f.data, "keys", "1000", "id_ed25519")
	hostKey := filepath.Join(f.data, "vms", w.ID, "ssh_host_ed25519_key")
	for path, mode := range map[string]os.FileMode{filepath.Dir(ownerKey): 0o700, ownerKey: 0o600, ownerKey + ".pub": 0o644, hostKey: 0o600, hostKey + ".pub": 0o644} {
		info, err := os.Stat(path)
		require.NoError(t, err, path)
		assert.Equal(t, mode, info.Mode().Perm(), path)
	}
	hostPub, _ := os.ReadFile(hostKey + ".pub")
	assert.True(t, strings.HasPrefix(string(hostPub), "ssh-ed25519 AAAA"), string(hostPub))
	assert.True(t, strings.HasSuffix(string(hostPub), " hvm host "+w.ID+"\n"), string(hostPub))
	ownerPub, _ := os.ReadFile(ownerKey + ".pub")
	assert.True(t, strings.HasSuffix(string(ownerPub), " hvm owner 1000\n"), string(ownerPub))

	b := f.create(t, 1000, "b")
	hostPub2, _ := os.ReadFile(filepath.Join(f.data, "vms", b.ID, "ssh_host_ed25519_key.pub"))
	assert.NotEqual(t, string(hostPub), string(hostPub2), "one host key per workspace")
	ownerPub2, _ := os.ReadFile(ownerKey + ".pub")
	assert.Equal(t, string(ownerPub), string(ownerPub2), "the owner key is reused across creates")

	require.NoError(t, f.m.Remove(ctx, 1000, "a", false))
	assert.NoFileExists(t, hostKey)
	assert.FileExists(t, ownerKey, "the owner key outlives the workspace")
}

func TestCreateCustomSpec(t *testing.T) {
	f := newFixture(t)
	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "big", Dockerfile: "docker/Dockerfile", Resources: res(4, 4096, 20), Network: api.Network{DNS: []string{"9.9.9.9"}}}, contextTarWith(t, "docker/Dockerfile"), io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 4, w.VCPUs)
	assert.Contains(t, f.r.calls()[0], "-f "+filepath.Join(f.data, "vms", w.ID, "build", "context", "docker", "Dockerfile"))
	info, err := os.Stat(filepath.Join(f.data, "vms", w.ID, "rootfs.ext4"))
	require.NoError(t, err)
	assert.Equal(t, int64(20)<<30, info.Size()) // MakeExt4 truncates the sparse disk to disk_gib
}

func TestCreateRejectsInvalidSpec(t *testing.T) {
	f := newFixture(t)
	for name, cs := range map[string]api.CreateSpec{
		"bad name":       {Name: "Demo"},
		"escaping file":  {Name: "demo", Dockerfile: "../Dockerfile"},
		"absolute file":  {Name: "demo", Dockerfile: "/Dockerfile"},
		"too many vcpus": {Name: "demo", Resources: api.Resources{VCPUs: api.Int(64)}},
		"zero vcpus":     {Name: "demo", Resources: api.Resources{VCPUs: api.Int(0)}},
		"zero memory":    {Name: "demo", Resources: api.Resources{MemoryMiB: api.Int(0)}},
		"zero disk":      {Name: "demo", Resources: api.Resources{DiskGiB: api.Int(0)}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := f.m.Create(ctx, 1000, cs, contextTar(t), io.Discard)
			assert.ErrorIs(t, err, ErrInvalid)
		})
	}
	assert.Empty(t, f.r.calls())
	rows, _ := f.st.List(ctx, 0, true)
	assert.Empty(t, rows)
}

func TestCreateDuplicateName(t *testing.T) {
	f := newFixture(t)
	f.create(t, 1000, "demo")
	_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard)
	assert.ErrorIs(t, err, store.ErrExists)
	_, err = f.m.Create(ctx, 1001, api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard)
	assert.NoError(t, err)
}

func TestCreateFailureLeavesNothing(t *testing.T) {
	f := newFixture(t)
	f.r.fail("docker buildx build --builder default --output", errors.New("provisioning failed"))
	_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard)
	require.ErrorContains(t, err, "provisioning failed")
	_, err = f.st.Get(ctx, 1000, "demo")
	assert.ErrorIs(t, err, store.ErrNotFound)
	entries, _ := os.ReadDir(filepath.Join(f.data, "vms"))
	assert.Empty(t, entries)
	assert.Contains(t, f.r.calls(), "docker rmi hvm/1000/demo:user", "the user image is dropped")
}

func TestCreateUnsupportedImageIsInvalid(t *testing.T) {
	f := newFixture(t)
	f.r.output("docker run --rm --network none --entrypoint cat", "ID=alpine\n")
	_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard)
	require.ErrorIs(t, err, ErrInvalid)
	assert.ErrorIs(t, err, image.ErrUnsupported)
	assert.ErrorContains(t, err, "unsupported base image: alpine; supported families: debian, rhel")
	_, err = f.st.Get(ctx, 1000, "demo")
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.Contains(t, f.r.calls(), "docker rmi hvm/1000/demo:user", "the image build had started")
	assert.NotContains(t, strings.Join(f.r.calls(), "\n"), "--output type=tar", "no provisioning stage")
	entries, _ := os.ReadDir(filepath.Join(f.data, "vms"))
	assert.Empty(t, entries)
}

// TestCreateOSReleaseReadFailureRemovesImage pins that an image whose
// os-release cannot be read, one without cat among them, is cleaned up like
// any failed build: the row gone, the user image removed, no directory left.
func TestCreateOSReleaseReadFailureRemovesImage(t *testing.T) {
	f := newFixture(t)
	f.r.fail("docker run --rm --network none --entrypoint cat", errors.New("exit status 1"))
	_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard)
	require.ErrorContains(t, err, "read os-release: exit status 1")
	_, err = f.st.Get(ctx, 1000, "demo")
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.Contains(t, f.r.calls(), "docker rmi hvm/1000/demo:user")
	entries, _ := os.ReadDir(filepath.Join(f.data, "vms"))
	assert.Empty(t, entries)
}

func TestCreateFailureBeforeBuildSkipsImageRemoval(t *testing.T) {
	f := newFixture(t)
	_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Dockerfile: "missing"}, contextTar(t), io.Discard)
	require.Error(t, err)
	assert.NotContains(t, strings.Join(f.r.calls(), "\n"), "docker rmi")
}

func TestCreateQuota(t *testing.T) {
	f := newFixture(t)
	f.m = New(f.cfgWith(func(c *Config) { c.Quota = Quota{Workspaces: 2, VCPUs: 4, MemoryMiB: 6144, DiskGiB: 25} }), f.st)
	one := res(2, 2048, 10)
	_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "a", Resources: one}, contextTar(t), io.Discard)
	require.NoError(t, err)
	for name, cs := range map[string]api.CreateSpec{
		"vcpus":      {Name: "b", Resources: res(3, 256, 1)},
		"memory_mib": {Name: "b", Resources: res(1, 4097, 1)},
		"disk_gib":   {Name: "b", Resources: res(1, 256, 16)},
	} {
		_, err := f.m.Create(ctx, 1000, cs, contextTar(t), io.Discard)
		require.ErrorIs(t, err, ErrQuota, name)
		assert.ErrorContains(t, err, name+": ", name)
	}
	_, err = f.m.Create(ctx, 1000, api.CreateSpec{Name: "b", Resources: one}, contextTar(t), io.Discard)
	require.NoError(t, err, "exactly at the limit is allowed")
	_, err = f.m.Create(ctx, 1000, api.CreateSpec{Name: "c", Resources: res(1, 256, 1)}, contextTar(t), io.Discard)
	require.ErrorIs(t, err, ErrQuota)
	assert.ErrorContains(t, err, "workspaces: 2 in use, 1 requested, limit 2")
	_, err = f.st.Get(ctx, 1000, "c")
	assert.ErrorIs(t, err, store.ErrNotFound, "nothing was recorded")
	_, err = f.m.Create(ctx, 1001, api.CreateSpec{Name: "a", Resources: one}, contextTar(t), io.Discard)
	require.NoError(t, err, "the quota is per owner")
	assert.NotContains(t, strings.Join(f.r.calls(), "\n"), "hvm/1000/c:user", "no build was attempted")
}

func TestCreateWithoutQuotaIsUnlimited(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{"a", "b", "c"} {
		_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: name, Resources: res(32, 65536, 1024)}, contextTar(t), io.Discard)
		require.NoError(t, err)
	}
}

func TestSnapshotQuotaRoundsUpAndIsPerOwner(t *testing.T) {
	f := newFixture(t)
	f.m = New(f.cfgWith(func(c *Config) { c.Quota = Quota{SnapshotGiB: 3} }), f.st)
	create := func(owner int, name string, memoryMiB int) store.Workspace {
		_, err := f.m.Create(ctx, owner, api.CreateSpec{Name: name, Resources: api.Resources{MemoryMiB: api.Int(memoryMiB)}}, contextTar(t), io.Discard)
		require.NoError(t, err)
		w, err := f.st.Get(ctx, owner, name)
		require.NoError(t, err)
		require.Equal(t, memoryMiB, w.MemoryMiB)
		return w
	}
	a := create(1000, "a", 1536)
	b := create(1000, "b", 1024)
	c := create(1001, "c", 4096)
	create(1000, "d", 1024) // no snapshot, so not counted
	require.NoError(t, f.st.SetSnapshot(ctx, a.ID, "fc", "k"))
	require.NoError(t, f.st.SetSnapshot(ctx, c.ID, "fc", "k"))
	require.NoError(t, CheckSnapshotQuota(f.m, ctx, b, 1), "1536 MiB rounds up to 2 GiB, plus 1 is exactly the limit; d without a snapshot and the other owner's snapshot do not count")
	require.ErrorIs(t, CheckSnapshotQuota(f.m, ctx, b, 2), ErrQuota)
	assert.EqualError(t, CheckSnapshotQuota(f.m, ctx, b, 2), "quota exceeded: snapshot_gib: 2 in use, 2 requested, limit 3")
	require.NoError(t, CheckSnapshotQuota(f.m, ctx, a, 2), "a's own snapshot is left out of the usage")
	f.m = New(f.cfgWith(func(c *Config) { c.Quota = Quota{} }), f.st)
	assert.NoError(t, CheckSnapshotQuota(f.m, ctx, b, 64), "no limit without a quota")
}

func TestSnapshotQuotaCountsLabelledSnapshots(t *testing.T) {
	f := newFixture(t)
	f.m = New(f.cfgWith(func(c *Config) { c.Quota = Quota{SnapshotGiB: 12} }), f.st)
	_, err := f.st.CreateSnapshot(ctx, store.Snapshot{OwnerUID: 1000, Label: "creating", Source: "a", DiskGiB: 10}, nil)
	require.NoError(t, err)
	other, err := f.st.CreateSnapshot(ctx, store.Snapshot{OwnerUID: 1001, Label: "ready", Source: "c", DiskGiB: 1, DataGiB: 1}, nil)
	require.NoError(t, err)
	require.NoError(t, f.st.SetSnapshotState(ctx, other.ID, store.SnapshotStateReady))
	f.create(t, 1000, "w")
	w, err := f.st.Get(ctx, 1000, "w")
	require.NoError(t, err)
	require.NoError(t, CheckSnapshotQuota(f.m, ctx, w, 2), "a creating snapshot counts at its disk size, another owner's does not")
	require.ErrorIs(t, CheckSnapshotQuota(f.m, ctx, w, 3), ErrQuota)
	assert.EqualError(t, CheckSnapshotQuota(f.m, ctx, w, 3), "quota exceeded: snapshot_gib: 10 in use, 3 requested, limit 12")
	_, err = f.m.Create(ctx, 1000, api.CreateSpec{Name: "s", Resources: api.Resources{MemoryMiB: api.Int(2048)}}, contextTar(t), io.Discard)
	require.NoError(t, err)
	s, err := f.st.Get(ctx, 1000, "s")
	require.NoError(t, err)
	require.NoError(t, f.st.SetSnapshot(ctx, s.ID, "fc", "k"))
	assert.EqualError(t, CheckSnapshotQuota(f.m, ctx, w, 1), "quota exceeded: snapshot_gib: 12 in use, 1 requested, limit 12", "a suspended row of 2048 MiB adds 2")
}

// res builds a Resources with every field given.
func res(vcpus, memoryMiB, diskGiB int) api.Resources {
	return api.Resources{VCPUs: api.Int(vcpus), MemoryMiB: api.Int(memoryMiB), DiskGiB: api.Int(diskGiB)}
}

func TestCreateExplicitZeroIsInvalidNotDefault(t *testing.T) {
	f := newFixture(t)
	_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Resources: api.Resources{VCPUs: api.Int(0)}}, contextTar(t), io.Discard)
	require.ErrorIs(t, err, ErrInvalid)
	assert.ErrorContains(t, err, "resources.vcpus: must be 1-32, got 0")
	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Resources: api.Resources{DiskGiB: api.Int(20)}}, contextTar(t), io.Discard)
	require.NoError(t, err)
	assert.Equal(t, [3]int{2, 2048, 20}, [3]int{w.VCPUs, w.MemoryMiB, w.DiskGiB}, "absent fields take the defaults")
}

func TestCreateBadContextIsInvalid(t *testing.T) {
	f := newFixture(t)
	_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo"}, tarWithEntry(t, "../x"), io.Discard)
	assert.ErrorIs(t, err, ErrInvalid)
	_, err = f.st.Get(ctx, 1000, "demo")
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestCreateRequiresRegularDockerfile(t *testing.T) {
	f := newFixture(t)
	for name, entry := range map[string]*tar.Header{
		"symlink":   {Typeflag: tar.TypeSymlink, Name: "Dockerfile.hvm", Linkname: "../outside"},
		"directory": {Typeflag: tar.TypeDir, Name: "Dockerfile.hvm/", Mode: 0o755},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			require.NoError(t, tw.WriteHeader(entry))
			require.NoError(t, tw.Close())
			_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo"}, &buf, io.Discard)
			assert.ErrorIs(t, err, ErrInvalid)
			assert.ErrorContains(t, err, "dockerfile Dockerfile.hvm: not a regular file in the context")
		})
	}
	_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo"}, tarWithEntry(t, "other"), io.Discard)
	assert.ErrorIs(t, err, ErrInvalid, "a missing Dockerfile is invalid too")
	assert.Empty(t, f.r.calls())
	rows, _ := f.st.List(ctx, 0, true)
	assert.Empty(t, rows)
}

func TestGetListRemove(t *testing.T) {
	f := newFixture(t)
	a := f.create(t, 1000, "a")
	f.create(t, 1001, "a")
	_, err := f.m.Get(ctx, 1001, "b")
	assert.ErrorIs(t, err, store.ErrNotFound)
	mine, err := f.m.List(ctx, 1000, false)
	require.NoError(t, err)
	assert.Len(t, mine, 1)
	all, err := f.m.List(ctx, 0, true)
	require.NoError(t, err)
	assert.Len(t, all, 2)
	require.NoError(t, f.m.Remove(ctx, 1000, "a", false))
	assert.NoDirExists(t, filepath.Join(f.data, "vms", a.ID))
	assert.Contains(t, f.r.calls(), "docker rmi hvm/1000/a:user")
	_, err = f.m.Get(ctx, 1000, "a")
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestRemoveRefusesRunning(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "a")
	require.NoError(t, f.st.SetState(ctx, w.ID, store.StateRunning, ""))
	err := f.m.Remove(ctx, 1000, "a", false)
	assert.ErrorIs(t, err, ErrState)
	assert.ErrorContains(t, err, "running")
}

func TestConcurrentActionsReturnErrBusy(t *testing.T) {
	f := newFixture(t)
	pr, pw := io.Pipe() // Create blocks in Extract until pw is closed
	done := make(chan error, 1)
	go func() {
		_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo"}, pr, io.Discard)
		done <- err
	}()
	require.Eventually(t, func() bool { _, err := f.st.Get(ctx, 1000, "demo"); return err == nil }, time.Second, 5*time.Millisecond)
	err := f.m.Remove(ctx, 1000, "demo", false)
	assert.ErrorIs(t, err, ErrBusy)
	_, err = f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard)
	assert.ErrorIs(t, err, ErrBusy)
	pw.CloseWithError(errors.New("client went away"))
	assert.Error(t, <-done)
}

func TestCreateStoresSecrets(t *testing.T) {
	f := newFixture(t)
	w := f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}})
	assert.Equal(t, []api.SecretInfo{{Name: "TOKEN", Export: true}}, w.Secrets)
	rows, err := f.st.Secrets(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, []store.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}, rows)
}

func TestCreateRefusesInvalidSecrets(t *testing.T) {
	f := newFixture(t)
	_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Secrets: []api.Secret{{Name: "TOKEN"}, {Name: "TOKEN"}}}, contextTar(t), io.Discard)
	assert.ErrorIs(t, err, ErrInvalid)
	assert.ErrorContains(t, err, "secrets[1].name: TOKEN is declared twice")
	assert.Empty(t, f.r.calls(), "nothing ran")
	_, err = f.st.Get(ctx, 1000, "demo")
	assert.ErrorIs(t, err, store.ErrNotFound)
}

// TestCreateProvisioningFailureNamesHVMLine pins that the error a user sees
// for a failed provisioning stage is the hvm: line the stage printed, not
// the buildx tail it sits in.
func TestCreateProvisioningFailureNamesHVMLine(t *testing.T) {
	f := newFixture(t)
	f.r.fail("docker buildx build --builder default --output", errors.New("exit status 1: #14 [10/13] RUN u=$(getent passwd '1001') || { echo 'hvm: default user \"1001\" does not exist in the image' >&2; exit 1; }\n#14 0.215 hvm: default user \"1001\" does not exist in the image\n#14 ERROR: x"))
	_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard)
	require.Error(t, err)
	assert.Equal(t, `build provisioning layer: default user "1001" does not exist in the image`, err.Error())
	_, err = f.st.Get(ctx, 1000, "demo")
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.Contains(t, f.r.calls(), "docker rmi hvm/1000/demo:user")
}

func TestCreateRefusesHooksOverLimit(t *testing.T) {
	f := newFixture(t)
	cmds := make([]string, 65)
	for i := range cmds {
		cmds[i] = "true"
	}
	_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Hooks: api.Hooks{OnStart: cmds}}, contextTar(t), io.Discard)
	require.ErrorIs(t, err, ErrInvalid)
	assert.EqualError(t, err, "invalid request: hooks.on_start: 65 commands is over the limit of 64")
	assert.Empty(t, f.r.calls(), "nothing is built")
	rows, _ := f.st.List(ctx, 0, true)
	assert.Empty(t, rows)
}

func TestCreateStoresContextDigest(t *testing.T) {
	f := newFixture(t)
	raw, err := io.ReadAll(contextTar(t))
	require.NoError(t, err)
	want, err := buildctx.Digest(bytes.NewReader(raw), "Dockerfile.hvm")
	require.NoError(t, err)
	w := f.create(t, 1000, "demo")
	assert.Equal(t, want, w.ContextDigest)
	assert.Equal(t, want, storeRow(t, f, w.ID).ContextDigest)
	got, err := f.m.Get(ctx, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, want, got.ContextDigest, "hvm inspect shows it")
}

// userBuild returns the first docker buildx build call recorded, the user
// build, and the second, the provisioning build.
func userBuild(t *testing.T, f *fixture) (user, provision string) {
	t.Helper()
	var builds []string
	for _, c := range f.r.calls() {
		if strings.HasPrefix(c, "docker buildx build") {
			builds = append(builds, c)
		}
	}
	require.Len(t, builds, 2)
	return builds[0], builds[1]
}

func TestCreatePassesSecretsToTheUserBuild(t *testing.T) {
	f := newFixture(t)
	secrets := []api.Secret{{Name: "GITHUB_TOKEN", Value: []byte("x")}, {Name: "OTHER", Value: []byte("y")}}
	dockerfile := "FROM ubuntu:24.04\nRUN --mount=type=secret,id=GITHUB_TOKEN true\n"
	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Secrets: secrets}, contextTarWithDockerfile(t, "Dockerfile.hvm", dockerfile), io.Discard)
	require.NoError(t, err)
	user, provision := userBuild(t, f)
	ctxDir := filepath.Join(f.data, "vms", w.ID, "build", "context")
	assert.Contains(t, user, "--secret id=GITHUB_TOKEN,src=")
	assert.Contains(t, user, "--secret id=OTHER,src=")
	assert.Less(t, strings.Index(user, "id=GITHUB_TOKEN"), strings.Index(user, "id=OTHER"), "in the order given")
	assert.True(t, strings.HasSuffix(user, " --no-cache "+ctxDir), user)
	assert.NotContains(t, provision, "--secret")
	assert.NotContains(t, provision, "--no-cache")
	want := image.SecretsDigest([]string{"GITHUB_TOKEN"}, map[string][]byte{"GITHUB_TOKEN": []byte("x")})
	require.NotEmpty(t, want)
	assert.Equal(t, want, storeRow(t, f, w.ID).BuildSecretsDigest)
}

func TestCreateNamedStageMountFiltersItsClosure(t *testing.T) {
	f := newFixture(t)
	secrets := []api.Secret{{Name: "A", Value: []byte("a")}}
	dockerfile := "FROM ubuntu:24.04 AS priv\nRUN --mount=type=secret,id=A true\nFROM ubuntu:24.04 AS final\nCOPY --from=priv /x /x\n"
	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Secrets: secrets}, contextTarWithDockerfile(t, "Dockerfile.hvm", dockerfile), io.Discard)
	require.NoError(t, err)
	user, _ := userBuild(t, f)
	ctxDir := filepath.Join(f.data, "vms", w.ID, "build", "context")
	assert.True(t, strings.HasSuffix(user, " --no-cache-filter=final --no-cache-filter=priv "+ctxDir), user)
	assert.NotContains(t, user, " --no-cache ", "the closure is filtered, not the whole build")
	assert.Equal(t, image.SecretsDigest([]string{"A"}, map[string][]byte{"A": []byte("a")}), storeRow(t, f, w.ID).BuildSecretsDigest)
}

// sshDockerfile mounts the ssh id DEPLOY_KEY in the named stage s.
const sshDockerfile = "FROM ubuntu:24.04 AS s\nRUN --mount=type=ssh,id=DEPLOY_KEY ssh-add -l\n"

func TestCreateOffersMountedSSHKey(t *testing.T) {
	f := newFixture(t)
	key, _ := sshkeytest.Ed25519(t)
	secrets := []api.Secret{{Name: "DEPLOY_KEY", Value: key}, {Name: "OTHER", Value: []byte("o")}}
	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Secrets: secrets}, contextTarWithDockerfile(t, "Dockerfile.hvm", sshDockerfile), io.Discard)
	require.NoError(t, err)
	user, provision := userBuild(t, f)
	file := filepath.Join(f.data, "vms", w.ID, "build", "secrets", "DEPLOY_KEY")
	assert.Equal(t, 1, strings.Count(user, " --ssh DEPLOY_KEY="+file+" "), user)
	assert.NotContains(t, user, "--ssh OTHER")
	assert.NotContains(t, provision, "--ssh")
	values := map[string][]byte{"DEPLOY_KEY": key, "OTHER": []byte("o")}
	want := image.SecretsDigest([]string{"DEPLOY_KEY"}, values)
	require.NotEmpty(t, want)
	assert.Equal(t, want, storeRow(t, f, w.ID).BuildSecretsDigest)
}

func TestCreateSSHMountWithoutSecret(t *testing.T) {
	f := newFixture(t)
	secrets := []api.Secret{{Name: "OTHER", Value: []byte("o")}}
	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Secrets: secrets}, contextTarWithDockerfile(t, "Dockerfile.hvm", sshDockerfile), io.Discard)
	require.NoError(t, err)
	user, _ := userBuild(t, f)
	assert.NotContains(t, user, "--ssh")
	assert.Contains(t, user, " --no-cache-filter=s ")
	assert.Empty(t, storeRow(t, f, w.ID).BuildSecretsDigest)
}

// A build-only secret is passed to the build and digested when mounted,
// but never stored, delivered or reported.
func TestCreateBuildOnlySecretReachesOnlyTheBuild(t *testing.T) {
	f := newFixture(t)
	f.withAgent(t, guesttest.Mounting(t, wire.Hello{Protocol: wire.Protocol}))
	key, _ := sshkeytest.Ed25519(t)
	secrets := []api.Secret{
		{Name: "A", BuildOnly: true, Value: []byte("a")},
		{Name: "B", Value: []byte("b")},
		{Name: "K", SSHKey: true, Value: key},
	}
	dockerfile := "FROM ubuntu:24.04\nRUN --mount=type=secret,id=A true\n"
	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Secrets: secrets}, contextTarWithDockerfile(t, "Dockerfile.hvm", dockerfile), io.Discard)
	require.NoError(t, err)
	user, _ := userBuild(t, f)
	assert.Contains(t, user, "--secret id=A,src=")
	assert.Contains(t, user, "--secret id=B,src=")
	assert.Contains(t, user, "--secret id=K,src=")
	assert.Equal(t, []store.Secret{{Name: "B", Value: []byte("b")}, {Name: "K", SSHKey: true, Value: key}}, secretRows(t, f, w.ID))
	assert.Equal(t, image.SecretsDigest([]string{"A"}, map[string][]byte{"A": []byte("a")}), storeRow(t, f, w.ID).BuildSecretsDigest)

	f.r.show = []string{showActive}
	_, err = f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	setups := f.agent.Setups()
	require.NotEmpty(t, setups)
	assert.Equal(t, []wire.Secret{{Name: "B", Value: []byte("b")}, {Name: "K", SSHKey: true, Value: key}}, setups[len(setups)-1].Secrets)
	captureLog(t) // the recorder answers the balloon's statistics with no body, so the memory read warns
	got, err := f.m.Get(ctx, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, []api.SecretInfo{{Name: "B"}, {Name: "K", SSHKey: true}}, got.Secrets)
}

func TestCreateWithoutMountPassesSecretsOnly(t *testing.T) {
	f := newFixture(t)
	secrets := []api.Secret{{Name: "GITHUB_TOKEN", Value: []byte("x")}}
	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Secrets: secrets}, contextTarWithDockerfile(t, "Dockerfile.hvm", "FROM ubuntu:24.04\n"), io.Discard)
	require.NoError(t, err)
	user, _ := userBuild(t, f)
	ctxDir := filepath.Join(f.data, "vms", w.ID, "build", "context")
	assert.Contains(t, user, "--secret id=GITHUB_TOKEN,src=")
	assert.NotContains(t, user, "--no-cache")
	assert.True(t, strings.HasSuffix(user, ",src="+filepath.Join(f.data, "vms", w.ID, "build", "secrets", "GITHUB_TOKEN")+" "+ctxDir), user)
	assert.Empty(t, storeRow(t, f, w.ID).BuildSecretsDigest)
}

func TestCreateStoresAgentProtocol(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	assert.Equal(t, wire.Protocol, w.AgentProtocol)
	assert.Equal(t, wire.Protocol, storeRow(t, f, w.ID).AgentProtocol)
	got, err := f.m.Get(ctx, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, wire.Protocol, got.AgentProtocol, "hvm inspect shows it")
}

func TestCreateWithDataSetsDataCreatePending(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 10)
	assert.True(t, w.DataCreatePending)
	assert.True(t, storeRow(t, f, w.ID).DataCreatePending, "the new data disk has yet to run on_data_create")

	w = f.create(t, 1000, "bare")
	assert.False(t, w.DataCreatePending)
	assert.False(t, storeRow(t, f, w.ID).DataCreatePending, "no data disk, nothing pending")
}

// envConfig is a docker image inspect answer whose image sets an ENV and a
// WORKDIR, envImage its Env as Build returns it.
const envConfig = `{"User":"","Env":["PATH=/opt/bin","PS1=\\$ "],"WorkingDir":"/srv"}`

var envImage = []string{"PATH=/opt/bin", `PS1=\$ `}

// createWithEnv is create with env and workdir, the image's inspect
// answering config.
func (f *fixture) createWithEnv(t *testing.T, owner int, name, config string, env map[string]string, workdir string) api.Workspace {
	t.Helper()
	f.r.output("docker image inspect", config)
	w, err := f.m.Create(ctx, owner, api.CreateSpec{Name: name, Env: env, Workdir: workdir}, contextTar(t), io.Discard)
	require.NoError(t, err)
	return w
}

func TestCreateStoresImageEnvAndWorkdir(t *testing.T) {
	f := newFixture(t)
	w := f.createWithEnv(t, 1000, "demo", envConfig, nil, "")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, envImage, row.ImageEnv)
	assert.Equal(t, "/srv", row.ImageWorkdir)
	assert.Nil(t, row.Env)
	assert.Empty(t, row.Workdir)
	assert.Equal(t, envImage, w.ImageEnv)
	assert.Equal(t, "/srv", w.ImageWorkdir)

	plain := f.createWithEnv(t, 1000, "plain", `{"User":"","Env":null,"WorkingDir":""}`, nil, "")
	row = storeRow(t, f, plain.ID)
	assert.Nil(t, row.ImageEnv, "an image without ENV")
	assert.Empty(t, row.ImageWorkdir)
}

func TestCreateStoresEnvAndWorkdir(t *testing.T) {
	f := newFixture(t)
	env := map[string]string{"PATH": "$HOME/.local/bin:$PATH"}
	w := f.createWithEnv(t, 1000, "demo", envConfig, env, "~/app")
	row := storeRow(t, f, w.ID)
	// The row is inserted before the build and written again after it:
	// that write keeps all four.
	assert.Equal(t, env, row.Env)
	assert.Equal(t, "~/app", row.Workdir)
	assert.Equal(t, envImage, row.ImageEnv)
	assert.Equal(t, "/srv", row.ImageWorkdir)
	assert.Equal(t, env, w.Env)
	assert.Equal(t, "~/app", w.Workdir)
	got, err := f.m.Get(ctx, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, [4]any{env, "~/app", envImage, "/srv"}, [4]any{got.Env, got.Workdir, got.ImageEnv, got.ImageWorkdir})

	for _, c := range []struct {
		cs  api.CreateSpec
		msg string
	}{
		{api.CreateSpec{Name: "bad", Env: map[string]string{"1X": "v"}}, "env.1X: name must match"},
		{api.CreateSpec{Name: "bad", Workdir: "app"}, "workdir: must be an absolute path or start with ~/"},
	} {
		n := len(f.r.calls())
		_, err := f.m.Create(ctx, 1000, c.cs, contextTar(t), io.Discard)
		require.ErrorIs(t, err, ErrInvalid)
		assert.ErrorContains(t, err, c.msg)
		assert.Len(t, f.r.calls(), n, "nothing was built")
		_, err = f.st.Get(ctx, 1000, "bad")
		assert.ErrorIs(t, err, store.ErrNotFound)
	}
}

func TestCreateFillsDefaultDNS(t *testing.T) {
	f := newFixture(t)
	f.m = New(f.cfgWith(func(c *Config) { c.DefaultDNS = []string{"10.0.0.2", "10.0.0.3"} }), f.st)
	w := f.create(t, 1000, "demo")
	assert.Equal(t, []string{"10.0.0.2", "10.0.0.3"}, w.DNS)
	assert.Equal(t, []string{"10.0.0.2", "10.0.0.3"}, storeRow(t, f, w.ID).DNS)
	named, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "named", Network: api.Network{DNS: []string{"1.1.1.1"}}}, contextTar(t), io.Discard)
	require.NoError(t, err)
	assert.Equal(t, []string{"1.1.1.1"}, storeRow(t, f, named.ID).DNS, "an explicit list is kept")

	plain := newFixture(t)
	w = plain.create(t, 1000, "demo")
	assert.Equal(t, []string{"1.1.1.1"}, storeRow(t, plain, w.ID).DNS, "a Config without DefaultDNS has 1.1.1.1")
}

func TestRebuildAndResizeFillDefaultDNS(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	require.Equal(t, []string{"1.1.1.1"}, storeRow(t, f, w.ID).DNS)
	f.m = New(f.cfgWith(func(c *Config) { c.DefaultDNS = []string{"10.0.0.2"} }), f.st)
	_, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Network: api.Network{DNS: []string{}}})
	require.NoError(t, err)
	assert.Equal(t, []string{"10.0.0.2"}, storeRow(t, f, w.ID).DNS)

	f.m = New(f.cfgWith(func(c *Config) { c.DefaultDNS = []string{"10.0.0.3"} }), f.st)
	_, err = f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"10.0.0.3"}, storeRow(t, f, w.ID).DNS)
}
