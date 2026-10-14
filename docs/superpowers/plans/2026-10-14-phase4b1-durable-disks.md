# Phase 4b-1: durable disks Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A workspace may declare a persistent data disk in `hvm.yaml`; `hvm rebuild -f hvm.yaml` replaces its root disk from a fresh build without touching that data disk, and `hvm resize -f hvm.yaml` grows either disk offline.

**Architecture:** hvmd makes a second ext4 image per workspace, `data.ext4`, seeded once at create from the image's own directory at the mount path, attached as Firecracker's second drive and chowned into the jail like the root disk. The agent mounts it on hvmd's instruction, a new `Setup` request after `Hello` (protocol 3), before the sshd probe. Rebuild and resize run under the existing per-workspace lock on a stopped workspace: rebuild reuses create's build step into `build/` and commits by rename; resize runs `truncate`, `e2fsck` and `resize2fs` through `internal/run`.

**Tech Stack:** Go 1.24, no new dependency (`golang.org/x/sys/unix` is already required and gives `Mount`), SQLite migration, `e2fsprogs` on the host, testify, the existing `run.Fake`, `fcapitest` and `guesttest` fakes.

**Spec:** `docs/superpowers/specs/2026-10-14-phase4b1-durable-disks-design.md`. Two details are pinned here and amended in the spec by Task 10: `data:` with a null value means no data disk (only a mapping, `data: {}` included, opts in), and `hvm ls` prints DISK as `10+20 GiB`, in the column's existing `%d GiB` style.

## Global Constraints

- `hvm.yaml` `data` mapping: `mount` default `/home`, `size_gib` default 10, range 1-1024, 0 refused with `data.size_gib: must not be 0; leave it out for the default`. `mount` must be absolute, clean, not `/`, and not one of or under `/etc /usr /bin /sbin /lib /lib32 /lib64 /libx32 /boot /dev /proc /sys /run /tmp`; messages `data.mount: must be an absolute path, got "home"`, `data.mount: must be a clean path, got "/home/"`, `data.mount: must not be /`, `data.mount: /usr is a path the image owns`, `data.mount: /usr/local is under /usr, which the image owns`.
- Files: `/var/lib/hvm/vms/<id>/data.ext4` (0600, label `hvm-data`), `/data.ext4` in the jail chowned to the VM's uid and gid, Firecracker drive id `data`, not the root device, writable, put after the root drive and before the network interface.
- Store: migration 3 adds `data_mount TEXT NOT NULL DEFAULT ''` and `data_gib INTEGER NOT NULL DEFAULT 0`; a workspace has a data disk exactly when `data_mount` is not empty. Quota `disk_gib` counts `disk_gib + data_gib`; rebuild and resize exclude the workspace's own current sizes from the usage.
- Protocol 3: `TypeSetup` (13, host to agent, JSON `{"mounts":[{"label":"hvm-data","path":"/home"}]}`), `TypeDone` (14, agent to host, no payload); exec and connect streams unchanged; `api.ExecUpgrade` stays `hvm-exec/2`, `api.ConnectUpgrade` stays `hvm-connect/1`. Protocol 2 is refused by `hvm start` with `agent: protocol 2 not supported; run hvm rebuild`.
- Start stages: agent probe, then `Setup` once when the workspace has a data disk, then the sshd probe, all within the existing 30 s `agentReadyTimeout`. A `Setup` error fails the start with `agent: setup failed: <agent message>`; a hang reads `data disk did not answer within 30s`.
- Rebuild and resize require `stopped` (`wrong workspace state: workspace is running`, 409), hold the try-lock (`busy`, 409), and fail 400 wrapping `ErrInvalid` on `data disk is 20 GiB; 10 GiB would shrink it`, `root disk is 10 GiB; 8 GiB would shrink it`, `hvm.yaml has no data disk but the workspace has one; remove the workspace instead`, and `spec name demo2 does not match workspace demo`. Neither starts the workspace, neither adds a state.
- Grow: `truncate -s <bytes> <path>`, `e2fsck -f -p <path>` (exit 0, 1 and 2 are success; any other is `e2fsck <path>: <error>`), `resize2fs <path>`.
- Messages lower-case, no parentheses, no em-dashes in prose or doc comments; CLI errors print `hvm: <message>` and exit 1, usage errors 2.
- All tests pass without root, KVM, Docker, vsock or `e2fsprogs` (tests needing a real `mkfs.ext4` or `e2fsck` skip as `TestMakeExt4Real` does) and with `-race`. `go build ./... && go vet ./... && test -z "$(gofmt -l .)"` passes at every commit. Every commit ends with the two trailers the session uses.

## Review Focus

1. An image whose mount path is a symlink, or has a symlink in a parent component, such as `/home -> /data`: `PrepareSeed` refuses it with `data mount /home is not a directory in the image` and never renames anything on the host. Test in Task 3.
2. `hvm rebuild` of a workspace with a data disk from a YAML that keeps `data` but names a bigger `size_gib`: the root disk is replaced, the data disk's inode survives and is grown, in that order, and the row shows the new size. Test in Task 7.
3. `Setup` on an agent whose path is already mounted from the same device: `Done`, no second mount attempt; mounted from another device: `Error`. Test in Task 4.
4. A start of a workspace without a data disk sends no `Setup` frame at all, so an older row keeps starting exactly as before. Test in Task 6.
5. A create whose `data.size_gib` is smaller than the image's `/home`: fails with `ErrDiskTooSmall`'s message naming the data disk, and nothing is registered. Test in Task 6.

---

### Task 1: `data` in `hvm.yaml` and the API types

**Files:**
- Modify: `spec/spec.go`, `spec/spec_test.go`, `api/api.go`

**Interfaces:**
- Produces:
  ```go
  package spec
  // Data declares the persistent data disk: Mount is where the guest mounts
  // it, SizeGiB its size.
  type Data struct {
      Mount   string `yaml:"mount"`
      SizeGiB int    `yaml:"size_gib"`
  }
  // Workspace gains Data *Data `yaml:"data"`; nil without the key or with a
  // null value. ApplyDefaults fills Mount "/home" and SizeGiB 10 when Data
  // is non-nil. Validate adds the data.mount and data.size_gib rules.
  func (d *Data) UnmarshalYAML(node *yaml.Node) error // refuses 0 and unknown keys as Resources does
  // CheckMount returns the data.mount violation for p, or nil.
  func CheckMount(p string) error

  package api
  type DataSpec struct {
      Mount   string `json:"mount"`
      SizeGiB *int   `json:"size_gib,omitempty"`
  }
  // CreateSpec gains Data *DataSpec `json:"data,omitempty"`.
  // Workspace gains DataMount string `json:"data_mount"` and DataGiB int `json:"data_gib"`.
  ```

- [ ] **Step 1: Write the failing tests** in `spec/spec_test.go`

```go
func TestLoadDataDefaults(t *testing.T) {
    w := load(t, "name: demo\ndata: {}\n") // the file's existing helper, or write a temp file and spec.Load it
    require.NotNil(t, w.Data)
    assert.Equal(t, spec.Data{Mount: "/home", SizeGiB: 10}, *w.Data)
}

func TestLoadWithoutDataHasNone(t *testing.T) {
    assert.Nil(t, load(t, "name: demo\n").Data)
    assert.Nil(t, load(t, "name: demo\ndata:\n").Data, "a null value is the same as no key")
}

func TestLoadDataKeepsGiven(t *testing.T) {
    w := load(t, "name: demo\ndata:\n  mount: /work\n  size_gib: 40\n")
    assert.Equal(t, spec.Data{Mount: "/work", SizeGiB: 40}, *w.Data)
}

func TestLoadDataRejectsZeroAndUnknownKey(t *testing.T) {
    _, err := loadErr(t, "name: demo\ndata:\n  size_gib: 0\n")
    assert.ErrorContains(t, err, "data.size_gib: must not be 0; leave it out for the default")
    _, err = loadErr(t, "name: demo\ndata:\n  size: 1\n")
    assert.ErrorContains(t, err, "field size not found in type spec.Data")
}

func TestCheckMount(t *testing.T) {
    for _, p := range []string{"/home", "/work", "/srv/data", "/var/lib/docker", "/opt", "/home/dev"} {
        assert.NoError(t, spec.CheckMount(p), p)
    }
    for p, msg := range map[string]string{
        "home":       `data.mount: must be an absolute path, got "home"`,
        "/home/":     `data.mount: must be a clean path, got "/home/"`,
        "/home/../x": `data.mount: must be a clean path, got "/home/../x"`,
        "/":          "data.mount: must not be /",
        "/usr":       "data.mount: /usr is a path the image owns",
        "/usr/local": "data.mount: /usr/local is under /usr, which the image owns",
        "/lib64/x":   "data.mount: /lib64/x is under /lib64, which the image owns",
        "/tmp":       "data.mount: /tmp is a path the image owns",
    } {
        assert.EqualError(t, spec.CheckMount(p), msg, p)
    }
}

func TestValidateData(t *testing.T) {
    w := spec.Workspace{Name: "demo", Data: &spec.Data{Mount: "/usr", SizeGiB: 2000}}
    w.ApplyDefaults()
    err := w.Validate()
    assert.ErrorContains(t, err, "data.mount: /usr is a path the image owns")
    assert.ErrorContains(t, err, "data.size_gib: must be 1-1024, got 2000")
}
```

`load` and `loadErr` write the YAML to a temp file and call `spec.Load`; reuse the file's helper if one exists.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./spec -run 'TestLoadData|TestLoadWithoutData|TestCheckMount|TestValidateData' -v`
Expected: FAIL, `w.Data undefined` and `spec.CheckMount undefined`.

- [ ] **Step 3: Implement `Data`, `CheckMount`, the defaults and the validation in `spec/spec.go`**

`Data.UnmarshalYAML` mirrors `Resources.UnmarshalYAML` with the keys `mount` and `size_gib`. `CheckMount` tests `filepath.IsAbs`, `filepath.Clean(p) == p`, `p == "/"`, then compares against the owned list with `p == owned || strings.HasPrefix(p, owned+"/")`. `Validate` appends `CheckMount`'s error and `data.size_gib: must be 1-1024, got %d` when `Data != nil`. Add the `data` key to the YAML paragraph of `ApplyDefaults`'s doc comment.

- [ ] **Step 4: Add the API fields in `api/api.go`** exactly as the Interfaces block gives them, with a doc comment on `DataSpec` saying the key opts in and nil means no data disk.

- [ ] **Step 5: Run the tests and the build**

Run: `go test ./spec ./api && go build ./... && go vet ./spec ./api`
Expected: PASS, no output from build and vet.

- [ ] **Step 6: Commit**

```bash
git add spec api
git commit -m "feat(spec): data disk key in hvm.yaml and the API"
```

---

### Task 2: store migration 3 and `UpdateSpec`

**Files:**
- Modify: `store/schema.go`, `store/store.go`, `store/store_test.go`

**Interfaces:**
- Produces:
  ```go
  package store
  // Workspace gains DataMount string and DataGiB int, after DefaultUser.
  // SpecUpdate is what a rebuild or resize writes back.
  type SpecUpdate struct {
      VCPUs, MemoryMiB, DiskGiB int
      DNS                       []string
      DataMount                 string
      DataGiB                   int
      DefaultUser               string
  }
  // UpdateSpec writes u to workspace id and bumps updated_at.
  func (s *Store) UpdateSpec(ctx context.Context, id string, u SpecUpdate) error
  ```

- [ ] **Step 1: Write the failing tests** in `store/store_test.go`

```go
func TestMigrationAddsDataDisk(t *testing.T) {
    // Build a version 2 database the way TestMigrationAddsDefaultUser builds
    // a version 1 one: apply migrations[0] and migrations[1] by hand, insert
    // a row, then Open.
    ...
    w, err := st.Get(ctx, 1000, "old")
    require.NoError(t, err)
    assert.Equal(t, "", w.DataMount)
    assert.Equal(t, 0, w.DataGiB)
    assertSchemaVersion(t, st, 3) // or the file's equivalent check
}

func TestDataDiskAndUpdateSpecRoundTrip(t *testing.T) {
    st := open(t)
    w, err := st.Create(ctx, store.Workspace{Name: "demo", OwnerUID: 1000, VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10,
        DNS: []string{"1.1.1.1"}, ImageTag: "t", FirecrackerVersion: "v", KernelPath: "k", DataMount: "/home", DataGiB: 20})
    require.NoError(t, err)
    got, _ := st.GetByID(ctx, w.ID)
    assert.Equal(t, "/home", got.DataMount)
    assert.Equal(t, 20, got.DataGiB)
    require.NoError(t, st.UpdateSpec(ctx, w.ID, store.SpecUpdate{VCPUs: 4, MemoryMiB: 4096, DiskGiB: 12,
        DNS: []string{"8.8.8.8"}, DataMount: "/work", DataGiB: 40, DefaultUser: "dev"}))
    got, _ = st.GetByID(ctx, w.ID)
    assert.Equal(t, [4]int{4, 4096, 12, 40}, [4]int{got.VCPUs, got.MemoryMiB, got.DiskGiB, got.DataGiB})
    assert.Equal(t, "/work", got.DataMount)
    assert.Equal(t, []string{"8.8.8.8"}, got.DNS)
    assert.Equal(t, "dev", got.DefaultUser)
    assert.True(t, got.UpdatedAt.After(w.UpdatedAt))
    assert.ErrorIs(t, st.UpdateSpec(ctx, "nope", store.SpecUpdate{}), store.ErrNotFound)
}
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./store -run 'TestMigrationAddsDataDisk|TestDataDiskAndUpdateSpecRoundTrip' -v`
Expected: FAIL, unknown fields.

- [ ] **Step 3: Implement** the migration appended to `migrations`, the two fields, `columns`, `insert`, `scan` and `UpdateSpec` in `store/store.go`. `UpdateSpec` uses `s.exec` as `SetState` does, so a missing id is `ErrNotFound`.

- [ ] **Step 4: Run the store tests**

Run: `go test -race ./store`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add store
git commit -m "feat(store): data disk columns and UpdateSpec"
```

---

### Task 3: seeding, labelled ext4 images and growing

**Files:**
- Create: `storage/seed.go`, `storage/seed_test.go`, `storage/grow.go`, `storage/grow_test.go`
- Modify: `storage/ext4.go`, `storage/ext4_test.go`, `manager/create.go:197` (the one `MakeExt4` call gains `storage.RootOptions`)

**Interfaces:**
- Produces:
  ```go
  package storage
  // Ext4Options names the filesystem and owns its root directory.
  type Ext4Options struct {
      Label string // mkfs.ext4 -L
      Owner string // "uid:gid" for -E root_owner
  }
  // RootOptions makes a root disk: label hvm-root owned by root.
  var RootOptions = Ext4Options{Label: "hvm-root", Owner: "0:0"}
  // DataLabel is the label of every data disk.
  const DataLabel = "hvm-data"
  func MakeExt4(ctx context.Context, r run.Runner, rootDir, outPath string, sizeBytes int64, opts Ext4Options) error

  // ErrSeed reports that the mount path cannot seed a data disk.
  var ErrSeed = errors.New("data mount is not a directory in the image")
  // Seed is what a data disk is populated from.
  type Seed struct {
      Dir   string // a directory to pass to mkfs.ext4 -d
      Owner string // "uid:gid" of the filesystem root
  }
  // PrepareSeed takes the directory at mount out of the tree at rootDir into
  // seedDir, a sibling path on the same filesystem, and leaves an empty
  // directory with the same mode and owner at mount as the mount point. A
  // mount path that is absent is created, seedDir is made empty, and Owner
  // is defaultOwner. Every component of mount is checked with Lstat: a
  // symlink anywhere in it, or a file, is ErrSeed wrapped as
  // "data mount /home is not a directory in the image".
  func PrepareSeed(rootDir, seedDir, mount, defaultOwner string) (Seed, error)
  // LookupUser returns "uid:gid" of name from rootDir's etc/passwd, read
  // through an os.Root; "" is root, "0:0". A name that is not there is
  // `default user "dev" not found in the image`.
  func LookupUser(rootDir, name string) (string, error)

  // Grow extends the ext4 image at path to sizeBytes offline.
  func Grow(ctx context.Context, r run.Runner, path string, sizeBytes int64) error
  ```

- [ ] **Step 1: Write the failing tests** in `storage/seed_test.go`

```go
func TestPrepareSeedMovesDirectoryOut(t *testing.T) {
    root := t.TempDir()
    require.NoError(t, os.MkdirAll(filepath.Join(root, "home", "dev"), 0o755))
    require.NoError(t, os.WriteFile(filepath.Join(root, "home", "dev", ".bashrc"), []byte("x"), 0o644))
    require.NoError(t, os.Chmod(filepath.Join(root, "home"), 0o751))
    seedDir := filepath.Join(filepath.Dir(root), "seed-"+filepath.Base(root))
    s, err := storage.PrepareSeed(root, seedDir, "/home", "1000:1000")
    require.NoError(t, err)
    assert.Equal(t, seedDir, s.Dir)
    assert.Equal(t, fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), s.Owner, "the directory's owner, not the default")
    assert.FileExists(t, filepath.Join(seedDir, "dev", ".bashrc"))
    entries, _ := os.ReadDir(filepath.Join(root, "home"))
    assert.Empty(t, entries, "the mount point is empty")
    info, _ := os.Stat(filepath.Join(root, "home"))
    assert.Equal(t, os.FileMode(0o751), info.Mode().Perm())
}

func TestPrepareSeedAbsentPath(t *testing.T) {
    root := t.TempDir()
    seedDir := filepath.Join(t.TempDir(), "seed")
    s, err := storage.PrepareSeed(root, seedDir, "/srv/data", "1000:1000")
    require.NoError(t, err)
    assert.Equal(t, "1000:1000", s.Owner)
    assert.DirExists(t, filepath.Join(root, "srv", "data"))
    entries, _ := os.ReadDir(seedDir)
    assert.Empty(t, entries)
}

func TestPrepareSeedRefusesFileSymlinkAndEscape(t *testing.T) {
    root := t.TempDir()
    require.NoError(t, os.WriteFile(filepath.Join(root, "work"), nil, 0o644))
    require.NoError(t, os.Symlink("/", filepath.Join(root, "home")))
    require.NoError(t, os.Mkdir(filepath.Join(root, "srv"), 0o755))
    require.NoError(t, os.Symlink("..", filepath.Join(root, "srv", "up")))
    for _, m := range []string{"/work", "/home", "/srv/up/x"} {
        _, err := storage.PrepareSeed(root, filepath.Join(t.TempDir(), "seed"), m, "0:0")
        assert.ErrorIs(t, err, storage.ErrSeed, m)
        assert.EqualError(t, err, "data mount "+m+" is not a directory in the image", m)
    }
    _, err := os.Lstat(filepath.Join(root, "home"))
    assert.NoError(t, err, "nothing was moved")
}

func TestLookupUser(t *testing.T) {
    root := t.TempDir()
    require.NoError(t, os.MkdirAll(filepath.Join(root, "etc"), 0o755))
    require.NoError(t, os.WriteFile(filepath.Join(root, "etc", "passwd"),
        []byte("root:x:0:0:root:/root:/bin/sh\ndev:x:1001:1002:Dev:/home/dev:/bin/bash\n"), 0o644))
    owner, err := storage.LookupUser(root, "dev")
    require.NoError(t, err)
    assert.Equal(t, "1001:1002", owner)
    owner, err = storage.LookupUser(root, "")
    require.NoError(t, err)
    assert.Equal(t, "0:0", owner)
    _, err = storage.LookupUser(root, "nobody")
    assert.EqualError(t, err, `default user "nobody" not found in the image`)
    _, err = storage.LookupUser(t.TempDir(), "")
    assert.NoError(t, err, "root needs no passwd file")
}
```

And in `storage/grow_test.go`:

```go
func TestGrowCommands(t *testing.T) {
    f := &run.Fake{}
    require.NoError(t, storage.Grow(ctx, f, "/d/data.ext4", 20<<30))
    assert.Equal(t, []string{
        "truncate -s 21474836480 /d/data.ext4",
        "e2fsck -f -p /d/data.ext4",
        "resize2fs /d/data.ext4",
    }, f.Calls)
}

func TestGrowAcceptsFsckRepairs(t *testing.T) {
    // run.Exec wraps *exec.ExitError with %w; build one with a real exit status.
    for _, code := range []int{1, 2} {
        f := &run.Fake{Fail: map[string]error{"e2fsck": exitErr(t, code)}}
        assert.NoError(t, storage.Grow(ctx, f, "/d/data.ext4", 1<<30), code)
        assert.Len(t, f.Calls, 3)
    }
    f := &run.Fake{Fail: map[string]error{"e2fsck": exitErr(t, 4)}}
    err := storage.Grow(ctx, f, "/d/data.ext4", 1<<30)
    assert.ErrorContains(t, err, "e2fsck /d/data.ext4: ")
    assert.Len(t, f.Calls, 2, "resize2fs is not run")
}
```

`exitErr(t, code)` runs `exec.Command("sh", "-c", "exit N").Run()` and returns its `*exec.ExitError`, skipping when `sh` is missing.

Add to `storage/ext4_test.go`: `TestMakeExt4Command` asserts the existing call with `storage.RootOptions`, and a new `TestMakeExt4DataOptions` asserts `-L hvm-data -E root_owner=1000:1000` with `Ext4Options{Label: storage.DataLabel, Owner: "1000:1000"}`.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./storage`
Expected: FAIL to compile, undefined `PrepareSeed`, `LookupUser`, `Grow`, `Ext4Options`.

- [ ] **Step 3: Implement** `Ext4Options` in `storage/ext4.go` (the `-L` and `root_owner=` values come from `opts`), `PrepareSeed` and `LookupUser` in `storage/seed.go`, `Grow` in `storage/grow.go`; update the one call in `manager/create.go` to pass `storage.RootOptions`.

`PrepareSeed` walks the components of `mount` with `root.Lstat` on an `os.Root` of `rootDir`: the first absent component switches to the absent case (`mkdirAll` from `finalize.go`, then `os.MkdirAll(seedDir, 0o755)`); a component that is not a directory, symlinks included, is `ErrSeed`. In the present case it `os.Stat`s the directory for mode and owner (`syscall.Stat_t` `Uid`, `Gid`), `os.Rename`s it to `seedDir`, then `root.Mkdir(mount, mode)`, `os.Chmod` and `os.Chown` the new mount point. `Grow`'s `e2fsck` step checks `errors.As(err, *exec.ExitError)` and accepts `ExitCode()` 1 and 2.

- [ ] **Step 4: Run the tests, vet and gofmt**

Run: `go test -race ./storage ./manager && go vet ./... && test -z "$(gofmt -l .)"`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add storage manager/create.go
git commit -m "feat(storage): data disk seeding, labelled ext4 options and offline grow"
```

---

### Task 4: protocol 3, the agent's `Setup` and `guest.Setup`

**Files:**
- Modify: `agent/wire/wire.go`, `agent/wire/wire_test.go` (if present, else add the type names to the existing String test), `agent/agent.go`, `agent/agent_test.go`, `cmd/hvm-agent/main.go`, `cmd/hvm-agent/main_test.go`, `guest/guest.go`, `guest/guest_test.go`, `guest/guesttest/server.go`
- Create: `agent/mount.go`, `agent/mount_linux.go`, `agent/mount_other.go`, `agent/mount_test.go`

**Interfaces:**
- Produces:
  ```go
  package wire
  const Protocol = 3
  const (
      TypeSetup Type = 13 // host -> agent, JSON Setup
      TypeDone  Type = 14 // agent -> host, no payload
  )
  // Mount asks for the ext4 filesystem labelled Label at Path.
  type Mount struct {
      Label string `json:"label"`
      Path  string `json:"path"`
  }
  // Setup asks the agent to mount Mounts in order before the host goes on.
  type Setup struct {
      Mounts []Mount `json:"mounts"`
  }

  package agent
  // Mounter mounts data disks for a Setup request.
  type Mounter interface {
      // Mount mounts the ext4 filesystem labelled label at path, creating
      // path, and returns nil when path is already mounted from that very
      // device. Errors read "label hvm-data: no such disk",
      // "mount /home: <errno text>" or "mount /home: already mounted from /dev/vdc".
      Mount(label, path string) error
  }
  // LabelMounter mounts by filesystem label on Linux; elsewhere every Mount
  // fails "mount: unsupported on <GOOS>".
  type LabelMounter struct{}
  func Serve(ctx context.Context, conn io.ReadWriteCloser, r Runner, mnt Mounter, version string) error

  package guest
  // SetupError is the agent's Error answer to a Setup.
  type SetupError struct{ Message string }
  func (e *SetupError) Error() string
  // Setup is Dial, Hello, Setup, then Done, Error (a *SetupError) or
  // "setup: expected done, got <type>", then Close, under replyTimeout as
  // Connect is.
  func Setup(ctx context.Context, socketPath string, uid int, mounts []wire.Mount) error

  package guesttest
  // Mounting returns a Server standing in for an agent that greets with
  // hello, answers a Setup with Done after recording its mounts, answers a
  // Connect with Connected, then reads until the peer closes.
  func Mounting(t testing.TB, hello wire.Hello) *Server
  // FailingSetup is Mounting whose Setup answer is Error{msg}.
  func FailingSetup(t testing.TB, hello wire.Hello, msg string) *Server
  // Mounts returns every mount a Setup asked for so far, in order.
  func (s *Server) Mounts() []wire.Mount
  ```

`LabelMounter` keeps three unexported function fields so its rule can be tested without root: `resolve func(label string) (dev string, err error)`, `mountinfo func() (io.ReadCloser, error)` and `mount func(dev, path string) error`; nil fields use the real implementations.

- [ ] **Step 1: Write the failing wire test**: in the existing `Type.String` table test add `TypeSetup: "setup"` and `TypeDone: "done"`, and assert `wire.Protocol == 3`.

- [ ] **Step 2: Write the failing agent tests** in `agent/agent_test.go`

```go
type fakeMounter struct {
    calls []string
    err   error
}
func (m *fakeMounter) Mount(label, path string) error { m.calls = append(m.calls, label+" "+path); return m.err }

func TestServeSetupMountsAndAnswersDone(t *testing.T) {
    host, guest := net.Pipe()
    m := &fakeMounter{}
    done := make(chan error, 1)
    go func() { done <- Serve(context.Background(), guest, nil, m, "test") }()
    dec, enc := wire.NewDecoder(host), wire.NewEncoder(host)
    readHello(t, dec) // the file's existing helper, asserting Protocol 3
    require.NoError(t, enc.WriteJSON(wire.TypeSetup, wire.Setup{Mounts: []wire.Mount{{Label: "hvm-data", Path: "/home"}}}))
    f, err := dec.Read()
    require.NoError(t, err)
    assert.Equal(t, wire.TypeDone, f.Type)
    assert.Equal(t, []string{"hvm-data /home"}, m.calls)
    host.Close()
    assert.NoError(t, <-done)
}

func TestServeSetupReportsMountError(t *testing.T) {
    // as above with m.err = errors.New("mount /home: no such device")
    // expects TypeError with Message "mount /home: no such device" and Serve returning nil
}
```

Update the existing "unexpected first frame" test's expected message to `expected exec, connect or setup, got <type>`.

- [ ] **Step 3: Write the failing mounter tests** in `agent/mount_test.go` for the pure parts, which must not need root:

```go
func TestAlreadyMounted(t *testing.T) {
    mountinfo := "36 25 0:32 / /home rw - ext4 /dev/vdb rw\n37 25 0:33 / /work rw - ext4 /dev/vdc rw\n"
    src, ok := mountedFrom(strings.NewReader(mountinfo), "/home")
    assert.True(t, ok); assert.Equal(t, "/dev/vdb", src)
    _, ok = mountedFrom(strings.NewReader(mountinfo), "/srv")
    assert.False(t, ok)
}

func TestLabelOfSuperblock(t *testing.T) {
    sb := make([]byte, 2048)
    copy(sb[1024+0x78:], "hvm-data")
    assert.Equal(t, "hvm-data", labelOf(sb))
}
```

And the rule itself, with the three fields faked:

```go
func TestLabelMounterRule(t *testing.T) {
    info := func(s string) func() (io.ReadCloser, error) {
        return func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(s)), nil }
    }
    resolve := func(label string) (string, error) {
        if label == "hvm-data" { return "/dev/vdb", nil }
        return "", errors.New("no such disk")
    }
    var mounted []string
    mnt := func(dev, path string) error { mounted = append(mounted, dev+" "+path); return nil }

    m := agent.NewLabelMounter(resolve, info(""), mnt) // the test constructor exported from export_test.go
    require.NoError(t, m.Mount("hvm-data", "/home"))
    assert.Equal(t, []string{"/dev/vdb /home"}, mounted)

    mounted = nil
    m = agent.NewLabelMounter(resolve, info("36 25 0:32 / /home rw - ext4 /dev/vdb rw\n"), mnt)
    require.NoError(t, m.Mount("hvm-data", "/home"))
    assert.Empty(t, mounted, "already mounted from that device")

    m = agent.NewLabelMounter(resolve, info("36 25 0:32 / /home rw - ext4 /dev/vdc rw\n"), mnt)
    assert.EqualError(t, m.Mount("hvm-data", "/home"), "mount /home: already mounted from /dev/vdc")

    m = agent.NewLabelMounter(resolve, info(""), mnt)
    assert.EqualError(t, m.Mount("other", "/home"), "label other: no such disk")

    m = agent.NewLabelMounter(resolve, info(""), func(string, string) error { return syscall.ENODEV })
    assert.EqualError(t, m.Mount("hvm-data", "/home"), "mount /home: no such device")
}
```

`mountedFrom(r io.Reader, path string) (source string, ok bool)` parses `/proc/self/mountinfo` lines (field 5 is the mount point, the field after the `-` separator plus one is the source); `labelOf(sb []byte) string` reads 16 bytes at offset 1024+0x78 and trims NULs. Both, `LabelMounter.Mount` and the rule live in `agent/mount.go` without a build tag; `mount_linux.go` holds the real `resolve` (`/dev/disk/by-label/<label>` via `filepath.EvalSymlinks`, else a scan of `/sys/block/*` reading the first 2048 bytes of `/dev/<name>` and comparing `labelOf`), the real `mountinfo` (`os.Open("/proc/self/mountinfo")`) and the real `mount` (`os.MkdirAll(path, 0o755)` then `unix.Mount(dev, path, "ext4", 0, "")`); `mount_other.go` (`//go:build !linux`) gives a `mount` that returns the unsupported error. The mount point is created before `mount` is called, in `Mount` itself, so the rule covers it.

- [ ] **Step 4: Write the failing guest tests** in `guest/guest_test.go`

```go
func TestSetupDoneAndError(t *testing.T) {
    hello := wire.Hello{Protocol: wire.Protocol}
    mounts := []wire.Mount{{Label: "hvm-data", Path: "/home"}}
    srv := guesttest.Mounting(t, hello)
    require.NoError(t, guest.Setup(ctx, srv.Socket, os.Getuid(), mounts))
    assert.Equal(t, mounts, srv.Mounts())

    failing := guesttest.FailingSetup(t, hello, "mount /home: no such device")
    err := guest.Setup(ctx, failing.Socket, os.Getuid(), mounts)
    var se *guest.SetupError
    require.ErrorAs(t, err, &se)
    assert.Equal(t, "mount /home: no such device", se.Message)

    old := guesttest.Mounting(t, wire.Hello{Protocol: 2})
    err = guest.Setup(ctx, old.Socket, os.Getuid(), mounts)
    assert.ErrorIs(t, err, guest.ErrProtocol)
    assert.ErrorContains(t, err, "protocol 2 not supported; run hvm rebuild")
}
```

Update the existing protocol-mismatch test in `guest_test.go` to the new text.

- [ ] **Step 5: Run the tests to verify they fail**

Run: `go test ./agent/... ./guest/... ./cmd/hvm-agent`
Expected: FAIL to compile.

- [ ] **Step 6: Implement** the wire constants and types; `Serve`'s new parameter and `case wire.TypeSetup` (unmarshal, call `mnt.Mount` per mount in order, first error is `sendError`, else write `Frame{Type: wire.TypeDone}` and return nil); `LabelMounter` and the helpers; `ProtocolError.Error` returning `protocol %d not supported; run hvm rebuild`; `guest.Setup` modelled on `ProbeConnect` and `Connect` with its own exchange function; `guesttest.Mounting`, `FailingSetup` and `Mounts` (guarded by the Server's mutex); `cmd/hvm-agent/main.go` passing `agent.LabelMounter{}` and its test's `serve` call updated. Update `HoldOpen` to answer a `Setup` with `Done` as well, so every existing manager test keeps passing once Task 6 sends it.

- [ ] **Step 7: Run the tests**

Run: `go test -race ./agent/... ./guest/... ./cmd/hvm-agent ./manager && go vet ./... && test -z "$(gofmt -l .)"`
Expected: PASS. The manager's protocol-mismatch test (`TestStartFailsAtOnceOnProtocolMismatch`) may need its expected text updated to `protocol 1 not supported; run hvm rebuild`.

- [ ] **Step 8: Commit**

```bash
git add agent guest cmd/hvm-agent manager
git commit -m "feat(agent): protocol 3 with Setup mounts by label"
```

---

### Task 5: the second drive in `vmm`

**Files:**
- Modify: `vmm/configure.go`, `vmm/configure_test.go`, `vmm/jail.go`, `vmm/jail_test.go`

**Interfaces:**
- Produces:
  ```go
  package vmm
  // DataInJail is the data disk's path as Firecracker sees it.
  const DataInJail = "/data.ext4"
  // MachineConfig gains DataDisk bool: attach DataInJail as drive "data".
  // JailConfig gains DataPath string: on the host; "" means no data disk;
  // placed and chowned exactly as RootfsPath.
  ```

- [ ] **Step 1: Write the failing tests**

In `vmm/configure_test.go`, next to the existing happy-path test: `TestConfigureAttachesDataDisk` asserts, with `DataDisk: true`, the recorder's lines are `PUT /machine-config`, `PUT /boot-source`, `PUT /drives/rootfs`, `PUT /drives/data`, `PUT /network-interfaces/eth0`, `PUT /vsock`, `PUT /actions`, and that the `/drives/data` body contains `"drive_id":"data"`, `"path_on_host":"/data.ext4"`, `"is_root_device":false`, `"is_read_only":false`. The existing test asserts no `/drives/data` line when `DataDisk` is false.

In `vmm/jail_test.go`: `TestPrepareJailPlacesDataDisk` writes a `data.ext4` file, sets `DataPath`, and asserts `<Root>/data.ext4` exists with the same inode (`os.SameFile`) or, across filesystems, the same content, and that with `DataPath` empty no `data.ext4` is created.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./vmm -run 'TestConfigureAttachesDataDisk|TestPrepareJailPlacesDataDisk'`
Expected: FAIL, unknown fields.

- [ ] **Step 3: Implement** the constant, the field in `MachineConfig` with the `PutDrive` call after the root drive, and `DataPath` in `JailConfig` handled in `PrepareJail` with `linkOrCopy`, failing `place data disk in jail: <error>`, and added to the chown list when set. Mention `DataDisk` in `Configure`'s doc comment.

- [ ] **Step 4: Run the package tests**

Run: `go test -race ./vmm/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add vmm
git commit -m "feat(vmm): optional data drive in the jail and the machine config"
```

---

### Task 6: create with a data disk, and start that mounts it

**Files:**
- Modify: `manager/create.go`, `manager/create_test.go`, `manager/start.go`, `manager/start_test.go`, `manager/manager.go` (`toAPI`, `jailConfig`, `checkQuota`), `manager/manager_test.go` (fixture helpers)

**Interfaces:**
- Consumes: Tasks 1 to 5.
- Produces (unexported, used by Tasks 7 and 8):
  ```go
  package manager
  // specFromCreate validates cs as Create always has and returns the spec with
  // defaults applied, data included; errors wrap ErrInvalid.
  func specFromCreate(cs api.CreateSpec) (spec.Workspace, error)
  // buildResult is what build leaves in <dir>/build.
  type buildResult struct {
      DefaultUser string
      Rootfs      string // <dir>/build/rootfs.ext4
      Data        string // <dir>/build/data.ext4, "" when not seeded
  }
  // build builds w's image and root disk into <dir>/build, seeding a data
  // disk there too when seedData is set (w.DataMount and w.DataGiB say where
  // and how big). It no longer removes <dir>/build; commit or the caller does.
  func (m *Manager) build(ctx context.Context, w store.Workspace, dockerfile string, buildCtx io.Reader, log io.Writer, seedData bool) (res buildResult, imaged bool, err error)
  // commit renames the built disks into <dir> and removes <dir>/build.
  func (m *Manager) commit(dir string, res buildResult) error
  // checkQuota gains exclude: the id of a workspace whose current sizes are
  // left out of the usage, "" for a create.
  func (m *Manager) checkQuota(ctx context.Context, w store.Workspace, exclude string) error
  ```

- [ ] **Step 1: Write the failing create tests** in `manager/create_test.go`

```go
func TestCreateWithDataDisk(t *testing.T) {
    f := newFixture(t)
    w, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(20)}}, contextTar(t), io.Discard)
    require.NoError(t, err)
    assert.Equal(t, "/home", w.DataMount)
    assert.Equal(t, 20, w.DataGiB)
    dir := filepath.Join(f.data, "vms", w.ID)
    assert.FileExists(t, filepath.Join(dir, "data.ext4"))
    info, _ := os.Stat(filepath.Join(dir, "data.ext4"))
    assert.Equal(t, int64(20)<<30, info.Size())
    assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
    calls := f.r.calls()
    data := calls[len(calls)-2] // the data disk's mkfs comes before the root disk's
    assert.Contains(t, data, "mkfs.ext4")
    assert.Contains(t, data, "-L hvm-data -E root_owner=0:0 -d "+filepath.Join(dir, "build", "seed"))
    assert.Contains(t, calls[len(calls)-1], "-L hvm-root")
    assert.NoDirExists(t, filepath.Join(dir, "build"))
}

func TestCreateDataDefaults(t *testing.T) {
    // Data: &api.DataSpec{} gives DataMount "/home", DataGiB 10; Data nil gives "" and 0 and no data.ext4
}

func TestCreateDataDiskTooSmallRegistersNothing(t *testing.T) {
    // The fixture's tar is faked, so the extracted tree is empty unless the
    // seqRunner's new tree field names a directory to copy into tar's -C target.
    tree := t.TempDir()
    big := filepath.Join(tree, "home", "big")
    require.NoError(t, os.MkdirAll(filepath.Dir(big), 0o755))
    bf, _ := os.Create(big); require.NoError(t, bf.Truncate(900<<20)); bf.Close() // sparse, counts as 900 MiB
    f := newFixture(t); f.r.tree = tree
    _, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Data: &api.DataSpec{SizeGiB: api.Int(1)}}, contextTar(t), io.Discard)
    assert.ErrorIs(t, err, storage.ErrDiskTooSmall)
    _, err = f.st.Get(ctx, 1000, "demo")
    assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestCreateQuotaCountsDataDisk(t *testing.T) {
    // Quota{DiskGiB: 25}: a create with disk 10 and data 20 fails
    // "quota exceeded: disk_gib: 0 in use, 30 requested, limit 25"; with data 10 it passes.
}

func TestCreateRejectsBadMount(t *testing.T) {
    _, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/usr"}}, contextTar(t), io.Discard)
    assert.ErrorIs(t, err, ErrInvalid)
    assert.ErrorContains(t, err, "data.mount: /usr is a path the image owns")
}
```

Add `tree string` to `seqRunner` and make its `Run` copy `tree` into the `-C` argument of a `tar` call when set (`os.CopyFS` is in Go 1.23).

- [ ] **Step 2: Write the failing start tests** in `manager/start_test.go`

```go
func TestStartAttachesAndMountsDataDisk(t *testing.T) {
    f := newFixture(t)
    f.withAgent(t, guesttest.Mounting(t, wire.Hello{Protocol: wire.Protocol}))
    w := f.createWithData(t, 1000, "demo", "/home", 20) // new fixture helper beside create; storeRow(t, f, id) below is f.st.GetByID
    _, err := f.m.Start(ctx, 1000, "demo")
    require.NoError(t, err)
    lines := f.rec.Lines()
    assert.Contains(t, lines, "PUT /drives/data")
    assert.Less(t, lastIndex(lines, "PUT /drives/rootfs"), lastIndex(lines, "PUT /drives/data"))
    assert.Equal(t, []wire.Mount{{Label: "hvm-data", Path: "/home"}}, f.agent.Mounts())
    jail, _ := vmm.JailFor(f.m.jailConfig(storeRow(t, f, w.ID)))
    assert.FileExists(t, filepath.Join(jail.Root, "data.ext4"))
}

func TestStartWithoutDataDiskSendsNoSetup(t *testing.T) {
    // Mounting agent, plain create: f.agent.Mounts() is empty, no PUT /drives/data
}

func TestStartFailsWhenSetupFails(t *testing.T) {
    f.withAgent(t, guesttest.FailingSetup(t, wire.Hello{Protocol: wire.Protocol}, "mount /home: no such device"))
    _, err := f.m.Start(ctx, 1000, "demo")
    assert.EqualError(t, err, "agent: setup failed: mount /home: no such device")
    row := storeRow(t, f, id)
    assert.Equal(t, store.StateStopped, row.State)
    assert.Equal(t, "agent: setup failed: mount /home: no such device", row.LastError)
}

func TestStartSetupHangIsNamed(t *testing.T) {
    ShortenAgentTimeout(t, 300*time.Millisecond)
    // agent answers Hello then reads forever: Agent(hello, nil)
    assert.EqualError(t, err, "agent: data disk did not answer within 300ms")
}
```

Update `TestStartFailsAtOnceOnProtocolMismatch` to expect `agent: protocol 1 not supported; run hvm rebuild`.

- [ ] **Step 3: Run the tests to verify they fail**

Run: `go test ./manager -run 'TestCreateWithDataDisk|TestCreateData|TestCreateQuotaCountsDataDisk|TestCreateRejectsBadMount|TestStartAttaches|TestStartWithoutDataDisk|TestStartFailsWhenSetupFails|TestStartSetupHang'`
Expected: FAIL.

- [ ] **Step 4: Implement**

In `create.go`: extract `specFromCreate` from the top of `Create` (adding `Data` from `cs.Data`, `SizeGiB` nil meaning the default); insert the row with `DataMount` and `DataGiB`; call `build(..., seedData: w.DataMount != "")` then `commit`; `build` makes the root tree as today under `work`, then when `seedData`: `storage.LookupUser(root, defaultUser)` for the owner, `storage.PrepareSeed(root, filepath.Join(work, "seed"), w.DataMount, owner)`, `storage.MakeExt4(ctx, r, seed.Dir, filepath.Join(work, "data.ext4"), int64(w.DataGiB)<<30, storage.Ext4Options{Label: storage.DataLabel, Owner: seed.Owner})`; then the root disk into `work/rootfs.ext4` with `RootOptions`. A seed error wraps `ErrInvalid` when it is `storage.ErrSeed`. `commit` renames both into `dir` and removes `work`. The failure path of `Create` is unchanged.

In `manager.go`: `jailConfig` sets `DataPath` when `w.DataMount != ""`; `toAPI` copies the two fields; `checkQuota` takes `exclude` and skips that row's sizes, adding `r.DataGiB` to `used.DiskGiB` and `w.DiskGiB + w.DataGiB` as the request.

In `start.go`: `Configure` gets `DataDisk: w.DataMount != ""`; `waitForAgent` gains `mounts []wire.Mount` and, after `probeLoop`, runs `guest.Setup` once when `len(mounts) > 0`: a `*guest.SetupError` returns `fmt.Errorf("setup failed: %s", e.Message)` at once (the stage's prefix `agent: ` is added by `boot` as today), any other error is retried like a probe under the stage name `stageData = "data disk"`; then `connectLoop`.

- [ ] **Step 5: Run the manager tests, vet and gofmt**

Run: `go test -race ./manager && go vet ./... && test -z "$(gofmt -l .)"`
Expected: PASS.

- [ ] **Step 6: Commit**

```bash
git add manager
git commit -m "feat(manager): data disk at create and mounted at start"
```

---

### Task 7: `Manager.Rebuild`

**Files:**
- Create: `manager/rebuild.go`, `manager/rebuild_test.go`

**Interfaces:**
- Consumes: Task 6's `specFromCreate`, `build`, `commit`, `checkQuota`; Task 2's `UpdateSpec`; Task 3's `Grow`.
- Produces:
  ```go
  package manager
  // Rebuild replaces ownerUID's stopped workspace name's root disk from a
  // fresh build of cs and applies every change in cs; the data disk is kept,
  // grown when cs asks, created and seeded when the workspace gains one.
  func (m *Manager) Rebuild(ctx context.Context, ownerUID int, name string, cs api.CreateSpec, buildCtx io.Reader, log io.Writer) (api.Workspace, error)
  // planUpdate diffs sp against w: the SpecUpdate to write, whether the data
  // disk must be seeded (sp has one, w has none) and grown (both have one and
  // sp's is bigger). Errors wrap ErrInvalid with the shrink, dropped-disk and
  // name-mismatch messages of the global constraints.
  func planUpdate(w store.Workspace, sp spec.Workspace) (u store.SpecUpdate, seed, grow bool, err error)
  ```

- [ ] **Step 1: Write the failing tests** in `manager/rebuild_test.go`

```go
func TestPlanUpdate(t *testing.T) {
    w := store.Workspace{Name: "demo", VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10, DataMount: "/home", DataGiB: 20, DefaultUser: "dev"}
    sp := specWith(t, "demo", 4, 4096, 12, "/home", 30) // helper building a defaulted spec.Workspace
    u, seed, grow, err := planUpdate(w, sp)
    require.NoError(t, err)
    assert.Equal(t, store.SpecUpdate{VCPUs: 4, MemoryMiB: 4096, DiskGiB: 12, DNS: []string{"1.1.1.1"}, DataMount: "/home", DataGiB: 30, DefaultUser: "dev"}, u)
    assert.False(t, seed); assert.True(t, grow)

    _, seed, grow, err = planUpdate(store.Workspace{Name: "demo", VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10}, sp)
    require.NoError(t, err); assert.True(t, seed); assert.False(t, grow)

    for _, c := range []struct{ sp spec.Workspace; msg string }{
        {specWith(t, "demo", 2, 2048, 10, "/home", 10), "data disk is 20 GiB; 10 GiB would shrink it"},
        {specWith(t, "demo", 2, 2048, 8, "/home", 20), "root disk is 10 GiB; 8 GiB would shrink it"},
        {specWith(t, "demo", 2, 2048, 10, "", 0), "hvm.yaml has no data disk but the workspace has one; remove the workspace instead"},
        {specWith(t, "demo2", 2, 2048, 10, "/home", 20), "spec name demo2 does not match workspace demo"},
    } {
        _, _, _, err := planUpdate(w, c.sp)
        assert.ErrorIs(t, err, ErrInvalid); assert.ErrorContains(t, err, c.msg)
    }
}

func TestRebuildReplacesRootKeepsDataAndGrowsIt(t *testing.T) {
    f := newFixture(t)
    w := f.createWithData(t, 1000, "demo", "/home", 20)
    dir := filepath.Join(f.data, "vms", w.ID)
    before, _ := os.Stat(filepath.Join(dir, "data.ext4"))
    rootBefore, _ := os.Stat(filepath.Join(dir, "rootfs.ext4"))
    hostKey, _ := os.ReadFile(filepath.Join(dir, "ssh_host_ed25519_key.pub"))
    f.r.calls() // reset or note the length
    got, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: res(4, 4096, 12), Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(30)}}, contextTar(t), io.Discard)
    require.NoError(t, err)
    assert.Equal(t, [4]int{4, 4096, 12, 30}, [4]int{got.VCPUs, got.MemoryMiB, got.DiskGiB, got.DataGiB})
    after, _ := os.Stat(filepath.Join(dir, "data.ext4"))
    assert.True(t, os.SameFile(before, after), "the data disk's inode survives")
    rootAfter, _ := os.Stat(filepath.Join(dir, "rootfs.ext4"))
    assert.False(t, os.SameFile(rootBefore, rootAfter), "the root disk is a new file")
    assert.Equal(t, int64(12)<<30, rootAfter.Size())
    calls := f.r.calls()
    assert.Contains(t, calls, "truncate -s "+strconv.FormatInt(30<<30, 10)+" "+filepath.Join(dir, "data.ext4"))
    assert.Less(t, indexOf(calls, "docker buildx build"), indexOf(calls, "truncate"), "grow follows a successful build")
    assert.NotContains(t, strings.Join(calls, "\n"), "-L hvm-data", "no reseed")
    keyAfter, _ := os.ReadFile(filepath.Join(dir, "ssh_host_ed25519_key.pub"))
    assert.Equal(t, hostKey, keyAfter)
    assert.NoDirExists(t, filepath.Join(dir, "build"))
}

func TestRebuildAddsDataDisk(t *testing.T) {
    // plain create, then Rebuild with Data /work 10: data.ext4 appears, mkfs with -L hvm-data, row has /work and 10
}

func TestRebuildRefusesRunningAndBusy(t *testing.T) {
    // running: ErrState "wrong workspace state: workspace is running"; under Lock: ErrBusy
}

func TestRebuildFailedBuildLeavesEverything(t *testing.T) {
    f.r.fail("docker buildx build", errors.New("boom"))
    // row unchanged (VCPUs still 2), rootfs.ext4 same inode, data.ext4 same inode, no build/ dir
}

func TestRebuildQuotaExcludesOwnSizes(t *testing.T) {
    // Quota{DiskGiB: 30}: workspace with 10+20 rebuilt to 10+20 passes; to 10+25 fails
    // "quota exceeded: disk_gib: 0 in use, 35 requested, limit 30"
}

func TestRebuildGeneratesMissingHostKey(t *testing.T) {
    // delete the key files, Rebuild, both exist again and Start no longer refuses
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./manager -run 'TestPlanUpdate|TestRebuild'`
Expected: FAIL to compile.

- [ ] **Step 3: Implement `rebuild.go`**: lock; `Get`; state check; `specFromCreate`; `planUpdate`; `checkQuota` with a row carrying the new sizes and `exclude: w.ID`; set the row copy's `DiskGiB`, `DataMount`, `DataGiB` from `u` and call `build(..., seedData: seed)`; on error remove `build/` and return (image cleanup as `Create` does when `imaged`); `commit`; `storage.Grow` when `grow`; `UpdateSpec` with `u.DefaultUser = res.DefaultUser`; return `toAPI(GetByID)`.

- [ ] **Step 4: Run the manager tests**

Run: `go test -race ./manager`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add manager
git commit -m "feat(manager): rebuild a stopped workspace from a fresh build"
```

---

### Task 8: `Manager.Resize`

**Files:**
- Create: `manager/resize.go`, `manager/resize_test.go`

**Interfaces:**
- Consumes: `specFromCreate`, `planUpdate`, `checkQuota`, `storage.Grow`, `UpdateSpec`.
- Produces:
  ```go
  // Resize applies cs's resources, dns and disk sizes to ownerUID's stopped
  // workspace name without a build, growing each disk that grew.
  func (m *Manager) Resize(ctx context.Context, ownerUID int, name string, cs api.CreateSpec) (api.Workspace, error)
  ```

- [ ] **Step 1: Write the failing tests** in `manager/resize_test.go`

```go
func TestResizeGrowsBothDisks(t *testing.T) {
    w := f.createWithData(t, 1000, "demo", "/home", 20)
    got, err := f.m.Resize(ctx, 1000, "demo", api.CreateSpec{Name: "demo", Resources: res(4, 4096, 12), Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(30)}})
    require.NoError(t, err)
    assert.Equal(t, [4]int{4, 4096, 12, 30}, ...)
    calls := f.r.calls()
    assert.Equal(t, []string{
        "truncate -s " + size(12) + " " + root, "e2fsck -f -p " + root, "resize2fs " + root,
        "truncate -s " + size(30) + " " + data, "e2fsck -f -p " + data, "resize2fs " + data,
    }, calls[len(calls)-6:])
    assert.NotContains(t, strings.Join(calls, "\n"), "docker")
}

func TestResizeNoChangeIsNoop(t *testing.T) {
    // same spec as the create: no new runner calls, workspace returned
}

func TestResizeRefusesShrinkRunningAndDroppedDisk(t *testing.T) {
    // the three messages, ErrInvalid or ErrState; no runner call made
}

func TestResizeFsckFailureKeepsRow(t *testing.T) {
    f.r.fail("e2fsck", exitErr(t, 4))
    // error contains "e2fsck", row's DiskGiB unchanged, no resize2fs call
}

func TestResizeAddsDataDiskIsRefused(t *testing.T) {
    // a spec adding data to a workspace without one is ErrInvalid
    // "hvm.yaml adds a data disk; run hvm rebuild" since seeding needs a build
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./manager -run TestResize`
Expected: FAIL to compile.

- [ ] **Step 3: Implement `resize.go`**: lock, `Get`, state check, `specFromCreate`, `planUpdate`; `seed` true is `ErrInvalid` `hvm.yaml adds a data disk; run hvm rebuild`; if `u` equals the row's current values return `toAPI(w)`; `checkQuota` excluding `w.ID`; `Grow` the root disk when `u.DiskGiB > w.DiskGiB`, then the data disk when `grow`; `UpdateSpec` with `u.DefaultUser = w.DefaultUser`.

- [ ] **Step 4: Run the manager tests**

Run: `go test -race ./manager`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add manager
git commit -m "feat(manager): resize a stopped workspace offline"
```

---

### Task 9: routes, client and CLI

**Files:**
- Modify: `api/api.go` (path comment), `daemon/server.go`, `daemon/server_test.go`, `client/client.go`, `client/client_test.go`, `cmd/hvm/commands.go`, `cmd/hvm/main.go` (usage, `commands`), `cmd/hvm/main_test.go`, `cmd/hvm/table.go`, `cmd/hvm/table_test.go` (or wherever `writeTable` is tested)

**Interfaces:**
- Consumes: `Manager.Rebuild`, `Manager.Resize`.
- Produces:
  ```go
  package daemon // Manager interface gains:
  Rebuild(ctx context.Context, ownerUID int, name string, cs api.CreateSpec, context io.Reader, log io.Writer) (api.Workspace, error)
  Resize(ctx context.Context, ownerUID int, name string, cs api.CreateSpec) (api.Workspace, error)

  package client
  func (c *Client) Rebuild(ctx context.Context, name string, cs api.CreateSpec, buildCtx io.Reader, log io.Writer) (api.Workspace, error)
  func (c *Client) Resize(ctx context.Context, name string, cs api.CreateSpec) (api.Workspace, error)

  package main // cmd/hvm
  // loadBuildSpec loads path, resolves the context and Dockerfile as create
  // does, and returns the CreateSpec and the context directory to pack.
  func loadBuildSpec(path string) (api.CreateSpec, string, error)
  ```

- [ ] **Step 1: Write the failing daemon tests** in `daemon/server_test.go`, following the create route's tests with the fake manager: `POST /v1/workspaces/demo/rebuild` with a multipart body streams events and ends with the workspace; a manager error of `ErrState` before output is 409 JSON; `POST /v1/workspaces/demo/resize` with a JSON `CreateSpec` body returns 200 and the workspace, `ErrInvalid` 400, `store.ErrNotFound` 404, a non-JSON body 400 `bad request: ...`.

- [ ] **Step 2: Write the failing client tests** in `client/client_test.go`: `Rebuild` sends `POST /v1/workspaces/demo/rebuild` with the `spec` and `context` parts and reads the stream exactly as `Create` (share one test helper); `Resize` sends `POST /v1/workspaces/demo/resize` with `Content-Type: application/json` and decodes the workspace, surfacing a 400 as `*client.Error` with the message.

- [ ] **Step 3: Write the failing CLI tests** in `cmd/hvm/main_test.go`, in the style of the create tests against a fake daemon: `hvm rebuild -f hvm.yaml` prints the build lines then `rebuilt demo (<id>)`; `hvm resize -f hvm.yaml` prints `resized demo (<id>)`; a 400 prints `hvm: data disk is 20 GiB; 10 GiB would shrink it` and exits 1; `rebuild` without `-f` prints usage and exits 2; `hvm ls` prints `10 GiB` for a workspace without a data disk and `10+20 GiB` with one.

- [ ] **Step 4: Run them to verify they fail**

Run: `go test ./daemon ./client ./cmd/hvm`
Expected: FAIL to compile.

- [ ] **Step 5: Implement**: the two handlers (`rebuild` reuses `create`'s multipart reading via a shared helper taking the manager call; `resize` uses `readRequest` from `daemon/exec.go` or a small JSON decode with the same 400 wording), registered as `POST ws+"/{name}/rebuild"` and `POST ws+"/{name}/resize"`; the client methods, `Create` and `Rebuild` sharing a `build(ctx, path, cs, buildCtx, log)` method; `loadBuildSpec` extracted from `create`, which now fills `Data` from `ws.Data`; `rebuild` and `resize` commands registered in `commands` and listed in `usage` as

```
  rebuild -f hvm.yaml     rebuild a stopped workspace from a fresh build; its data disk is kept
  resize -f hvm.yaml      apply the YAML's resources and disk sizes to a stopped workspace; disks only grow
```

and `writeTable` printing `%d+%d GiB` when `DataGiB > 0`. Update the `api.PathWorkspaces` comment to list `/rebuild` and `/resize`.

- [ ] **Step 6: Run everything**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race -short ./...`
Expected: PASS.

- [ ] **Step 7: Commit**

```bash
git add api daemon client cmd/hvm
git commit -m "feat(hvm): rebuild and resize commands and routes"
```

---

### Task 10: documentation, roadmap and spec amendments

**Files:**
- Modify: `README.md`, `docs/INSTALL.md`, `docs/ROADMAP.md`, `docs/superpowers/specs/2026-10-14-phase4b1-durable-disks-design.md`, `CLAUDE.md`

- [ ] **Step 1: README**

In "Use the CLI": add the two command lines after `hvm create` in the usage block, and in the paragraph after it describe `data` (`mount`, default `/home`; `size_gib`, default 10; the key opts in; seeded once at create from the image's directory; a rebuild keeps it; a changed mount only moves where the same disk appears). In "What lives on the host": add `data.ext4` to the `vms/<id>/` line. In "Smoke checks": add

```
20. With `data: {mount: /home, size_gib: 2}` in a copy of the example's
    hvm.yaml: `hvm create`, `hvm start`, `hvm exec demo -- touch /home/kept`,
    `hvm stop demo`, add `RUN apt-get install -y sl` to the Dockerfile,
    `hvm rebuild -f hvm.yaml` streams the build, `hvm start demo`, and
    `hvm exec demo -- sh -c 'ls /home/kept && which sl'` prints both.
21. Change `size_gib` to 3, `hvm stop demo`, `hvm resize -f hvm.yaml` returns
    in seconds, `hvm start demo`, and `hvm exec demo -- df -h /home` shows
    about 3G.
```

In "Known limitations": replace the first two bullets with "A workspace keeps the agent it was built with until `hvm rebuild`, which bakes the current one; `hvm start` refuses an older agent with `agent: protocol 2 not supported; run hvm rebuild`." and "Workspaces created before phase 4a-2 have no ssh host key; `hvm rebuild` gives them one, after which they start." Add "Disks only grow: `hvm rebuild` and `hvm resize` refuse a smaller `disk_gib` or `size_gib`, and a YAML that drops `data`."

- [ ] **Step 2: INSTALL**: change the `mke2fs` row to `mke2fs, e2fsck, resize2fs | e2fsprogs | the ext4 disks and their offline resize`.

- [ ] **Step 3: ROADMAP**: in the status table split 4b into `4b-1 | Durable disks: data disk, rebuild, resize | Done <date>` and `4b-2 | Runtime: port forwarding, secrets | Not started`; replace the "4b: durable workspaces" section with a "4b-1: durable disks" paragraph naming the spec and this plan and a "4b-2: runtime" paragraph carrying the yamux note. In `CLAUDE.md`'s "Guest sessions" paragraph, replace "they are re-created (until the roadmap's rebuild lands)" with "they are rebuilt with `hvm rebuild`".

- [ ] **Step 4: Spec amendments**: in the spec's `hvm.yaml` section change "`data: {}` and `data:` with a null value both mean the defaults" to "`data: {}` means the defaults; `data:` with a null value is the same as no key. Amended in 4b-1: a null value cannot be told from an absent key by the YAML decoder." In the CLI section change `10G+20G` to `10+20 GiB`. Amended in 4b-1 as well: `Resize` refuses a YAML that adds a data disk with `hvm.yaml adds a data disk; run hvm rebuild`, since seeding needs a build.

- [ ] **Step 5: Check prose rules and the scripts**

Run: `grep -n '—' README.md docs/INSTALL.md docs/ROADMAP.md CLAUDE.md docs/superpowers/specs/2026-10-14-phase4b1-durable-disks-design.md; go test -count=1 ./scripts`
Expected: no em-dash lines; the script tests pass.

- [ ] **Step 6: Commit**

```bash
git add README.md docs CLAUDE.md
git commit -m "docs: data disk, rebuild and resize; roadmap 4b-1 done"
```

---

### Task 11: whole-branch verification

- [ ] **Step 1: Full suite**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./...`
Expected: PASS, including `TestRelease`.

- [ ] **Step 2: Real ext4 where available**

Run: `go test ./storage -run 'Real|TestMakeExt4DataOptions' -v`
Expected: PASS, or skipped with `needs mkfs.ext4` or `needs e2fsck`.

- [ ] **Step 3: Smoke checks 1, 2, 20 and 21** on the KVM host after `sudo scripts/install.sh`, recording the outcome in the final report; if no such host is available, say so.
