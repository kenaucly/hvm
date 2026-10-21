# Phase 7a: hooks and runtime extras Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Lifecycle hooks in `hvm.yaml` run by hvmd through the agent's exec path with their output streamed by `hvm start` and `hvm secrets`; the guest clock stepped forward on resume; `optional`, `path`, `owner` and `mode` on secrets; `hvm secrets --check`; protocol 8.

**Architecture:** Ten tasks, each green on its own, bottom up: the `spec` keys, then resolution and `--check`, the API types and the client's streamed start and secrets, store migration 7, then protocol 8 with the agent's path copies, clock step and hook variable in one commit, the in-process exec client in `guest`, the hook runner in `manager` with the two streaming routes, the CLI, the docs, and the host checks. Hooks need no new agent request: a hook is an `ExecRequest` with its `Hook` field set.

**Tech Stack:** Go 1.24, no new dependency; testify; `run.Fake`, `seqRunner`, `fcapitest`, `guesttest`, the agent seams, `stubServer` in `cmd/hvm`.

**Spec:** `docs/superpowers/specs/2026-10-21-phase7a-hooks-and-runtime-extras-design.md`. Details decided here and not in the spec: the hooks type is `api.Hooks` with both JSON and YAML tags, used by `spec`, `store` and `manager` alike, so there is one type and no conversion; an unknown hook key is refused by the YAML decoder's own message, `line N: field on_stop not found in type api.Hooks`, as every other mapping of `hvm.yaml` is; `guest.Exec` closes the agent's stdin at once with a `StdinEOF` frame, so it never sends `Stdin` and ignores `Credit`; the agent's `Exit` frame carries a code only, so a hook's status always reads `exit status N`; a `*manager.HookError` wraps the new sentinel `manager.ErrHook`, which the daemon maps to 502 beside `ErrGuest`; the `Freezer` interface's `Thaw` takes the host time as a second argument.

## Global Constraints

- `wire.Protocol` becomes 8. Older agents are refused with the existing texts carrying the announced number: `agent: protocol 7 not supported; run hvm rebuild`, `guest unreachable: protocol 7 not supported; run hvm rebuild`, `freeze: protocol 7 not supported; run hvm rebuild`.
- Hook limits: a command is 1 to 4096 bytes, a hook holds at most 64 commands. Secret `mode` is three or four octal digits from `0400` to `0777`, default `0600`; `path` is `/...` or `~/...`, clean, not `/`, not under `/run/hvm`, `/proc`, `/sys` or `/dev`; `owner` and `mode` need `path`.
- Exact texts, CLI side, each prefixed by the file's path when it comes from `spec.Load`: `hooks.on_create[1]: command is empty`, `hooks.on_create[0]: command is longer than 4096 bytes`, `hooks.on_start: 65 commands is over the limit of 64`, `secrets[0].path: "etc/key" is not absolute; use /... or ~/...`, `secrets[0].path: /run/hvm/secrets/x is inside /run/hvm`, `secrets[0].path: must be a clean path, got "/a/../b"`, `secrets[0].path: must not be /`, `secrets[0].owner: needs path`, `secrets[0].mode: needs path`, `secrets[0].mode: "0200" is not three or four octal digits from 0400 to 0777`, `secret CLAUDE_CODE_OAUTH_TOKEN: not set, skipped` (stderr, the command continues).
- Exact texts, hvmd side: `on_create 2/2 failed: exit status 1; workspace is running`, `on_secrets 1/1 failed: exit status 1; secrets delivered`, `on_create 2/2 interrupted`, `on_start 1/1: guest unreachable: <message>`; the marker line `hvm: on_create 1/2: git clone ...`; agent refusals `secret git_ssh_key: owner alice: unknown user`, `secret git_ssh_key: path /run/hvm/secrets/x is inside /run/hvm`, `hook "on_stop": unknown name`.
- Messages lower-case, no parentheses, no em-dashes anywhere in code, docs or comments; doc comments and README prose wrap at about 80 columns.
- All tests pass without root, KVM or Docker and with `-race`; `go build ./... && go vet ./... && test -z "$(gofmt -l .)"` passes at every commit.
- Branch `phase7a-hooks` off `main` in the main checkout, never a worktree. Every commit message ends with `Co-Authored-By: Claude Fable 5.1 <noreply@anthropic.com>`.

## Review Focus

1. A `Setup` whose secret set drops a secret that had a `path` removes the old copy before writing the new ones, and a path that is now a directory or a symlink is left alone and logged, so a rotated key never lingers and the agent never deletes something it did not write. Test in Task 5.
2. A hook command that prints output without a trailing newline, or more than 64 KiB on one line, still reaches the client whole and the final event follows it, since `lineWriter` flushes a partial line in `finish`. Test in Task 7.
3. A `Start` whose client leaves during `on_create` closes the exec connection, which is what terminates the command in the guest, and the row keeps `create_pending`, so the next start reruns the hook rather than skipping it. Test in Task 7.
4. `hvm secrets --check` with a `command` source runs the command once and reports it, never prints its output as a value, and exits 0 when every missing secret is optional. Test in Task 2.
5. A guest clock already ahead of the host's `Now`, or within one second of it, is never touched, so a thaw cannot move time backward. Test in Task 5.

---

### Task 1: `hooks` and the secret keys in `hvm.yaml` (`api`, `spec`)

**Files:**
- Modify: `api/api.go` (a `Hooks` type beside `Network`)
- Modify: `spec/spec.go` (`Workspace.Hooks`, `Validate`, hook limits), `spec/secrets.go` (`Secret` fields, `UnmarshalYAML`, `validateSecrets`, `CheckSecretTarget`)
- Test: `spec/spec_test.go`, `spec/secrets_test.go`

**Interfaces:**
- Produces: `api.Hooks{OnCreate, OnStart, OnSecrets []string}` with tags `json:"on_create,omitempty" yaml:"on_create"` and so on, and `func (h Hooks) IsZero() bool` (every list empty); `spec.Workspace.Hooks api.Hooks` with tag `yaml:"hooks"`; `spec.MaxHookCommand = 4096`, `spec.MaxHookCommands = 64`; `spec.Secret` gains `Optional bool`, `Path, Owner, Mode string` with yaml tags `optional`, `path`, `owner`, `mode`; `spec.CheckSecretTarget(i int, path, owner, mode string) error`, the first violation of the path, owner and mode rules of the Global Constraints for `secrets[i]`, nil when all three are empty; `spec.DefaultSecretMode = "0600"`.

- [ ] **Step 1: Write the failing tests**

In `spec/spec_test.go`, `TestLoadHooks`: a file with the three hook keys loads into `api.Hooks{OnCreate: []string{"git clone x ~/app", "cd ~/app && make"}, OnStart: []string{"true"}, OnSecrets: nil}`; a file without `hooks` loads with `Hooks.IsZero()`. `TestLoadHooksRejectsUnknownKey`: `hooks: {on_stop: [x]}` fails with `field on_stop not found in type api.Hooks`. `TestValidateHooks`: table over `Workspace{Name: "demo", Hooks: ...}` after `ApplyDefaults` asserting `ErrorContains` for the three hook texts of the Global Constraints, built with `strings.Repeat("x", 4097)` and `make([]string, 65)` filled with `"true"`; and a hook of exactly 4096 bytes and exactly 64 commands validating.

In `spec/secrets_test.go`, `TestLoadSecretsListTarget`: an entry `{name: k, file: ~/.k, optional: true, path: ~/.ssh/id_ed25519, owner: dev, mode: "0400"}` loads with the four fields set. `TestValidateSecretsTarget`: table asserting each of the six secret texts of the Global Constraints, `~` alone and `~/..` among the inputs, plus `/proc/x`, `/sys/x`, `/dev/x`, `/run/hvm` itself and `/run/hvm/x` refused, and `path: /etc/k` with `mode: "600"`, `mode: "0777"`, `mode: "0400"` and no mode accepted. `TestCheckSecretTarget`: the same rules through the exported function with `i = 2` in the prefix.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./spec -run 'TestLoadHooks|TestValidateHooks|TestLoadSecretsListTarget|TestValidateSecretsTarget|TestCheckSecretTarget'`
Expected: FAIL to compile on `Hooks` and the new fields.

- [ ] **Step 3: Implement**

`api.Hooks` and `IsZero` in `api/api.go`. In `spec/spec.go`, the `Hooks` field, the two constants and a `validateHooks(h api.Hooks) []error` called from `Validate`, iterating `on_create`, `on_start`, `on_secrets` in that order. In `spec/secrets.go`, the four fields in `Secret` and in `UnmarshalYAML`'s raw struct and `knownKeys` list; `CheckSecretTarget` with the mode rule as a regexp `^0?[4-7][0-7]{2}$`; `validateSecrets` calls it after `checkOne`. A path under `~/` is checked for cleanliness on the part after `~`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./spec`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add api/api.go spec/
git commit -m "feat(spec): hooks mapping and optional, path, owner, mode on secrets"
```

---

### Task 2: optional secrets, the target fields and `hvm secrets --check` (`secrets`, `cmd/hvm`)

**Files:**
- Modify: `api/api.go` (`Secret`, `SecretInfo`: `Path, Owner, Mode string` with `json:"path,omitempty"` and so on), `secrets/secrets.go`, `cmd/hvm/secrets.go`, `cmd/hvm/commands.go` (`resolveSecrets` callers print the skipped lines), `cmd/hvm/main.go` (`usage` gains `--check`)
- Test: `secrets/secrets_test.go`, `cmd/hvm/secrets_test.go`

**Interfaces:**
- Consumes: `spec.Secret.Optional`, `Path`, `Owner`, `Mode`; `spec.CheckSecretTarget`.
- Produces: `secrets.Resolve(dir string, decls []spec.Secret, overrides map[string]spec.Source, env func(string) string, run Runner) (list []api.Secret, skipped []string, err error)`, `skipped` the names of optional secrets left out in declaration order; `secrets.Check` also calls `spec.CheckSecretTarget` per entry; `secrets.Status{Name, Source string; Optional bool; Err error}` and `secrets.Report(dir string, decls []spec.Secret, overrides map[string]spec.Source, env func(string) string, run Runner) ([]Status, error)`, one Status per declaration in order, `Source` as `env NAME`, `file /abs/path`, `command` or `value`, `Err` nil when the source resolves, the resolve error without the `secret NAME: ` prefix otherwise; its error is only `CheckOverrides`'s. `cmd/hvm`: `hvm secrets --check` prints the table `NAME  SOURCE  STATUS` through `text/tabwriter` with status `ok`, `missing: <err>` or `optional, missing: <err>` and returns `&exitError{Code: 1}` when a required one is missing; `resolveSecrets` prints `secret NAME: not set, skipped` per skipped name on stderr.

- [ ] **Step 1: Write the failing tests**

`secrets/secrets_test.go`: `TestResolveSkipsOptional`: two declarations, `A` optional with `env: UNSET` and `B` with `env: SET`; the list holds only `B` and `skipped` is `[]string{"A"}`; the same with `A` optional on a missing file, a failing command and a silent command. `TestResolveOptionalWithValueIsKept`: an optional secret whose variable is set is in the list. `TestResolveCarriesTarget`: `Path`, `Owner`, `Mode` reach the `api.Secret`. `TestCheckTarget`: `Check` refuses `[]api.Secret{{Name: "k", Mode: "0600"}}` with `secrets[0].mode: needs path`. `TestReport`: three declarations, one `env` set, one `file` missing and optional, one `command` that writes `v` to stdout and whose runner records one call; the statuses are `{"A", "env A", false, nil}`, `{"B", "file <abs>", true, <open error>}` and `{"C", "command", false, nil}`, and no Status holds the value.

`cmd/hvm/secrets_test.go`: `TestSecretsCheckTable`: with a `stubServer` whose mux handles nothing, `secrets --check -f` on a YAML declaring `A` with `env`, `B` optional with `file: missing` and `C` with `env` unset prints exactly

```
NAME  SOURCE        STATUS
A     env A         ok
B     file <abs>    optional, missing: open <abs>: no such file or directory
C     env C         missing: variable C is not set
```

with `<abs>` the resolved path, and `run` returns 1 with nothing on stderr; without `C` it returns 0. `TestSecretsCheckNeverCallsServer`: the mux's handler fails the test if reached. `TestSecretsSkipsOptional`: `secrets -f` with an optional unset secret prints `secret B: not set, skipped` on stderr, sends only `A` and exits 0.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./secrets ./cmd/hvm -run 'TestResolveSkipsOptional|TestResolveOptionalWithValueIsKept|TestResolveCarriesTarget|TestCheckTarget|TestReport|TestSecretsCheck|TestSecretsSkipsOptional'`
Expected: FAIL to compile on the new signature and fields.

- [ ] **Step 3: Implement**

`Resolve` keeps its loop, collecting `skipped` for an optional declaration whose `resolveOne` fails. `Report` resolves each declaration without stopping and renders the source with `Source.Kind()`. `Check` adds the target check. In `cmd/hvm/secrets.go`, a helper `secretsFlags(args []string, stderr io.Writer) (path, secretsPath string, check bool, err error)` builds the same flag set as `specFlags` plus `--check`, and `secretsCmd` uses it; with `check`, `secretsCmd` loads the spec and overrides as today, calls `Report`, prints the table and exits 1 on a required miss. Update the four existing `Resolve` callers and tests for the new return.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./secrets ./cmd/hvm`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add api/api.go secrets/ cmd/hvm/
git commit -m "feat(secrets): optional secrets, target fields and hvm secrets --check"
```

---

### Task 3: API types and the streamed start and secrets calls (`api`, `client`)

**Files:**
- Modify: `api/api.go` (`CreateSpec.Hooks`, `Workspace.Hooks`, `Workspace.CreatePending`, `CreateEvent` comment), `client/client.go` (`Start`, `SetSecrets`, a shared stream reader)
- Test: `client/client_test.go`

**Interfaces:**
- Produces: `api.CreateSpec.Hooks api.Hooks` tagged `json:"hooks,omitempty"`; `api.Workspace.Hooks api.Hooks` tagged `json:"hooks"` and `CreatePending bool` tagged `json:"create_pending"`; `client.Start(ctx context.Context, name string, log io.Writer) (api.Workspace, error)` and `client.SetSecrets(ctx context.Context, name string, list []api.Secret, log io.Writer) (api.Workspace, error)`, both reading an NDJSON stream of `api.CreateEvent` as `Create` does, each log line written to `log` with a newline, the error event returned as `*Error{Status: resp.StatusCode, Message}`; `readEvents(resp *http.Response, op string, log io.Writer) (api.Workspace, error)` extracted from `build` and used by all four.

- [ ] **Step 1: Write the failing tests**

`client/client_test.go`: `TestStartStreams`: a stub handler for `POST /v1/workspaces/demo/start` writes `{"log":"hvm: on_create 1/1: true"}`, `{"log":"done"}`, then `{"workspace":{"name":"demo","state":"running"}}`; `Start` returns the workspace and `log` holds `hvm: on_create 1/1: true\ndone\n`. `TestStartErrorLine`: a stream ending in `{"error":"on_create 1/1 failed: exit status 1; workspace is running"}` returns an `*Error` with that message and status 200. `TestStartRejectedBeforeBody`: a 409 JSON error response is an `*Error` with status 409. `TestSetSecretsStreams` and `TestSetSecretsErrorLine`: the same shapes on `PUT .../secrets`, the request body still `api.SecretsRequest`. Existing `TestSetSecretsPutsJSON` and `TestSetSecretsError` move their stubs to the streamed shape.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./client -run 'TestStart|TestSetSecrets'`
Expected: FAIL to compile on the new signatures.

- [ ] **Step 3: Implement**

Extract the scanner loop of `build` into `readEvents`; `Start` and `SetSecrets` call `c.do` as today and hand the response to it. Update `cmd/hvm` callers minimally so the module builds: `start` passes `io.Discard` for now, `secretsCmd` passes `io.Discard`; Task 8 wires stdout.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go build ./... && go test ./client ./cmd/hvm`
Expected: PASS; the CLI stubs of `TestStartPrintsNothing`, `TestSecretsCommandUpdates` and `TestSecretsCommandFlag` must answer `{"workspace":{...}}` lines now, so update them in this step.

- [ ] **Step 5: Commit**

```bash
git add api/api.go client/ cmd/hvm/
git commit -m "feat(api,client): hooks and create_pending on the workspace; start and secrets stream events"
```

---

### Task 4: store migration 7

**Files:**
- Modify: `store/schema.go`, `store/store.go`, `store/snapshot.go`
- Test: `store/store_test.go`, `store/snapshot_test.go`

**Interfaces:**
- Produces: migration 7 appends `hooks TEXT NOT NULL DEFAULT ''` and `create_pending INTEGER NOT NULL DEFAULT 0` to `workspaces` and `snapshots`, and `path TEXT NOT NULL DEFAULT ''`, `owner TEXT NOT NULL DEFAULT ''`, `mode TEXT NOT NULL DEFAULT ''` to `secrets` and `snapshot_secrets`; `store.Workspace.Hooks api.Hooks`, `store.Workspace.CreatePending bool`, the same two on `store.Snapshot`; `store.SpecUpdate.Hooks api.Hooks`; `store.Secret.Path, Owner, Mode string`; `func (s *Store) SetCreatePending(ctx context.Context, id string, pending bool) error` returning `ErrNotFound` for an unknown id and bumping `updated_at`. `Create` and `CreateSnapshot` write `Hooks` and `CreatePending` as given; `UpdateSpec` writes `hooks`; `insertSecrets` and `querySecrets` carry the three columns. Hooks are stored as the JSON of `api.Hooks`, `''` when `IsZero`, and read back as the zero value for `''`.

- [ ] **Step 1: Write the failing tests**

`store/store_test.go`: `TestOpenMigratesAndIsIdempotent` asserts version 7. `TestMigrationAddsHooksAndTargets`: apply `migrations[:6]`, insert a workspace, a secret, a snapshot and a snapshot secret with the old columns, `Open`, then `Get` reads `Hooks.IsZero()`, `CreatePending == false`, the secret with empty `Path`, `Owner`, `Mode`, and the snapshot likewise. `TestHooksAndCreatePendingRoundTrip`: `Create` with `Hooks{OnCreate: []string{"a"}}` and `CreatePending: true` reads back equal; `UpdateSpec` with other hooks replaces them and leaves `CreatePending`; `SetCreatePending(false)` clears it and `SetCreatePending` on `"nope"` is `ErrNotFound`. `TestSecretsTargetRoundTrip`: a secret with the three fields reads back equal through `Secrets` and `ReplaceSecrets`. `store/snapshot_test.go`: `TestSnapshotRoundTrip` gains `Hooks`, `CreatePending` and a secret with a `Path`.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./store`
Expected: FAIL on version 6 and the missing fields.

- [ ] **Step 3: Implement**

Append the migration, extend `columns`, `snapshotColumns`, `insert`, `scan`, `scanSnapshot`, `CreateSnapshot`, `insertSecrets`, `querySecrets`, `UpdateSpec`; add `SetCreatePending`; a pair `hooksJSON(h api.Hooks) (string, error)` and `parseHooks(s string) (api.Hooks, error)` beside `stamp`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./store`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add store/
git commit -m "feat(store): migration 7, hooks, create_pending and secret targets"
```

---

### Task 5: protocol 8, the agent's secret copies, clock step and hook variable (`agent/wire`, `agent`, `guest`, `manager`)

**Files:**
- Modify: `agent/wire/wire.go`, `agent/secrets.go`, `agent/freeze.go`, `agent/freeze_linux.go`, `agent/freeze_other.go`, `agent/agent.go` (`checkRequest`, `serveFreeze`), `agent/exec.go` (`HVM_HOOK`), `manager/suspend.go` (`thawRequest`), `manager/secrets.go` (`setupFromRows`, `secretRows`, `secretInfos`), `guest/guesttest/server.go` (`record` keeps Thaw payloads; `func (s *Server) Thaws() []wire.Thaw`)
- Test: `agent/wire/wire_test.go`, `agent/secrets_test.go`, `agent/freeze_test.go`, `agent/agent_test.go`, `agent/exec_test.go`, `manager/secrets_test.go`, `manager/suspend_test.go`, and every test that pins the protocol number (`agent/agent_test.go:184`, `manager/exec_test.go` `TestExecRefusesProtocolSix` becomes `...Seven` with `Protocol: 7`, the start test on a protocol mismatch)

**Interfaces:**
- Consumes: `store.Secret.Path`, `Owner`, `Mode`.
- Produces: `wire.Protocol = 8`; `wire.Secret.Path, Owner string` tagged `json:"path,omitempty"`, `json:"owner,omitempty"` and `Mode uint32` tagged `json:"mode,omitempty"`; `wire.Thaw.Now int64` tagged `json:"now,omitempty"`, Unix nanoseconds, 0 for no step; `wire.ExecRequest.Hook string` tagged `json:"hook,omitempty"`. `agent.Freezer.Thaw(paths []string, now int64) error`; `agent.FSFreezer` gains seams `now func() int64` and `settime func(ns int64) error`, nil meaning `time.Now().UnixNano()` and `unix.ClockSettime(unix.CLOCK_REALTIME, ...)`, and `log *slog.Logger`, nil meaning `slog.Default()`. `agent.RunSecrets` gains `log *slog.Logger`, and its `lookup` seam becomes `func(user string) (uid, gid int, home string, err error)`; `agent.RunSecrets.WriteSecrets` writes the path copies and `Root/paths` as the spec's agent section says. `agent.ExecRunner.Start` appends `HVM_HOOK=<req.Hook>` after the env file's variables when `req.Hook != ""`; `checkRequest` refuses a `Hook` other than `on_create`, `on_start`, `on_secrets` or `""` with `hook "on_stop": unknown name`. `manager.thawRequest(w)` sets `Now: time.Now().UnixNano()`; `setupFromRows` copies `Path`, `Owner` and `Mode` parsed with `strconv.ParseUint(mode, 8, 32)` into `wire.Secret`, logging and sending 0 for a mode that does not parse; `secretRows` and `secretInfos` carry the three fields.

- [ ] **Step 1: Write the failing tests**

`agent/wire/wire_test.go` and `agent/agent_test.go`: the protocol pins become 8. `agent/secrets_test.go`, all against the temporary root with a fake tmpfs check and a fake lookup returning a home under `t.TempDir()`: `TestWriteSecretsCopiesToPath`: a secret with `Path: "~/.ssh/id"`, `Mode: 0o400` lands at `<home>/.ssh/id` with mode 0400, the recorded chown of the owner's uid and gid, `.ssh` created 0700 and chowned, and `Root/paths` holding the absolute path plus newline. `TestWriteSecretsPathDefaults`: no `Mode` gives 0600 and no `Owner` gives the Setup's user. `TestWriteSecretsPathOwner`: `Owner: "alice"` resolves through the fake lookup to alice's ids and home; an unknown owner fails with `secret k: owner alice: unknown user` before any file is written. `TestWriteSecretsRefusesPathUnderRoot`: `Path: Root + "/secrets/x"` fails with `secret k: path <root>/secrets/x is inside <root>`. `TestWriteSecretsRemovesDroppedPath`: a first set with a path, a second without it: the file is gone and `Root/paths` is empty; a path that became a directory is left and a log line records it (Review Focus 1). `TestWriteSecretsPathRotation`: a second set with a new value replaces the file by rename, checked by the inode or the absence of a temp file. `agent/freeze_test.go`: `TestFSFreezerThawStepsClockForward`: `now` returns `T`, `Thaw(nil, T+5s)` calls `settime(T+5s)` and logs `clock stepped forward by 5s`; `TestFSFreezerThawLeavesClockAlone`: `Thaw(nil, T-5s)` and `Thaw(nil, T+500ms)` and `Thaw(nil, 0)` call nothing (Review Focus 5); `TestFSFreezerThawSettimeErrorIsLogged`: a failing `settime` leaves the thaw successful. `agent/agent_test.go`: `TestServeThawPassesNow`: a Thaw frame with `now` reaches a fake Freezer's `Thaw` second argument; `TestServeExecRefusesUnknownHook`. `agent/exec_test.go`: `TestExecRunnerHookVariable`: `Hook: "on_start"` puts `HVM_HOOK=on_start` last before `TERM`, and no `Hook` adds nothing. `manager/suspend_test.go`: the resume test asserts, through the new `guesttest` `Thaws()`, that the Thaw's `Now` is within a minute of `time.Now().UnixNano()`. `manager/secrets_test.go`: `TestSetupCarriesTargets`: a row with `Path: "~/.k"`, `Owner: "dev"`, `Mode: "0400"` becomes `wire.Secret{..., Path: "~/.k", Owner: "dev", Mode: 0o400}` and `secretInfos` reports the three.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./agent/... ./manager -run 'Protocol|TestWriteSecrets|TestFSFreezerThaw|TestServeThawPassesNow|TestServeExecRefusesUnknownHook|TestExecRunnerHookVariable|TestSetupCarriesTargets|Resume'`
Expected: FAIL to compile on the new fields and the `Thaw` signature.

- [ ] **Step 3: Implement**

`WriteSecrets`, after its existing validation and before writing anything: resolve every path (home from the owner's lookup, `~/` replaced, `filepath.Clean`), refuse one under `root`, resolve every owner. After the canonical files and env file: read `root/paths`, remove each recorded path not in the new set when `Lstat` says regular file, log and skip otherwise; for each secret with a path, `makeParents` with 0700 and the owner's ids for each missing component, then `replaceFile(filepath.Dir(p), filepath.Base(p), value, mode, chown)`; finally `replaceFile(root, "paths", ...)` 0600 root, or remove it when no path is left. `FSFreezer.Thaw` steps after the ioctls. `freeze_other.go` keeps the non-Linux stubs compiling with the new signature.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./agent/... ./guest/... ./manager`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add agent/ guest/ manager/
git commit -m "feat(agent): protocol 8, secret copies at a path, clock step on thaw, HVM_HOOK"
```

---

### Task 6: `guest.Exec`, the in-process exec client

**Files:**
- Create: `guest/exec.go`
- Test: `guest/exec_test.go`

**Interfaces:**
- Produces: `guest.ExecError{Message string}` with `Error()` returning the message; `guest.Exec(ctx context.Context, socketPath string, uid int, req wire.ExecRequest, stdout, stderr io.Writer) (int, error)`: `Dial`, `Hello`, the `Exec` frame, a `StdinEOF` frame, then frames until `Exit`, whose code it returns, or `Error`, returned as `*ExecError`; `Stdout` and `Stderr` payloads go to the writers, `Credit` is ignored, any other type is `exec: unexpected frame <type>`, a stream ending without either is `exec: connection to guest lost`; when `ctx` ends, the connection is closed through `context.AfterFunc` and the return is `ctx.Err()`. Dial and Hello errors are returned as they are, so `ErrProtocol` still matches.

- [ ] **Step 1: Write the failing tests**

`guest/exec_test.go`, each through `guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, serve))` with a `serve` that reads the Exec frame and asserts its `Hook` and `Argv`, reads the `StdinEOF`, writes `Stdout` `hi\n`, `Stderr` `oops\n`, a `Credit` of 1024 and `Exit{Code: 3}`: `TestExecRelaysOutputAndExit` asserts 3, the two writers and that the request reached the fake. `TestExecErrorFrame`: an `Error{Message: "unknown user \"x\""}` after Hello and the request is `*ExecError`. `TestExecLostConnection`: a fake that closes after the request gives the lost-connection error. `TestExecCancelCloses`: a fake that writes nothing after the request; cancelling `ctx` returns `context.Canceled` within a second and the fake sees EOF. `TestExecProtocolMismatch`: a Hello of 7 is `ErrProtocol`.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./guest -run TestExec`
Expected: FAIL to compile on `Exec`.

- [ ] **Step 3: Implement `guest/exec.go`**

Reuse `Dial` and `Hello`; `wire.NewEncoder(conn).WriteJSON(wire.TypeExec, req)` then `Write(wire.Frame{Type: wire.TypeStdinEOF})`; the read loop mirrors `client.readSession` without the window.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./guest`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add guest/
git commit -m "feat(guest): Exec, an in-process exec client for hooks"
```

---

### Task 7: the hook runner, `Start` and `SetSecrets` streaming (`manager`, `daemon`)

**Files:**
- Create: `manager/hooks.go`
- Modify: `manager/start.go`, `manager/secrets.go`, `manager/create.go`, `manager/rebuild.go`, `manager/resize.go`, `manager/clone.go`, `manager/restore.go`, `manager/snapshot.go`, `manager/manager.go` (`toAPI`, `ErrHook`), `daemon/server.go` (`Manager` interface, `start`, `setSecrets`, `statusOf`)
- Test: `manager/hooks_test.go`, `manager/start_test.go`, `manager/secrets_test.go`, `manager/rebuild_test.go`, `manager/resize_test.go`, `manager/clone_test.go`, `manager/restore_test.go`, `manager/snapshot_test.go`, `daemon/server_test.go`

**Interfaces:**
- Consumes: `guest.Exec`, `store.SetCreatePending`, `store.Workspace.Hooks`, `CreatePending`.
- Produces: `manager.ErrHook = errors.New("hook failed")`; `manager.HookError{Hook string; Index, Count, Code int}` whose `Error()` is `on_create 2/2 failed: exit status 1` and whose `Unwrap()` is `ErrHook`; `manager.Start(ctx context.Context, ownerUID int, name string, log io.Writer) (api.Workspace, error)` and `manager.SetSecrets(ctx context.Context, ownerUID int, name string, list []api.Secret, log io.Writer) (api.Workspace, error)`; the hook error returned by `Start` reads `<HookError>; workspace is running`, by `SetSecrets` `<HookError>; secrets delivered`, both still matching `ErrHook`; `on_create 2/2 interrupted` wrapping `ctx.Err()`; `on_start 1/1: guest unreachable: <message>` wrapping `ErrGuest`. Unexported: `func (m *Manager) runHooks(ctx context.Context, w store.Workspace, log io.Writer, resumed bool) error` and `func (m *Manager) runHook(ctx context.Context, w store.Workspace, hook string, cmds []string, log io.Writer) error`, the latter dialing through `m.openSession`'s path and `guest.Exec` with `ExecRequest{Argv: []string{"/bin/sh", "-c", cmd}, User: w.DefaultUser, Hook: hook}`, both stdout and stderr to `log`, the marker `hvm: <hook> <i>/<n>: <cmd>\n` written before each command. `daemon.Manager` carries the two new signatures; the start and secrets routes stream through `newLineWriter` exactly as `build` does; `statusOf` maps `ErrHook` to 502.

- [ ] **Step 1: Write the failing tests**

`manager/hooks_test.go`, with a `guesttest.Listen` agent whose serve func answers the first frame as `HoldOpen` does for Setup and Connect and, for an Exec, decodes the request, records it, and replies with scripted `Stdout` and `Exit` frames keyed by the command, so the boot's probes and the hooks share one fake: `TestStartRunsCreateThenStartHooks`: a workspace created with `Hooks{OnCreate: []string{"echo one"}, OnStart: []string{"echo two"}}`; `log` holds `hvm: on_create 1/1: echo one\none\nhvm: on_start 1/1: echo two\ntwo\n`, the recorded requests carry `Hook` `on_create` then `on_start`, `User` the default user, `Argv` `/bin/sh -c <cmd>`; the row has `CreatePending == false`; a second start logs only `on_start`. `TestStartHookFailureLeavesRunning`: `on_create` of two commands, the second exiting 1: the error is `on_create 2/2 failed: exit status 1; workspace is running`, `errors.Is(err, ErrHook)`, the row `running` with empty `LastError` and `CreatePending` true, `on_start` not run; a third start reruns `on_create`. `TestStartHookOutputWithoutNewline`: a command whose stdout is `partial` without a newline is in `log` whole (Review Focus 2). `TestStartHookInterrupted`: a command that never exits; cancelling `ctx` returns an error containing `on_create 1/1 interrupted`, the fake sees its connection closed, the row stays `running` and pending (Review Focus 3). `TestStartHookUnreachable`: the agent swapped for `guesttest.Refusing` after the probes is `on_start 1/1: guest unreachable:` with `ErrGuest`. `TestResumeRunsOnlyPendingCreate`: a suspended workspace with both hooks and `create_pending` set runs only `on_create` on resume; one with it clear runs nothing. `TestSetSecretsRunsHook`: on a running workspace `on_secrets` runs after the Setup, the log shows its marker and output; a failure reads `on_secrets 1/1 failed: exit status 1; secrets delivered` with the rows replaced; on a stopped workspace nothing runs. `manager/rebuild_test.go`: `Rebuild` sets `CreatePending` and stores the new hooks. `manager/resize_test.go`: `Resize` stores new hooks and returns early only when hooks are equal too. `manager/clone_test.go`, `restore_test.go`, `snapshot_test.go`: hooks and `create_pending` travel into the snapshot and back out through clone and restore. `manager/manager_test.go`: `toAPI` shows `Hooks` and `CreatePending`. `manager/create_test.go`: `TestCreateRefusesHooksOverLimit`: a `CreateSpec` whose `on_start` holds 65 commands fails with `ErrInvalid` and `hooks.on_start: 65 commands is over the limit of 64`, before any build. `daemon/server_test.go`: `TestStartStreams`: the fake's `start` writes `a\n` to `log` and returns a workspace; the response is NDJSON `{"log":"a"}` then `{"workspace":...}` with status 200; `TestStartHookErrorAfterOutput`: `log` written then `ErrHook` returned gives a final `{"error":"..."}` line; `TestStartErrorBeforeOutput`: an `ErrState` with nothing written is a plain 409 JSON error; the same three for `setSecrets`, whose streamed body is also asserted to contain no `"value"` key; `TestErrorMapping` gains `ErrHook` as 502. Every existing `f.m.Start(ctx, ...)` and `SetSecrets` call gains `io.Discard`.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./manager ./daemon`
Expected: FAIL to compile on the new signatures.

- [ ] **Step 3: Implement**

`Start`: after the row is `running` and re-read, `if err := m.runHooks(ctx, w, log, resuming); err != nil { return m.toAPI(bg, w), fmt.Errorf("%w; workspace is running", err) }` for a `HookError`, the interrupted and unreachable errors returned as they are. `runHooks`: `on_create` when `w.CreatePending`, then `SetCreatePending(bg, w.ID, false)`, then `on_start` unless `resumed`. `SetSecrets`: after a successful delivery, `runHook(ctx, w, "on_secrets", ...)` with the suffix `; secrets delivered`. `Create` sets `row.Hooks = sp.Hooks`, `row.CreatePending = true`; `specFromCreate` copies `cs.Hooks`; `planUpdate` sets `u.Hooks = sp.Hooks` and `specUpdateOf` carries `w.Hooks`; `Rebuild` calls `SetCreatePending(bg, w.ID, true)` right after its `UpdateSpec`; `Resize`'s early return also requires `reflect.DeepEqual(u.Hooks, w.Hooks)`; `Clone` copies `sn.Hooks` and `sn.CreatePending` into the row; `Restore` puts `sn.Hooks` in its `SpecUpdate` and calls `SetCreatePending(bg, w.ID, sn.CreatePending)` after `replaceDisks`; `TakeSnapshot` records both. Daemon routes follow `build`'s `lw.Started()` pattern.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./manager ./daemon`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add manager/ daemon/
git commit -m "feat(manager): lifecycle hooks run by Start and SetSecrets; start and secrets routes stream"
```

---

### Task 8: the CLI's start and secrets output and the hooks in the spec (`cmd/hvm`)

**Files:**
- Modify: `cmd/hvm/commands.go` (`createSpec`, `start`), `cmd/hvm/secrets.go`, `cmd/hvm/main.go` (`usage`)
- Test: `cmd/hvm/main_test.go`, `cmd/hvm/secrets_test.go`

**Interfaces:**
- Consumes: `client.Start`, `client.SetSecrets` with a log writer; `spec.Workspace.Hooks`.
- Produces: `createSpec` copies `ws.Hooks` into `cs.Hooks`; `start` passes `stdout` as the log and returns the stream's error unchanged, so `run` prints `hvm: on_create 2/2 failed: exit status 1; workspace is running` and exits 1, and exits 130 silently on a cancelled context as today; `secretsCmd` passes `stdout` then prints its two lines.

- [ ] **Step 1: Write the failing tests**

`main_test.go`: `TestStartPrintsHookOutput`: the stub streams two log lines then the workspace; stdout holds the two lines with newlines, exit 0. `TestStartHookFailureExitsOne`: a log line then an error event; stdout holds the line, stderr `hvm: on_create 1/1 failed: exit status 1; workspace is running\n`, exit 1. `TestCreateSendsHooks`: a YAML with `hooks` reaches the create request's spec part as `"hooks":{"on_create":["true"]}`; the same for rebuild and resize. `secrets_test.go`: `TestSecretsPrintsHookOutput`: a streamed log line precedes `secrets of demo updated` and `delivered`. `TestUsage` covers `--check`.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./cmd/hvm -run 'TestStartPrintsHookOutput|TestStartHookFailureExitsOne|TestCreateSendsHooks|TestSecretsPrintsHookOutput'`
Expected: FAIL on empty stdout and a missing `hooks` key.

- [ ] **Step 3: Implement**

The three one-line changes and the usage text: `hvm secrets [--check] -f hvm.yaml`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./cmd/hvm`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add cmd/hvm/
git commit -m "feat(cli): start and secrets print hook output; hooks travel with the spec"
```

---

### Task 9: documentation, examples, skill, roadmap and spec amendments

**Files:**
- Modify: `README.md`, `examples/ubuntu/hvm.yaml`, `examples/ubuntu/Dockerfile.hvm`, `examples/almalinux/hvm.yaml`, `docs/SMOKE-CHECKS.md`, `docs/ROADMAP.md`, `skills/hvm/SKILL.md`, `skills/hvm/reference.md`, `CLAUDE.md`, `docs/superpowers/specs/2026-10-14-phase4b2-runtime-design.md`, `docs/superpowers/specs/2026-10-15-phase5a-snapshots-design.md`, `docs/superpowers/specs/2026-10-16-phase6b-consolidation-design.md`

- [ ] **Step 1: README**

In "Commands": `hvm secrets --check -f hvm.yaml  # resolve each secret here and report ok or missing, no values, nothing sent`, and the `hvm ssh` line gains `-- -A forwards your ssh agent`. In "Workspace files": the `hooks` mapping with the three keys and limits. A new "Hooks" section after "Start, exec and ssh": where hooks run, the environment and `HVM_HOOK`, the marker lines, the failure rule and exit 1, `create_pending` in `hvm inspect`, the `busy` answer during a hook, what an hvmd restart mid-hook leaves, and that `on_start` does not run on a resume. In "Secrets": `optional`, the `path`, `owner`, `mode` trio with the at-rest trade-off, `--check`. A "Copying files" subsection in "Start, exec and ssh" with `rsync -e "ssh -F <(hvm ssh-config demo)" ./src demo.default.hvm:~/src` and `scp -F`. "Suspend and resume": the guest clock is stepped forward by the agent on every resume. "Known limitations": drop the clock sentence on arm64 and non-tsc hosts; protocol 8 requiring a rebuild replaces 7 where the agent limitation names it; hooks run as the default user only, without a pty, and a hook needing agent forwarding runs through `hvm ssh -- -A` instead.

- [ ] **Step 2: examples, skill, CLAUDE.md**

`examples/ubuntu/hvm.yaml` and `examples/almalinux/hvm.yaml`: a commented `hooks:` block after `data` and the four secret keys commented in the `secrets` examples. `examples/ubuntu/Dockerfile.hvm`: the comment says `systemctl enable` works once systemd is installed in this Dockerfile, as the symlink below does without it. `skills/hvm/SKILL.md`: the `hooks` keys in the YAML schema, `hvm start` returning after the hooks and exiting 1 on a failed one with the workspace running, `hvm secrets --check` and the `optional`/`path` keys in the quick reference, `rsync` through `ssh-config` in "Copy files in or out", and the `until mountpoint` advice replaced by an `on_start` hook. `skills/hvm/reference.md`: the four hook error texts, `create_pending`, and `busy` during a hook. `CLAUDE.md`: the guest-sessions paragraph says protocol 8, that `Setup` also writes a copy of a secret at its `path`, that `Thaw` carries the host time and steps the clock, and that `Start` runs the hooks of `hvm.yaml` through `guest.Exec` after the sshd probe.

- [ ] **Step 3: smoke checks 51 to 59**

Append to `docs/SMOKE-CHECKS.md`, in the file's voice: 51, `demo` with `on_create: [echo created > /tmp/hooks]` and `on_start: [echo started >> /tmp/hooks]` through `hvm rebuild` then `hvm start`, whose output shows both marker lines, and `wc -l /tmp/hooks` showing 2 after a second `hvm stop; hvm start`; 52, `on_create: [exit 3]` leaving `hvm start` with `hvm: on_create 1/1 failed: exit status 3; workspace is running` and exit 1, `hvm inspect` showing `"create_pending": true`, `hvm exec demo -- id` working, and the fixed hook running at the next start with `create_pending` false; 53, `on_secrets: [cat /run/hvm/secrets/GITHUB_TOKEN > /tmp/seen]` and `GITHUB_TOKEN=z hvm secrets` printing the marker before `secrets of demo updated`; 54, a secret with `path: ~/.ssh/id_test` and `mode: "0400"`, `stat -c %a:%U` printing `400:root`, then an `hvm secrets` run from a YAML without it removing the file; 55, `hvm secrets --check` with `GITHUB_TOKEN` unset printing `missing: variable GITHUB_TOKEN is not set` and exiting 1; 56, after `hvm suspend demo`, `sleep 70`, `hvm start demo`, `hvm exec demo -- date +%s` within 5 s of the host's, with the host's clocksource noted; 57, `hvm ssh demo -- -A ssh-add -l` listing the laptop's keys; 58, `rsync -a -e "ssh -F <(hvm ssh-config demo)" examples/ demo.default.hvm:/tmp/ex` then `hvm exec demo -- ls /tmp/ex/ubuntu`; 59, a 6b workspace refused with `hvm: agent: protocol 7 not supported; run hvm rebuild` and starting after `hvm rebuild`.

- [ ] **Step 4: roadmap and spec amendments**

`docs/ROADMAP.md`: a 7a row `Done <date>` after 6b, a "7: agent feedback" line listing 7b (`hvm apply`) and 7c (build-time secrets) as not started, and a "### 7a: hooks and runtime extras" section naming checks 51 to 59, the decisions carried in, and the deferred items. The 4b-2 spec: an `Amended in 7a:` sentence after its out-of-scope list for the target path and per-secret ownership, and one in its `Protocol = 4` section for 8. The 5a spec: one after the clock limitation sentence in its resume section. The 6b spec: one in its `Protocol = 7` section.

- [ ] **Step 5: Check and commit**

Run: `grep -rnP "\xe2\x80\x94" README.md docs/ skills/ examples/ CLAUDE.md | grep -v superpowers/specs/2026-10-12 ; go test ./scripts`
Expected: no em-dash in anything this task touched; the script tests pass.

```bash
git add README.md examples/ docs/ skills/ CLAUDE.md
git commit -m "docs: hooks, secret targets, secrets --check, clock step; smoke checks 51 to 59; roadmap 7a"
```

---

### Task 10: whole-branch verification and the host checks

**Files:** none new.

- [ ] **Step 1: The CI gate**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./...`
Expected: all PASS.

- [ ] **Step 2: Install on the host and run the new smoke checks**

Run `sudo scripts/install.sh`, then checks 51 to 59 of `docs/SMOKE-CHECKS.md` in order, 59 first since `demo` and `alma` on the host were built under protocol 7, plus checks 2, 23, 24 and 30 to confirm start, secrets and resume still hold. Record each check's outcome in the task report; a failing check is fixed on the branch with its unit test before the merge, and the fix commit names the check.

- [ ] **Step 3: Finish the branch**

Fast-forward merge `phase7a-hooks` into `main`; no tag until Dmitry asks for a release.
