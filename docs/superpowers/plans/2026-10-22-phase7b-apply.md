# Phase 7b: `hvm apply` Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `hvm apply` plans and runs whatever `hvm.yaml` needs, create, stop, rebuild, resize, secrets and start, with `--dry-run`; a build-context digest stored by hvmd tells a Dockerfile change from none; `hvm rebuild --drop-data` drops the data disk; `hvm secrets` reports unchanged values.

**Architecture:** Ten tasks, each green on its own, bottom up: the digest in `buildctx`; the API types and store migration 8; the client's three new calls; hvmd storing and carrying the digest; `Rebuild` with `dropData` and the new refusal; `SetSecrets` comparing before storing; `Manager.Plan` and its route; the CLI's `apply` running the plan through the existing client calls; the docs; the host checks. The plan is computed by hvmd under the workspace lock and run by the CLI step by step, so every step keeps the failure behaviour of the command it already is.

**Tech Stack:** Go 1.24, no new dependency; testify; `run.Fake`, `fcapitest`, `guesttest`, the `manager` fixture, `stubServer` in `cmd/hvm`, `httptest` in `client`.

**Spec:** `docs/superpowers/specs/2026-10-22-phase7b-apply-design.md`. Details decided here and not in the spec: `api.Plan` carries `DropsData string`, the mount path a planned rebuild drops, empty otherwise, so the CLI refuses without parsing a reason; `buildctx.Extract` is refactored around a tar walker that `Digest` and `ExtractDigest` share, and an entry's name in the digest is the cleaned name `Extract` uses, so `dir/` and `dir` digest alike; `readEvents` in `client` returns the final event's `Unchanged` flag and `finishStream` in `daemon` takes it; `Manager.Plan` compares the row, not the filesystems, so a resize cut off after its reservation plans nothing, and the README's existing sentence about rerunning `hvm resize` covers it; the plan's `resize` reason lists fields in the order `vcpus`, `memory_mib`, `disk_gib`, `data.size_gib`, `data.mount`, `dns`, `hooks`.

## Global Constraints

- Exact texts, CLI side: `plan for demo:`, `no changes for demo`, step lines indented two spaces as `stop: workspace is running`, `apply: rebuild` before a step's output, `applied demo`, `data disk would be dropped; run with --drop-data to lose /home`, `apply stopped at rebuild; run hvm apply again to continue`, `secrets of demo unchanged`.
- Exact texts, hvmd side, plan reasons: `create: no such workspace`, `stop: workspace is running`, `stop: workspace is suspended`, `stop: on_create pending`, `rebuild: build context changed`, `rebuild: image unknown`, `rebuild: hvm.yaml adds a data disk`, `rebuild: data disk dropped; /home will be lost`, `rebuild: data disk is missing`, `resize: memory_mib 2048 to 4096, disk_gib 10 to 20`, `secrets: 2 declared`, `start`. Refusal: `hvm.yaml has no data disk but the workspace has one; run hvm rebuild --drop-data to lose /home, or hvm apply --dry-run to see the plan`. Log line: `rebuild: remove data disk`.
- The digest is `sha256:` and 64 lower-case hex digits over `dockerfile\x00<name>\n` then per entry `<type>\x00<name>\x00<mode>\x00<linkname>\x00<size>\n` and a regular file's bytes; `<type>` is `f`, `d` or `l`, `<mode>` octal permission bits without a leading zero as `%o`, `<size>` decimal, `<linkname>` empty except for `l`.
- Plan step order: `create`, `stop`, `rebuild`, `resize`, `secrets`, `start`; `create` is followed by `start` only.
- Messages lower-case, no parentheses, no em-dashes anywhere in code, docs or comments; doc comments and README prose wrap at about 80 columns.
- Tests never name a real absolute path, even as a negative case: every path a test touches is under `t.TempDir()`. The suite runs as root on the development host.
- All tests pass without root, KVM or Docker and with `-race`; `go build ./... && go vet ./... && test -z "$(gofmt -l .)"` passes at every commit.
- Branch `phase7b-apply` off `main` in the main checkout, never a worktree. Every commit message ends with the two lines `Co-Authored-By: Claude Fable 5.1 <noreply@anthropic.com>` and `Claude-Session: https://claude.ai/code/session_012spfGy9mtMM8X7Vbd9noU5`.

## Review Focus

1. A tar whose directory entries carry a trailing slash, or whose entries come with owners and modification times, digests the same as `Pack`'s output of the same tree, so a context packed by another writer never forces a rebuild. Test in Task 1.
2. `SetSecrets` with the same secrets in another order, or with one secret's `mode` alone changed, reports unchanged in the first case and stores in the second, so a rotation is never skipped and a no-op never runs `on_secrets`. Test in Task 6.
3. A stopped workspace with `create_pending` plans `start` alone, no `stop`, and a running one with a secrets-only change plans `secrets` alone, no `stop` and no `start`. Test in Task 7.
4. `--drop-data` together with `--dry-run` runs nothing, and a plan whose drop step is refused sends no request after the plan. Test in Task 8.
5. A step that fails with exit 125, the connection lost, ends apply with 125 and the stopped-at line, and an interrupt during a step ends it with 130 and no line. Test in Task 8.

---

### Task 1: the build-context digest (`buildctx`)

**Files:**
- Modify: `buildctx/extract.go` (a tar walker shared by `Extract`, `Digest` and `ExtractDigest`)
- Create: `buildctx/digest.go`
- Test: `buildctx/digest_test.go`

**Interfaces:**
- Produces: `func Digest(r io.Reader, dockerfile string) (string, error)`; `func ExtractDigest(r io.Reader, dir string, maxBytes int64, dockerfile string) (string, error)`, which extracts as `Extract` does and returns the digest of the same stream; `Extract` unchanged in signature.

- [ ] **Step 1: Write the failing tests**

In `buildctx/digest_test.go`, with a helper `packTree(t, files map[string]string, links map[string]string) []byte` that writes a tree under `t.TempDir()` and runs `Pack`: `TestDigestIsStableAcrossMtimesAndWriters`: the same tree packed twice after `os.Chtimes` on a file gives equal digests, and a tar written by hand with `tar.Writer` for the same entries with `Uid: 1000`, `Uname: "x"`, a `dir/` name with a trailing slash and a `ModTime` of now gives the same digest as `Pack`'s. `TestDigestChanges`: a table where each of a changed file content, a chmod from 0644 to 0755, a renamed file, a symlink pointing elsewhere and a different `dockerfile` argument gives a different digest from the base. `TestDigestFormat`: the digest matches `^sha256:[0-9a-f]{64}$`, and an empty tar with dockerfile `Dockerfile.hvm` digests to the SHA-256 of `dockerfile\x00Dockerfile.hvm\n` computed in the test. `TestExtractDigestMatchesDigest`: `ExtractDigest` into a temp dir returns `Digest`'s value for the same bytes and leaves the same files `Extract` would. `TestDigestRejectsNonTar`: `Digest(strings.NewReader("not a tar"), "D")` fails with an error containing `buildctx:`.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./buildctx -run 'TestDigest|TestExtractDigest'`
Expected: FAIL to compile on `Digest` and `ExtractDigest`.

- [ ] **Step 3: Implement**

In `buildctx/extract.go`, `func walk(r io.Reader, visit func(h *tar.Header, name string, body io.Reader) error) error` holding the loop of `Extract`: the `XGlobalHeader` skip, the cleaned `name`, the escape check, the `buildctx: entry %q:` wrapping; `Extract` becomes its visitor. In `buildctx/digest.go`, `Digest` runs `walk` with a visitor writing the Global Constraints' bytes into a `sha256` hash, the body copied through for `f`; `ExtractDigest` runs `walk` once with a visitor that feeds the hash and extracts, the regular file's body read through an `io.TeeReader` into the hash so the limit reader of `Extract` still applies. A symlink's mode is written as the header gives it; `Pack` writes the link's own permission bits.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./buildctx`
Expected: PASS, the existing `Extract` tests included.

- [ ] **Step 5: Commit**

```bash
git add buildctx
git commit -m "feat(buildctx): Digest and ExtractDigest over the entries of a packed context"
```

### Task 2: API types and store migration 8 (`api`, `store`)

**Files:**
- Modify: `api/api.go` (`ContextDigest` on `Workspace` and `Snapshot`, `CreateEvent.Unchanged`, `PlanRequest`, `Plan`, `PlanStep`)
- Modify: `store/schema.go`, `store/store.go` (`Workspace.ContextDigest`, `SpecUpdate.ContextDigest`, `Create`, `UpdateSpec`, the column list and scanner), `store/snapshot.go` (`Snapshot.ContextDigest`, `snapshotColumns`, `CreateSnapshot`, `scanSnapshot`)
- Test: `store/store_test.go`

**Interfaces:**
- Produces: `api.Workspace.ContextDigest string` tagged `json:"context_digest"`; `api.Snapshot.ContextDigest string` tagged `json:"context_digest,omitempty"`; `api.CreateEvent.Unchanged bool` tagged `json:"unchanged,omitempty"`; `api.PlanRequest{Spec CreateSpec; ContextDigest string; DropData, NoStart bool}` with tags `spec`, `context_digest`, `drop_data`, `no_start`; `api.PlanStep{Op, Reason string}` with tags `op`, `reason,omitempty`; `api.Plan{Steps []PlanStep; DropsData string}` with tags `steps`, `drops_data,omitempty`; `store.Workspace.ContextDigest`, `store.Snapshot.ContextDigest`, `store.SpecUpdate.ContextDigest`, all written by `Create`, `UpdateSpec` and `CreateSnapshot` and read back.

- [ ] **Step 1: Write the failing tests**

`TestMigrationAddsContextDigest`, shaped like `TestMigrationAddsHooksAndTargets`: a database at schema 7 with one workspace and one snapshot row opens, the version is 8, both rows read back with an empty `ContextDigest`. `TestContextDigestRoundTrip`: `Create` with `ContextDigest: "sha256:aa"` reads back; `UpdateSpec` with `ContextDigest: "sha256:bb"` reads back and `UpdateSpec` with an empty one clears it; `CreateSnapshot` with `ContextDigest: "sha256:cc"` reads back through `GetSnapshot`.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./store -run 'TestMigrationAddsContextDigest|TestContextDigestRoundTrip'`
Expected: FAIL to compile on `ContextDigest`.

- [ ] **Step 3: Implement**

Migration 8 appended to `migrations` as the two `ALTER TABLE ... ADD COLUMN context_digest TEXT NOT NULL DEFAULT ''` statements; the fields, columns and scanners; the API types in `api/api.go` beside `CreateSpec` and `CreateEvent`, with a doc comment on `Plan` naming the six ops and the step order.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go build ./... && go test -race ./store ./api`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add api store
git commit -m "feat(api,store): context digest on workspaces and snapshots, plan types, migration 8"
```

### Task 3: the client's plan, drop and unchanged calls (`client`, callers)

**Files:**
- Modify: `client/client.go` (`Plan`, `Rebuild` with `dropData`, `SetSecrets` returning unchanged, `readEvents`)
- Modify: `cmd/hvm/commands.go`, `cmd/hvm/secrets.go` (callers compile: `rebuild` passes `false`, `secretsCmd` discards the flag until Task 6)
- Test: `client/client_test.go`

**Interfaces:**
- Consumes: Task 2's types.
- Produces: `func (c *Client) Plan(ctx context.Context, name string, req api.PlanRequest) (api.Plan, error)` posting JSON to `/v1/workspaces/{name}/plan`; `func (c *Client) Rebuild(ctx context.Context, name string, cs api.CreateSpec, buildCtx io.Reader, log io.Writer, dropData bool) (api.Workspace, error)` adding the query `drop_data=true` when set and no query otherwise; `func (c *Client) SetSecrets(ctx context.Context, name string, list []api.Secret, log io.Writer) (api.Workspace, bool, error)` whose bool is the final event's `Unchanged`; `readEvents` returns `(api.Workspace, bool, error)`.

- [ ] **Step 1: Write the failing tests**

In `client/client_test.go`, following the existing stub-handler tests: `TestPlanPostsRequest`: the handler asserts method, path `/v1/workspaces/demo/plan`, a body decoding to the request sent, and answers `{"steps":[{"op":"start"}],"drops_data":"/home"}`, which `Plan` returns. `TestRebuildSendsDropData`: with `dropData` true the handler sees `drop_data=true` in the query, with false no `drop_data` key. `TestSetSecretsReturnsUnchanged`: a stream ending in `{"workspace":{...},"unchanged":true}` returns true, one without returns false.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./client -run 'TestPlanPostsRequest|TestRebuildSendsDropData|TestSetSecretsReturnsUnchanged'`
Expected: FAIL to compile.

- [ ] **Step 3: Implement**

`Plan` through `c.post` with `workspacePath(name, "plan")`; `Rebuild` builds `url.Values{"drop_data": {"true"}}` when set and passes it to `c.do`, which `build` must now accept as a parameter; `readEvents` returns `ev.Unchanged` with the workspace; `Create`, `Start` drop the flag, `SetSecrets` returns it. Update the two callers in `cmd/hvm` so the module builds.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go build ./... && go test -race ./client ./cmd/hvm`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add client cmd/hvm
git commit -m "feat(client): Plan, rebuild drop_data, SetSecrets reports unchanged"
```

### Task 4: hvmd stores and carries the digest (`manager`)

**Files:**
- Modify: `manager/create.go` (`buildResult.ContextDigest`, `build` through `ExtractDigest`, the row's digest), `manager/rebuild.go` (`u.ContextDigest`, `specUpdateOf`, `planUpdate` keeping the row's digest), `manager/snapshot.go` (`CreateSnapshot` and `snapshotToAPI`), `manager/clone.go`, `manager/restore.go`, `manager/manager.go` (`toAPI`)
- Test: `manager/create_test.go`, `manager/rebuild_test.go`, `manager/snapshot_test.go`

**Interfaces:**
- Consumes: Task 1's `ExtractDigest`, Task 2's fields.
- Produces: every row built by `Create` or `Rebuild` carries the digest of the uploaded context with the spec's Dockerfile name; `Resize` keeps it; `TakeSnapshot`, `Clone` and `Restore` copy it; `api.Workspace.ContextDigest` and `api.Snapshot.ContextDigest` are filled.

- [ ] **Step 1: Write the failing tests**

`TestCreateStoresContextDigest`: after `f.create`, the row's digest equals `buildctx.Digest` of the same tar bytes the fixture uploads with `Dockerfile.hvm`, and `hvm inspect`'s `api.Workspace` shows it. `TestRebuildReplacesContextDigest`: a rebuild with a context holding one more file changes the digest; `TestRebuildFailedBuildKeepsContextDigest` extends `TestRebuildFailedBuildLeavesEverything` with the digest unchanged. `TestResizeKeepsContextDigest`: a resize of memory leaves it. `TestSnapshotCloneRestoreCarryContextDigest`: a snapshot of the workspace carries its digest in `api.Snapshot`, a clone from it has the same digest, and a restore into a workspace whose digest differs sets the snapshot's.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./manager -run 'ContextDigest'`
Expected: FAIL on empty digests.

- [ ] **Step 3: Implement**

`build` calls `buildctx.ExtractDigest(buildCtx, ctxDir, m.cfg.MaxContext, dockerfile)` and sets `res.ContextDigest`; `Create` sets `w.ContextDigest` before `m.st.Create`; `Rebuild` sets `u.ContextDigest = res.ContextDigest` before `UpdateSpec`; `planUpdate` starts `u` with `ContextDigest: w.ContextDigest` and `specUpdateOf` copies it, so `Resize`, `writeBack` and `reserve` keep it; `TakeSnapshot` copies `w.ContextDigest`, `Clone` copies `sn.ContextDigest` into the inserted row, `Restore` puts it in `u`; `toAPI` and `snapshotToAPI` copy it.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./manager`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add manager
git commit -m "feat(manager): store the build-context digest at create and rebuild, carry it through snapshots"
```

### Task 5: `Rebuild` with `dropData` and the new refusal (`manager`, `daemon`)

**Files:**
- Modify: `manager/rebuild.go` (`Rebuild` signature, `planUpdate` with `dropData`, the removal after the write-back), `manager/resize.go` (its `planUpdate` call passes `false`)
- Modify: `daemon/server.go` (`rebuild` reads `drop_data`)
- Test: `manager/rebuild_test.go`, `daemon/server_test.go`

**Interfaces:**
- Produces: `func (m *Manager) Rebuild(ctx context.Context, ownerUID int, name string, cs api.CreateSpec, buildCtx io.Reader, log io.Writer, dropData bool) (api.Workspace, error)`; `func planUpdate(w store.Workspace, sp spec.Workspace, dropData bool) (u store.SpecUpdate, seed, drop bool, err error)`, `drop` set when the spec has no `data`, the row has one and `dropData` is true, `u.DataMount` empty and `u.DataGiB` zero then; the rebuild route accepts `?drop_data=true`.

- [ ] **Step 1: Write the failing tests**

`TestRebuildRefusesDroppedDataWithoutFlag`: a workspace with `data` at `/home` rebuilt from a spec without `data` fails `ErrInvalid` with exactly the Global Constraints' refusal, `/home` in it, and the disk, row and image are untouched. `TestRebuildDropDataRemovesDiskAfterSwap`: with `dropData` the rebuild succeeds, `data.ext4` is gone, the row has no mount and zero `DataGiB`, `create_pending` is set, and the fixture's build log shows no seed; `hvm ls` would show the root size alone, asserted through `api.Workspace`. `TestRebuildDropDataFailedBuildKeepsDisk`: a failing build with `dropData` leaves `data.ext4`, the mount and the size. `TestRebuildDropDataIgnoredWhenDeclared`: `dropData` with a spec that keeps `data` behaves as a plain rebuild, the disk kept. In `daemon/server_test.go`, `TestRebuildDropDataQuery`: a request with `?drop_data=true` reaches the manager with the flag, one with `?drop_data=x` is 400 as `boolQuery` answers.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./manager -run 'TestRebuildRefusesDroppedDataWithoutFlag|TestRebuildDropData' && go test ./daemon -run TestRebuildDropDataQuery`
Expected: FAIL to compile on the signature, then on the message.

- [ ] **Step 3: Implement**

`planUpdate` with the fourth result; the refusal message built with `w.DataMount`; `Rebuild` passes `dropData`, skips the data grow and the `seed` paths when `drop` is set, and after the `UpdateSpec` and `SetCreatePending` block removes `filepath.Join(dir, "data.ext4")`, a failure logged with `slog.Warn("rebuild: remove data disk", "workspace", w.ID, "err", err)` and the rebuild going on. The daemon's `rebuild` reads `boolQuery(r.URL.Query(), "drop_data")` before `s.build`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./manager ./daemon`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add manager daemon
git commit -m "feat(manager,daemon): rebuild drops the data disk on request; the refusal names the way forward"
```

### Task 6: `SetSecrets` reports unchanged (`manager`, `daemon`, `cmd/hvm`)

**Files:**
- Modify: `manager/secrets.go` (the comparison, the signature), `daemon/server.go` (`finishStream` with `unchanged`, `setSecrets`), `cmd/hvm/secrets.go` (the `unchanged` line)
- Test: `manager/secrets_test.go`, `daemon/server_test.go`, `cmd/hvm/secrets_test.go`

**Interfaces:**
- Consumes: Task 3's `client.SetSecrets`.
- Produces: `func (m *Manager) SetSecrets(ctx context.Context, ownerUID int, name string, list []api.Secret, log io.Writer) (api.Workspace, bool, error)`, the bool true when the sorted incoming rows equal the stored rows in name, value bytes, export, path, owner and mode, in which case nothing is stored, delivered or run; `func secretsEqual(a, b []store.Secret) bool` over sorted slices; `finishStream(w, r, lw, ws, unchanged, err)`; the secrets stream's final event carries `unchanged`; `hvm secrets` prints `secrets of demo unchanged` and no `delivered` line then.

- [ ] **Step 1: Write the failing tests**

`TestSetSecretsUnchangedDoesNothing`: a running workspace with `on_secrets: [echo ran]` and secrets `A=1`, `B=2`; `SetSecrets` with `B`, `A` in that order returns unchanged true, the log holds no `echo ran` marker, the guest fake saw no second `Setup`, and the rows' `UpdatedAt`, or the store's rows compared whole, are the same. `TestSetSecretsModeChangeStores`: the same values with `Mode: "0400"` on one returns unchanged false and the row shows the mode. `TestSetSecretsValueChangeStores`: one changed value is stored and delivered. In `daemon`, `TestSecretsStreamMarksUnchanged`: the final event has `"unchanged":true`. In `cmd/hvm`, `TestSecretsPrintsUnchanged`: a stub ending the stream with `unchanged` makes `hvm secrets` print `secrets of demo unchanged` and nothing else, exit 0.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./manager -run 'TestSetSecretsUnchanged|TestSetSecretsModeChange|TestSetSecretsValueChange' && go test ./daemon -run TestSecretsStreamMarksUnchanged && go test ./cmd/hvm -run TestSecretsPrintsUnchanged`
Expected: FAIL to compile on the signature, then on the output.

- [ ] **Step 3: Implement**

In `SetSecrets`, after the lock and `Get`, read `m.st.Secrets`, sort by name, and return early with `m.toAPI(ctx, w), true, nil` when `secretsEqual`. The daemon passes the flag into `finishStream`, which sets `ev.Unchanged`; the other `finishStream` callers pass `false`. `secretsCmd` prints the `unchanged` line in place of `updated` and skips `delivered`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./manager ./daemon ./cmd/hvm`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add manager daemon cmd/hvm
git commit -m "feat(secrets): unchanged secrets store, deliver and run nothing; hvm secrets says so"
```

### Task 7: `Manager.Plan` and the plan route (`manager`, `daemon`)

**Files:**
- Create: `manager/plan.go`
- Modify: `daemon/server.go` (the route and `plan` handler)
- Test: `manager/plan_test.go`, `daemon/server_test.go`

**Interfaces:**
- Consumes: Task 5's `planUpdate`, Task 2's types.
- Produces: `func (m *Manager) Plan(ctx context.Context, ownerUID int, name string, req api.PlanRequest) (api.Plan, error)`, read-only under the lock; the route `POST /v1/workspaces/{name}/plan`, whose handler clears every `Value` in `req.Spec.Secrets` before the call.

- [ ] **Step 1: Write the failing tests**

`TestPlan` as a table over a fixture with a workspace `demo` built with `data` at `/home` and digest D, each case a row's state and flags, a spec, and the expected `[]api.PlanStep` and `DropsData`:
- unknown name: `create: no such workspace`, `start`;
- stopped, same spec, same digest: `start` only; with `NoStart`: no steps;
- running, same spec and digest, no secrets declared: no steps; running with two secrets declared: `secrets: 2 declared` alone;
- stopped with `create_pending`: `start` only; running with `create_pending`: `stop: on_create pending`, `start`;
- running, digest E: `stop: workspace is running`, `rebuild: build context changed`, `start`; suspended likewise with `stop: workspace is suspended`;
- stopped, row digest empty: `rebuild: image unknown`, `start`;
- stopped, spec adds `data` to a workspace without one: `rebuild: hvm.yaml adds a data disk`, `start`;
- stopped, spec without `data`, `DropData` false: `rebuild: data disk dropped; /home will be lost`, `start`, `DropsData` `/home`; with `DropData` true the same plan;
- stopped, memory 4096 and `disk_gib` 20: `resize: memory_mib 2048 to 4096, disk_gib 10 to 20`, `start`; a DNS and hooks change: `resize: dns, hooks`; a changed digest and memory: the rebuild line only, no resize;
- stopped, `data.size_gib` 5: error `data disk is 10 GiB; 5 GiB would shrink it`;
- state `starting`: `ErrState` with `workspace is starting`;
- stopped with `data.ext4` removed: `rebuild: data disk is missing`, `start`.
In `daemon`, `TestPlanRoute`: a request with a secret value answers 200 with the plan and the manager saw an empty value; a malformed body is 400; an owner query from a non-root uid is refused as elsewhere.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./manager -run TestPlan && go test ./daemon -run TestPlanRoute`
Expected: FAIL to compile on `Plan`.

- [ ] **Step 3: Implement `Plan` in `manager/plan.go`**

Lock, `Get`; `store.ErrNotFound` gives the create plan; a state other than stopped, running or suspended is `stateError`; `specFromCreate`, then `planUpdate(w, sp, req.DropData)` for the diff and the refusals, the row's `data.ext4` stat for the missing case; the rebuild reason by the first condition that holds in the spec's order; the resize fields compared as `Resize` compares them, `hooksEqual` and `slices.Equal` for DNS; the stop and start rules of the spec; `DropsData` set to `w.DataMount` when the drop reason is chosen. The daemon's `plan` handler mirrors `resize` with `readRequest` into `api.PlanRequest`, clears the values and answers `writeJSON(w, http.StatusOK, plan)`; the route is registered beside `resize`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./manager ./daemon`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add manager daemon
git commit -m "feat(manager,daemon): Plan computes the steps hvm apply runs; POST /v1/workspaces/{name}/plan"
```

### Task 8: `hvm apply` and `rebuild --drop-data` (`cmd/hvm`)

**Files:**
- Create: `cmd/hvm/apply.go`
- Modify: `cmd/hvm/commands.go` (`rebuild` with `--drop-data`; `buildFromSpec` split so apply can pack and call), `cmd/hvm/main.go` (the `apply` entry, usage lines for `apply` and `rebuild`)
- Test: `cmd/hvm/apply_test.go`, `cmd/hvm/secrets_test.go` (`rebuild --drop-data`)

**Interfaces:**
- Consumes: Task 3's client calls.
- Produces: the `apply` command; `func printPlan(w io.Writer, name string, p api.Plan)`; `func packAndCall(ctx context.Context, cs api.CreateSpec, ctxDir, path, secretsPath string, stdout io.Writer, call func(ctx context.Context, cs api.CreateSpec, buildCtx io.Reader, log io.Writer) (api.Workspace, error)) (api.Workspace, error)`, the packing half of today's `buildFromSpec`, which `create`, `rebuild` and apply's create and rebuild steps use; `func contextDigest(ctxDir, dockerfile string, exclude ...string) (string, error)`, packing through a pipe into `buildctx.Digest`.

- [ ] **Step 1: Write the failing tests**

In `cmd/hvm/apply_test.go`, a stub handler `applyStub` recording the sequence of `METHOD PATH` it served and answering the plan it is given, a workspace for stop, resize and the streams, and the streams' final events; each case runs `hvm apply -f` on a temp `hvm.yaml` with a `Dockerfile.hvm` beside it:
- `TestApplyDryRunPrintsPlan`: plan `stop`, `rebuild`, `secrets`, `start` prints exactly `plan for demo:\n  stop: workspace is running\n  rebuild: build context changed\n  secrets: 2 declared\n  start\n`, exit 0, and the stub served only the plan;
- `TestApplyDryRunNoChanges`: plan `start` only prints `no changes for demo\n  start\n`; an empty plan prints `no changes for demo\n`;
- `TestApplyRunsStepsInOrder`: plan `stop`, `resize`, `secrets`, `start` serves `POST .../plan`, `POST .../stop`, `POST .../resize`, `PUT .../secrets`, `POST .../start` in that order, stdout holds `apply: stop`, `apply: resize`, `resized demo (ID)`, `apply: secrets`, `secrets of demo updated`, `apply: start`, the stream's lines, `started demo` and ends with `applied demo`, exit 0;
- `TestApplyCreateStep`: plan `create`, `start` posts the multipart create with the secrets' values and the context, then start;
- `TestApplyRebuildSendsDigestAndDropData`: the plan request carries `context_digest` equal to `buildctx.Digest` of the packed temp context and secrets without values; with `--drop-data` and a drop plan the rebuild request carries `drop_data=true`;
- `TestApplyRefusesDropWithoutFlag`: a plan with `drops_data` `/home` prints the plan then `hvm: data disk would be dropped; run with --drop-data to lose /home`, exit 1, the stub served the plan only; with `--dry-run` and no flag exit 0; with `--drop-data --dry-run` the stub served the plan only;
- `TestApplyStopsAtFailedStep`: a resize answering 400 `data disk is 10 GiB; 5 GiB would shrink it` prints `hvm: data disk is 10 GiB; 5 GiB would shrink it` then `hvm: apply stopped at resize; run hvm apply again to continue`, exit 1, no start served; a start stream ending in a hook error exits 1 with `apply stopped at start`; a start whose connection is cut mid-stream exits 125 with the line; a context cancelled during start exits 130 with nothing on stderr;
- `TestApplyNoStart`: the plan request carries `no_start`, and a plan without `start` ends with `applied demo`;
- `TestApplySecretsUnchanged`: the secrets step prints `secrets of demo unchanged`;
- `TestApplyUsage`: `--dry-run x` is usage, exit 2.
In `secrets_test.go`, `TestRebuildDropDataFlag`: `hvm rebuild --drop-data -f` sends `drop_data=true`.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./cmd/hvm -run 'TestApply|TestRebuildDropDataFlag'`
Expected: FAIL with `unknown command` or usage.

- [ ] **Step 3: Implement**

`apply` in `cmd/hvm/apply.go`: `parseSpecFlags` on a flag set with `dry-run`, `drop-data`, `no-start`; `spec.Load`, `buildSpec`, `resolveSecrets`; `contextDigest`; the plan request with a copy of the secrets whose `Value` is nil; `printPlan`; the drop refusal as a plain error; then the steps in a loop, `fmt.Fprintf(stdout, "apply: %s\n", op)` before each, the client call of the command, the command's completion line after. A step error: if `ctx.Err() != nil` return `&exitError{Code: 130}`; else `fmt.Fprintf(stderr, "hvm: %v\n", err)` and return `&exitError{Code: code, Err: fmt.Errorf("apply stopped at %s; run hvm apply again to continue", op)}` with `code` 125 when `err` is an `*exitError` of 125 and 1 otherwise. `rebuild` gains the `drop-data` bool passed to `client.Rebuild`. Usage: `apply [-f hvm.yaml] [--secrets FILE] [--dry-run] [--drop-data] [--no-start]  plan and apply the YAML: create, stop, rebuild, resize, secrets and start as needed; --dry-run prints the plan only` and `--drop-data` added to the rebuild line as `lose the data disk when the YAML no longer declares it`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./cmd/hvm`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/hvm
git commit -m "feat(cli): hvm apply plans and runs the YAML's changes; rebuild --drop-data"
```

### Task 9: documentation, skill, roadmap and spec amendments

**Files:**
- Modify: `README.md`, `docs/SMOKE-CHECKS.md` (append 60 to 68), `docs/ROADMAP.md`, `docs/INSTALL.md` only if it lists commands, `skills/hvm/SKILL.md`, `skills/hvm/reference.md`, `docs/superpowers/specs/2026-10-14-phase4b1-durable-disks-design.md`
- Test: `go test ./scripts` still passes; no code.

- [ ] **Step 1: README**

The Commands block gains `hvm apply -f hvm.yaml` first, with the comment `plan and run what the YAML needs: create, stop, rebuild, resize, secrets, start; --dry-run prints the plan`, and `hvm rebuild --drop-data -f hvm.yaml`. A section `## Apply` after Quick start, or after Commands, with the plan's shape from the spec, the flags, the rule that apply ends running unless `--no-start`, the rerun-to-continue behaviour, and the three limitations: the lock gap between steps, the double pack, and apply not noticing an hvmd upgrade, which still takes `hvm rebuild`. The rebuild paragraph in Data disk: removing `data` takes `hvm rebuild --drop-data`, the disk's contents are lost, an earlier `hvm snapshot take` and `hvm restore` are the way back; the sentence `removing it, or shrinking a disk, is refused` reworded. The inspect fields list gains `context_digest`. The Secrets section: `hvm secrets` with unchanged values prints `secrets of demo unchanged` and runs no hook.

- [ ] **Step 2: Smoke checks**

Append, in this order and numbered 60 to 68, each in the style of 51 to 59, on `examples/ubuntu` copied to a temp directory as `demo`: 60 `hvm apply -f hvm.yaml` on no workspace prints `plan for demo:`, `  create: no such workspace`, `  start`, the build, the hooks and `applied demo`, `hvm ls` shows `running`; 61 a second `hvm apply --dry-run` prints `no changes for demo` alone, exit 0; 62 `memory_mib: 3072` then `hvm apply` prints a stop, a `resize: memory_mib 2048 to 3072` line and a start, and `hvm inspect demo` shows 3072; 63 a comment appended to `Dockerfile.hvm` then `hvm apply --dry-run` plans `rebuild: build context changed`, while `touch Dockerfile.hvm hello.service` alone plans `no changes`; 64 `hvm apply` after the edit rebuilds and ends `applied demo` with `on_create` output shown again; 65 `data` removed from the YAML: `hvm apply` prints the plan with `rebuild: data disk dropped; /home will be lost` and `hvm: data disk would be dropped; run with --drop-data to lose /home`, exit 1, `hvm ls` unchanged; 66 `hvm apply --drop-data` rebuilds, `hvm ls` shows the root size alone, and `hvm exec demo -- mountpoint /home` exits 1; 67 `data` put back and `hvm stop demo && hvm rebuild -f hvm.yaml` seeds a disk again, then `data` removed and `hvm stop demo && hvm rebuild -f hvm.yaml` prints the new refusal, and `hvm rebuild --drop-data -f hvm.yaml` drops it; 68 `hvm start demo && hvm secrets -f hvm.yaml` twice prints `secrets of demo updated` then `secrets of demo unchanged`, the second without `delivered` and without hook output.

- [ ] **Step 3: Skill, roadmap, spec amendments**

`skills/hvm/SKILL.md`: workflow step 2 becomes `hvm apply -f hvm.yaml`, creating and starting, with the plan's first lines quoted and `--dry-run`; `create` and `start` stay in the quick reference; a row `Changed hvm.yaml, any key | hvm apply -f hvm.yaml, or --dry-run to see the plan; a dropped data needs --drop-data`; the `Dockerfile changed` and `More memory or disk` rows name apply first; a Common mistake: running `hvm rm` to drop `data`, use `--drop-data`. `skills/hvm/reference.md`: rows for `data disk would be dropped; run with --drop-data to lose /home`, `apply stopped at STEP; run hvm apply again to continue`, and the new refusal. `docs/ROADMAP.md`: the status row for 7b `Done`, 7c the next, and a `### 7b` section after 7a's in the style of the others naming the smoke checks. The 4b-1 spec: `Amended in 7b:` after `neither drops a data disk` and after the `remove the workspace instead` message, each one sentence.

- [ ] **Step 4: Verify and commit**

Run: `go test ./scripts && grep -c $'\u2014' README.md docs/SMOKE-CHECKS.md docs/ROADMAP.md skills/hvm/SKILL.md skills/hvm/reference.md` printing `0` for each.

```bash
git add README.md docs skills
git commit -m "docs: hvm apply, rebuild --drop-data, unchanged secrets; smoke checks 60 to 68; roadmap 7b"
```

### Task 10: whole-branch verification and the host checks

**Files:** none new.

- [ ] **Step 1: The CI gate**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./...`
Expected: all PASS.

- [ ] **Step 2: Install on the host and run the new smoke checks**

Run `sudo scripts/install.sh`, then checks 60 to 68 of `docs/SMOKE-CHECKS.md` in order, plus 2, 20, 23 and 51 to confirm create, the data disk, secrets and hooks still hold. Record each check's outcome in the task report; a failing check is fixed on the branch with its unit test before the merge, and the fix commit names the check.

- [ ] **Step 3: Finish the branch**

Fast-forward merge `phase7b-apply` into `main`; no tag until Dmitry asks for a release.
