# Phase 5b: labelled snapshots Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `hvm snapshot take NAME LABEL` keeps a labelled copy of a workspace's disks, spec and secrets on the host; `hvm clone LABEL NAME` makes a new workspace from it; `hvm restore NAME LABEL` rolls a stopped workspace back to it; the agent applies the workspace's identity at every start so a clone boots under its own name and address.

**Architecture:** Bottom up. A file-copy package with reflink and sparse fallback; the store's `snapshots` table and the `snapshotting` state; one identity renderer shared by `Finalize` and the agent; protocol 6 carrying the identity in `Setup`, with the agent's `Identifier` and `Start` sending it in one commit; the quota extension; then the manager: take, list and remove, clone, restore, `Reconcile`'s two rules; then the routes, the client, the commands and the docs.

**Tech Stack:** Go 1.24, no new dependency; testify; the existing `seqRunner`, `fcapitest.NewMachine`, `guesttest.Mounting`, `run.Fake` and `cmd/hvm` stubs; `golang.org/x/sys/unix` for `FICLONE` and `Sethostname`.

**Spec:** `docs/superpowers/specs/2026-10-15-phase5b-labelled-snapshots-design.md`. Four details are decided here and not in the spec: the label pattern is exported as `spec.NamePattern` so the manager can format `label: must match <pattern>, got "<label>"` without a second regexp; `checkSnapshotQuota` takes the request in GiB as a parameter, since `Suspend` and `TakeSnapshot` request different things against one usage; the manager's existing private helper `restore(ctx, id, u, err)` is renamed `writeBack` so the public `Restore` is the only thing called restore; the agent's real `Identifier` is `OSIdentifier`, with seams for `sethostname` and `networkctl` as `LabelMounter` has for `mount`.

## Global Constraints

- `wire.Protocol` becomes 6. hvmd refuses any other protocol as today, so a 5a workspace needs `hvm rebuild` before it starts: the existing message `agent: protocol 5 not supported; run hvm rebuild` with the number the agent announced.
- Messages lower-case, no parentheses, no em-dashes in code, docs or comments; CLI errors print `hvm: <message>` and exit 1, usage 2.
- Exact texts: `snapshot LABEL already exists` (`store.ErrSnapshotExists`, 409); `snapshot LABEL not found` (`store.ErrSnapshotNotFound`, 404); `busy: LABEL` (`ErrBusy`, 409) for a `creating` snapshot; `label: must match ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$, got "<label>"` (`ErrInvalid`, 400); `wrong workspace state: workspace is <state>; run hvm stop first` (`ErrState`, 409) from `Restore`; `quota exceeded: snapshot_gib: <n> in use, <m> requested, limit <l>` (`ErrQuota`, 403); stage prefixes `freeze: `, `pause: `, `copy: `, `keep snapshot: `; reconcile last error `interrupted during snapshot`; agent errors `identity: write /etc/hostname: <error>`, `identity: networkctl reload: <error>`, reaching hvmd as `agent: setup failed: identity: ...`.
- Files: `snapshots/<id>/` under the data directory, 0700, holding `rootfs.ext4`, `data.ext4` when the snapshot has a data mount, `ssh_host_ed25519_key` and `ssh_host_ed25519_key.pub`, all 0600; a restore's temporaries are `rootfs.ext4.new` and `data.ext4.new` under `vms/<id>/`.
- `Quota.SnapshotGiB` counts, per owner, `disk_gib + data_gib` of every snapshot row in either state plus `snapshotGiB(memory_mib)` of every row whose snapshot columns are set or that is `suspending`.
- All tests pass without root, KVM, Docker or vsock and with `-race`; root-only tests skip with a message. `go build ./... && go vet ./... && test -z "$(gofmt -l .)"` passes at every commit.
- Work on branch `phase5b-labelled-snapshots` off `main` in the main checkout, never a worktree. Every commit message ends with the `Co-Authored-By` line of the model that made it, as the harness instructs.
- Doc comments and README prose wrap at about 80 columns.

## Review Focus

1. A workspace without a data disk: its snapshot has no `data.ext4`, a clone of it has no data disk, and restoring it into a workspace that has one removes that disk and clears `DataMount` and `DataGiB`. Tests in Task 6 (take and clone) and Task 7 (restore).
2. A take on a suspended workspace sends no `Freeze` and no `PATCH /vm`, leaves the 5a snapshot files and columns as they were and the row `suspended`. Test in Task 6.
3. A label equal to one of the owner's workspace names, and the same label under two owners, are both allowed; a `creating` row under one owner does not block the label under another. Test in Task 2.
4. A restore into a workspace resized larger than the snapshot writes the snapshot's smaller sizes to the row, since the files are replaced, and the quota check uses the new sizes. Test in Task 7.
5. An unchanged workspace's start writes nothing into the guest's `/etc`: every rendered file equals what is on disk, so no write, no `sethostname` and no `networkctl reload` happen. Test in Task 4.

---

### Task 1: `internal/fscopy`

**Files:**
- Create: `internal/fscopy/fscopy.go`, `internal/fscopy/fscopy_test.go`
- Modify: `vmm/jail.go:308-330` (`copyFile`), `vmm/snapshot.go:183-205` (`copyRegular`)
- Delete: `vmm/sparse.go`, `vmm/sparse_test.go` (moved)

**Interfaces:**
- Produces:
  ```go
  // CopySparse copies src, from offset 0, into dst, from offset 0, keeping holes.
  func CopySparse(dst, src *os.File) error
  // Clone copies src to dst, which must not exist, as a reflink (FICLONE) when the
  // filesystem supports it and otherwise sparsely. dst is written under a ".tmp"
  // suffix, fsynced, renamed into place, and its directory fsynced; dst gets 0600.
  func Clone(dst, src string) error
  ```
  `seekData` and a new `clone` seam (`var clone = func(dst, src *os.File) error` calling `unix.IoctlFileClone`) stay variables for tests. `FICLONE` failing with `EOPNOTSUPP`, `EXDEV`, `EINVAL` or `ENOTTY` falls back; any other error is returned as `clone <dst>: <error>`.

- [ ] **Step 1: Move the sparse copy and its tests**

`git mv vmm/sparse.go internal/fscopy/fscopy.go` and `git mv vmm/sparse_test.go internal/fscopy/fscopy_test.go`; package `fscopy`, `copySparse` exported as `CopySparse`, the four existing tests renamed to match. `vmm`'s `copyFile` and `copyRegular` call `fscopy.CopySparse`.

- [ ] **Step 2: Write the failing tests for Clone**

```go
func TestCloneKeepsHolesAndMode(t *testing.T)    // a 4 MiB src with data at 0 and 3 MiB: dst same bytes, same size, blocks (unix.Stat_t.Blocks) below the dense count, mode 0600, no "<dst>.tmp" left
func TestCloneRefusesExistingDst(t *testing.T)   // dst exists: error wraps fs.ErrExist, dst unchanged
func TestCloneFallsBackWhenUnsupported(t *testing.T) // clone seam returns unix.EOPNOTSUPP: dst correct; returns unix.EXDEV, EINVAL, ENOTTY likewise; returns unix.EIO: error "clone <dst>: input/output error", no dst and no ".tmp" left
func TestCloneUsesReflinkWhenItWorks(t *testing.T)  // clone seam records its call and copies by io.Copy: dst correct and the seam was called once
```

- [ ] **Step 3: Run them to see them fail**

Run: `go test ./internal/fscopy -run Clone -v 2>&1 | tail -5`
Expected: FAIL, `Clone` undefined.

- [ ] **Step 4: Implement `Clone`**

Open `src`, `O_CREATE|O_EXCL` the `.tmp` with 0600, try the `clone` seam, fall back to `CopySparse`, `Sync`, close, `Rename`, open the directory and `Sync` it. Stat `dst` first and return `fs.ErrExist` wrapped as `<dst>: file exists`.

- [ ] **Step 5: Run the packages**

Run: `go build ./... && go test -race ./internal/fscopy ./vmm`
Expected: PASS.

- [ ] **Step 6: Commit**

```bash
git add internal/fscopy vmm
git commit -m "feat(fscopy): reflink or sparse file copies, shared by vmm"
```

### Task 2: store

**Files:**
- Modify: `store/schema.go`, `store/store.go`
- Create: `store/snapshot.go`
- Test: `store/store_test.go`, `store/snapshot_test.go` (new)

**Interfaces:**
- Produces: migration 6, the two `CREATE TABLE` statements of the spec in one migration string; `StateSnapshotting = "snapshotting"`; `SnapshotStateCreating = "creating"`, `SnapshotStateReady = "ready"`; `ErrSnapshotNotFound = errors.New("snapshot not found")`, `ErrSnapshotExists = errors.New("snapshot already exists")`;
  ```go
  type Snapshot struct {
  	ID, Label, Source, State  string
  	OwnerUID                  int
  	VCPUs, MemoryMiB, DiskGiB int
  	DNS                       []string
  	DataMount                 string
  	DataGiB                   int
  	DefaultUser               string
  	CreatedAt                 time.Time
  }
  func (s *Store) CreateSnapshot(ctx context.Context, sn Snapshot, secrets []Secret) (Snapshot, error) // state creating, fresh id from newID, CreatedAt now; ErrSnapshotExists per owner and label
  func (s *Store) SetSnapshotState(ctx context.Context, id, state string) error                       // ErrSnapshotNotFound for an unknown id
  func (s *Store) GetSnapshot(ctx context.Context, ownerUID int, label string) (Snapshot, error)
  func (s *Store) ListSnapshots(ctx context.Context, ownerUID int, all bool) ([]Snapshot, error)      // by owner, label
  func (s *Store) SnapshotSecrets(ctx context.Context, id string) ([]Secret, error)                   // by name
  func (s *Store) DeleteSnapshot(ctx context.Context, id string) error                                 // ErrSnapshotNotFound
  ```
  `insertSecrets` is generalised to take the table and column name so `snapshot_secrets` reuses it; `exec`'s `ErrNotFound` is mapped to `ErrSnapshotNotFound` by the snapshot methods.

- [ ] **Step 1: Write the failing tests**

```go
func TestMigrationAddsSnapshots(t *testing.T)          // as TestMigrationAddsSnapshot with migrations[:5] and version 5; after Open: version 6, ListSnapshots empty
func TestSnapshotRoundTrip(t *testing.T)               // CreateSnapshot with two secrets: state creating, 12-hex id, CreatedAt within a second; GetSnapshot equal; SnapshotSecrets by name; SetSnapshotState ready; ListSnapshots sorted by label; DeleteSnapshot then GetSnapshot -> ErrSnapshotNotFound and the secrets gone (cascade); SetSnapshotState on an unknown id -> ErrSnapshotNotFound
func TestSnapshotLabelUniquePerOwner(t *testing.T)     // same label, same owner -> ErrSnapshotExists even while the first is creating; same label under owner 1001 fine; a workspace called "clean" and a snapshot "clean" coexist
func TestListSnapshotsAll(t *testing.T)                // two owners: ListSnapshots(1000, false) one row; (0, true) both, ordered by owner then label
func TestSnapshottingStateListsAsNotStopped(t *testing.T) // SetState snapshotting: NotStopped lists it
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./store -run 'Snapshots|SnapshotRoundTrip|SnapshotLabel|Snapshotting' -v 2>&1 | tail -5`
Expected: FAIL.

- [ ] **Step 3: Implement**

- [ ] **Step 4: Run the package tests**

Run: `go test -race ./store`
Expected: PASS, `TestOpenMigratesAndIsIdempotent` included.

- [ ] **Step 5: Commit**

```bash
git add store
git commit -m "feat(store): migration 6, labelled snapshots and the snapshotting state"
```

### Task 3: `storage.IdentityFiles`

**Files:**
- Modify: `storage/finalize.go:16-70`, `spec/spec.go:118`
- Test: `storage/finalize_test.go`, `spec/spec_test.go`

**Interfaces:**
- Produces:
  ```go
  // IdentityFile is one file under /etc that carries the guest's identity.
  type IdentityFile struct {
  	Rel     string      // "etc/hostname"
  	Content string
  	Mode    fs.FileMode
  }
  // IdentityFiles renders the five files Finalize writes for id, in Finalize's order:
  // etc/hostname, etc/hosts, etc/resolv.conf, etc/machine-id, etc/systemd/network/10-eth0.network.
  func IdentityFiles(id GuestIdentity) []IdentityFile
  ```
  `Finalize` ranges over it. `spec.NamePattern` is the exported `namePattern`, its doc saying it bounds workspace names and snapshot labels.

- [ ] **Step 1: Write the failing tests**

```go
func TestIdentityFilesMatchFinalize(t *testing.T) // IdentityFiles(id) for the id TestFinalizeWritesGuestIdentity uses: five entries in that order, each Content and Mode equal to what Finalize wrote in a temp root; two DNS entries give two nameserver lines and two DNS= lines; no DNS gives an empty resolv.conf and no DNS= line
```

In `spec`: `TestNamePattern` asserts `NamePattern.MatchString("clean")`, not `"Clean"`, not a 32-character name.

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./storage ./spec -run 'IdentityFiles|NamePattern' 2>&1 | tail -5`
Expected: FAIL.

- [ ] **Step 3: Implement**

- [ ] **Step 4: Run the packages**

Run: `go test -race ./storage ./spec ./manager -run 'Finalize|IdentityFiles|NamePattern|Create'`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add storage spec
git commit -m "refactor(storage): render the guest identity files in one place"
```

### Task 4: protocol 6, the agent's Identifier, Start sends the identity

**Files:**
- Modify: `agent/wire/wire.go` (`Protocol`, `Setup`, `Identity`), `agent/agent.go:101-170` (`Serve` signature and the `Setup` case), `agent/exec.go:26-40` and its `Start` (hostname), `cmd/hvm-agent/main.go:55-60` and `main_test.go`, `manager/secrets.go:100-119` (`setupFromRows`), `manager/export_test.go`, `storage/finalize.go:70-120` (`replaceFile` and `mkdirAll` exported as `WriteFile`)
- Create: `agent/identity.go`, `agent/identity_test.go`
- Test: `agent/wire/wire_test.go`, `agent/agent_test.go`, `agent/exec_test.go`, `manager/start_test.go`, `manager/secrets_test.go`

**Interfaces:**
- Consumes: Task 3's `storage.IdentityFiles` and `GuestIdentity`.
- Produces, in `wire`: `Protocol = 6`; `Setup.Identity Identity`; `Identity{Hostname, Address, Gateway string; DNS []string}` with the spec's JSON tags. In `agent`:
  ```go
  type Identifier interface {
  	Apply(id wire.Identity) error
  	Hostname() string
  }
  // OSIdentifier is the real one over os.Root("/"): its zero value is real; the
  // fields replace parts of it in tests.
  type OSIdentifier struct {
  	root        string                     // "" means "/"
  	sethostname func(name string) error    // unix.Sethostname
  	reload      func() error               // exec.Command("networkctl", "reload").Run with combined output in the error
  	hostname    atomic.Pointer[string]     // last applied, else the boot hostname read once
  }
  func Serve(ctx context.Context, conn io.ReadWriteCloser, r Runner, mnt Mounter, sw SecretWriter, fz Freezer, idf Identifier, version string) error
  ```
  `ExecRunner` gains `Identity Identifier`; when set, `HVM_WORKSPACE` is its `Hostname()`, else `ExecRunner.Hostname` as today. `Apply` holds `setupMu`, skips `etc/machine-id`, writes only files whose content differs through `replaceFile`'s logic moved to a shared helper, calls `sethostname` only when `etc/hostname` changed and `reload` only when the network file changed; a nil `Identifier` with a non-zero `Identity` answers `Error` `no identifier`, a zero `Identity` is skipped entirely so older tests stay valid. In `manager`, `setupFromRows(w, rows)` fills `Identity` from `w.Name`, `network.PlanFor(w.Idx)` (`GuestAddr.String()`, `Gateway.String()`) and `w.DNS`; `identityOf(w store.Workspace) wire.Identity` is the helper and is exported in `export_test.go` as `IdentityOf`.

- [ ] **Step 1: Write the failing tests**

```go
// agent/wire
func TestSetupCarriesIdentity(t *testing.T)   // round trip with Identity{Hostname: "demo2", Address: "172.16.0.6/30", Gateway: "172.16.0.5", DNS: []string{"1.1.1.1"}}; Protocol == 6
// agent
func TestServeSetupAppliesIdentityBeforeMounts(t *testing.T) // fake Identifier and fakeMounter sharing a call log: ["identity demo2", "hvm-data /home"]; Done
func TestServeSetupIdentityErrorIsErrorFrame(t *testing.T)   // fake returns errors.New("identity: write /etc/hostname: read-only file system"): Error frame with that text, no mount
func TestServeSetupNilIdentifier(t *testing.T)               // Identity set, idf nil: Error "no identifier"; zero Identity, idf nil: Done
func TestOSIdentifierWritesOnlyChangedFiles(t *testing.T)    // temp root pre-filled with IdentityFiles(id) for demo; Apply(same id): no file's mtime changes, sethostname and reload not called; Apply(id with Hostname demo2): etc/hostname and etc/hosts rewritten, sethostname("demo2") called once, reload not called; Apply(id with a new Address): network file rewritten, reload called once; etc/machine-id never touched even when it differs; Hostname() returns "demo2" after the first change
func TestOSIdentifierErrors(t *testing.T)                    // etc a regular file: "identity: write etc/hostname: ..." prefix; reload seam fails: "identity: networkctl reload: boom"
func TestExecRunnerHostnameFromIdentifier(t *testing.T)      // ExecRunner{Identity: fake{"demo2"}}: the command's env has HVM_WORKSPACE=demo2
// manager
func TestSetupCarriesWorkspaceIdentity(t *testing.T)         // SetupFromRows for a row Idx 1, Name "demo2", DNS ["1.1.1.1"]: Identity{"demo2", "172.16.0.6/30", "172.16.0.5", ["1.1.1.1"]}
func TestStartSendsIdentity(t *testing.T)                    // f.running(t, 1000, "demo"): f.agent.Setups()[last].Identity == IdentityOf(row)
```

`cmd/hvm-agent/main_test.go`'s three `serve` calls gain `&agent.OSIdentifier{}` after the freezer.

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./agent/... ./manager -run 'Identity|Identifier|Protocol' 2>&1 | tail -10`
Expected: build failures.

- [ ] **Step 3: Implement**

`OSIdentifier.Apply` opens `os.OpenRoot(root)`, and for each `IdentityFile` but `etc/machine-id` reads the current content through the root, compares, and replaces as `storage.replaceFile` does; move that helper and `mkdirAll` into a small exported pair in `storage` (`WriteFile(root *os.Root, rel, content string, mode fs.FileMode) error`) so the agent and `Finalize` share them. The boot hostname is `os.Hostname()` read on the first `Hostname()` call when nothing was applied.

- [ ] **Step 4: Run the packages**

Run: `go build ./... && go test -race ./agent/... ./cmd/hvm-agent ./manager ./guest/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add agent cmd/hvm-agent manager storage
git commit -m "feat(agent): protocol 6, the identity applied at every Setup"
```

### Task 5: the snapshot quota and the flag text

**Files:**
- Modify: `manager/create.go:177-205` (`checkSnapshotQuota`), `manager/suspend.go:131-141` (`reserveSnapshot`), `manager/manager.go:62-71` (`Quota` doc), `manager/export_test.go`, `cmd/hvmd/main.go:74`
- Test: `manager/create_test.go` or `manager/suspend_test.go` where the quota tests live, `cmd/hvmd/main_test.go`

**Interfaces:**
- Consumes: Task 2's `ListSnapshots`.
- Produces: `func (m *Manager) checkSnapshotQuota(ctx context.Context, w store.Workspace, request int) error`, usage as the global constraints say, `w.ID` excluded from the rows as today, snapshots never excluded; `Suspend` passes `snapshotGiB(w.MemoryMiB)`. `export_test.go`'s `CheckSnapshotQuota` takes the request. The flag help text becomes `GiB of snapshots one user may hold, labelled ones at their disk sizes and suspended workspaces at their memory (unset: the value of --max-disk-gib; 0: unlimited)`.

- [ ] **Step 1: Write the failing tests**

```go
func TestSnapshotQuotaCountsLabelledSnapshots(t *testing.T) // Quota{SnapshotGiB: 12}: a creating snapshot row of disk 10 and data 0 under owner 1000, a ready one of 1+1 under 1001; CheckSnapshotQuota(w of 1000, 2) passes with 10 in use; request 3 fails "quota exceeded: snapshot_gib: 10 in use, 3 requested, limit 12"; a suspended row of 2048 MiB adds 2
```

`cmd/hvmd`: the usage test, if one compares the text, gets the new sentence.

- [ ] **Step 2: Run it to see it fail**

Run: `go test ./manager -run SnapshotQuota -v 2>&1 | tail -5`
Expected: FAIL.

- [ ] **Step 3: Implement**

- [ ] **Step 4: Run the packages**

Run: `go test -race ./manager ./cmd/hvmd`
Expected: PASS, the 5a quota tests included.

- [ ] **Step 5: Commit**

```bash
git add manager cmd/hvmd
git commit -m "feat(manager): labelled snapshots count under the snapshot quota"
```

### Task 6: TakeSnapshot, ListSnapshots, RemoveSnapshot

**Files:**
- Create: `manager/snapshot.go`, `manager/snapshot_test.go`
- Modify: `api/api.go` (`Snapshot`, the paths comment), `manager/watch.go:42-44` (skip `snapshotting`), `manager/manager.go` (`createMu` doc)

**Interfaces:**
- Consumes: Task 1's `fscopy.Clone`, Task 2's snapshot methods and `StateSnapshotting`, Task 5's `checkSnapshotQuota`, existing `guest.Freeze`/`Thaw`, `freezeRequest`/`thawRequest`, `fcapi.PatchVMState`, `configureTimeout`, `killAndWait`, `cleanup`, `oneLine`, `lock`, `jailConfig`, `hostKeyPath`.
- Produces, in `api`:
  ```go
  type Snapshot struct {
  	Label       string    `json:"label"`
  	Source      string    `json:"source"`
  	State       string    `json:"state"`
  	SizeGiB     int       `json:"size_gib"`
  	CreatedAt   time.Time `json:"created_at"`
  	VCPUs       int       `json:"vcpus"`
  	MemoryMiB   int       `json:"memory_mib"`
  	DiskGiB     int       `json:"disk_gib"`
  	DNS         []string  `json:"dns"`
  	DataMount   string    `json:"data_mount,omitempty"`
  	DataGiB     int       `json:"data_gib,omitempty"`
  	DefaultUser string    `json:"default_user,omitempty"`
  }
  const PathSnapshots = "/v1/snapshots"
  ```
  In `manager`:
  ```go
  func (m *Manager) TakeSnapshot(ctx context.Context, ownerUID int, name, label string) (api.Snapshot, error)
  func (m *Manager) ListSnapshots(ctx context.Context, ownerUID int, all bool) ([]api.Snapshot, error)
  func (m *Manager) RemoveSnapshot(ctx context.Context, ownerUID int, label string) error
  func (m *Manager) snapshotDir(id string) string                 // <DataDir>/snapshots/<id>
  func snapshotToAPI(sn store.Snapshot) api.Snapshot             // SizeGiB = DiskGiB + DataGiB
  func checkLabel(label string) error                            // ErrInvalid with the global constraints' text
  // copyDisks clones rootfs.ext4, data.ext4 when withData, and the host key pair from src to dst.
  func copyDisks(src, dst string, withData bool) error
  // snapshotFiles returns the names copyDisks copies for a snapshot or workspace with or without a data disk.
  func snapshotFiles(withData bool) []string
  ```
  `TakeSnapshot` follows the spec's five steps; `pauseForCopy(ctx, w) (resume func() error, err error)` wraps freeze and pause and returns the resume-and-thaw closure the success and failure paths share; `Watch` skips `snapshotting` as it skips every state but `running` already, so the change is a doc line and a test.

- [ ] **Step 1: Write the failing tests**

In `snapshot_test.go`, helpers later tasks use:

```go
// snapshotOf takes label of the stopped or running workspace w and returns it ready.
func (f *fixture) snapshotOf(t *testing.T, w api.Workspace, label string) api.Snapshot
// snapshotPath returns the path of name under the snapshot dir of label for owner.
func (f *fixture) snapshotPath(t *testing.T, owner int, label, name string) string
```

```go
func TestTakeSnapshotOfRunningWorkspace(t *testing.T)   // NewMachine fixture; w := f.running; mutate vms/<id>/rootfs.ext4 at offset 1 MiB first; got := TakeSnapshot: State ready, Source "demo", SizeGiB 10, spec fields the row's; f.agent.Requests() ends [TypeFreeze, TypeThaw]; f.rec.Lines() ends ["PATCH /vm", "PATCH /vm"] with bodies Paused then Resumed; row running, LastError ""; snapshots/<id> 0700 with rootfs.ext4 0600 equal to the source bytes, ssh_host_ed25519_key and .pub present, no data.ext4; no "systemctl kill" call
func TestTakeSnapshotOfStoppedWorkspace(t *testing.T)   // no Freeze, no PATCH; row stopped; files copied; secrets of the workspace copied to SnapshotSecrets
func TestTakeSnapshotOfSuspendedWorkspace(t *testing.T) // f.suspended; take: no new agent request, no new PATCH, row suspended with its columns and <dir>/snapshot files intact
func TestTakeSnapshotWithDataDisk(t *testing.T)         // createWithData "/home" 3: data.ext4 copied, SizeGiB 13, DataMount "/home"; Freezes() last Paths ["/home"]
func TestTakeSnapshotRefusals(t *testing.T)             // label "Clean": the ErrInvalid text; starting row (under Lock): ErrBusy "busy: demo"; stopping row via SetState: "wrong workspace state: workspace is stopping"; same label twice: "snapshot clean already exists" with the first intact; Quota{SnapshotGiB: 5}: the ErrQuota text, no row and no directory
func TestTakeSnapshotFreezeErrorLeavesRunning(t *testing.T) // FailingFreeze: "freeze: ..." ; Thaw sent; row running; no snapshot row, no directory; no PATCH
func TestTakeSnapshotCopyErrorResumesInPlace(t *testing.T)  // DataDir's snapshots made a regular file beforehand so MkdirAll fails: error starts "copy: "; PATCH Resumed and Thaw sent; row running; no snapshot row
func TestTakeSnapshotThawErrorAfterCopyKeepsSnapshot(t *testing.T) // agent closing every connection after its first Freeze, as TestSuspendThawFailureAfterCreateErrorStops does: error contains "thaw: "; row stopped with both errors on one line; kill called; snapshot ready with its files
func TestTakeSnapshotOutlivesCancelledRequest(t *testing.T)    // ctx cancelled before the call on a running workspace: ready at the end, row running
func TestListAndRemoveSnapshots(t *testing.T)                   // two labels for 1000, one for 1001: ListSnapshots(1000,false) two by label, (0,true) three; RemoveSnapshot removes row and directory; unknown: "snapshot nope not found"; a row set creating by SetSnapshotState: "busy: clean" wrapping ErrBusy
func TestWatchSkipsSnapshotting(t *testing.T)                   // row set snapshotting with the unit shown inactive: watchOnce does not reap it
func TestRemoveWorkspaceKeepsSnapshots(t *testing.T)            // Remove of the source: ListSnapshots still has it, directory intact
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./manager -run 'TakeSnapshot|ListAndRemove|WatchSkips|KeepsSnapshots' 2>&1 | tail -5`
Expected: build failures.

- [ ] **Step 3: Implement `manager/snapshot.go` and the `api` type**

The copy reads `vms/<id>/` and writes `snapshotDir(sn.ID)` made with `MkdirAll` 0700. The `creating` row is inserted under `createMu` right after the quota check with `secretsOf(w)` from `m.st.Secrets`. Step 4's failure path ends as `abandonSuspend`'s does when the resume or the thaw fails: kill, `cleanup`, `stopped` with `oneLine(errors.Join(cause, err))`.

- [ ] **Step 4: Run the package**

Run: `go build ./... && go test -race ./manager`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add api manager
git commit -m "feat(manager): take, list and remove labelled snapshots"
```

### Task 7: Clone and Restore

**Files:**
- Create: `manager/clone.go`, `manager/restore.go`, `manager/clone_test.go`, `manager/restore_test.go`
- Modify: `manager/rebuild.go:209-214` (rename `restore` to `writeBack` and its two callers in `rebuild.go` and `resize.go`)

**Interfaces:**
- Consumes: Task 6's `copyDisks`, `snapshotDir`, `snapshotToAPI`; Task 2's `GetSnapshot`, `SnapshotSecrets`; existing `insert`, `checkQuota`, `reserve`, `writeBack`, `releaseStuck`, `UpdateSpec`, `SetDefaultUser`, `toAPI`.
- Produces:
  ```go
  func (m *Manager) Clone(ctx context.Context, ownerUID int, label, name string) (api.Workspace, error)
  func (m *Manager) Restore(ctx context.Context, ownerUID int, name, label string) (api.Workspace, error)
  ```
  `Clone` checks `name` with `spec.NamePattern` as `specFromCreate` does (`name: must match ..., got "..."`), builds the row from the snapshot as the spec says and calls `insert`, then `copyDisks(snapshotDir, dir, hasData)`, `SetDefaultUser`; a failure after the row exists is `errors.Join(err, os.RemoveAll(dir), m.st.Delete(ctx, id))` as `Create`'s. `Restore` follows the spec's four steps; the temporaries are `rootfs.ext4.new` and `data.ext4.new` through `fscopy.Clone`, renamed data first then root; a stale `.new` under `vms/<id>/` is removed before the copy.

- [ ] **Step 1: Write the failing tests**

```go
func TestCloneMakesStoppedWorkspace(t *testing.T)     // snapshot of createWithSecrets demo with data "/home" 3; Clone(1000, "clean", "demo2"): State stopped, Index 1, Address "172.16.0.6/30", DataMount "/home", DataGiB 3, VCPUs/MemoryMiB/DiskGiB/DNS the snapshot's, DefaultUser the snapshot's, ImageTag "hvm/1000/demo2", Secrets names the source's; vms/<id>/rootfs.ext4 and data.ext4 equal the snapshot's, host key files present; f.st.Secrets(id) values equal; then f.running(t, 1000, "demo2") boots and Setups()[last].Identity.Hostname == "demo2" with Address "172.16.0.6/30"
func TestCloneOfSnapshotWithoutData(t *testing.T)     // DataMount "", no data.ext4, Setups()[last].Mounts empty after a start
func TestCloneRefusals(t *testing.T)                  // unknown label: "snapshot nope not found"; creating label: same; name taken: "workspace demo already exists"; bad name: the ErrInvalid text; Quota{Workspaces: 1}: "quota exceeded: workspaces: 1 in use, 1 requested, limit 1"; nothing left under vms/ in each case
func TestCloneCopyFailureLeavesNothing(t *testing.T)  // snapshot's rootfs.ext4 removed by hand: error starts "copy: "; no row, no vms/<id>
func TestCloneOutlivesSource(t *testing.T)            // Remove the source, then Clone works
func TestRestoreReplacesDisksAndSpec(t *testing.T)    // demo with data 3; snapshot "clean"; write bytes into rootfs.ext4 and data.ext4; Restore: both files equal the snapshot's; row DiskGiB/DataGiB/DataMount/DefaultUser the snapshot's, VCPUs/MemoryMiB/DNS/secrets the row's own; no .new left; host key unchanged; State stopped
func TestRestoreDropsDataDiskTheSnapshotLacks(t *testing.T) // snapshot of a workspace without data into one with: data.ext4 gone, DataMount "", DataGiB 0
func TestRestoreSmallerSizesPassQuota(t *testing.T)   // workspace resized to 20 GiB via UpdateSpec, snapshot of 10: Quota{DiskGiB: 15} passes and the row ends at 10
func TestRestoreRefusals(t *testing.T)                // running: "wrong workspace state: workspace is running; run hvm stop first"; suspended: likewise with suspended; unknown label: not found; creating: not found; Quota{DiskGiB: 5} with a 10 GiB snapshot: the ErrQuota text, disks untouched; stuck workspace: ErrStuck as Rebuild
func TestRestoreCopyFailureWritesSpecBack(t *testing.T) // snapshot's rootfs.ext4 removed: "copy: ..."; row's sizes as before; old disks intact; no .new left
func TestRestoreRemovesStaleTemporaries(t *testing.T)   // a rootfs.ext4.new planted beforehand is gone after a successful restore
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./manager -run 'Clone|Restore' 2>&1 | tail -5`
Expected: build failures.

- [ ] **Step 3: Implement**

- [ ] **Step 4: Run the package**

Run: `go test -race ./manager`
Expected: PASS, including every `Rebuild` and `Resize` test after the rename.

- [ ] **Step 5: Commit**

```bash
git add manager
git commit -m "feat(manager): clone a workspace from a snapshot and restore one"
```

### Task 8: Reconcile

**Files:**
- Modify: `manager/reconcile.go:44-55` (`Reconcile`) and `:56-165` (the `snapshotting` case)
- Test: `manager/reconcile_test.go`

**Interfaces:**
- Consumes: Task 2's `ListSnapshots(ctx, 0, true)` and `DeleteSnapshot`, Task 6's `snapshotDir`, `thawRequest`, `fcapi.PatchVMState`, `instanceState`.
- Produces: `Reconcile` runs `m.sweepSnapshots(ctx)` after the rows: deletes every `creating` row with its directory, logged at info as `dropping interrupted snapshot`, removes every `snapshots/<id>/` without a row, logged the same way, and removes `rootfs.ext4.new` and `data.ext4.new` under every `stopped` row's directory. `reconcile` handles `StateSnapshotting` as the spec says, with `resumeInPlace(ctx, w) error` sending `PATCH /vm Resumed` then a best-effort `Thaw`.

- [ ] **Step 1: Write the failing tests**

```go
func TestReconcileSnapshottingPausedResumes(t *testing.T)   // seed "demo" snapshotting with the machine fake reporting Paused and the unit active: PATCH /vm Resumed sent, Thaw sent, row running, LastError ""; no kill
func TestReconcileSnapshottingRunningAdopts(t *testing.T)   // machine Running: row running, no PATCH, no kill
func TestReconcileSnapshottingUnreachableStops(t *testing.T) // recorder answering 500: killed, cleaned up, stopped with "interrupted during snapshot"
func TestReconcileSnapshottingDeadUnit(t *testing.T)        // unit loaded and inactive: stopped "interrupted during snapshot"; no unit: "unit not found after restart"
func TestReconcileSweepsCreatingSnapshots(t *testing.T)     // a creating row with a directory, a ready row, an orphan directory, a stopped row with rootfs.ext4.new: after Reconcile only the ready row and its directory remain and the .new is gone
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./manager -run 'ReconcileSnapshotting|Sweeps' 2>&1 | tail -5`
Expected: FAIL.

- [ ] **Step 3: Implement**

- [ ] **Step 4: Run the package and the flake watch**

Run: `go test -race ./manager && go test -race -count=10 ./manager -run 'Reconcile|TakeSnapshot' 2>&1 | tail -3`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add manager
git commit -m "feat(manager): reconcile interrupted snapshots and restores"
```

### Task 9: routes, client and the commands

**Files:**
- Modify: `api/api.go` (the three request types), `daemon/server.go:46-60` (interface), `:108-125` (routes), handlers; `client/client.go`; `cmd/hvm/main.go:80-100` (usage and the command map); `cmd/hvm/table.go`
- Create: `cmd/hvm/snapshot.go`
- Test: `daemon/server_test.go`, `client/client_test.go`, `cmd/hvm/main_test.go`, `cmd/hvm/snapshot_test.go` (new)

**Interfaces:**
- Produces: `daemon.Manager` gains `TakeSnapshot`, `ListSnapshots`, `RemoveSnapshot`, `Clone` and `Restore` with Task 6's and 7's signatures; `fakeManager` gains the five fields; routes `POST /v1/snapshots` (body `{"workspace","label"}`), `GET /v1/snapshots` (`?owner=`, `?all=` as `list`), `DELETE /v1/snapshots/{label}` (204), `POST /v1/snapshots/{label}/clone` (body `{"name"}`), `POST /v1/workspaces/{name}/restore` (body `{"label"}`); `statusOf` maps `store.ErrSnapshotNotFound` to 404 and `store.ErrSnapshotExists` to 409. `api` gains `SnapshotRequest{Workspace, Label string}`, `CloneRequest{Name string}`, `RestoreRequest{Label string}`. `client` gains:
  ```go
  func (c *Client) TakeSnapshot(ctx context.Context, workspace, label string) (api.Snapshot, error)
  func (c *Client) ListSnapshots(ctx context.Context) ([]api.Snapshot, error)
  func (c *Client) RemoveSnapshot(ctx context.Context, label string) error
  func (c *Client) Clone(ctx context.Context, label, name string) (api.Workspace, error)
  func (c *Client) Restore(ctx context.Context, name, label string) (api.Workspace, error)
  ```
  `cmd/hvm`: `snapshot` in the command map dispatching `take NAME LABEL`, `ls`, `rm LABEL` as `contextCmd` dispatches, usage on anything else; `clone LABEL NAME`; `restore NAME LABEL`; `writeSnapshotTable(w io.Writer, list []api.Snapshot, owner bool)` printing `LABEL SOURCE SIZE CREATED STATE` with SIZE as `<n> GiB`, CREATED as `2006-01-02 15:04` in local time and an OWNER column as `ls` adds it; the usage lines of the spec after `suspend`.

- [ ] **Step 1: Write the failing tests**

- `daemon`: extend `TestPeerUIDReachesManager` with the five requests; `TestSnapshotRoutes` (take answers the snapshot, list answers `[]` when nil, remove 204, clone and restore answer the workspace); `TestSnapshotErrorMapping` (`ErrSnapshotNotFound` 404, `ErrSnapshotExists` 409, `ErrBusy` 409, `ErrQuota` 403, `ErrInvalid` 400, `ErrState` 409); a bad body is 400.
- `client`: one test per call on the stub server, as `TestSuspendPostsAndDecodes`.
- `cmd/hvm`: `TestSnapshotTakePrintsNothing`, `TestSnapshotLsPrintsTable` (two rows, the header, sizes), `TestSnapshotRmPrintsNothing`, `TestSnapshotUsage` (no verb and an unknown verb exit 2 with the usage), `TestClonePrintsNothing`, `TestRestorePrintsNothing`; `TestUsage` if it compares the whole text.

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./daemon ./client ./cmd/hvm -run 'Snapshot|Clone|Restore|Usage|PeerUID' 2>&1 | tail -10`
Expected: build failures.

- [ ] **Step 3: Implement**

- [ ] **Step 4: Run the packages and build**

Run: `go build ./... && go test -race ./api ./daemon ./client ./cmd/hvm`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add api daemon client cmd/hvm
git commit -m "feat(hvm): snapshot take, ls, rm; clone; restore"
```

### Task 10: docs

**Files:**
- Modify: `README.md`, `docs/INSTALL.md:277`, `CLAUDE.md:30,34`, `docs/ROADMAP.md`, `docs/superpowers/specs/2026-10-15-phase5a-snapshots-design.md` (Quota section), `docs/superpowers/specs/2026-10-14-phase4b2-runtime-design.md` (`Protocol = 4` section), `docs/superpowers/specs/2026-10-12-phase2a-hvmd-core-design.md:87`, `docs/superpowers/specs/2026-10-12-hvm-architecture.md:128`

- [ ] **Step 1: README**

The usage block gains, after `hvm suspend demo`: `hvm snapshot take demo clean               # copy its disks to a labelled snapshot; a running one pauses for the copy`, `hvm snapshot ls                          # LABEL SOURCE SIZE CREATED STATE`, `hvm snapshot rm clean`, `hvm clone clean demo2                    # a new stopped workspace from the snapshot, spec and secrets included`, `hvm restore demo clean                   # stopped workspace: its disks replaced by the snapshot's`. A "Snapshots" subsection after "Suspend and resume" says what a snapshot holds, from which states it is taken and what the pause costs, what a clone inherits and that `hvm rebuild -f hvm.yaml` makes it Dockerfile-backed, what a restore replaces and keeps, that snapshots outlive their source, the quota sentence, and the exact refusals. "What lives on the host" adds `/var/lib/hvm/snapshots/<id>/` with its four files and modes. "Restarts and reboots" adds the `snapshotting` rule and the sweep. Known limitations: replace the protocol 5 paragraph with protocol 6; add the clone's shared host key and machine-id, the host key after a cross-workspace restore, the identity re-asserted at every start, a snapshot being as old as its agent, and the pause on ext4. Smoke checks 36 to 42:

```
36. `hvm exec demo -- sh -c 'sleep 600 & echo $! > /tmp/pid'`, `hvm snapshot take demo clean`
    returns within a few seconds with `hvm snapshot ls` showing `clean demo 13 GiB ... ready`
    and `/var/lib/hvm/snapshots/<id>/rootfs.ext4` present; `hvm exec demo -- sh -c 'kill -0 $(cat /tmp/pid)'`
    exits 0 and `hvm ls` shows `running`.
37. `hvm clone clean demo2` prints nothing and `hvm ls` shows `demo2 stopped 172.16.0.6/30`;
    `hvm start demo2` boots; `hvm ssh demo2 -- hostname` prints `demo2`,
    `hvm ssh demo2 -- ip -4 addr show eth0` shows `172.16.0.6/30`, and a file written in
    `demo` before check 36 is there; `hvm exec demo2 -- cat /run/hvm/secrets/GITHUB_TOKEN` prints `x`.
38. `hvm exec demo -- rm /home/ubuntu/kept` (the file of check 31), `hvm restore demo clean` prints
    `hvm: wrong workspace state: workspace is running; run hvm stop first`; `hvm stop demo`,
    `hvm restore demo clean`, `hvm start demo`, `hvm exec demo -- cat /home/ubuntu/kept` prints `kept`.
39. `hvm rm demo2 --force`; `hvm snapshot ls` still lists `clean`; `hvm clone clean demo2` works again.
40. `hvm snapshot rm clean` prints nothing; `hvm snapshot ls` is empty; `hvm clone clean demo3` prints
    `hvm: snapshot clean not found`.
41. With hvmd restarted with `--max-snapshot-gib 5`, `hvm snapshot take demo clean` prints
    `hvm: quota exceeded: snapshot_gib: 0 in use, 13 requested, limit 5` and nothing is under
    `/var/lib/hvm/snapshots/`.
42. A workspace left from 5a: `hvm start` prints `hvm: agent: protocol 5 not supported; run hvm rebuild`
    and one `GITHUB_TOKEN=x hvm rebuild -f hvm.yaml` makes it start.
```

- [ ] **Step 2: INSTALL.md, CLAUDE.md, the roadmap and the amended specs**

INSTALL.md's `--max-snapshot-gib` row says "GiB of snapshots one user may hold, labelled ones at their disk sizes and suspended workspaces at their memory; 0 for unlimited". CLAUDE.md's create paragraph says `storage.Finalize` and the agent share `IdentityFiles`; its guest-sessions paragraph says protocol 6 and that `Setup` carries the identity; its Start paragraph gets one sentence naming `hvm snapshot take`, `hvm clone` and `hvm restore`. ROADMAP.md: a `5b` row "Snapshots: labelled, clone and restore" Done with the date, a `### 5b: labelled snapshots` section in the style of 5a naming the spec, the plan and the decisions carried in, and the `5: later` row unchanged. The 5a spec's Quota section, the 4b-2 spec's `Protocol = 4` section, the 2a spec's step 4 and the architecture spec's snapshot row each get `Amended in 5b: ...; see 2026-10-15-phase5b-labelled-snapshots-design.md.` naming the change.

- [ ] **Step 3: Check the prose**

Run: `grep -nP '\x{2014}' README.md docs/INSTALL.md CLAUDE.md docs/ROADMAP.md docs/superpowers/specs/2026-10-15-phase5b-labelled-snapshots-design.md; go test ./spec -run Example`
Expected: no em-dash lines; PASS.

- [ ] **Step 4: Commit**

```bash
git add README.md docs CLAUDE.md
git commit -m "docs: labelled snapshots, clone and restore, smoke checks 36 to 42, roadmap 5b"
```

### Task 11: whole-branch verification

- [ ] **Step 1: The CI commands**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./... 2>&1 | tail -30`
Expected: every package `ok`, the root-only tests printing their skips under `-v` only.

- [ ] **Step 2: The flake watch**

Run: `go test -race -count=20 ./manager -run 'TakeSnapshot|Clone|Restore|Reconcile' 2>&1 | tail -3`
Expected: `ok` with no failure in 20 runs.

- [ ] **Step 3: Install and run the smoke checks on this host**

Run: `sudo scripts/install.sh`, then README checks 1, 2, 20, 31 (for the `kept` file), 36 to 42, and 3 to 6 and 30 afterwards to confirm nothing else moved. Record each result; a failure is a bug to fix in its task's files with a test, not a note.

- [ ] **Step 4: Commit any fix, then hand over**

The branch is ready for the final review; the merge is a fast-forward of `phase5b-labelled-snapshots` into `main` once the review passes.
