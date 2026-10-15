# Phase 4c: consolidation Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Close every follow-up parked by the reviews of phases 3 to 4b-2 and the two gaps found in triage (Rebuild and Resize skipping the stuck-unit check, two flaky tests), with no new feature and no protocol change.

**Architecture:** Package by package. Each task takes the behaviour changes, messages, tests and polish of one or two packages, so every file is opened by one task. The manager work comes first (stuck gate, then storage seams, then rebuild), the guest and CLI after, docs and verification last.

**Tech Stack:** Go 1.24, no new dependency, testify, the existing `run.Fake`, `seqRunner`, `fcapitest`, `guesttest` fakes and the `cmd/hvm` stubs (`execStub`, `stubServer`, `fakeSSH`, `remoteEnv`, `runHVM`).

**Spec:** `docs/superpowers/specs/2026-10-15-phase4c-consolidation-design.md`. A third detail is decided here too: `hvm secrets` builds the Setup it delivers from the rows it just wrote instead of reading them back, so delivery can fail only on the guest (Task 4). Two details are pinned here and written into the spec's error table by Task 10 (the spec is unshipped, so it is edited directly): the contexts messages keep the store's usual prefix, `contexts file PATH: ignoring unknown fields: a, b` and `contexts file PATH: fields this hvm does not know: a, b; upgrade hvm to change contexts`, with unknown fields named as dotted paths (`theme`, `contexts.box.color`) in sorted order; and Resize's quota check is its only one, moved under `createMu` before the first Grow, since Resize has no build to wait for.

## Global Constraints

- Agent protocol stays 4 (`wire.Protocol`); no frame type, store migration or API field is added. A workspace built by v0.2.0 starts unrebuilt.
- Messages lower-case, no parentheses, no em-dashes in code, docs or comments; CLI errors print `hvm: <message>` and exit 1, usage 2.
- Exact texts: `data disk is missing; run hvm rebuild` (wrapping `ErrState`, so `wrong workspace state: data disk is missing; run hvm rebuild`, 409); `data mount /home is not a directory in the image` (wrapping `ErrInvalid`, 400); `data.ext4 is 25 GiB on disk; refusing to shrink it to 22 GiB` (Grow's existing text, wrapped in `ErrInvalid` by the rebuild preflight); `default user "dev" not found in the image` (wrapping `ErrInvalid`); `secrets stored; the guest agent is too old to take them; stop the workspace and run hvm rebuild` (502); the stuck refusals are the existing `ErrStuck` text wrapped as `start: `, `rebuild: `, `resize: `.
- All tests pass without root, KVM, Docker or vsock and with `-race`; root-only tests skip with a message. `go build ./... && go vet ./... && test -z "$(gofmt -l .)"` passes at every commit.
- Work on branch `phase4c-consolidation` off `main` in the main checkout, never a worktree. Every commit message ends with:
  ```
  Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>
  Claude-Session: https://claude.ai/code/session_01QepB7Lag1odqMS6B4xWTyA
  ```
- Doc comments and README prose wrap at about 80 columns; a line a task edits is left within that.

## Review Focus

1. A workspace without a data disk is rebuilt exactly as today: no `PrepareSeed`, no seed directory, no data stat. Test in Task 3.
2. A stuck workspace whose old unit is gone, released by Rebuild, keeps its cleared last error and `stopped` state when the build then fails, so a plain `hvm start` works afterwards. Test in Task 1.
3. A valid multi-line secret value whose second line reads `export X='y'` is one variable, not two: the parser resyncs on `export ` only after an error. Test in Task 6.
4. An unknown field nested in a context entry (`contexts.box.color`) is reported and blocks `Save` like a top-level one. Test in Task 7.
5. A path holding both `%` and a space, as `IdentityFile` in `hvm ssh-config`, comes out quoted and doubled at once: `IdentityFile "/home/a b/%%x/id_ed25519"`. Test in Task 7.

---

### Task 1: manager, stuck gate and the missing data disk

**Files:**
- Modify: `manager/start.go` (Start's checks and doc), `manager/rebuild.go` (Rebuild's first checks), `manager/resize.go` (Resize's first checks)
- Test: `manager/start_test.go`, `manager/rebuild_test.go`, `manager/resize_test.go`

**Interfaces:**
- Consumes: `(*Manager).releaseStuck(ctx, w) (store.Workspace, error)`, `hasData(w) bool`, test helpers `f.stuck`, `f.running`, `f.createWithData`, `showActive`, `showKilled`, `res`.
- Produces: the check order every later task relies on: state, `releaseStuck`, then anything else. The missing-disk error is built inline where used, `fmt.Errorf("%w: data disk is missing; run hvm rebuild", ErrState)`; no named variable.

- [ ] **Step 1: Write the failing tests**

In `manager/rebuild_test.go` and `manager/resize_test.go`, mirroring `TestStartRefusesStuckUnit` and `TestStartReleasesStuckUnitOnceGone`:

```go
func TestRebuildRefusesStuckUnit(t *testing.T) {
	f := newFixture(t)
	w := f.stuck(t, 1000, "demo")
	f.r.show = []string{showActive}
	n := len(f.r.calls())
	_, err := f.m.Rebuild(ctx, 1000, "demo", api.CreateSpec{Name: "demo"}, contextTar(t), io.Discard)
	require.ErrorIs(t, err, ErrStuck)
	assert.True(t, strings.HasPrefix(err.Error(), "rebuild: "), err)
	assert.NotContains(t, strings.Join(f.r.calls()[n:], "\n"), "docker buildx")
	assert.Equal(t, "still active after kill", storeRow(t, f, w.ID).LastError)
}
```

- `TestRebuildReleasesStuckUnitOnceGone`: `f.r.show = []string{showKilled}`; Rebuild succeeds, `LastError` is `""`, and `ip link del hvm0` comes before the first `docker buildx build` call.
- `TestRebuildAfterReleaseKeepsClearedStateOnBuildFailure` (Review Focus 2): `showKilled`, `f.r.fail("docker buildx build", errors.New("boom"))`; Rebuild fails with `boom`; the row is `stopped` with `LastError == ""`.
- `TestResizeRefusesStuckUnit`: `f.stuck`, `showActive`, Resize with `res(2, 2048, 12)` gives `ErrStuck` prefixed `resize: ` and no `truncate` call.
- `TestResizeReleasesStuckUnitOnceGone`: `showKilled`; Resize grows the root disk and clears the last error.
- In `start_test.go`, `TestStartStuckBeforeHostKey`: `f.stuck`, remove `ssh_host_ed25519_key.pub` from the workspace dir, `showActive`; Start returns `ErrStuck`, not `ErrState`.
- `TestStartMissingDataDisk`: `f.createWithData(t, 1000, "demo", "/home", 10)`, remove `data.ext4`; Start returns `ErrState` with `err.Error() == "wrong workspace state: data disk is missing; run hvm rebuild"`, no `systemd-run` call, row still `stopped`.
- `TestResizeMissingDataDisk`: same setup, Resize with a bigger root disk gives the same message and no `truncate` call.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./manager -run 'Stuck|MissingDataDisk|AfterRelease' -v`
Expected: the new tests FAIL (Rebuild and Resize build or grow; Start reports the host key; the missing disk is a raw error).

- [ ] **Step 3: Implement the order**

In `Start`, `Rebuild` and `Resize`, call `releaseStuck` right after the `stopped` check, wrapping its error as `start: %w`, `rebuild: %w`, `resize: %w`, and use the returned row from there on. In `Start` the host-key check moves after it. In `Start` and `Resize`, after `releaseStuck`, when `hasData(w)` stat `<dir>/data.ext4`; `fs.ErrNotExist` returns `fmt.Errorf("%w: data disk is missing; run hvm rebuild", ErrState)`, another stat error is returned wrapped as `start: %w` or `resize: %w`. Rebuild keeps its reseed path for a missing `data.ext4`. Update `Start`'s doc comment to state the order and reflow its long lines (`start.go:45-49`, `:242`).

- [ ] **Step 4: Run the manager tests**

Run: `go test -race ./manager`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add manager/start.go manager/rebuild.go manager/resize.go manager/*_test.go
git commit -m "fix(manager): rebuild and resize release or refuse a stuck workspace first"
```

---

### Task 2: storage and vmm

**Files:**
- Modify: `storage/seed.go`, `storage/grow.go`, `storage/ext4.go`, `manager/create.go` (callers only), `vmm/jail.go`
- Test: `storage/seed_test.go`, `storage/grow_test.go` (or the file holding Grow's tests), `storage/ext4_test.go`, `vmm/jail_test.go`, `manager/create_test.go`

**Interfaces:**
- Consumes: nothing new.
- Produces:
  ```go
  package storage
  // ErrNoUser is matched by LookupUser's error for a name absent from passwd.
  var ErrNoUser = errors.New("default user not found in the image")
  // PrepareSeed: defaultOwner is called only when mount is absent from the image.
  func PrepareSeed(rootDir, seedDir, mount string, defaultOwner func() (string, error)) (Seed, error)
  // RootExt4Options makes a root disk: label hvm-root owned by root.
  func RootExt4Options() Ext4Options
  ```
  `LookupUser`'s not-found error keeps its text `default user "dev" not found in the image` and matches `ErrNoUser` through an `Is` method, as `seedError` does for `ErrSeed`.

- [ ] **Step 1: Write the failing tests**

- `TestPrepareSeedLooksUpOwnerOnlyWhenAbsent`: with `home/` present, a `defaultOwner` that calls `t.Fatal` is never called; with `/srv/data` absent, one returning `"7:7", nil` gives `Seed.Owner == "7:7"`; one returning an error makes PrepareSeed return that error.
- `TestPrepareSeedRefusesExistingSeedDir`: absent mount, `seedDir` already holding a file: PrepareSeed fails.
- `TestPrepareSeedRestoresSpecialBits`: `home/` chmodded to `0o775|fs.ModeSetgid`, and in a second tree `work/` to `0o777|fs.ModeSticky`: the new mount point's `Mode()` keeps the perm and the special bit (skip the setgid half when the chmod did not take it as this user).
- `TestLookupUserMissingIsErrNoUser`: `errors.Is(err, storage.ErrNoUser)` and the text unchanged.
- `TestGrowFsckErrorNamesCommandOnce`: `run.Fake` failing `e2fsck` with `errors.New("boom")`: `err.Error() == "boom"`.
- `RootExt4Options()` replaces `RootOptions` in `ext4_test.go`; a test that two calls return equal values and mutating one does not change the next.
- `vmm`: `TestPrepareJailCopiesDataDiskWhenLinkFails` sets the package's `linkFile` to return `syscall.EXDEV` and asserts the jail's `data.ext4` is a regular file with the source's bytes and not the same inode; `TestPrepareJailMissingDataDisk` gives an error with prefix `place data disk in jail:`; in `TestPrepareJailPlacesDataDisk` the second `PrepareJail` uses a fresh `t.TempDir()` as `ChrootBase`.
- `manager`: `TestCreateMissingUserIsInvalid`: tree with `etc/passwd` lacking `dev`, image user `dev` (`f.r.output("docker image inspect", "dev\n")`), data mount `/srv/data` absent: Create returns `ErrInvalid` with `default user "dev" not found in the image`. `TestCreatePresentMountNeedsNoUser`: same passwd, tree with `home/`, mount `/home`: Create succeeds.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./storage ./vmm ./manager -run 'PrepareSeed|LookupUser|Grow|RootExt4|PrepareJail|MissingUser|PresentMount' -v`
Expected: compile errors, then FAIL.

- [ ] **Step 3: Implement**

`PrepareSeed` takes the owner func and calls it only in the absent branch; `absentSeed` uses `os.Mkdir(seedDir, 0o755)`; the doc says `seedDir` must not exist. `LookupUser`'s not-found case returns a `userError{name}` with `Is(target) bool { return target == ErrNoUser }`. `Grow` returns e2fsck's error unwrapped. `RootOptions` becomes the unexported `rootOptions` value returned by `RootExt4Options()`. In `manager/create.go`, `makeDataDisk` passes `func() (string, error) { o, err := storage.LookupUser(root, defaultUser); if errors.Is(err, storage.ErrNoUser) { return "", fmt.Errorf("%w: %w", ErrInvalid, err) }; return o, err }` and uses `storage.RootExt4Options()`. In `vmm/jail.go`, `linkOrCopy` calls a package `var linkFile = os.Link`.

- [ ] **Step 4: Run the packages**

Run: `go test -race ./storage ./vmm ./manager`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add storage vmm manager/create.go manager/create_test.go
git commit -m "fix(storage): owner looked up only for an absent mount; a missing user is invalid"
```

---

### Task 3: manager, rebuild

**Files:**
- Modify: `manager/create.go` (`build`), `manager/rebuild.go`, `manager/resize.go`, `manager/manager_test.go` (`seqRunner` doc)
- Test: `manager/rebuild_test.go`, `manager/resize_test.go`, `manager/create_test.go`

**Interfaces:**
- Consumes: Task 1's check order; Task 2's `PrepareSeed(rootDir, seedDir, mount, defaultOwner func() (string, error))`, `storage.ErrSeed`, `storage.RootExt4Options()`.
- Produces:
  ```go
  // applyUpdate returns w with u's resources, DNS and data disk fields.
  func applyUpdate(w store.Workspace, u store.SpecUpdate) store.Workspace
  ```

- [ ] **Step 1: Write the failing tests**

Each sets `f.r.tree` to a directory standing in for the extracted image, as `create_test.go` does, and captures the root disk's source in `f.r.onRun` on the call containing `-L hvm-root` (the path after `-d`).

- `TestRebuildEmptiesMountInRootDisk`: `createWithData(..., "/home", 10)`, tree with `home/ubuntu/.bashrc`; Rebuild with the same data spec; at the root `mkfs.ext4` call, `<root>/home` exists and is empty; no `-L hvm-data` call (no reseed); no `build/` afterwards.
- `TestRebuildRefusesSymlinkedMountBeforeMkfs`: tree with `srv/` and `home -> srv`; Rebuild returns `ErrInvalid` with `data mount /home is not a directory in the image`; no `mkfs.ext4` call after the rebuild started; `rootfs.ext4` is the same inode as before.
- `TestRebuildWithoutDataDiskRunsNoSeed` (Review Focus 1): `f.create` (no data), tree with `home/x`; Rebuild succeeds; at the root `mkfs.ext4` call `<root>/home/x` still exists.
- `TestRebuildPreflightsDataFileSize`: `createWithData(..., 20)`, `os.Truncate(data.ext4, 25<<30)`; Rebuild asking 22 returns `ErrInvalid` with `data.ext4 is 25 GiB on disk; refusing to shrink it to 22 GiB` and no `docker buildx` call.
- `TestRebuildQuotaRecheckedAfterBuild`: fixture with `Quota{DiskGiB: 30}`, two workspaces of 10 GiB, so the first check of a rebuild to 12 GiB passes (10 + 12); in `f.r.onRun` on `docker buildx build` raise the other workspace's `DiskGiB` to 20 through `f.st.UpdateSpec`, so the second check sees 20 + 12 over 30 (store only: `onRun` must not call the runner); Rebuild of the first to 12 GiB fails with `ErrQuota`; its row and `rootfs.ext4` are unchanged; no `build/` left.
- `TestRebuildCommitFailureRemovesBuild`: `f.create` (no data disk), make `<dir>/data.ext4` a directory holding a file, then a Rebuild that adds a data disk, so commit's second rename fails; Rebuild errors and `<dir>/build` does not exist.
- `TestRebuildGrowFailureAfterCommit`: fail `e2fsck`; the error is returned and the row's sizes are unchanged.
- `TestRebuildLateBuildFailureKeepsOldImage`: fail `mkfs.ext4`, which runs after the build retagged `<ImageTag>:user`; no call starting with `docker rmi` (Create's failure path removes `:user`, Rebuild must not, since the root disk in place was built from it), and the row is unchanged.
- `TestResizeNameMismatchAndBusy`: spec name `other` gives `ErrInvalid` with `spec name other does not match workspace demo`; Resize while another action holds the lock (as `TestRebuildRefusesRunningAndBusy` does) gives `ErrBusy`.
- `TestApplyUpdate`: all six fields copied, `ID`, `Name`, `State` untouched.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./manager -run 'TestRebuild|TestResize|TestApplyUpdate' -v`
Expected: the new tests FAIL.

- [ ] **Step 3: Implement**

In `build`, when `hasData(w)`: always run `storage.PrepareSeed(root, work/seed, w.DataMount, owner)` before the root disk is made, mapping `storage.ErrSeed` to `ErrInvalid` as `makeDataDisk` does; when `seedData` the seed feeds `makeDataDisk` (which no longer calls PrepareSeed itself), otherwise `os.RemoveAll(work/seed)`. Rebuild, before the build and when it keeps the data disk (`hasData(w) && !seed`), stats `data.ext4` and refuses `int64(u.DataGiB)<<30 < size` with `fmt.Errorf("%w: data.ext4 is %d GiB on disk; refusing to shrink it to %d GiB", ErrInvalid, size>>30, u.DataGiB)`. After the build, Rebuild takes `m.createMu`, calls `checkQuota(ctx, next, w.ID)` again, and holds the lock through `commit`, Grow and `UpdateSpec`; Resize moves its single `checkQuota` under `createMu` held from there through `UpdateSpec`. `commit` failing removes `<dir>/build` (`errors.Join`). `applyUpdate` replaces the five-field copies in both files. Rebuild's doc comment gains: `UpdateSpec` and `ReplaceSecrets` are two writes, and a rerun repairs a failure between them; the `WithoutCancel` comment drops "nor leave the new disks in place with the old row"; long lines in `rebuild.go:18-31` reflowed. `seqRunner`'s doc gains: `onRun` runs under the runner's lock and must not call the runner.

- [ ] **Step 4: Run the manager tests**

Run: `go test -race ./manager`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add manager
git commit -m "fix(manager): rebuild checks and empties the mount path, preflights the data disk, rechecks the quota"
```

---

### Task 4: secrets delivery, daemon and store

**Files:**
- Modify: `manager/secrets.go`, `store/store.go` (doc only)
- Test: `manager/secrets_test.go`, `daemon/server_test.go`, `store/store_test.go`

**Interfaces:**
- Consumes: `guest.ErrProtocol`, `*guest.SetupError`, `guesttest.Agent`, `guesttest.Listen`, `f.withAgent`.
- Produces: no new exported name.

- [ ] **Step 1: Write the failing tests**

- `TestSetSecretsOldAgentSaysRebuild`: running workspace, then `f.withAgent` to an agent answering `wire.Hello{Protocol: 3}`; SetSecrets returns an error that `errors.Is(err, ErrGuest)` with text exactly `secrets stored; the guest agent is too old to take them; stop the workspace and run hvm rebuild`; the rows are replaced.
- `TestSetSecretsDeliversWhenRunning` additionally asserts the delivered `Setup`'s secret names, values and mounts, which now come from the rows SetSecrets wrote rather than a second read.
- `TestSetupFromRows`: a workspace with a data disk and two rows gives one `hvm-data` mount at the data path, the two secrets in order and the default user.
- `daemon`: `TestSetSecretsBodyOverLimit` sends `maxSecretsRequest+1` bytes and expects 400; `TestSetSecretsErrorMapping`'s 502 row uses `secrets stored; delivery failed: boom; they apply at the next start` built through a bare error wrapping `manager.ErrGuest` without the `guest unreachable:` prefix; `TestRebuildErrorBeforeLogIsAStatus` and the other `Contains` assertions on full messages in `server_test.go` become `Equal`.
- `store`: `TestDataDiskAndUpdateSpecRoundTrip` asserts `Name`, `State`, `Idx` and `ImageTag` unchanged by `UpdateSpec`; `TestSecretsRoundTrip` split into `t.Run` subtests, one per behaviour.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./manager ./daemon ./store -run 'Secrets|UpdateSpec|Rebuild' -v`
Expected: the old-agent and `TestSetupFromRows` tests FAIL.

- [ ] **Step 3: Implement**

Split `setupRequest` into `setupFromRows(w store.Workspace, rows []store.Secret) wire.Setup` and the store read Start keeps using. `deliver(ctx, w, req wire.Setup)` takes the request; `SetSecrets` builds it with `setupFromRows` from the rows it just wrote, so nothing but the dial, `Hello` and `Setup` exchange can fail inside delivery, and every such failure is the guest's (the spec's "store or jail failure is returned as is" holds by construction; its error table row is reworded by Task 10). `deliveryError` gains `old bool`; when `errors.Is(err, guest.ErrProtocol)` its `Error()` is the old-agent text; it still unwraps to `ErrGuest`. `store.Secret`'s doc says an empty value reads back nil, so callers compare `len(Value)`.

- [ ] **Step 4: Run the packages**

Run: `go test -race ./manager ./daemon ./store`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add manager/secrets.go manager/secrets_test.go daemon/server_test.go store
git commit -m "fix(manager): delivery to an old agent says rebuild; store errors are not guest errors"
```

---

### Task 5: spec and secrets

**Files:**
- Modify: `spec/spec.go`, `spec/secrets.go`, `secrets/secrets.go`
- Test: `spec/spec_test.go`, `spec/secrets_test.go`, `secrets/secrets_test.go`

**Interfaces:**
- Produces:
  ```go
  package spec
  // MaxSecretName is the longest secret name in bytes.
  const MaxSecretName = 64
  // CheckSecretName returns the first of the invalid-name, too-long and
  // reserved errors for the name at index i, or nil.
  func CheckSecretName(i int, name string) error
  ```
  `secrets.Check` calls it and keeps its own duplicate check; `secrets.maxName` goes.

- [ ] **Step 1: Write the failing tests**

- `spec`: in the mount table test, `/var/run`, `/var/run/x`, `/var/lock` refused (`data.mount: /var/run is a path the image owns`, `data.mount: /var/run/x is under /var/run, which the image owns`), `/var`, `/var/lib/docker` and `/usrx` accepted; `size_gib: -1` gives `must be 1-1024, got -1` in its message; `data: {mount: ""}` loads with `Mount == "/home"`; an unknown key under `resources` and under `data` still fails with the same text through `knownKeys`; a `file: ~/x` source with `HOME` unset plus an invalid secret name returns an error holding both messages.
- `spec/secrets_test.go`: `TestCheckOverrides` with two undeclared names `B` and `A` reports `A` before `B`; `TestCheckSecretName` for `"my-token"`, a 65-byte name and `PATH`.
- `secrets`: `TestFileSourceOverLimitStopsReading` with a 200 KiB file fails with `70`-style KiB-over-limit text computed from `MaxValue+1` bytes, not the whole file (assert the reported KiB is 65); same for a `command` printing 200 KiB; `TestTotalRoundsUp` with values summing to `MaxTotal+1` gives `secrets: 1.1 MiB in all is over the 1 MiB limit`; `TestShellRunnerStdinIsEmpty` runs `readlink /proc/self/fd/0` and expects `/dev/null` (skip off Linux).

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./spec ./secrets -v`
Expected: the new cases FAIL.

- [ ] **Step 3: Implement**

`imageOwned` gains `/var/run` and `/var/lock`. The `resources` and `data` unknown-key loops call `knownKeys`. `resolvePaths` errors are joined with `Validate`'s. `spec/secrets.go` uses `slices.Sort` and drops `sort`; `validateSecrets` calls `CheckSecretName`. `resolveOne` reads `file` and `command` output through `io.LimitReader(r, MaxValue+1)` (the command's stdout through a capped writer). The total uses `math.Ceil(float64(total)*10/(1<<20))/10` with `%.1f`.

- [ ] **Step 4: Run the packages**

Run: `go test -race ./spec ./secrets`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add spec secrets
git commit -m "fix(spec): /var/run and /var/lock are image paths; secret sources are read capped"
```

---

### Task 6: agent

**Files:**
- Modify: `agent/secrets.go`, `agent/exec.go`, `agent/agent.go`, `agent/mount.go`, `agent/mount_linux.go`, `cmd/hvm-agent/main.go`
- Test: `agent/secrets_test.go`, `agent/agent_test.go`, `agent/mount_test.go`, `agent/mount_linux_test.go` (new), `agent/connect_test.go`, `agent/exec_test.go`, `agent/pty_test.go`, `cmd/hvm-agent/main_test.go`

**Interfaces:**
- Produces:
  ```go
  // ParseEnvFile returns the variables of an env file written by EnvLine.
  // An entry it cannot parse is skipped up to the next line starting with
  // "export " and its line number is added to bad; an unterminated value
  // ends the parse. err is a read error or a file over 2 MiB.
  func ParseEnvFile(r io.Reader) (vars []string, bad []int, err error)
  ```
  `resolveLabel` reads `/sys/block` and `/dev` through package variables `sysBlock = "/sys/block"` and `devDir = "/dev"` so a test can point them at a fake tree.

- [ ] **Step 1: Write the failing tests**

```go
func TestParseEnvFileSkipsBadLines(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		vars     []string
		bad      []int
	}{
		{"bad line between good ones", "export A='1'\ngarbage\nexport B='2'\n", []string{"A=1", "B=2"}, []int{2}},
		{"export inside a value is data", "export M='x\nexport X=y'\n", []string{"M=x\nexport X=y"}, nil},
		{"numbering counts value lines", "export M='a\nb'\ngarbage\nexport B='2'\n", []string{"M=a\nb", "B=2"}, []int{3}},
		{"unterminated value ends the parse", "export A='1'\nexport U='never\n", []string{"A=1"}, []int{2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vars, bad, err := agent.ParseEnvFile(strings.NewReader(tc.in))
			require.NoError(t, err)
			assert.Equal(t, tc.vars, vars)
			assert.Equal(t, tc.bad, bad)
		})
	}
}
```
The second case is Review Focus 3. `TestParseEnvFileTooLarge`: `2<<20+1` bytes of valid lines return a non-nil `err`. `TestEnvLineAndParse` and `TestParseEnvFileRejectsOtherFormats` move to the new return values (a rejected format is now a `bad` entry).

- `TestExecInjectsGoodLinesAndLogs`: `readEnvFile` on a file with one bad line returns the good variables and logs one `env file` warning with `line=2` (capture through `slog.SetDefault` on a buffer handler in the test).
- `TestWriteSecretsEmptySetMakesNoDir`: empty set, no `secrets/` before: none after, and the fake chown was not called; `TestWriteSecretsEmptySetSweeps`: a set of one, then an empty set: `secrets/` holds no regular file and `env` is gone.
- `TestWriteSecretsWriteErrorLeavesNoTemp`: fake chown failing on a file: error `secret A: write: ...` and no `.tmp-*` in the directory.
- `TestWriteSecretsRealChown` (root only, `t.Skip` otherwise): the real default chown sets the owner.
- `TestStatfsTmpfs` skips unless `/proc/mounts` lists `/dev/shm` as `tmpfs`.
- `agent_test.go`: `TestServeSetupRefusesBadMount` for label `bad label`, path `rel/x` and path `/`: an `Error` frame starting `bad setup request: ` and no mount; `TestServeSetupNilMounter`: `serveSession` with a nil `Mounter` and a Setup with one mount answers `Error` `no mounter`; with no mounts it answers `Done`.
- `mount_test.go`: `TestMountedFromIgnoresSubdirBind`: a mountinfo line for `/home` with root field `/sub` is not a match; with root `/` it is.
- `mount_linux_test.go`: `TestResolveLabelFakeTree`: a fake `sys/block/vdb` and `dev/vdb` whose first 2 KiB holds an ext4 superblock labelled `hvm-data` (build it with `labelOf`'s offsets) resolves to `<dev>/vdb`; an unknown label gives `errNoDisk`.
- Flake: `expectEOF` in `connect_test.go` returns when `SetReadDeadline` gives `io.ErrClosedPipe`, since `net.Pipe` reports that once the far end closed. Then `go test -race -count=500 -run 'TestServeConnectCancelCloses|TestServeConnectGuestCloseEndsSession' ./agent` passes.
- `exec_test.go`'s `start` helper registers `t.Cleanup` sending SIGKILL to the child's process group, ignoring errors; `needPty` opens a pair with the package's pty opener and skips when that fails.
- `cmd/hvm-agent`: `TestShutdownLogsNoWarnPerSession`: two sessions open, cancel; the captured log has no `WARN` line.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./agent ./cmd/hvm-agent -v -run 'Env|WriteSecrets|Setup|MountedFrom|ResolveLabel|Shutdown'`
Expected: compile errors, then FAIL.

- [ ] **Step 3: Implement**

`ParseEnvFile` reads through `io.LimitReader(r, 2<<20+1)` and returns an error when more than `2<<20` bytes arrive; on a parse error it records the line, then advances to the next `"\nexport "` and continues. `readEnvFile` logs `slog.Warn("env file", "path", path, "line", n)` per bad line. `WriteSecrets` with `len(secrets) == 0` skips `makeDir` and the chown of `secrets/` and sweeps the directory only when it exists; its doc gains "a failure partway leaves a mixed set until the next Setup". In `Serve`'s Setup case, each mount is checked before any is mounted: `filepath.IsAbs(p) && filepath.Clean(p) == p && p != "/"` and the label matching `^[A-Za-z0-9_-]{1,16}$`; a nil `Mounter` with mounts answers `no mounter`. `mountedFrom` skips a line whose `fields[3] != "/"`. `readInput` takes `enc *wire.Encoder`. The `killDelay` and `terminate` docs add "sent as SIGHUP on a pty, see ptyProcess.Signal". `replaceFile`'s doc reflowed. In `cmd/hvm-agent/main.go`, a session error is logged at debug when `ctx.Err() != nil` or `errors.Is(err, net.ErrClosed)`.

- [ ] **Step 4: Run the packages and the flake loop**

Run: `go test -race ./agent ./cmd/hvm-agent && go test -race -count=500 -run 'TestServeConnectCancelCloses|TestServeConnectGuestCloseEndsSession' ./agent`
Expected: PASS, no failure in 500 runs.

- [ ] **Step 5: Commit**

```bash
git add agent cmd/hvm-agent
git commit -m "fix(agent): env file skips bad lines; setup input checked; empty secret set makes no dir"
```

---

### Task 7: ssh files, shell quoting and contexts

**Files:**
- Modify: `internal/shellquote/shellquote.go`, `cmd/hvm/sshfiles.go`, `cmd/hvm/ssh.go`, `cmd/hvm/forward.go` (option assembly only), `cmd/hvm/endpoint.go`, `contexts/contexts.go`, the `cmd/hvm` file that calls `contexts.Load`
- Test: `internal/shellquote/shellquote_test.go`, `cmd/hvm/sshfiles_test.go`, `cmd/hvm/ssh_test.go`, `cmd/hvm/endpoint_test.go`, `contexts/contexts_test.go`

**Interfaces:**
- Produces:
  ```go
  package contexts
  // Unknown returns the fields of the file this hvm does not know, as
  // sorted dotted paths such as "theme" or "contexts.box.color".
  func (s *Store) Unknown() []string
  package main // cmd/hvm
  // sshPath returns p for an ssh option value: every % doubled, and the
  // whole value double-quoted when it contains a space.
  func sshPath(p string) string
  ```

- [ ] **Step 1: Write the failing tests**

- `shellquote`: `TestQuoteBackslash`: ``Quote(`a\b`) == `'a'\\'b'` ``; `TestQuoteRoundTrip` runs `sh -c 'printf %s '+Quote(s)` for `a\b`, `a\`, `it's` and compares the output with `s`; the same through `fish -c` when `exec.LookPath("fish")` succeeds, else `t.Skip`.
- `sshfiles_test.go`: `TestSSHPath` for `/a/b` (unchanged), `/a/%h` (`/a/%%h`), `/a b/c` (`"/a b/c"`), `/a b/%x` (`"/a b/%%x"`); `TestStanzaEscapesPaths` (Review Focus 5): a config dir `/home/a b/%x` gives `IdentityFile "/home/a b/%%x/id_ed25519"` and the same quoting for `UserKnownHostsFile`; `TestSSHArgsEscapePaths`: `-i` and `UserKnownHostsFile=` values doubled and quoted the same way; the `ProxyCommand` value has `%` doubled and its arguments still quoted by `shellquote.Join`.
- `TestWriteKnownHostConcurrent`: 20 goroutines each writing a different alias into one dir; the file then holds all 20 lines; `known_hosts.lock` exists.
- `endpoint_test.go`: `TestRelativeSocketIsPinnedAbsolute`: `--socket rel.sock` run from a temp cwd gives a `ProxyCommand` holding `<cwd>/rel.sock` in `hvm ssh-config` output; same for `$HVM_SOCKET`.
- `contexts_test.go`: `TestLoadIgnoresUnknownFields`: a file with top-level `theme: dark` and `contexts.box.color: red` loads, `Get("box")` works, `Unknown()` is `[]string{"contexts.box.color", "theme"}` (Review Focus 4); `TestSaveRefusesUnknownFields`: `Add` then `Save` returns `contexts file PATH: fields this hvm does not know: contexts.box.color, theme; upgrade hvm to change contexts` and the file is unchanged; a file without unknown fields still saves.
- `endpoint_test.go`: `TestUnknownContextFieldsWarn`: running `hvm ls` with such a file prints `hvm: contexts file PATH: ignoring unknown fields: contexts.box.color, theme` once on stderr and succeeds.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./internal/shellquote ./contexts ./cmd/hvm -run 'Quote|SSHPath|Stanza|SSHArgs|KnownHost|RelativeSocket|Unknown' -v`
Expected: compile errors, then FAIL.

- [ ] **Step 3: Implement**

`Quote` replaces `\` with `'\\'` as well as `'` with `'\''`. `sshArgs` and `stanza` pass `knownHosts` and `identity` through `sshPath`; `proxyCommand`'s result has `%` doubled after `shellquote.Join`. `writeKnownHost` opens `known_hosts.lock` (0600, created) and holds `syscall.Flock(fd, LOCK_EX)` around the read, rewrite and rename. `resolve` in `endpoint.go` makes a socket from `--socket` or `$HVM_SOCKET` absolute with `filepath.Abs`. `contexts.Load` decodes strictly; on failure it decodes the file into `yaml.Node`, collects keys outside `current`/`contexts` and, per context, outside `ssh`/`socket`/`user`, as dotted paths, sorts them, decodes leniently into `file`, and stores them; a malformed file still fails as today. `Save` returns `s.fileError(fmt.Errorf("fields this hvm does not know: %s; upgrade hvm to change contexts", strings.Join(u, ", ")))` when `Unknown()` is not empty; check the store's `fileError` prefix gives exactly the message above. The `cmd/hvm` caller of `contexts.Load` prints the warning once through `s.fileError`'s prefix.

- [ ] **Step 4: Run the packages**

Run: `go test -race ./internal/shellquote ./contexts ./cmd/hvm ./tunnel`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/shellquote contexts cmd/hvm tunnel
git commit -m "fix(hvm): ssh options escape % and spaces; known_hosts locked; contexts read leniently"
```

---

### Task 8: CLI, build context, image and client

**Files:**
- Modify: `buildctx/pack.go`, `cmd/hvm/commands.go`, `cmd/hvm/forward.go`, `cmd/hvm/main.go` (usage line for resize if it lists `--secrets`), `image/builder.go`, `client/client.go` (doc only)
- Test: `buildctx/pack_test.go`, `cmd/hvm/main_test.go`, `cmd/hvm/forward_test.go`, `cmd/hvm/secrets_test.go`, `cmd/hvm/endpoint_test.go`, `image/builder_test.go`, `client/exec_test.go`

**Interfaces:**
- Consumes: Task 7's `sshPath` (forward's option list goes through `sshArgs`, unchanged here).
- Produces:
  ```go
  package buildctx
  // Pack: a walked regular file that os.SameFile matches with one of
  // exclude, given as paths in any spelling, is not packed.
  func Pack(contextDir string, w io.Writer, exclude ...string) error
  package main // cmd/hvm
  var getuid = os.Getuid
  // createSpec returns ws's resources, network and data disk as a CreateSpec,
  // without build paths or secrets.
  func createSpec(ws *spec.Workspace) api.CreateSpec
  // forwardOption drops its unused reverse parameter.
  func forwardOption(f forwardSpec) string
  ```

- [ ] **Step 1: Write the failing tests**

- `buildctx`: `TestPackExcludesHardLink`: `secrets.yaml` outside the context hard-linked as `ctx/s.yaml`; `Pack(ctx, w, secretsPath)` does not pack `s.yaml`; `TestPackExcludeMissingIgnored`: a nonexistent exclude path packs everything else; existing exclude tests pass absolute paths.
- `cmd/hvm`:
  - `TestExecLostConnectionExits125`: the stub reads frames until `StdinEOF` before returning; then `go test -race -count=500 -run TestExecLostConnectionExits125 ./cmd/hvm` passes.
  - `TestExecInterruptAfterLostStreamExits130` moves to `endpoint_test.go` on the remote path (`fakeSSH(t, "relay", sock)`, `remoteEnv`, `writeContexts`), and `TestExecLostStreamLocalIsImmediate`: through `--socket`, a lost stream with ctx cancelled 300 ms later exits 125 and returns before the cancel (assert `time.Since(start) < 200*time.Millisecond` and `cctx.Err() == nil` at return).
  - `TestLogsFollowLocalConnectErrorIsImmediate`: `logs -f` against a socket path that does not exist returns 1 in under 100 ms.
  - `TestExecTTYSkipsGrace`: with a fake terminal, a lost stream exits 125 without the 250 ms wait.
  - `TestForwardRejectsSignAndLeadingZero`: `+8080` and `08080` give `hvm: bad forward spec "+8080"; want PORT or LOCAL:REMOTE` and exit 1; `TestForwardReverse` adds `5432:15432` and pins `forwarding demo:5432 to 127.0.0.1:15432`.
  - `TestResizeSecretsFlagIsUsage` replaces `TestResizeIgnoresSecrets`: `resize -f x --secrets y` exits 2; `TestResizeWithoutDockerfile`: an `hvm.yaml` whose Dockerfile is removed still resizes against a stub; a default `hvm.secrets.yaml` next to it is never opened (make it unreadable mode 0 and expect success).
  - `TestRebuildServerErrorExitsOne`: a 409 from the rebuild route exits 1 with the server's message, as `TestResizeShrinkExitsOne` does.
  - `TestExecTTYRawModeFailure`: `fakeTerminal` gains `rawErr`; exit 1 with `hvm: terminal raw mode: boom`.
  - `TestLsShowsOwnerAsRoot` sets `getuid` to return 0 and `TestLsThroughContextShowsOwner` sets it to 1000, so the context branch is what passes.
  - `TestSecretsCommandFlag` split into `t.Run` subtests with a fresh buffer each; `resolvedSecrets` becomes `func resolvedSecrets() []api.Secret`.
- `image`: `TestUserNameRejectsGarbage`: getent output `x y:x:1000:...`, `../a:x:...` and a 33-byte name keep the uid `1000`; `dev:x:1000:...` gives `dev`.
- `client`: `TestExecCreditAfterStdinEOF` (non-nil stdin that hits EOF, then a Credit frame: no write after `StdinEOF`, no error); `TestExecCancelWhileWaitingForCredit` (zero window, ctx cancelled: `Exec` returns `context.Canceled` within 1 s).

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./buildctx ./cmd/hvm ./image ./client -v -run 'Pack|Exec|Logs|Forward|Resize|Rebuild|Raw|Owner|Secrets|UserName|Credit'`
Expected: the new tests FAIL.

- [ ] **Step 3: Implement**

`Pack` stats each exclude path once (skipping errors) and, for each walked regular file, compares `d.Info()` with them by `os.SameFile`; the relative-path matching and `contextPaths` go, and create, rebuild and `hvm secrets` pass `secretsPath` and the default `hvm.secrets.yaml` path as given. `resize` parses its own flag set with only `-f`, loads the spec with `spec.Load` and sends `createSpec(ws)`; `buildSpec` calls `createSpec` for the shared fields. `interrupted(ctx, remote, tty bool)` waits `interruptGrace` only when `remote && !tty`, else returns `ctx.Err() != nil`; exec passes `ep.client.Remote` and its tty flag, `logs -f` passes `ep.client.Remote` and false. `parseForwardSpec` checks each port with a digits-only loop and a first digit other than `0` before `Atoi`. `ls` uses `getuid()`. `userName` accepts the name only when it matches `^[A-Za-z_][A-Za-z0-9._-]*\$?$` and `len <= 32`. `writeBuildBody`'s doc and `commands.go:321` reflowed.

- [ ] **Step 4: Run the packages and the flake loop**

Run: `go test -race ./buildctx ./cmd/hvm ./image ./client && go test -race -count=500 -run TestExecLostConnectionExits125 ./cmd/hvm`
Expected: PASS, no failure in 500 runs.

- [ ] **Step 5: Commit**

```bash
git add buildctx cmd/hvm image client
git commit -m "fix(hvm): exclude by file identity; resize takes no secrets; grace only for remote non-tty"
```

---

### Task 9: scripts and CI

**Files:**
- Modify: `scripts/release.sh`, `scripts/scripts_test.go`, `scripts/release_test.sh`, `.github/workflows/ci.yml`, `.github/workflows/release.yml`

- [ ] **Step 1: Write the failing test**

In `scripts/release_test.sh`, a case that runs `release.sh` from a temp directory holding a `go.mod` with `module example.com/other` and expects exit 1 with `release: run from the repository root` on stderr.

- [ ] **Step 2: Run it to verify it fails**

Run: `go test -count=1 -run TestRelease ./scripts`
Expected: FAIL (the guard only checks that `go.mod` exists).

- [ ] **Step 3: Implement**

`release.sh`: `grep -qx 'module github.com/kenaucly/hvm' go.mod 2>/dev/null || { echo 'release: run from the repository root' >&2; exit 1; }`. `TestRelease` walks the repository from `..` and calls `os.Stat` on every `*.go` file, `go.mod`, `go.sum`, `contrib/hvmd.service` and `docs/INSTALL.md` before `runScript`, skipping `dist/` and `.git/`. Both workflows: `actions/checkout@v5`, `actions/setup-go@v6`.

- [ ] **Step 4: Run the script tests**

Run: `go test -count=1 ./scripts`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add scripts .github/workflows
git commit -m "chore: release guard checks the module; test cache sees sources; ci actions on node 24"
```

---

### Task 10: docs

**Files:**
- Modify: `README.md`, `docs/INSTALL.md`, `CLAUDE.md`, `docs/ROADMAP.md`, `docs/superpowers/specs/2026-10-14-phase4b1-durable-disks-design.md`, `docs/superpowers/specs/2026-10-14-phase4b2-runtime-design.md`, `docs/superpowers/specs/2026-10-13-phase4a-interactive-shell-design.md`, `docs/superpowers/specs/2026-10-15-phase4c-consolidation-design.md`

- [ ] **Step 1: README**

`###` headings `Port forwarding` and `Secrets` over the two existing paragraphs; "root or a member of the env file's group" where it says "as root or as the default user"; the host section's image bullet gives the profile snippet its own clause; the user text states that a line the agent cannot parse in `/run/hvm/env` is skipped with a warning in the agent's journal, and that an older hvm warns about and keeps fields of `contexts.yaml` it does not know but refuses to change the file; `hvm resize` usage without `--secrets`; known limitations: remove or reword every line this phase made false (check the env file, stuck workspace and resize lines); reflow README lines over 80 columns that this phase or the triage flagged (`vms/<id>` bullet, lines near 209, 219, 271, 275). Add smoke checks after the last one, numbered on: the four checks of the spec's Testing section, verbatim in intent, each with its commands and expected output.

- [ ] **Step 2: Specs**

Add `Amended in 4c:` sentences: 4b-1 spec Start paragraph (Start, Rebuild and Resize release or refuse a stuck workspace before any other check; Start and Resize report `data disk is missing; run hvm rebuild`); 4b-1 rebuild paragraph (the mount path is checked against the new image and emptied in the new root disk; the data file size is checked before the build; the quota is checked again before commit); the 4b-1 error row naming `hvm ssh`, `hvm forward` or `hvm ssh-config`; 4b-2 spec (delivery to an older agent message; the env file parser skips bad lines; `hvm resize` takes no `--secrets`; a note under the error table that `Load` and `LoadSecrets` rows carry the path; backticks on `hvm exec --user nobody`); 4a spec (ssh option paths escape `%` and quote spaces; `known_hosts` rewritten under a lock; a relative socket pinned absolute). In the 4c spec (unshipped, edited directly): the two contexts rows of the error table take the texts pinned in this plan's header; the Resize quota sentence says its single check moves under `createMu` before the first Grow; the `hvm secrets` store-error row becomes "the request is built from the rows just written, so delivery fails only on the guest".

- [ ] **Step 3: INSTALL, CLAUDE.md, ROADMAP**

INSTALL lines 3 to 7 reflowed. CLAUDE.md: `hvm ssh` and `hvm forward` each open their own ssh session to the host through `tunnel`; the scripts sentence says the script tests stat the scripts so edits invalidate the cache, and `-count=1` is for repeated runs. ROADMAP: status row `| 4c | Consolidation of the follow-ups parked by the 3 to 4b-2 reviews | Done 2026-10-15 |` (date of the merge) above phase 5, and a `### 4c: consolidation` section naming the spec and plan, summarising what changed in a paragraph, and listing the items closed without a change: the agent's Credit write stall (bounded by shutdown, documented in 4a-1), the N+1 reads of `hvm ls` (ruled acceptable), 2 MiB frames from both peers (ruled), the old image left untagged after rebuild (documented limitation), a failure after `PrepareSeed`'s rename leaving the work tree without its mount dir (callers discard the tree).

- [ ] **Step 4: Check the copy**

Run: `grep -rn '—' README.md docs CLAUDE.md | grep -v '^docs/superpowers/plans/' ; awk 'length > 100' README.md docs/INSTALL.md | head`
Expected: no em-dash; no line this task touched over 100 columns.

- [ ] **Step 5: Commit**

```bash
git add README.md docs CLAUDE.md
git commit -m "docs: phase 4c behaviour, smoke checks, amendments and roadmap"
```

---

### Task 11: whole-branch verification

**Files:** none (verification only, no commit unless a fix is needed)

- [ ] **Step 1: The checks CI runs, then the full suite**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race -count=1 ./... && go test -count=1 ./scripts`
Expected: every package ok; root, KVM and Docker tests skip with their messages.

- [ ] **Step 2: The flakes, 500 runs each**

Run: `go test -race -count=500 -run TestExecLostConnectionExits125 ./cmd/hvm && go test -race -count=500 -run 'TestServeConnectCancelCloses|TestServeConnectGuestCloseEndsSession' ./agent`
Expected: ok, no failure.

- [ ] **Step 3: Sweeps**

Run: `grep -rn 'wire.Protocol = ' agent/wire; grep -rln '—' --include='*.go' --include='*.md' . | grep -v 'docs/superpowers/plans/'`
Expected: `Protocol = 4`; no file listed.

- [ ] **Step 4: Host checks**

On the KVM host: `sudo scripts/install.sh`; `hvm start demo` on the v0.2.0 workspace without a rebuild; the README smoke checks including the four new ones. Record each result in the ledger.

- [ ] **Step 5: CI**

Push the branch only when asked; otherwise record that CI runs at merge.
