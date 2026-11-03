package manager_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/kenaucly/hvm/api"
	. "github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/storage"
	"github.com/kenaucly/hvm/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResizeGrowsBothDisks(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	dir := filepath.Join(f.data, "vms", w.ID)
	root, data := filepath.Join(dir, "rootfs.ext4"), filepath.Join(dir, "data.ext4")
	n := len(f.r.calls())
	got, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: res(4, 4096, 12), Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(30)}})
	require.NoError(t, err)
	assert.Equal(t, [4]int{4, 4096, 12, 30}, [4]int{got.VCPUs, got.MemoryMiB, got.DiskGiB, got.DataGiB})
	assert.Equal(t, "stopped", got.State)
	calls := f.r.calls()[n:]
	assert.Equal(t, []string{
		"truncate -s " + size(12) + " " + root, "e2fsck -f -p " + root, "resize2fs " + root,
		"truncate -s " + size(30) + " " + data, "e2fsck -f -p " + data, "resize2fs " + data,
	}, calls)
	assert.NotContains(t, strings.Join(calls, "\n"), "docker")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, [4]int{4, 4096, 12, 30}, [4]int{row.VCPUs, row.MemoryMiB, row.DiskGiB, row.DataGiB})
	assert.Equal(t, "/home", row.DataMount)
}

func TestResizeAppliesResourcesAndDNSWithoutGrowing(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	before := storeRow(t, f, w.ID)
	n := len(f.r.calls())
	got, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: api.Resources{VCPUs: api.Int(4)}, Network: api.Network{DNS: []string{"8.8.8.8"}}, Data: &api.DataSpec{Mount: "/work", SizeGiB: api.Int(20)}})
	require.NoError(t, err)
	assert.Equal(t, 4, got.VCPUs)
	assert.Equal(t, []string{"8.8.8.8"}, got.DNS)
	assert.Len(t, f.r.calls(), n, "no disk grew")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, [2]any{4, "/work"}, [2]any{row.VCPUs, row.DataMount})
	assert.Equal(t, []string{"8.8.8.8"}, row.DNS)
	assert.Equal(t, before.DefaultUser, row.DefaultUser)
}

func TestResizeNoChangeIsNoop(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	before := storeRow(t, f, w.ID)
	want, err := f.m.Get(ctx, 1000, "demo")
	require.NoError(t, err)
	n := len(f.r.calls())
	got, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(20)}})
	require.NoError(t, err)
	assert.Equal(t, want, got)
	assert.Len(t, f.r.calls(), n, "nothing ran")
	assert.Equal(t, before, storeRow(t, f, w.ID), "the row was not written")
}

func TestResizeRefusesShrinkRunningAndDroppedDisk(t *testing.T) {
	f := newFixture(t)
	f.createWithData(t, 1000, "demo", "/home", 20)
	n := len(f.r.calls())
	for _, c := range []struct {
		cs  api.CreateSpec
		msg string
	}{
		{api.CreateSpec{Name: "demo", Resources: res(2, 2048, 8), Data: &api.DataSpec{SizeGiB: api.Int(20)}}, "root disk is 10 GiB; 8 GiB would shrink it"},
		{api.CreateSpec{Name: "demo", Data: &api.DataSpec{SizeGiB: api.Int(10)}}, "data disk is 20 GiB; 10 GiB would shrink it"},
		{api.CreateSpec{Name: "demo"}, "hvm.yaml has no data disk but the workspace has one; run hvm rebuild --drop-data to lose /home, or hvm apply --dry-run to see the plan"},
	} {
		_, err := f.m.Resize(ctx, 1000, "demo", c.cs)
		assert.ErrorIs(t, err, ErrInvalid)
		assert.ErrorContains(t, err, c.msg)
	}
	assert.Len(t, f.r.calls(), n, "nothing ran")

	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	n = len(f.r.calls())
	_, err = f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: res(4, 4096, 12), Data: &api.DataSpec{SizeGiB: api.Int(30)}})
	assert.ErrorIs(t, err, ErrState)
	assert.EqualError(t, err, "wrong workspace state: workspace is running")
	assert.Len(t, f.r.calls(), n, "nothing ran")
}

func TestResizeFsckFailureKeepsRow(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	n := len(f.r.calls())
	f.r.fail("e2fsck", exitErr(t, 4))
	_, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: res(2, 2048, 12), Data: &api.DataSpec{SizeGiB: api.Int(20)}})
	assert.EqualError(t, err, "exit status 4")
	assert.Equal(t, 10, storeRow(t, f, w.ID).DiskGiB)
	assert.Equal(t, -1, indexOf(f.r.calls()[n:], "resize2fs"))
}

func TestResizeDataFailureKeepsGrownRoot(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	data := filepath.Join(f.data, "vms", w.ID, "data.ext4")
	cs := api.CreateSpec{Name: "demo", Resources: res(4, 4096, 12), Data: &api.DataSpec{SizeGiB: api.Int(30)}}
	f.r.fail("e2fsck -f -p "+data, exitErr(t, 4))
	_, err := f.m.Resize(ctx, 1000, "demo", cs)
	assert.EqualError(t, err, "exit status 4", "run.Exec, not Grow, names the command")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, [4]int{2, 2048, 12, 20}, [4]int{row.VCPUs, row.MemoryMiB, row.DiskGiB, row.DataGiB},
		"the row records the grown root disk; everything else is as before")
	info, err := os.Stat(data)
	require.NoError(t, err)
	assert.Equal(t, int64(30)<<30, info.Size(), "the data disk was truncated before its check failed")

	f.r.fail("e2fsck -f -p "+data, nil) // the data disk's check passes now
	n := len(f.r.calls())
	got, err := f.m.Resize(ctx, 1000, "demo", cs)
	require.NoError(t, err)
	assert.Equal(t, [4]int{4, 4096, 12, 30}, [4]int{got.VCPUs, got.MemoryMiB, got.DiskGiB, got.DataGiB})
	assert.Equal(t, []string{"e2fsck -f -p " + data, "resize2fs " + data}, f.r.calls()[n:],
		"the root filesystem is at size; the data disk's half-done grow completes")
}

func TestResizeCompletesGrowCutOffAfterTruncate(t *testing.T) {
	// hvmd stopped after the reserving UpdateSpec and the truncate, before
	// resize2fs: row and file say 30 GiB, the filesystem still 20.
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	data := filepath.Join(f.data, "vms", w.ID, "data.ext4")
	require.NoError(t, os.Truncate(data, 30<<30))
	row := storeRow(t, f, w.ID)
	require.NoError(t, f.st.UpdateSpec(ctx, w.ID, store.SpecUpdate{VCPUs: row.VCPUs, MemoryMiB: row.MemoryMiB, DiskGiB: row.DiskGiB, DNS: row.DNS, DataMount: row.DataMount, DataGiB: 30, DefaultUser: row.DefaultUser}))
	n := len(f.r.calls())
	_, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Data: &api.DataSpec{SizeGiB: api.Int(30)}})
	require.NoError(t, err)
	assert.Equal(t, []string{"e2fsck -f -p " + data, "resize2fs " + data}, f.r.calls()[n:], "not a no-op: the grow completes")
	got, err := storage.FSSize(data)
	require.NoError(t, err)
	assert.Equal(t, int64(30)<<30, got)
}

func TestResizeGrowsOutsideCreateMu(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	var free []bool
	var reserved [][2]int
	f.r.onRun = func(_ context.Context, call string) {
		if strings.HasPrefix(call, "e2fsck") {
			free = append(free, CreateMuFree(f.m))
			row := storeRow(t, f, w.ID)
			reserved = append(reserved, [2]int{row.DiskGiB, row.DataGiB})
		}
	}
	_, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: res(2, 2048, 12), Data: &api.DataSpec{SizeGiB: api.Int(30)}})
	require.NoError(t, err)
	assert.Equal(t, []bool{true, true}, free, "a create need not wait for either grow")
	assert.Equal(t, [][2]int{{12, 30}, {12, 30}}, reserved, "the row reserves the new sizes before the grows")
}

func TestResizeAddsDataDiskIsRefused(t *testing.T) {
	f := newFixture(t)
	f.create(t, 1000, "demo")
	n := len(f.r.calls())
	_, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(10)}})
	assert.ErrorIs(t, err, ErrInvalid)
	assert.EqualError(t, err, "invalid request: hvm.yaml adds a data disk; run hvm rebuild")
	assert.Len(t, f.r.calls(), n, "nothing ran")
}

func TestResizeQuotaExcludesOwnSizes(t *testing.T) {
	f := newFixture(t)
	f.m = New(f.cfgWith(func(c *Config) { c.Quota = Quota{DiskGiB: 30} }), f.st)
	f.createWithData(t, 1000, "demo", "/home", 20)
	n := len(f.r.calls())
	_, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Data: &api.DataSpec{SizeGiB: api.Int(25)}})
	require.ErrorIs(t, err, ErrQuota)
	assert.EqualError(t, err, "quota exceeded: disk_gib: 0 in use, 35 requested, limit 30")
	assert.Len(t, f.r.calls(), n, "nothing was grown")
}

func TestResizeGrowOutlivesCancelledRequest(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var ctxErrs []error
	f.r.onRun = func(c context.Context, call string) {
		if strings.HasPrefix(call, "truncate") {
			cancel() // the client goes away as the first grow starts
		}
		ctxErrs = append(ctxErrs, c.Err())
	}
	_, err := f.m.Resize(reqCtx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: res(2, 2048, 12), Data: &api.DataSpec{SizeGiB: api.Int(30)}})
	require.NoError(t, err)
	assert.Equal(t, make([]error, 6), ctxErrs, "both grows run to the end")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, [2]int{12, 30}, [2]int{row.DiskGiB, row.DataGiB})
}

// size is gib GiB in bytes, as storage.Grow passes it to truncate.
func size(gib int64) string { return strconv.FormatInt(gib<<30, 10) }

// exitErr returns the *exec.ExitError of a real process that exits with code.
func exitErr(t *testing.T, code int) error {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("needs sh")
	}
	err := exec.Command("sh", "-c", "exit "+strconv.Itoa(code)).Run()
	var ee *exec.ExitError
	require.True(t, errors.As(err, &ee), "sh -c exit %d: %v", code, err)
	return ee
}

func TestResizeKeepsSecrets(t *testing.T) {
	f := newFixture(t)
	w := f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}})
	got, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: api.Resources{VCPUs: api.Int(4)}, Secrets: []api.Secret{{Name: "OTHER", Value: []byte("o")}}})
	require.NoError(t, err)
	assert.Equal(t, 4, got.VCPUs)
	assert.Equal(t, []api.SecretInfo{{Name: "TOKEN", Export: true}}, got.Secrets)
	rows, err := f.st.Secrets(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, []store.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}, rows)
}

func TestResizeRefusesStuckUnit(t *testing.T) {
	f := newFixture(t)
	w := f.stuck(t, 1000, "demo")
	f.r.show = []string{showActive}
	n := len(f.r.calls())
	_, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: res(2, 2048, 12)})
	require.ErrorIs(t, err, ErrStuck)
	assert.True(t, strings.HasPrefix(err.Error(), "resize: "), err)
	assert.NotContains(t, strings.Join(f.r.calls()[n:], "\n"), "truncate")
	assert.Equal(t, "still active after kill", storeRow(t, f, w.ID).LastError)
}

func TestResizeReleasesStuckUnitOnceGone(t *testing.T) {
	f := newFixture(t)
	w := f.stuck(t, 1000, "demo")
	f.r.show = []string{showKilled}
	root := filepath.Join(f.data, "vms", w.ID, "rootfs.ext4")
	got, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: res(2, 2048, 12)})
	require.NoError(t, err)
	assert.Equal(t, 12, got.DiskGiB)
	assert.Empty(t, got.LastError)
	assert.Contains(t, f.r.calls(), "truncate -s "+size(12)+" "+root)
	row := storeRow(t, f, w.ID)
	assert.Equal(t, 12, row.DiskGiB)
	assert.Empty(t, row.LastError)
}

func TestResizeMissingDataDisk(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 10)
	require.NoError(t, os.Remove(filepath.Join(f.data, "vms", w.ID, "data.ext4")))
	n := len(f.r.calls())
	_, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: res(2, 2048, 12), Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(10)}})
	require.ErrorIs(t, err, ErrState)
	assert.EqualError(t, err, "wrong workspace state: data disk is missing; run hvm rebuild")
	assert.NotContains(t, strings.Join(f.r.calls()[n:], "\n"), "truncate")
	assert.Equal(t, 10, storeRow(t, f, w.ID).DiskGiB)
}

func TestResizeNameMismatchAndBusy(t *testing.T) {
	f := newFixture(t)
	f.create(t, 1000, "demo")
	n := len(f.r.calls())
	_, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "other"})
	require.ErrorIs(t, err, ErrInvalid)
	assert.ErrorContains(t, err, "spec name other does not match workspace demo")
	unlock, err := Lock(f.m, 1000, "demo")
	require.NoError(t, err)
	defer unlock()
	_, err = f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: res(4, 4096, 12)})
	assert.ErrorIs(t, err, ErrBusy)
	assert.Len(t, f.r.calls(), n, "nothing ran")
}

func TestResizeFileAheadOfRowNamesRemedy(t *testing.T) {
	// A failed data grow writes the old size back but leaves the file
	// truncated to the new one.
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	dir := filepath.Join(f.data, "vms", w.ID)
	require.NoError(t, os.Truncate(filepath.Join(dir, "data.ext4"), 30<<30))
	n := len(f.r.calls())
	_, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: api.Resources{VCPUs: api.Int(4)}, Data: &api.DataSpec{SizeGiB: api.Int(20)}})
	require.ErrorIs(t, err, ErrInvalid)
	assert.EqualError(t, err, "invalid request: data.ext4 is 30 GiB on disk; refusing to shrink it to 20 GiB; set size_gib to at least 30")
	assert.Len(t, f.r.calls(), n, "nothing ran")
	assert.Equal(t, 2, storeRow(t, f, w.ID).VCPUs, "nothing was applied")

	require.NoError(t, os.Truncate(filepath.Join(dir, "rootfs.ext4"), 15<<30))
	_, err = f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Data: &api.DataSpec{SizeGiB: api.Int(30)}})
	assert.EqualError(t, err, "invalid request: rootfs.ext4 is 15 GiB on disk; refusing to shrink it to 10 GiB; set disk_gib to at least 15")
}

func TestResizeRefusesSuspended(t *testing.T) {
	f := newFixture(t)
	w := f.suspended(t, 1000, "demo")
	root := filepath.Join(f.data, "vms", w.ID, "rootfs.ext4")
	before, err := os.Stat(root)
	require.NoError(t, err)
	n := len(f.r.calls())
	_, err = f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: res(4, 4096, 12)})
	assert.ErrorIs(t, err, ErrState)
	assert.EqualError(t, err, "wrong workspace state: workspace is suspended; run hvm stop first")
	assert.Empty(t, f.r.calls()[n:], "nothing ran")
	after, err := os.Stat(root)
	require.NoError(t, err)
	assert.Equal(t, before.Size(), after.Size(), "no truncate")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateSuspended, row.State)
	assert.Equal(t, [3]int{w.VCPUs, w.MemoryMiB, w.DiskGiB}, [3]int{row.VCPUs, row.MemoryMiB, row.DiskGiB})
}

func TestResizeStoresHooks(t *testing.T) {
	f := newFixture(t)
	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Hooks: api.Hooks{OnStart: []string{"old"}}}, contextTar(t), io.Discard)
	require.NoError(t, err)
	require.NoError(t, f.st.SetCreatePending(ctx, w.ID, false))
	hooks := api.Hooks{OnStart: []string{"new"}, OnSecrets: []string{"reload"}}
	got, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Hooks: hooks})
	require.NoError(t, err)
	assert.Equal(t, hooks, got.Hooks, "new hooks alone are a change")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, hooks, row.Hooks)
	assert.False(t, row.CreatePending, "a resize keeps the root disk and its pending state")

	// The same hooks, empty lists for absent ones, change nothing.
	before := storeRow(t, f, w.ID)
	_, err = f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Hooks: api.Hooks{OnCreate: []string{}, OnStart: []string{"new"}, OnSecrets: []string{"reload"}}})
	require.NoError(t, err)
	assert.Equal(t, before, storeRow(t, f, w.ID), "the row was not written")
}

func TestResizeTimeoutIsAHooksChange(t *testing.T) {
	f := newFixture(t)
	hooks := api.Hooks{OnStart: []string{"serve"}}
	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Hooks: hooks}, contextTar(t), io.Discard)
	require.NoError(t, err)
	row := storeRow(t, f, w.ID)
	hooks.Timeout = "10m"
	cs := api.CreateSpec{Name: "demo", Hooks: hooks}
	plan, err := f.m.Plan(ctx, 1000, "demo", api.PlanRequest{Spec: cs, ContextDigest: row.ContextDigest,
		BuildSecretsDigest: row.BuildSecretsDigest, NoStart: true})
	require.NoError(t, err)
	assert.Equal(t, []api.PlanStep{{Op: "resize", Reason: "hooks"}}, plan.Steps)

	got, err := f.m.Resize(ctx, 1000, "demo", cs)
	require.NoError(t, err)
	assert.Equal(t, hooks, got.Hooks, "a new timeout alone is a change")
	assert.Equal(t, hooks, storeRow(t, f, w.ID).Hooks)
}

func TestResizeAppliesHookEnv(t *testing.T) {
	f := newFixture(t)
	hooks := api.Hooks{Env: map[string]string{"A": "1"}, Workdir: "~/app", OnStart: []string{"serve"}}
	w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Hooks: hooks}, contextTar(t), io.Discard)
	require.NoError(t, err)
	row := storeRow(t, f, w.ID)
	plan := func(hooks api.Hooks) []api.PlanStep {
		t.Helper()
		p, err := f.m.Plan(ctx, 1000, "demo", api.PlanRequest{Spec: api.CreateSpec{Name: "demo", Hooks: hooks},
			ContextDigest: row.ContextDigest, BuildSecretsDigest: row.BuildSecretsDigest, NoStart: true})
		require.NoError(t, err)
		return p.Steps
	}
	assert.Empty(t, plan(api.Hooks{Env: map[string]string{"A": "1"}, Workdir: "~/app", OnStart: []string{"serve"}}),
		"equal hooks plan nothing")
	assert.Equal(t, []api.PlanStep{{Op: "resize", Reason: "hooks"}},
		plan(api.Hooks{Env: map[string]string{"A": "1"}, Workdir: "/work", OnStart: []string{"serve"}}),
		"a new hooks.workdir alone is a change")

	hooks.Env = map[string]string{"A": "2", "B": "3"}
	assert.Equal(t, []api.PlanStep{{Op: "resize", Reason: "hooks"}}, plan(hooks), "a new hooks.env alone is a change")
	got, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Hooks: hooks})
	require.NoError(t, err)
	assert.Equal(t, hooks, got.Hooks)
	assert.Equal(t, map[string]string{"A": "2", "B": "3"}, storeRow(t, f, w.ID).Hooks.Env)
}

func TestResizeAppliesEnvAndWorkdir(t *testing.T) {
	f := newFixture(t)
	w := f.createWithEnv(t, 1000, "demo", envConfig, map[string]string{"A": "1"}, "~/app")
	n := len(f.r.calls())
	env := map[string]string{"A": "1", "B": "$A:2"}
	got, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Env: env, Workdir: "~/app"})
	require.NoError(t, err)
	assert.Equal(t, env, got.Env, "a new env alone is a change")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, env, row.Env)
	assert.Equal(t, "~/app", row.Workdir)
	assert.Equal(t, envImage, row.ImageEnv, "a resize keeps the image's values")
	assert.Equal(t, "/srv", row.ImageWorkdir)
	assert.Len(t, f.r.calls(), n, "no disk grew and nothing was built")

	got, err = f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Env: env, Workdir: "/work"})
	require.NoError(t, err)
	assert.Equal(t, "/work", got.Workdir, "a new workdir alone is a change")
	row = storeRow(t, f, w.ID)
	assert.Equal(t, "/work", row.Workdir)
	assert.Equal(t, env, row.Env)

	// Equal values, the map in another order, change nothing.
	before := storeRow(t, f, w.ID)
	_, err = f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Env: map[string]string{"B": "$A:2", "A": "1"}, Workdir: "/work"})
	require.NoError(t, err)
	assert.Equal(t, before, storeRow(t, f, w.ID), "the row was not written")

	// Dropping both is a change too.
	_, err = f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo"})
	require.NoError(t, err)
	row = storeRow(t, f, w.ID)
	assert.Nil(t, row.Env)
	assert.Empty(t, row.Workdir)
	assert.Equal(t, envImage, row.ImageEnv)
}

func TestResizeKeepsEnvironment(t *testing.T) {
	f := newFixture(t)
	env := map[string]string{"A": "1"}
	w := f.createWithEnv(t, 1000, "demo", envConfig, env, "~/app")
	_, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: api.Resources{VCPUs: api.Int(4)}, Env: env, Workdir: "~/app"})
	require.NoError(t, err)
	row := storeRow(t, f, w.ID)
	assert.Equal(t, 4, row.VCPUs)
	assert.Equal(t, [4]any{envImage, "/srv", env, "~/app"}, [4]any{row.ImageEnv, row.ImageWorkdir, row.Env, row.Workdir})

	// A failed grow writes back the row as it was, all four included.
	root := filepath.Join(f.data, "vms", w.ID, "rootfs.ext4")
	f.r.fail("e2fsck -f -p "+root, exitErr(t, 4))
	_, err = f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: res(4, 2048, 12), Env: map[string]string{"B": "2"}, Workdir: "/x"})
	assert.EqualError(t, err, "exit status 4")
	row = storeRow(t, f, w.ID)
	assert.Equal(t, 10, row.DiskGiB, "the failed grow wrote the old size back")
	assert.Equal(t, [4]any{envImage, "/srv", env, "~/app"}, [4]any{row.ImageEnv, row.ImageWorkdir, row.Env, row.Workdir})
}

func TestResizeRefusesOversizedFrame(t *testing.T) {
	f := newFixture(t)
	w := f.createWithSecrets(t, 1000, "demo", frameSecrets(480))
	before := storeRow(t, f, w.ID)
	env := map[string]string{}
	for i := range 64 {
		env[fmt.Sprintf("E%02d", i)] = strings.Repeat("v", 4096)
	}
	n := len(f.r.calls())
	_, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Env: env})
	require.ErrorIs(t, err, ErrInvalid)
	assert.EqualError(t, err, frameError)
	assert.Equal(t, before, storeRow(t, f, w.ID), "the row is unchanged")
	assert.Empty(t, f.r.calls()[n:], "no disk was touched")
}
