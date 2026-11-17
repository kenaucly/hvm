package manager_test

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kenaucly/hvm/api"
	. "github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm"
	"github.com/kenaucly/hvm/vmm/fcapi"
	"github.com/kenaucly/hvm/vmm/fcapi/fcapitest"
	"github.com/kenaucly/hvm/vmunit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// reclaimFixture returns a fixture over a fake machine with demo of owner
// 1000 running at the default 2048 MiB. The runner's last systemctl show
// answer, an active unit with MainPID 4242, repeats for the squeezes that
// follow.
func reclaimFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixtureWithRecorder(t, fcapitest.NewMachine(t))
	f.running(t, 1000, "demo")
	return f
}

// reclaimPair returns a fixture whose Manager reclaims below belowMiB, with
// big of owner 1000 and small of owner 1001 running at the default 2048 MiB,
// each on its own fake machine, and the two machines. The Firecracker API
// socket is picked by the workspace id that ends the jail's directory, and
// the runner answers systemctl show for big's unit with MainPID 101 and for
// small's with MainPID 102. The passes' log lines go to a buffer nobody
// reads; a test that reads them calls captureLog itself.
func reclaimPair(t *testing.T, belowMiB int) (f *fixture, big, small *fcapitest.Server) {
	t.Helper()
	captureLog(t)
	big, small = fcapitest.NewMachine(t), fcapitest.NewMachine(t)
	f = newFixtureWithRecorder(t, big)
	var mu sync.Mutex
	byID := map[string]*fcapitest.Server{}
	f.cfg.ReclaimBelowMiB = belowMiB
	f.cfg.APISocket = func(j *vmm.Jail) string {
		mu.Lock()
		defer mu.Unlock()
		return byID[filepath.Base(j.Dir)].Socket
	}
	f.m = New(f.cfg, f.st)
	for _, w := range []struct {
		owner int
		name  string
		srv   *fcapitest.Server
		pid   string
	}{{1000, "big", big, "101"}, {1001, "small", small, "102"}} {
		id := f.create(t, w.owner, w.name).ID
		mu.Lock()
		byID[id] = w.srv
		mu.Unlock()
		f.r.show = []string{showActive}
		_, err := f.m.Start(ctx, w.owner, w.name, io.Discard)
		require.NoError(t, err)
		f.r.showUnit(vmunit.UnitName(id)+".service", strings.Replace(showActive, "MainPID=4242", "MainPID="+w.pid, 1))
	}
	return f, big, small
}

// balloonPatches returns the bodies of the PATCH /balloon requests rec
// received, in order.
func balloonPatches(rec *fcapitest.Server) []string {
	var bodies []string
	for i, line := range rec.Lines() {
		if line == "PATCH /balloon" {
			bodies = append(bodies, rec.At(i).Body)
		}
	}
	return bodies
}

// holdBack makes the first later request rec receives whose line is line
// hold its answer back until t ends; the requests after it are answered.
func holdBack(t *testing.T, rec *fcapitest.Server, line string) {
	t.Helper()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) }) // before rec's own cleanup closes it
	var held atomic.Bool
	rec.Hook(line, func() {
		if held.CompareAndSwap(false, true) {
			<-release
		}
	})
}

// mustGet returns owner's workspace name through m.List, which reads no
// memory figures, so it consumes none of f.mem's answers.
func (f *fixture) mustGet(t *testing.T, owner int, name string) api.Workspace {
	t.Helper()
	list, err := f.m.List(ctx, owner, false)
	require.NoError(t, err)
	i := slices.IndexFunc(list, func(w api.Workspace) bool { return w.Name == name })
	require.GreaterOrEqual(t, i, 0, "workspace %s of owner %d", name, owner)
	return list[i]
}

func TestPlanSqueeze(t *testing.T) {
	stats := func(total, avail int) fcapi.BalloonStats {
		return fcapi.BalloonStats{TotalMemory: uint64(total) << 20, AvailableMemory: uint64(avail) << 20}
	}
	for _, c := range []struct {
		name                       string
		memory, host, total, avail int
		target, gain               int
	}{
		{"the spike before its squeeze", 4096, 3112, 3939, 3627, 3115, 2131},
		{"the spike after it", 4096, 910, 3939, 3582, 3070, -116},
		{"a guest claiming more than it has", 4096, 3000, 3939, 9000, 3584, 2488},
		{"an eighth below 128 keeps 128", 256, 200, 230, 150, 22, -34},
		{"no statistics", 4096, 3000, 0, 0, 0, 0},
	} {
		target, gain := PlanSqueeze(c.memory, c.host, stats(c.total, c.avail))
		assert.Equal(t, []int{c.target, c.gain}, []int{target, gain}, c.name)
	}
}

func TestReclaimSqueezes(t *testing.T) {
	f := reclaimFixture(t)
	f.rec.SetGuestMemory(1968, 100, 1800, 1500)
	f.mem.anon = []int{1700, 500}
	got, err := f.m.Reclaim(ctx, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, api.Reclaim{Name: "demo", FreedMiB: 1200, Reclaimed: true}, got)
	assert.Equal(t, []string{`{"amount_mib":1544}`, `{"amount_mib":0}`}, balloonPatches(f.rec))
	assert.Equal(t, []int{4242, 4242}, f.mem.pids, "the unit's main process, before and after")
}

func TestReclaimNothing(t *testing.T) {
	f := reclaimFixture(t)
	f.rec.SetGuestMemory(1968, 1700, 1800, 60)
	f.mem.anon = []int{300}
	got, err := f.m.Reclaim(ctx, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, api.Reclaim{Name: "demo"}, got)
	assert.Empty(t, balloonPatches(f.rec))
}

func TestReclaimNeverReportsANegativeGain(t *testing.T) {
	f := reclaimFixture(t)
	f.rec.SetGuestMemory(1968, 100, 1800, 1500)
	f.mem.anon = []int{1700, 1750}
	got, err := f.m.Reclaim(ctx, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, api.Reclaim{Name: "demo", Reclaimed: true}, got)
}

func TestReclaimStates(t *testing.T) {
	f := reclaimFixture(t)
	w := storeRow(t, f, f.mustGet(t, 1000, "demo").ID)
	unlock, err := Lock(f.m, 1000, "demo")
	require.NoError(t, err)
	_, err = f.m.Reclaim(ctx, 1000, "demo")
	assert.ErrorIs(t, err, ErrBusy)
	unlock()
	require.NoError(t, f.st.SetBalloon(ctx, w.ID, false))
	_, err = f.m.Reclaim(ctx, 1000, "demo")
	require.ErrorIs(t, err, ErrState)
	assert.EqualError(t, err, "wrong workspace state: no balloon device: stop and start demo")
	f.create(t, 1000, "idle")
	_, err = f.m.Reclaim(ctx, 1000, "idle")
	assert.EqualError(t, err, "wrong workspace state: workspace is stopped")
	_, err = f.m.Reclaim(ctx, 1000, "absent")
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.Empty(t, balloonPatches(f.rec))
}

func TestReclaimUnitWithoutMainProcess(t *testing.T) {
	f := reclaimFixture(t)
	f.rec.SetGuestMemory(1968, 100, 1800, 1500)
	f.r.show = []string{"LoadState=loaded\nActiveState=active\nSubState=running\nMainPID=0\nExecMainStatus=0\nResult=success\n"}
	before := len(f.rec.Lines())
	_, err := f.m.Reclaim(ctx, 1000, "demo")
	assert.EqualError(t, err, "unit has no main process")
	assert.Empty(t, f.mem.pids, "no memory read for pid 0")
	assert.Len(t, f.rec.Lines(), before, "no firecracker call")
}

func TestReclaimReleasesAfterTimeout(t *testing.T) {
	f := reclaimFixture(t)
	ShortenReclaimTimings(t, 50*time.Millisecond, 5*time.Millisecond, time.Minute)
	f.rec.SetGuestMemory(1968, 100, 1800, 1500)
	f.rec.StallBalloon(100)
	f.mem.anon = []int{1700, 1600}
	got, err := f.m.Reclaim(ctx, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, api.Reclaim{Name: "demo", FreedMiB: 100, Reclaimed: true}, got)
	assert.Equal(t, []string{`{"amount_mib":1544}`, `{"amount_mib":0}`}, balloonPatches(f.rec))
}

func TestReclaimReleasesWhenCallerGoesAway(t *testing.T) {
	f := reclaimFixture(t)
	f.rec.SetGuestMemory(1968, 100, 1800, 1500)
	f.rec.StallBalloon(100)
	f.mem.anon = []int{1700}
	cctx, cancel := context.WithCancel(ctx)
	f.rec.Hook("GET /balloon/statistics", func() {
		if len(balloonPatches(f.rec)) == 1 {
			cancel() // the caller leaves during the inflation
		}
	})
	_, err := f.m.Reclaim(cctx, 1000, "demo")
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []string{`{"amount_mib":1544}`, `{"amount_mib":0}`}, balloonPatches(f.rec))
}

func TestReclaimFirecrackerError(t *testing.T) {
	f := reclaimFixture(t)
	f.rec.Refuse("GET /balloon/statistics", 500, "")
	_, err := f.m.Reclaim(ctx, 1000, "demo")
	var apiErr *fcapi.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Empty(t, balloonPatches(f.rec))
	f.m.SettleSqueeze(1000, "demo") // returns: the failed squeeze left no registration
}

func TestReclaimFirecrackerErrorDuringInflation(t *testing.T) {
	f := reclaimFixture(t)
	f.rec.SetGuestMemory(1968, 100, 1800, 1500)
	f.mem.anon = []int{1700}
	f.rec.Hook("PATCH /balloon", func() { f.rec.Refuse("GET /balloon/statistics", 500, "") })
	_, err := f.m.Reclaim(ctx, 1000, "demo")
	var apiErr *fcapi.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, []string{`{"amount_mib":1544}`, `{"amount_mib":0}`}, balloonPatches(f.rec))
}

func TestReclaimWaitsForARunningSqueeze(t *testing.T) {
	f := reclaimFixture(t)
	f.rec.SetGuestMemory(1968, 100, 1800, 1500)
	f.mem.anon = []int{1700}
	hold, held := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.rec.Hook("PATCH /balloon", func() { once.Do(func() { close(held); <-hold }) })
	first := make(chan error, 1)
	go func() { _, err := f.m.Reclaim(ctx, 1000, "demo"); first <- err }()
	<-held
	second := make(chan error, 1)
	go func() { _, err := f.m.Reclaim(ctx, 1000, "demo"); second <- err }()
	select {
	case err := <-second:
		t.Fatalf("the second reclaim did not wait: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(hold)
	require.NoError(t, <-first)
	require.NoError(t, <-second)
	assert.Len(t, balloonPatches(f.rec), 4)
}

func TestSqueezeRegistration(t *testing.T) {
	f := reclaimFixture(t)
	f.rec.SetGuestMemory(1968, 100, 1800, 1500)
	f.mem.anon = []int{1700}
	w := storeRow(t, f, f.mustGet(t, 1000, "demo").ID)

	unlock, err := Lock(f.m, 1000, "demo")
	require.NoError(t, err)
	before := len(f.rec.Lines())
	_, _, err = Squeeze(f.m, ctx, w, true)
	assert.ErrorIs(t, err, ErrBusy, "an action holds the workspace")
	assert.Len(t, f.rec.Lines(), before, "no firecracker call")
	unlock()

	hold, held := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.rec.Hook("PATCH /balloon", func() { once.Do(func() { close(held); <-hold }) })
	first := make(chan error, 1)
	go func() { _, _, err := Squeeze(f.m, ctx, w, false); first <- err }()
	<-held
	_, _, err = Squeeze(f.m, ctx, w, false)
	assert.ErrorIs(t, err, ErrBusy, "another squeeze is registered")
	close(hold)
	require.NoError(t, <-first)
	assert.Len(t, balloonPatches(f.rec), 2)
}

func TestSqueezeGivesUpOnARowWithoutBalloon(t *testing.T) {
	f := reclaimFixture(t)
	f.rec.SetGuestMemory(1968, 100, 1800, 1500)
	f.mem.anon = []int{1700}
	w := storeRow(t, f, f.mustGet(t, 1000, "demo").ID)
	require.NoError(t, f.st.SetBalloon(ctx, w.ID, false)) // after the caller read w
	before := len(f.rec.Lines())
	_, _, err := Squeeze(f.m, ctx, w, true)
	require.ErrorIs(t, err, ErrState)
	assert.EqualError(t, err, "wrong workspace state: no balloon device: stop and start demo")
	assert.Len(t, f.rec.Lines(), before, "no firecracker call")
}

func TestReclaimRecordsAFailedRelease(t *testing.T) {
	f := reclaimFixture(t) // ReclaimBelowMiB is 0
	f.rec.SetGuestMemory(1968, 100, 1800, 1500)
	f.mem.anon = []int{1700}
	f.rec.Hook("PATCH /balloon", func() { f.rec.Refuse("PATCH /balloon", 400, `{"fault_message":"gone"}`) })
	_, err := f.m.Reclaim(ctx, 1000, "demo")
	var apiErr *fcapi.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.ErrorContains(t, err, "release balloon: PATCH /balloon: ")
	assert.Equal(t, []string{`{"amount_mib":1544}`, `{"amount_mib":0}`}, balloonPatches(f.rec))
	id := f.mustGet(t, 1000, "demo").ID
	assert.Equal(t, []string{id}, UnreleasedIDs(f.m))

	f.rec.Hook("PATCH /balloon", nil)
	logs := captureLog(t)
	ReclaimOnce(f.m, ctx)
	assert.Equal(t, []string{`{"amount_mib":1544}`, `{"amount_mib":0}`, `{"amount_mib":0}`}, balloonPatches(f.rec), "retried by a loop that is off")
	assert.Equal(t, []string{id}, UnreleasedIDs(f.m), "a failed retry stays")
	assert.Contains(t, logs.String(), `level=WARN msg="reclaim memory: release balloon" workspace=`+id+` name=demo`)

	f.rec.Refuse("PATCH /balloon", 0, "")
	ReclaimOnce(f.m, ctx)
	assert.Equal(t, []string{`{"amount_mib":1544}`, `{"amount_mib":0}`, `{"amount_mib":0}`, `{"amount_mib":0}`}, balloonPatches(f.rec))
	assert.Empty(t, UnreleasedIDs(f.m), "released at last")
}

func TestReclaimOnceDropsAReleaseItNeedNotRetry(t *testing.T) {
	for _, c := range []struct {
		name string
		mark func(t *testing.T, f *fixture, id string) string
	}{
		{"gone", func(*testing.T, *fixture, string) string { return "gone" }},
		{"stopped", func(t *testing.T, f *fixture, id string) string {
			require.NoError(t, f.st.SetState(ctx, id, store.StateStopped, ""))
			return id
		}},
		{"no balloon", func(t *testing.T, f *fixture, id string) string {
			require.NoError(t, f.st.SetBalloon(ctx, id, false))
			return id
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := reclaimFixture(t)
			MarkUnreleased(f.m, c.mark(t, f, f.mustGet(t, 1000, "demo").ID))
			before := len(f.rec.Lines())
			ReclaimOnce(f.m, ctx)
			assert.Len(t, f.rec.Lines(), before, "no firecracker call")
			assert.Empty(t, UnreleasedIDs(f.m))
		})
	}
}

func TestReclaimOnceKeepsAReleaseWhileAnActionPausesTheVM(t *testing.T) {
	f := reclaimFixture(t)
	id := f.mustGet(t, 1000, "demo").ID
	MarkUnreleased(f.m, id)
	require.NoError(t, f.st.SetState(ctx, id, store.StateSnapshotting, ""))
	before := len(f.rec.Lines())
	ReclaimOnce(f.m, ctx)
	assert.Len(t, f.rec.Lines(), before, "no firecracker call to a paused VM")
	assert.Equal(t, []string{id}, UnreleasedIDs(f.m), "kept for the VM the snapshot resumes")
	require.NoError(t, f.st.SetState(ctx, id, store.StateRunning, ""))
	ReclaimOnce(f.m, ctx)
	assert.Equal(t, []string{`{"amount_mib":0}`}, balloonPatches(f.rec))
	assert.Empty(t, UnreleasedIDs(f.m))
}

func TestReclaimOnceRetriesAReleaseWhateverTheHost(t *testing.T) {
	f, big, small := reclaimPair(t, 1000)
	f.mem.avail = []int{1000} // not short: nothing to squeeze
	MarkUnreleased(f.m, f.mustGet(t, 1000, "big").ID)
	ReclaimOnce(f.m, ctx)
	assert.Equal(t, []string{`{"amount_mib":0}`}, balloonPatches(big))
	assert.Empty(t, balloonPatches(small))
	assert.Empty(t, UnreleasedIDs(f.m))
}

func TestSettleSqueezeCancelsAndWaits(t *testing.T) {
	f := reclaimFixture(t)
	f.rec.SetGuestMemory(1968, 100, 1800, 1500)
	f.rec.StallBalloon(100)
	f.mem.anon = []int{1700}
	patched := make(chan struct{})
	var once sync.Once
	f.rec.Hook("PATCH /balloon", func() { once.Do(func() { close(patched) }) })
	done := make(chan error, 1)
	go func() { _, err := f.m.Reclaim(ctx, 1000, "demo"); done <- err }()
	<-patched
	f.m.SettleSqueeze(1000, "demo")
	assert.Equal(t, []string{`{"amount_mib":1544}`, `{"amount_mib":0}`}, balloonPatches(f.rec), "released before the settle returns")
	err := <-done
	require.ErrorIs(t, err, ErrBusy, "displaced by an action")
	assert.EqualError(t, err, "workspace busy: demo")
}

// squeezing starts a Reclaim of demo that stays in its inflation and
// returns once its first PATCH /balloon was answered.
func squeezing(t *testing.T, f *fixture) <-chan error {
	t.Helper()
	f.rec.SetGuestMemory(1968, 100, 1800, 1500)
	f.rec.StallBalloon(100)
	f.mem.anon = []int{1700}
	patched := make(chan struct{})
	var once sync.Once
	f.rec.Hook("PATCH /balloon", func() { once.Do(func() { close(patched) }) })
	done := make(chan error, 1)
	go func() { _, err := f.m.Reclaim(ctx, 1000, "demo"); done <- err }()
	<-patched
	f.rec.Hook("PATCH /balloon", nil)
	return done
}

func TestSuspendSettlesSqueeze(t *testing.T) {
	f := reclaimFixture(t)
	done := squeezing(t, f)
	w := f.suspend(t, f.mustGet(t, 1000, "demo"))
	assert.Equal(t, "suspended", w.State)
	require.ErrorIs(t, <-done, ErrBusy)
	lines := f.rec.Lines()
	release := slices.Index(lines, "PATCH /vm") - 1
	for release >= 0 && lines[release] != "PATCH /balloon" {
		release--
	}
	require.GreaterOrEqual(t, release, 0, "the balloon is released before the pause")
	assert.JSONEq(t, `{"amount_mib":0}`, f.rec.At(release).Body)
}

func TestTakeSnapshotSettlesSqueeze(t *testing.T) {
	f := reclaimFixture(t)
	done := squeezing(t, f)
	_, err := f.m.TakeSnapshot(ctx, 1000, "demo", "base")
	require.NoError(t, err)
	require.ErrorIs(t, <-done, ErrBusy)
	bodies := balloonPatches(f.rec)
	assert.Equal(t, `{"amount_mib":0}`, bodies[len(bodies)-1])
	assert.Less(t, lastIndex(f.rec.Lines(), "PATCH /balloon"), slices.Index(f.rec.Lines(), "PATCH /vm"))
}

func TestSuspendWithoutSqueezeSendsNoBalloonPatch(t *testing.T) {
	f := reclaimFixture(t)
	f.suspend(t, f.mustGet(t, 1000, "demo"))
	assert.Empty(t, balloonPatches(f.rec))
}

func TestInspectShowsMemory(t *testing.T) {
	f := reclaimFixture(t)
	f.rec.SetGuestMemory(1968, 100, 1800, 1500)
	f.mem.anon = []int{1700}
	before := len(f.rec.Lines())
	w, err := f.m.Get(ctx, 1000, "demo")
	require.NoError(t, err)
	assert.Nil(t, w.Memory, "Get reads no memory")
	assert.Empty(t, f.mem.pids, "Get reads no process memory")
	assert.Len(t, f.rec.Lines(), before, "Get sends no firecracker request")

	w, err = f.m.Inspect(ctx, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, &api.Memory{HostMiB: 1700, Balloon: true, GuestTotalMiB: api.Int(1968),
		GuestAvailableMiB: api.Int(1800), GuestCacheMiB: api.Int(1500), GuestFreeMiB: api.Int(100)}, w.Memory)
	b, err := json.Marshal(w.Memory)
	require.NoError(t, err)
	assert.JSONEq(t, `{"host_mib":1700,"balloon":true,"guest_total_mib":1968,"guest_available_mib":1800,"guest_cache_mib":1500,"guest_free_mib":100}`, string(b))

	require.NoError(t, f.st.SetBalloon(ctx, w.ID, false))
	before = len(f.rec.Lines())
	w, err = f.m.Inspect(ctx, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, &api.Memory{HostMiB: 1700}, w.Memory)
	assert.Len(t, f.rec.Lines(), before, "no balloon call for a VM without the device")

	list, err := f.m.List(ctx, 1000, false)
	require.NoError(t, err)
	assert.Nil(t, list[0].Memory)
}

func TestInspectBeforeTheGuestReports(t *testing.T) {
	f := reclaimFixture(t) // the guest has reported no statistics
	f.mem.anon = []int{1700}
	w, err := f.m.Inspect(ctx, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, &api.Memory{HostMiB: 1700, Balloon: true}, w.Memory)
	b, err := json.Marshal(w.Memory)
	require.NoError(t, err)
	assert.JSONEq(t, `{"host_mib":1700,"balloon":true}`, string(b))
}

func TestInspectLeavesMemoryOut(t *testing.T) {
	f := reclaimFixture(t)
	stopped := f.create(t, 1000, "idle")
	w, err := f.m.Inspect(ctx, 1000, stopped.Name)
	require.NoError(t, err)
	assert.Nil(t, w.Memory)
	logs := captureLog(t)
	f.rec.Refuse("GET /balloon/statistics", 500, "")
	w, err = f.m.Inspect(ctx, 1000, "demo")
	require.NoError(t, err)
	assert.Nil(t, w.Memory, "unreadable figures leave the object out")
	assert.Contains(t, logs.String(), `level=WARN msg="read memory" workspace=`+w.ID)
}

func TestInspectBoundsTheMemoryRead(t *testing.T) {
	f := reclaimFixture(t)
	ShortenConfigureTimeout(t, 200*time.Millisecond)
	f.rec.SetGuestMemory(1968, 100, 1800, 1500)
	f.mem.anon = []int{1700}
	logs := captureLog(t)
	holdBack(t, f.rec, "GET /balloon/statistics")
	w, err := f.m.Inspect(ctx, 1000, "demo")
	require.NoError(t, err)
	assert.Nil(t, w.Memory, "a read that runs out of its bound leaves the object out")
	assert.Contains(t, logs.String(), `level=WARN msg="read memory" workspace=`+w.ID+` err="read balloon statistics: context deadline exceeded"`)
}

func TestReclaimBoundsFirecrackerCalls(t *testing.T) {
	for _, c := range []struct {
		line, what string
		patches    []string
	}{
		{"GET /balloon/statistics", "read balloon statistics", nil},
		{"PATCH /balloon", "inflate balloon", []string{`{"amount_mib":1544}`, `{"amount_mib":0}`}},
	} {
		t.Run(c.what, func(t *testing.T) {
			f := reclaimFixture(t)
			ShortenConfigureTimeout(t, 200*time.Millisecond)
			f.rec.SetGuestMemory(1968, 100, 1800, 1500)
			f.mem.anon = []int{1700}
			holdBack(t, f.rec, c.line)
			_, err := f.m.Reclaim(ctx, 1000, "demo")
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.EqualError(t, err, c.what+": context deadline exceeded")
			assert.Equal(t, c.patches, balloonPatches(f.rec))
			f.m.SettleSqueeze(1000, "demo") // returns: the squeeze left no registration
		})
	}
}

func TestReclaimOnceAboveThreshold(t *testing.T) {
	f, big, small := reclaimPair(t, 1000)
	f.mem.avail = []int{1000}
	ReclaimOnce(f.m, ctx)
	assert.Empty(t, balloonPatches(big))
	assert.Empty(t, balloonPatches(small))
}

func TestReclaimOnceLargestGainFirstThenStops(t *testing.T) {
	f, big, small := reclaimPair(t, 1000)
	big.SetGuestMemory(1968, 100, 1800, 1500)
	small.SetGuestMemory(1968, 100, 1000, 800)
	f.mem.anonByPid = map[int][]int{101: {1700, 1700, 500}, 102: {1700}}
	f.mem.avail = []int{400, 1600} // short, then back above after one squeeze
	logs := captureLog(t)
	ReclaimOnce(f.m, ctx)
	assert.Equal(t, []string{`{"amount_mib":1544}`, `{"amount_mib":0}`}, balloonPatches(big))
	assert.Empty(t, balloonPatches(small))
	id := f.mustGet(t, 1000, "big").ID
	assert.Contains(t, logs.String(), `level=INFO msg="reclaimed memory" workspace=`+id+` name=big freed_mib=1200 host_available_mib=1600`)
}

func TestReclaimOnceRanksByGainNotByListOrder(t *testing.T) {
	f, big, small := reclaimPair(t, 1000)
	big.SetGuestMemory(1968, 100, 1000, 800)
	small.SetGuestMemory(1968, 100, 1800, 1500)
	f.mem.anonByPid = map[int][]int{101: {1700}, 102: {1700, 1700, 500}}
	f.mem.avail = []int{400, 1600}
	ReclaimOnce(f.m, ctx)
	assert.Equal(t, []string{`{"amount_mib":1544}`, `{"amount_mib":0}`}, balloonPatches(small), "listed after big, but with more to give")
	assert.Empty(t, balloonPatches(big))
}

func TestReclaimOnceRests(t *testing.T) {
	f, big, _ := reclaimPair(t, 1000)
	big.SetGuestMemory(1968, 100, 1800, 1500)
	f.mem.anonByPid = map[int][]int{101: {1700}, 102: {0}}
	f.mem.avail = []int{400}
	ReclaimOnce(f.m, ctx)
	ReclaimOnce(f.m, ctx)
	assert.Len(t, balloonPatches(big), 2, "one squeeze inside the rest")
	ShortenReclaimTimings(t, time.Second, 5*time.Millisecond, 0)
	ReclaimOnce(f.m, ctx)
	assert.Len(t, balloonPatches(big), 4)
}

func TestReclaimOnceSkips(t *testing.T) {
	f, big, small := reclaimPair(t, 1000)
	big.SetGuestMemory(1968, 100, 1800, 1500)
	small.SetGuestMemory(1968, 100, 1800, 1500)
	f.mem.anonByPid = map[int][]int{101: {1700}, 102: {1700}}
	f.mem.avail = []int{400}
	require.NoError(t, f.st.SetBalloon(ctx, f.mustGet(t, 1001, "small").ID, false))
	unlock, err := Lock(f.m, 1000, "big")
	require.NoError(t, err)
	before := len(small.Lines())
	ReclaimOnce(f.m, ctx)
	unlock()
	assert.Empty(t, balloonPatches(big), "held by an action")
	assert.Len(t, small.Lines(), before, "no call at all to a VM without the device")
}

func TestReclaimOnceGoesOnAfterFailure(t *testing.T) {
	f, big, small := reclaimPair(t, 1000)
	big.SetGuestMemory(1968, 100, 1800, 1500)
	small.SetGuestMemory(1968, 100, 1000, 800)
	f.mem.anonByPid = map[int][]int{101: {1700}, 102: {1700, 1700, 900}}
	f.mem.avail = []int{400}
	big.Refuse("PATCH /balloon", 400, `{"fault_message":"gone"}`)
	logs := captureLog(t)
	ReclaimOnce(f.m, ctx)
	assert.Equal(t, []string{`{"amount_mib":744}`, `{"amount_mib":0}`}, balloonPatches(small))
	assert.Contains(t, logs.String(), `level=WARN msg="reclaim memory: squeeze" workspace=`+f.mustGet(t, 1000, "big").ID+` name=big`)
	assert.NotContains(t, logs.String(), `msg="reclaimed memory" workspace=`+f.mustGet(t, 1000, "big").ID)
}

func TestReclaimOnceLogsOnlyFreedMemory(t *testing.T) {
	f, big, _ := reclaimPair(t, 1000)
	big.SetGuestMemory(1968, 100, 1800, 1500)
	f.mem.anonByPid = map[int][]int{101: {1700}, 102: {0}} // the host figure never falls
	f.mem.avail = []int{400}
	logs := captureLog(t)
	ReclaimOnce(f.m, ctx)
	assert.Len(t, balloonPatches(big), 2, "the balloon was patched")
	assert.NotContains(t, logs.String(), `msg="reclaimed memory"`, logs.String())
}

func TestReclaimOnceSkipsARowThatStopped(t *testing.T) {
	f, big, small := reclaimPair(t, 1000)
	big.SetGuestMemory(1968, 100, 1800, 1500)
	small.SetGuestMemory(1968, 100, 1000, 800)
	f.mem.anonByPid = map[int][]int{101: {1700}, 102: {1700, 1700, 900}}
	f.mem.avail = []int{400}
	bigID := f.mustGet(t, 1000, "big").ID
	var once sync.Once
	big.Hook("GET /balloon/statistics", func() {
		// The ranking measure: big stops before its squeeze.
		once.Do(func() { assert.NoError(t, f.st.SetState(ctx, bigID, store.StateStopped, "")) })
	})
	logs := captureLog(t)
	ReclaimOnce(f.m, ctx)
	assert.Empty(t, balloonPatches(big))
	assert.Equal(t, []string{`{"amount_mib":744}`, `{"amount_mib":0}`}, balloonPatches(small), "the pass goes on")
	assert.NotContains(t, logs.String(), "level=WARN", logs.String())
}

func TestReclaimOnceSkipsASettledSqueeze(t *testing.T) {
	f, big, _ := reclaimPair(t, 1000)
	big.SetGuestMemory(1968, 100, 1800, 1500)
	big.StallBalloon(100)
	f.mem.anonByPid = map[int][]int{101: {1700}, 102: {0}}
	f.mem.avail = []int{400}
	settled := make(chan struct{})
	var once sync.Once
	big.Hook("PATCH /balloon", func() {
		// An action settles the squeeze during its inflation.
		once.Do(func() { go func() { f.m.SettleSqueeze(1000, "big"); close(settled) }() })
	})
	logs := captureLog(t)
	ReclaimOnce(f.m, ctx)
	<-settled
	assert.Equal(t, []string{`{"amount_mib":1544}`, `{"amount_mib":0}`}, balloonPatches(big))
	assert.NotContains(t, logs.String(), "level=WARN", logs.String())
}

func TestReclaimOnceSkipsARowThatWentDuringItsMeasure(t *testing.T) {
	for _, c := range []struct {
		name  string
		act   func(t *testing.T, f *fixture, id string)
		warns bool
	}{
		{"removed", func(t *testing.T, f *fixture, id string) { assert.NoError(t, f.st.Delete(ctx, id)) }, false},
		{"stopped", func(t *testing.T, f *fixture, id string) {
			assert.NoError(t, f.st.SetState(ctx, id, store.StateStopped, ""))
		}, false},
		{"still running", func(*testing.T, *fixture, string) {}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, big, small := reclaimPair(t, 1000)
			small.SetGuestMemory(1968, 100, 1000, 800)
			f.mem.anonByPid = map[int][]int{101: {1700}, 102: {1700, 1700, 900}}
			f.mem.avail = []int{400}
			bigID := f.mustGet(t, 1000, "big").ID
			big.Refuse("GET /balloon/statistics", 500, "")
			var once sync.Once
			big.Hook("GET /balloon/statistics", func() { once.Do(func() { c.act(t, f, bigID) }) })
			logs := captureLog(t)
			ReclaimOnce(f.m, ctx)
			assert.Equal(t, []string{`{"amount_mib":744}`, `{"amount_mib":0}`}, balloonPatches(small), "the pass goes on")
			if c.warns {
				assert.Contains(t, logs.String(), `level=WARN msg="reclaim memory: measure" workspace=`+bigID+` name=big`)
			} else {
				assert.NotContains(t, logs.String(), "level=WARN", logs.String())
			}
		})
	}
}

func TestReclaimOnceForgetsGoneWorkspaces(t *testing.T) {
	f, big, _ := reclaimPair(t, 1000)
	big.SetGuestMemory(1968, 100, 1800, 1500)
	f.mem.anonByPid = map[int][]int{101: {1700}, 102: {0}}
	f.mem.avail = []int{400}
	MarkSqueezed(f.m, "gone")
	ReclaimOnce(f.m, ctx)
	assert.Equal(t, []string{f.mustGet(t, 1000, "big").ID}, SqueezedIDs(f.m))
}

func TestReclaimLoopSqueezesUntilCancelled(t *testing.T) {
	f, big, _ := reclaimPair(t, 1000)
	ShortenReclaimInterval(t, 5*time.Millisecond)
	big.SetGuestMemory(1968, 100, 1800, 1500)
	f.mem.anonByPid = map[int][]int{101: {1700}, 102: {0}}
	f.mem.avail = []int{400}
	lctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { f.m.ReclaimLoop(lctx); close(done) }()
	require.Eventually(t, func() bool { return len(balloonPatches(big)) == 2 }, 5*time.Second, 5*time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop must return once its context ends")
	}
	assert.Len(t, balloonPatches(big), 2, "the rest holds between passes")
}

func TestReclaimLoopOff(t *testing.T) {
	f := reclaimFixture(t) // ReclaimBelowMiB is 0
	ShortenReclaimInterval(t, 5*time.Millisecond)
	f.rec.SetGuestMemory(1968, 100, 1800, 1500)
	f.mem.anon = []int{1700}
	f.mem.avail = []int{0} // short, were the loop on
	id := f.mustGet(t, 1000, "demo").ID
	lctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { f.m.ReclaimLoop(lctx); close(done) }()
	for range 2 { // pass after pass, it only retries releases
		MarkUnreleased(f.m, id)
		require.Eventually(t, func() bool { return len(UnreleasedIDs(f.m)) == 0 }, 5*time.Second, 5*time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop must return once its context ends")
	}
	assert.Equal(t, []string{`{"amount_mib":0}`, `{"amount_mib":0}`}, balloonPatches(f.rec), "no squeeze")
}
