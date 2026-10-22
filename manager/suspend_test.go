package manager_test

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/guest/guesttest"
	. "github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm"
	"github.com/kenaucly/hvm/vmm/fcapi/fcapitest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

var testHello = wire.Hello{Protocol: wire.Protocol, Version: "test"}

// jailDir returns the directory of w's jail, as vmm.JailConfig lays it out
// for the fixture's Firecracker binary.
func (f *fixture) jailDir(w api.Workspace) string {
	return filepath.Join(f.chroot, filepath.Base(f.cfg.Firecracker), w.ID)
}

// writeSnapshotOnCreate makes the fixture's Firecracker API write the two
// files the real one leaves in w's jail at root/snapshot when it answers the
// PUT /snapshot/create of a suspend, which the fake does not do, until t ends
// or the hook is removed.
func (f *fixture) writeSnapshotOnCreate(t *testing.T, w api.Workspace) {
	t.Helper()
	snap := filepath.Join(f.jailDir(w), "root", "snapshot")
	f.rec.Hook("PUT /snapshot/create", func() {
		for _, file := range []string{"vmstate", "memory"} {
			if err := os.WriteFile(filepath.Join(snap, file), []byte(file), 0o600); err != nil {
				t.Errorf("write %s: %v", file, err)
			}
		}
	})
}

// suspended returns owner's workspace name running and then suspended, as
// suspend leaves it.
func (f *fixture) suspended(t *testing.T, owner int, name string) api.Workspace {
	t.Helper()
	return f.suspend(t, f.running(t, owner, name))
}

// suspend suspends the running workspace w, the snapshot files written
// through writeSnapshotOnCreate, and returns it suspended.
func (f *fixture) suspend(t *testing.T, w api.Workspace) api.Workspace {
	t.Helper()
	f.writeSnapshotOnCreate(t, w)
	defer f.rec.Hook("PUT /snapshot/create", nil)
	prev := f.r.afterKill
	f.r.afterKill = showKilled
	defer func() { f.r.afterKill = prev }()
	got, err := f.m.Suspend(ctx, w.OwnerUID, w.Name)
	require.NoError(t, err)
	require.Equal(t, "suspended", got.State)
	return got
}

// tail returns the last n entries of s, or all of them when fewer.
func tail[T any](s []T, n int) []T {
	return s[max(0, len(s)-n):]
}

// patches counts the PATCH /vm requests rec received.
func patches(rec *fcapitest.Server) int {
	return len(slices.DeleteFunc(rec.Lines(), func(l string) bool { return l != "PATCH /vm" }))
}

func TestSuspendHappyPath(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewMachine(t))
	w := f.running(t, 1000, "demo")
	dir := filepath.Join(f.data, "vms", w.ID)
	state, memory := vmm.SnapshotFiles(dir)
	var keptBeforeKill bool
	f.r.onRun = func(_ context.Context, call string) {
		if strings.HasPrefix(call, "systemctl kill") {
			_, serr := os.Stat(state)
			_, merr := os.Stat(memory)
			keptBeforeKill = serr == nil && merr == nil
		}
	}
	w = f.suspend(t, w)
	f.r.onRun = nil
	assert.True(t, keptBeforeKill, "the files leave the jail before the kill")
	assert.Equal(t, "suspended", w.State)
	assert.Empty(t, w.LastError)
	assert.Equal(t, []wire.Type{wire.TypeFreeze}, tail(f.agent.Requests(), 1))

	lines := f.rec.Lines()
	require.GreaterOrEqual(t, len(lines), 2)
	assert.Equal(t, []string{"PATCH /vm", "PUT /snapshot/create"}, tail(lines, 2))
	assert.JSONEq(t, `{"state":"Paused"}`, f.rec.At(len(lines)-2).Body)
	assert.JSONEq(t, `{"snapshot_type":"Full","snapshot_path":"/snapshot/vmstate","mem_file_path":"/snapshot/memory"}`, f.rec.Last().Body)

	calls := f.r.calls()
	kill := slices.Index(calls, "systemctl kill --signal=KILL hvm-vm-"+w.ID+".service")
	require.GreaterOrEqual(t, kill, 0)
	assert.True(t, slices.ContainsFunc(calls[kill:], func(c string) bool { return strings.HasPrefix(c, "ip link del") }), "the cleanup follows the kill")

	info, err := os.Stat(vmm.SnapshotDir(dir))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	for _, p := range []string{state, memory} {
		info, err := os.Stat(p)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), p)
	}
	assert.NoDirExists(t, f.jailDir(w))

	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateSuspended, row.State)
	assert.Equal(t, f.cfg.FirecrackerVersion, row.SnapshotFirecracker)
	assert.Equal(t, KernelRelease(), row.SnapshotKernel)
	assert.NotEmpty(t, row.SnapshotKernel)
}

func TestSuspendRefusesStoppedAndBusy(t *testing.T) {
	f := newFixture(t)
	f.create(t, 1000, "demo")
	_, err := f.m.Suspend(ctx, 1000, "demo")
	require.ErrorIs(t, err, ErrState)
	assert.EqualError(t, err, "wrong workspace state: workspace is stopped")

	unlock, err := Lock(f.m, 1000, "demo")
	require.NoError(t, err)
	defer unlock()
	_, err = f.m.Suspend(ctx, 1000, "demo")
	assert.ErrorIs(t, err, ErrBusy)
}

func TestSuspendRefusesQuotaBeforeTouching(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewMachine(t))
	f.m = New(f.cfgWith(func(c *Config) { c.Quota = Quota{SnapshotGiB: 1} }), f.st)
	_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Resources: api.Resources{MemoryMiB: api.Int(2048)}}, contextTar(t), io.Discard)
	require.NoError(t, err)
	f.r.show = []string{showActive}
	w, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	requests := len(f.agent.Requests())

	_, err = f.m.Suspend(ctx, 1000, "demo")
	require.ErrorIs(t, err, ErrQuota)
	assert.EqualError(t, err, "quota exceeded: snapshot_gib: 0 in use, 2 requested, limit 1")
	assert.Zero(t, patches(f.rec))
	assert.Len(t, f.agent.Requests(), requests, "no freeze")
	assert.Equal(t, store.StateRunning, storeRow(t, f, w.ID).State)
	assert.True(t, CreateMuFree(f.m))
}

func TestSuspendQuotaCountsSuspendingRows(t *testing.T) {
	f := newFixture(t)
	f.m = New(f.cfgWith(func(c *Config) { c.Quota = Quota{SnapshotGiB: 1} }), f.st)
	other := f.create(t, 1000, "other")
	require.NoError(t, f.st.SetState(ctx, other.ID, store.StateSuspending, ""))
	w := f.running(t, 1000, "demo")

	_, err := f.m.Suspend(ctx, 1000, "demo")
	require.ErrorIs(t, err, ErrQuota, "a snapshot under way holds its place")
	assert.Equal(t, store.StateRunning, storeRow(t, f, w.ID).State)
}

func TestSuspendFreezeErrorLeavesRunning(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewMachine(t))
	w := f.running(t, 1000, "demo")
	f.withAgent(t, guesttest.FailingFreeze(t, testHello, "freeze /home: device or resource busy"))

	_, err := f.m.Suspend(ctx, 1000, "demo")
	assert.EqualError(t, err, "freeze: freeze /home: device or resource busy")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateRunning, row.State)
	assert.Empty(t, row.LastError)
	assert.Equal(t, []wire.Type{wire.TypeFreeze, wire.TypeThaw}, f.agent.Requests())
	thaws := f.agent.Thaws()
	require.Len(t, thaws, 1)
	assert.InDelta(t, time.Now().UnixNano(), thaws[0].Now, float64(time.Minute), "a thaw always carries the host's time")
	assert.Zero(t, patches(f.rec))
	assert.Equal(t, "Running", f.rec.State())
	assert.NotContains(t, strings.Join(f.r.calls(), "\n"), "systemctl kill")
}

func TestSuspendCreateErrorResumesInPlace(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewMachine(t))
	w := f.running(t, 1000, "demo")
	f.rec.Refuse("PUT /snapshot/create", 500, `{"fault_message":"disk full"}`)

	_, err := f.m.Suspend(ctx, 1000, "demo")
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "snapshot: "), err.Error())
	assert.Contains(t, err.Error(), "disk full")

	lines := f.rec.Lines()
	require.GreaterOrEqual(t, len(lines), 3)
	assert.Equal(t, []string{"PATCH /vm", "PUT /snapshot/create", "PATCH /vm"}, tail(lines, 3))
	assert.JSONEq(t, `{"state":"Paused"}`, f.rec.At(len(lines)-3).Body)
	assert.JSONEq(t, `{"state":"Resumed"}`, f.rec.Last().Body)
	assert.Equal(t, "Running", f.rec.State())
	assert.Equal(t, []wire.Type{wire.TypeFreeze, wire.TypeThaw}, tail(f.agent.Requests(), 2))

	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateRunning, row.State)
	assert.Empty(t, row.LastError)
	assert.Empty(t, row.SnapshotFirecracker)
	assert.NotContains(t, strings.Join(f.r.calls(), "\n"), "systemctl kill")
	assert.NoDirExists(t, vmm.SnapshotDir(filepath.Join(f.data, "vms", w.ID)))
	assert.NoDirExists(t, filepath.Join(f.jailDir(w), "root", "snapshot"))
	assert.DirExists(t, f.jailDir(w), "the VM still runs in its jail")
}

// hookedAgent returns a Server serving as guesttest.Mounting does, except
// that it calls hook with the type of each request before answering it and,
// once hook has returned true, closes every later connection before its
// Hello, as an agent lost from then on.
func hookedAgent(t *testing.T, hook func(wire.Type) (lost bool)) *guesttest.Server {
	t.Helper()
	var lost atomic.Bool
	serve := guesttest.Agent(testHello, func(conn net.Conn) {
		fr, err := wire.NewDecoder(conn).Read()
		if err != nil {
			return
		}
		if hook(fr.Type) {
			lost.Store(true)
		}
		reply := wire.Frame{Type: wire.TypeDone}
		if fr.Type == wire.TypeConnect {
			reply = wire.Frame{Type: wire.TypeConnected}
		}
		if wire.NewEncoder(conn).Write(reply) != nil {
			return
		}
		_, _ = io.Copy(io.Discard, conn)
	})
	return guesttest.Listen(t, func(port uint32, conn net.Conn) {
		if lost.Load() {
			return
		}
		serve(port, conn)
	})
}

func TestSuspendThawFailureAfterCreateErrorStops(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewMachine(t))
	w := f.running(t, 1000, "demo")
	f.withAgent(t, hookedAgent(t, func(typ wire.Type) bool { return typ == wire.TypeFreeze }))
	f.rec.Refuse("PUT /snapshot/create", 500, `{"fault_message":"disk full"}`)
	f.r.afterKill = showKilled
	logs := captureLog(t)

	_, err := f.m.Suspend(ctx, 1000, "demo")
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "snapshot: "), err.Error())
	assert.Contains(t, err.Error(), "disk full")
	assert.Contains(t, err.Error(), "thaw: ")
	assert.Contains(t, logs.String(), "suspend could not resume the workspace; killing it")

	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateStopped, row.State)
	assert.Equal(t, strings.ReplaceAll(err.Error(), "\n", "; "), row.LastError)
	assert.NotContains(t, row.LastError, "\n", "hvm ls shows one line")
	assert.Contains(t, f.r.calls(), "systemctl kill --signal=KILL hvm-vm-"+w.ID+".service")
	assert.NoDirExists(t, f.jailDir(w))
	assert.NoDirExists(t, vmm.SnapshotDir(filepath.Join(f.data, "vms", w.ID)))
}

func TestSuspendPauseErrorThawsAndLeavesRunning(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewMachine(t))
	w := f.running(t, 1000, "demo")
	f.rec.Refuse("PATCH /vm", 400, `{"fault_message":"vm is busy"}`)

	_, err := f.m.Suspend(ctx, 1000, "demo")
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "pause: "), err.Error())
	assert.Contains(t, err.Error(), "vm is busy")
	assert.Equal(t, 1, patches(f.rec), "nothing to resume")
	assert.Equal(t, []wire.Type{wire.TypeFreeze, wire.TypeThaw}, tail(f.agent.Requests(), 2))
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateRunning, row.State)
	assert.Empty(t, row.LastError)
}

func TestSuspendKeepSnapshotFailureResumesInPlace(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewMachine(t))
	w := f.running(t, 1000, "demo")
	// Firecracker's chroot is the VM's own: a FIFO in place of the state
	// file must not be moved out, and the move fails while the VM is paused.
	snap := filepath.Join(f.jailDir(w), "root", "snapshot")
	f.rec.Hook("PUT /snapshot/create", func() {
		if err := unix.Mkfifo(filepath.Join(snap, "vmstate"), 0o600); err != nil {
			t.Errorf("mkfifo: %v", err)
		}
		if err := os.WriteFile(filepath.Join(snap, "memory"), []byte("memory"), 0o600); err != nil {
			t.Errorf("write memory: %v", err)
		}
	})
	f.r.afterKill = showKilled

	_, err := f.m.Suspend(ctx, 1000, "demo")
	require.EqualError(t, err, "keep snapshot: vmstate: not a regular file")

	lines := f.rec.Lines()
	require.GreaterOrEqual(t, len(lines), 3)
	assert.Equal(t, []string{"PATCH /vm", "PUT /snapshot/create", "PATCH /vm"}, tail(lines, 3))
	assert.JSONEq(t, `{"state":"Resumed"}`, f.rec.Last().Body)
	assert.Equal(t, "Running", f.rec.State())
	assert.Equal(t, []wire.Type{wire.TypeFreeze, wire.TypeThaw}, tail(f.agent.Requests(), 2))

	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateRunning, row.State, "the paused VM is resumed in place")
	assert.Empty(t, row.LastError)
	assert.Empty(t, row.SnapshotFirecracker)
	assert.Empty(t, row.SnapshotKernel)
	assert.NotContains(t, strings.Join(f.r.calls(), "\n"), "systemctl kill")
	assert.NoDirExists(t, vmm.SnapshotDir(filepath.Join(f.data, "vms", w.ID)))
	assert.NoDirExists(t, snap)
	assert.DirExists(t, f.jailDir(w), "the VM still runs in its jail")
}

func TestSuspendWithoutDataDiskFreezesNoPath(t *testing.T) {
	f := newFixture(t)
	f.suspended(t, 1000, "demo")
	assert.Equal(t, []wire.Freeze{{Paths: nil}}, f.agent.Freezes())
}

func TestSuspendDataDiskPath(t *testing.T) {
	f := newFixture(t)
	f.createWithData(t, 1000, "demo", "/home", 20)
	f.r.show = []string{showActive}
	w, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	f.suspend(t, w)
	freezes := f.agent.Freezes()
	require.Len(t, freezes, 1)
	assert.Equal(t, []string{"/home"}, freezes[0].Paths)
}

func TestSuspendOutlivesCancelledRequest(t *testing.T) {
	f := newFixtureWithRecorder(t, fcapitest.NewMachine(t))
	w := f.running(t, 1000, "demo")
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	f.withAgent(t, hookedAgent(t, func(typ wire.Type) bool {
		if typ == wire.TypeFreeze {
			cancel() // the client goes away as the freeze arrives
		}
		return false
	}))
	var killCtxErr error
	f.r.onRun = func(c context.Context, call string) {
		if strings.HasPrefix(call, "systemctl kill") {
			killCtxErr = c.Err()
		}
	}
	defer func() { f.r.onRun = nil }()
	f.writeSnapshotOnCreate(t, w)
	f.r.afterKill = showKilled

	got, err := f.m.Suspend(reqCtx, 1000, "demo")
	require.NoError(t, err)
	require.Error(t, reqCtx.Err())
	assert.Equal(t, "suspended", got.State)
	assert.NoError(t, killCtxErr, "the suspend runs to the end")
	assert.Equal(t, store.StateSuspended, storeRow(t, f, w.ID).State)
}

func TestSuspendTimeoutScales(t *testing.T) {
	assert.Equal(t, 70*time.Second, SnapshotTimeout(1024))
	assert.Equal(t, 100*time.Second, SnapshotTimeout(4096))
	assert.Equal(t, 80*time.Second, SnapshotTimeout(1536))
}

func TestSuspendRecordsUnitSurvivingKill(t *testing.T) {
	ShortenStopTimings(t, 300*time.Millisecond)
	f := newFixtureWithRecorder(t, fcapitest.NewMachine(t))
	w := f.running(t, 1000, "demo")
	f.writeSnapshotOnCreate(t, w)
	f.r.show = []string{showActive}
	f.r.afterKill = showActive // SIGKILL does not take

	_, err := f.m.Suspend(ctx, 1000, "demo")
	require.ErrorIs(t, err, ErrStuck)
	assert.EqualError(t, err, "suspend: hvm-vm-"+w.ID+": unit still active after kill")
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateStopped, row.State)
	assert.Equal(t, "still active after kill", row.LastError)
	assert.Empty(t, row.SnapshotFirecracker, "a stopped row keeps no snapshot")
	assert.Empty(t, row.SnapshotKernel)
	assert.NoDirExists(t, vmm.SnapshotDir(filepath.Join(f.data, "vms", w.ID)))
	assert.DirExists(t, f.jailDir(w), "the jail stays under the live VM")
	calls := f.r.calls()
	kill := slices.Index(calls, "systemctl kill --signal=KILL hvm-vm-"+w.ID+".service")
	require.GreaterOrEqual(t, kill, 0)
	assert.NotContains(t, strings.Join(calls[kill:], "\n"), "ip link del", "the tap stays")
	assert.Contains(t, calls[kill:], "systemctl reset-failed hvm-vm-"+w.ID+".service")
}
