package manager_test

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm"
	"github.com/kenaucly/hvm/vmm/fcapi/fcapitest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seed puts a row in state with a prepared jail (vmm.PrepareJail under
// f.chroot) and returns it.
func (f *fixture) seed(t *testing.T, name, state string) store.Workspace {
	t.Helper()
	w := f.create(t, 1000, name)
	_, err := vmm.PrepareJail(vmm.JailConfig{
		ID:             w.ID,
		JailerBin:      f.cfg.Jailer,
		FirecrackerBin: f.cfg.Firecracker,
		ChrootBase:     f.chroot,
		UID:            10000 + w.Index,
		GID:            10000 + w.Index,
		KernelPath:     f.cfg.Kernel,
		RootfsPath:     filepath.Join(f.data, "vms", w.ID, "rootfs.ext4"),
	})
	require.NoError(t, err)
	require.NoError(t, f.st.SetState(ctx, w.ID, state, ""))
	row, err := f.st.GetByID(ctx, w.ID)
	require.NoError(t, err)
	return row
}

const instanceRunning = `{"id":"x","state":"Running","vmm_version":"1.17.0"}`

func TestReconcileAdoptsRunningVM(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewRecorderBody(t, 200, instanceRunning))
	w := f.seed(t, "demo", store.StateRunning)
	f.r.show = []string{showActive}
	require.NoError(t, f.m.Reconcile(ctx))
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "running", row.State)
	assert.DirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
	calls := strings.Join(f.r.calls(), "\n")
	assert.NotContains(t, calls, "systemctl kill")
	assert.NotContains(t, calls, "ip link del")
	assert.Contains(t, calls, "nft add table ip hvm", "the policy is re-applied")
	assert.Contains(t, calls, `nft add element ip hvm owners { "hvm0" . 1000 }`)
	assert.Equal(t, "GET /", f.rec.Last().Line())
}

func TestReconcileAdoptsInterruptedStop(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewRecorderBody(t, 200, instanceRunning))
	w := f.seed(t, "demo", store.StateStopping)
	f.r.show = []string{showActive}
	require.NoError(t, f.m.Reconcile(ctx))
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "running", row.State)
	assert.Empty(t, row.LastError)
	assert.DirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
	calls := strings.Join(f.r.calls(), "\n")
	assert.NotContains(t, calls, "systemctl kill")
	assert.NotContains(t, calls, "ip link del")
	assert.Equal(t, "GET /", f.rec.Last().Line())
}

func TestReconcileKillsStartingEvenIfRunning(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewRecorderBody(t, 200, instanceRunning))
	w := f.seed(t, "demo", store.StateStarting)
	f.r.show = []string{showActive}
	f.r.afterKill = showKilled
	require.NoError(t, f.m.Reconcile(ctx))
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "stopped", row.State)
	assert.Equal(t, "interrupted before configure", row.LastError)
	assert.Contains(t, f.r.calls(), "systemctl kill --signal=KILL hvm-vm-"+w.ID+".service")
	assert.NoDirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
}

func TestReconcileKillsNotStartedInstance(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewRecorderBody(t, 200, `{"id":"x","state":"Not started","vmm_version":"1.17.0"}`))
	w := f.seed(t, "demo", store.StateRunning)
	f.r.show = []string{showActive}
	f.r.afterKill = showKilled
	require.NoError(t, f.m.Reconcile(ctx))
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "stopped", row.State)
	assert.Equal(t, "interrupted before configure", row.LastError)
	assert.Contains(t, f.r.calls(), "systemctl kill --signal=KILL hvm-vm-"+w.ID+".service")
}

func TestReconcileUnreachableSocket(t *testing.T) {
	f := newFixture(t)
	f.m = New(f.cfgWith(func(c *Config) {
		c.APISocket = func(*vmm.Jail) string { return filepath.Join(t.TempDir(), "none.sock") }
	}), f.st)
	w := f.seed(t, "demo", store.StateRunning)
	f.r.show = []string{showActive}
	f.r.afterKill = showKilled
	require.NoError(t, f.m.Reconcile(ctx)) // takes up to 2 s
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "stopped", row.State)
	assert.Equal(t, "api socket unreachable", row.LastError)
	assert.Contains(t, f.r.calls(), "systemctl kill --signal=KILL hvm-vm-"+w.ID+".service")
}

func TestReconcileHungSocket(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewRecorderFunc(t, func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // never answers
	}))
	w := f.seed(t, "demo", store.StateRunning)
	f.r.show = []string{showActive}
	f.r.afterKill = showKilled
	start := time.Now()
	require.NoError(t, f.m.Reconcile(ctx))
	assert.Less(t, time.Since(start), 4*time.Second)
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "stopped", row.State)
	assert.Equal(t, "api socket unreachable", row.LastError)
	assert.Contains(t, f.r.calls(), "systemctl kill --signal=KILL hvm-vm-"+w.ID+".service")
}

func TestReconcileInactiveUnit(t *testing.T) {
	f := newFixture(t)
	w := f.seed(t, "demo", store.StateRunning)
	f.r.show = []string{showFailed1}
	require.NoError(t, f.m.Reconcile(ctx))
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "stopped", row.State)
	assert.Equal(t, "exit-code, exit status 1", row.LastError)
	assert.NoDirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
	assert.Contains(t, f.r.calls(), "ip link del hvm0")
}

func TestReconcileUnknownUnit(t *testing.T) {
	f := newFixture(t)
	w := f.seed(t, "demo", store.StateRunning)
	f.r.show = []string{showExited0} // LoadState=not-found
	require.NoError(t, f.m.Reconcile(ctx))
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "stopped", row.State)
	assert.Equal(t, "unit not found after restart", row.LastError)
}

func TestReconcileSkipsStopped(t *testing.T) {
	f := newFixture(t)
	f.create(t, 1000, "demo")
	n := len(f.r.calls())
	require.NoError(t, f.m.Reconcile(ctx))
	assert.Len(t, f.r.calls(), n)
}

func TestReconcileRecordsUnitSurvivingKill(t *testing.T) {
	ShortenStopTimings(t, 300*time.Millisecond)
	f := newFixtureWithRecorder(t, fcapitest.NewRecorderBody(t, 200, instanceRunning))
	w := f.seed(t, "demo", store.StateStarting)
	f.r.show = []string{showActive}
	f.r.afterKill = showActive // SIGKILL does not take
	require.NoError(t, f.m.Reconcile(ctx))
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "stopped", row.State)
	assert.Equal(t, "still active after kill", row.LastError)
	assert.DirExists(t, filepath.Join(f.chroot, "firecracker", w.ID), "the jail stays under the live VM")
	calls := f.r.calls()
	assert.Contains(t, calls, "systemctl kill --signal=KILL hvm-vm-"+w.ID+".service")
	assert.NotContains(t, strings.Join(calls, "\n"), "ip link del")
	assert.Contains(t, calls, "systemctl reset-failed hvm-vm-"+w.ID+".service")
}
