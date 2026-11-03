package manager_test

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kenaucly/hvm/api"
	. "github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// vmDirs returns the names of the workspace directories under vms/.
func vmDirs(t *testing.T, f *fixture) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(f.data, "vms"))
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// startStopped starts owner's stopped workspace name with an active unit.
func (f *fixture) startStopped(t *testing.T, owner int, name string) api.Workspace {
	t.Helper()
	f.r.show = []string{showActive}
	w, err := f.m.Start(ctx, owner, name, io.Discard)
	require.NoError(t, err)
	require.Equal(t, store.StateRunning, w.State)
	return w
}

func TestCloneMakesStoppedWorkspace(t *testing.T) {
	f := newFixture(t)
	src, err := f.m.Create(ctx, 1000, api.CreateSpec{
		Name:      "demo",
		Resources: api.Resources{VCPUs: api.Int(2), MemoryMiB: api.Int(2048), DiskGiB: api.Int(12)},
		Network:   api.Network{DNS: []string{"9.9.9.9"}},
		Data:      &api.DataSpec{Mount: "/home", SizeGiB: api.Int(3)},
		Secrets: []api.Secret{
			{Name: "TOKEN", Export: true, Value: []byte("t0k3n")},
			{Name: "deploy_key", Value: []byte("KEY")},
		},
	}, contextTar(t), io.Discard)
	require.NoError(t, err)
	require.NoError(t, f.st.SetDefaultUser(ctx, src.ID, "dev"))
	f.snapshotOf(t, src, "clean")

	got, err := f.m.Clone(ctx, 1000, "clean", "demo2")
	require.NoError(t, err)
	assert.Equal(t, "demo2", got.Name)
	assert.Equal(t, store.StateStopped, got.State)
	assert.Equal(t, 1, got.Index)
	assert.Equal(t, "172.16.0.6/30", got.Address)
	assert.Equal(t, 2, got.VCPUs)
	assert.Equal(t, 2048, got.MemoryMiB)
	assert.Equal(t, 12, got.DiskGiB)
	assert.Equal(t, []string{"9.9.9.9"}, got.DNS)
	assert.Equal(t, "/home", got.DataMount)
	assert.Equal(t, 3, got.DataGiB)
	assert.Equal(t, "dev", got.DefaultUser)
	assert.Equal(t, "hvm/1000/demo2", got.ImageTag)
	assert.Equal(t, f.cfg.FirecrackerVersion, got.FirecrackerVersion)
	assert.Equal(t, f.cfg.Kernel, got.KernelPath)
	assert.Equal(t, []api.SecretInfo{{Name: "TOKEN", Export: true}, {Name: "deploy_key"}}, got.Secrets)
	row := storeRow(t, f, got.ID)
	assert.Equal(t, "dev", row.DefaultUser)
	assert.Equal(t, store.StateStopped, row.State)

	dir := filepath.Join(f.data, "vms", got.ID)
	assertSameDisk(t, f.snapshotPath(t, 1000, "clean", "rootfs.ext4"), filepath.Join(dir, "rootfs.ext4"))
	assertSameDisk(t, f.snapshotPath(t, 1000, "clean", "data.ext4"), filepath.Join(dir, "data.ext4"))
	for _, key := range []string{"ssh_host_ed25519_key", "ssh_host_ed25519_key.pub"} {
		want, err := os.ReadFile(f.snapshotPath(t, 1000, "clean", key))
		require.NoError(t, err)
		have, err := os.ReadFile(filepath.Join(dir, key))
		require.NoError(t, err)
		assert.Equal(t, want, have, key)
	}
	want, err := f.st.Secrets(ctx, src.ID)
	require.NoError(t, err)
	have, err := f.st.Secrets(ctx, got.ID)
	require.NoError(t, err)
	assert.Equal(t, want, have)

	f.startStopped(t, 1000, "demo2")
	setups := f.agent.Setups()
	require.NotEmpty(t, setups)
	last := setups[len(setups)-1]
	assert.Equal(t, "demo2", last.Identity.Hostname)
	assert.Equal(t, []string{"9.9.9.9"}, last.Identity.DNS)
	// The clone's own address goes on its kernel command line, not in the
	// identity.
	var bootArgs string
	for i, line := range f.rec.Lines() {
		if line == "PUT /boot-source" {
			bootArgs = f.rec.At(i).Body
		}
	}
	assert.Contains(t, bootArgs, "ip=172.16.0.6::172.16.0.5:255.255.255.252::eth0:off")
	require.Len(t, last.Mounts, 1)
	assert.Equal(t, "/home", last.Mounts[0].Path)
}

func TestCloneOfSnapshotWithoutData(t *testing.T) {
	f := newFixture(t)
	src := f.create(t, 1000, "demo")
	f.snapshotOf(t, src, "clean")

	got, err := f.m.Clone(ctx, 1000, "clean", "demo2")
	require.NoError(t, err)
	assert.Empty(t, got.DataMount)
	assert.Zero(t, got.DataGiB)
	assert.NoFileExists(t, filepath.Join(f.data, "vms", got.ID, "data.ext4"))
	assert.FileExists(t, filepath.Join(f.data, "vms", got.ID, "rootfs.ext4"))

	f.startStopped(t, 1000, "demo2")
	setups := f.agent.Setups()
	require.NotEmpty(t, setups)
	assert.Empty(t, setups[len(setups)-1].Mounts)
}

func TestCloneRefusals(t *testing.T) {
	setup := func(t *testing.T) (*fixture, api.Workspace) {
		f := newFixture(t)
		src := f.create(t, 1000, "demo")
		f.snapshotOf(t, src, "clean")
		return f, src
	}
	assertNothingLeft := func(t *testing.T, f *fixture, src api.Workspace) {
		t.Helper()
		rows, err := f.st.List(ctx, 1000, false)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, []string{src.ID}, vmDirs(t, f))
		assert.True(t, CreateMuFree(f.m))
	}
	t.Run("unknown label", func(t *testing.T) {
		f, src := setup(t)
		_, err := f.m.Clone(ctx, 1000, "nope", "demo2")
		require.ErrorIs(t, err, store.ErrSnapshotNotFound)
		assert.EqualError(t, err, "snapshot nope not found")
		assertNothingLeft(t, f, src)
	})
	t.Run("creating label", func(t *testing.T) {
		f, src := setup(t)
		_, err := f.st.CreateSnapshot(ctx, store.Snapshot{OwnerUID: 1000, Label: "taking", Source: "demo", VCPUs: 1, MemoryMiB: 512, DiskGiB: 1}, nil)
		require.NoError(t, err)
		_, err = f.m.Clone(ctx, 1000, "taking", "demo2")
		require.ErrorIs(t, err, store.ErrSnapshotNotFound)
		assert.EqualError(t, err, "snapshot taking not found")
		assertNothingLeft(t, f, src)
	})
	t.Run("name taken", func(t *testing.T) {
		f, src := setup(t)
		_, err := f.m.Clone(ctx, 1000, "clean", "demo")
		require.ErrorIs(t, err, store.ErrExists)
		assert.EqualError(t, err, "workspace demo already exists")
		assertNothingLeft(t, f, src)
	})
	t.Run("bad name", func(t *testing.T) {
		f, src := setup(t)
		_, err := f.m.Clone(ctx, 1000, "clean", "Demo2")
		require.ErrorIs(t, err, ErrInvalid)
		assert.EqualError(t, err, `invalid request: name: must match ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$, got "Demo2"`)
		assertNothingLeft(t, f, src)
	})
	t.Run("quota", func(t *testing.T) {
		f, src := setup(t)
		f.m = New(f.cfgWith(func(c *Config) { c.Quota = Quota{Workspaces: 1} }), f.st)
		_, err := f.m.Clone(ctx, 1000, "clean", "demo2")
		require.ErrorIs(t, err, ErrQuota)
		assert.EqualError(t, err, "quota exceeded: workspaces: 1 in use, 1 requested, limit 1")
		assertNothingLeft(t, f, src)
	})
}

func TestCloneCopyFailureLeavesNothing(t *testing.T) {
	f := newFixture(t)
	src := f.create(t, 1000, "demo")
	f.snapshotOf(t, src, "clean")
	require.NoError(t, os.Remove(f.snapshotPath(t, 1000, "clean", "rootfs.ext4")))

	_, err := f.m.Clone(ctx, 1000, "clean", "demo2")
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "copy: "), err)
	_, err = f.st.Get(ctx, 1000, "demo2")
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.Equal(t, []string{src.ID}, vmDirs(t, f))
}

func TestCloneOutlivesSource(t *testing.T) {
	f := newFixture(t)
	src := f.create(t, 1000, "demo")
	f.snapshotOf(t, src, "clean")
	require.NoError(t, f.m.Remove(ctx, 1000, "demo", false))

	got, err := f.m.Clone(ctx, 1000, "clean", "demo2")
	require.NoError(t, err)
	assert.Equal(t, store.StateStopped, got.State)
	assertSameDisk(t, f.snapshotPath(t, 1000, "clean", "rootfs.ext4"), filepath.Join(f.data, "vms", got.ID, "rootfs.ext4"))
}

func TestCloneTakesHooksAndCreatePending(t *testing.T) {
	f := newFixture(t)
	hooks := api.Hooks{OnCreate: []string{"make setup"}, OnDataCreate: []string{"make seed"}, OnStart: []string{"make serve"}}
	src, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Hooks: hooks, Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(3)}}, contextTar(t), io.Discard)
	require.NoError(t, err)
	f.snapshotOf(t, src, "pending")
	require.NoError(t, f.st.SetCreatePending(ctx, src.ID, false))
	require.NoError(t, f.st.SetDataCreatePending(ctx, src.ID, false))
	f.snapshotOf(t, src, "done")

	got, err := f.m.Clone(ctx, 1000, "pending", "demo2")
	require.NoError(t, err)
	assert.Equal(t, hooks, got.Hooks)
	assert.True(t, got.CreatePending)
	assert.True(t, got.DataCreatePending)
	row := storeRow(t, f, got.ID)
	assert.True(t, row.CreatePending)
	assert.True(t, row.DataCreatePending)

	got, err = f.m.Clone(ctx, 1000, "done", "demo3")
	require.NoError(t, err)
	assert.Equal(t, hooks, storeRow(t, f, got.ID).Hooks)
	assert.False(t, got.CreatePending, "the clone's root disk already ran on_create")
	assert.False(t, got.DataCreatePending, "the clone's data disk already ran on_data_create")
	row = storeRow(t, f, got.ID)
	assert.False(t, row.CreatePending)
	assert.False(t, row.DataCreatePending)
}

func TestCloneCarriesAgentProtocol(t *testing.T) {
	f := newFixture(t)
	src := f.create(t, 1000, "src")
	setAgentProtocol(t, f, src.ID, 7)
	f.snapshotOf(t, src, "base")
	got, err := f.m.Clone(ctx, 1000, "base", "copy")
	require.NoError(t, err)
	assert.Equal(t, 7, got.AgentProtocol)
	assert.Equal(t, 7, storeRow(t, f, got.ID).AgentProtocol)
}
