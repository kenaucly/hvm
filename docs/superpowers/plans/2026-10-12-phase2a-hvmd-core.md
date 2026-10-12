# HVM Phase 2a: hvmd core — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A root daemon `hvmd` that owns workspace state in SQLite, builds workspaces from an uploaded Dockerfile and context, runs each VM as a transient systemd unit, re-adopts running VMs after a restart, and a local CLI `hvm` that drives it over a Unix socket with the caller's uid as the workspace owner.

**Architecture:** Phase 1's library packages stay; `vmm` loses its child-process `Machine` and instead exposes the jailer argv and `Configure`, because `systemd-run` now starts Firecracker. New packages: `store` (SQLite), `vmunit` (systemd-run/systemctl through `run.Runner`), `buildctx` (safe tar extraction and `.dockerignore`-aware packing), `api` (wire types), `manager` (orchestration under a per-workspace lock), `daemon` (HTTP on a Unix socket with `SO_PEERCRED`), `client`, and the two binaries. Every host command still goes through `run.Runner`, so everything but the final end-to-end task is unit-testable without root or KVM.

**Tech Stack:** Go 1.24 (apt `golang-go` 1.24.4 on the dev host), stdlib plus `gopkg.in/yaml.v3`, `golang.org/x/term`, `golang.org/x/sys`, `modernc.org/sqlite`; testify in tests only. systemd 257, Firecracker and jailer v1.17.0, Docker with buildx.

**Spec:** `docs/superpowers/specs/2026-10-12-phase2a-hvmd-core-design.md`. It implements step 2 of `docs/superpowers/specs/2026-10-12-hvm-architecture.md` minus the guest agent (phase 2b). Deferred phase 1 findings live in `docs/superpowers/plans/2026-10-12-phase1-followups.md`; the ones this plan picks up are named in the task that fixes them.

## Global Constraints

- Module `github.com/kenaucly/hvm`; Go 1.24. Note `os.Root` in 1.24 has `Open`, `OpenFile`, `Mkdir`, `Lstat`, `Stat`, `Remove` but **no** `Symlink`, `Link` or `Chmod`.
- Runtime dependencies are limited to `gopkg.in/yaml.v3`, `golang.org/x/term`, `golang.org/x/sys`, `modernc.org/sqlite`. `github.com/stretchr/testify` in `_test.go` files only.
- Every host command (`docker`, `tar`, `mkfs.ext4`, `ip`, `sysctl`, `nft`, `iptables`, `systemd-run`, `systemctl`, `firecracker --version`) goes through `internal/run.Runner`. No `os/exec` outside `internal/run`.
- Every VM runs through the jailer. API socket inside the jail: `/run/firecracker.socket`; Firecracker's log inside the jail: `/firecracker.log`.
- Workspace id: 12 lowercase hex chars from 6 random bytes. Unit `hvm-vm-<id>.service`, jail ID `<id>`, directory `<data-dir>/vms/<id>`.
- Network index `idx` 0..16383 (`network.MaxIndex`), smallest free at create. Tap `hvm<idx>`, addresses `network.PlanFor(idx)`, VM uid and gid `10000+idx`.
- States: `stopped`, `starting`, `running`, `stopping`. `last_error` empty on success.
- Image tag `hvm/<owner_uid>/<name>`; the user build stage tags `<image_tag>:user`.
- Defaults: data dir `/var/lib/hvm`, socket `/run/hvm/hvmd.sock` mode 0666 in `/run/hvm` 0755, kernel `/opt/hvm/vmlinux`, firecracker `/opt/hvm/bin/firecracker`, jailer `/opt/hvm/bin/jailer`, poll interval 2 s, max context 1 GiB, stop grace 10 s, API ready timeout 5 s, reconcile socket timeout 2 s, kill wait 5 s, log follow poll 250 ms, unit status poll 200 ms.
- Files: `rootfs.ext4` 0600, `console.log` 0600 (created by systemd under `UMask=0077`), `firecracker.log` 0600, `vms/<id>` 0700, `hvm.db` 0600.
- Timestamps are UTC, stored as RFC 3339 with nanoseconds (`time.RFC3339Nano`).
- Errors returned to clients are `{"error": "..."}`; status mapping: 400 `manager.ErrInvalid`, 403 non-root `owner`, 404 `store.ErrNotFound`, 409 `store.ErrExists`, `store.ErrNoIndex`, `manager.ErrState`, `manager.ErrBusy`, 500 otherwise.
- Non-root callers see and act on their own workspaces only; uid 0 sees everything and may pass `owner`.
- Tests must pass without root and without KVM (`go vet ./... && go test ./...`); root-only assertions are guarded by `os.Geteuid() == 0`. Keep Unix socket paths under 108 bytes (`t.TempDir()` is fine; do not nest deeper).
- Commit messages follow phase 1: `feat(pkg): ...`, `refactor(pkg): ...`, `docs: ...`.
- Out of scope: guest agent, `exec`, port forwarding, SSH, data disk, rebuild, secrets, snapshots, per-user resource limits, restarting workspaces after a host reboot.

## Review Focus

1. **A malicious or careless build context** (tar entries `../x`, `/etc/passwd`, a symlink to `/` followed by a file through it, a hard link, a device node). Expected: extraction fails with a message naming the entry and nothing is written outside the workspace's `build/context`. Tests: Task 5 `TestExtractRejectsEscapingPaths`, `TestExtractRejectsSpecialEntries`, `TestExtractDoesNotFollowSymlinkOut`.
2. **hvmd restarts (or crashes) while a VM is running.** Expected: after restart `hvm ls` still says `running`, `hvm logs -f` keeps working and `hvm stop` shuts the guest down cleanly without a second jail or tap being made. Tests: Task 8 `TestReconcileAdoptsRunningVM`; Task 12 end-to-end step 6.
3. **Two commands race on one workspace** (`hvm start demo` twice, or `hvm stop` during a long create). Expected: the second gets 409 `busy`, never a second `systemd-run`. Tests: Task 6 `TestConcurrentActionsReturnErrBusy`, Task 7 `TestStartWhileStartingIsBusy`.
4. **Firecracker fails to come up** (unit exits before the API answers, or a PUT is rejected). Expected: `hvm start` fails with the unit's result or the API fault, the row is `stopped` with that `last_error`, and no unit, tap or jail is left. Tests: Task 7 `TestStartFailsWhenUnitDiesBeforeReady`, `TestStartFailsWhenConfigureRejected`.
5. **One user tries to reach another user's workspace** (`hvm inspect demo` where `demo` belongs to uid 1000, or `--owner 1000` as non-root). Expected: 404 for the first (not 403, which would leak existence), 403 for the second. Tests: Task 3 `TestGetAndListByOwner`, Task 9 `TestResolveOwner`, `TestPeerUIDReachesManager`.

---

### Task 1: `run.Output`, `Exec.Stderr` and `fcapi.GetInstanceInfo`

**Files:**
- Modify: `internal/run/run.go`, `vmm/fcapi/client.go`
- Test: `internal/run/run_test.go`, `vmm/fcapi/client_test.go`

**Interfaces:**
- Produces (`internal/run`):
  ```go
  type Runner interface {
      Run(ctx context.Context, name string, args ...string) error
      Output(ctx context.Context, name string, args ...string) ([]byte, error)
  }
  type Exec struct{ Stdout, Stderr io.Writer } // Run: child stdout -> Stdout. Both: child stderr is copied to Stderr when set, and its last 4 KiB go into a failure's error.
  type Fake struct {
      Calls   []string          // name and args joined by single spaces; Run and Output both append
      Fail    map[string]error  // prefix match on the joined call; checked first by both methods
      Outputs map[string]string // prefix match; Output returns the value; no match returns empty output and nil error
  }
  ```
  `Exec.Output` captures the child's stdout and returns it (it does not go to `Stdout`). Error format for both methods: `"<name> <args>: <err>: <stderr tail>"`, and when the tail is empty `"<name> <args>: <err>"` with no trailing `: ` (phase 1 follow-up).
- Produces (`vmm/fcapi`):
  ```go
  type InstanceInfo struct {
      ID         string `json:"id"`
      State      string `json:"state"` // "Not started", "Running" or "Paused"
      VMMVersion string `json:"vmm_version"`
  }
  func (c *Client) GetInstanceInfo(ctx context.Context) (InstanceInfo, error) // GET /, non-2xx -> *APIError wrapped as "GET /: ..."
  ```

- [ ] **Step 1: Write the failing tests**

```go
// internal/run/run_test.go (add; keep the existing tests)
func TestExecOutputCapturesStdout(t *testing.T) {
    out, err := run.Exec{}.Output(ctx, "sh", "-c", "echo hi; echo noise >&2")
    require.NoError(t, err)
    assert.Equal(t, "hi\n", string(out))
}

func TestExecOutputErrorCarriesStderrTail(t *testing.T) {
    _, err := run.Exec{}.Output(ctx, "sh", "-c", "echo bad >&2; exit 3")
    require.EqualError(t, err, "sh -c echo bad >&2; exit 3: exit status 3: bad")
}

func TestExecCopiesStderr(t *testing.T) {
    var buf bytes.Buffer
    require.NoError(t, run.Exec{Stderr: &buf}.Run(ctx, "sh", "-c", "echo progress >&2"))
    assert.Equal(t, "progress\n", buf.String())
}

func TestExecErrorWithoutStderrHasNoTrailingColon(t *testing.T) {
    err := run.Exec{}.Run(ctx, "sh", "-c", "exit 2")
    require.EqualError(t, err, "sh -c exit 2: exit status 2")
}

func TestFakeOutputs(t *testing.T) {
    f := &run.Fake{
        Outputs: map[string]string{"systemctl show": "ActiveState=active\n"},
        Fail:    map[string]error{"systemctl kill": errors.New("boom")},
    }
    out, err := f.Output(ctx, "systemctl", "show", "-p", "ActiveState", "x.service")
    require.NoError(t, err)
    assert.Equal(t, "ActiveState=active\n", string(out))
    out, err = f.Output(ctx, "nft", "list")
    require.NoError(t, err)
    assert.Empty(t, out)
    _, err = f.Output(ctx, "systemctl", "kill", "x")
    assert.EqualError(t, err, "boom")
    assert.Equal(t, []string{"systemctl show -p ActiveState x.service", "nft list", "systemctl kill x"}, f.Calls)
}
```

```go
// vmm/fcapi/client_test.go (add)
func TestGetInstanceInfo(t *testing.T) {
    srv := fcapitest.NewRecorderBody(t, 200, `{"id":"demo","state":"Running","vmm_version":"1.17.0","app_name":"Firecracker"}`)
    info, err := New(srv.Socket).GetInstanceInfo(ctx)
    require.NoError(t, err)
    assert.Equal(t, InstanceInfo{ID: "demo", State: "Running", VMMVersion: "1.17.0"}, info)
    assert.Equal(t, "GET /", srv.Last().Line())
}

func TestGetInstanceInfoError(t *testing.T) {
    srv := fcapitest.NewRecorderBody(t, 500, `{"fault_message":"nope"}`)
    _, err := New(srv.Socket).GetInstanceInfo(ctx)
    var apiErr *APIError
    require.ErrorAs(t, err, &apiErr)
    assert.Equal(t, 500, apiErr.Status)
    assert.Equal(t, "nope", apiErr.FaultMessage)
}
```

Use whichever test package name (`fcapi` or `fcapi_test`) the existing file already uses.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/run/ ./vmm/fcapi/`
Expected: FAIL, `undefined` for `Output`, `Stderr`, `Outputs`, `GetInstanceInfo`

- [ ] **Step 3: Implement `Exec.Output`, `Exec.Stderr`, `Fake.Output`, `Fake.Outputs` and `GetInstanceInfo`**

`Exec`: when `Stderr` is set, the child's stderr is an `io.MultiWriter(Stderr, tail)`. `GetInstanceInfo` reuses `send` and `newAPIError`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./... && go test ./...`
Expected: PASS (the whole tree still compiles: nothing else implements `Runner`)

- [ ] **Step 5: Commit**

```bash
git add internal/run vmm/fcapi
git commit -m "feat(run,fcapi): Runner.Output, Exec.Stderr and GetInstanceInfo"
```

---

### Task 2: `vmm` for an externally supervised Firecracker

**Files:**
- Modify: `vmm/jail.go`, `vmm/machine.go`
- Create: `vmm/configure.go` (move `MachineConfig`, `DefaultBootArgs`, `Configure` here)
- Test: `vmm/jail_test.go`, `vmm/machine_test.go` (rename `configure` → `Configure`, `JailerCommand` tests → `JailerArgs`)

**Interfaces:**
- Produces:
  ```go
  const LogInJail = "/firecracker.log"
  type Jail struct {
      Dir, Root, SocketPath string
      LogPath string // Root + "/firecracker.log"
      // unexported id, execName as before
  }
  func JailFor(cfg JailConfig) (*Jail, error)        // layout only, nothing on disk; ErrInvalidJail as PrepareJail
  func PrepareJail(cfg JailConfig) (*Jail, error)    // as before, plus an empty LogPath file, 0600, chowned to UID:GID when root
  func JailerArgs(cfg JailConfig) ([]string, error)  // replaces JailerCommand; [JailerBin, "--id", ID, "--exec-file", FirecrackerBin, "--uid", U, "--gid", G, "--chroot-base-dir", base, "--cgroup-version", "2", "--", "--api-sock", "/run/firecracker.socket"]
  func RemoveJail(j *Jail) error                     // unchanged
  func Configure(ctx context.Context, api *fcapi.Client, cfg MachineConfig) error // exported phase 1 configure: machine-config, boot-source, drives/rootfs, network-interfaces/eth0, InstanceStart
  ```
  `MachineConfig` and `DefaultBootArgs` are unchanged. `Machine`/`Start`/`Wait`/`Stop` stay in this task (they are deleted in Task 12 together with the spike); `Start` now builds its `exec.Cmd` from `JailerArgs`.

- [ ] **Step 1: Write the failing tests**

Replace `TestJailerCommandArgs` and `TestJailerCommandDefaultsChrootBase` with:

```go
func TestJailerArgs(t *testing.T) {
    args, err := JailerArgs(JailConfig{ID: "1a2b3c4d5e6f", JailerBin: "/opt/hvm/bin/jailer", FirecrackerBin: "/opt/hvm/bin/firecracker", ChrootBase: "/srv/jailer", UID: 10003, GID: 10003})
    require.NoError(t, err)
    assert.Equal(t, []string{"/opt/hvm/bin/jailer", "--id", "1a2b3c4d5e6f", "--exec-file", "/opt/hvm/bin/firecracker",
        "--uid", "10003", "--gid", "10003", "--chroot-base-dir", "/srv/jailer", "--cgroup-version", "2",
        "--", "--api-sock", "/run/firecracker.socket"}, args)
}

func TestJailerArgsDefaultsChrootBaseAndValidates(t *testing.T) {
    args, err := JailerArgs(JailConfig{ID: "demo", JailerBin: "/j", FirecrackerBin: "/f"})
    require.NoError(t, err)
    assert.Contains(t, args, "/srv/jailer")
    _, err = JailerArgs(JailConfig{ID: "../demo", JailerBin: "/j", FirecrackerBin: "/f"})
    assert.ErrorIs(t, err, ErrInvalidJail)
}

func TestJailForLayoutTouchesNothing(t *testing.T) {
    base := t.TempDir()
    j, err := JailFor(JailConfig{ID: "demo", FirecrackerBin: "/x/firecracker", ChrootBase: base})
    require.NoError(t, err)
    assert.Equal(t, filepath.Join(base, "firecracker", "demo"), j.Dir)
    assert.Equal(t, filepath.Join(base, "firecracker", "demo", "root", "firecracker.log"), j.LogPath)
    assert.NoDirExists(t, j.Dir)
    _, err = JailFor(JailConfig{ID: "demo", FirecrackerBin: ""})
    assert.ErrorIs(t, err, ErrInvalidJail)
    require.NoError(t, RemoveJail(j)) // a JailFor jail is a valid RemoveJail argument
}

func TestPrepareJailCreatesEmptyLog(t *testing.T) {
    base := t.TempDir()
    kernel, rootfs := writeSources(t)
    cfg := JailConfig{ID: "demo", FirecrackerBin: "/x/firecracker", ChrootBase: base, KernelPath: kernel, RootfsPath: rootfs, UID: 10007, GID: 10007}
    j, err := PrepareJail(cfg)
    require.NoError(t, err)
    info, err := os.Stat(j.LogPath)
    require.NoError(t, err)
    assert.Equal(t, int64(0), info.Size())
    assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
    if os.Geteuid() == 0 {
        assert.Equal(t, uint32(10007), info.Sys().(*syscall.Stat_t).Uid)
    }
}
```

In `vmm/machine_test.go` change the two `configure(` calls to `Configure(`.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./vmm/`
Expected: FAIL to compile, `undefined: JailerArgs`, `JailFor`, `Configure`

- [ ] **Step 3: Implement `JailerArgs`, `JailFor`, `LogPath`, the log file in `PrepareJail`, and move `Configure` to `vmm/configure.go`**

`Start` in `machine.go` becomes `args, err := JailerArgs(cfg.Jail)` then `exec.Command(args[0], args[1:]...)`; `boot` calls `Configure`. Nothing else in `machine.go` changes.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./... && go test ./...`
Expected: PASS, including `cmd/hvm-spike` compiling

- [ ] **Step 5: Commit**

```bash
git add vmm
git commit -m "refactor(vmm): JailerArgs, JailFor, exported Configure and the jail's firecracker.log"
```

---

### Task 3: State store (`store`)

**Files:**
- Create: `store/store.go`, `store/schema.go`
- Modify: `go.mod`, `go.sum` (`go get modernc.org/sqlite@latest`, v1.60.1 or newer at the time of writing)
- Test: `store/store_test.go` (package `store`, so it can read `schemaVersion` and set `maxIndex`)

**Interfaces:**
- Produces:
  ```go
  var (
      ErrNotFound = errors.New("workspace not found")
      ErrExists   = errors.New("workspace already exists")
      ErrNoIndex  = errors.New("no free network index")
  )
  const (
      StateStopped  = "stopped"
      StateStarting = "starting"
      StateRunning  = "running"
      StateStopping = "stopping"
  )
  type Workspace struct {
      ID        string
      Name      string
      OwnerUID  int
      Idx       int
      State     string
      LastError string
      VCPUs, MemoryMiB, DiskGiB int
      DNS       []string // stored as a JSON array
      ImageTag, FirecrackerVersion, KernelPath string
      CreatedAt, UpdatedAt time.Time // UTC
  }
  type Store struct { /* db *sql.DB; maxIndex int (network.MaxIndex) */ }
  func Open(path string) (*Store, error)  // creates the file 0600, runs migrations, pragmas journal_mode=WAL busy_timeout=5000 foreign_keys=ON
  func (s *Store) Close() error
  func (s *Store) Create(ctx context.Context, w Workspace) (Workspace, error) // fills ID, Idx (smallest free in 0..maxIndex), State=stopped, LastError="", CreatedAt=UpdatedAt=now; ErrExists on (OwnerUID, Name) clash; ErrNoIndex
  func (s *Store) Get(ctx context.Context, ownerUID int, name string) (Workspace, error)
  func (s *Store) GetByID(ctx context.Context, id string) (Workspace, error)
  func (s *Store) List(ctx context.Context, ownerUID int, all bool) ([]Workspace, error) // all=true ignores ownerUID; ordered by owner_uid, name
  func (s *Store) SetState(ctx context.Context, id, state, lastError string) error      // also bumps updated_at; ErrNotFound
  func (s *Store) Delete(ctx context.Context, id string) error                           // ErrNotFound
  func (s *Store) NotStopped(ctx context.Context) ([]Workspace, error)
  ```
- Schema (migration 1), `schema.go`:
  ```sql
  CREATE TABLE schema_version (version INTEGER NOT NULL);
  CREATE TABLE workspaces (
      id TEXT PRIMARY KEY, name TEXT NOT NULL, owner_uid INTEGER NOT NULL,
      idx INTEGER NOT NULL UNIQUE, state TEXT NOT NULL, last_error TEXT NOT NULL DEFAULT '',
      vcpus INTEGER NOT NULL, memory_mib INTEGER NOT NULL, disk_gib INTEGER NOT NULL,
      dns TEXT NOT NULL, image_tag TEXT NOT NULL, firecracker_version TEXT NOT NULL,
      kernel_path TEXT NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
      UNIQUE (owner_uid, name));
  ```
  Migrations are a `[]string` applied in order inside one transaction each, with `schema_version` updated to the migration's 1-based number; `Open` on a current database runs nothing. Driver name `sqlite` (import `_ "modernc.org/sqlite"`), `db.SetMaxOpenConns(1)` so the pragmas apply to the only connection. `Create` runs in a `BEGIN IMMEDIATE` transaction: read all `idx` ordered, take the first gap from 0, insert.

- [ ] **Step 1: Write the failing tests**

```go
func open(t *testing.T) *Store {
    t.Helper()
    s, err := Open(filepath.Join(t.TempDir(), "hvm.db"))
    require.NoError(t, err)
    t.Cleanup(func() { _ = s.Close() })
    return s
}

func demo(name string, owner int) Workspace {
    return Workspace{Name: name, OwnerUID: owner, VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10, DNS: []string{"1.1.1.1"},
        ImageTag: fmt.Sprintf("hvm/%d/%s", owner, name), FirecrackerVersion: "Firecracker v1.17.0", KernelPath: "/opt/hvm/vmlinux"}
}

func TestOpenMigratesAndIsIdempotent(t *testing.T) {
    path := filepath.Join(t.TempDir(), "hvm.db")
    s, err := Open(path)
    require.NoError(t, err)
    v, err := s.schemaVersion(ctx)
    require.NoError(t, err)
    assert.Equal(t, 1, v)
    var mode string
    require.NoError(t, s.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode))
    assert.Equal(t, "wal", mode)
    _, err = s.Create(ctx, demo("a", 1))
    require.NoError(t, err)
    require.NoError(t, s.Close())
    s, err = Open(path)
    require.NoError(t, err)
    defer s.Close()
    rows, err := s.List(ctx, 0, true)
    require.NoError(t, err)
    assert.Len(t, rows, 1)
    info, err := os.Stat(path)
    require.NoError(t, err)
    assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestCreateFillsIdentity(t *testing.T) {
    s := open(t)
    w, err := s.Create(ctx, demo("demo", 1000))
    require.NoError(t, err)
    assert.Regexp(t, `^[0-9a-f]{12}$`, w.ID)
    assert.Equal(t, 0, w.Idx)
    assert.Equal(t, StateStopped, w.State)
    assert.Empty(t, w.LastError)
    assert.Equal(t, time.UTC, w.CreatedAt.Location())
    assert.Equal(t, w.CreatedAt, w.UpdatedAt)
    got, err := s.GetByID(ctx, w.ID)
    require.NoError(t, err)
    assert.Equal(t, w, got)
}

func TestCreatePicksSmallestFreeIndex(t *testing.T) {
    s := open(t)
    var ids []string
    for _, n := range []string{"a", "b", "c"} {
        w, err := s.Create(ctx, demo(n, 1))
        require.NoError(t, err)
        ids = append(ids, w.ID)
    }
    require.NoError(t, s.Delete(ctx, ids[1]))
    d, err := s.Create(ctx, demo("d", 1))
    require.NoError(t, err)
    assert.Equal(t, 1, d.Idx)
    e, err := s.Create(ctx, demo("e", 1))
    require.NoError(t, err)
    assert.Equal(t, 3, e.Idx)
}

func TestCreateNoFreeIndex(t *testing.T) {
    s := open(t)
    s.maxIndex = 0
    _, err := s.Create(ctx, demo("a", 1))
    require.NoError(t, err)
    _, err = s.Create(ctx, demo("b", 1))
    assert.ErrorIs(t, err, ErrNoIndex)
}

func TestCreateRejectsDuplicateNamePerOwner(t *testing.T) {
    s := open(t)
    _, err := s.Create(ctx, demo("demo", 1000))
    require.NoError(t, err)
    _, err = s.Create(ctx, demo("demo", 1000))
    assert.ErrorIs(t, err, ErrExists)
    _, err = s.Create(ctx, demo("demo", 1001))
    assert.NoError(t, err)
}

func TestGetAndListByOwner(t *testing.T) {
    s := open(t)
    for _, w := range []Workspace{demo("a", 1000), demo("b", 1000), demo("a", 1001)} {
        _, err := s.Create(ctx, w)
        require.NoError(t, err)
    }
    _, err := s.Get(ctx, 1001, "b")
    assert.ErrorIs(t, err, ErrNotFound)
    w, err := s.Get(ctx, 1001, "a")
    require.NoError(t, err)
    assert.Equal(t, 1001, w.OwnerUID)
    mine, err := s.List(ctx, 1000, false)
    require.NoError(t, err)
    assert.Equal(t, []string{"a", "b"}, names(mine))
    all, err := s.List(ctx, 0, true)
    require.NoError(t, err)
    assert.Len(t, all, 3)
    none, err := s.List(ctx, 0, false)
    require.NoError(t, err)
    assert.Empty(t, none)
}

func TestSetStateAndNotStopped(t *testing.T) {
    s := open(t)
    w, err := s.Create(ctx, demo("a", 1))
    require.NoError(t, err)
    ns, err := s.NotStopped(ctx)
    require.NoError(t, err)
    assert.Empty(t, ns)
    require.NoError(t, s.SetState(ctx, w.ID, StateRunning, ""))
    got, err := s.GetByID(ctx, w.ID)
    require.NoError(t, err)
    assert.Equal(t, StateRunning, got.State)
    assert.False(t, got.UpdatedAt.Before(w.UpdatedAt))
    ns, err = s.NotStopped(ctx)
    require.NoError(t, err)
    assert.Equal(t, []string{w.ID}, ids(ns))
    require.NoError(t, s.SetState(ctx, w.ID, StateStopped, "signal, exit status 9"))
    got, _ = s.GetByID(ctx, w.ID)
    assert.Equal(t, "signal, exit status 9", got.LastError)
    assert.ErrorIs(t, s.SetState(ctx, "000000000000", StateStopped, ""), ErrNotFound)
    assert.ErrorIs(t, s.Delete(ctx, "000000000000"), ErrNotFound)
}
```

`names` and `ids` are two-line test helpers.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./store/`
Expected: FAIL to compile, `undefined: Open`

- [ ] **Step 3: Implement the store**

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./... && go test ./store/`
Expected: PASS; `go mod tidy` leaves `modernc.org/sqlite` as a direct requirement and nothing unexpected.

- [ ] **Step 5: Commit**

```bash
git add go.mod go.sum store
git commit -m "feat(store): SQLite workspace store with migrations and index allocation"
```

---

### Task 4: Transient units (`vmunit`)

**Files:**
- Create: `vmunit/vmunit.go`
- Test: `vmunit/vmunit_test.go`

**Interfaces:**
- Produces:
  ```go
  func UnitName(id string) string // "hvm-vm-" + id, without ".service"
  type Spec struct {
      Unit        string   // from UnitName
      Description string
      ConsoleLog  string   // absolute path for StandardOutput=append:
      Argv        []string // jailer argv plus Firecracker's own flags
  }
  func Launch(ctx context.Context, r run.Runner, s Spec) error
  type Status struct {
      Loaded      bool   // LoadState != "not-found" and != ""
      Active      bool   // ActiveState is "active" or "activating"
      ActiveState string // "inactive" when systemctl printed nothing
      SubState    string
      Result      string
      MainPID     int
      ExitStatus  int    // ExecMainStatus
  }
  func GetStatus(ctx context.Context, r run.Runner, unit string) (Status, error)
  func Kill(ctx context.Context, r run.Runner, unit string) error
  func ResetFailed(ctx context.Context, r run.Runner, unit string) error
  ```
- Exact commands (`unit` is the bare name; `systemctl` gets `<unit>.service`):
  - `Launch`: `systemd-run --unit=<Unit> --quiet --property=StandardInput=null --property=StandardOutput=append:<ConsoleLog> --property=StandardError=inherit --property=UMask=0077 --property=Description=<Description> <Argv...>`. No `--collect`: a failed unit must stay loaded so `GetStatus` can read its `Result` and `ExecMainStatus`; `ResetFailed` unloads it during cleanup. `StandardError=inherit` duplicates stdout, so jailer errors land in `console.log` too.
  - `GetStatus`: `systemctl show -p LoadState -p ActiveState -p SubState -p MainPID -p ExecMainStatus -p Result <unit>.service`, parsed as `key=value` lines. A unit systemd does not know prints `LoadState=not-found`, `ActiveState=inactive`, `Result=success`; that is not an error.
  - `Kill`: `systemctl kill --signal=KILL <unit>.service`
  - `ResetFailed`: `systemctl reset-failed <unit>.service`

- [ ] **Step 1: Write the failing tests**

```go
func TestLaunchArgv(t *testing.T) {
    f := &run.Fake{}
    err := Launch(ctx, f, Spec{Unit: "hvm-vm-1a2b3c4d5e6f", Description: "HVM workspace demo (1a2b3c4d5e6f)",
        ConsoleLog: "/var/lib/hvm/vms/1a2b3c4d5e6f/console.log",
        Argv: []string{"/opt/hvm/bin/jailer", "--id", "1a2b3c4d5e6f", "--", "--api-sock", "/run/firecracker.socket", "--log-path", "/firecracker.log", "--level", "Warning"}})
    require.NoError(t, err)
    assert.Equal(t, []string{"systemd-run --unit=hvm-vm-1a2b3c4d5e6f --quiet --property=StandardInput=null " +
        "--property=StandardOutput=append:/var/lib/hvm/vms/1a2b3c4d5e6f/console.log --property=StandardError=inherit " +
        "--property=UMask=0077 --property=Description=HVM workspace demo (1a2b3c4d5e6f) " +
        "/opt/hvm/bin/jailer --id 1a2b3c4d5e6f -- --api-sock /run/firecracker.socket --log-path /firecracker.log --level Warning"}, f.Calls)
}

func TestLaunchPropagatesFailure(t *testing.T) {
    f := &run.Fake{Fail: map[string]error{"systemd-run": errors.New("Unit hvm-vm-x.service already exists")}}
    assert.ErrorContains(t, Launch(ctx, f, Spec{Unit: "hvm-vm-x"}), "already exists")
}

func TestGetStatus(t *testing.T) {
    cases := map[string]struct {
        out  string
        want Status
    }{
        "active":  {"LoadState=loaded\nActiveState=active\nSubState=running\nMainPID=4242\nExecMainStatus=0\nResult=success\n",
            Status{Loaded: true, Active: true, ActiveState: "active", SubState: "running", Result: "success", MainPID: 4242}},
        "activating": {"LoadState=loaded\nActiveState=activating\nSubState=start\nMainPID=1\nExecMainStatus=0\nResult=success\n",
            Status{Loaded: true, Active: true, ActiveState: "activating", SubState: "start", Result: "success", MainPID: 1}},
        "failed": {"LoadState=loaded\nActiveState=failed\nSubState=failed\nMainPID=0\nExecMainStatus=9\nResult=signal\n",
            Status{Loaded: true, ActiveState: "failed", SubState: "failed", Result: "signal", ExitStatus: 9}},
        "unknown": {"LoadState=not-found\nActiveState=inactive\nSubState=dead\nMainPID=0\nExecMainStatus=0\nResult=success\n",
            Status{ActiveState: "inactive", SubState: "dead", Result: "success"}},
        "empty": {"", Status{ActiveState: "inactive"}},
    }
    for name, c := range cases {
        t.Run(name, func(t *testing.T) {
            f := &run.Fake{Outputs: map[string]string{"systemctl show": c.out}}
            got, err := GetStatus(ctx, f, "hvm-vm-x")
            require.NoError(t, err)
            assert.Equal(t, c.want, got)
            assert.Equal(t, []string{"systemctl show -p LoadState -p ActiveState -p SubState -p MainPID -p ExecMainStatus -p Result hvm-vm-x.service"}, f.Calls)
        })
    }
}

func TestGetStatusPropagatesFailure(t *testing.T) {
    f := &run.Fake{Fail: map[string]error{"systemctl show": errors.New("no bus")}}
    _, err := GetStatus(ctx, f, "hvm-vm-x")
    assert.ErrorContains(t, err, "no bus")
}

func TestKillAndResetFailed(t *testing.T) {
    f := &run.Fake{}
    require.NoError(t, Kill(ctx, f, "hvm-vm-x"))
    require.NoError(t, ResetFailed(ctx, f, "hvm-vm-x"))
    assert.Equal(t, []string{"systemctl kill --signal=KILL hvm-vm-x.service", "systemctl reset-failed hvm-vm-x.service"}, f.Calls)
    assert.Equal(t, "hvm-vm-1a2b3c4d5e6f", UnitName("1a2b3c4d5e6f"))
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./vmunit/`
Expected: FAIL to compile, `undefined: Launch`

- [ ] **Step 3: Implement `vmunit`**

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./vmunit/ && go test ./vmunit/`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add vmunit
git commit -m "feat(vmunit): transient systemd units through run.Runner"
```

---

### Task 5: Build context tar (`buildctx`)

**Files:**
- Create: `buildctx/extract.go`, `buildctx/pack.go`, `buildctx/ignore.go`
- Modify: `go.mod` (`go get golang.org/x/sys@latest` makes it a direct requirement)
- Test: `buildctx/extract_test.go`, `buildctx/pack_test.go`, `buildctx/ignore_test.go`

**Interfaces:**
- Produces:
  ```go
  var ErrTooLarge = errors.New("build context exceeds size limit")
  func Extract(r io.Reader, dir string, maxBytes int64) error
  func Pack(contextDir string, w io.Writer) error
  func ReadIgnore(contextDir string) ([]string, error)       // <contextDir>/.dockerignore; missing file -> nil, nil; blank lines and "#" comments dropped; a leading "/" is stripped
  func Ignored(patterns []string, rel string) bool           // rel is slash-separated, relative to the context; last matching pattern wins; "!" negates
  ```
- `Extract` rules: `dir` must already exist and is opened with `os.OpenRoot`. For each header, `name := path.Clean(h.Name)`; reject unless `filepath.IsLocal(name)` (this covers absolute paths, `..`, and empty). `TypeDir` → `root.Mkdir(name, mode)` (an existing directory is fine). `TypeReg` → `root.OpenFile(name, O_WRONLY|O_CREATE|O_EXCL, mode)` and copy; the running total of regular-file bytes above `maxBytes` → `ErrTooLarge` (check the header `Size` before copying as well). `TypeSymlink` → open the parent directory through the root (`root.OpenFile(path.Dir(name), os.O_RDONLY, 0)`) and `unix.Symlinkat(h.Linkname, int(f.Fd()), path.Base(name))`; the target is stored verbatim and never resolved. Any other type (`TypeLink`, char, block, fifo, `TypeXGlobalHeader` is skipped silently) → error `"<name>: unsupported entry type"`. Because every open goes through the root, a symlink inside the tree pointing outside it causes a later write through it to fail with the root's error, never a write outside `dir`. Modes are `fs.FileMode(h.Mode) & 0o777`; mtimes and ownership are not preserved.
- `Pack` rules: walk `contextDir`; `rel` is the slash path relative to it; skip `.` itself. Directories are written as entries; a directory for which `Ignored` is true is skipped with its subtree unless some pattern starts with `!`, in which case the walk descends and judges each child. Regular files and symlinks (target verbatim) are written with their mode bits; sockets, devices and fifos are skipped. `.dockerignore` itself is always included.
- `Ignored` semantics (Docker's subset): a pattern is matched against the whole `rel`, segment by segment; `**` matches zero or more segments; within a segment `*` and `?` are `path.Match`; `*.log` therefore matches `b.log` but not `sub/b.log`, while `**/*.log` matches both. A pattern that matches a parent directory of `rel` matches `rel`.

- [ ] **Step 1: Write the failing tests**

```go
// extract_test.go
type entry struct {
    name, link, content string
    typ                 byte
    mode                int64
}

func tarOf(t *testing.T, entries ...entry) io.Reader { /* archive/tar into a bytes.Buffer; Size = len(content); default mode 0o644, 0o755 for dirs */ }

func TestExtractRoundTrip(t *testing.T) {
    dir := t.TempDir()
    err := Extract(tarOf(t,
        entry{name: "sub", typ: tar.TypeDir},
        entry{name: "sub/run.sh", typ: tar.TypeReg, content: "#!/bin/sh\n", mode: 0o755},
        entry{name: "Dockerfile.hvm", typ: tar.TypeReg, content: "FROM ubuntu:24.04\n"},
        entry{name: "link", typ: tar.TypeSymlink, link: "sub/run.sh"},
    ), dir, 1<<20)
    require.NoError(t, err)
    b, err := os.ReadFile(filepath.Join(dir, "sub", "run.sh"))
    require.NoError(t, err)
    assert.Equal(t, "#!/bin/sh\n", string(b))
    info, _ := os.Stat(filepath.Join(dir, "sub", "run.sh"))
    assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
    target, err := os.Readlink(filepath.Join(dir, "link"))
    require.NoError(t, err)
    assert.Equal(t, "sub/run.sh", target)
}

func TestExtractRejectsEscapingPaths(t *testing.T) {
    for _, name := range []string{"../x", "/etc/passwd", "a/../../x", ""} {
        t.Run(name, func(t *testing.T) {
            parent := t.TempDir()
            dir := filepath.Join(parent, "ctx")
            require.NoError(t, os.Mkdir(dir, 0o755))
            err := Extract(tarOf(t, entry{name: name, typ: tar.TypeReg, content: "x"}), dir, 1<<20)
            require.Error(t, err)
            assert.NoFileExists(t, filepath.Join(parent, "x"))
        })
    }
}

func TestExtractRejectsSpecialEntries(t *testing.T) {
    for _, typ := range []byte{tar.TypeLink, tar.TypeChar, tar.TypeBlock, tar.TypeFifo} {
        err := Extract(tarOf(t, entry{name: "a", typ: tar.TypeReg, content: "x"}, entry{name: "b", typ: typ, link: "a"}), t.TempDir(), 1<<20)
        assert.ErrorContains(t, err, "unsupported entry type")
    }
}

func TestExtractDoesNotFollowSymlinkOut(t *testing.T) {
    outside := t.TempDir()
    dir := t.TempDir()
    err := Extract(tarOf(t,
        entry{name: "out", typ: tar.TypeSymlink, link: outside},
        entry{name: "out/pwned", typ: tar.TypeReg, content: "x"},
    ), dir, 1<<20)
    require.Error(t, err)
    assert.NoFileExists(t, filepath.Join(outside, "pwned"))
    target, err := os.Readlink(filepath.Join(dir, "out"))
    require.NoError(t, err)
    assert.Equal(t, outside, target) // stored verbatim
}

func TestExtractSizeCap(t *testing.T) {
    big := strings.Repeat("x", 600)
    err := Extract(tarOf(t, entry{name: "a", typ: tar.TypeReg, content: big}, entry{name: "b", typ: tar.TypeReg, content: big}), t.TempDir(), 1000)
    assert.ErrorIs(t, err, ErrTooLarge)
}
```

```go
// ignore_test.go
func TestIgnored(t *testing.T) {
    cases := []struct {
        patterns []string
        rel      string
        want     bool
    }{
        {[]string{"*.log"}, "b.log", true},
        {[]string{"*.log"}, "sub/c.log", false},
        {[]string{"**/*.log"}, "sub/c.log", true},
        {[]string{"**/*.log"}, "c.log", true},
        {[]string{"node_modules"}, "node_modules/x/y.js", true},
        {[]string{"build", "!build/keep.txt"}, "build/keep.txt", false},
        {[]string{"build", "!build/keep.txt"}, "build/other.txt", true},
        {[]string{"/abs.txt"}, "abs.txt", true},
        {[]string{"?.txt"}, "a.txt", true},
        {[]string{"?.txt"}, "ab.txt", false},
        {nil, "anything", false},
    }
    for _, c := range cases {
        assert.Equal(t, c.want, Ignored(c.patterns, c.rel), "%v %q", c.patterns, c.rel)
    }
}

func TestReadIgnore(t *testing.T) {
    dir := t.TempDir()
    got, err := ReadIgnore(dir)
    require.NoError(t, err)
    assert.Nil(t, got)
    require.NoError(t, os.WriteFile(filepath.Join(dir, ".dockerignore"), []byte("# comment\n\n*.log\n/build\n!build/keep.txt\n"), 0o644))
    got, err = ReadIgnore(dir)
    require.NoError(t, err)
    assert.Equal(t, []string{"*.log", "build", "!build/keep.txt"}, got)
}
```

```go
// pack_test.go
func TestPackHonoursDockerignore(t *testing.T) {
    dir := t.TempDir()
    write := func(rel, content string) { /* MkdirAll parent, WriteFile */ }
    write(".dockerignore", "*.log\nnode_modules\n!important.log\n")
    write("Dockerfile.hvm", "FROM ubuntu:24.04\n")
    write("b.log", "")
    write("important.log", "")
    write("node_modules/x.js", "")
    write("sub/c.log", "")
    require.NoError(t, os.Symlink("Dockerfile.hvm", filepath.Join(dir, "df")))
    var buf bytes.Buffer
    require.NoError(t, Pack(dir, &buf))
    assert.ElementsMatch(t, []string{".dockerignore", "Dockerfile.hvm", "important.log", "sub", "sub/c.log", "df"}, tarNames(t, &buf))
}

func TestPackThenExtractRoundTrip(t *testing.T) {
    src := t.TempDir()
    // Dockerfile.hvm (0644), bin/run.sh (0755), link -> bin/run.sh
    var buf bytes.Buffer
    require.NoError(t, Pack(src, &buf))
    dst := t.TempDir()
    require.NoError(t, Extract(&buf, dst, 1<<20))
    info, err := os.Stat(filepath.Join(dst, "bin", "run.sh"))
    require.NoError(t, err)
    assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
    target, _ := os.Readlink(filepath.Join(dst, "link"))
    assert.Equal(t, "bin/run.sh", target)
}
```

`tarNames` reads every header name from the archive (directories without a trailing slash).

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./buildctx/`
Expected: FAIL to compile, `undefined: Extract`

- [ ] **Step 3: Implement `Extract`, `Pack`, `ReadIgnore` and `Ignored`**

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./buildctx/ && go test ./buildctx/`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add go.mod go.sum buildctx
git commit -m "feat(buildctx): safe context extraction and .dockerignore-aware packing"
```

---

### Task 6: API types and manager: create, get, list, remove, locking

**Files:**
- Create: `api/api.go`, `manager/manager.go` (Config, New, locks, errors, conversion), `manager/create.go`, `manager/remove.go`
- Modify: `spec/spec.go` (export `ApplyDefaults`)
- Test: `manager/manager_test.go` (package `manager_test`; helpers used by Tasks 7 and 8 too), `manager/create_test.go`, `spec/spec_test.go` (one test for `ApplyDefaults`)

**Interfaces:**
- Produces (`api`), no logic:
  ```go
  const (
      PathVersion    = "/v1/version"
      PathWorkspaces = "/v1/workspaces" // + "/{name}", "/{name}/start", "/{name}/stop", "/{name}/logs"
  )
  type Resources struct { VCPUs int `json:"vcpus"`; MemoryMiB int `json:"memory_mib"`; DiskGiB int `json:"disk_gib"` }
  type Network struct { DNS []string `json:"dns"` }
  type CreateSpec struct {
      Name       string    `json:"name"`
      Dockerfile string    `json:"dockerfile"` // relative to the context; default "Dockerfile.hvm"
      Resources  Resources `json:"resources"`
      Network    Network   `json:"network"`
  }
  type Workspace struct {
      ID string `json:"id"`; Name string `json:"name"`; OwnerUID int `json:"owner_uid"`; Index int `json:"index"`
      State string `json:"state"`; LastError string `json:"last_error"`
      VCPUs int `json:"vcpus"`; MemoryMiB int `json:"memory_mib"`; DiskGiB int `json:"disk_gib"`; DNS []string `json:"dns"`
      ImageTag string `json:"image_tag"`; FirecrackerVersion string `json:"firecracker_version"`; KernelPath string `json:"kernel_path"`
      CreatedAt time.Time `json:"created_at"`; UpdatedAt time.Time `json:"updated_at"`
      Address string `json:"address"`  // PlanFor(Index).GuestAddr, "172.16.0.2/30"
      Gateway string `json:"gateway"`  // PlanFor(Index).Gateway
      Unit    string `json:"unit"`     // "hvm-vm-<id>.service"
  }
  type VersionInfo struct { HVMD string `json:"hvmd"`; Firecracker string `json:"firecracker"`; Kernel string `json:"kernel"` }
  type ErrorResponse struct { Error string `json:"error"` }
  type CreateEvent struct { Log string `json:"log,omitempty"`; Workspace *Workspace `json:"workspace,omitempty"`; Error string `json:"error,omitempty"` }
  ```
- Produces (`spec`): `func (w *Workspace) ApplyDefaults()` — the existing unexported `applyDefaults`, exported; `Load` keeps calling it.
- Produces (`manager`):
  ```go
  var (
      ErrBusy    = errors.New("workspace busy")           // another action holds the lock
      ErrState   = errors.New("wrong workspace state")    // wrapped as "%w: workspace is <state>"
      ErrInvalid = errors.New("invalid request")          // wrapped around spec validation and context extraction errors
  )
  type Config struct {
      DataDir, Kernel, Firecracker, Jailer, FirecrackerVersion string
      ChrootBase   string        // default vmm.DefaultChrootBase; tests point it at a temp dir
      MaxContext   int64
      PollInterval time.Duration
      NewRunner    func(stdout io.Writer) run.Runner // production: run.Exec{Stdout: w, Stderr: w}; called with nil for commands whose output nobody reads
      APISocket    func(j *vmm.Jail) string          // production: j.SocketPath
  }
  func New(cfg Config, st *store.Store) *Manager
  func (m *Manager) Create(ctx context.Context, ownerUID int, cs api.CreateSpec, context io.Reader, log io.Writer) (api.Workspace, error)
  func (m *Manager) Get(ctx context.Context, ownerUID int, name string) (api.Workspace, error)
  func (m *Manager) List(ctx context.Context, ownerUID int, all bool) ([]api.Workspace, error)
  func (m *Manager) Remove(ctx context.Context, ownerUID int, name string, force bool) error // this task: ErrState unless stopped (force is wired to Stop in Task 7)
  ```
  Internals the later tasks build on: `func (m *Manager) lock(ownerUID int, name string) (unlock func(), err error)` using a `sync.Mutex`-guarded `map[string]bool` keyed `"<uid>/<name>"`, returning `ErrBusy` when held; `func (m *Manager) dir(id string) string` = `<DataDir>/vms/<id>`; `func toAPI(w store.Workspace) api.Workspace`; `func (m *Manager) jailConfig(w store.Workspace) vmm.JailConfig` = `{ID: w.ID, JailerBin, FirecrackerBin, ChrootBase, UID: 10000+w.Idx, GID: 10000+w.Idx, KernelPath: w.KernelPath, RootfsPath: <dir>/rootfs.ext4}`.
- `Create` in order: build a `spec.Workspace{Name, Build{Dockerfile: cs.Dockerfile}, Resources, Network}`, `ApplyDefaults`, `Validate`, and require `filepath.IsLocal(Build.Dockerfile)`; failures wrap `ErrInvalid`. Take the lock. `store.Create` with `ImageTag: "hvm/<uid>/<name>"`, `FirecrackerVersion`, `KernelPath: cfg.Kernel`. `MkdirAll(<dir>/build/context, 0700)`. `buildctx.Extract(context, <dir>/build/context, MaxContext)` (errors wrap `ErrInvalid`). `image.DockerBuildx{Run: NewRunner(log), WorkDir: <dir>/build}.Build(BuildRequest{ContextDir: <dir>/build/context, Dockerfile: <dir>/build/context/<Dockerfile>, Tag: ImageTag, OutputTar: <dir>/build/rootfs.tar})`. `Mkdir(<dir>/build/root)`, `storage.ExtractTar`, `storage.Finalize(GuestIdentity{Hostname: name, Addr: plan.GuestAddr, Gateway: plan.Gateway, DNS})`, `storage.MakeExt4(<dir>/rootfs.ext4, DiskGiB<<30)`, `RemoveAll(<dir>/build)`. Any error after `store.Create`: `RemoveAll(<dir>)`, `store.Delete`, return the error. The build log never receives hvmd's own text; only command output.
- `Remove`: lock; `Get`; `ErrState` unless `stopped`; `RemoveAll(<dir>)`; `NewRunner(nil).Run("docker", "rmi", ImageTag+":user")` with a failure logged through `log/slog` and ignored; `store.Delete`.

- [ ] **Step 1: Write the failing tests**

```go
// manager/manager_test.go — shared fixture
var ctx = context.Background()

// seqRunner is a run.Fake whose "systemctl show" output follows a script:
// each call takes the next entry, and the last entry repeats. A "systemctl kill"
// call replaces the script with afterKill. All methods are goroutine-safe.
type seqRunner struct {
    mu        sync.Mutex
    fake      run.Fake
    show      []string
    afterKill string
}
func (r *seqRunner) Run(ctx context.Context, name string, args ...string) error            { /* lock; if call has prefix "systemctl kill" and afterKill != "" { show = []string{afterKill} }; return r.fake.Run(...) */ }
func (r *seqRunner) Output(ctx context.Context, name string, args ...string) ([]byte, error) { /* lock; prefix "systemctl show" -> pop from show (keep last); else r.fake.Output */ }
func (r *seqRunner) calls() []string                                                        { /* copy under lock */ }
func (r *seqRunner) fail(prefix string, err error)                                           { /* set fake.Fail[prefix] under lock */ }

const (
    showActive   = "LoadState=loaded\nActiveState=active\nSubState=running\nMainPID=4242\nExecMainStatus=0\nResult=success\n"
    showExited0  = "LoadState=not-found\nActiveState=inactive\nSubState=dead\nMainPID=0\nExecMainStatus=0\nResult=success\n"
    showFailed1  = "LoadState=loaded\nActiveState=failed\nSubState=failed\nMainPID=0\nExecMainStatus=1\nResult=exit-code\n"
    showKilled   = "LoadState=loaded\nActiveState=failed\nSubState=failed\nMainPID=0\nExecMainStatus=9\nResult=signal\n"
)

type fixture struct {
    m      *Manager
    st     *store.Store
    r      *seqRunner
    rec    *fcapitest.Server
    data   string // DataDir
    chroot string // ChrootBase
}

// newFixture: DataDir and ChrootBase are t.TempDir()s; Kernel is a 1-byte temp file;
// Firecracker "/opt/hvm/bin/firecracker", Jailer "/opt/hvm/bin/jailer", FirecrackerVersion "Firecracker v1.17.0";
// MaxContext 1<<20; PollInterval 50ms; NewRunner returns r for any writer; rec is NewRecorder(t, 200) unless the
// test passes its own; APISocket returns rec.Socket.
func newFixture(t *testing.T) *fixture

// contextTar returns a tar with Dockerfile.hvm containing "FROM ubuntu:24.04\n".
func contextTar(t *testing.T) io.Reader

// create calls m.Create for owner/name with contextTar and io.Discard. storage.MakeExt4 creates the
// sparse rootfs.ext4 itself before running the (fake) mkfs, so the file exists for PrepareJail to link.
func (f *fixture) create(t *testing.T, owner int, name string) api.Workspace

// cfgWith returns a copy of the fixture's Config with fn applied; newFixtureWithRecorder is newFixture
// with the given recorder instead of NewRecorder(t, 200).
func (f *fixture) cfgWith(fn func(*Config)) Config
func newFixtureWithRecorder(t *testing.T, rec *fcapitest.Server) *fixture

// contextTarWith(t, name) is contextTar with the Dockerfile at name (parent directories included);
// tarWithEntry(t, name) is a tar holding one regular file called name, used for a hostile context.
func contextTarWith(t *testing.T, name string) io.Reader
func tarWithEntry(t *testing.T, name string) io.Reader
```

```go
// manager/create_test.go
func TestCreateBuildsAndRegisters(t *testing.T) {
    f := newFixture(t)
    var log bytes.Buffer
    w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo"}, contextTar(t), &log)
    require.NoError(t, err)
    assert.Equal(t, "demo", w.Name)
    assert.Equal(t, 1000, w.OwnerUID)
    assert.Equal(t, "stopped", w.State)
    assert.Equal(t, api.Resources{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10}, api.Resources{VCPUs: w.VCPUs, MemoryMiB: w.MemoryMiB, DiskGiB: w.DiskGiB})
    assert.Equal(t, []string{"1.1.1.1"}, w.DNS)
    assert.Equal(t, "hvm/1000/demo", w.ImageTag)
    assert.Equal(t, "172.16.0.2/30", w.Address)
    assert.Equal(t, "172.16.0.1", w.Gateway)
    assert.Equal(t, "hvm-vm-"+w.ID+".service", w.Unit)
    dir := filepath.Join(f.data, "vms", w.ID)
    ctxDir := filepath.Join(dir, "build", "context")
    calls := f.r.calls()
    assert.Equal(t, "docker buildx build --builder default --load -t hvm/1000/demo:user -f "+filepath.Join(ctxDir, "Dockerfile.hvm")+" "+ctxDir, calls[0])
    assert.Contains(t, calls[1], "--output type=tar,dest="+filepath.Join(dir, "build", "rootfs.tar"))
    assert.Contains(t, calls[2], "tar --numeric-owner")
    assert.Contains(t, calls[3], "mkfs.ext4")
    assert.Contains(t, calls[3], filepath.Join(dir, "rootfs.ext4"))
    assert.NoDirExists(t, filepath.Join(dir, "build"))
    row, err := f.st.Get(ctx, 1000, "demo")
    require.NoError(t, err)
    assert.Equal(t, w.ID, row.ID)
}

func TestCreateCustomSpec(t *testing.T) {
    f := newFixture(t)
    w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "big", Dockerfile: "docker/Dockerfile", Resources: api.Resources{VCPUs: 4, MemoryMiB: 4096, DiskGiB: 20}, Network: api.Network{DNS: []string{"9.9.9.9"}}}, contextTarWith(t, "docker/Dockerfile"), io.Discard)
    require.NoError(t, err)
    assert.Equal(t, 4, w.VCPUs)
    assert.Contains(t, f.r.calls()[0], "-f "+filepath.Join(f.data, "vms", w.ID, "build", "context", "docker", "Dockerfile"))
    info, err := os.Stat(filepath.Join(f.data, "vms", w.ID, "rootfs.ext4"))
    require.NoError(t, err)
    assert.Equal(t, int64(20)<<30, info.Size()) // MakeExt4 truncates the sparse disk to disk_gib
}

func TestCreateRejectsInvalidSpec(t *testing.T) {
    f := newFixture(t)
    for name, cs := range map[string]api.CreateSpec{
        "bad name":       {Name: "Demo"},
        "escaping file":  {Name: "demo", Dockerfile: "../Dockerfile"},
        "absolute file":  {Name: "demo", Dockerfile: "/Dockerfile"},
        "too many vcpus": {Name: "demo", Resources: api.Resources{VCPUs: 64}},
    } {
        t.Run(name, func(t *testing.T) {
            _, err := f.m.Create(ctx, 1000, cs, contextTar(t), io.Discard)
            assert.ErrorIs(t, err, ErrInvalid)
        })
    }
    assert.Empty(t, f.r.calls())
    rows, _ := f.st.List(ctx, 0, true)
    assert.Empty(t, rows)
}

func TestCreateDuplicateName(t *testing.T) {
    f := newFixture(t)
    f.create(t, 1000, "demo")
    _, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard)
    assert.ErrorIs(t, err, store.ErrExists)
    _, err = f.m.Create(ctx, 1001, api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard)
    assert.NoError(t, err)
}

func TestCreateFailureLeavesNothing(t *testing.T) {
    f := newFixture(t)
    f.r.fail("docker buildx build --builder default --output", errors.New("provisioning failed"))
    _, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard)
    require.ErrorContains(t, err, "provisioning failed")
    _, err = f.st.Get(ctx, 1000, "demo")
    assert.ErrorIs(t, err, store.ErrNotFound)
    entries, _ := os.ReadDir(filepath.Join(f.data, "vms"))
    assert.Empty(t, entries)
}

func TestCreateBadContextIsInvalid(t *testing.T) {
    f := newFixture(t)
    _, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo"}, tarWithEntry(t, "../x"), io.Discard)
    assert.ErrorIs(t, err, ErrInvalid)
    _, err = f.st.Get(ctx, 1000, "demo")
    assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestGetListRemove(t *testing.T) {
    f := newFixture(t)
    a := f.create(t, 1000, "a")
    f.create(t, 1001, "a")
    _, err := f.m.Get(ctx, 1001, "b")
    assert.ErrorIs(t, err, store.ErrNotFound)
    mine, err := f.m.List(ctx, 1000, false)
    require.NoError(t, err)
    assert.Len(t, mine, 1)
    all, err := f.m.List(ctx, 0, true)
    require.NoError(t, err)
    assert.Len(t, all, 2)
    require.NoError(t, f.m.Remove(ctx, 1000, "a", false))
    assert.NoDirExists(t, filepath.Join(f.data, "vms", a.ID))
    assert.Contains(t, f.r.calls(), "docker rmi hvm/1000/a:user")
    _, err = f.m.Get(ctx, 1000, "a")
    assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestRemoveRefusesRunning(t *testing.T) {
    f := newFixture(t)
    w := f.create(t, 1000, "a")
    require.NoError(t, f.st.SetState(ctx, w.ID, store.StateRunning, ""))
    err := f.m.Remove(ctx, 1000, "a", false)
    assert.ErrorIs(t, err, ErrState)
    assert.ErrorContains(t, err, "running")
}

func TestConcurrentActionsReturnErrBusy(t *testing.T) {
    f := newFixture(t)
    pr, pw := io.Pipe() // Create blocks in Extract until pw is closed
    done := make(chan error, 1)
    go func() { _, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo"}, pr, io.Discard); done <- err }()
    require.Eventually(t, func() bool { _, err := f.st.Get(ctx, 1000, "demo"); return err == nil }, time.Second, 5*time.Millisecond)
    err := f.m.Remove(ctx, 1000, "demo", false)
    assert.ErrorIs(t, err, ErrBusy)
    _, err = f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard)
    assert.ErrorIs(t, err, ErrBusy)
    pw.CloseWithError(errors.New("client went away"))
    assert.Error(t, <-done)
}
```

```go
// spec/spec_test.go (add)
func TestApplyDefaults(t *testing.T) {
    w := Workspace{Name: "demo"}
    w.ApplyDefaults()
    assert.Equal(t, Resources{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10}, w.Resources)
    assert.Equal(t, []string{"1.1.1.1"}, w.Network.DNS)
    assert.Equal(t, "Dockerfile.hvm", w.Build.Dockerfile)
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./manager/ ./spec/`
Expected: FAIL to compile, `undefined: New`, `ApplyDefaults`

- [ ] **Step 3: Implement `api`, `spec.ApplyDefaults`, `manager.New`, `Create`, `Get`, `List`, `Remove` and the lock**

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./... && go test ./...`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add api spec manager
git commit -m "feat(manager): create, inspect, list and remove workspaces under a per-workspace lock"
```

---

### Task 7: Manager start and stop

**Files:**
- Create: `manager/start.go`, `manager/stop.go`
- Modify: `manager/remove.go` (force)
- Test: `manager/start_test.go`, `manager/stop_test.go`

**Interfaces:**
- Consumes: Task 6 fixture, `vmm.PrepareJail`/`JailFor`/`JailerArgs`/`Configure`/`RemoveJail`, `vmunit`, `network`, `fcapi`.
- Produces:
  ```go
  func (m *Manager) Start(ctx context.Context, ownerUID int, name string) (api.Workspace, error)
  func (m *Manager) Stop(ctx context.Context, ownerUID int, name string, grace time.Duration) (api.Workspace, error) // grace <= 0 means 10 s
  func (m *Manager) cleanup(ctx context.Context, w store.Workspace) // copy firecracker.log out (best effort), RemoveJail(JailFor(jailConfig(w))), network.Teardown, vmunit.ResetFailed; every error logged, none returned
  func lastError(s vmunit.Status) string // "" when Result == "success" && ExitStatus == 0, else "<Result>, exit status <ExitStatus>"
  ```
- `Start`: lock; `Get`; `ErrState` unless `stopped`; `SetState(starting, "")`. Stages, each error prefixed with its stage name: `prepare jail` (`vmm.PrepareJail`), `network` (`Setup(plan, uid)`, `EnsureNAT`, `AllowForwardThroughDocker`), `launch` (`vmunit.Launch(Spec{Unit: UnitName(id), Description: "HVM workspace <name> (<id>)", ConsoleLog: <dir>/console.log, Argv: append(JailerArgs, "--log-path", "/firecracker.log", "--level", "Warning")})`), `wait for api` (`fcapi.New(APISocket(jail)).WaitReady` with a 5 s timeout; a goroutine polls `GetStatus` every 200 ms and cancels the wait when `!Active`, in which case the error is `"wait for api: unit exited: <Result>, exit status <N>"`), `configure` (`vmm.Configure(MachineConfig{VCPUs, MemoryMiB, BootArgs: DefaultBootArgs(runtime.GOARCH), Tap: plan.Tap, MAC: plan.MAC})`). Success: `SetState(running, "")`. Failure at or after `launch`: `vmunit.Kill` (error ignored), then `cleanup`, `SetState(stopped, "<stage>: <err>")`, return the error. Failure before `launch`: `cleanup`, same.
- `Stop`: lock; `Get`; `stopped` → return unchanged; `starting` → `ErrState`; `SetState(stopping, "")`. `SendCtrlAltDel` with a 2 s timeout, error ignored. Poll `GetStatus` every 200 ms until `!Active` or grace; on expiry `Kill` and poll up to 5 s more. Take the final status, `cleanup`, `SetState(stopped, lastError(status))`, return the row.
- `Remove` with `force` and a non-stopped row: call the unlocked stop path (lock is already held), then remove.

- [ ] **Step 1: Write the failing tests**

```go
// start_test.go
func TestStartHappyPath(t *testing.T) {
    f := newFixture(t)
    w := f.create(t, 1000, "demo")
    f.r.show = []string{showActive}
    got, err := f.m.Start(ctx, 1000, "demo")
    require.NoError(t, err)
    assert.Equal(t, "running", got.State)
    assert.Empty(t, got.LastError)
    dir := filepath.Join(f.data, "vms", w.ID)
    jail := filepath.Join(f.chroot, "firecracker", w.ID, "root")
    assert.FileExists(t, filepath.Join(jail, "rootfs.ext4"))
    assert.FileExists(t, filepath.Join(jail, "firecracker.log"))
    calls := f.r.calls()
    i := len(calls) - 1
    for ; i >= 0 && !strings.HasPrefix(calls[i], "systemd-run"); i-- {}
    require.GreaterOrEqual(t, i, 0, "systemd-run was called")
    assert.Equal(t, "systemd-run --unit=hvm-vm-"+w.ID+" --quiet --property=StandardInput=null --property=StandardOutput=append:"+filepath.Join(dir, "console.log")+
        " --property=StandardError=inherit --property=UMask=0077 --property=Description=HVM workspace demo ("+w.ID+") "+
        "/opt/hvm/bin/jailer --id "+w.ID+" --exec-file /opt/hvm/bin/firecracker --uid 10000 --gid 10000 --chroot-base-dir "+f.chroot+
        " --cgroup-version 2 -- --api-sock /run/firecracker.socket --log-path /firecracker.log --level Warning", calls[i])
    assert.Contains(t, calls[:i], "ip tuntap add dev hvm0 mode tap user 10000")
    assert.Contains(t, calls[:i], "nft list table ip hvm")
    assert.Contains(t, calls[:i], "iptables -n -L DOCKER-USER")
    lines := f.rec.Lines()
    assert.Equal(t, []string{"PUT /machine-config", "PUT /boot-source", "PUT /drives/rootfs", "PUT /network-interfaces/eth0", "PUT /actions"}, lines[len(lines)-5:])
    assert.Contains(t, f.rec.At(len(lines)-1).Body, "InstanceStart")
    assert.Contains(t, f.rec.At(len(lines)-2).Body, `"guest_mac":"06:00:AC:10:00:02"`)
    assert.Contains(t, f.rec.At(len(lines)-2).Body, `"host_dev_name":"hvm0"`)
}

func TestStartRefusesNonStopped(t *testing.T) {
    f := newFixture(t)
    w := f.create(t, 1000, "demo")
    require.NoError(t, f.st.SetState(ctx, w.ID, store.StateRunning, ""))
    _, err := f.m.Start(ctx, 1000, "demo")
    assert.ErrorIs(t, err, ErrState)
    assert.ErrorContains(t, err, "running")
}

func TestStartFailsAtNetwork(t *testing.T) {
    f := newFixture(t)
    w := f.create(t, 1000, "demo")
    f.r.fail("ip tuntap add", errors.New("RTNETLINK answers: Operation not permitted"))
    _, err := f.m.Start(ctx, 1000, "demo")
    require.ErrorContains(t, err, "network: ")
    row, _ := f.st.GetByID(ctx, w.ID)
    assert.Equal(t, "stopped", row.State)
    assert.Contains(t, row.LastError, "Operation not permitted")
    assert.NoDirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
    calls := f.r.calls()
    assert.NotContains(t, strings.Join(calls, "\n"), "systemd-run")
    assert.Contains(t, calls, "ip link del hvm0")
}

func TestStartFailsWhenUnitDiesBeforeReady(t *testing.T) {
    f := newFixture(t)
    f.m = New(f.cfgWith(func(c *Config) { c.APISocket = func(*vmm.Jail) string { return filepath.Join(t.TempDir(), "none.sock") } }), f.st)
    w := f.create(t, 1000, "demo")
    f.r.show = []string{showFailed1}
    start := time.Now()
    _, err := f.m.Start(ctx, 1000, "demo")
    require.ErrorContains(t, err, "wait for api: unit exited: exit-code, exit status 1")
    assert.Less(t, time.Since(start), 3*time.Second, "fails fast, not at the 5 s timeout")
    row, _ := f.st.GetByID(ctx, w.ID)
    assert.Equal(t, "stopped", row.State)
    assert.Equal(t, err.Error(), row.LastError)
    assert.Contains(t, f.r.calls(), "systemctl reset-failed hvm-vm-"+w.ID+".service")
    assert.NoDirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
}

func TestStartFailsWhenConfigureRejected(t *testing.T) {
    rec := fcapitest.NewRecorderFunc(t, func(w http.ResponseWriter, r *http.Request) { // GET /version must answer 200 for WaitReady
        if r.Method == http.MethodPut {
            w.WriteHeader(400)
            io.WriteString(w, `{"fault_message":"bad vcpu"}`)
        }
    })
    f := newFixtureWithRecorder(t, rec)
    w := f.create(t, 1000, "demo")
    f.r.show = []string{showActive}
    _, err := f.m.Start(ctx, 1000, "demo")
    require.ErrorContains(t, err, "configure: ")
    require.ErrorContains(t, err, "bad vcpu")
    row, _ := f.st.GetByID(ctx, w.ID)
    assert.Equal(t, "stopped", row.State)
    assert.Contains(t, f.r.calls(), "systemctl kill --signal=KILL hvm-vm-"+w.ID+".service")
    assert.Contains(t, f.r.calls(), "ip link del hvm0")
}

func TestStartWhileStartingIsBusy(t *testing.T) {
    f := newFixture(t)
    f.create(t, 1000, "demo")
    f.r.show = []string{showActive}
    f.rec = fcapitest.NewRecorderFunc(t, func(w http.ResponseWriter, r *http.Request) {
        if r.Method == http.MethodPut && r.URL.Path == "/actions" { time.Sleep(300 * time.Millisecond) }
    })
    f.m = New(f.cfgWith(func(c *Config) { c.APISocket = func(*vmm.Jail) string { return f.rec.Socket } }), f.st)
    done := make(chan error, 1)
    go func() { _, err := f.m.Start(ctx, 1000, "demo"); done <- err }()
    time.Sleep(100 * time.Millisecond)
    _, err := f.m.Start(ctx, 1000, "demo")
    assert.ErrorIs(t, err, ErrBusy)
    _, err = f.m.Stop(ctx, 1000, "demo", time.Second)
    assert.ErrorIs(t, err, ErrBusy)
    require.NoError(t, <-done)
    assert.Equal(t, 1, strings.Count(strings.Join(f.r.calls(), "\n"), "systemd-run"))
}
```

`fcapitest` addition in this task: `func NewRecorderFunc(t testing.TB, h http.HandlerFunc) *Server` records the request, then calls `h`; a handler that writes nothing yields status 200 with an empty body. `NewRecorderBody` becomes a wrapper around it.

```go
// stop_test.go
func (f *fixture) running(t *testing.T, owner int, name string) api.Workspace // create + show=[showActive] + Start, then returns the row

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
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./manager/`
Expected: FAIL to compile, `undefined: (*Manager).Start`

- [ ] **Step 3: Implement `Start`, `Stop`, `cleanup`, `lastError`, force-remove and `fcapitest.NewRecorderFunc`**

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./... && go test ./...`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add manager vmm/fcapi/fcapitest
git commit -m "feat(manager): start and stop workspaces as transient systemd units"
```

---

### Task 8: Manager reconcile, watcher and logs

**Files:**
- Create: `manager/reconcile.go`, `manager/watch.go`, `manager/logs.go`
- Test: `manager/reconcile_test.go`, `manager/watch_test.go`, `manager/logs_test.go`

**Interfaces:**
- Produces:
  ```go
  func (m *Manager) Reconcile(ctx context.Context) error // runs over store.NotStopped; returns the first store error, logs everything else
  func (m *Manager) Watch(ctx context.Context)           // blocks until ctx is done; ticks every Config.PollInterval
  func (m *Manager) Logs(ctx context.Context, ownerUID int, name string, follow bool, w io.Writer) error
  ```
- Reconcile, per row under the lock: `status := GetStatus`. If `status.Active`: `info, err := fcapi.New(APISocket(JailFor(...))).GetInstanceInfo` with a 2 s timeout. Then the first matching row of this table, top to bottom:
  | row state | unit | instance | action |
  | --- | --- | --- | --- |
  | `running` or `stopping` | active | `Running` | `SetState(running, "")`, nothing else touched |
  | `starting` | active | any | `Kill`, `cleanup`, `SetState(stopped, "interrupted before configure")` |
  | any | active | `Not started` or `Paused` | `Kill`, `cleanup`, `SetState(stopped, "interrupted before configure")` |
  | any | active | error/timeout | `Kill`, `cleanup`, `SetState(stopped, "api socket unreachable")` |
  | any | inactive, `Loaded` | | `cleanup`, `SetState(stopped, lastError(status))` |
  | any | not loaded | | `cleanup`, `SetState(stopped, "unit not found after restart")` |
- Watch: each tick, `List(0, true)`; for each `running` row, `GetStatus` (outside the lock); when `!Active`, try the lock (skip the row when busy), re-read the row, and if still `running`: `cleanup`, `SetState(stopped, lastError(status))`. A `GetStatus` error is logged and the row skipped.
- Logs: `Get` (owner check); open `<dir>/console.log` (a missing file is an empty log, not an error); copy everything to `w`; if `follow`, loop: sleep 250 ms (or return `nil` when `ctx` is done), copy new bytes, and return `nil` once the row is `stopped` and a read returned no bytes. Each write is followed by a `Flush()` if `w` implements `http.Flusher`.

- [ ] **Step 1: Write the failing tests**

```go
// reconcile_test.go
// seed puts a row in state with a prepared jail (vmm.PrepareJail under f.chroot) and returns it.
func (f *fixture) seed(t *testing.T, name, state string) store.Workspace

func TestReconcileAdoptsRunningVM(t *testing.T) {
    f := newFixtureWithRecorder(t, fcapitest.NewRecorderBody(t, 200, `{"id":"x","state":"Running","vmm_version":"1.17.0"}`))
    w := f.seed(t, "demo", store.StateRunning)
    f.r.show = []string{showActive}
    require.NoError(t, f.m.Reconcile(ctx))
    row, _ := f.st.GetByID(ctx, w.ID)
    assert.Equal(t, "running", row.State)
    assert.DirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
    calls := strings.Join(f.r.calls(), "\n")
    assert.NotContains(t, calls, "systemctl kill")
    assert.NotContains(t, calls, "ip link del")
    assert.Equal(t, "GET /", f.rec.Last().Line())
}

func TestReconcileAdoptsInterruptedStop(t *testing.T) { /* as above with StateStopping -> running */ }

func TestReconcileKillsStartingEvenIfRunning(t *testing.T) {
    f := newFixtureWithRecorder(t, fcapitest.NewRecorderBody(t, 200, `{"id":"x","state":"Running","vmm_version":"1.17.0"}`))
    w := f.seed(t, "demo", store.StateStarting)
    f.r.show = []string{showActive}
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
    require.NoError(t, f.m.Reconcile(ctx))
    row, _ := f.st.GetByID(ctx, w.ID)
    assert.Equal(t, "stopped", row.State)
    assert.Equal(t, "interrupted before configure", row.LastError)
    assert.Contains(t, f.r.calls(), "systemctl kill --signal=KILL hvm-vm-"+w.ID+".service")
}

func TestReconcileUnreachableSocket(t *testing.T) {
    f := newFixture(t)
    f.m = New(f.cfgWith(func(c *Config) { c.APISocket = func(*vmm.Jail) string { return filepath.Join(t.TempDir(), "none.sock") } }), f.st)
    w := f.seed(t, "demo", store.StateRunning)
    f.r.show = []string{showActive}
    require.NoError(t, f.m.Reconcile(ctx)) // takes up to 2 s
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
    assert.Equal(t, "unit not found after restart", row.LastError)
}

func TestReconcileSkipsStopped(t *testing.T) {
    f := newFixture(t)
    f.create(t, 1000, "demo")
    n := len(f.r.calls())
    require.NoError(t, f.m.Reconcile(ctx))
    assert.Len(t, f.r.calls(), n)
}
```

```go
// watch_test.go
func TestWatcherNoticesCleanExit(t *testing.T) {
    f := newFixture(t)
    w := f.running(t, 1000, "demo")
    f.r.show = []string{showActive, showActive, showExited0}
    wctx, cancel := context.WithCancel(ctx)
    defer cancel()
    go f.m.Watch(wctx)
    require.Eventually(t, func() bool { row, _ := f.st.GetByID(ctx, w.ID); return row.State == "stopped" }, 2*time.Second, 20*time.Millisecond)
    row, _ := f.st.GetByID(ctx, w.ID)
    assert.Empty(t, row.LastError)
    assert.NoDirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
    assert.Contains(t, f.r.calls(), "ip link del hvm0")
}

func TestWatcherRecordsCrash(t *testing.T) { /* same with showFailed1 -> LastError "exit-code, exit status 1" */ }

func TestWatcherLeavesActiveAlone(t *testing.T) {
    f := newFixture(t)
    w := f.running(t, 1000, "demo")
    f.r.show = []string{showActive}
    wctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
    defer cancel()
    f.m.Watch(wctx)
    row, _ := f.st.GetByID(ctx, w.ID)
    assert.Equal(t, "running", row.State)
}
```

```go
// logs_test.go
func TestLogsReadsConsole(t *testing.T) {
    f := newFixture(t)
    w := f.create(t, 1000, "demo")
    require.NoError(t, os.WriteFile(filepath.Join(f.data, "vms", w.ID, "console.log"), []byte("boot\n"), 0o600))
    var buf bytes.Buffer
    require.NoError(t, f.m.Logs(ctx, 1000, "demo", false, &buf))
    assert.Equal(t, "boot\n", buf.String())
    _, err := f.m.Logs(ctx, 1001, "demo", false, &buf)
    assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestLogsMissingFileIsEmpty(t *testing.T) { /* no console.log -> nil error, no bytes */ }

func TestLogsFollowEndsWhenStopped(t *testing.T) {
    f := newFixture(t)
    w := f.create(t, 1000, "demo")
    require.NoError(t, f.st.SetState(ctx, w.ID, store.StateRunning, ""))
    path := filepath.Join(f.data, "vms", w.ID, "console.log")
    require.NoError(t, os.WriteFile(path, []byte("one\n"), 0o600))
    var buf bytes.Buffer
    done := make(chan error, 1)
    go func() { done <- f.m.Logs(ctx, 1000, "demo", true, &buf) }()
    time.Sleep(300 * time.Millisecond)
    fh, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
    fh.WriteString("two\n")
    fh.Close()
    time.Sleep(300 * time.Millisecond)
    require.NoError(t, f.st.SetState(ctx, w.ID, store.StateStopped, ""))
    require.NoError(t, <-done)
    assert.Equal(t, "one\ntwo\n", buf.String())
}

func TestLogsFollowEndsOnCancel(t *testing.T) { /* running row, cancel ctx after 100 ms -> returns nil within 1 s */ }
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./manager/`
Expected: FAIL to compile, `undefined: (*Manager).Reconcile`

- [ ] **Step 3: Implement `Reconcile`, `Watch` and `Logs`**

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./... && go test -race ./manager/ && go test ./...`
Expected: PASS, no data races

- [ ] **Step 5: Commit**

```bash
git add manager
git commit -m "feat(manager): re-adopt VMs at startup, watch units, stream console logs"
```

---

### Task 9: HTTP daemon (`daemon`)

**Files:**
- Create: `daemon/server.go` (routes, handlers, error mapping), `daemon/peercred.go` (listener, `ConnContext`), `daemon/stream.go` (NDJSON log writer, lazy header)
- Test: `daemon/server_test.go`, `daemon/peercred_test.go` (package `daemon`)

**Interfaces:**
- Consumes: `api`, `manager` errors, `store` errors.
- Produces:
  ```go
  type Manager interface {
      Create(ctx context.Context, ownerUID int, cs api.CreateSpec, context io.Reader, log io.Writer) (api.Workspace, error)
      Get(ctx context.Context, ownerUID int, name string) (api.Workspace, error)
      List(ctx context.Context, ownerUID int, all bool) ([]api.Workspace, error)
      Start(ctx context.Context, ownerUID int, name string) (api.Workspace, error)
      Stop(ctx context.Context, ownerUID int, name string, grace time.Duration) (api.Workspace, error)
      Remove(ctx context.Context, ownerUID int, name string, force bool) error
      Logs(ctx context.Context, ownerUID int, name string, follow bool, w io.Writer) error
  }
  func New(m Manager, v api.VersionInfo) *Server     // Server implements http.Handler via its ServeMux
  func Listen(socketPath string) (net.Listener, error) // MkdirAll(dir, 0755); remove a stale socket; listen; Chmod(socket, 0666)
  func (s *Server) Serve(ctx context.Context, ln net.Listener) error // http.Server with ConnContext=peerCred and BaseContext=ctx-derived; when ctx ends: Shutdown with a 10 s timeout; returns nil after a clean shutdown
  func peerUID(ctx context.Context) (int, bool)       // from the connection context
  func resolveOwner(uid int, q url.Values) (owner int, all bool, err error) // non-root: (uid, false), 403 error if q has "owner"; root: owner from q or 0; all = root && no owner
  func statusOf(err error) int                        // the Global Constraints mapping
  ```
- Routes on a `http.ServeMux` with Go 1.22 patterns: `GET /v1/version`, `GET /v1/workspaces`, `POST /v1/workspaces`, `GET /v1/workspaces/{name}`, `POST /v1/workspaces/{name}/start`, `POST /v1/workspaces/{name}/stop`, `DELETE /v1/workspaces/{name}`, `GET /v1/workspaces/{name}/logs`.
- Create handler: `r.MultipartReader()`; the first part must be `spec` (JSON into `api.CreateSpec`, 400 otherwise), the second `context` (passed to the manager as the reader, never buffered). The log writer is a `lineWriter` that on the first byte writes `Content-Type: application/x-ndjson`, status 200, then one `{"log": "<line>"}` per newline-terminated line, flushed; a partial last line is emitted when the manager returns. If the manager returns before any header was written, the error (or workspace) goes out as a normal JSON response with `statusOf`; otherwise the final line is `{"workspace": ...}` or `{"error": ...}`. A manager error of `context.Canceled` while the server is shutting down is reported as `"daemon shutting down"`.
- Logs handler: `Content-Type: text/plain`, status 200, the manager writes to a flushing writer.
- `grace` query is parsed with `time.ParseDuration` (400 on failure); `force=1` and `follow=1` are booleans (`"1"` or `"true"`).
- `ConnContext`: `conn.(*net.UnixConn).SyscallConn().Control` with `unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)`; failure leaves the uid absent and every handler answers 403 `{"error": "peer credentials unavailable"}`.

- [ ] **Step 1: Write the failing tests**

```go
// peercred_test.go
func TestResolveOwner(t *testing.T) {
    q := func(s string) url.Values { v, _ := url.ParseQuery(s); return v }
    owner, all, err := resolveOwner(1000, q(""))
    require.NoError(t, err); assert.Equal(t, 1000, owner); assert.False(t, all)
    _, _, err = resolveOwner(1000, q("owner=5"))
    require.Error(t, err); assert.Equal(t, 403, statusOf(err))
    owner, all, err = resolveOwner(0, q(""))
    require.NoError(t, err); assert.Equal(t, 0, owner); assert.True(t, all)
    owner, all, err = resolveOwner(0, q("owner=1000"))
    require.NoError(t, err); assert.Equal(t, 1000, owner); assert.False(t, all)
    _, _, err = resolveOwner(0, q("owner=bob"))
    assert.Equal(t, 400, statusOf(err))
}

func TestStatusOf(t *testing.T) {
    assert.Equal(t, 404, statusOf(fmt.Errorf("x: %w", store.ErrNotFound)))
    assert.Equal(t, 409, statusOf(store.ErrExists))
    assert.Equal(t, 409, statusOf(store.ErrNoIndex))
    assert.Equal(t, 409, statusOf(manager.ErrState))
    assert.Equal(t, 409, statusOf(manager.ErrBusy))
    assert.Equal(t, 400, statusOf(manager.ErrInvalid))
    assert.Equal(t, 500, statusOf(errors.New("disk on fire")))
}

func TestListenSocketMode(t *testing.T) {
    path := filepath.Join(t.TempDir(), "run", "hvmd.sock")
    require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
    require.NoError(t, os.WriteFile(path, nil, 0o600)) // stale
    ln, err := Listen(path)
    require.NoError(t, err)
    defer ln.Close()
    info, _ := os.Stat(path)
    assert.Equal(t, os.FileMode(0o666), info.Mode().Perm())
    assert.Equal(t, os.ModeSocket, info.Mode().Type())
}
```

```go
// server_test.go
type fakeManager struct { // every field optional; a nil func fails the test
    create func(owner int, cs api.CreateSpec, ctxTar []byte, log io.Writer) (api.Workspace, error)
    get    func(owner int, name string) (api.Workspace, error)
    list   func(owner int, all bool) ([]api.Workspace, error)
    start  func(owner int, name string) (api.Workspace, error)
    stop   func(owner int, name string, grace time.Duration) (api.Workspace, error)
    remove func(owner int, name string, force bool) error
    logs   func(owner int, name string, follow bool, w io.Writer) error
}

// serve starts New(fm, api.VersionInfo{HVMD: "test", Firecracker: "Firecracker v1.17.0", Kernel: "/opt/hvm/vmlinux"}) on a
// Unix socket under t.TempDir() with Serve in a goroutine (ctx cancelled in Cleanup) and returns an *http.Client dialing it.
func serve(t *testing.T, fm *fakeManager) *http.Client

func TestVersion(t *testing.T) {
    c := serve(t, &fakeManager{})
    resp, err := c.Get("http://hvmd/v1/version")
    require.NoError(t, err)
    defer resp.Body.Close()
    var v api.VersionInfo
    require.NoError(t, json.NewDecoder(resp.Body).Decode(&v))
    assert.Equal(t, "Firecracker v1.17.0", v.Firecracker)
}

func TestPeerUIDReachesManager(t *testing.T) {
    var gotOwner int
    c := serve(t, &fakeManager{get: func(owner int, name string) (api.Workspace, error) { gotOwner = owner; return api.Workspace{Name: name}, nil }})
    resp, err := c.Get("http://hvmd/v1/workspaces/demo")
    require.NoError(t, err)
    assert.Equal(t, 200, resp.StatusCode)
    assert.Equal(t, os.Getuid(), gotOwner) // root resolves to 0, which is also Getuid()
}

func TestOwnerQueryAsRootAndNonRoot(t *testing.T) {
    var gotOwner int
    var gotAll bool
    c := serve(t, &fakeManager{list: func(owner int, all bool) ([]api.Workspace, error) { gotOwner, gotAll = owner, all; return nil, nil }})
    resp, _ := c.Get("http://hvmd/v1/workspaces?owner=1000")
    if os.Getuid() == 0 {
        assert.Equal(t, 200, resp.StatusCode)
        assert.Equal(t, 1000, gotOwner)
        assert.False(t, gotAll)
        resp, _ = c.Get("http://hvmd/v1/workspaces")
        assert.True(t, gotAll)
    } else {
        assert.Equal(t, 403, resp.StatusCode)
    }
}

func TestErrorMapping(t *testing.T) {
    c := serve(t, &fakeManager{start: func(int, string) (api.Workspace, error) { return api.Workspace{}, fmt.Errorf("%w: workspace is running", manager.ErrState) }})
    resp, _ := c.Post("http://hvmd/v1/workspaces/demo/start", "", nil)
    assert.Equal(t, 409, resp.StatusCode)
    var e api.ErrorResponse
    require.NoError(t, json.NewDecoder(resp.Body).Decode(&e))
    assert.Equal(t, "wrong workspace state: workspace is running", e.Error)
}

func TestStopGraceAndDeleteForce(t *testing.T) {
    var gotGrace time.Duration
    var gotForce bool
    c := serve(t, &fakeManager{
        stop:   func(_ int, _ string, g time.Duration) (api.Workspace, error) { gotGrace = g; return api.Workspace{State: "stopped"}, nil },
        remove: func(_ int, _ string, force bool) error { gotForce = force; return nil },
    })
    resp, _ := c.Post("http://hvmd/v1/workspaces/demo/stop?grace=3s", "", nil)
    assert.Equal(t, 200, resp.StatusCode)
    assert.Equal(t, 3*time.Second, gotGrace)
    resp, _ = c.Post("http://hvmd/v1/workspaces/demo/stop?grace=soon", "", nil)
    assert.Equal(t, 400, resp.StatusCode)
    req, _ := http.NewRequest(http.MethodDelete, "http://hvmd/v1/workspaces/demo?force=1", nil)
    resp, _ = c.Do(req)
    assert.Equal(t, 204, resp.StatusCode)
    assert.True(t, gotForce)
}

func TestCreateStreamsNDJSON(t *testing.T) {
    c := serve(t, &fakeManager{create: func(owner int, cs api.CreateSpec, ctxTar []byte, log io.Writer) (api.Workspace, error) {
        assert.Equal(t, "demo", cs.Name)
        assert.Equal(t, "TARBYTES", string(ctxTar))
        io.WriteString(log, "step 1\nstep 2\n")
        return api.Workspace{Name: "demo", OwnerUID: owner}, nil
    }})
    resp := postCreate(t, c, api.CreateSpec{Name: "demo"}, "TARBYTES") // multipart: part "spec" (application/json), part "context" (application/x-tar)
    assert.Equal(t, 200, resp.StatusCode)
    assert.Equal(t, "application/x-ndjson", resp.Header.Get("Content-Type"))
    body, _ := io.ReadAll(resp.Body)
    lines := strings.Split(strings.TrimSpace(string(body)), "\n")
    require.Len(t, lines, 3)
    assert.Equal(t, `{"log":"step 1"}`, lines[0])
    assert.Equal(t, `{"log":"step 2"}`, lines[1])
    var ev api.CreateEvent
    require.NoError(t, json.Unmarshal([]byte(lines[2]), &ev))
    require.NotNil(t, ev.Workspace)
    assert.Equal(t, "demo", ev.Workspace.Name)
    assert.Equal(t, os.Getuid(), ev.Workspace.OwnerUID)
}

func TestCreateErrorAfterLogIsAnEventLine(t *testing.T) {
    c := serve(t, &fakeManager{create: func(_ int, _ api.CreateSpec, _ []byte, log io.Writer) (api.Workspace, error) {
        io.WriteString(log, "building\n")
        return api.Workspace{}, errors.New("build user image: exit status 1")
    }})
    resp := postCreate(t, c, api.CreateSpec{Name: "demo"}, "x")
    assert.Equal(t, 200, resp.StatusCode)
    body, _ := io.ReadAll(resp.Body)
    assert.True(t, strings.HasSuffix(strings.TrimSpace(string(body)), `{"error":"build user image: exit status 1"}`))
}

func TestCreateErrorBeforeLogIsAStatus(t *testing.T) {
    c := serve(t, &fakeManager{create: func(_ int, _ api.CreateSpec, _ []byte, _ io.Writer) (api.Workspace, error) { return api.Workspace{}, store.ErrExists }})
    resp := postCreate(t, c, api.CreateSpec{Name: "demo"}, "x")
    assert.Equal(t, 409, resp.StatusCode)
    assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
}

func TestCreateRejectsMissingParts(t *testing.T) { /* multipart with only "context" -> 400; non-multipart body -> 400 */ }

func TestLogsStream(t *testing.T) {
    var gotFollow bool
    c := serve(t, &fakeManager{logs: func(_ int, _ string, follow bool, w io.Writer) error { gotFollow = follow; io.WriteString(w, "boot\n"); return nil }})
    resp, _ := c.Get("http://hvmd/v1/workspaces/demo/logs?follow=1")
    assert.Equal(t, 200, resp.StatusCode)
    assert.Equal(t, "text/plain; charset=utf-8", resp.Header.Get("Content-Type"))
    body, _ := io.ReadAll(resp.Body)
    assert.Equal(t, "boot\n", string(body))
    assert.True(t, gotFollow)
}

func TestShutdownCancelsInFlightCreate(t *testing.T) {
    // create blocks on ctx.Done() then returns ctx.Err(); cancel the Serve ctx 100 ms after the request starts;
    // expect the NDJSON stream to end with {"error":"daemon shutting down"} and Serve to return nil
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./daemon/`
Expected: FAIL to compile, `undefined: New`

- [ ] **Step 3: Implement the daemon**

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./... && go test ./daemon/`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add daemon
git commit -m "feat(daemon): HTTP API on a Unix socket with SO_PEERCRED owners"
```

---

### Task 10: Go client (`client`)

**Files:**
- Create: `client/client.go`
- Test: `client/client_test.go`

**Interfaces:**
- Produces:
  ```go
  type Client struct {
      Owner string // "" = the caller; otherwise sent as ?owner= on every request (root only)
      // unexported http.Client dialing the socket
  }
  func New(socketPath string) *Client
  type Error struct { Status int; Message string } // Error() returns Message
  func (c *Client) Version(ctx context.Context) (api.VersionInfo, error)
  func (c *Client) List(ctx context.Context) ([]api.Workspace, error)
  func (c *Client) Get(ctx context.Context, name string) (api.Workspace, error)
  func (c *Client) Create(ctx context.Context, cs api.CreateSpec, context io.Reader, log io.Writer) (api.Workspace, error) // multipart streamed through io.Pipe; NDJSON: log lines to log (newline appended), final workspace or *Error{Status: 200, Message}
  func (c *Client) Start(ctx context.Context, name string) (api.Workspace, error)
  func (c *Client) Stop(ctx context.Context, name string, grace time.Duration) (api.Workspace, error) // grace > 0 adds ?grace=
  func (c *Client) Remove(ctx context.Context, name string, force bool) error
  func (c *Client) Logs(ctx context.Context, name string, follow bool, w io.Writer) error
  ```
  Any non-2xx response decodes `api.ErrorResponse` into `*Error` (a body that is not JSON becomes `Message: "<status text>"`). Names are path-escaped.

- [ ] **Step 1: Write the failing tests**

```go
// stub starts an http.Server on a Unix socket under t.TempDir() with the given mux and returns New(socket).
func stub(t *testing.T, h http.Handler) *Client

func TestVersionAndOwnerQuery(t *testing.T) {
    mux := http.NewServeMux()
    var gotOwner string
    mux.HandleFunc("GET /v1/version", func(w http.ResponseWriter, r *http.Request) { json.NewEncoder(w).Encode(api.VersionInfo{HVMD: "dev"}) })
    mux.HandleFunc("GET /v1/workspaces", func(w http.ResponseWriter, r *http.Request) { gotOwner = r.URL.Query().Get("owner"); w.Write([]byte("[]")) })
    c := stub(t, mux)
    v, err := c.Version(ctx)
    require.NoError(t, err)
    assert.Equal(t, "dev", v.HVMD)
    c.Owner = "1000"
    _, err = c.List(ctx)
    require.NoError(t, err)
    assert.Equal(t, "1000", gotOwner)
}

func TestErrorResponse(t *testing.T) {
    mux := http.NewServeMux()
    mux.HandleFunc("POST /v1/workspaces/{name}/start", func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(409); json.NewEncoder(w).Encode(api.ErrorResponse{Error: "wrong workspace state: workspace is running"})
    })
    _, err := stub(t, mux).Start(ctx, "demo")
    var e *Error
    require.ErrorAs(t, err, &e)
    assert.Equal(t, 409, e.Status)
    assert.EqualError(t, err, "wrong workspace state: workspace is running")
}

func TestCreateStreams(t *testing.T) {
    mux := http.NewServeMux()
    mux.HandleFunc("POST /v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
        mr, err := r.MultipartReader(); require.NoError(t, err)
        p, _ := mr.NextPart(); assert.Equal(t, "spec", p.FormName())
        var cs api.CreateSpec; require.NoError(t, json.NewDecoder(p).Decode(&cs)); assert.Equal(t, "demo", cs.Name)
        p, _ = mr.NextPart(); assert.Equal(t, "context", p.FormName())
        b, _ := io.ReadAll(p); assert.Equal(t, "TAR", string(b))
        w.Header().Set("Content-Type", "application/x-ndjson")
        io.WriteString(w, "{\"log\":\"step 1\"}\n{\"log\":\"step 2\"}\n{\"workspace\":{\"name\":\"demo\",\"id\":\"1a2b3c4d5e6f\"}}\n")
    })
    var log bytes.Buffer
    w, err := stub(t, mux).Create(ctx, api.CreateSpec{Name: "demo"}, strings.NewReader("TAR"), &log)
    require.NoError(t, err)
    assert.Equal(t, "1a2b3c4d5e6f", w.ID)
    assert.Equal(t, "step 1\nstep 2\n", log.String())
}

func TestCreateErrorLine(t *testing.T) {
    // server streams {"log":"x"} then {"error":"build user image: exit status 1"} -> *Error with that message, log has "x\n"
}

func TestStopRemoveLogs(t *testing.T) {
    mux := http.NewServeMux()
    var gotGrace, gotForce, gotFollow string
    mux.HandleFunc("POST /v1/workspaces/{name}/stop", func(w http.ResponseWriter, r *http.Request) { gotGrace = r.URL.Query().Get("grace"); json.NewEncoder(w).Encode(api.Workspace{State: "stopped"}) })
    mux.HandleFunc("DELETE /v1/workspaces/{name}", func(w http.ResponseWriter, r *http.Request) { gotForce = r.URL.Query().Get("force"); w.WriteHeader(204) })
    mux.HandleFunc("GET /v1/workspaces/{name}/logs", func(w http.ResponseWriter, r *http.Request) { gotFollow = r.URL.Query().Get("follow"); io.WriteString(w, "boot\n") })
    c := stub(t, mux)
    w, err := c.Stop(ctx, "demo", 3*time.Second)
    require.NoError(t, err)
    assert.Equal(t, "stopped", w.State)
    assert.Equal(t, "3s", gotGrace)
    require.NoError(t, c.Remove(ctx, "demo", true))
    assert.Equal(t, "1", gotForce)
    var buf bytes.Buffer
    require.NoError(t, c.Logs(ctx, "demo", true, &buf))
    assert.Equal(t, "1", gotFollow)
    assert.Equal(t, "boot\n", buf.String())
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./client/`
Expected: FAIL to compile, `undefined: New`

- [ ] **Step 3: Implement the client**

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./client/ && go test ./client/`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add client
git commit -m "feat(client): Go client for the hvmd socket API"
```

---

### Task 11: `hvm` CLI

**Files:**
- Create: `cmd/hvm/main.go`, `cmd/hvm/commands.go`, `cmd/hvm/table.go`
- Test: `cmd/hvm/main_test.go`

**Interfaces:**
- Consumes: `client`, `spec.Load`, `buildctx.Pack`, `api`.
- Produces: the `hvm` binary. `func run(args []string, stdout, stderr io.Writer, getenv func(string) string) int` is the testable entry point; `main` calls it with `os.Args[1:]`, `os.Stdout`, `os.Stderr`, `os.Getenv`.
- Usage (exact copy, printed on no or unknown subcommand, exit 2):
  ```
  usage: hvm [--socket PATH] [--owner UID] <command> [args]

  commands:
    create -f hvm.yaml      build and register a workspace
    ls                      list workspaces
    inspect NAME            show one workspace as JSON
    start NAME              boot a workspace
    stop NAME [--grace 10s] shut a workspace down
    rm NAME [--force]       remove a workspace
    logs NAME [-f]          print the console log
    version                 show daemon and CLI versions
  ```
- Global flags before the subcommand: `--socket` (default `$HVM_SOCKET`, then `/run/hvm/hvmd.sock`), `--owner UID` (sets `client.Owner`).
- `create -f PATH`: `spec.Load(PATH)`; `rel, err := filepath.Rel(ws.Build.Context, ws.Build.Dockerfile)` and `filepath.IsLocal(rel)` must hold, else exit 1 with `dockerfile must be inside build.context`; `buildctx.Pack(ws.Build.Context)` into an `io.Pipe` consumed by `Create`; build output goes to stdout; on success prints `created <name> (<id>)`.
- `ls`: tabwriter (minwidth 0, tabwidth 8, padding 2) with header `NAME  STATE  ADDRESS  VCPUS  MEMORY  DISK` and `OWNER` appended when `os.Getuid() == 0`; memory as `<n> MiB`, disk as `<n> GiB`, address as returned. Rows in server order. `inspect` prints the workspace as indented JSON. `start`/`stop`/`rm` print nothing on success; `stop --grace` is parsed with `time.ParseDuration`. `logs -f` streams until the server ends it. `version` prints `hvm <cli version>` then `hvmd <hvmd>`, `firecracker <...>`, `kernel <...>`. Every failure prints `hvm: <message>` to stderr and returns 1.

- [ ] **Step 1: Write the failing tests**

```go
// stubServer starts a mux on a Unix socket and returns its path (helper duplicated from client tests, kept local).
func TestLsTable(t *testing.T) {
    mux := http.NewServeMux()
    mux.HandleFunc("GET /v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
        json.NewEncoder(w).Encode([]api.Workspace{
            {Name: "demo", OwnerUID: 1000, State: "running", Address: "172.16.0.2/30", VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10},
            {Name: "big", OwnerUID: 1001, State: "stopped", Address: "172.16.0.6/30", VCPUs: 8, MemoryMiB: 16384, DiskGiB: 100},
        })
    })
    var out, errb bytes.Buffer
    code := run([]string{"--socket", stubServer(t, mux), "ls"}, &out, &errb, func(string) string { return "" })
    require.Equal(t, 0, code, errb.String())
    want := "NAME  STATE    ADDRESS        VCPUS  MEMORY     DISK\n" +
        "demo  running  172.16.0.2/30  2      2048 MiB   10 GiB\n" +
        "big   stopped  172.16.0.6/30  8      16384 MiB  100 GiB\n"
    if os.Getuid() == 0 {
        want = "NAME  STATE    ADDRESS        VCPUS  MEMORY     DISK     OWNER\n" +
            "demo  running  172.16.0.2/30  2      2048 MiB   10 GiB   1000\n" +
            "big   stopped  172.16.0.6/30  8      16384 MiB  100 GiB  1001\n"
    }
    assert.Equal(t, want, out.String())
}

func TestCreatePacksContextAndStreamsLog(t *testing.T) {
    dir := t.TempDir()
    os.WriteFile(filepath.Join(dir, "hvm.yaml"), []byte("name: demo\n"), 0o644)
    os.WriteFile(filepath.Join(dir, "Dockerfile.hvm"), []byte("FROM ubuntu:24.04\n"), 0o644)
    os.WriteFile(filepath.Join(dir, ".dockerignore"), []byte("*.log\n"), 0o644)
    os.WriteFile(filepath.Join(dir, "junk.log"), nil, 0o644)
    mux := http.NewServeMux()
    mux.HandleFunc("POST /v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
        mr, _ := r.MultipartReader()
        p, _ := mr.NextPart()
        var cs api.CreateSpec
        json.NewDecoder(p).Decode(&cs)
        assert.Equal(t, api.CreateSpec{Name: "demo", Dockerfile: "Dockerfile.hvm", Resources: api.Resources{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10}, Network: api.Network{DNS: []string{"1.1.1.1"}}}, cs)
        p, _ = mr.NextPart()
        assert.ElementsMatch(t, []string{"hvm.yaml", "Dockerfile.hvm", ".dockerignore"}, tarNames(t, p))
        io.WriteString(w, "{\"log\":\"#1 FROM ubuntu:24.04\"}\n{\"workspace\":{\"name\":\"demo\",\"id\":\"1a2b3c4d5e6f\"}}\n")
    })
    var out, errb bytes.Buffer
    code := run([]string{"create", "-f", filepath.Join(dir, "hvm.yaml")}, &out, &errb, func(k string) string { if k == "HVM_SOCKET" { return stubServer(t, mux) }; return "" })
    require.Equal(t, 0, code, errb.String())
    assert.Equal(t, "#1 FROM ubuntu:24.04\ncreated demo (1a2b3c4d5e6f)\n", out.String())
}

func TestServerErrorExitsOne(t *testing.T) {
    mux := http.NewServeMux()
    mux.HandleFunc("POST /v1/workspaces/{name}/start", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404); w.Write([]byte(`{"error":"workspace not found"}`)) })
    var out, errb bytes.Buffer
    code := run([]string{"--socket", stubServer(t, mux), "start", "nope"}, &out, &errb, func(string) string { return "" })
    assert.Equal(t, 1, code)
    assert.Equal(t, "hvm: workspace not found\n", errb.String())
}

func TestUsage(t *testing.T) {
    var out, errb bytes.Buffer
    assert.Equal(t, 2, run(nil, &out, &errb, func(string) string { return "" }))
    assert.Contains(t, errb.String(), "usage: hvm")
    assert.Equal(t, 2, run([]string{"stop"}, &out, &errb, func(string) string { return "" })) // missing NAME
}

func TestStopGraceAndRmForce(t *testing.T) { /* stub records ?grace=3s and ?force=1 */ }
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./cmd/hvm/`
Expected: FAIL to compile, `undefined: run`

- [ ] **Step 3: Implement the CLI**

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./... && go test ./cmd/hvm/`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add cmd/hvm
git commit -m "feat(hvm): command-line client"
```

---

### Task 12: `hvmd`, install, example, docs, spike removal and end-to-end

**Files:**
- Create: `cmd/hvmd/main.go`, `contrib/hvmd.service`, `scripts/install.sh`, `examples/ubuntu/hello.service`
- Modify: `examples/ubuntu/Dockerfile.hvm`, `README.md`, `.gitignore` (drop `/hvm-spike`, add `/hvm`, `/hvmd`)
- Delete: `cmd/hvm-spike/`, `vmm/machine.go`, `vmm/machine_test.go` (keep `vmm/configure.go` and its two `Configure` tests, moved into `vmm/configure_test.go`; drop the `Jail` field from `MachineConfig` and the `readyTimeout` constant if nothing uses them)
- Test: `cmd/hvmd/main_test.go` (flag parsing only), then the end-to-end steps below on the KVM host

**Interfaces:**
- Consumes: everything above.
- Produces `cmd/hvmd` flags: `--socket` (`/run/hvm/hvmd.sock`), `--data-dir` (`/var/lib/hvm`), `--kernel` (`/opt/hvm/vmlinux`), `--firecracker` (`/opt/hvm/bin/firecracker`), `--jailer` (`/opt/hvm/bin/jailer`), `--poll-interval` (`2s`), `--max-context` (`1073741824` bytes). `var version = "dev"` overridable with `-ldflags "-X main.version=..."`. `func parseFlags(args []string) (config, error)` is the tested piece.
- Startup order in `main`: refuse to run unless `os.Geteuid() == 0`; `MkdirAll(<data-dir>, 0755)` and `<data-dir>/vms` 0700; `run.Exec{}.Output(firecracker, "--version")` and keep the first line (`Firecracker v1.17.0`); `store.Open(<data-dir>/hvm.db)`; `manager.New(Config{..., NewRunner: func(w io.Writer) run.Runner { return run.Exec{Stdout: w, Stderr: w} }, APISocket: func(j *vmm.Jail) string { return j.SocketPath }})`; `Reconcile`; `daemon.Listen`; `go Watch(ctx)`; `Serve(ctx, ln)` where `ctx` is `signal.NotifyContext(SIGINT, SIGTERM)`; after `Serve` returns, close the store and exit 0. Log with `log/slog` to stderr (the journal).
- `contrib/hvmd.service` exact copy:
  ```ini
  [Unit]
  Description=HVM workspace daemon
  After=network-online.target docker.service
  Wants=network-online.target

  [Service]
  Type=notify
  ExecStart=/opt/hvm/bin/hvmd
  Restart=on-failure
  RuntimeDirectory=hvm
  RuntimeDirectoryMode=0755
  TimeoutStartSec=10min

  [Install]
  WantedBy=multi-user.target
  ```
  VMs are separate transient units, not children of hvmd's cgroup, so stopping or restarting `hvmd` never touches them.
- `scripts/install.sh` (`set -eu`, run from the repository root as root): `go build -ldflags "-X main.version=$(git describe --always --dirty)" -o /opt/hvm/bin/hvmd ./cmd/hvmd`, same for `hvm` (`-X main.version=` too), `ln -sf /opt/hvm/bin/hvm /usr/local/bin/hvm`, `install -m 0644 contrib/hvmd.service /etc/systemd/system/hvmd.service`, `systemctl daemon-reload`, `systemctl enable hvmd`, `systemctl restart hvmd`.
- Example. `examples/ubuntu/hello.service` exact copy:
  ```ini
  [Unit]
  Description=Hello HTTP server
  After=network.target

  [Service]
  ExecStart=/usr/bin/python3 -m http.server 8080 --directory /srv/hello
  Restart=on-failure

  [Install]
  WantedBy=multi-user.target
  ```
  `examples/ubuntu/Dockerfile.hvm` exact copy:
  ```dockerfile
  FROM ubuntu:24.04
  RUN apt-get update && apt-get install -y --no-install-recommends curl git python3 && rm -rf /var/lib/apt/lists/*
  RUN mkdir -p /srv/hello && echo 'hello from hvm' > /srv/hello/index.html
  COPY hello.service /etc/systemd/system/hello.service
  RUN mkdir -p /etc/systemd/system/multi-user.target.wants \
   && ln -s /etc/systemd/system/hello.service /etc/systemd/system/multi-user.target.wants/hello.service
  ```
  (The symlink stands in for `systemctl enable`, which needs systemd present; the provisioning layer installs it later.)
- README: rewrite for hvmd. Sections: what HVM is; requirements (as today, plus systemd); install Firecracker and kernel (unchanged scripts); install hvmd (`sudo scripts/install.sh`, what it puts where, `journalctl -u hvmd`); use the CLI (`create`, `ls`, `start`, `logs -f`, `curl http://172.16.0.2:8080/`, `stop`, `rm`, `--owner` for root); what lives on the host (data dir layout, `/run/hvm`, units `hvm-vm-<id>.service`, nft table, DOCKER-USER rules, images `hvm/<uid>/<name>:user`); after an hvmd restart and after a host reboot; known limitations (no shell or exec until phase 2b, no port forwarding, every user may create workspaces, uids 10000–26383 are reserved for VMs). Keep the measured boot-time table. Remove every mention of `hvm-spike`.

- [ ] **Step 1: Write the failing flag test**

```go
func TestParseFlagsDefaults(t *testing.T) {
    c, err := parseFlags(nil)
    require.NoError(t, err)
    assert.Equal(t, "/run/hvm/hvmd.sock", c.socket)
    assert.Equal(t, "/var/lib/hvm", c.dataDir)
    assert.Equal(t, "/opt/hvm/vmlinux", c.kernel)
    assert.Equal(t, "/opt/hvm/bin/firecracker", c.firecracker)
    assert.Equal(t, "/opt/hvm/bin/jailer", c.jailer)
    assert.Equal(t, 2*time.Second, c.pollInterval)
    assert.Equal(t, int64(1<<30), c.maxContext)
    c, err = parseFlags([]string{"--poll-interval", "500ms", "--max-context", "1024"})
    require.NoError(t, err)
    assert.Equal(t, 500*time.Millisecond, c.pollInterval)
    assert.Equal(t, int64(1024), c.maxContext)
}
```

- [ ] **Step 2: Implement `cmd/hvmd`, the unit, the install script, the example, the README; delete the spike and `vmm.Machine`**

- [ ] **Step 3: Unit suite stays green without root**

Run: `go vet ./... && go test ./... && git grep -n hvm-spike`
Expected: PASS; the grep finds only `docs/`.

- [ ] **Step 4: Install and start hvmd on the KVM host**

Run: `sudo scripts/install.sh && systemctl is-active hvmd && ls -l /run/hvm/hvmd.sock && hvm version`
Expected: `active`; the socket is `srw-rw-rw-`; `hvm version` prints the hvmd, firecracker (`Firecracker v1.17.0`) and kernel lines. `journalctl -u hvmd -n 20` shows the reconcile pass (nothing to do) and the listening socket.

- [ ] **Step 5: Create and start the example**

Run: `hvm create -f examples/ubuntu/hvm.yaml && hvm ls && hvm start demo && hvm ls && hvm logs demo | tail -5`
Expected: build output streams line by line; `ls` shows `demo stopped 172.16.0.2/30 2 2048 MiB 10 GiB` (plus `OWNER 0`); after `start`, `running`; the log tail shows systemd reaching the login prompt. Then:
- `curl -s http://172.16.0.2:8080/` prints `hello from hvm`.
- `systemctl status hvm-vm-$(hvm inspect demo | jq -r .id).service` is `active (running)` and the unit's `ExecStart` is the jailer argv.
- `sudo ls -l /var/lib/hvm/vms/*/` shows `console.log` and `rootfs.ext4` as 0600.

- [ ] **Step 6: hvmd restart keeps the VM (Review Focus 2)**

Run: `sudo systemctl restart hvmd && hvm ls && curl -s http://172.16.0.2:8080/ && hvm logs -f demo`
Expected: `ls` still says `running` within a second of the restart; curl still answers; `journalctl -u hvmd` shows the reconcile adopting the workspace; `logs -f` follows (Ctrl-C to leave).

- [ ] **Step 7: Guest reboot is observed as a clean exit**

There is no shell into the guest until phase 2b, so let the guest reboot itself. In a scratch directory outside the repository (not committed), copy `examples/ubuntu/` to `reboot/`, set `name: rebooter` in its `hvm.yaml`, and append to its `Dockerfile.hvm`:

```dockerfile
RUN printf '[Unit]\nDescription=Reboot once\n\n[Service]\nType=oneshot\nExecStart=/usr/bin/systemctl reboot\n' > /etc/systemd/system/reboot-once.service \
 && printf '[Unit]\nDescription=Reboot 30 s after boot\n\n[Timer]\nOnBootSec=30\n\n[Install]\nWantedBy=timers.target\n' > /etc/systemd/system/reboot-once.timer \
 && mkdir -p /etc/systemd/system/timers.target.wants \
 && ln -s /etc/systemd/system/reboot-once.timer /etc/systemd/system/timers.target.wants/reboot-once.timer
```

Run: `hvm create -f reboot/hvm.yaml && hvm start rebooter && watch -n 2 hvm ls`
Expected: within about 35 s of `start` the row becomes `stopped` with an empty `last_error` (the watcher saw a clean exit); `systemctl list-units 'hvm-vm-*'` shows no unit, `ip link show hvm1` fails, and `sudo ls /var/lib/hvm/vms/<id>/` includes `firecracker.log`. `journalctl -u hvmd` shows the watcher's stop. Then `hvm rm rebooter` and delete the scratch directory.

- [ ] **Step 8: Stop, remove and check for leftovers**

Run: `hvm stop demo && hvm ls && hvm rm demo && hvm ls; ip link show hvm0; sudo ls /srv/jailer/firecracker/; systemctl list-units 'hvm-vm-*'; docker images 'hvm/*/*'; sudo ls /var/lib/hvm/vms/`
Expected: `stop` returns within the guest's shutdown time with `stopped` and no `last_error`; after `rm` the list is empty, `hvm0` does not exist, the jail directory is gone, no `hvm-vm-*` unit, no `hvm/0/demo:user` image, `vms/` is empty.

- [ ] **Step 9: Failure paths on the real host (Review Focus 4)**

Run: `sudo hvmd --kernel /nonexistent --socket /tmp/hvmd-test.sock --data-dir /tmp/hvm-test` in one terminal (stop the system hvmd first: `sudo systemctl stop hvmd`), then `hvm --socket /tmp/hvmd-test.sock create -f examples/ubuntu/hvm.yaml && hvm --socket /tmp/hvmd-test.sock start demo; hvm --socket /tmp/hvmd-test.sock inspect demo`
Expected: `start` fails with a `prepare jail: place kernel in jail:` message, `inspect` shows `stopped` with that `last_error`, no `hvm0` tap and no jail. Then `rm demo`, Ctrl-C the test daemon, `sudo rm -rf /tmp/hvm-test /tmp/hvmd-test.sock`, `sudo systemctl start hvmd`.

- [ ] **Step 10: Commit**

```bash
git add -A cmd contrib scripts examples README.md .gitignore vmm
git commit -m "feat(hvmd): daemon, installer and example; remove the phase 1 spike"
```

Phase 2a is done when Steps 4–9 pass on the KVM host. Record anything surprising (timings, systemd quirks) in the README's limitations or a phase 2b follow-ups note.
