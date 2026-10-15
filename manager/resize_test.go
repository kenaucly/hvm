package manager_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/kenaucly/hvm/api"
	. "github.com/kenaucly/hvm/manager"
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
		{api.CreateSpec{Name: "demo"}, "hvm.yaml has no data disk but the workspace has one; remove the workspace instead"},
	} {
		_, err := f.m.Resize(ctx, 1000, "demo", c.cs)
		assert.ErrorIs(t, err, ErrInvalid)
		assert.ErrorContains(t, err, c.msg)
	}
	assert.Len(t, f.r.calls(), n, "nothing ran")

	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo")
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

func TestResizeRootGrownThenDataFails(t *testing.T) {
	f := newFixture(t)
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	dir := filepath.Join(f.data, "vms", w.ID)
	root, data := filepath.Join(dir, "rootfs.ext4"), filepath.Join(dir, "data.ext4")
	before := storeRow(t, f, w.ID)
	cs := api.CreateSpec{Name: "demo", Resources: res(2, 2048, 12), Data: &api.DataSpec{SizeGiB: api.Int(30)}}
	f.r.fail("e2fsck -f -p "+data, exitErr(t, 4))
	_, err := f.m.Resize(ctx, 1000, "demo", cs)
	assert.EqualError(t, err, "exit status 4", "run.Exec, not Grow, names the command")
	assert.Equal(t, before, storeRow(t, f, w.ID), "the row is unchanged")
	info, err := os.Stat(root)
	require.NoError(t, err)
	assert.Equal(t, int64(12)<<30, info.Size(), "the root disk did grow")
	info, err = os.Stat(data)
	require.NoError(t, err)
	assert.Equal(t, int64(30)<<30, info.Size(), "the data disk was truncated before its check failed")

	f.r.fail("e2fsck -f -p "+data, nil) // the data disk's check passes now
	n := len(f.r.calls())
	got, err := f.m.Resize(ctx, 1000, "demo", cs)
	require.NoError(t, err)
	assert.Equal(t, [2]int{12, 30}, [2]int{got.DiskGiB, got.DataGiB})
	assert.Equal(t, []string{
		"e2fsck -f -p " + root, "resize2fs " + root,
		"e2fsck -f -p " + data, "resize2fs " + data,
	}, f.r.calls()[n:], "both files are already at size; the half-done grows complete")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, [2]int{12, 30}, [2]int{row.DiskGiB, row.DataGiB})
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
