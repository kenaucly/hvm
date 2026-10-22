package manager_test

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kenaucly/hvm/api"
	. "github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// running creates owner's workspace name and starts it with its unit
// reported active, returning the running row.
func (f *fixture) running(t *testing.T, owner int, name string) api.Workspace {
	t.Helper()
	f.create(t, owner, name)
	f.r.show = []string{showActive}
	w, err := f.m.Start(ctx, owner, name, io.Discard)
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

func TestStopRevokesOwnerBeforeTap(t *testing.T) {
	f := newFixture(t)
	f.running(t, 1000, "demo")
	f.r.show = []string{showExited0}
	_, err := f.m.Stop(ctx, 1000, "demo", time.Second)
	require.NoError(t, err)
	calls := f.r.calls()
	revoke := lastIndex(calls, `nft delete element ip hvm owners { "hvm0" . 1000 }`)
	del := lastIndex(calls, "ip link del hvm0")
	require.GreaterOrEqual(t, revoke, 0, "the owner's entry is revoked")
	assert.Greater(t, del, revoke, "before the tap goes")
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

// jailLog returns the path of w's firecracker.log inside its jail.
func (f *fixture) jailLog(w api.Workspace) string {
	return filepath.Join(f.chroot, "firecracker", w.ID, "root", "firecracker.log")
}

func TestStopDoesNotFollowLogSymlink(t *testing.T) {
	f := newFixture(t)
	w := f.running(t, 1000, "demo")
	secret := filepath.Join(t.TempDir(), "shadow")
	require.NoError(t, os.WriteFile(secret, []byte("root:SECRET\n"), 0o600))
	require.NoError(t, os.Remove(f.jailLog(w)))
	require.NoError(t, os.Symlink(secret, f.jailLog(w)))
	f.r.show = []string{showExited0}
	got, err := f.m.Stop(ctx, 1000, "demo", time.Second)
	require.NoError(t, err)
	assert.Equal(t, "stopped", got.State)
	kept, err := os.ReadFile(filepath.Join(f.data, "vms", w.ID, "firecracker.log"))
	if err == nil {
		assert.NotContains(t, string(kept), "SECRET")
	} else {
		assert.ErrorIs(t, err, os.ErrNotExist)
	}
	b, err := os.ReadFile(secret)
	require.NoError(t, err)
	assert.Equal(t, "root:SECRET\n", string(b), "the link's target is untouched")
	assert.NoDirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
}

func TestStopDoesNotBlockOnLogFIFO(t *testing.T) {
	f := newFixture(t)
	w := f.running(t, 1000, "demo")
	require.NoError(t, os.Remove(f.jailLog(w)))
	require.NoError(t, unix.Mkfifo(f.jailLog(w), 0o600))
	f.r.show = []string{showExited0}
	done := make(chan error, 1)
	go func() { _, err := f.m.Stop(ctx, 1000, "demo", time.Second); done <- err }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		// Unblock the reader so the test can end, then fail.
		if fifo, err := os.OpenFile(f.jailLog(w), os.O_WRONLY, 0); err == nil {
			fifo.Close()
		}
		<-done
		t.Fatal("Stop blocked opening the FIFO planted as firecracker.log")
	}
	row, err := f.st.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, "stopped", row.State)
	assert.NoFileExists(t, filepath.Join(f.data, "vms", w.ID, "firecracker.log"))
}

func TestStopRecordsUnitSurvivingKill(t *testing.T) {
	ShortenStopTimings(t, 300*time.Millisecond)
	f := newFixture(t)
	w := f.running(t, 1000, "demo")
	f.r.show = []string{showActive}
	f.r.afterKill = showActive // SIGKILL does not take
	_, err := f.m.Stop(ctx, 1000, "demo", 200*time.Millisecond)
	require.ErrorIs(t, err, ErrStuck)
	row, err := f.st.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, "stopped", row.State)
	assert.Equal(t, "still active after kill", row.LastError)
	assert.DirExists(t, filepath.Join(f.chroot, "firecracker", w.ID), "the jail stays under the live VM")
	calls := f.r.calls()
	kill := slices.Index(calls, "systemctl kill --signal=KILL hvm-vm-"+w.ID+".service")
	require.GreaterOrEqual(t, kill, 0)
	assert.NotContains(t, strings.Join(calls[kill:], "\n"), "ip link del", "the tap stays")
	assert.Contains(t, calls[kill:], "systemctl reset-failed hvm-vm-"+w.ID+".service")
}

func TestStopRecordsUnreadableStatusAfterKill(t *testing.T) {
	ShortenStopTimings(t, 300*time.Millisecond)
	f := newFixture(t)
	w := f.running(t, 1000, "demo")
	f.r.show = []string{showActive}
	f.r.fail("systemctl show", errors.New("Failed to connect to bus"))
	_, err := f.m.Stop(ctx, 1000, "demo", 200*time.Millisecond)
	require.ErrorIs(t, err, ErrStuck)
	assert.ErrorContains(t, err, "Failed to connect to bus")
	row, err := f.st.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, "stopped", row.State)
	assert.Equal(t, "still active after kill", row.LastError)
	assert.DirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
}

func TestRemoveForceKeepsUnitSurvivingKill(t *testing.T) {
	ShortenStopTimings(t, 300*time.Millisecond)
	f := newFixture(t)
	w := f.running(t, 1000, "demo")
	f.r.show = []string{showActive}
	f.r.afterKill = showActive
	err := f.m.Remove(ctx, 1000, "demo", true)
	require.ErrorIs(t, err, ErrStuck)
	row, err := f.st.GetByID(ctx, w.ID)
	require.NoError(t, err, "the record is kept")
	assert.Equal(t, "still active after kill", row.LastError)
	assert.DirExists(t, filepath.Join(f.data, "vms", w.ID))
	assert.NotContains(t, strings.Join(f.r.calls(), "\n"), "docker rmi")
}

func TestRemoveRefusesStuckUnit(t *testing.T) {
	f := newFixture(t)
	w := f.stuck(t, 1000, "demo")
	f.r.show = []string{showActive}
	before := len(f.r.calls())
	err := f.m.Remove(ctx, 1000, "demo", false)
	require.ErrorIs(t, err, ErrStuck)
	row, err := f.st.GetByID(ctx, w.ID)
	require.NoError(t, err, "the record is kept")
	assert.Equal(t, "still active after kill", row.LastError)
	assert.DirExists(t, filepath.Join(f.data, "vms", w.ID))
	assert.DirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
	calls := strings.Join(f.r.calls()[before:], "\n")
	assert.NotContains(t, calls, "docker rmi")
	assert.NotContains(t, calls, "ip link del")
	err = f.m.Remove(ctx, 1000, "demo", true)
	require.ErrorIs(t, err, ErrStuck, "force does not override a live unit")
}

func TestRemoveReleasesStuckUnitOnceGone(t *testing.T) {
	f := newFixture(t)
	w := f.stuck(t, 1000, "demo")
	f.r.show = []string{showKilled}
	require.NoError(t, f.m.Remove(ctx, 1000, "demo", false))
	_, err := f.st.GetByID(ctx, w.ID)
	require.ErrorIs(t, err, store.ErrNotFound)
	assert.NoDirExists(t, filepath.Join(f.data, "vms", w.ID))
	assert.NoDirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
	calls := strings.Join(f.r.calls(), "\n")
	assert.Contains(t, calls, "ip link del hvm0")
	assert.Contains(t, calls, "docker rmi")
}

func TestStopDiscardsSuspended(t *testing.T) {
	f := newFixture(t)
	w := f.suspended(t, 1000, "demo")
	calls, lines := len(f.r.calls()), len(f.rec.Lines())
	got, err := f.m.Stop(ctx, 1000, "demo", time.Second)
	require.NoError(t, err)
	assert.Equal(t, "stopped", got.State)
	assert.Empty(t, got.LastError)
	assert.NoDirExists(t, vmm.SnapshotDir(filepath.Join(f.data, "vms", w.ID)))
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateStopped, row.State)
	assert.Empty(t, row.LastError)
	assert.Empty(t, row.SnapshotFirecracker)
	assert.Empty(t, row.SnapshotKernel)
	assert.Empty(t, f.r.calls()[calls:], "no unit to signal")
	assert.Len(t, f.rec.Lines(), lines, "Firecracker is never reached")
}

func TestRemoveSuspended(t *testing.T) {
	for _, force := range []bool{false, true} {
		f := newFixture(t)
		w := f.suspended(t, 1000, "demo")
		calls := len(f.r.calls())
		require.NoError(t, f.m.Remove(ctx, 1000, "demo", force), "force %v", force)
		assert.NoDirExists(t, filepath.Join(f.data, "vms", w.ID))
		assert.Equal(t, []string{"docker rmi " + w.ImageTag + ":user"}, f.r.calls()[calls:], "force %v", force)
		_, err := f.st.GetByID(ctx, w.ID)
		assert.ErrorIs(t, err, store.ErrNotFound)
	}
}
