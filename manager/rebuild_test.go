package manager_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/image"
	. "github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/spec"
	"github.com/kenaucly/hvm/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPlanUpdate(t *testing.T) {
	w := store.Workspace{Name: "demo", VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10, DataMount: "/home", DataGiB: 20, DefaultUser: "dev"}
	sp := specWith(t, "demo", 4, 4096, 12, "/home", 30)
	u, seed, drop, err := PlanUpdate(w, sp, false)
	require.NoError(t, err)
	assert.Equal(t, store.SpecUpdate{VCPUs: 4, MemoryMiB: 4096, DiskGiB: 12, DNS: []string{"1.1.1.1"}, DataMount: "/home", DataGiB: 30, DefaultUser: "dev", AgentProtocol: new(int)}, u)
	assert.False(t, seed)
	assert.False(t, drop)

	_, seed, drop, err = PlanUpdate(store.Workspace{Name: "demo", VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10}, sp, false)
	require.NoError(t, err)
	assert.True(t, seed)
	assert.False(t, drop)

	u, seed, drop, err = PlanUpdate(w, specWith(t, "demo", 2, 2048, 10, "/work", 20), false)
	require.NoError(t, err)
	assert.Equal(t, "/work", u.DataMount, "a new mount is taken as it is")
	assert.False(t, seed)
	assert.False(t, drop)

	u, seed, drop, err = PlanUpdate(w, specWith(t, "demo", 2, 2048, 10, "", 0), true)
	require.NoError(t, err)
	assert.Equal(t, store.SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10, DNS: []string{"1.1.1.1"}, DefaultUser: "dev", AgentProtocol: new(int)}, u, "no mount and no size")
	assert.False(t, seed)
	assert.True(t, drop)

	u, seed, drop, err = PlanUpdate(w, sp, true)
	require.NoError(t, err)
	assert.Equal(t, [2]any{"/home", 30}, [2]any{u.DataMount, u.DataGiB}, "a spec that keeps data ignores the flag")
	assert.False(t, seed)
	assert.False(t, drop)

	_, seed, drop, err = PlanUpdate(store.Workspace{Name: "demo", VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10}, specWith(t, "demo", 2, 2048, 10, "", 0), true)
	require.NoError(t, err)
	assert.False(t, seed)
	assert.False(t, drop, "nothing to drop")

	for _, c := range []struct {
		sp  spec.Workspace
		msg string
	}{
		{specWith(t, "demo", 2, 2048, 10, "/home", 10), "data disk is 20 GiB; 10 GiB would shrink it"},
		{specWith(t, "demo", 2, 2048, 8, "/home", 20), "root disk is 10 GiB; 8 GiB would shrink it"},
		{specWith(t, "demo", 2, 2048, 10, "", 0), "hvm.yaml has no data disk but the workspace has one; run hvm rebuild --drop-data to lose /home, or hvm apply --dry-run to see the plan"},
		{specWith(t, "demo2", 2, 2048, 10, "/home", 20), "spec name demo2 does not match workspace demo"},
	} {
		_, _, _, err := PlanUpdate(w, c.sp, false)
		assert.ErrorIs(t, err, ErrInvalid)
		assert.ErrorContains(t, err, c.msg)
	}
}

func TestRebuildReplacesRootKeepsDataAndGrowsIt(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	logs := captureLog(t)
	dir := filepath.Join(f.data, "vms", w.ID)
	before, err := os.Stat(filepath.Join(dir, "data.ext4"))
	require.NoError(t, err)
	rootBefore, err := os.Stat(filepath.Join(dir, "rootfs.ext4"))
	require.NoError(t, err)
	hostKey, err := os.ReadFile(filepath.Join(dir, "ssh_host_ed25519_key.pub"))
	require.NoError(t, err)
	n := len(f.r.calls())
	got, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: res(4, 4096, 12), Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(30)}}, contextTar(t), io.Discard, false)
	require.NoError(t, err)
	assert.Equal(t, [4]int{4, 4096, 12, 30}, [4]int{got.VCPUs, got.MemoryMiB, got.DiskGiB, got.DataGiB})
	assert.Equal(t, "stopped", got.State)
	after, err := os.Stat(filepath.Join(dir, "data.ext4"))
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after), "the data disk's inode survives")
	rootAfter, err := os.Stat(filepath.Join(dir, "rootfs.ext4"))
	require.NoError(t, err)
	assert.False(t, os.SameFile(rootBefore, rootAfter), "the root disk is a new file")
	assert.Equal(t, int64(12)<<30, rootAfter.Size())
	calls := f.r.calls()[n:]
	data := filepath.Join(dir, "data.ext4")
	assert.Equal(t, []string{"truncate -s " + strconv.FormatInt(30<<30, 10) + " " + data, "e2fsck -f -p " + data, "resize2fs " + data}, calls[len(calls)-3:])
	assert.Less(t, indexOf(calls, "docker buildx build"), indexOf(calls, "truncate"), "grow follows a successful build")
	assert.Less(t, indexOf(calls, "mkfs.ext4"), indexOf(calls, "truncate"), "grow follows the new root disk")
	assert.NotContains(t, strings.Join(calls, "\n"), "-L hvm-data", "no reseed")
	keyAfter, err := os.ReadFile(filepath.Join(dir, "ssh_host_ed25519_key.pub"))
	require.NoError(t, err)
	assert.Equal(t, hostKey, keyAfter, "the host key is kept")
	assert.NoDirExists(t, filepath.Join(dir, "build"))
	row := storeRow(t, f, w.ID)
	assert.Equal(t, [4]int{4, 4096, 12, 30}, [4]int{row.VCPUs, row.MemoryMiB, row.DiskGiB, row.DataGiB})
	assert.Equal(t, "/home", row.DataMount)
	assert.NotContains(t, logs.String(), "removed orphan data disk")
}

func TestRebuildRemovesOrphanDataDisk(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	orphan := filepath.Join(f.data, "vms", w.ID, "data.ext4")
	require.NoError(t, os.WriteFile(orphan, []byte("stray"), 0o600))
	logs := captureLog(t)
	_, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard, false)
	require.NoError(t, err)
	assert.NoFileExists(t, orphan)
	assert.Contains(t, logs.String(), `msg="removed orphan data disk" workspace=`+w.ID)
}

func TestRebuildWithoutOrphanLogsNothing(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	logs := captureLog(t)
	_, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard, false)
	require.NoError(t, err)
	assert.NoFileExists(t, filepath.Join(f.data, "vms", w.ID, "data.ext4"))
	assert.NotContains(t, logs.String(), "removed orphan data disk")
}

func TestRebuildOrphanRemovalFailure(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	orphan := filepath.Join(f.data, "vms", w.ID, "data.ext4")
	require.NoError(t, os.MkdirAll(filepath.Join(orphan, "keep"), 0o700))
	n := len(f.r.calls())
	_, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard, false)
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "remove orphan data disk: "), err)
	assert.DirExists(t, orphan)
	assert.Equal(t, -1, indexOf(f.r.calls()[n:], "docker buildx build"), "the build never ran")
}

func TestRebuildCommitOutlivesCancelledRequest(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ctxErrs := map[string]error{}
	f.r.onRun = func(c context.Context, call string) {
		switch {
		case strings.HasPrefix(call, "mkfs.ext4"):
			cancel() // the client goes away as the build's last step runs
		case strings.HasPrefix(call, "truncate"), strings.HasPrefix(call, "e2fsck"), strings.HasPrefix(call, "resize2fs"):
			ctxErrs[strings.Fields(call)[0]] = c.Err()
		}
	}
	got, err := f.m.Rebuild(reqCtx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: res(4, 4096, 12), Data: &api.DataSpec{SizeGiB: api.Int(30)}}, contextTar(t), io.Discard, false)
	require.NoError(t, err)
	assert.Equal(t, map[string]error{"truncate": nil, "e2fsck": nil, "resize2fs": nil}, ctxErrs, "the grow runs to the end")
	assert.Equal(t, [4]int{4, 4096, 12, 30}, [4]int{got.VCPUs, got.MemoryMiB, got.DiskGiB, got.DataGiB})
	row := storeRow(t, f, w.ID)
	assert.Equal(t, [4]int{4, 4096, 12, 30}, [4]int{row.VCPUs, row.MemoryMiB, row.DiskGiB, row.DataGiB})
}

func TestRebuildAppliesDNSAndDefaultUser(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	f.r.output("docker image inspect", imageConfig("dev\n"))
	got, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Network: api.Network{DNS: []string{"8.8.8.8"}}}, contextTar(t), io.Discard, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"8.8.8.8"}, got.DNS)
	assert.Equal(t, "dev", got.DefaultUser)
	row := storeRow(t, f, w.ID)
	assert.Equal(t, []string{"8.8.8.8"}, row.DNS)
	assert.Equal(t, "dev", row.DefaultUser)
}

func TestRebuildAddsDataDisk(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	dir := filepath.Join(f.data, "vms", w.ID)
	n := len(f.r.calls())
	got, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/work", SizeGiB: api.Int(10)}}, contextTar(t), io.Discard, false)
	require.NoError(t, err)
	assert.Equal(t, [2]any{"/work", 10}, [2]any{got.DataMount, got.DataGiB})
	info, err := os.Stat(filepath.Join(dir, "data.ext4"))
	require.NoError(t, err)
	assert.Equal(t, int64(10)<<30, info.Size())
	calls := f.r.calls()[n:]
	assert.Contains(t, strings.Join(calls, "\n"), "-L hvm-data -E root_owner=0:0 -d "+filepath.Join(dir, "build", "seed"), "seeded as create does")
	assert.Equal(t, -1, indexOf(calls, "truncate"), "a new disk is not grown")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, [2]any{"/work", 10}, [2]any{row.DataMount, row.DataGiB})
	assert.NoDirExists(t, filepath.Join(dir, "build"))
}

func TestRebuildReseedsMissingDataDisk(t *testing.T) {
	// A create interrupted after its row was written leaves data_mount set
	// and no data.ext4.
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	dir := filepath.Join(f.data, "vms", w.ID)
	require.NoError(t, os.Remove(filepath.Join(dir, "data.ext4")))
	before := storeRow(t, f, w.ID)
	n := len(f.r.calls())
	_, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(20)}}, contextTar(t), io.Discard, false)
	require.NoError(t, err)
	info, err := os.Stat(filepath.Join(dir, "data.ext4"))
	require.NoError(t, err)
	assert.Equal(t, int64(20)<<30, info.Size())
	calls := f.r.calls()[n:]
	assert.Contains(t, strings.Join(calls, "\n"), "-L hvm-data", "the data disk is seeded again")
	assert.Equal(t, -1, indexOf(calls, "truncate"), "a new disk is not grown")
	after := storeRow(t, f, w.ID)
	after.UpdatedAt = before.UpdatedAt // the rebuild writes the row again
	assert.Equal(t, before, after, "the row is unchanged")
}

func TestRebuildReseedsMissingDataDiskAtNewSize(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	dir := filepath.Join(f.data, "vms", w.ID)
	require.NoError(t, os.Remove(filepath.Join(dir, "data.ext4")))
	n := len(f.r.calls())
	got, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(30)}}, contextTar(t), io.Discard, false)
	require.NoError(t, err)
	assert.Equal(t, 30, got.DataGiB)
	info, err := os.Stat(filepath.Join(dir, "data.ext4"))
	require.NoError(t, err)
	assert.Equal(t, int64(30)<<30, info.Size(), "made at the new size")
	assert.Equal(t, -1, indexOf(f.r.calls()[n:], "truncate"), "a new disk is not grown")
}

func TestRebuildRefusesRunningAndBusy(t *testing.T) {
	f := newFixture(t)
	f.create(t, 1000, "demo")
	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	_, err = f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard, false)
	assert.ErrorIs(t, err, ErrState)
	assert.EqualError(t, err, "wrong workspace state: workspace is running")

	f.create(t, 1000, "other")
	unlock, err := Lock(f.m, 1000, "other")
	require.NoError(t, err)
	defer unlock()
	n := len(f.r.calls())
	_, err = f.m.Rebuild(ctx, 1000, "other", api.CreateSpec{Name: "other"}, contextTar(t), io.Discard, false)
	assert.ErrorIs(t, err, ErrBusy)
	assert.Len(t, f.r.calls(), n, "nothing ran")
}

func TestRebuildRefusesInvalidAndUnknown(t *testing.T) {
	f := newFixture(t)
	f.createWithData(t, 1000, "demo", "/home", 20)
	n := len(f.r.calls())
	_, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Data: &api.DataSpec{SizeGiB: api.Int(10)}}, contextTar(t), io.Discard, false)
	assert.ErrorIs(t, err, ErrInvalid)
	assert.ErrorContains(t, err, "data disk is 20 GiB; 10 GiB would shrink it")
	_, err = f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: api.Resources{VCPUs: api.Int(0)}, Data: &api.DataSpec{}}, contextTar(t), io.Discard, false)
	assert.ErrorIs(t, err, ErrInvalid, "the spec is validated as create does")
	assert.Len(t, f.r.calls(), n, "nothing ran")
	_, err = f.m.Rebuild(ctx, 1000, "demo2", api.CreateSpec{Name: "demo2"}, contextTar(t), io.Discard, false)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestRebuildFailedBuildLeavesEverything(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	dir := filepath.Join(f.data, "vms", w.ID)
	rootBefore, err := os.Stat(filepath.Join(dir, "rootfs.ext4"))
	require.NoError(t, err)
	dataBefore, err := os.Stat(filepath.Join(dir, "data.ext4"))
	require.NoError(t, err)
	rowBefore := storeRow(t, f, w.ID)
	f.r.fail("docker buildx build", errors.New("boom"))
	_, err = f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: res(4, 4096, 12), Data: &api.DataSpec{SizeGiB: api.Int(30)}}, contextTar(t), io.Discard, false)
	assert.ErrorContains(t, err, "boom")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, rowBefore, row, "the row is unchanged")
	assert.Equal(t, 2, row.VCPUs)
	rootAfter, err := os.Stat(filepath.Join(dir, "rootfs.ext4"))
	require.NoError(t, err)
	assert.True(t, os.SameFile(rootBefore, rootAfter))
	dataAfter, err := os.Stat(filepath.Join(dir, "data.ext4"))
	require.NoError(t, err)
	assert.True(t, os.SameFile(dataBefore, dataAfter))
	assert.Equal(t, int64(20)<<30, dataAfter.Size())
	assert.NoDirExists(t, filepath.Join(dir, "build"))
	assert.NotContains(t, f.r.calls(), "docker rmi hvm/1000/demo:user", "the old image still backs the workspace")
}

func TestRebuildQuotaExcludesOwnSizes(t *testing.T) {
	f := newFixture(t)
	f.m = New(f.cfgWith(func(c *Config) { c.Quota = Quota{DiskGiB: 30} }), f.st)
	f.createWithData(t, 1000, "demo", "/home", 20)
	_, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Data: &api.DataSpec{SizeGiB: api.Int(20)}}, contextTar(t), io.Discard, false)
	require.NoError(t, err)
	n := len(f.r.calls())
	_, err = f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Data: &api.DataSpec{SizeGiB: api.Int(25)}}, contextTar(t), io.Discard, false)
	require.ErrorIs(t, err, ErrQuota)
	assert.EqualError(t, err, "quota exceeded: disk_gib: 0 in use, 35 requested, limit 30")
	assert.Len(t, f.r.calls(), n, "no build was attempted")
}

func TestRebuildGeneratesMissingHostKey(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	key := filepath.Join(f.data, "vms", w.ID, "ssh_host_ed25519_key")
	require.NoError(t, os.Remove(key))
	require.NoError(t, os.Remove(key+".pub"))
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.ErrorContains(t, err, "workspace has no host key")
	got, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard, false)
	require.NoError(t, err)
	assert.FileExists(t, key)
	assert.FileExists(t, key+".pub")
	assert.NotEmpty(t, got.HostKey)
	f.r.show = []string{showActive}
	started, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "running", started.State)
}

// specWith returns a spec named name, defaulted as hvmd defaults one, with
// the given sizes and, unless mount is "", a data disk of gib GiB mounted
// there.
func specWith(t *testing.T, name string, vcpus, memoryMiB, diskGiB int, mount string, gib int) spec.Workspace {
	t.Helper()
	sp := spec.Workspace{Name: name, Resources: spec.Resources{VCPUs: vcpus, MemoryMiB: memoryMiB, DiskGiB: diskGiB}}
	if mount != "" {
		sp.Data = &spec.Data{Mount: mount, SizeGiB: gib}
	}
	sp.ApplyDefaults()
	sp.Network.DNS = slices.Clone(spec.DefaultDNS) // as specFromCreate fills it
	require.NoError(t, sp.Validate())
	return sp
}

// indexOf returns the index of the first of calls starting with prefix, -1
// when none does.
func indexOf(calls []string, prefix string) int {
	for i, c := range calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

func TestRebuildReplacesSecrets(t *testing.T) {
	f := newFixture(t)
	w := f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "OLD", Value: []byte("o")}, {Name: "TOKEN", Value: []byte("t")}})
	_, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Secrets: []api.Secret{{Name: "TOKEN", Export: true, Value: []byte("new")}}}, contextTar(t), io.Discard, false)
	require.NoError(t, err)
	rows, err := f.st.Secrets(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, []store.Secret{{Name: "TOKEN", Export: true, Value: []byte("new")}}, rows)

	n := len(f.r.calls())
	_, err = f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Secrets: []api.Secret{{Name: "HOME", Value: []byte("x")}}}, contextTar(t), io.Discard, false)
	assert.ErrorIs(t, err, ErrInvalid)
	assert.ErrorContains(t, err, "secrets[0].name: HOME is reserved")
	assert.Len(t, f.r.calls(), n, "nothing ran")
	rows, err = f.st.Secrets(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, []store.Secret{{Name: "TOKEN", Export: true, Value: []byte("new")}}, rows)

	_, err = f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard, false)
	require.NoError(t, err)
	rows, err = f.st.Secrets(ctx, w.ID)
	require.NoError(t, err)
	assert.Empty(t, rows, "a spec without secrets leaves none")
}

func TestRebuildRefusesStuckUnit(t *testing.T) {
	f := newFixture(t)
	w := f.stuck(t, 1000, "demo")
	f.r.show = []string{showActive}
	n := len(f.r.calls())
	_, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard, false)
	require.ErrorIs(t, err, ErrStuck)
	assert.True(t, strings.HasPrefix(err.Error(), "rebuild: "), err)
	assert.NotContains(t, strings.Join(f.r.calls()[n:], "\n"), "docker buildx")
	assert.Equal(t, "still active after kill", storeRow(t, f, w.ID).LastError)
}

func TestRebuildReleasesStuckUnitOnceGone(t *testing.T) {
	f := newFixture(t)
	w := f.stuck(t, 1000, "demo")
	f.r.show = []string{showKilled}
	n := len(f.r.calls())
	got, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard, false)
	require.NoError(t, err)
	assert.Empty(t, got.LastError)
	assert.Empty(t, storeRow(t, f, w.ID).LastError)
	calls := f.r.calls()[n:]
	del := indexOf(calls, "ip link del hvm0")
	build := indexOf(calls, "docker buildx build")
	require.GreaterOrEqual(t, del, 0, "the old tap is released")
	require.Greater(t, build, del, "before the build")
}

func TestRebuildAfterReleaseKeepsClearedStateOnBuildFailure(t *testing.T) {
	f := newFixture(t)
	w := f.stuck(t, 1000, "demo")
	f.r.show = []string{showKilled}
	f.r.fail("docker buildx build", errors.New("boom"))
	_, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard, false)
	require.ErrorContains(t, err, "boom")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, "stopped", row.State)
	assert.Empty(t, row.LastError, "a plain start works afterwards")
}

// onRootMkfs sets f.r.onRun to call check with the source directory of the
// root disk's mkfs.ext4 call, while that directory still exists.
func onRootMkfs(f *fixture, check func(root string)) {
	f.r.onRun = func(_ context.Context, call string) {
		if !strings.HasPrefix(call, "mkfs.ext4") || !strings.Contains(call, "-L hvm-root") {
			return
		}
		fields := strings.Fields(call)
		if i := slices.Index(fields, "-d"); i >= 0 && i+1 < len(fields) {
			check(fields[i+1])
		}
	}
}

func TestRebuildEmptiesMountInRootDisk(t *testing.T) {
	f := newFixture(t)
	tree := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tree, "home", "ubuntu"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tree, "home", "ubuntu", ".bashrc"), []byte("x"), 0o644))
	f.r.tree = tree
	w := f.createWithData(t, 1000, "demo", "/home", 10)
	dir := filepath.Join(f.data, "vms", w.ID)
	var entries []os.DirEntry
	var readErr error
	called := false
	onRootMkfs(f, func(root string) {
		called = true
		entries, readErr = os.ReadDir(filepath.Join(root, "home"))
	})
	n := len(f.r.calls())
	_, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(10)}}, contextTar(t), io.Discard, false)
	require.NoError(t, err)
	require.True(t, called, "the root disk was made")
	require.NoError(t, readErr, "the mount point is in the root disk")
	assert.Empty(t, entries, "and empty")
	assert.NotContains(t, strings.Join(f.r.calls()[n:], "\n"), "-L hvm-data", "no reseed")
	assert.NoDirExists(t, filepath.Join(dir, "build"))
}

func TestRebuildRefusesSymlinkedMountBeforeMkfs(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 10)
	dir := filepath.Join(f.data, "vms", w.ID)
	rootBefore, err := os.Stat(filepath.Join(dir, "rootfs.ext4"))
	require.NoError(t, err)
	tree := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(tree, "srv"), 0o755))
	require.NoError(t, os.Symlink("srv", filepath.Join(tree, "home")))
	f.r.tree = tree
	n := len(f.r.calls())
	_, err = f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(10)}}, contextTar(t), io.Discard, false)
	require.ErrorIs(t, err, ErrInvalid)
	assert.ErrorContains(t, err, "data mount /home is not a directory in the image")
	assert.Equal(t, -1, indexOf(f.r.calls()[n:], "mkfs.ext4"), "no disk was made")
	rootAfter, err := os.Stat(filepath.Join(dir, "rootfs.ext4"))
	require.NoError(t, err)
	assert.True(t, os.SameFile(rootBefore, rootAfter), "the root disk is kept")
	assert.NoDirExists(t, filepath.Join(dir, "build"))
}

func TestRebuildKeepingDataNeedsNoUser(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/srv/data", 10)
	f.r.tree = passwdWithoutDev(t)
	f.r.output("docker image inspect", imageConfig("dev\n"))
	n := len(f.r.calls())
	got, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/srv/data", SizeGiB: api.Int(10)}}, contextTar(t), io.Discard, false)
	require.NoError(t, err, "the data disk is kept, so the absent mount path's owner is never looked up")
	assert.Equal(t, "dev", got.DefaultUser)
	assert.NotContains(t, strings.Join(f.r.calls()[n:], "\n"), "-L hvm-data", "no reseed")
	assert.NoDirExists(t, filepath.Join(f.data, "vms", w.ID, "build"))
}

func TestRebuildWithoutDataDiskRunsNoSeed(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	tree := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tree, "home"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tree, "home", "x"), []byte("x"), 0o644))
	f.r.tree = tree
	var homeErr, seedErr error
	called := false
	onRootMkfs(f, func(root string) {
		called = true
		_, homeErr = os.Stat(filepath.Join(root, "home", "x"))
		_, seedErr = os.Stat(filepath.Join(filepath.Dir(root), "seed"))
	})
	_, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard, false)
	require.NoError(t, err)
	require.True(t, called, "the root disk was made")
	assert.NoError(t, homeErr, "the image's /home is left in the root disk")
	assert.ErrorIs(t, seedErr, os.ErrNotExist, "no seed directory")
	assert.NoDirExists(t, filepath.Join(f.data, "vms", w.ID, "build"))
}

func TestRebuildPreflightsDataFileSize(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	require.NoError(t, os.Truncate(filepath.Join(f.data, "vms", w.ID, "data.ext4"), 25<<30))
	n := len(f.r.calls())
	_, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(22)}}, contextTar(t), io.Discard, false)
	require.ErrorIs(t, err, ErrInvalid)
	assert.EqualError(t, err, "invalid request: data.ext4 is 25 GiB on disk; refusing to shrink it to 22 GiB; set size_gib to at least 25")
	assert.Equal(t, -1, indexOf(f.r.calls()[n:], "docker buildx"), "no build was attempted")
}

func TestRebuildQuotaRecheckedAfterBuild(t *testing.T) {
	f := newFixture(t)
	f.m = New(f.cfgWith(func(c *Config) { c.Quota = Quota{DiskGiB: 30} }), f.st)
	w := f.create(t, 1000, "demo")
	other := f.create(t, 1000, "other")
	require.Equal(t, [2]int{10, 10}, [2]int{w.DiskGiB, other.DiskGiB})
	dir := filepath.Join(f.data, "vms", w.ID)
	rootBefore, err := os.Stat(filepath.Join(dir, "rootfs.ext4"))
	require.NoError(t, err)
	rowBefore := storeRow(t, f, w.ID)
	o := storeRow(t, f, other.ID)
	f.r.onRun = func(_ context.Context, call string) {
		if strings.HasPrefix(call, "docker buildx build") {
			// Another reservation lands while the build runs.
			require.NoError(t, f.st.UpdateSpec(ctx, o.ID, store.SpecUpdate{VCPUs: o.VCPUs, MemoryMiB: o.MemoryMiB, DiskGiB: 20, DNS: o.DNS, DefaultUser: o.DefaultUser}))
		}
	}
	_, err = f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: api.Resources{DiskGiB: api.Int(12)}}, contextTar(t), io.Discard, false)
	require.ErrorIs(t, err, ErrQuota)
	assert.EqualError(t, err, "quota exceeded: disk_gib: 20 in use, 12 requested, limit 30")
	assert.Equal(t, rowBefore, storeRow(t, f, w.ID), "the row is unchanged")
	rootAfter, err := os.Stat(filepath.Join(dir, "rootfs.ext4"))
	require.NoError(t, err)
	assert.True(t, os.SameFile(rootBefore, rootAfter), "the root disk is kept")
	assert.NoDirExists(t, filepath.Join(dir, "build"))
}

func TestRebuildCommitFailureRemovesBuild(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	dir := filepath.Join(f.data, "vms", w.ID)
	require.NoError(t, os.Mkdir(filepath.Join(dir, "data.ext4"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "data.ext4", "x"), []byte("x"), 0o600))
	_, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/work", SizeGiB: api.Int(10)}}, contextTar(t), io.Discard, false)
	require.Error(t, err)
	assert.NoDirExists(t, filepath.Join(dir, "build"))
}

func TestRebuildGrowFailureAfterCommit(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	data := filepath.Join(f.data, "vms", w.ID, "data.ext4")
	f.r.fail("e2fsck -f -p "+data, errors.New("fsck boom"))
	_, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: res(4, 4096, 12), Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(30)}, Secrets: []api.Secret{{Name: "TOKEN", Value: []byte("t")}}}, contextTar(t), io.Discard, false)
	require.ErrorContains(t, err, "fsck boom")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, [4]int{4, 4096, 12, 20}, [4]int{row.VCPUs, row.MemoryMiB, row.DiskGiB, row.DataGiB},
		"the row records the new root disk and the data disk's old size")
	rows, err := f.st.Secrets(ctx, w.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1, "the secrets went with the new root disk")
	assert.Equal(t, "TOKEN", rows[0].Name)
}

func TestRebuildGrowsDataOutsideCreateMu(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	data := filepath.Join(f.data, "vms", w.ID, "data.ext4")
	var free []bool
	var reserved []int
	f.r.onRun = func(_ context.Context, call string) {
		if strings.HasPrefix(call, "e2fsck -f -p "+data) {
			free = append(free, CreateMuFree(f.m))
			reserved = append(reserved, storeRow(t, f, w.ID).DataGiB)
		}
	}
	_, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(30)}}, contextTar(t), io.Discard, false)
	require.NoError(t, err)
	assert.Equal(t, []bool{true}, free, "a create need not wait for the grow")
	assert.Equal(t, []int{30}, reserved, "the row reserves the new size before the grow")
}

func TestRebuildLateBuildFailureKeepsOldImage(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	rowBefore := storeRow(t, f, w.ID)
	f.r.fail("mkfs.ext4", errors.New("mkfs boom"))
	n := len(f.r.calls())
	_, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: res(4, 4096, 12)}, contextTar(t), io.Discard, false)
	require.ErrorContains(t, err, "mkfs boom")
	calls := f.r.calls()[n:]
	require.GreaterOrEqual(t, indexOf(calls, "docker buildx build"), 0, "the image was built")
	assert.Equal(t, -1, indexOf(calls, "docker rmi"), "the old image still backs the workspace")
	assert.Equal(t, rowBefore, storeRow(t, f, w.ID), "the row is unchanged")
	assert.NoDirExists(t, filepath.Join(f.data, "vms", w.ID, "build"))
}

func TestApplyUpdate(t *testing.T) {
	w := store.Workspace{ID: "id1", Name: "demo", State: store.StateStopped, VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10, DNS: []string{"1.1.1.1"}, DefaultUser: "dev"}
	u := store.SpecUpdate{VCPUs: 4, MemoryMiB: 4096, DiskGiB: 12, DNS: []string{"8.8.8.8"}, DataMount: "/home", DataGiB: 30, DefaultUser: "other",
		ImageEnv: []string{"PATH=/opt/bin"}, ImageWorkdir: "/srv", Env: map[string]string{"A": "1"}, Workdir: "~/app"}
	got := ApplyUpdate(w, u)
	want := w
	want.VCPUs, want.MemoryMiB, want.DiskGiB, want.DNS = 4, 4096, 12, []string{"8.8.8.8"}
	want.DataMount, want.DataGiB = "/home", 30
	want.ImageEnv, want.ImageWorkdir, want.Env, want.Workdir = []string{"PATH=/opt/bin"}, "/srv", map[string]string{"A": "1"}, "~/app"
	assert.Equal(t, want, got)
	assert.Equal(t, [3]string{"id1", "demo", string(store.StateStopped)}, [3]string{got.ID, got.Name, string(got.State)})
}

func TestRebuildRefusesSuspended(t *testing.T) {
	f := newFixture(t)
	w := f.suspended(t, 1000, "demo")
	n := len(f.r.calls())
	_, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard, false)
	assert.ErrorIs(t, err, ErrState)
	assert.EqualError(t, err, "wrong workspace state: workspace is suspended; run hvm stop first")
	assert.Empty(t, f.r.calls()[n:], "no docker buildx")
	assert.Equal(t, store.StateSuspended, storeRow(t, f, w.ID).State)
}

func TestRebuildStoresHooksAndSetsCreatePending(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	require.NoError(t, f.st.SetCreatePending(ctx, w.ID, false))
	hooks := api.Hooks{OnCreate: []string{"make setup"}, OnStart: []string{"make serve"}}
	got, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Hooks: hooks}, contextTar(t), io.Discard, false)
	require.NoError(t, err)
	assert.Equal(t, hooks, got.Hooks)
	assert.True(t, got.CreatePending, "a new root disk runs on_create again")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, hooks, row.Hooks)
	assert.True(t, row.CreatePending)
}

// contextTarPlus is contextTar with one more regular file, name holding
// content.
func contextTarPlus(t *testing.T, name, content string) io.Reader {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	writeFile(t, tw, "Dockerfile.hvm", "FROM ubuntu:24.04\n")
	writeFile(t, tw, name, content)
	require.NoError(t, tw.Close())
	return &buf
}

func TestRebuildReplacesContextDigest(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	before := storeRow(t, f, w.ID).ContextDigest
	require.NotEmpty(t, before)
	got, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo"}, contextTarPlus(t, "app.py", "print(1)\n"), io.Discard, false)
	require.NoError(t, err)
	after := storeRow(t, f, w.ID).ContextDigest
	assert.NotEmpty(t, after)
	assert.NotEqual(t, before, after)
	assert.Equal(t, after, got.ContextDigest)
}

func TestRebuildFailedBuildKeepsContextDigest(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	before := storeRow(t, f, w.ID).ContextDigest
	require.NotEmpty(t, before)
	f.r.fail("docker buildx build", errors.New("boom"))
	_, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: res(4, 4096, 12), Data: &api.DataSpec{SizeGiB: api.Int(30)}}, contextTarPlus(t, "app.py", "print(1)\n"), io.Discard, false)
	assert.ErrorContains(t, err, "boom")
	assert.Equal(t, before, storeRow(t, f, w.ID).ContextDigest)
}

// mountingTar is a context whose Dockerfile mounts the secret TOKEN.
func mountingTar(t *testing.T) io.Reader {
	t.Helper()
	return contextTarWithDockerfile(t, "Dockerfile.hvm", "FROM ubuntu:24.04\nRUN --mount=type=secret,id=TOKEN true\n")
}

func TestRebuildReplacesBuildSecretsDigest(t *testing.T) {
	f := newFixture(t)
	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Secrets: []api.Secret{{Name: "TOKEN", Value: []byte("y")}}}, mountingTar(t), io.Discard)
	require.NoError(t, err)
	before := storeRow(t, f, w.ID).BuildSecretsDigest
	require.NotEmpty(t, before)
	_, err = f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Secrets: []api.Secret{{Name: "TOKEN", Value: []byte("z")}}}, mountingTar(t), io.Discard, false)
	require.NoError(t, err)
	after := storeRow(t, f, w.ID).BuildSecretsDigest
	assert.NotEqual(t, before, after)
	assert.Equal(t, image.SecretsDigest([]string{"TOKEN"}, map[string][]byte{"TOKEN": []byte("z")}), after)
}

func TestRebuildFailedBuildKeepsBuildSecretsDigest(t *testing.T) {
	f := newFixture(t)
	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Secrets: []api.Secret{{Name: "TOKEN", Value: []byte("y")}}}, mountingTar(t), io.Discard)
	require.NoError(t, err)
	before := storeRow(t, f, w.ID).BuildSecretsDigest
	require.NotEmpty(t, before)
	f.r.fail("docker buildx build", errors.New("boom"))
	_, err = f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Secrets: []api.Secret{{Name: "TOKEN", Value: []byte("z")}}}, mountingTar(t), io.Discard, false)
	assert.ErrorContains(t, err, "boom")
	assert.Equal(t, before, storeRow(t, f, w.ID).BuildSecretsDigest)
}

func TestResizeKeepsBuildSecretsDigest(t *testing.T) {
	f := newFixture(t)
	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Secrets: []api.Secret{{Name: "TOKEN", Value: []byte("y")}}}, mountingTar(t), io.Discard)
	require.NoError(t, err)
	before := storeRow(t, f, w.ID).BuildSecretsDigest
	require.NotEmpty(t, before)
	_, err = f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: api.Resources{MemoryMiB: api.Int(4096)}})
	require.NoError(t, err)
	assert.Equal(t, before, storeRow(t, f, w.ID).BuildSecretsDigest)
}

func TestResizeKeepsContextDigest(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	before := storeRow(t, f, w.ID).ContextDigest
	require.NotEmpty(t, before)
	got, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: api.Resources{MemoryMiB: api.Int(4096)}})
	require.NoError(t, err)
	row := storeRow(t, f, w.ID)
	assert.Equal(t, 4096, row.MemoryMiB)
	assert.Equal(t, before, row.ContextDigest)
	assert.Equal(t, before, got.ContextDigest)
}

func TestRebuildRefusesDroppedDataWithoutFlag(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	dir := filepath.Join(f.data, "vms", w.ID)
	dataBefore, err := os.Stat(filepath.Join(dir, "data.ext4"))
	require.NoError(t, err)
	rootBefore, err := os.Stat(filepath.Join(dir, "rootfs.ext4"))
	require.NoError(t, err)
	rowBefore := storeRow(t, f, w.ID)
	n := len(f.r.calls())
	_, err = f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard, false)
	require.ErrorIs(t, err, ErrInvalid)
	assert.EqualError(t, err, "invalid request: hvm.yaml has no data disk but the workspace has one; run hvm rebuild --drop-data to lose /home, or hvm apply --dry-run to see the plan")
	assert.Empty(t, f.r.calls()[n:], "no build was attempted")
	assert.Equal(t, rowBefore, storeRow(t, f, w.ID), "the row is unchanged")
	dataAfter, err := os.Stat(filepath.Join(dir, "data.ext4"))
	require.NoError(t, err)
	assert.True(t, os.SameFile(dataBefore, dataAfter), "the data disk is kept")
	rootAfter, err := os.Stat(filepath.Join(dir, "rootfs.ext4"))
	require.NoError(t, err)
	assert.True(t, os.SameFile(rootBefore, rootAfter), "the root disk is kept")
}

func TestRebuildDropDataRemovesDiskAfterSwap(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	require.NoError(t, f.st.SetCreatePending(ctx, w.ID, false))
	dir := filepath.Join(f.data, "vms", w.ID)
	data := filepath.Join(dir, "data.ext4")
	rootBefore, err := os.Stat(filepath.Join(dir, "rootfs.ext4"))
	require.NoError(t, err)
	present := map[string]bool{}
	onRootMkfs(f, func(string) {
		_, err := os.Stat(data)
		present["mkfs"] = err == nil
	})
	n := len(f.r.calls())
	got, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard, true)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"mkfs": true}, present, "the disk is there while the new root disk is made")
	assert.NoFileExists(t, data)
	rootAfter, err := os.Stat(filepath.Join(dir, "rootfs.ext4"))
	require.NoError(t, err)
	assert.False(t, os.SameFile(rootBefore, rootAfter), "the root disk is a new file")
	calls := strings.Join(f.r.calls()[n:], "\n")
	assert.NotContains(t, calls, "-L hvm-data", "no seed")
	assert.NotContains(t, calls, "truncate", "no grow")
	row := storeRow(t, f, w.ID)
	assert.Empty(t, row.DataMount)
	assert.Zero(t, row.DataGiB)
	assert.True(t, row.CreatePending)
	assert.Empty(t, got.DataMount, "hvm ls shows the root size alone")
	assert.Zero(t, got.DataGiB)
	assert.Equal(t, 10, got.DiskGiB)
	assert.True(t, got.CreatePending)
	assert.NoDirExists(t, filepath.Join(dir, "build"))
}

func TestRebuildDropDataFailedBuildKeepsDisk(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	dir := filepath.Join(f.data, "vms", w.ID)
	dataBefore, err := os.Stat(filepath.Join(dir, "data.ext4"))
	require.NoError(t, err)
	rowBefore := storeRow(t, f, w.ID)
	f.r.fail("docker buildx build", errors.New("boom"))
	_, err = f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard, true)
	require.ErrorContains(t, err, "boom")
	dataAfter, err := os.Stat(filepath.Join(dir, "data.ext4"))
	require.NoError(t, err)
	assert.True(t, os.SameFile(dataBefore, dataAfter), "the data disk is kept")
	assert.Equal(t, int64(20)<<30, dataAfter.Size())
	row := storeRow(t, f, w.ID)
	assert.Equal(t, rowBefore, row, "the row is unchanged")
	assert.Equal(t, [2]any{"/home", 20}, [2]any{row.DataMount, row.DataGiB})
	assert.NoDirExists(t, filepath.Join(dir, "build"))
}

func TestRebuildDropDataIgnoredWhenDeclared(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	dir := filepath.Join(f.data, "vms", w.ID)
	dataBefore, err := os.Stat(filepath.Join(dir, "data.ext4"))
	require.NoError(t, err)
	n := len(f.r.calls())
	got, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(20)}}, contextTar(t), io.Discard, true)
	require.NoError(t, err)
	dataAfter, err := os.Stat(filepath.Join(dir, "data.ext4"))
	require.NoError(t, err)
	assert.True(t, os.SameFile(dataBefore, dataAfter), "the data disk is kept")
	assert.NotContains(t, strings.Join(f.r.calls()[n:], "\n"), "-L hvm-data", "no reseed")
	assert.Equal(t, [2]any{"/home", 20}, [2]any{got.DataMount, got.DataGiB})
	row := storeRow(t, f, w.ID)
	assert.Equal(t, [2]any{"/home", 20}, [2]any{row.DataMount, row.DataGiB})
}

func TestRebuildDropDataRemovalFailureLogsAndSucceeds(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	require.NoError(t, f.st.SetCreatePending(ctx, w.ID, false))
	data := filepath.Join(f.data, "vms", w.ID, "data.ext4")
	// A directory holding a file: os.Remove fails on it even as root.
	require.NoError(t, os.Remove(data))
	require.NoError(t, os.Mkdir(data, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(data, "x"), []byte("x"), 0o600))
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	got, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard, true)
	require.NoError(t, err, "a failed removal does not fail the rebuild")
	assert.Empty(t, got.DataMount)
	assert.Zero(t, got.DataGiB)
	assert.True(t, got.CreatePending)
	row := storeRow(t, f, w.ID)
	assert.Empty(t, row.DataMount)
	assert.Zero(t, row.DataGiB)
	assert.True(t, row.CreatePending)
	assert.Contains(t, logs.String(), `msg="rebuild: remove data disk"`, logs.String())
	assert.Contains(t, logs.String(), "workspace="+w.ID, logs.String())
	assert.DirExists(t, data, "the stray directory is left")
}

func TestRebuildDropDataClearsDataCreatePending(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	require.NoError(t, f.st.SetDataCreatePending(ctx, w.ID, true))
	require.True(t, storeRow(t, f, w.ID).DataCreatePending)
	got, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard, true)
	require.NoError(t, err)
	row := storeRow(t, f, w.ID)
	assert.Empty(t, row.DataMount)
	assert.False(t, row.DataCreatePending, "no data disk, no on_data_create pending")
	assert.False(t, got.DataCreatePending)
}

func TestRebuildRefusesOversizedFrame(t *testing.T) {
	f := newFixture(t)
	w := f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t")}})
	before := storeRow(t, f, w.ID)
	dir := filepath.Join(f.data, "vms", w.ID)
	rootBefore, err := os.Stat(filepath.Join(dir, "rootfs.ext4"))
	require.NoError(t, err)
	_, err = f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Secrets: frameSecrets(600)}, contextTar(t), io.Discard, false)
	require.ErrorIs(t, err, ErrInvalid)
	assert.EqualError(t, err, frameError)
	assert.Equal(t, before, storeRow(t, f, w.ID), "the row is unchanged")
	assert.Equal(t, []store.Secret{{Name: "TOKEN", Value: []byte("t")}}, secretRows(t, f, w.ID))
	rootAfter, err := os.Stat(filepath.Join(dir, "rootfs.ext4"))
	require.NoError(t, err)
	assert.True(t, os.SameFile(rootBefore, rootAfter), "the root disk is kept")
	assert.NoDirExists(t, filepath.Join(dir, "build"))
}

// setAgentProtocol writes p as the agent protocol of the workspace with id
// through the SpecUpdate of its own row.
func setAgentProtocol(t *testing.T, f *fixture, id string, p int) {
	t.Helper()
	row := storeRow(t, f, id)
	row.AgentProtocol = p
	require.NoError(t, f.st.UpdateSpec(ctx, id, SpecUpdateOf(row)))
	require.Equal(t, p, storeRow(t, f, id).AgentProtocol)
}

func TestRebuildStoresAgentProtocol(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	setAgentProtocol(t, f, w.ID, 7)
	got, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard, false)
	require.NoError(t, err)
	assert.Equal(t, wire.Protocol, storeRow(t, f, w.ID).AgentProtocol)
	assert.Equal(t, wire.Protocol, got.AgentProtocol)
}

func TestRebuildFailedBuildKeepsAgentProtocol(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	setAgentProtocol(t, f, w.ID, 7)
	f.r.fail("docker buildx build", errors.New("boom"))
	_, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard, false)
	assert.ErrorContains(t, err, "boom")
	assert.Equal(t, 7, storeRow(t, f, w.ID).AgentProtocol)
}

func TestResizeKeepsAgentProtocol(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	setAgentProtocol(t, f, w.ID, 7)
	_, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: res(2, 4096, 10), Data: &api.DataSpec{SizeGiB: api.Int(20)}})
	require.NoError(t, err)
	assert.Equal(t, 7, storeRow(t, f, w.ID).AgentProtocol)
}

func TestResizeFailedGrowKeepsAgentProtocol(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	setAgentProtocol(t, f, w.ID, 7)
	data := filepath.Join(f.data, "vms", w.ID, "data.ext4")
	f.r.fail("e2fsck -f -p "+data, exitErr(t, 4))
	_, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: res(2, 2048, 12), Data: &api.DataSpec{SizeGiB: api.Int(30)}})
	assert.EqualError(t, err, "exit status 4")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, 20, row.DataGiB, "the failed grow wrote the old size back")
	assert.Equal(t, 7, row.AgentProtocol)
}

// rebuildData rebuilds owner's workspace name with a data disk at /home of
// gib GiB.
func (f *fixture) rebuildData(t *testing.T, owner int, name string, gib int) (api.Workspace, error) {
	t.Helper()
	return f.m.Rebuild(ctx, owner, name, api.CreateSpec{Name: name, Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(gib)}}, contextTar(t), io.Discard, false)
}

func TestRebuildGainingDataSetsDataCreatePending(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	require.False(t, storeRow(t, f, w.ID).DataCreatePending)
	got, err := f.rebuildData(t, 1000, "demo", 10)
	require.NoError(t, err)
	assert.True(t, got.DataCreatePending)
	assert.True(t, storeRow(t, f, w.ID).DataCreatePending, "the new data disk runs on_data_create")
}

func TestRebuildReseedSetsDataCreatePending(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 10)
	require.NoError(t, f.st.SetDataCreatePending(ctx, w.ID, false))
	require.NoError(t, os.Remove(filepath.Join(f.data, "vms", w.ID, "data.ext4")))
	_, err := f.rebuildData(t, 1000, "demo", 10)
	require.NoError(t, err)
	assert.True(t, storeRow(t, f, w.ID).DataCreatePending, "a data disk made again runs on_data_create again")
}

func TestRebuildKeepingDataLeavesTheFlag(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(strconv.FormatBool(pending), func(t *testing.T) {
			f := newFixture(t)
			w := f.createWithData(t, 1000, "demo", "/home", 10)
			require.NoError(t, f.st.SetDataCreatePending(ctx, w.ID, pending))
			got, err := f.rebuildData(t, 1000, "demo", 10)
			require.NoError(t, err)
			assert.Equal(t, pending, got.DataCreatePending)
			row := storeRow(t, f, w.ID)
			assert.Equal(t, pending, row.DataCreatePending, "the kept data disk keeps its flag")
			assert.True(t, row.CreatePending, "the new root disk runs on_create")
		})
	}
}

// TestRebuildFailureLeavesDataCreatePending pins that a failed build seeds
// nothing: a workspace without a data disk gains no flag, and one whose
// flag is set keeps it with its disk.
func TestRebuildFailureLeavesDataCreatePending(t *testing.T) {
	t.Run("no disk", func(t *testing.T) {
		f := newFixture(t)
		w := f.create(t, 1000, "demo")
		f.r.fail("docker buildx build", errors.New("boom"))
		_, err := f.rebuildData(t, 1000, "demo", 10)
		require.ErrorContains(t, err, "boom")
		row := storeRow(t, f, w.ID)
		assert.False(t, row.DataCreatePending, "a failed build seeds nothing")
		assert.Empty(t, row.DataMount)
	})
	t.Run("pending disk", func(t *testing.T) {
		f := newFixture(t)
		w := f.createWithData(t, 1000, "demo", "/home", 10)
		require.True(t, storeRow(t, f, w.ID).DataCreatePending)
		f.r.fail("docker buildx build", errors.New("boom"))
		_, err := f.rebuildData(t, 1000, "demo", 10)
		require.ErrorContains(t, err, "boom")
		row := storeRow(t, f, w.ID)
		assert.True(t, row.DataCreatePending, "the pending hook stays pending")
		assert.Equal(t, "/home", row.DataMount)
	})
}

func TestRebuildReplacesImageEnv(t *testing.T) {
	f := newFixture(t)
	w := f.createWithEnv(t, 1000, "demo", envConfig, map[string]string{"A": "1"}, "~/app")
	f.r.output("docker image inspect", `{"User":"","Env":["PATH=/usr/bin"],"WorkingDir":"/work"}`)
	env := map[string]string{"B": "2"}
	got, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Env: env, Workdir: "/x"}, contextTar(t), io.Discard, false)
	require.NoError(t, err)
	row := storeRow(t, f, w.ID)
	assert.Equal(t, []string{"PATH=/usr/bin"}, row.ImageEnv, "the new image's ENV")
	assert.Equal(t, "/work", row.ImageWorkdir)
	assert.Equal(t, env, row.Env)
	assert.Equal(t, "/x", row.Workdir)
	assert.Equal(t, [4]any{[]string{"PATH=/usr/bin"}, "/work", env, "/x"}, [4]any{got.ImageEnv, got.ImageWorkdir, got.Env, got.Workdir})

	// A build that fails after the inspect keeps the image values and the
	// spec's alike.
	f.r.output("docker image inspect", envConfig)
	f.r.fail("mkfs.ext4", errors.New("mkfs boom"))
	_, err = f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Env: map[string]string{"C": "3"}}, contextTar(t), io.Discard, false)
	require.ErrorContains(t, err, "mkfs boom")
	assert.Equal(t, row, storeRow(t, f, w.ID), "the row is unchanged")
}

func TestPlanUpdateCarriesEnvironment(t *testing.T) {
	w := store.Workspace{Name: "demo", VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10,
		ImageEnv: []string{"PATH=/opt/bin"}, ImageWorkdir: "/srv", Env: map[string]string{"A": "1"}, Workdir: "~/old"}
	sp := specWith(t, "demo", 2, 2048, 10, "", 0)
	sp.Env, sp.Workdir = map[string]string{"B": "2"}, "~/app"
	u, _, _, err := PlanUpdate(w, sp, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"PATH=/opt/bin"}, u.ImageEnv, "the row's image values")
	assert.Equal(t, "/srv", u.ImageWorkdir)
	assert.Equal(t, map[string]string{"B": "2"}, u.Env, "the spec's env and workdir")
	assert.Equal(t, "~/app", u.Workdir)

	w.DefaultUser = "dev"
	assert.Equal(t, store.SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10, DefaultUser: "dev",
		ImageEnv: []string{"PATH=/opt/bin"}, ImageWorkdir: "/srv", Env: map[string]string{"A": "1"}, Workdir: "~/old", AgentProtocol: new(int)},
		SpecUpdateOf(w), "the row's own four")
}
