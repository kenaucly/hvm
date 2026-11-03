package manager_test

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	. "github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm/fcapi/fcapitest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scribble writes text into the file at path 1 MiB in, where assertSameDisk
// looks.
func scribble(t *testing.T, path, text string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = file.WriteAt([]byte(text), 1<<20)
	require.NoError(t, err)
	require.NoError(t, file.Close())
}

// assertScribbled asserts that the file at path holds text 1 MiB in.
func assertScribbled(t *testing.T, path, text string) {
	t.Helper()
	assert.Equal(t, text, string(readHead(t, path, 1<<20+len(text))[1<<20:]), path)
}

// restoreTemporaries are the names a restore writes beside the files it
// replaces before renaming them into place.
var restoreTemporaries = []string{
	"rootfs.ext4.new", "rootfs.ext4.new.tmp", "data.ext4.new", "data.ext4.new.tmp",
	"ssh_host_ed25519_key.new", "ssh_host_ed25519_key.new.tmp",
	"ssh_host_ed25519_key.pub.new", "ssh_host_ed25519_key.pub.new.tmp",
}

// assertNoTemporaries asserts that dir holds no restore temporary.
func assertNoTemporaries(t *testing.T, dir string) {
	t.Helper()
	for _, name := range restoreTemporaries {
		assert.NoFileExists(t, filepath.Join(dir, name))
	}
}

// assertSameKeys asserts that dir holds the host key pair of owner's
// snapshot labelled label.
func assertSameKeys(t *testing.T, f *fixture, owner int, label, dir string) {
	t.Helper()
	for _, key := range []string{"ssh_host_ed25519_key", "ssh_host_ed25519_key.pub"} {
		want, err := os.ReadFile(f.snapshotPath(t, owner, label, key))
		require.NoError(t, err)
		have, err := os.ReadFile(filepath.Join(dir, key))
		require.NoError(t, err)
		assert.Equal(t, string(want), string(have), key)
	}
}

func TestRestoreReplacesDisksAndSpec(t *testing.T) {
	f := newFixture(t)
	src := f.createWithData(t, 1000, "src", "/home", 3)
	require.NoError(t, f.st.SetDefaultUser(ctx, src.ID, "dev"))
	srcRow := storeRow(t, f, src.ID)
	srcRow.ImageEnv, srcRow.ImageWorkdir = []string{"PATH=/opt/bin"}, "/srv"
	srcRow.Env, srcRow.Workdir = map[string]string{"A": "1"}, "~/app"
	require.NoError(t, f.st.UpdateSpec(ctx, src.ID, SpecUpdateOf(srcRow)))
	srcDir := filepath.Join(f.data, "vms", src.ID)
	srcKey := filepath.Join(srcDir, "ssh_host_ed25519_key")
	require.NoError(t, os.WriteFile(srcKey, []byte("src key"), 0o600))
	require.NoError(t, os.WriteFile(srcKey+".pub", []byte("src key pub"), 0o644))
	f.snapshotOf(t, src, "clean")

	w := f.createWithData(t, 1000, "demo", "/home", 3)
	dir := filepath.Join(f.data, "vms", w.ID)
	root, data := filepath.Join(dir, "rootfs.ext4"), filepath.Join(dir, "data.ext4")
	scribble(t, root, "written in demo")
	scribble(t, data, "written in demo")
	key := filepath.Join(dir, "ssh_host_ed25519_key")
	require.NoError(t, os.WriteFile(key, []byte("own key"), 0o600))
	require.NoError(t, os.WriteFile(key+".pub", []byte("own key pub"), 0o644))
	require.NoError(t, f.st.UpdateSpec(ctx, w.ID, store.SpecUpdate{
		VCPUs: 4, MemoryMiB: 4096, DiskGiB: 12, DNS: []string{"9.9.9.9"},
		DataMount: "/home", DataGiB: 4, DefaultUser: "other",
		ImageEnv: []string{"PATH=/usr/bin"}, ImageWorkdir: "/work",
		Env: map[string]string{"B": "2"}, Workdir: "/x",
	}))
	_, _, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "LATER", Value: []byte("v")}}, io.Discard)
	require.NoError(t, err)

	got, err := f.m.Restore(ctx, 1000, "demo", "clean")
	require.NoError(t, err)
	assert.Equal(t, store.StateStopped, got.State)
	assertSameDisk(t, f.snapshotPath(t, 1000, "clean", "rootfs.ext4"), root)
	assertSameDisk(t, f.snapshotPath(t, 1000, "clean", "data.ext4"), data)
	assertNoTemporaries(t, dir)

	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateStopped, row.State)
	assert.Equal(t, 10, row.DiskGiB)
	assert.Equal(t, 3, row.DataGiB)
	assert.Equal(t, "/home", row.DataMount)
	assert.Equal(t, "dev", row.DefaultUser)
	assert.Equal(t, 4, row.VCPUs)
	assert.Equal(t, 4096, row.MemoryMiB)
	assert.Equal(t, []string{"9.9.9.9"}, row.DNS)
	assert.Equal(t, [4]any{[]string{"PATH=/opt/bin"}, "/srv", map[string]string{"A": "1"}, "~/app"},
		[4]any{row.ImageEnv, row.ImageWorkdir, row.Env, row.Workdir}, "the snapshot's environment")
	assert.Equal(t, [4]any{[]string{"PATH=/opt/bin"}, "/srv", map[string]string{"A": "1"}, "~/app"},
		[4]any{got.ImageEnv, got.ImageWorkdir, got.Env, got.Workdir})
	assert.Equal(t, []api.SecretInfo{{Name: "LATER"}}, got.Secrets)
	assert.Equal(t, 10, got.DiskGiB)
	assert.Equal(t, "dev", got.DefaultUser)

	assertSameKeys(t, f, 1000, "clean", dir)
	have, err := os.ReadFile(key + ".pub")
	require.NoError(t, err)
	assert.Equal(t, "src key pub", string(have), "the key the restored disk carries")
	assert.Equal(t, "src key pub", got.HostKey)
}

func TestRestoreDropsDataDiskTheSnapshotLacks(t *testing.T) {
	f := newFixture(t)
	plain := f.create(t, 1000, "plain")
	f.snapshotOf(t, plain, "clean")
	w := f.createWithData(t, 1000, "demo", "/home", 3)
	data := filepath.Join(f.data, "vms", w.ID, "data.ext4")
	require.FileExists(t, data)

	got, err := f.m.Restore(ctx, 1000, "demo", "clean")
	require.NoError(t, err)
	assert.NoFileExists(t, data)
	assert.Empty(t, got.DataMount)
	assert.Zero(t, got.DataGiB)
	row := storeRow(t, f, w.ID)
	assert.Empty(t, row.DataMount)
	assert.Zero(t, row.DataGiB)
	assertSameDisk(t, f.snapshotPath(t, 1000, "clean", "rootfs.ext4"), filepath.Join(f.data, "vms", w.ID, "rootfs.ext4"))
}

func TestRestoreGainsDataDisk(t *testing.T) {
	f := newFixture(t)
	src := f.createWithData(t, 1000, "src", "/home", 3)
	scribble(t, filepath.Join(f.data, "vms", src.ID, "data.ext4"), "src data")
	f.snapshotOf(t, src, "clean")
	w := f.create(t, 1000, "demo")
	dir := filepath.Join(f.data, "vms", w.ID)
	data := filepath.Join(dir, "data.ext4")
	require.NoFileExists(t, data)

	got, err := f.m.Restore(ctx, 1000, "demo", "clean")
	require.NoError(t, err)
	assertSameDisk(t, f.snapshotPath(t, 1000, "clean", "data.ext4"), data)
	assertScribbled(t, data, "src data")
	assertSameDisk(t, f.snapshotPath(t, 1000, "clean", "rootfs.ext4"), filepath.Join(dir, "rootfs.ext4"))
	assertNoTemporaries(t, dir)
	assert.Equal(t, "/home", got.DataMount)
	assert.Equal(t, 3, got.DataGiB)
	row := storeRow(t, f, w.ID)
	assert.Equal(t, "/home", row.DataMount)
	assert.Equal(t, 3, row.DataGiB)
}

func TestRestoreSmallerSizesPassQuota(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	f.snapshotOf(t, w, "clean")
	row := storeRow(t, f, w.ID)
	u := store.SpecUpdate{VCPUs: row.VCPUs, MemoryMiB: row.MemoryMiB, DiskGiB: 20, DNS: row.DNS}
	require.NoError(t, f.st.UpdateSpec(ctx, w.ID, u))
	f.m = New(f.cfgWith(func(c *Config) { c.Quota = Quota{DiskGiB: 15} }), f.st)

	got, err := f.m.Restore(ctx, 1000, "demo", "clean")
	require.NoError(t, err)
	assert.Equal(t, 10, got.DiskGiB)
	assert.Equal(t, 10, storeRow(t, f, w.ID).DiskGiB)
}

func TestRestoreRefusals(t *testing.T) {
	t.Run("running", func(t *testing.T) {
		f := newFixture(t)
		w := f.running(t, 1000, "demo")
		f.snapshotOf(t, w, "clean")
		_, err := f.m.Restore(ctx, 1000, "demo", "clean")
		require.ErrorIs(t, err, ErrState)
		assert.EqualError(t, err, "wrong workspace state: workspace is running; run hvm stop first")
	})
	t.Run("suspended", func(t *testing.T) {
		f := newFixtureWithRecorder(t, fcapitest.NewMachine(t))
		w := f.suspended(t, 1000, "demo")
		f.snapshotOf(t, w, "clean")
		_, err := f.m.Restore(ctx, 1000, "demo", "clean")
		require.ErrorIs(t, err, ErrState)
		assert.EqualError(t, err, "wrong workspace state: workspace is suspended; run hvm stop first")
		assert.Equal(t, store.StateSuspended, storeRow(t, f, w.ID).State)
	})
	t.Run("unknown label", func(t *testing.T) {
		f := newFixture(t)
		f.create(t, 1000, "demo")
		_, err := f.m.Restore(ctx, 1000, "demo", "nope")
		require.ErrorIs(t, err, store.ErrSnapshotNotFound)
		assert.EqualError(t, err, "snapshot nope not found")
	})
	t.Run("creating label", func(t *testing.T) {
		f := newFixture(t)
		f.create(t, 1000, "demo")
		_, err := f.st.CreateSnapshot(ctx, store.Snapshot{OwnerUID: 1000, Label: "taking", Source: "demo", VCPUs: 1, MemoryMiB: 512, DiskGiB: 1}, nil)
		require.NoError(t, err)
		_, err = f.m.Restore(ctx, 1000, "demo", "taking")
		require.ErrorIs(t, err, store.ErrSnapshotNotFound)
		assert.EqualError(t, err, "snapshot taking not found")
	})
	t.Run("quota", func(t *testing.T) {
		f := newFixture(t)
		w := f.create(t, 1000, "demo")
		f.snapshotOf(t, w, "clean")
		root := filepath.Join(f.data, "vms", w.ID, "rootfs.ext4")
		scribble(t, root, "kept")
		f.m = New(f.cfgWith(func(c *Config) { c.Quota = Quota{DiskGiB: 5} }), f.st)
		_, err := f.m.Restore(ctx, 1000, "demo", "clean")
		require.ErrorIs(t, err, ErrQuota)
		assert.EqualError(t, err, "quota exceeded: disk_gib: 0 in use, 10 requested, limit 5")
		assertScribbled(t, root, "kept")
		assertNoTemporaries(t, filepath.Dir(root))
		assert.True(t, CreateMuFree(f.m))
	})
	t.Run("stuck", func(t *testing.T) {
		f := newFixture(t)
		f.snapshotOf(t, f.create(t, 1000, "src"), "clean")
		w := f.stuck(t, 1000, "demo")
		f.r.show = []string{showActive}
		_, err := f.m.Restore(ctx, 1000, "demo", "clean")
		require.ErrorIs(t, err, ErrStuck)
		assert.True(t, strings.HasPrefix(err.Error(), "restore: "), err)
		assert.Equal(t, "still active after kill", storeRow(t, f, w.ID).LastError)
	})
}

// TestRestoreFromSnapshotWithoutEnvClearsIt pins that a restore writes the
// snapshot's empty environment over the workspace's: no entry survives.
func TestRestoreFromSnapshotWithoutEnvClearsIt(t *testing.T) {
	f := newFixture(t)
	src := f.createWithData(t, 1000, "src", "/home", 3)
	f.snapshotOf(t, src, "clean")
	w := f.createWithData(t, 1000, "demo", "/home", 3)
	u := SpecUpdateOf(storeRow(t, f, w.ID))
	u.ImageEnv, u.ImageWorkdir = []string{"PATH=/usr/bin"}, "/work"
	u.Env, u.Workdir = map[string]string{"B": "2"}, "/x"
	require.NoError(t, f.st.UpdateSpec(ctx, w.ID, u))

	got, err := f.m.Restore(ctx, 1000, "demo", "clean")
	require.NoError(t, err)
	row := storeRow(t, f, w.ID)
	assert.Empty(t, row.ImageEnv, "the snapshot's empty environment replaces the workspace's")
	assert.Empty(t, row.ImageWorkdir)
	assert.Empty(t, row.Env)
	assert.Empty(t, row.Workdir)
	assert.Empty(t, got.ImageEnv)
	assert.Empty(t, got.ImageWorkdir)
	assert.Empty(t, got.Env)
	assert.Empty(t, got.Workdir)
}

func TestRestoreCopyFailureWritesSpecBack(t *testing.T) {
	for _, missing := range []string{"rootfs.ext4", "data.ext4"} {
		t.Run(missing, func(t *testing.T) {
			f := newFixture(t)
			w := f.createWithData(t, 1000, "demo", "/home", 3)
			f.snapshotOf(t, w, "clean")
			before := storeRow(t, f, w.ID)
			seven := 7
			u := store.SpecUpdate{VCPUs: before.VCPUs, MemoryMiB: before.MemoryMiB, DiskGiB: 12, DNS: before.DNS,
				DataMount: "/home", DataGiB: 4, DefaultUser: "other", AgentProtocol: &seven, CreatePending: new(bool),
				DataCreatePending: new(bool), ImageEnv: []string{"PATH=/usr/bin"}, ImageWorkdir: "/work",
				Env: map[string]string{"B": "2"}, Workdir: "/x"}
			require.NoError(t, f.st.UpdateSpec(ctx, w.ID, u))
			dir := filepath.Join(f.data, "vms", w.ID)
			root, data := filepath.Join(dir, "rootfs.ext4"), filepath.Join(dir, "data.ext4")
			scribble(t, root, "old root")
			scribble(t, data, "old data")
			require.NoError(t, os.Remove(f.snapshotPath(t, 1000, "clean", missing)))

			_, err := f.m.Restore(ctx, 1000, "demo", "clean")
			require.Error(t, err)
			assert.True(t, strings.HasPrefix(err.Error(), "copy: "), err)
			row := storeRow(t, f, w.ID)
			assert.Equal(t, 12, row.DiskGiB)
			assert.Equal(t, 4, row.DataGiB)
			assert.Equal(t, "/home", row.DataMount)
			assert.Equal(t, "other", row.DefaultUser)
			assert.False(t, row.CreatePending, "the snapshot's pending on_create stays with its disks")
			assert.False(t, row.DataCreatePending, "the snapshot's pending on_data_create stays with its disks")
			assert.Equal(t, 7, row.AgentProtocol, "the agent protocol stays with the old root disk")
			assert.Equal(t, [4]any{[]string{"PATH=/usr/bin"}, "/work", map[string]string{"B": "2"}, "/x"},
				[4]any{row.ImageEnv, row.ImageWorkdir, row.Env, row.Workdir}, "the environment is written back")
			assert.Equal(t, store.StateStopped, row.State)
			assertScribbled(t, root, "old root")
			assertScribbled(t, data, "old data")
			assertNoTemporaries(t, dir)
			assert.True(t, CreateMuFree(f.m))
		})
	}
}

func TestRestoreRemovesStaleTemporaries(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 3)
	f.snapshotOf(t, w, "clean")
	dir := filepath.Join(f.data, "vms", w.ID)
	for _, name := range restoreTemporaries {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("stale"), 0o600))
	}

	_, err := f.m.Restore(ctx, 1000, "demo", "clean")
	require.NoError(t, err)
	assertNoTemporaries(t, dir)
	assertSameDisk(t, f.snapshotPath(t, 1000, "clean", "rootfs.ext4"), filepath.Join(dir, "rootfs.ext4"))
	assertSameDisk(t, f.snapshotPath(t, 1000, "clean", "data.ext4"), filepath.Join(dir, "data.ext4"))
	assertSameKeys(t, f, 1000, "clean", dir)
}

func TestRestoreTakesHooksAndCreatePending(t *testing.T) {
	f := newFixture(t)
	hooks := api.Hooks{OnCreate: []string{"make setup"}, OnDataCreate: []string{"make seed"}, OnStart: []string{"make serve"}}
	data := &api.DataSpec{Mount: "/home", SizeGiB: api.Int(3)}
	src, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "src", Hooks: hooks, Data: data}, contextTar(t), io.Discard)
	require.NoError(t, err)
	require.NoError(t, f.st.SetCreatePending(ctx, src.ID, false))
	require.NoError(t, f.st.SetDataCreatePending(ctx, src.ID, false))
	f.snapshotOf(t, src, "done")
	require.NoError(t, f.st.SetCreatePending(ctx, src.ID, true))
	require.NoError(t, f.st.SetDataCreatePending(ctx, src.ID, true))
	f.snapshotOf(t, src, "pending")

	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Hooks: api.Hooks{OnSecrets: []string{"other"}}, Data: data}, contextTar(t), io.Discard)
	require.NoError(t, err)
	require.True(t, w.CreatePending)
	require.True(t, w.DataCreatePending)
	got, err := f.m.Restore(ctx, 1000, "demo", "done")
	require.NoError(t, err)
	assert.Equal(t, hooks, got.Hooks)
	assert.False(t, got.CreatePending)
	assert.False(t, got.DataCreatePending)
	row := storeRow(t, f, w.ID)
	assert.Equal(t, hooks, row.Hooks)
	assert.False(t, row.CreatePending)
	assert.False(t, row.DataCreatePending)

	got, err = f.m.Restore(ctx, 1000, "demo", "pending")
	require.NoError(t, err)
	assert.True(t, got.CreatePending)
	assert.True(t, got.DataCreatePending)
	row = storeRow(t, f, w.ID)
	assert.True(t, row.CreatePending)
	assert.True(t, row.DataCreatePending)
}

func TestRestoreCarriesAgentProtocol(t *testing.T) {
	f := newFixture(t)
	src := f.create(t, 1000, "src")
	setAgentProtocol(t, f, src.ID, 7)
	f.snapshotOf(t, src, "old")
	setAgentProtocol(t, f, src.ID, 0)
	f.snapshotOf(t, src, "unknown")

	w := f.create(t, 1000, "demo")
	require.Equal(t, wire.Protocol, storeRow(t, f, w.ID).AgentProtocol)
	got, err := f.m.Restore(ctx, 1000, "demo", "old")
	require.NoError(t, err)
	assert.Equal(t, 7, got.AgentProtocol)
	assert.Equal(t, 7, storeRow(t, f, w.ID).AgentProtocol)

	_, err = f.m.Restore(ctx, 1000, "demo", "unknown")
	require.NoError(t, err)
	assert.Equal(t, 0, storeRow(t, f, w.ID).AgentProtocol, "a snapshot that recorded none restores none")
}
