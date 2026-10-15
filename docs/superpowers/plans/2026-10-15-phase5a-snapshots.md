# Phase 5a: snapshots Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `hvm suspend NAME` snapshots a running workspace to disk and frees its RAM and CPU; `hvm start NAME` restores it with everything inside still running; `hvm stop NAME` discards the snapshot; a separate per-owner quota bounds the memory files.

**Architecture:** Bottom up. The Firecracker client and its fake learn the three snapshot calls with a state model; `vmm` learns to move the two files between the jail and the workspace directory; the store gains two columns and two states; the wire protocol gains `Freeze` and `Thaw` with the agent, `guest` and `guesttest` behind them in one commit; then the manager: the quota, `Suspend`, the resume branch of `Start`, every other action on a suspended row, `Reconcile`; then the route, the client, the command, and the docs.

**Tech Stack:** Go 1.24, no new dependency; testify; the existing `seqRunner`, `fcapitest`, `guesttest`, `run.Fake` and `cmd/hvm` stubs; `golang.org/x/sys/unix` for `Uname` and `IoctlSetInt`.

**Spec:** `docs/superpowers/specs/2026-10-15-phase5a-snapshots-design.md`. Three details are decided here and not in the spec: the snapshot quota is checked by its own `checkSnapshotQuota` with the same message format rather than a row in `checkQuota`'s table, since only `Suspend` requests it; the agent defines the `FIFREEZE` and `FITHAW` ioctl numbers itself, since `x/sys/unix` has neither; `Logs -f` ends on a `suspended` row as it ends on a `stopped` one, since a suspended workspace writes no more console output.

## Global Constraints

- `wire.Protocol` becomes 5. hvmd refuses any other protocol as today, so a v0.2.0 workspace needs `hvm rebuild` before it starts: the existing message `agent: protocol 4 not supported; run hvm rebuild` with the number the agent announced.
- Messages lower-case, no parentheses, no em-dashes in code, docs or comments; CLI errors print `hvm: <message>` and exit 1, usage 2.
- Exact texts, all wrapping `ErrState` (409) unless said otherwise: `workspace is suspended` (the existing `stateError`); `workspace is suspended; run hvm stop first` (Rebuild, Resize); `snapshot is missing; run hvm stop, then hvm start`; `snapshot was taken with firecracker <v> on kernel <k>; run hvm stop, then hvm start`; `quota exceeded: snapshot_gib: <n> in use, <m> requested, limit <l>` (`ErrQuota`, 403); suspend stage prefixes `freeze: `, `pause: `, `snapshot: `, `keep snapshot: `; start stage `thaw` in `thaw did not answer within 30s` and `agent: thaw failed: <message>`; reconcile last errors `interrupted during suspend`, `interrupted before restore`, `interrupted during restore`; agent errors `freeze /home: <errno text>`, `thaw /home: <errno text>`.
- Jail paths `/snapshot/vmstate` and `/snapshot/memory`; host directory `<dir>/snapshot/` 0700 with `vmstate` and `memory` 0600, root-owned when hvmd is root.
- `Quota.SnapshotGiB`: `--max-snapshot-gib` default -1 means "the value of `--max-disk-gib`", resolved in `cmd/hvmd`; 0 is unlimited; below -1 is refused. Usage is `memory_mib` rounded up to GiB per row whose `SnapshotFirecracker` is set.
- All tests pass without root, KVM, Docker or vsock and with `-race`; root-only tests skip with a message. `go build ./... && go vet ./... && test -z "$(gofmt -l .)"` passes at every commit.
- Work on branch `phase5a-snapshots` off `main` in the main checkout, never a worktree. Every commit message ends with:
  ```
  Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>
  Claude-Session: https://claude.ai/code/session_01QepB7Lag1odqMS6B4xWTyA
  ```
- Doc comments and README prose wrap at about 80 columns.

## Review Focus

1. A workspace without a data disk suspends and resumes: `Freeze` and `Thaw` carry an empty path list, the agent still runs `sync`, and nothing is frozen. Test in Task 4 (agent) and Task 6 (manager).
2. A memory size that is not a whole number of GiB, 1536 MiB, counts as 2 GiB against the snapshot quota, and a second owner's suspended workspaces do not count. Test in Task 5.
3. `TakeSnapshot` across filesystems: the copy fallback leaves nothing in the jail, the files end 0600, and a symlink or FIFO planted at the jail path is refused by name. Test in Task 2.
4. `hvm rm --force` on a suspended workspace discards the snapshot and removes the workspace; without `--force` it is refused as a running one is. Test in Task 8.
5. A `starting` row with snapshot columns set and no unit at all, what a host reboot during a resume leaves, ends `stopped` with `interrupted during restore` and no `snapshot/` directory. Test in Task 9.

---

### Task 1: fcapi and fcapitest

**Files:**
- Modify: `vmm/fcapi/client.go`, `vmm/fcapi/fcapitest/server.go`
- Test: `vmm/fcapi/client_test.go`, `vmm/fcapi/fcapitest/server_test.go` (new)

**Interfaces:**
- Consumes: `Client.put`, `Client.send`, `fcapitest.Server`, `NewRecorderFunc`.
- Produces, in `fcapi`:
  ```go
  type SnapshotCreate struct {
  	SnapshotType string `json:"snapshot_type"` // "Full"
  	SnapshotPath string `json:"snapshot_path"`
  	MemFilePath  string `json:"mem_file_path"`
  }
  type MemBackend struct {
  	BackendType string `json:"backend_type"` // "File"
  	BackendPath string `json:"backend_path"`
  }
  type SnapshotLoad struct {
  	SnapshotPath  string     `json:"snapshot_path"`
  	MemBackend    MemBackend `json:"mem_backend"`
  	ResumeVM      bool       `json:"resume_vm"`
  	ClockRealtime bool       `json:"clock_realtime,omitempty"`
  }
  const (StatePaused = "Paused"; StateResumed = "Resumed")
  func (c *Client) PatchVMState(ctx context.Context, state string) error   // PATCH /vm {"state": state}
  func (c *Client) CreateSnapshot(ctx context.Context, p SnapshotCreate) error // PUT /snapshot/create
  func (c *Client) LoadSnapshot(ctx context.Context, p SnapshotLoad) error     // PUT /snapshot/load
  ```
  `put` gains a method parameter or a sibling `patch`; errors read `PATCH /vm: firecracker API: status 400: <fault>` as the others do.
- Produces, in `fcapitest`: `NewMachine(t testing.TB) *Server`, a recorder with Firecracker's state model: `State()` returns `"Not started"`, `"Running"` or `"Paused"`; `Configured()` reports whether any `PUT /machine-config`, `/boot-source`, `/drives/`, `/network-interfaces/` or `/vsock` arrived. Transitions: `PUT /actions` InstanceStart from Not started to Running, else 400; `PATCH /vm` Paused from Running to Paused and Resumed from Paused to Running, else 400; `PUT /snapshot/create` 400 unless Paused; `PUT /snapshot/load` 400 unless Not started and not Configured, then Running when `resume_vm` is true, else Paused; `GET /` answers `{"id":"x","state":"<State>","vmm_version":"1.17.0"}`; everything else 204. `(*Server).Refuse(line string, status int, body string)` makes every later request whose `Line()` equals `line` answer status and body instead, so a test scripts one failure. Every 400 body is `{"fault_message":"<why>"}`.

- [ ] **Step 1: Write the failing tests**

In `vmm/fcapi/client_test.go`, following the existing per-call tests:

```go
func TestPatchVMState(t *testing.T) {
	// PATCH /vm with body {"state":"Paused"}; a 400 answer is "PATCH /vm: firecracker API: status 400: not running".
}
func TestCreateSnapshotBody(t *testing.T) {
	// PUT /snapshot/create, JSONEq {"snapshot_type":"Full","snapshot_path":"/snapshot/vmstate","mem_file_path":"/snapshot/memory"}
}
func TestLoadSnapshotBody(t *testing.T) {
	// PUT /snapshot/load, JSONEq {"snapshot_path":"/snapshot/vmstate","mem_backend":{"backend_type":"File","backend_path":"/snapshot/memory"},"resume_vm":true,"clock_realtime":true};
	// with ClockRealtime false the key is absent.
}
```

In `vmm/fcapi/fcapitest/server_test.go`:

```go
func TestMachineFollowsFirecrackerStates(t *testing.T) {
	// NewMachine: State() "Not started"; CreateSnapshot -> 400; Start -> Running; CreateSnapshot -> 400;
	// PatchVMState Paused -> Paused; CreateSnapshot -> ok; PatchVMState Resumed -> Running; GetInstanceInfo.State "Running".
}
func TestMachineLoadsOnlyBeforeConfiguration(t *testing.T) {
	// fresh machine: PutMachineConfig then LoadSnapshot -> 400; fresh machine: LoadSnapshot{ResumeVM:true} -> Running;
	// fresh machine: LoadSnapshot{ResumeVM:false} -> Paused.
}
func TestMachineRefuse(t *testing.T) {
	// Refuse("PUT /snapshot/create", 500, `{"fault_message":"disk full"}`): after Start and Paused, CreateSnapshot fails with "status 500: disk full".
}
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./vmm/fcapi/... -run 'TestPatchVMState|TestCreateSnapshotBody|TestLoadSnapshotBody|TestMachine' -v`
Expected: FAIL, undefined names.

- [ ] **Step 3: Implement the three calls and `NewMachine`**

In `fcapitest`, build `NewMachine` on `NewRecorderFunc` with the state held under the Server's mutex; `Refuse` stores a map from line to answer.

- [ ] **Step 4: Run the package tests**

Run: `go test -race ./vmm/fcapi/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add vmm/fcapi
git commit -m "feat(fcapi): pause, snapshot create and load; fcapitest machine states"
```

### Task 2: vmm snapshot files

**Files:**
- Modify: `vmm/jail.go`
- Create: `vmm/snapshot.go`
- Test: `vmm/snapshot_test.go` (new)

**Interfaces:**
- Consumes: `Jail`, `checkName`, `linkOrCopy`, `linkFile` seam, `copyFile`, `createEmpty`.
- Produces:
  ```go
  const (
  	SnapshotStateInJail  = "/snapshot/vmstate"
  	SnapshotMemoryInJail = "/snapshot/memory"
  )
  // SnapshotDir returns <dir>/snapshot, where a workspace keeps its snapshot.
  func SnapshotDir(dir string) string
  // SnapshotFiles returns the state and memory file paths under SnapshotDir(dir).
  func SnapshotFiles(dir string) (state, memory string)
  // PrepareSnapshotDir makes root/snapshot in j, 0700, owned by uid:gid as root; an existing one is emptied.
  func PrepareSnapshotDir(j *Jail, uid, gid int) error
  // TakeSnapshot moves vmstate and memory from j's root/snapshot into SnapshotDir(dir), making it 0700, each file
  // 0600 and root-owned as root; rename, or copy across filesystems. Anything but a regular file at either jail
  // path fails with "<name>: not a regular file" and leaves SnapshotDir(dir) removed. root/snapshot is removed on
  // success.
  func TakeSnapshot(j *Jail, dir string) error
  // PlaceSnapshot links or copies SnapshotFiles(dir) into j's root/snapshot and hands them to uid:gid as root.
  func PlaceSnapshot(j *Jail, dir string, uid, gid int) error
  ```
  Each validates j as `RemoveJail` does (`ErrInvalidJail` on a hand-built Jail). `TakeSnapshot`'s cross-filesystem copy opens the source with `O_RDONLY|O_NOFOLLOW|O_NONBLOCK` and refuses a non-regular file after `Stat`; the rename path checks with `Lstat` before renaming.

- [ ] **Step 1: Write the failing tests**

```go
func TestSnapshotPathsAndJailConstants(t *testing.T)      // SnapshotFiles("/d") == ("/d/snapshot/vmstate", "/d/snapshot/memory"); SnapshotStateInJail == "/snapshot/vmstate"
func TestPrepareSnapshotDirEmptiesAndModes(t *testing.T)  // a stale file inside is gone; mode 0700
func TestTakeSnapshotRenames(t *testing.T)                // two files written in root/snapshot land under dir/snapshot with 0600, dir 0700; root/snapshot gone
func TestTakeSnapshotCopiesAcrossFilesystems(t *testing.T) // replace the rename seam (add `var renameFile = os.Rename`) to return syscall.EXDEV; same result; nothing left in the jail
func TestTakeSnapshotRefusesSymlinkAndFIFO(t *testing.T)  // a symlink at memory: EqualError "memory: not a regular file"; dir/snapshot does not exist afterwards; FIFO the same (skip if mkfifo fails)
func TestPlaceSnapshotLinksOrCopies(t *testing.T)         // through the linkFile seam as TestPrepareJailCopiesDataDiskWhenLinkFails does; files at root/snapshot/{vmstate,memory}
func TestSnapshotRejectsHandBuiltJail(t *testing.T)       // &Jail{Dir: "/tmp/x"}: ErrInvalidJail from all three
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./vmm -run 'Snapshot' -v`
Expected: FAIL, undefined names.

- [ ] **Step 3: Implement `vmm/snapshot.go`**

Add `var renameFile = os.Rename` beside `linkFile` for the test seam; export both seams in `vmm/export_test.go` if the package has one, else via `_test.go` in package `vmm`.

- [ ] **Step 4: Run the package tests**

Run: `go test -race ./vmm/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add vmm
git commit -m "feat(vmm): snapshot files in and out of the jail"
```

### Task 3: store

**Files:**
- Modify: `store/schema.go`, `store/store.go`
- Test: `store/store_test.go`

**Interfaces:**
- Produces: migration 5 (the two `ALTER TABLE` statements of the spec, in one migration string); `StateSuspended = "suspended"`, `StateSuspending = "suspending"`; `Workspace.SnapshotFirecracker`, `Workspace.SnapshotKernel` (strings, read by `scan` and listed in `columns`); `func (s *Store) SetSnapshot(ctx context.Context, id, firecracker, kernel string) error`, which also bumps `updated_at` and fails with `ErrNotFound` for an unknown id.

- [ ] **Step 1: Write the failing tests**

```go
func TestMigrationAddsSnapshot(t *testing.T)   // as TestMigrationAddsSecrets with migrations[:4] and version 4; after Open: version 5, the row reads back with both fields ""
func TestSetSnapshotRoundTrip(t *testing.T)    // SetSnapshot(id, "Firecracker v1.17.0", "6.12.100+deb13-cloud-amd64"); Get shows both; SetSnapshot(id, "", "") clears; unknown id -> ErrNotFound
func TestSuspendedStatesListAsNotStopped(t *testing.T) // SetState suspended and suspending: NotStopped lists both
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./store -run 'Snapshot|Suspended' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

- [ ] **Step 4: Run the package tests**

Run: `go test -race ./store`
Expected: PASS, `TestOpenMigratesAndIsIdempotent` included.

- [ ] **Step 5: Commit**

```bash
git add store
git commit -m "feat(store): migration 5, snapshot columns and the suspended states"
```

### Task 4: protocol 5, the agent's Freezer, guest.Freeze and Thaw

**Files:**
- Modify: `agent/wire/wire.go`, `agent/agent.go`, `cmd/hvm-agent/main.go`, `guest/guest.go`, `guest/guesttest/server.go`
- Create: `agent/freeze.go`, `agent/freeze_linux.go`, `agent/freeze_other.go`
- Test: `agent/wire/wire_test.go`, `agent/agent_test.go`, `agent/freeze_test.go` (new), `agent/freeze_linux_test.go` (new), `cmd/hvm-agent/main_test.go`, `guest/guest_test.go`

**Interfaces:**
- Consumes: `Serve`'s Setup branch, `setupMu`, `sendError`, `guest.Setup` and `setupExchange`, `guesttest.mounting` and `answer`.
- Produces, in `wire`: `Protocol = 5`; `TypeFreeze Type = 15`, `TypeThaw Type = 16`, named `freeze` and `thaw`; `type Freeze struct{ Paths []string `json:"paths"` }`, `type Thaw struct{ Paths []string `json:"paths"` }` with the spec's doc comments.
- Produces, in `agent`:
  ```go
  type Freezer interface {
  	Freeze(paths []string) error // sync(2), then FIFREEZE on each path in order; EBUSY is fine
  	Thaw(paths []string) error   // FITHAW on each path in order; EINVAL is fine
  }
  // FSFreezer is the real Freezer; its zero value is real, the fields replace parts in tests.
  type FSFreezer struct {
  	sync   func()                      // nil: unix.Sync
  	ioctl  func(path string, req uint) error // nil: open path O_RDONLY|O_DIRECTORY and IoctlSetInt(fd, req, 0)
  }
  func Serve(ctx context.Context, conn io.ReadWriteCloser, r Runner, mnt Mounter, sw SecretWriter, fz Freezer, version string) error
  ```
  `agent/freeze.go` holds the interface, `FSFreezer`, its `Freeze` and `Thaw` (under `setupMu`, error texts `freeze <path>: <errno text>` and `thaw <path>: <errno text>`, `EBUSY` ignored by Freeze and `EINVAL` by Thaw) and the constants `fiFreeze uint = 0xc0045877` and `fiThaw uint = 0xc0045878` with a comment deriving them from `_IOWR('X', 119, int)` and `_IOWR('X', 120, int)`; `freeze_linux.go` holds the real `sync` and `ioctl`; `freeze_other.go` returns `errUnsupported` from both. `Serve`'s new branches: `TypeFreeze` and `TypeThaw` unmarshal, refuse a path that is not absolute and clean with `bad freeze request: path "x": want an absolute clean path` (same for thaw), answer `Error` with `no freezer` when `fz` is nil, paths or not, else run and answer `Done`. The default branch's message becomes `expected exec, connect, setup, freeze or thaw, got <type>`. `cmd/hvm-agent` passes `agent.FSFreezer{}`; `serve`'s signature gains the parameter; `export_test.go` gains `NewFSFreezer(sync func(), ioctl func(string, uint) error) FSFreezer`.
- Produces, in `guest`: `func Freeze(ctx context.Context, socketPath string, uid int, req wire.Freeze) error` and `func Thaw(ctx context.Context, socketPath string, uid int, req wire.Thaw) error`, each Dial, Hello, request, Close, under `replyTimeout`, returning nil on `Done`, `*FreezeError{Message}` or `*ThawError{Message}` on `Error`, `freeze: expected done, got <type>` otherwise; built by generalising `Setup`'s body into `oneRequest(ctx, conn, typ wire.Type, req any, what string) (wire.Frame, error)` shared by all three.
- Produces, in `guesttest`: `answer` replies `Done` to `Freeze` and `Thaw` as it does to `Setup`, so `HoldOpen`, `Mounting` and `FailingSetup` all accept them; `Mounting` records every request after the Hello, and `(*Server).Requests() []wire.Type` returns their types in order (Setup, Connect, Freeze, Thaw) and `(*Server).Freezes() []wire.Freeze` the Freeze payloads; `FailingFreeze(t, hello, msg)` and `FailingThaw(t, hello, msg)` are `Mounting` whose answer to that one type is `Error{msg}`.

- [ ] **Step 1: Write the failing wire tests**

Rename `TestProtocolIsFour` to `TestProtocolIsFive` asserting 5; extend `TestNewTypeNames` with `TypeFreeze: "freeze"`, `TypeThaw: "thaw"`; extend `TestControlPayloadsRoundTrip` with `Freeze{Paths: []string{"/home"}}` and `Thaw{Paths: nil}` (marshals as `{"paths":null}`, decodes to nil, fine).

- [ ] **Step 2: Write the failing agent tests**

In `agent/freeze_test.go`, with a fake `ioctl` recording `(path, req)` and a fake `sync` counting:

```go
func TestFSFreezerSyncsThenFreezesInOrder(t *testing.T)   // Freeze([]string{"/home","/data"}): sync once, then (/home, fiFreeze), (/data, fiFreeze)
func TestFSFreezerSyncsWithoutPaths(t *testing.T)         // Freeze(nil): sync once, no ioctl
func TestFSFreezerIgnoresBusyAndInval(t *testing.T)       // Freeze with ioctl returning unix.EBUSY -> nil; Thaw with unix.EINVAL -> nil; Freeze with unix.EPERM -> "freeze /home: operation not permitted"
func TestFSFreezerThawStopsAtFirstError(t *testing.T)     // "thaw /data: <errno>" and /home was thawed first
```

In `agent/agent_test.go`, with a fake `Freezer` recording calls (as the fake Mounter does):

```go
func TestServeFreezeAnswersDone(t *testing.T)             // Freeze{Paths:["/home"]} -> Done; freezer saw Freeze(["/home"])
func TestServeThawAnswersDone(t *testing.T)
func TestServeFreezeErrorIsErrorFrame(t *testing.T)       // freezer error "freeze /home: device or resource busy" -> Error frame with that message; Serve returns nil
func TestServeFreezeRefusesBadPath(t *testing.T)          // Paths ["home"] -> Error `bad freeze request: path "home": want an absolute clean path`, freezer not called
func TestServeFreezeNilFreezer(t *testing.T)              // fz nil -> Error "no freezer"
```

In `agent/freeze_linux_test.go`, root-only: skip unless `os.Geteuid() == 0`, `mkfs.ext4` and `losetup`-free loop mounting work (`mount -o loop` of a 32 MiB file under `t.TempDir()`); `t.Cleanup` thaws and unmounts whatever it managed to mount. Assert: after `FSFreezer{}.Freeze([]string{mnt})`, a goroutine writing a file under `mnt` has not returned within 200 ms; after `Thaw` it returns; `Freeze` twice is nil; `Thaw` twice is nil.

In `cmd/hvm-agent/main_test.go`, update the `serve` calls for the new parameter.

- [ ] **Step 3: Write the failing guest tests**

```go
func TestFreezeAndThawExchange(t *testing.T)   // against guesttest.Mounting: nil from both; s.Requests() == [TypeFreeze, TypeThaw]
func TestFreezeErrorReply(t *testing.T)        // FailingFreeze(t, hello, "freeze /home: busy"): *FreezeError "freeze /home: busy"
func TestThawProtocolMismatch(t *testing.T)    // hello with Protocol 4: ErrProtocol
```

- [ ] **Step 4: Run all four packages to see them fail**

Run: `go test ./agent/... ./guest/... ./cmd/hvm-agent/ 2>&1 | tail -20`
Expected: build failures or FAIL on the new tests.

- [ ] **Step 5: Implement wire, agent, hvm-agent, guest and guesttest together**

- [ ] **Step 6: Run the four packages with -race**

Run: `go test -race ./agent/... ./guest/... ./cmd/hvm-agent/`
Expected: PASS; the loop-mount test prints its skip reason when not root.

- [ ] **Step 7: Build everything, since the manager tests compile against guesttest**

Run: `go build ./... && go vet ./... && go test -race ./manager/ 2>&1 | tail -5`
Expected: PASS; `HoldOpen` answering `Done` to the new types changes no existing manager test.

- [ ] **Step 8: Commit**

```bash
git add agent cmd/hvm-agent guest
git commit -m "feat(agent): protocol 5 with freeze and thaw"
```

### Task 5: snapshot quota and the hvmd flag

**Files:**
- Modify: `manager/manager.go` (`Quota`), `manager/create.go` (beside `checkQuota`), `cmd/hvmd/main.go`
- Test: `manager/create_test.go`, `cmd/hvmd/main_test.go`

**Interfaces:**
- Produces: `Quota.SnapshotGiB int` with the doc "GiB the memory files of one owner's suspended workspaces may add up to, each rounded up to GiB"; `func snapshotGiB(memoryMiB int) int` (ceil); `func (m *Manager) checkSnapshotQuota(ctx context.Context, w store.Workspace) error`, failing with `ErrQuota` as `quota exceeded: snapshot_gib: <n> in use, <m> requested, limit <l>`, usage summed over the owner's rows with `SnapshotFirecracker != ""` other than `w.ID`, request `snapshotGiB(w.MemoryMiB)`, nil when the limit is 0; exported for tests as `CheckSnapshotQuota` in `export_test.go`. `cmd/hvmd`: `--max-snapshot-gib` with default -1 and usage `GiB of snapshots one user's suspended workspaces may add up to (unset: the value of --max-disk-gib; 0: unlimited)`; after parsing, -1 becomes `c.quota.DiskGiB`; the negative check lists it and rejects values below -1 with `--max-snapshot-gib must be at least -1`.

- [ ] **Step 1: Write the failing tests**

In `manager/create_test.go`:

```go
func TestSnapshotQuotaRoundsUpAndIsPerOwner(t *testing.T)
	// Quota{SnapshotGiB: 3}; owner 1000 creates a (1536 MiB) and b (1024 MiB), owner 1001 creates c (4096 MiB);
	// SetSnapshot on a and c; CheckSnapshotQuota(b) -> nil (2 in use + 1 = 3); b's memory 2048 instead -> EqualError
	// "quota exceeded: snapshot_gib: 2 in use, 2 requested, limit 3"; Quota{} -> nil whatever the sizes.
	// Sizes come through api.CreateSpec{Resources: api.Resources{MemoryMiB: api.Int(1536)}}.
```

In `cmd/hvmd/main_test.go`: extend `TestParseFlagsDefaults` to assert `SnapshotGiB == 0` with no flags; add `TestMaxSnapshotGibFollowsDisk` (`--max-disk-gib 8` gives `SnapshotGiB 8`; `--max-disk-gib 8 --max-snapshot-gib 0` gives 0; `--max-snapshot-gib 2` alone gives 2); extend `TestParseFlagsRejects` with `--max-snapshot-gib -2`.

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./manager -run SnapshotQuota -v; go test ./cmd/hvmd -run 'Flags|Snapshot' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

- [ ] **Step 4: Run both packages**

Run: `go test -race ./manager ./cmd/hvmd`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add manager cmd/hvmd
git commit -m "feat: snapshot quota and --max-snapshot-gib"
```

### Task 6: Manager.Suspend

**Files:**
- Create: `manager/suspend.go`
- Modify: `manager/export_test.go`, `manager/manager.go` (doc of `createMu` naming Suspend)
- Test: `manager/suspend_test.go` (new)

**Interfaces:**
- Consumes: Task 1's calls and `fcapitest.NewMachine`, Task 2's `PrepareSnapshotDir`, `TakeSnapshot`, Task 3's `SetSnapshot` and states, Task 4's `guest.Freeze`/`Thaw` and `guesttest.Requests`, Task 5's `checkSnapshotQuota`; existing `lock`, `jailConfig`, `killAndWait`, `cleanup`, `configureTimeout`, `m.cfg.VsockSocket`, `m.cfg.APISocket`.
- Produces:
  ```go
  // snapshotTimeout bounds the snapshot create for a VM of memoryMiB: 60 s plus 10 s per GiB.
  var snapshotTimeout = func(memoryMiB int) time.Duration
  // kernelRelease returns the host kernel's release string from uname(2).
  func kernelRelease() string
  func (m *Manager) Suspend(ctx context.Context, ownerUID int, name string) (api.Workspace, error)
  // freezeRequest and thawRequest build the agent requests from w: the data mount path when w has one.
  func freezeRequest(w store.Workspace) wire.Freeze
  func thawRequest(w store.Workspace) wire.Thaw
  // hasSnapshot reports whether w's row records a snapshot.
  func hasSnapshot(w store.Workspace) bool
  ```
  `export_test.go` gains `ShortenSnapshotTimeout(t, d)` and `KernelRelease = kernelRelease`. `Suspend` follows the spec's six steps; the paused-VM failure path is a helper `abandonSuspend(ctx, r, w, jail, client, paused bool, cause error) error` that removes partial files, resumes if paused, thaws, and records `running` or, when that fails, kills and records `stopped` with `cause` joined to the second error.

- [ ] **Step 1: Write the failing tests**

Two fixture changes first, in `manager_test.go`: `newFixtureWithRecorder` builds its default agent with `guesttest.Mounting(t, hello)` instead of `Listen(Agent(hello, HoldOpen))`, so `f.agent.Requests()` and `Setups()` see what a start and a suspend send (no existing test changes: `Mounting` answers what `HoldOpen` answers); and tests that need Firecracker's state model use `newFixtureWithRecorder(t, fcapitest.NewMachine(t))`, so `InstanceStart` moves it to Running during `f.running`.

In `suspend_test.go`, the helper later tasks use:

```go
// suspended returns owner's workspace name running and then suspended. The
// fake Firecracker writes nothing, so the two files the real one leaves in the
// jail's root/snapshot are created through f.r.onRun when the "systemctl kill"
// of the suspend arrives, which is after the create in the real flow too.
func (f *fixture) suspended(t *testing.T, owner int, name string) api.Workspace
```

```go
func TestSuspendHappyPath(t *testing.T)
	// w := f.suspended(t, 1000, "demo"): State "suspended", LastError ""; f.agent.Requests() ends [TypeFreeze];
	// f.rec.Lines() ends ["PATCH /vm", "PUT /snapshot/create"], bodies {"state":"Paused"} and the spec's create body;
	// calls contain "systemctl kill --signal=KILL hvm-vm-<id>.service" and "ip link del"; dir/snapshot is 0700 and
	// dir/snapshot/{vmstate,memory} 0600; the jail directory is gone; row.SnapshotFirecracker == f.cfg.FirecrackerVersion
	// and row.SnapshotKernel == KernelRelease().
func TestSuspendRefusesStoppedAndBusy(t *testing.T)      // stopped: "wrong workspace state: workspace is stopped"; under Lock: ErrBusy
func TestSuspendRefusesQuotaBeforeTouching(t *testing.T) // Quota{SnapshotGiB: 1} and 2048 MiB: the ErrQuota message, no PATCH /vm, no Freeze, row still running
func TestSuspendFreezeErrorLeavesRunning(t *testing.T)   // after f.running, f.withAgent(guesttest.FailingFreeze(t, hello, "freeze /home: device or resource busy")): EqualError "freeze: freeze /home: device or resource busy"; row running, LastError ""; no PATCH /vm
func TestSuspendCreateErrorResumesInPlace(t *testing.T)  // rec.Refuse("PUT /snapshot/create", 500, `{"fault_message":"disk full"}`): error starts "snapshot: " and contains "disk full"; f.rec.Lines() ends ["PATCH /vm" Paused, "PUT /snapshot/create", "PATCH /vm" Resumed]; Requests() ends [TypeFreeze, TypeThaw]; row running; no kill; no dir/snapshot
func TestSuspendThawFailureAfterCreateErrorStops(t *testing.T) // as above, the agent swapped after f.running for a guesttest.Listen handler that serves as Mounting does until it has answered one Freeze and closes every connection after that: row stopped with the error as LastError; kill called; jail gone
func TestSuspendWithoutDataDiskFreezesNoPath(t *testing.T) // f.agent.Freezes() == [{Paths: nil}]
func TestSuspendDataDiskPath(t *testing.T)               // createWithData "/home": Freezes()[0].Paths == ["/home"]
func TestSuspendOutlivesCancelledRequest(t *testing.T)   // ctx cancelled before the call: still suspended at the end, as TestRebuildCommitOutlivesCancelledRequest does
func TestSuspendTimeoutScales(t *testing.T)              // snapshotTimeout(1024) == 70s, (4096) == 100s, (1536) == 80s
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./manager -run Suspend -v 2>&1 | tail -20`
Expected: FAIL, `Suspend` undefined.

- [ ] **Step 3: Implement `manager/suspend.go`**

The freeze and thaw sessions open through `m.cfg.VsockSocket(jail, jc.UID)` as `deliver` does. `TakeSnapshot` runs after `killAndWait` and before `cleanup`.

- [ ] **Step 4: Run the package**

Run: `go test -race ./manager`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add manager guest/guesttest
git commit -m "feat(manager): suspend a running workspace to a snapshot"
```

### Task 7: Start resumes a suspended workspace

**Files:**
- Modify: `manager/start.go`, `manager/export_test.go`
- Test: `manager/start_test.go`

**Interfaces:**
- Consumes: Task 1's `LoadSnapshot`, Task 2's `PlaceSnapshot` and `SnapshotFiles`, Task 3's columns, Task 4's `guest.Thaw`, Task 6's `hasSnapshot`, `thawRequest`, `kernelRelease`.
- Produces: `Start` branching on `w.State`: `stopped` runs today's path, `suspended` runs `restore`, anything else `stateError`. The shared head of `boot` becomes `launch(ctx, r, w) (jail *vmm.Jail, plan network.Plan, client *fcapi.Client, launched bool, err error)`: `PrepareJail`, then `PlaceSnapshot` when `hasSnapshot(w)`, network, console log rotation, `ResetFailed`, `Launch`, `waitForAPI`. `boot` keeps Configure and the agent wait; `restore(ctx, r, w) (launched, spent bool, err error)` does the preflight-free part: `launch`, `LoadSnapshot` under `configureTimeout` with `ClockRealtime: runtime.GOARCH == "amd64"`, then on success removes `vmm.SnapshotDir(dir)`, `SetSnapshot(id, "", "")`, sets `spent`, then `waitForAgent(..., thaw *wire.Thaw)` with the thaw stage between probe and setup. The preflight in `Start` for a suspended row: files exist, versions match, host key, data disk. Failure handling in `Start`: `!spent` sets `suspended` with the error as last error after kill and cleanup; `spent` sets `stopped` as a failed boot does. `waitForAgent` gains the `thaw` parameter (nil on a boot), stage name `thaw`, log message `agent: thaw request failed`, and `thawLoop` mirrors `setupLoop` returning `thaw failed: <message>` on `*guest.ThawError`.

- [ ] **Step 1: Write the failing tests**

All on `f.suspended` from Task 6:

```go
func TestStartResumesSuspended(t *testing.T)
	// f.suspended; f.r.show = showActive; Start -> running; f.rec.Lines() after the suspend's calls is exactly
	// ["PUT /snapshot/load"] before any "GET /": no machine-config, boot-source, drives, network or vsock PUT; body JSONEq
	// the spec's load body with clock_realtime true on amd64 (assert runtime.GOARCH == "amd64" ? true : absent);
	// jail root/snapshot/{vmstate,memory} exist; dir/snapshot gone; row columns ""; f.agent.Requests() ends
	// [TypeFreeze, TypeThaw, TypeSetup, TypeConnect]; a Setup was sent (Setups() grew by one).
func TestStartResumeDeliversSecretsStoredWhileSuspended(t *testing.T) // SetSecrets while suspended, then Start: last Setup carries the secret
func TestStartRefusesSnapshotFromAnotherFirecracker(t *testing.T) // st.SetSnapshot(id, "Firecracker v1.16.0", KernelRelease()); EqualError "wrong workspace state: snapshot was taken with firecracker Firecracker v1.16.0 on kernel <k>; run hvm stop, then hvm start"; no systemd-run; row suspended
func TestStartRefusesSnapshotFromAnotherKernel(t *testing.T)      // kernel "0.0.0": same shape
func TestStartRefusesMissingSnapshotFiles(t *testing.T)           // remove dir/snapshot/memory: "wrong workspace state: snapshot is missing; run hvm stop, then hvm start"
func TestStartResumeLoadErrorStaysSuspended(t *testing.T)         // rec.Refuse("PUT /snapshot/load", 400, `{"fault_message":"bad snapshot"}`): err starts "restore: " and contains "bad snapshot"; row suspended, LastError == err; dir/snapshot files kept; kill called; jail gone
func TestStartResumeThawErrorStops(t *testing.T)                  // agent FailingThaw "thaw /home: invalid argument": EqualError "agent: thaw failed: thaw /home: invalid argument"; row stopped; dir/snapshot gone; columns ""
func TestStartResumeSSHDTimeoutStops(t *testing.T)                // agent answering Thaw and Setup but refusing Connect, ShortenAgentTimeout 500ms: "agent: sshd did not answer within 500ms"; row stopped; snapshot gone
func TestStartResumeThawTimeoutNamesStage(t *testing.T)           // agent that never answers Thaw: "agent: thaw did not answer within 500ms"; log line `msg="agent: thaw request failed"`
func TestStartBootSendsNoThaw(t *testing.T)                       // plain f.running: Requests() has no TypeThaw
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./manager -run 'TestStartResume|TestStartRefusesSnapshot|TestStartRefusesMissingSnapshot|TestStartBootSendsNoThaw' -v 2>&1 | tail -20`
Expected: FAIL.

- [ ] **Step 3: Implement**

Keep `Start`'s doc comment current: it now describes both branches and the two endings.

- [ ] **Step 4: Run the package**

Run: `go test -race ./manager`
Expected: PASS, every existing start test unchanged.

- [ ] **Step 5: Commit**

```bash
git add manager
git commit -m "feat(manager): start restores a suspended workspace"
```

### Task 8: the other actions on a suspended workspace

**Files:**
- Modify: `manager/stop.go`, `manager/remove.go`, `manager/rebuild.go`, `manager/resize.go`, `manager/logs.go`, `manager/manager.go` (`stateError` doc)
- Test: `manager/stop_test.go`, `manager/rebuild_test.go`, `manager/resize_test.go`, `manager/secrets_test.go`, `manager/exec_test.go`, `manager/connect_test.go`, `manager/logs_test.go`

**Interfaces:**
- Consumes: Task 6's `f.suspended` and `hasSnapshot`; Task 2's `SnapshotDir`; Task 3's `SetSnapshot`.
- Produces: `func (m *Manager) dropSnapshot(ctx context.Context, w store.Workspace) error`, which removes `vmm.SnapshotDir(m.dir(w.ID))` and clears the columns with `SetSnapshot`, logging and ignoring a removal error as `cleanup` does; `func (m *Manager) discard(ctx context.Context, w store.Workspace) (store.Workspace, error)`, which calls it, records `stopped` with an empty last error and returns the row; `Stop` calls it for a `suspended` row; `Remove` accepts `suspended` as it accepts `stopped` and, with `force`, discards a suspended row before removing as it stops a running one; `Rebuild` and `Resize` return `fmt.Errorf("%w: workspace is suspended; run hvm stop first", ErrState)` for a `suspended` row before `releaseStuck`; `Logs` with follow ends when the row is `stopped` or `suspended`. `SetSecrets`, `Exec`, `Connect` need no code: their state checks already produce `workspace is suspended`.

- [ ] **Step 1: Write the failing tests**

```go
func TestStopDiscardsSuspended(t *testing.T)            // Stop -> stopped, LastError ""; dir/snapshot gone; columns ""; no systemctl kill, no PATCH /vm after the suspend
func TestRemoveSuspendedNeedsForce(t *testing.T)        // Remove without force: "wrong workspace state: workspace is suspended"; with force: nil, dir gone, docker rmi called
func TestRebuildRefusesSuspended(t *testing.T)          // EqualError "wrong workspace state: workspace is suspended; run hvm stop first"; no docker buildx
func TestResizeRefusesSuspended(t *testing.T)           // same message; no truncate
func TestSetSecretsStoredWhenSuspended(t *testing.T)    // nil error, rows replaced, no Setup sent (Setups() unchanged)
func TestExecRefusesSuspended(t *testing.T)             // "wrong workspace state: workspace is suspended"
func TestConnectRefusesSuspended(t *testing.T)
func TestLogsFollowEndsWhenSuspended(t *testing.T)      // Logs(follow) on a suspended row returns nil within a second with the log's bytes copied
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./manager -run 'Suspended' -v 2>&1 | tail -20`
Expected: FAIL on Stop, Remove, Rebuild, Resize, Logs; the SetSecrets, Exec and Connect tests may already pass, which is fine.

- [ ] **Step 3: Implement**

- [ ] **Step 4: Run the package**

Run: `go test -race ./manager`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add manager
git commit -m "feat(manager): stop discards a snapshot; the other actions refuse a suspended workspace"
```

### Task 9: Reconcile

**Files:**
- Modify: `manager/reconcile.go`
- Test: `manager/reconcile_test.go`

**Interfaces:**
- Consumes: `f.seed`, `fcapitest.NewRecorderBody` with instance bodies, Task 8's `dropSnapshot`, Task 6's `hasSnapshot`, Task 3's states.
- Produces: `reconcile` handles, before the unit status check, `StateSuspended` by returning at once with a debug log; then, with the status: `StateSuspending` ends `stopped` with `interrupted during suspend` after a kill when active, `unit not found after restart` when no unit, the snapshot dropped either way; `StateStarting` with `hasSnapshot(w)` and an active unit whose instance state is `Not started` ends `suspended` with `interrupted before restore` after the kill, files kept; `StateStarting` with `hasSnapshot(w)` otherwise ends `stopped` with `interrupted during restore`, snapshot dropped; a stuck unit still goes through `keepStuck`, the snapshot dropped first.

- [ ] **Step 1: Write the failing tests**

A `seedSuspended(t, name, state)` helper: `f.seed` plus `SetSnapshot(id, f.cfg.FirecrackerVersion, KernelRelease())` and the two files under `dir/snapshot`.

```go
func TestReconcileLeavesSuspendedAlone(t *testing.T)           // seedSuspended "suspended": no systemctl show, no kill, row unchanged, files kept
func TestReconcileInterruptedSuspendStops(t *testing.T)        // seedSuspended "suspending", unit active (instance Paused): kill; stopped "interrupted during suspend"; files gone; columns ""
func TestReconcileInterruptedSuspendNoUnit(t *testing.T)       // show not-found: stopped "unit not found after restart"; files gone
func TestReconcileResumeNotStartedGoesBackToSuspended(t *testing.T) // "starting" with snapshot, instance "Not started": kill; suspended "interrupted before restore"; files kept; columns kept
func TestReconcileResumeRunningStops(t *testing.T)             // instance Running: stopped "interrupted during restore"; files gone
func TestReconcileResumeNoUnitStops(t *testing.T)              // show not-found: stopped "interrupted during restore"; files gone  (Review Focus 5)
func TestReconcileResumeStuckUnitKeepsStuck(t *testing.T)      // afterKill showActive: stopped "still active after kill"; files gone; jail kept
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./manager -run 'TestReconcile.*(Suspend|Resume)' -v 2>&1 | tail -20`
Expected: FAIL.

- [ ] **Step 3: Implement**

Keep `Reconcile`'s doc comment current with the new rows.

- [ ] **Step 4: Run the package**

Run: `go test -race ./manager`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add manager
git commit -m "feat(manager): reconcile suspended, suspending and resuming rows"
```

### Task 10: route, client and `hvm suspend`

**Files:**
- Modify: `api/api.go` (path comment), `daemon/server.go`, `client/client.go`, `cmd/hvm/main.go`, `cmd/hvm/commands.go`
- Test: `daemon/server_test.go`, `client/client_test.go`, `cmd/hvm/main_test.go`

**Interfaces:**
- Produces: `daemon.Manager` gains `Suspend(ctx, ownerUID int, name string) (api.Workspace, error)`; route `POST /v1/workspaces/{name}/suspend` handled like `start`; `fakeManager.suspend`; `func (c *Client) Suspend(ctx context.Context, name string) (api.Workspace, error)`; command `suspend NAME` in the command map and the usage line `  suspend NAME            snapshot a running workspace to disk and free its memory; hvm start resumes it` between `start` and `stop`.

- [ ] **Step 1: Write the failing tests**

- `daemon`: extend `TestPeerUIDReachesManager`'s request list with `POST /v1/workspaces/demo/suspend`; add `TestSuspendErrorMapping` (ErrState 409, ErrQuota 403, ErrBusy 409, ErrNotFound 404) and `TestSuspendAnswersTheWorkspace`.
- `client`: `TestSuspendPostsAndDecodes` on the stub server pattern of `TestStart`-style tests.
- `cmd/hvm`: `TestSuspendPrintsNothing` as `TestStartPrintsNothing`; extend `TestUsage` if it compares the whole text.

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./daemon ./client ./cmd/hvm -run 'Suspend|Usage|PeerUID' 2>&1 | tail -10`
Expected: build failures.

- [ ] **Step 3: Implement**

- [ ] **Step 4: Run the three packages and build**

Run: `go build ./... && go test -race ./daemon ./client ./cmd/hvm`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add api daemon client cmd/hvm
git commit -m "feat(hvm): hvm suspend"
```

### Task 11: docs

**Files:**
- Modify: `README.md`, `docs/INSTALL.md`, `CLAUDE.md`, `docs/ROADMAP.md`, `docs/superpowers/specs/2026-10-14-phase4b1-durable-disks-design.md`, `docs/superpowers/specs/2026-10-14-phase4b2-runtime-design.md`, `docs/superpowers/specs/2026-10-12-phase2a-hvmd-core-design.md`, `examples/ubuntu/hvm.yaml` only if a comment there names the protocol.

- [ ] **Step 1: README**

In "Use the CLI": the usage block gains `hvm suspend demo                         # snapshot it and free its memory; hvm start resumes it` after `hvm start demo`; a "Suspend and resume" subsection after "Secrets" says what suspend keeps (processes, sessions, the clock on amd64), what it costs (a memory file the size of the VM's RAM under the snapshot quota), that `hvm start` resumes under the same 30 s budget, that `hvm stop` discards and is the step before `rebuild`, `resize` or a Firecracker or kernel upgrade, with the exact refusal messages. hvmd's flag sentence gains `--max-snapshot-gib` (defaults to `--max-disk-gib`'s value). "What lives on the host" lists `snapshot/vmstate` and `snapshot/memory` (0700 directory, 0600 files) for a suspended workspace, and the memory file linked in the jail of a resumed one until it stops. "Restarts and reboots" adds the reconcile rules of the spec and that suspended workspaces survive a host reboot as `suspended`, restorable only under the same kernel. Known limitations gain: same host, same Firecracker and kernel; the arm64 guest clock; the jail holding the memory file until the next stop; protocol 5 requiring `hvm rebuild` of a v0.2.0 workspace, replacing the protocol 4 sentence. Smoke checks 30 to 35:

```
30. `hvm exec demo -- sh -c 'sleep 600 & echo $! > /tmp/pid'`, `hvm suspend demo` returns with
    `hvm ls` showing `suspended`, `systemctl list-units 'hvm-vm-*'` showing none, and
    `/var/lib/hvm/vms/<id>/snapshot/memory` as large as the VM's memory. `hvm start demo` returns
    in under 2 s; `hvm exec demo -- sh -c 'kill -0 $(cat /tmp/pid)'` exits 0 and `hvm exec demo -- date`
    is within a few seconds of the host's.
31. `hvm exec demo -- sh -c 'echo kept > /home/ubuntu/kept; sync'` (as the image's user with a data disk
    from check 20), `hvm suspend demo`, `hvm stop demo` prints nothing, `hvm ls` shows `stopped` and
    the `snapshot/` directory is gone; `hvm start demo` boots and `hvm exec demo -- cat /home/ubuntu/kept`
    prints `kept`.
32. `hvm suspend demo` then `hvm rebuild -f hvm.yaml` and `hvm resize -f hvm.yaml` both print
    `hvm: wrong workspace state: workspace is suspended; run hvm stop first`; `hvm exec demo -- id`
    prints `hvm: wrong workspace state: workspace is suspended`.
33. With hvmd restarted with `--max-snapshot-gib 1` and the example's 2048 MiB, `hvm suspend demo`
    prints `hvm: quota exceeded: snapshot_gib: 0 in use, 2 requested, limit 1` and the workspace stays
    `running`; `--max-disk-gib 1` alone, with no snapshot flag, gives the same.
34. `hvm suspend demo`, then, with the `sqlite3` CLI installed,
    `sudo sqlite3 /var/lib/hvm/hvm.db "update workspaces set snapshot_kernel='0.0.0'"`,
    then `hvm start demo` prints `hvm: wrong workspace state: snapshot was taken with firecracker
    <version> on kernel 0.0.0; run hvm stop, then hvm start` and `hvm ls` still shows `suspended`;
    `hvm stop demo` then `hvm start demo` boots.
35. A workspace left from v0.2.0: `hvm start` prints `hvm: agent: protocol 4 not supported; run hvm rebuild`
    and one `hvm rebuild -f hvm.yaml` makes it start.
```

- [ ] **Step 2: INSTALL.md, CLAUDE.md, the roadmap and the amended specs**

INSTALL.md's flag table gains `--max-snapshot-gib`, default "the value of `--max-disk-gib`". CLAUDE.md's guest-sessions paragraph says protocol 5 and names `Freeze` and `Thaw`; its Start paragraph gets one sentence on `hvm suspend` and the resume branch. ROADMAP.md: a `5a` row "Snapshots: suspend and resume" with status Done and the date, a `### 5a: snapshots` section in the style of 4b-2 naming the spec and plan and the decisions carried in, and the `5: later` section loses snapshots. The 4b-1 spec's "Wire protocol, Protocol = 3" section and the 4b-2 spec's "Protocol = 4" section each get `Amended in 5a: protocol 5 adds Freeze and Thaw; see 2026-10-15-phase5a-snapshots-design.md.`; the 2a spec's "after a reboot every workspace is stopped" gets `Amended in 5a: a suspended workspace stays suspended across a reboot.`

- [ ] **Step 3: Check the prose**

Run: `grep -nP '\x{2014}' README.md docs/INSTALL.md CLAUDE.md docs/ROADMAP.md docs/superpowers/specs/2026-10-15-phase5a-snapshots-design.md; go test ./spec -run Example`
Expected: no em-dash lines; PASS.

- [ ] **Step 4: Commit**

```bash
git add README.md docs CLAUDE.md
git commit -m "docs: suspend and resume, smoke checks 30 to 35, roadmap 5a"
```

### Task 12: whole-branch verification

- [ ] **Step 1: The CI commands**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./... 2>&1 | tail -30`
Expected: every package `ok`, the root-only tests printing their skips under `-v` only.

- [ ] **Step 2: The flake watch**

Run: `go test -race -count=20 ./manager -run 'Suspend|Resume|Reconcile' 2>&1 | tail -3`
Expected: `ok` with no failure in 20 runs.

- [ ] **Step 3: Install and run the smoke checks on this host**

Run: `sudo scripts/install.sh`, then README checks 1, 2, 20 (a data disk), 30 to 35, and 3 to 6 afterwards to confirm nothing else moved. Record each result; a failure is a bug to fix in its task's files with a test, not a note.

- [ ] **Step 4: Commit any fix, then hand over**

The branch is ready for the final review; the merge is a fast-forward of `phase5a-snapshots` into `main` once the review passes.
