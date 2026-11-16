# Phase 8a: memory reclaim through a balloon device Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every VM boots with a virtio balloon whose free page reporting returns freed guest memory to the host by itself, and a squeeze, run by `hvm reclaim NAME` or by hvmd when the host's available memory falls below `--reclaim-below-mib`, returns the guest's cold file cache.

**Architecture:** Ten tasks, each green on its own, bottom up: the balloon calls in `vmm/fcapi` with a balloon model in `fcapitest`; the device at boot in `vmm`, migration 13 in `store` and the boot that records it in `manager`; the host memory readers in a new `internal/hostmem` behind two seams of `manager.Config`; the squeeze and `Manager.Reclaim`; the settle in `Suspend` and `TakeSnapshot` with the two backstops; the loop and hvmd's flag; the `memory` object of `hvm inspect`; the route, client call and command; the docs with smoke checks 105 to 110; the host checks. A squeeze never takes the workspace lock: it registers itself beside the lock, under the same mutex, so an action never fails `busy` because of one.

**Tech Stack:** Go 1.24, no new dependency; testify; `run.Fake` and the `manager` fixture with `seqRunner`, `fcapitest.NewMachine` and `guesttest`; the stub server of `cmd/hvm`'s tests.

**Spec:** `docs/superpowers/specs/2026-11-16-phase8a-memory-reclaim-design.md`. Details decided here and not in the spec:

- The route is `POST /v1/workspaces/{name}/reclaim`, under the `/v1` prefix every route has.
- A state error prints with its sentinel, as every state error does: `hvm: wrong workspace state: workspace is stopped`, and for a VM without the device `hvm: wrong workspace state: no balloon device: stop and start NAME`.
- The answer is `api.Reclaim{Name, FreedMiB, Reclaimed}`; `Reclaimed` false is the spec's "nothing to reclaim".
- `PUT /balloon` is the last configuration call, directly before `PUT /actions`.
- The readers live in `internal/hostmem`; hvmd resolves the unset flag to 15% of `MemTotal` in `cmd/hvmd`, so `manager.Config.ReclaimBelowMiB` is always concrete, 0 meaning off.
- A squeeze polls the statistics every 200 ms, and the patch back to 0 runs under `configureTimeout` on a context detached with `context.WithoutCancel`.
- The loop's log line is `reclaimed memory` with `workspace`, `name`, `freed_mib` and `host_available_mib`.
- The VM's pid is `vmunit.GetStatus(...).MainPID`, one `systemctl show` per squeeze and per `hvm inspect` of a running workspace.

## Global Constraints

- Exact texts: the command `hvm reclaim NAME`; its outputs `reclaimed N MiB from NAME` and `nothing to reclaim from NAME`; the flag `--reclaim-below-mib` and its error `--reclaim-below-mib must be at least -1`; the column `balloon`; the JSON fields `name`, `freed_mib`, `reclaimed`, `memory`, `host_mib`, `balloon`, `guest_total_mib`, `guest_available_mib`, `guest_cache_mib`, `guest_free_mib`; the error `no balloon device: stop and start NAME` wrapped in `manager.ErrState`; the log message `reclaimed memory`.
- The device, verbatim: `{"amount_mib":0,"deflate_on_oom":true,"stats_polling_interval_s":1,"free_page_reporting":true}`. There is no switch for it.
- The figures, as constants: reserve `max(128, memory_mib/8)` MiB; nothing to reclaim under 64 MiB of target or of expected gain; inflation bounded at 10 s; the loop wakes every 5 s; a squeezed workspace rests 60 s; the unset threshold is 15% of the host's `MemTotal`.
- The target is `min(available, memory_mib) - reserve`; the expected gain is `host - (memory_mib - target)`; the host figure is `RssAnon` of the unit's main process. The row's `memory_mib` bounds every request, never the guest's statistics.
- The balloon is patched back to 0 on every path out of a squeeze that patched it.
- Migration 13 is the thirteenth entry of `store.migrations`; the migration tests assert `len(migrations)`.
- The guest agent and `wire.Protocol` do not change.
- Messages lower-case, no parentheses, no em-dashes anywhere in code, docs or comments; doc comments and README prose wrap at about 80 columns.
- Tests never name a real absolute path, even as a negative case: every path a test touches is under `t.TempDir()`, and no test reads `/proc`. The suite runs as root on the development host.
- All tests pass without root, KVM or Docker and with `-race`; `go build ./... && go vet ./... && test -z "$(gofmt -l .)"` passes at every commit. Smoke checks are appended, never renumbered.
- Branch `phase-8a-memory-reclaim` off `main` in the main checkout, never a worktree; it exists and holds the spec. Every commit message ends with the two lines `Co-Authored-By: Claude Fable 5.2 <noreply@anthropic.com>` and `Claude-Session: https://claude.ai/code/session_01UryA54ef8ZXzUH5H5sH9wb`.

## Review Focus

1. hvmd shut down or its request cancelled in the middle of an inflation must still send the patch back to 0, and a hvmd that died before it must reset the balloon when it adopts the VM. Tests in Task 4 (`TestReclaimReleasesWhenCallerGoesAway`) and Task 5 (`TestReconcileResetsBalloon`).
2. A guest that reports nonsense, available memory above its `memory_mib` or no statistics at all, must never be asked for more than `memory_mib` less the reserve, and a guest without the driver is left alone. Test in Task 4 (`TestPlanSqueeze`).
3. `hvm suspend` while hvmd squeezes the same workspace must succeed, not fail `busy`, and must pause only after the balloon was patched to 0. Test in Task 5 (`TestSuspendSettlesSqueeze`).
4. A host that stays under the threshold because its guests really use their memory must not have the loop squeeze the same guest again inside 60 s, nor squeeze one with nothing to give. Test in Task 6 (`TestReclaimOnceRests`).
5. A VM that stops or dies during a squeeze must end the squeeze with an error, release its registration so a later action does not wait for ever, and leave the loop going for the other workspaces. Tests in Task 4 (`TestReclaimFirecrackerError`) and Task 6 (`TestReclaimOnceGoesOnAfterFailure`).
6. A workspace booted or suspended before this phase, `balloon` 0, must get no balloon call at all: not from the loop, not from a resume, not from `Reconcile`, and `hvm reclaim` must say what to do. Tests in Tasks 4, 5 and 6.

---

### Task 1: the balloon calls and a balloon model (`vmm/fcapi`, `vmm/fcapi/fcapitest`)

**Files:**
- Modify: `vmm/fcapi/client.go`
- Modify: `vmm/fcapi/fcapitest/machine.go`, `vmm/fcapi/fcapitest/recorder.go` (the `Server` fields)
- Test: `vmm/fcapi/client_test.go`

**Interfaces:**
- Produces, in `fcapi`:
  - `type Balloon struct { AmountMiB int; DeflateOnOOM bool; StatsPollingIntervalS int; FreePageReporting bool }` with the JSON names `amount_mib`, `deflate_on_oom`, `stats_polling_interval_s`, `free_page_reporting`, none `omitempty`.
  - `type BalloonStats struct { TargetMiB, ActualMiB int; FreeMemory, TotalMemory, AvailableMemory, DiskCaches uint64 }` with the JSON names `target_mib`, `actual_mib`, `free_memory`, `total_memory`, `available_memory`, `disk_caches`; the four memory figures are bytes. Methods `FreeMiB()`, `TotalMiB()`, `AvailableMiB()`, `CachesMiB() int`.
  - `func (c *Client) PutBalloon(ctx context.Context, b Balloon) error` (`PUT /balloon`), `func (c *Client) PatchBalloon(ctx context.Context, amountMiB int) error` (`PATCH /balloon` with `{"amount_mib":N}`), `func (c *Client) GetBalloonStats(ctx context.Context) (BalloonStats, error)` (`GET /balloon/statistics`), errors wrapped as `GetInstanceInfo` wraps its own.
- Produces, in `fcapitest`, on a `Server` from `NewMachine`:
  - `PUT /balloon` installs the balloon with the body's `amount_mib` as target while the state is "Not started", and answers 400 `fault` after the start. It counts in `configures`.
  - `PATCH /balloon` sets the target; `GET /balloon/statistics` answers the target, the actual size, which is the target or the stall limit when lower, and the guest figures. Both answer 400 `fault` without an installed balloon.
  - `func (s *Server) SetGuestMemory(totalMiB, freeMiB, availableMiB, cachesMiB int)`: the guest figures, all 0 until set.
  - `func (s *Server) StallBalloon(maxMiB int)`: the actual size never passes `maxMiB`.
  - `func (s *Server) BalloonTarget() (mib int, installed bool)`.

- [ ] **Step 1: Write the failing tests** in `vmm/fcapi/client_test.go`

```go
func TestBalloonCalls(t *testing.T) {
	srv := fcapitest.NewMachine(t)
	c := fcapi.New(srv.Socket)
	require.NoError(t, c.PutBalloon(ctx, fcapi.Balloon{DeflateOnOOM: true, StatsPollingIntervalS: 1, FreePageReporting: true}))
	assert.Equal(t, "PUT /balloon", srv.Last().Line())
	assert.JSONEq(t, `{"amount_mib":0,"deflate_on_oom":true,"stats_polling_interval_s":1,"free_page_reporting":true}`, srv.Last().Body)
	assert.True(t, srv.Configured())
	require.NoError(t, c.Start(ctx))
	srv.SetGuestMemory(3939, 980, 3627, 2809)
	require.NoError(t, c.PatchBalloon(ctx, 3115))
	assert.Equal(t, "PATCH /balloon", srv.Last().Line())
	assert.JSONEq(t, `{"amount_mib":3115}`, srv.Last().Body)
	st, err := c.GetBalloonStats(ctx)
	require.NoError(t, err)
	assert.Equal(t, fcapi.BalloonStats{TargetMiB: 3115, ActualMiB: 3115, FreeMemory: 980 << 20,
		TotalMemory: 3939 << 20, AvailableMemory: 3627 << 20, DiskCaches: 2809 << 20}, st)
	assert.Equal(t, []int{980, 3939, 3627, 2809}, []int{st.FreeMiB(), st.TotalMiB(), st.AvailableMiB(), st.CachesMiB()})
	mib, installed := srv.BalloonTarget()
	assert.Equal(t, 3115, mib)
	assert.True(t, installed)
}

func TestBalloonCallsWithoutDevice(t *testing.T) {
	srv := fcapitest.NewMachine(t)
	c := fcapi.New(srv.Socket)
	require.NoError(t, c.Start(ctx))
	var apiErr *fcapi.APIError
	require.ErrorAs(t, c.PatchBalloon(ctx, 1), &apiErr)
	assert.Equal(t, 400, apiErr.Status)
	_, err := c.GetBalloonStats(ctx)
	require.ErrorAs(t, err, &apiErr)
	require.ErrorAs(t, c.PutBalloon(ctx, fcapi.Balloon{}), &apiErr, "no balloon after the start")
}

func TestMachineBalloonStalls(t *testing.T) {
	srv := fcapitest.NewMachine(t)
	c := fcapi.New(srv.Socket)
	require.NoError(t, c.PutBalloon(ctx, fcapi.Balloon{}))
	require.NoError(t, c.Start(ctx))
	srv.StallBalloon(1000)
	require.NoError(t, c.PatchBalloon(ctx, 3115))
	st, err := c.GetBalloonStats(ctx)
	require.NoError(t, err)
	assert.Equal(t, []int{3115, 1000}, []int{st.TargetMiB, st.ActualMiB})
}
```

- [ ] **Step 2: Run** `go test ./vmm/fcapi/ -run 'Balloon' -v`. Expected: FAIL, `c.PutBalloon undefined`.
- [ ] **Step 3: Implement** the types and calls in `client.go` and the balloon model in `machine.go`, its state in new `Server` fields guarded by `s.mu`.
- [ ] **Step 4: Run** `go test -race ./vmm/...`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(fcapi): the balloon calls and a balloon in the fake machine`.

---

### Task 2: the device at every boot (`vmm`, `store`, `manager`)

**Files:**
- Modify: `vmm/configure.go`
- Modify: `store/schema.go`, `store/store.go` (`Workspace`, `columns`, the scan, a setter)
- Modify: `manager/start.go` (`boot`)
- Test: `vmm/configure_test.go`, `store/store_test.go`, `manager/start_test.go`, and every test that pins the configure sequence (`manager/start_test.go:62`)

**Interfaces:**
- Consumes: `fcapi.Balloon`, `(*fcapi.Client).PutBalloon` from Task 1.
- Produces:
  - `var vmm.Balloon = fcapi.Balloon{AmountMiB: 0, DeflateOnOOM: true, StatsPollingIntervalS: 1, FreePageReporting: true}`; `vmm.Configure` puts it after the vsock and directly before `api.Start`, always.
  - Migration 13: `ALTER TABLE workspaces ADD COLUMN balloon INTEGER NOT NULL DEFAULT 0;`
  - `store.Workspace.Balloon bool`, read by every query; `func (s *Store) SetBalloon(ctx context.Context, id string, balloon bool) error`, written as `SetCreatePending` writes its column. `Create` and `UpdateSpec` never write it.
  - `Manager.boot` calls `SetBalloon(ctx, w.ID, true)` once `Configure` returned nil; a failed write fails the boot as `configure: <error>`. `resume` does not touch the column.

- [ ] **Step 1: Write the failing tests**

In `vmm/configure_test.go`, the three pinned sequences gain `"PUT /balloon"` directly before `"PUT /actions"`, and `TestConfigureOrder` adds:

```go
	assert.JSONEq(t, `{"amount_mib":0,"deflate_on_oom":true,"stats_polling_interval_s":1,"free_page_reporting":true}`, srv.At(5).Body)
	assert.JSONEq(t, `{"action_type":"InstanceStart"}`, srv.At(6).Body)
```

In `store/store_test.go`, after the pattern of `TestMigrationAddsSnapshot`: `TestMigrationAddsBalloon` opens a database migrated to 12 holding one row, reopens it, and asserts the schema version is `len(migrations)`, which is 13, and the row's `Balloon` false; `TestSetBalloon` asserts a created row reads `Balloon` false, true after `SetBalloon(ctx, id, true)`, and that `UpdateSpec` leaves it true.

In `manager/start_test.go`, the sequence at line 62 becomes seven lines ending `"PUT /vsock", "PUT /balloon", "PUT /actions"`, and:

```go
func TestStartRecordsBalloon(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	assert.False(t, storeRow(t, f, w.ID).Balloon)
	w = f.running(t, 1000, "demo2")
	assert.True(t, storeRow(t, f, w.ID).Balloon)
}

func TestResumeLeavesBalloonColumn(t *testing.T) {
	f := newFixture(t)
	w := f.suspended(t, 1000, "demo")
	require.NoError(t, f.st.SetBalloon(ctx, w.ID, false)) // as a row suspended before 8a
	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	assert.False(t, storeRow(t, f, w.ID).Balloon)
}
```

- [ ] **Step 2: Run** `go test ./vmm/ ./store/ ./manager/ -run 'Configure|Balloon|StartHappyPath' -v`. Expected: FAIL on the sequences and on `Balloon` undefined.
- [ ] **Step 3: Implement** the put in `Configure`, migration 13 with the field, scan and setter, and the write in `boot`.
- [ ] **Step 4: Run** `go test -race ./vmm/... ./store/ ./manager/`. Expected: PASS, after fixing any other test that pinned the old sequence.
- [ ] **Step 5: Commit** `feat(vmm,store,manager): a balloon with free page reporting on every boot, recorded on the row`.

---

### Task 3: host memory readers behind two seams (`internal/hostmem`, `manager`)

**Files:**
- Create: `internal/hostmem/hostmem.go`, `internal/hostmem/hostmem_test.go`
- Modify: `manager/manager.go` (`Config`, `New`), `manager/manager_test.go` (the fixture)

**Interfaces:**
- Produces, in `hostmem`:
  - `const MeminfoPath = "/proc/meminfo"`; `func StatusPath(pid int) string` returning `/proc/<pid>/status`.
  - `func Meminfo(path string) (totalMiB, availableMiB int, err error)`: `MemTotal` and `MemAvailable` of a meminfo file, kB rounded down to MiB; a missing field fails as `meminfo: no MemAvailable` or `meminfo: no MemTotal`.
  - `func RssAnon(path string) (mib int, err error)`: `RssAnon` of a process status file, kB rounded down to MiB; a missing field fails as `status: no RssAnon`.
- Produces, in `manager.Config`:
  - `HostMemory func() (totalMiB, availableMiB int, err error)`; nil means `hostmem.Meminfo(hostmem.MeminfoPath)`.
  - `ProcessMemory func(pid int) (anonMiB int, err error)`; nil means `hostmem.RssAnon(hostmem.StatusPath(pid))`; a pid of 0 fails as `unit has no main process` before the seam is called.
  - `ReclaimBelowMiB int`: the loop's threshold, 0 for off.
- Produces, in the test fixture: `f.mem *fakeMem`, wired into both seams by `newFixtureWithRecorder`:

```go
// fakeMem scripts the host's memory for a fixture. avail and anon are
// sequences whose last entry repeats; an empty one answers 1 << 20 and 0.
type fakeMem struct {
	mu    sync.Mutex
	total int
	avail []int // successive HostMemory answers, MiB
	anon  []int // successive ProcessMemory answers, MiB
	pids  []int // every pid ProcessMemory was asked about
}
```

- [ ] **Step 1: Write the failing tests** in `internal/hostmem/hostmem_test.go`, each file written under `t.TempDir()`

```go
func TestMeminfo(t *testing.T) {
	p := write(t, "MemTotal:        7032320 kB\nMemFree:          138240 kB\nMemAvailable:    2246656 kB\n")
	total, avail, err := hostmem.Meminfo(p)
	require.NoError(t, err)
	assert.Equal(t, []int{6867, 2194}, []int{total, avail})
	_, _, err = hostmem.Meminfo(write(t, "MemTotal: 1024 kB\n"))
	assert.EqualError(t, err, "meminfo: no MemAvailable")
	_, _, err = hostmem.Meminfo(filepath.Join(t.TempDir(), "absent"))
	assert.ErrorIs(t, err, fs.ErrNotExist)
}

func TestRssAnon(t *testing.T) {
	p := write(t, "Name:\tfirecracker\nVmRSS:\t  263220 kB\nRssAnon:\t  260744 kB\nRssFile:\t    2460 kB\n")
	mib, err := hostmem.RssAnon(p)
	require.NoError(t, err)
	assert.Equal(t, 254, mib)
	_, err = hostmem.RssAnon(write(t, "Name:\tx\n"))
	assert.EqualError(t, err, "status: no RssAnon")
}

func TestStatusPath(t *testing.T) { assert.Equal(t, "/proc/42/status", hostmem.StatusPath(42)) }
```

- [ ] **Step 2: Run** `go test ./internal/hostmem/ -v`. Expected: FAIL, the package does not build.
- [ ] **Step 3: Implement** the package, the three `Config` fields with their defaults in `New`, and `fakeMem` with the fixture wiring.
- [ ] **Step 4: Run** `go test -race ./internal/hostmem/ ./manager/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(hostmem,manager): readers of the host's and a process's memory behind config seams`.

---

### Task 4: the squeeze and `Manager.Reclaim` (`api`, `manager`)

**Files:**
- Create: `manager/reclaim.go`, `manager/reclaim_test.go`
- Modify: `api/api.go`, `manager/manager.go` (the `Manager` fields, `New`), `manager/export_test.go`

**Interfaces:**
- Consumes: Task 1's calls, `store.Workspace.Balloon`, the seams of Task 3, `m.runningWorkspace`, `m.held`, `vmunit.GetStatus`, `configureTimeout`.
- Produces:
  - `type api.Reclaim struct { Name string; FreedMiB int; Reclaimed bool }` with the JSON names `name`, `freed_mib`, `reclaimed`.
  - `func (m *Manager) Reclaim(ctx context.Context, ownerUID int, name string) (api.Reclaim, error)`.
  - `func planSqueeze(memoryMiB, hostMiB int, st fcapi.BalloonStats) (targetMiB, gainMiB int)`: `(0, 0)` when `st.TotalMemory` is 0; else reserve `max(128, memoryMiB/8)`, target `min(st.AvailableMiB(), memoryMiB) - reserve`, gain `hostMiB - (memoryMiB - target)`. Exported to tests as `PlanSqueeze`.
  - `func (m *Manager) measure(ctx context.Context, w store.Workspace) (client *fcapi.Client, pid, hostMiB, targetMiB, gainMiB int, err error)`: the unit's `MainPID`, `ProcessMemory`, `GetBalloonStats`, `planSqueeze`.
  - `func (m *Manager) squeeze(ctx context.Context, w store.Workspace, wait bool) (freedMiB int, reclaimed bool, err error)`: the spec's six steps. It registers `w` in `m.squeezes`, keyed as `m.busy` is and under `m.mu`; when an action holds the workspace it fails with `ErrBusy` without a Firecracker call; when another squeeze is registered it waits for that one and then runs when `wait`, else fails with `ErrBusy`. It records the end time in `m.squeezed[w.ID]` whenever it patched the balloon, and always removes its registration.
  - `func (m *Manager) settleSqueeze(ownerUID int, name string)`: cancels a registered squeeze and returns once it has gone; a no-op without one. Used by Task 5.
  - `var reclaimInflateTimeout = 10 * time.Second`, `var reclaimPoll = 200 * time.Millisecond`, `var reclaimRest = 60 * time.Second`, `const reclaimMinMiB = 64`; `ShortenReclaimTimings(t testing.TB, inflate, poll, rest time.Duration)` in `export_test.go`.
- `Reclaim` checks, in order: `runningWorkspace`, so `ErrState` for a row that is not running and `ErrBusy` for a held one; a row with `Balloon` false fails with `fmt.Errorf("%w: no balloon device: stop and start %s", ErrState, name)`; then `squeeze(ctx, w, true)`.

- [ ] **Step 1: Write the failing tests** in `manager/reclaim_test.go`. `reclaimFixture(t)` is `newFixtureWithRecorder(t, fcapitest.NewMachine(t))` with `demo` of owner 1000 running at the default 2048 MiB; `balloonPatches(rec)` returns the bodies of the `PATCH /balloon` requests in order.

```go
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
```

`f.mustGet(t, owner, name)` is a fixture helper added with the tests that returns the workspace through `f.m.List`, which never reads memory, so it consumes none of `f.mem`'s answers; `SettleSqueeze` is an `export_test.go` wrapper of `settleSqueeze`.

- [ ] **Step 2: Run** `go test ./manager/ -run 'Reclaim|PlanSqueeze' -v`. Expected: FAIL, `PlanSqueeze` and `Reclaim` undefined.
- [ ] **Step 3: Implement** `api.Reclaim`, the registry fields, and `reclaim.go`. The one algorithm the tests do not fix, the registration:

```go
// under m.mu, in this order:
//   m.busy[key]            -> ErrBusy, nothing registered
//   m.squeezes[key] != nil -> not wait: ErrBusy; wait: unlock, wait for its
//                             done channel or ctx, then start again
//   else                   -> register {cancel, done} and go on
// the squeeze's context is the caller's with that cancel; the patch back to
// 0 uses context.WithoutCancel(ctx) under configureTimeout.
```

- [ ] **Step 4: Run** `go test -race ./manager/ ./api/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(manager,api): the squeeze and Manager.Reclaim`.

---

### Task 5: the settle before a pause and the two backstops (`manager`)

**Files:**
- Modify: `manager/suspend.go` (`Suspend`), `manager/snapshot.go` (`TakeSnapshot`), `manager/reconcile.go` (`adopt`), `manager/start.go` (`resume`), `manager/reclaim.go`
- Test: `manager/reclaim_test.go`, `manager/reconcile_test.go`, `manager/start_test.go`

**Interfaces:**
- Consumes: `m.settleSqueeze`, `(*fcapi.Client).PatchBalloon`, `store.Workspace.Balloon`.
- Produces:
  - `Suspend` calls `m.settleSqueeze(ownerUID, name)` after it has the lock and found the row running, before `reserveSnapshot`. `TakeSnapshot` calls it for a running row before it records `snapshotting`.
  - `func (m *Manager) resetBalloon(ctx context.Context, w store.Workspace)`: for a row with `Balloon` set, `PatchBalloon(ctx, 0)` under `configureTimeout`, a failure logged as a warning `reset balloon` with the workspace id and never returned; nothing at all for a row without. `adopt` calls it after it recorded the row running; `resume` calls it after a snapshot load that returned nil, before the agent wait.

- [ ] **Step 1: Write the failing tests**

```go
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
	assert.Less(t, slices.LastIndex(f.rec.Lines(), "PATCH /balloon"), slices.Index(f.rec.Lines(), "PATCH /vm"))
}

func TestSuspendWithoutSqueezeSendsNoBalloonPatch(t *testing.T) {
	f := reclaimFixture(t)
	f.suspend(t, f.mustGet(t, 1000, "demo"))
	assert.Empty(t, balloonPatches(f.rec))
}
```

In `manager/reconcile_test.go`, `TestReconcileResetsBalloon`: two running workspaces on `newFixture`, the second with `SetBalloon(false)`; a new `Manager` over the same store runs `Reconcile` with both units active; exactly one `PATCH /balloon` with `{"amount_mib":0}` was received, and with `f.rec.Refuse("PATCH /balloon", 400, "")` `Reconcile` still returns nil and both rows are running.

In `manager/start_test.go`, `TestResumeResetsBalloon`: on `newFixture`, a suspended workspace started again shows `PATCH /balloon` with `{"amount_mib":0}` after `PUT /snapshot/load`; with `SetBalloon(false)` before the start no `PATCH /balloon` is sent; with the patch refused 400 the start still succeeds.

- [ ] **Step 2: Run** `go test ./manager/ -run 'Settles|ResetsBalloon|WithoutSqueeze' -v`. Expected: FAIL, the suspend fails `busy` or pauses with the balloon inflated, and no reset is sent.
- [ ] **Step 3: Implement** the two settle calls, `resetBalloon` and its two callers.
- [ ] **Step 4: Run** `go test -race ./manager/`. Expected: PASS, after adding the reset to any resume or reconcile test that pins its request lines.
- [ ] **Step 5: Commit** `feat(manager): a pause waits for a squeeze to release the balloon; adopt and resume reset it`.

---

### Task 6: reclaim when the host runs short (`manager`, `cmd/hvmd`)

**Files:**
- Modify: `manager/reclaim.go`, `manager/export_test.go`
- Modify: `cmd/hvmd/main.go`
- Test: `manager/reclaim_test.go`, `cmd/hvmd/main_test.go`

**Interfaces:**
- Consumes: `m.measure`, `m.squeeze(ctx, w, false)`, `Config.HostMemory`, `Config.ReclaimBelowMiB`, `m.squeezed`, `reclaimRest`, `hostmem.Meminfo`.
- Produces:
  - `var reclaimInterval = 5 * time.Second`.
  - `func (m *Manager) ReclaimLoop(ctx context.Context)`: returns at once when `ReclaimBelowMiB` is 0, else calls `reclaimOnce` every `reclaimInterval` until `ctx` is done.
  - `func (m *Manager) reclaimOnce(ctx context.Context)`, exported to tests as `ReclaimOnce`: nothing when `HostMemory` answers at or above the threshold; else the rows of every owner that are `running`, have `Balloon`, are not held and ended their last squeeze more than `reclaimRest` ago are measured, those with target and gain of at least 64 MiB are sorted by gain, largest first, and squeezed in that order, `HostMemory` read after each and the pass ending once it is at or above the threshold. A squeeze that reclaimed logs `slog.Info("reclaimed memory", "workspace", w.ID, "name", w.Name, "freed_mib", n, "host_available_mib", avail)`; a failed measure or squeeze logs a warning and the pass goes on; `ErrBusy` from a squeeze is skipped silently.
  - hvmd: `--reclaim-below-mib` into `config.reclaimBelowMiB`, default -1, help text `squeeze guests' file cache while the host's available memory is below this many MiB (unset: 15% of the host's memory; 0: never)`; a value below -1 fails `parseFlags` with `--reclaim-below-mib must be at least -1`. `func reclaimThreshold(flag, hostTotalMiB int) int` returns `hostTotalMiB * 15 / 100` for -1, else `flag`. `run` reads `hostmem.Meminfo(hostmem.MeminfoPath)` only when the flag is -1, failing startup as `read host memory: <error>`, sets `Config.ReclaimBelowMiB`, logs `slog.Info("memory reclaim", "below_mib", n)`, and starts `ReclaimLoop` beside `Watch` on the same context, joined before the store closes.

- [ ] **Step 1: Write the failing tests**

`reclaimPair(t, belowMiB)` returns a fixture with `ReclaimBelowMiB` set, whose `Config.APISocket` picks one of two `fcapitest.NewMachine` servers by the workspace id in the jail's path, with `big` of owner 1000 and `small` of owner 1001 running at 2048 MiB, and the two servers. Its runner answers `systemctl show` with `MainPID=101` for `big`'s unit and `MainPID=102` for `small`'s, and `fakeMem` gains `anonByPid map[int][]int`, successive answers per pid with the last repeating, consulted before `anon`. A pass measures a workspace once to rank it and the squeeze measures it again, so a squeezed workspace's sequence is read three times.

```go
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
	ReclaimOnce(f.m, ctx)
	assert.Equal(t, []string{`{"amount_mib":1544}`, `{"amount_mib":0}`}, balloonPatches(big))
	assert.Empty(t, balloonPatches(small))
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
	ReclaimOnce(f.m, ctx)
	assert.Equal(t, []string{`{"amount_mib":744}`, `{"amount_mib":0}`}, balloonPatches(small))
}

func TestReclaimLoopOff(t *testing.T) {
	f := newFixture(t) // ReclaimBelowMiB is 0
	done := make(chan struct{})
	go func() { f.m.ReclaimLoop(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("a loop that is off must return at once")
	}
}
```

In `cmd/hvmd/main_test.go`: the default `reclaimBelowMiB` is -1; `--reclaim-below-mib 0` and `2048` parse; `--reclaim-below-mib -2` fails with `--reclaim-below-mib must be at least -1`; `reclaimThreshold(-1, 6867)` is 1030, `reclaimThreshold(0, 6867)` is 0, `reclaimThreshold(2048, 6867)` is 2048.

- [ ] **Step 2: Run** `go test ./manager/ ./cmd/hvmd/ -run 'ReclaimOnce|ReclaimLoop|reclaim|Flags' -v`. Expected: FAIL, `ReclaimOnce` undefined.
- [ ] **Step 3: Implement** the pass, the loop, the flag and the wiring in `run`.
- [ ] **Step 4: Run** `go test -race ./manager/ ./cmd/hvmd/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(manager,hvmd): squeeze guests while the host's available memory is under --reclaim-below-mib`.

---

### Task 7: the `memory` object of `hvm inspect` (`api`, `manager`)

**Files:**
- Modify: `api/api.go` (`Workspace`), `manager/manager.go` (`Get`), `manager/reclaim.go`
- Test: `manager/reclaim_test.go`, `api/api_test.go`

**Interfaces:**
- Consumes: `vmunit.GetStatus`, `Config.ProcessMemory`, `GetBalloonStats`, `api.Int`.
- Produces:
  - `type api.Memory struct { HostMiB int; Balloon bool; GuestTotalMiB, GuestAvailableMiB, GuestCacheMiB, GuestFreeMiB *int }` with the JSON names `host_mib`, `balloon`, and `guest_total_mib`, `guest_available_mib`, `guest_cache_mib`, `guest_free_mib`, the four `omitempty`.
  - `api.Workspace.Memory *Memory` (`json:"memory,omitempty"`).
  - `func (m *Manager) memoryOf(ctx context.Context, w store.Workspace) *api.Memory`: nil for a row that is not running; nil, with a warning `read memory` logged, when the pid, `ProcessMemory` or, for a row with `Balloon`, the statistics cannot be read; the four guest figures only for a row with `Balloon`. `Get` sets it after `toAPI`; `List` never does.

- [ ] **Step 1: Write the failing tests**

```go
func TestGetShowsMemory(t *testing.T) {
	f := reclaimFixture(t)
	f.rec.SetGuestMemory(1968, 100, 1800, 1500)
	f.mem.anon = []int{1700}
	w, err := f.m.Get(ctx, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, &api.Memory{HostMiB: 1700, Balloon: true, GuestTotalMiB: api.Int(1968),
		GuestAvailableMiB: api.Int(1800), GuestCacheMiB: api.Int(1500), GuestFreeMiB: api.Int(100)}, w.Memory)
	b, err := json.Marshal(w.Memory)
	require.NoError(t, err)
	assert.JSONEq(t, `{"host_mib":1700,"balloon":true,"guest_total_mib":1968,"guest_available_mib":1800,"guest_cache_mib":1500,"guest_free_mib":100}`, string(b))

	require.NoError(t, f.st.SetBalloon(ctx, w.ID, false))
	before := len(f.rec.Lines())
	w, err = f.m.Get(ctx, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, &api.Memory{HostMiB: 1700}, w.Memory)
	assert.Len(t, f.rec.Lines(), before, "no balloon call for a VM without the device")

	list, err := f.m.List(ctx, 1000, false)
	require.NoError(t, err)
	assert.Nil(t, list[0].Memory)
}

func TestGetLeavesMemoryOut(t *testing.T) {
	f := reclaimFixture(t)
	stopped := f.create(t, 1000, "idle")
	w, err := f.m.Get(ctx, 1000, stopped.Name)
	require.NoError(t, err)
	assert.Nil(t, w.Memory)
	f.rec.Refuse("GET /balloon/statistics", 500, "")
	w, err = f.m.Get(ctx, 1000, "demo")
	require.NoError(t, err)
	assert.Nil(t, w.Memory, "unreadable figures leave the object out")
}
```

In `api/api_test.go`: a `Workspace` without `Memory` marshals with no `memory` key, and `Memory{HostMiB: 5}` marshals as `{"host_mib":5,"balloon":false}`.

- [ ] **Step 2: Run** `go test ./manager/ ./api/ -run 'Memory' -v`. Expected: FAIL, `api.Memory` undefined.
- [ ] **Step 3: Implement** the type, the field and `memoryOf`, called from `Get`.
- [ ] **Step 4: Run** `go test -race ./manager/ ./api/ ./daemon/ ./cmd/hvm/`. Expected: PASS, after adjusting any test whose scripted `systemctl show` answers a `Get` of a running row now consumes.
- [ ] **Step 5: Commit** `feat(api,manager): hvm inspect shows a running workspace's memory`.

---

### Task 8: the route, the client call and `hvm reclaim` (`daemon`, `client`, `cmd/hvm`)

**Files:**
- Modify: `daemon/server.go` (the `Manager` interface, the routes, a handler), `client/client.go`, `cmd/hvm/commands.go`, `cmd/hvm/main.go` (the usage text and the command map)
- Test: `daemon/server_test.go`, `client/client_test.go`, `cmd/hvm/main_test.go`

**Interfaces:**
- Consumes: `Manager.Reclaim`, `api.Reclaim`.
- Produces:
  - `daemon.Manager` gains `Reclaim(ctx context.Context, ownerUID int, name string) (api.Reclaim, error)`; the route `POST /v1/workspaces/{name}/reclaim`, handled as `suspend` is, `?owner=` included, answering 200 with the `api.Reclaim`.
  - `func (c *Client) Reclaim(ctx context.Context, name string) (api.Reclaim, error)`.
  - The command `reclaim`, one positional `NAME`, printing `reclaimed N MiB from NAME` when `Reclaimed`, else `nothing to reclaim from NAME`, with the name the answer carries.
  - The usage line, directly after the `stop NAME [--grace 10s]` line: `  reclaim NAME            squeeze a running workspace's file cache and give the memory back to the host`.

- [ ] **Step 1: Write the failing tests**

In `cmd/hvm/main_test.go`:

```go
func TestReclaim(t *testing.T) {
	mux := http.NewServeMux()
	answer := api.Reclaim{Name: "demo", FreedMiB: 2174, Reclaimed: true}
	mux.HandleFunc("POST /v1/workspaces/{name}/reclaim", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(answer)
	})
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", stubServer(t, mux), "reclaim", "demo"}, &out, &errb, noEnv), errb.String())
	assert.Equal(t, "reclaimed 2174 MiB from demo\n", out.String())
	answer = api.Reclaim{Name: "demo"}
	out.Reset()
	require.Equal(t, 0, run(ctx, []string{"--socket", stubServer(t, mux), "reclaim", "demo"}, &out, &errb, noEnv))
	assert.Equal(t, "nothing to reclaim from demo\n", out.String())
}
```

and the table of usage errors gains `{"reclaim"}` and `{"reclaim", "a", "b"}`; the usage test pins the new line after the `stop` line.

In `daemon/server_test.go`, after the suspend route's tests: the fake manager's `Reclaim` records owner and name; `POST /v1/workspaces/demo/reclaim` answers 200 with `{"name":"demo","freed_mib":7,"reclaimed":true}`; a `manager.ErrState` answers 409 with the error's text; `?owner=1001` from a caller other than root answers 403.

In `client/client_test.go`: `Reclaim` posts to `/v1/workspaces/demo/reclaim` and decodes the answer.

- [ ] **Step 2: Run** `go test ./daemon/ ./client/ ./cmd/hvm/ -run 'Reclaim|Usage' -v`. Expected: FAIL, the route answers 404 and the command is unknown.
- [ ] **Step 3: Implement** the interface method, route and handler, the client call, the command and the usage line.
- [ ] **Step 4: Run** `go test -race ./daemon/ ./client/ ./cmd/hvm/ ./cmd/hvmd/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(daemon,client,hvm): hvm reclaim NAME`.

---

### Task 9: the documentation and smoke checks 105 to 110

**Files:**
- Modify: `README.md`, `docs/INSTALL.md`, `docs/SMOKE-CHECKS.md`, `docs/ROADMAP.md`, `CLAUDE.md`, `skills/hvm/SKILL.md`, `skills/hvm/reference.md`, `docs/superpowers/specs/2026-11-16-phase8a-memory-reclaim-design.md`

**Interfaces:**
- Consumes: every exact text of Global Constraints.

- [ ] **Step 1: README.** `hvm reclaim demo` in the command list beside `hvm suspend`. A section "Memory" after the section on suspend covering: the device on every boot and what free page reporting does with no command; `hvm reclaim NAME` with both outputs and the two state errors as printed; the automatic squeeze, `--reclaim-below-mib`, what a squeezed guest keeps, the reserve of an eighth of its memory and at least 128 MiB, and what it loses; the `memory` object of `hvm inspect` with one example and the meaning of `host_mib`. The four known limitations of the spec in the known limitations list.
- [ ] **Step 2: `docs/INSTALL.md`.** A row in the flags table: `--reclaim-below-mib`, default `15% of host memory`, `squeeze guests' file cache while the host's available memory is below this many MiB; 0 never does`; a paragraph that a workspace running or suspended across the upgrade needs one stop and start, and that the guest kernel needs `CONFIG_VIRTIO_BALLOON` and `CONFIG_PAGE_REPORTING`, which the kernels `scripts/fetch-kernel.sh` installs have.
- [ ] **Step 3: Smoke checks, appended as 105 to 110,** each in the list's style with exact commands:
  - 105: after `sudo scripts/install.sh`, `hvm stop demo; hvm start demo`; `hvm inspect demo` shows a `memory` object with `"balloon": true` and a `host_mib` below 2048; `hvm exec demo -- sh -c 'dmesg | grep -c "Free page reporting enabled"'` prints `1`.
  - 106: `hvm exec demo -- dd if=/dev/zero of=/dev/shm/x bs=1M count=800 status=none`, `hvm inspect demo` shows `host_mib` about 800 higher; `hvm exec demo -- rm /dev/shm/x`, and within 15 s `host_mib` is back within 100 of the first reading, no command given.
  - 107: `hvm exec demo -- sh -c 'dd if=/dev/zero of=/var/tmp/big bs=1M count=1200 status=none && cat /var/tmp/big >/dev/null'`; `hvm inspect demo` shows `guest_cache_mib` of at least 1000; `hvm reclaim demo` prints `reclaimed N MiB from demo` with N of at least 700; `hvm inspect demo` shows `host_mib` lower by about N and `guest_total_mib` as before; a second `hvm reclaim demo` prints `nothing to reclaim from demo`.
  - 108: the cache filled again as in 107; a systemd drop-in gives hvmd `--reclaim-below-mib 1000000` and hvmd is restarted; within 15 s `journalctl -u hvmd -n 20` shows `reclaimed memory` with `name=demo`, no command given, and `hvm inspect demo` shows `host_mib` down; the drop-in is removed and hvmd restarted.
  - 109: `hvm suspend demo && hvm start demo`; `hvm inspect demo` shows `"balloon": true`; the cache filled as in 107 and `hvm reclaim demo` prints `reclaimed N MiB from demo`.
  - 110: `hvm stop demo`; `hvm reclaim demo` fails with `hvm: wrong workspace state: workspace is stopped`, exit 1; `hvm start demo`.
- [ ] **Step 4: Roadmap, `CLAUDE.md`, the skill.** A status row `8a | Memory reclaim: a balloon device with free page reporting on every VM, hvm reclaim, and a squeeze by hvmd when the host runs short | Done <date>` after the 7h row and a section for it citing checks 105 to 110 and the spec's non-goals as deferred; `CLAUDE.md`'s Start paragraph says `vmm.Configure` installs the balloon and its Architecture gains the squeeze, the registry beside the lock, the loop and `internal/hostmem`; `skills/hvm` documents `hvm reclaim` and the `memory` object.
- [ ] **Step 5: The spec.** Its status line becomes `approved by Dmitry in conversation; the plan follows.`, and one `Amended in 8a:` sentence each records the `/v1` prefix of the route, the state errors as printed with `wrong workspace state:`, and `PUT /balloon` as the last configuration call.
- [ ] **Step 6: Run** `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race -short ./...` and `grep -n $'\u2014' README.md docs/INSTALL.md docs/SMOKE-CHECKS.md docs/ROADMAP.md CLAUDE.md skills/hvm/*.md`. Expected: PASS, and no em-dash on a changed line.
- [ ] **Step 7: Commit** `docs: memory reclaim, hvm reclaim, --reclaim-below-mib and the inspect memory object; smoke checks 105 to 110; roadmap 8a`.

---

### Task 10: the host checks

**Files:**
- Modify: `docs/SMOKE-CHECKS.md`, `README.md` only where a check shows the text wrong

- [ ] **Step 1: Run** `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./...`. Expected: PASS, `TestRelease` included.
- [ ] **Step 2: Install** with `sudo scripts/install.sh` and confirm `hvm ls` still lists `demo` and `journalctl -u hvmd -n 5` shows `memory reclaim` with a `below_mib` of 15% of the host's memory.
- [ ] **Step 3: Run smoke checks 105 to 110** in order on this host with the `demo` workspace, and record each reading of `host_mib` and each N.
- [ ] **Step 4: Compare** the readings with the spec's figures. A constant the checks show wrong, the reserve, the 64 MiB floor, the 10 s bound, is reported with its numbers rather than changed here.
- [ ] **Step 5: Commit** any corrected check text as `docs: smoke checks 105 to 110 as run on the host`.
