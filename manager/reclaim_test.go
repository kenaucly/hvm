package manager_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/kenaucly/hvm/api"
	. "github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm/fcapi"
	"github.com/kenaucly/hvm/vmm/fcapi/fcapitest"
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
	require.ErrorIs(t, <-done, context.Canceled)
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
	require.ErrorIs(t, <-done, context.Canceled)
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
	require.ErrorIs(t, <-done, context.Canceled)
	bodies := balloonPatches(f.rec)
	assert.Equal(t, `{"amount_mib":0}`, bodies[len(bodies)-1])
	assert.Less(t, lastIndex(f.rec.Lines(), "PATCH /balloon"), slices.Index(f.rec.Lines(), "PATCH /vm"))
}

func TestSuspendWithoutSqueezeSendsNoBalloonPatch(t *testing.T) {
	f := reclaimFixture(t)
	f.suspend(t, f.mustGet(t, 1000, "demo"))
	assert.Empty(t, balloonPatches(f.rec))
}
