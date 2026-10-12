package manager_test

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kenaucly/hvm/api"
	. "github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// running creates owner's workspace name and starts it with its unit
// reported active, returning the running row.
func (f *fixture) running(t *testing.T, owner int, name string) api.Workspace {
	t.Helper()
	f.create(t, owner, name)
	f.r.show = []string{showActive}
	w, err := f.m.Start(ctx, owner, name)
	require.NoError(t, err)
	require.Equal(t, "running", w.State)
	return w
}

func TestStopWithinGrace(t *testing.T) {
	f := newFixture(t)
	w := f.running(t, 1000, "demo")
	f.r.show = []string{showActive, showActive, showExited0}
	got, err := f.m.Stop(ctx, 1000, "demo", 5*time.Second)
	require.NoError(t, err)
	assert.Equal(t, "stopped", got.State)
	assert.Empty(t, got.LastError)
	assert.Equal(t, "PUT /actions", f.rec.Last().Line())
	assert.Contains(t, f.rec.Last().Body, "SendCtrlAltDel")
	calls := strings.Join(f.r.calls(), "\n")
	assert.NotContains(t, calls, "systemctl kill")
	assert.Contains(t, calls, "ip link del hvm0")
	assert.Contains(t, calls, "systemctl reset-failed hvm-vm-"+w.ID+".service")
	assert.NoDirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
	assert.FileExists(t, filepath.Join(f.data, "vms", w.ID, "firecracker.log"))
}

func TestStopKillsAfterGrace(t *testing.T) {
	f := newFixture(t)
	w := f.running(t, 1000, "demo")
	f.r.show = []string{showActive}
	f.r.afterKill = showKilled
	got, err := f.m.Stop(ctx, 1000, "demo", 300*time.Millisecond)
	require.NoError(t, err)
	assert.Equal(t, "stopped", got.State)
	assert.Equal(t, "signal, exit status 9", got.LastError)
	assert.Contains(t, f.r.calls(), "systemctl kill --signal=KILL hvm-vm-"+w.ID+".service")
}

func TestStopStoppedIsNoop(t *testing.T) {
	f := newFixture(t)
	f.create(t, 1000, "demo")
	n := len(f.r.calls())
	got, err := f.m.Stop(ctx, 1000, "demo", time.Second)
	require.NoError(t, err)
	assert.Equal(t, "stopped", got.State)
	assert.Len(t, f.r.calls(), n)
}

func TestStopStartingIsErrState(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	require.NoError(t, f.st.SetState(ctx, w.ID, store.StateStarting, ""))
	_, err := f.m.Stop(ctx, 1000, "demo", time.Second)
	assert.ErrorIs(t, err, ErrState)
}

func TestRemoveForceStopsFirst(t *testing.T) {
	f := newFixture(t)
	w := f.running(t, 1000, "demo")
	f.r.show = []string{showExited0}
	require.NoError(t, f.m.Remove(ctx, 1000, "demo", true))
	_, err := f.st.GetByID(ctx, w.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.NoDirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
	assert.NoDirExists(t, filepath.Join(f.data, "vms", w.ID))
}
