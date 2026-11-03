package manager_test

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/guest/guesttest"
	"github.com/kenaucly/hvm/internal/sshkey/sshkeytest"
	. "github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm"
	"github.com/kenaucly/hvm/vmm/fcapi/fcapitest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// snapshotOf takes label of the stopped or running workspace w and returns
// it ready.
func (f *fixture) snapshotOf(t *testing.T, w api.Workspace, label string) api.Snapshot {
	t.Helper()
	sn, err := f.m.TakeSnapshot(ctx, w.OwnerUID, w.Name, label)
	require.NoError(t, err)
	require.Equal(t, store.SnapshotStateReady, sn.State)
	return sn
}

// snapshotPath returns the path of name under the snapshot dir of label for
// owner.
func (f *fixture) snapshotPath(t *testing.T, owner int, label, name string) string {
	t.Helper()
	sn, err := f.st.GetSnapshot(ctx, owner, label)
	require.NoError(t, err)
	return filepath.Join(f.data, "snapshots", sn.ID, name)
}

// readHead returns the first n bytes of the file at path.
func readHead(t *testing.T, path string, n int) []byte {
	t.Helper()
	file, err := os.Open(path)
	require.NoError(t, err)
	defer file.Close()
	buf := make([]byte, n)
	_, err = io.ReadFull(file, buf)
	require.NoError(t, err)
	return buf
}

// assertSameDisk asserts that the disk image at got has want's size and its
// first 2 MiB, which hold the superblock and anything a test wrote at 1 MiB.
func assertSameDisk(t *testing.T, want, got string) {
	t.Helper()
	wi, err := os.Stat(want)
	require.NoError(t, err)
	gi, err := os.Stat(got)
	require.NoError(t, err)
	assert.Equal(t, wi.Size(), gi.Size(), got)
	assert.Equal(t, os.FileMode(0o600), gi.Mode().Perm(), got)
	assert.True(t, bytes.Equal(readHead(t, want, 2<<20), readHead(t, got, 2<<20)), "%s holds %s's bytes", got, want)
}

// assertNoSnapshots asserts that owner has no snapshot rows and that the
// data directory holds no snapshot files.
func assertNoSnapshots(t *testing.T, f *fixture, owner int) {
	t.Helper()
	rows, err := f.st.ListSnapshots(ctx, owner, false)
	require.NoError(t, err)
	assert.Empty(t, rows)
	entries, _ := os.ReadDir(filepath.Join(f.data, "snapshots"))
	assert.Empty(t, entries)
}

func TestTakeSnapshotOfRunningWorkspace(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewMachine(t))
	w := f.running(t, 1000, "demo")
	dir := filepath.Join(f.data, "vms", w.ID)
	root := filepath.Join(dir, "rootfs.ext4")
	disk, err := os.OpenFile(root, os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = disk.WriteAt([]byte("written by the guest"), 1<<20)
	require.NoError(t, err)
	require.NoError(t, disk.Close())

	got, err := f.m.TakeSnapshot(ctx, 1000, "demo", "clean")
	require.NoError(t, err)
	row := storeRow(t, f, w.ID)
	assert.Equal(t, "clean", got.Label)
	assert.Equal(t, 1000, got.OwnerUID)
	assert.Equal(t, "ready", got.State)
	assert.Equal(t, "demo", got.Source)
	assert.Equal(t, 10, got.SizeGiB)
	assert.Equal(t, row.VCPUs, got.VCPUs)
	assert.Equal(t, row.MemoryMiB, got.MemoryMiB)
	assert.Equal(t, row.DiskGiB, got.DiskGiB)
	assert.Equal(t, row.DNS, got.DNS)
	assert.Equal(t, row.DefaultUser, got.DefaultUser)
	assert.Empty(t, got.DataMount)
	assert.Zero(t, got.DataGiB)
	assert.False(t, got.CreatedAt.IsZero())

	assert.Equal(t, []wire.Type{wire.TypeFreeze, wire.TypeThaw}, tail(f.agent.Requests(), 2))
	lines := f.rec.Lines()
	require.GreaterOrEqual(t, len(lines), 2)
	assert.Equal(t, []string{"PATCH /vm", "PATCH /vm"}, tail(lines, 2))
	assert.JSONEq(t, `{"state":"Paused"}`, f.rec.At(len(lines)-2).Body)
	assert.JSONEq(t, `{"state":"Resumed"}`, f.rec.Last().Body)
	assert.Equal(t, "Running", f.rec.State())

	assert.Equal(t, store.StateRunning, row.State)
	assert.Empty(t, row.LastError)
	assert.NotContains(t, strings.Join(f.r.calls(), "\n"), "systemctl kill")

	sdir := filepath.Dir(f.snapshotPath(t, 1000, "clean", "rootfs.ext4"))
	info, err := os.Stat(sdir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	assertSameDisk(t, root, filepath.Join(sdir, "rootfs.ext4"))
	for _, key := range []string{"ssh_host_ed25519_key", "ssh_host_ed25519_key.pub"} {
		want, err := os.ReadFile(filepath.Join(dir, key))
		require.NoError(t, err)
		have, err := os.ReadFile(filepath.Join(sdir, key))
		require.NoError(t, err)
		assert.Equal(t, want, have, key)
	}
	assert.NoFileExists(t, filepath.Join(sdir, "data.ext4"))
}

func TestTakeSnapshotOfStoppedWorkspace(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewMachine(t))
	w := f.createWithSecrets(t, 1000, "demo", []api.Secret{
		{Name: "TOKEN", Export: true, Value: []byte("t0k3n")},
		{Name: "deploy_key", Value: []byte("KEY")},
	})
	requests := len(f.agent.Requests())

	got := f.snapshotOf(t, w, "clean")
	assert.Equal(t, "demo", got.Source)
	assert.Len(t, f.agent.Requests(), requests, "no freeze")
	assert.Zero(t, patches(f.rec))
	assert.Equal(t, store.StateStopped, storeRow(t, f, w.ID).State)
	assertSameDisk(t, filepath.Join(f.data, "vms", w.ID, "rootfs.ext4"), f.snapshotPath(t, 1000, "clean", "rootfs.ext4"))
	assert.FileExists(t, f.snapshotPath(t, 1000, "clean", "ssh_host_ed25519_key"))
	assert.FileExists(t, f.snapshotPath(t, 1000, "clean", "ssh_host_ed25519_key.pub"))

	sn, err := f.st.GetSnapshot(ctx, 1000, "clean")
	require.NoError(t, err)
	want, err := f.st.Secrets(ctx, w.ID)
	require.NoError(t, err)
	require.Len(t, want, 2)
	have, err := f.st.SnapshotSecrets(ctx, sn.ID)
	require.NoError(t, err)
	assert.Equal(t, want, have)
}

func TestTakeSnapshotOfSuspendedWorkspace(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewMachine(t))
	w := f.suspended(t, 1000, "demo")
	before := storeRow(t, f, w.ID)
	requests, lines := len(f.agent.Requests()), len(f.rec.Lines())

	f.snapshotOf(t, w, "clean")
	assert.Len(t, f.agent.Requests(), requests, "nothing sent to the guest")
	assert.Len(t, f.rec.Lines(), lines, "nothing asked of Firecracker")
	after := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateSuspended, after.State)
	assert.Equal(t, before.SnapshotFirecracker, after.SnapshotFirecracker)
	assert.Equal(t, before.SnapshotKernel, after.SnapshotKernel)
	assert.Empty(t, after.LastError)
	state, memory := vmm.SnapshotFiles(filepath.Join(f.data, "vms", w.ID))
	assert.FileExists(t, state)
	assert.FileExists(t, memory)
	assertSameDisk(t, filepath.Join(f.data, "vms", w.ID, "rootfs.ext4"), f.snapshotPath(t, 1000, "clean", "rootfs.ext4"))
	entries, err := os.ReadDir(filepath.Dir(f.snapshotPath(t, 1000, "clean", "rootfs.ext4")))
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.Equal(t, []string{"rootfs.ext4", "ssh_host_ed25519_key", "ssh_host_ed25519_key.pub"}, names, "no memory file")
}

func TestTakeSnapshotWithDataDisk(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewMachine(t))
	f.createWithData(t, 1000, "demo", "/home", 3)
	f.r.show = []string{showActive}
	w, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)

	got := f.snapshotOf(t, w, "clean")
	assert.Equal(t, 13, got.SizeGiB)
	assert.Equal(t, 10, got.DiskGiB)
	assert.Equal(t, 3, got.DataGiB)
	assert.Equal(t, "/home", got.DataMount)
	freezes := f.agent.Freezes()
	require.NotEmpty(t, freezes)
	assert.Equal(t, []string{"/home"}, freezes[len(freezes)-1].Paths)
	assertSameDisk(t, filepath.Join(f.data, "vms", w.ID, "data.ext4"), f.snapshotPath(t, 1000, "clean", "data.ext4"))
	assert.Equal(t, store.StateRunning, storeRow(t, f, w.ID).State)
}

func TestTakeSnapshotRefusals(t *testing.T) {
	t.Run("label", func(t *testing.T) {
		f := newFixture(t)
		f.create(t, 1000, "demo")
		_, err := f.m.TakeSnapshot(ctx, 1000, "demo", "Clean")
		require.ErrorIs(t, err, ErrInvalid)
		assert.EqualError(t, err, `invalid request: label: must match ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$, got "Clean"`)
		assertNoSnapshots(t, f, 1000)
	})
	t.Run("busy", func(t *testing.T) {
		f := newFixture(t)
		w := f.create(t, 1000, "demo")
		require.NoError(t, f.st.SetState(ctx, w.ID, store.StateStarting, ""))
		unlock, err := Lock(f.m, 1000, "demo")
		require.NoError(t, err)
		defer unlock()
		_, err = f.m.TakeSnapshot(ctx, 1000, "demo", "clean")
		require.ErrorIs(t, err, ErrBusy)
		assert.ErrorContains(t, err, "busy: demo")
		assertNoSnapshots(t, f, 1000)
	})
	t.Run("state", func(t *testing.T) {
		f := newFixture(t)
		w := f.create(t, 1000, "demo")
		require.NoError(t, f.st.SetState(ctx, w.ID, store.StateStopping, ""))
		_, err := f.m.TakeSnapshot(ctx, 1000, "demo", "clean")
		require.ErrorIs(t, err, ErrState)
		assert.EqualError(t, err, "wrong workspace state: workspace is stopping")
		assertNoSnapshots(t, f, 1000)
	})
	t.Run("stuck", func(t *testing.T) {
		f := newFixture(t)
		w := f.stuck(t, 1000, "demo")
		f.r.show = []string{showActive}
		_, err := f.m.TakeSnapshot(ctx, 1000, "demo", "clean")
		require.ErrorIs(t, err, ErrStuck)
		assert.True(t, strings.HasPrefix(err.Error(), "snapshot: "), err)
		assert.Equal(t, "still active after kill", storeRow(t, f, w.ID).LastError)
		assertNoSnapshots(t, f, 1000)
		assert.NoDirExists(t, filepath.Join(f.data, "snapshots"))
	})
	t.Run("label in use", func(t *testing.T) {
		f := newFixture(t)
		w := f.create(t, 1000, "demo")
		first := f.snapshotOf(t, w, "clean")
		_, err := f.m.TakeSnapshot(ctx, 1000, "demo", "clean")
		require.ErrorIs(t, err, store.ErrSnapshotExists)
		assert.EqualError(t, err, "snapshot clean already exists")
		rows, err := f.m.ListSnapshots(ctx, 1000, false)
		require.NoError(t, err)
		assert.Equal(t, []api.Snapshot{first}, rows)
		assert.FileExists(t, f.snapshotPath(t, 1000, "clean", "rootfs.ext4"))
	})
	t.Run("quota", func(t *testing.T) {
		f := newFixture(t)
		f.m = New(f.cfgWith(func(c *Config) { c.Quota = Quota{SnapshotGiB: 12} }), f.st)
		held, err := f.st.CreateSnapshot(ctx, store.Snapshot{OwnerUID: 1000, Label: "held", Source: "old", VCPUs: 1, MemoryMiB: 512, DiskGiB: 1, DataGiB: 1, DataMount: "/data"}, nil)
		require.NoError(t, err)
		require.NoError(t, f.st.SetSnapshotState(ctx, held.ID, store.SnapshotStateReady))
		w := f.createWithData(t, 1000, "demo", "/home", 3)

		_, err = f.m.TakeSnapshot(ctx, 1000, "demo", "clean")
		require.ErrorIs(t, err, ErrQuota)
		assert.EqualError(t, err, "quota exceeded: snapshot_gib: 2 in use, 13 requested, limit 12")
		rows, err := f.st.ListSnapshots(ctx, 1000, false)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, "held", rows[0].Label)
		assert.NoDirExists(t, filepath.Join(f.data, "snapshots"))
		assert.Equal(t, store.StateStopped, storeRow(t, f, w.ID).State)
		assert.True(t, CreateMuFree(f.m))
	})
	t.Run("quota counts the workspace's own suspend", func(t *testing.T) {
		f := newFixtureWithRecorder(t, fcapitest.NewMachine(t))
		f.m = New(f.cfgWith(func(c *Config) { c.Quota = Quota{SnapshotGiB: 11} }), f.st)
		f.suspended(t, 1000, "demo")

		_, err := f.m.TakeSnapshot(ctx, 1000, "demo", "clean")
		require.ErrorIs(t, err, ErrQuota)
		assert.EqualError(t, err, "quota exceeded: snapshot_gib: 2 in use, 10 requested, limit 11")
		assertNoSnapshots(t, f, 1000)
	})
}

func TestTakeSnapshotFreezeErrorLeavesRunning(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewMachine(t))
	w := f.running(t, 1000, "demo")
	f.withAgent(t, guesttest.FailingFreeze(t, testHello, "freeze /home: device or resource busy"))

	_, err := f.m.TakeSnapshot(ctx, 1000, "demo", "clean")
	assert.EqualError(t, err, "freeze: freeze /home: device or resource busy")
	assert.Equal(t, []wire.Type{wire.TypeFreeze, wire.TypeThaw}, f.agent.Requests())
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateRunning, row.State)
	assert.Empty(t, row.LastError)
	assertNoSnapshots(t, f, 1000)
	assert.Zero(t, patches(f.rec))
	assert.Equal(t, "Running", f.rec.State())
}

func TestTakeSnapshotPauseErrorThawsAndLeavesRunning(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewMachine(t))
	w := f.running(t, 1000, "demo")
	f.rec.Refuse("PATCH /vm", 400, `{"fault_message":"vm is busy"}`)

	_, err := f.m.TakeSnapshot(ctx, 1000, "demo", "clean")
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "pause: "), err.Error())
	assert.Contains(t, err.Error(), "vm is busy")
	assert.Equal(t, 1, patches(f.rec), "nothing to resume")
	assert.Equal(t, []wire.Type{wire.TypeFreeze, wire.TypeThaw}, tail(f.agent.Requests(), 2))
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateRunning, row.State)
	assert.Empty(t, row.LastError)
	assertNoSnapshots(t, f, 1000)
}

func TestTakeSnapshotCopyErrorResumesInPlace(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewMachine(t))
	w := f.running(t, 1000, "demo")
	// A regular file where the snapshots directory goes: MkdirAll fails.
	require.NoError(t, os.WriteFile(filepath.Join(f.data, "snapshots"), nil, 0o600))
	logs := captureLog(t)

	_, err := f.m.TakeSnapshot(ctx, 1000, "demo", "clean")
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "copy: "), err.Error())
	assert.Contains(t, logs.String(), "remove partial snapshot", "the removal under a file fails too, logged")
	assert.Equal(t, []string{"PATCH /vm", "PATCH /vm"}, tail(f.rec.Lines(), 2))
	assert.JSONEq(t, `{"state":"Resumed"}`, f.rec.Last().Body)
	assert.Equal(t, "Running", f.rec.State())
	assert.Equal(t, []wire.Type{wire.TypeFreeze, wire.TypeThaw}, tail(f.agent.Requests(), 2))
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateRunning, row.State)
	assert.Empty(t, row.LastError)
	rows, err := f.st.ListSnapshots(ctx, 1000, false)
	require.NoError(t, err)
	assert.Empty(t, rows)
	assert.NotContains(t, strings.Join(f.r.calls(), "\n"), "systemctl kill")
}

func TestTakeSnapshotThawErrorAfterCopyKeepsSnapshot(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewMachine(t))
	w := f.running(t, 1000, "demo")
	f.withAgent(t, hookedAgent(t, func(typ wire.Type) bool { return typ == wire.TypeFreeze }))
	f.r.afterKill = showKilled
	logs := captureLog(t)

	_, err := f.m.TakeSnapshot(ctx, 1000, "demo", "clean")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "thaw: ")
	assert.Contains(t, logs.String(), "snapshot could not resume the workspace; killing it")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateStopped, row.State)
	assert.Equal(t, strings.ReplaceAll(err.Error(), "\n", "; "), row.LastError)
	assert.NotContains(t, row.LastError, "\n", "hvm ls shows one line")
	assert.Contains(t, f.r.calls(), "systemctl kill --signal=KILL hvm-vm-"+w.ID+".service")
	assert.NoDirExists(t, f.jailDir(w))

	sn, err := f.st.GetSnapshot(ctx, 1000, "clean")
	require.NoError(t, err)
	assert.Equal(t, store.SnapshotStateReady, sn.State, "the copies are complete")
	assertSameDisk(t, filepath.Join(f.data, "vms", w.ID, "rootfs.ext4"), f.snapshotPath(t, 1000, "clean", "rootfs.ext4"))
	assert.FileExists(t, f.snapshotPath(t, 1000, "clean", "ssh_host_ed25519_key"))
}

func TestTakeSnapshotOutlivesCancelledRequest(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewMachine(t))
	w := f.running(t, 1000, "demo")
	reqCtx, cancel := context.WithCancel(ctx)
	cancel()

	got, err := f.m.TakeSnapshot(reqCtx, 1000, "demo", "clean")
	require.NoError(t, err)
	assert.Equal(t, store.SnapshotStateReady, got.State)
	assert.Equal(t, store.StateRunning, storeRow(t, f, w.ID).State)
	assert.Equal(t, "Running", f.rec.State())
	assert.Equal(t, []wire.Type{wire.TypeFreeze, wire.TypeThaw}, tail(f.agent.Requests(), 2))
}

func TestListAndRemoveSnapshots(t *testing.T) {
	f := newFixture(t)
	empty, err := f.m.ListSnapshots(ctx, 1000, false)
	require.NoError(t, err)
	assert.NotNil(t, empty, "the daemon sends []")
	assert.Empty(t, empty)

	w := f.create(t, 1000, "demo")
	f.snapshotOf(t, w, "clean")
	f.snapshotOf(t, w, "base")
	f.snapshotOf(t, f.create(t, 1001, "demo"), "clean")

	mine, err := f.m.ListSnapshots(ctx, 1000, false)
	require.NoError(t, err)
	require.Len(t, mine, 2)
	assert.Equal(t, "base", mine[0].Label)
	assert.Equal(t, "clean", mine[1].Label)
	all, err := f.m.ListSnapshots(ctx, 0, true)
	require.NoError(t, err)
	assert.Len(t, all, 3)

	dir := filepath.Dir(f.snapshotPath(t, 1000, "clean", "rootfs.ext4"))
	require.NoError(t, f.m.RemoveSnapshot(ctx, 1000, "clean"))
	_, err = f.st.GetSnapshot(ctx, 1000, "clean")
	assert.ErrorIs(t, err, store.ErrSnapshotNotFound)
	assert.NoDirExists(t, dir)
	assert.FileExists(t, f.snapshotPath(t, 1001, "clean", "rootfs.ext4"), "another owner's label is theirs")

	err = f.m.RemoveSnapshot(ctx, 1000, "nope")
	require.ErrorIs(t, err, store.ErrSnapshotNotFound)
	assert.EqualError(t, err, "snapshot nope not found")

	base, err := f.st.GetSnapshot(ctx, 1000, "base")
	require.NoError(t, err)
	require.NoError(t, f.st.SetSnapshotState(ctx, base.ID, store.SnapshotStateCreating))
	err = f.m.RemoveSnapshot(ctx, 1000, "base")
	require.ErrorIs(t, err, ErrBusy)
	assert.ErrorContains(t, err, "busy: base")
	assert.FileExists(t, f.snapshotPath(t, 1000, "base", "rootfs.ext4"))
}

func TestWatchSkipsSnapshotting(t *testing.T) {
	f := newFixture(t)
	w := f.running(t, 1000, "demo")
	require.NoError(t, f.st.SetState(ctx, w.ID, store.StateSnapshotting, ""))
	f.r.show = []string{showExited0}
	calls := len(f.r.calls())
	wctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	f.m.Watch(wctx)
	assert.Equal(t, store.StateSnapshotting, storeRow(t, f, w.ID).State)
	assert.DirExists(t, f.jailDir(w))
	assert.NotContains(t, f.r.calls()[calls:], "ip link del hvm0", "no cleanup")
}

func TestRemoveWorkspaceKeepsSnapshots(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	f.snapshotOf(t, w, "clean")
	root := f.snapshotPath(t, 1000, "clean", "rootfs.ext4")

	require.NoError(t, f.m.Remove(ctx, 1000, "demo", false))
	rows, err := f.m.ListSnapshots(ctx, 1000, false)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "clean", rows[0].Label)
	assert.Equal(t, "demo", rows[0].Source)
	assert.FileExists(t, root)
	assert.FileExists(t, f.snapshotPath(t, 1000, "clean", "ssh_host_ed25519_key.pub"))
}

func TestTakeSnapshotRecordsHooksAndCreatePending(t *testing.T) {
	f := newFixture(t)
	hooks := api.Hooks{OnCreate: []string{"make setup"}, OnDataCreate: []string{"make seed"}, OnSecrets: []string{"reload"},
		Env: map[string]string{"A": "1"}, Workdir: "~/app"}
	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Hooks: hooks, Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(3)}}, contextTar(t), io.Discard)
	require.NoError(t, err)
	f.snapshotOf(t, w, "pending")
	sn, err := f.st.GetSnapshot(ctx, 1000, "pending")
	require.NoError(t, err)
	assert.Equal(t, hooks, sn.Hooks)
	assert.True(t, sn.CreatePending)
	assert.True(t, sn.DataCreatePending)

	require.NoError(t, f.st.SetCreatePending(ctx, w.ID, false))
	require.NoError(t, f.st.SetDataCreatePending(ctx, w.ID, false))
	f.snapshotOf(t, w, "done")
	sn, err = f.st.GetSnapshot(ctx, 1000, "done")
	require.NoError(t, err)
	assert.Equal(t, hooks, sn.Hooks)
	assert.False(t, sn.CreatePending)
	assert.False(t, sn.DataCreatePending)
}

func TestSnapshotCloneRestoreCarryContextDigest(t *testing.T) {
	f := newFixture(t)
	src := f.create(t, 1000, "src")
	require.NotEmpty(t, src.ContextDigest)
	sn := f.snapshotOf(t, src, "base")
	assert.Equal(t, src.ContextDigest, sn.ContextDigest)
	stored, err := f.st.GetSnapshot(ctx, 1000, "base")
	require.NoError(t, err)
	assert.Equal(t, src.ContextDigest, stored.ContextDigest)

	clone, err := f.m.Clone(ctx, 1000, "base", "copy")
	require.NoError(t, err)
	assert.Equal(t, src.ContextDigest, clone.ContextDigest)
	assert.Equal(t, src.ContextDigest, storeRow(t, f, clone.ID).ContextDigest)

	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo"}, contextTarPlus(t, "app.py", "print(1)\n"), io.Discard)
	require.NoError(t, err)
	require.NotEmpty(t, w.ContextDigest)
	require.NotEqual(t, src.ContextDigest, w.ContextDigest)
	got, err := f.m.Restore(ctx, 1000, "demo", "base")
	require.NoError(t, err)
	assert.Equal(t, src.ContextDigest, got.ContextDigest)
	assert.Equal(t, src.ContextDigest, storeRow(t, f, w.ID).ContextDigest)
}

func TestSnapshotCloneRestoreCarryBuildSecretsDigest(t *testing.T) {
	f := newFixture(t)
	src, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "src", Secrets: []api.Secret{{Name: "TOKEN", Value: []byte("y")}}}, mountingTar(t), io.Discard)
	require.NoError(t, err)
	want := storeRow(t, f, src.ID).BuildSecretsDigest
	require.NotEmpty(t, want)
	f.snapshotOf(t, src, "base")
	stored, err := f.st.GetSnapshot(ctx, 1000, "base")
	require.NoError(t, err)
	assert.Equal(t, want, stored.BuildSecretsDigest)

	clone, err := f.m.Clone(ctx, 1000, "base", "copy")
	require.NoError(t, err)
	assert.Equal(t, want, storeRow(t, f, clone.ID).BuildSecretsDigest)

	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Secrets: []api.Secret{{Name: "TOKEN", Value: []byte("z")}}}, mountingTar(t), io.Discard)
	require.NoError(t, err)
	require.NotEqual(t, want, storeRow(t, f, w.ID).BuildSecretsDigest)
	_, err = f.m.Restore(ctx, 1000, "demo", "base")
	require.NoError(t, err)
	assert.Equal(t, want, storeRow(t, f, w.ID).BuildSecretsDigest)
}

// TestSnapshotCarriesSSHKey pins that a clone and a restore keep the
// ssh_key flag of the secrets they copy or keep.
func TestSnapshotCarriesSSHKey(t *testing.T) {
	f := newFixture(t)
	key, _ := sshkeytest.Ed25519(t)
	src := f.createWithSecrets(t, 1000, "src", []api.Secret{{Name: "K", Value: key, SSHKey: true}})
	want := []store.Secret{{Name: "K", Value: key, SSHKey: true}}
	require.Equal(t, want, secretRows(t, f, src.ID))
	f.snapshotOf(t, src, "base")

	clone, err := f.m.Clone(ctx, 1000, "base", "copy")
	require.NoError(t, err)
	assert.Equal(t, want, secretRows(t, f, clone.ID))
	assert.Equal(t, []api.SecretInfo{{Name: "K", SSHKey: true}}, clone.Secrets)

	// Restore keeps the workspace's own secrets, so its own flagged row
	// survives, flag and all.
	own, _ := sshkeytest.Ed25519(t)
	w := f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "OWN", Value: own, SSHKey: true}})
	got, err := f.m.Restore(ctx, 1000, "demo", "base")
	require.NoError(t, err)
	assert.Equal(t, []store.Secret{{Name: "OWN", Value: own, SSHKey: true}}, secretRows(t, f, w.ID))
	assert.Equal(t, []api.SecretInfo{{Name: "OWN", SSHKey: true}}, got.Secrets)
}

func TestTakeSnapshotCarriesAgentProtocol(t *testing.T) {
	f := newFixture(t)
	src := f.create(t, 1000, "src")
	setAgentProtocol(t, f, src.ID, 7)
	f.snapshotOf(t, src, "base")
	stored, err := f.st.GetSnapshot(ctx, 1000, "base")
	require.NoError(t, err)
	assert.Equal(t, 7, stored.AgentProtocol)
}

func TestSnapshotAndCloneCarryEnvironment(t *testing.T) {
	f := newFixture(t)
	env := map[string]string{"A": "1"}
	src := f.createWithEnv(t, 1000, "src", envConfig, env, "~/app")
	f.snapshotOf(t, src, "base")
	stored, err := f.st.GetSnapshot(ctx, 1000, "base")
	require.NoError(t, err)
	want := [4]any{envImage, "/srv", env, "~/app"}
	assert.Equal(t, want, [4]any{stored.ImageEnv, stored.ImageWorkdir, stored.Env, stored.Workdir})

	clone, err := f.m.Clone(ctx, 1000, "base", "copy")
	require.NoError(t, err)
	row := storeRow(t, f, clone.ID)
	assert.Equal(t, want, [4]any{row.ImageEnv, row.ImageWorkdir, row.Env, row.Workdir})
	assert.Equal(t, want, [4]any{clone.ImageEnv, clone.ImageWorkdir, clone.Env, clone.Workdir})
}
