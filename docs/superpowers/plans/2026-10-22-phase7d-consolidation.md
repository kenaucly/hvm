# Phase 7d: consolidation after 7c, ssh mounts, build-only secrets, hook timeout Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A Dockerfile that mounts a secret rebuilds only the stages that mount one and the stages that depend on them; a build mounts a secret as an ssh key; a `build_only` secret never reaches the store or the guest; a hook command has a timeout; and the 7a, 7b and 7c leftovers close: a retried `hvm secrets` redelivers after a failed delivery, a rebuild removes an orphan data disk, the scan unquotes as BuildKit does, a value left on disk fails the build, `hvm secrets --check` needs no hvmd, a remote Ctrl-C exits 130, rebuild and restore write one row statement, `hvm apply` plans `agent outdated`, and the minors the 7e reviews set aside, listed in the roadmap's 7e section, close.

**Architecture:** Twelve tasks, each green on its own, bottom up: the scan's closure in `image`; `Build`'s ssh and cache flags; the new YAML keys and API fields in `api`, `spec` and `secrets`; migration 11 in `store`; hvmd's build, secrets, hooks, rebuild, restore, protocol and plan in `manager`; the CLI; the minors the 7e reviews set aside, in `agent`, `internal/sshkey`, `secrets`, the tests and the docs; the docs with eight appended smoke checks, 81 to 88; the host checks. hvmd and the CLI keep computing the build-secrets digest with the same two `image` functions, now over the secret ids and the ssh ids together.

**Tech Stack:** Go 1.24, no new dependency; testify; `run.Fake`, the `manager` fixture with `hookAgent` and `guesttest`, `applyStub` and the fake ssh in `cmd/hvm`.

**Spec:** `docs/superpowers/specs/2026-10-22-phase7d-consolidation-design.md`. The plan was written on 2026-10-22, before 7e, and revised on 2026-11-03 after 7e shipped first and took migration 10, smoke checks 75 to 80 and protocol 9: 7d's migration is 11, its smoke checks are 81 to 88, every path this plan adds that filters or copies a secret keeps its `ssh_key` flag, and Task 10 closes the items the 7e reviews set aside. Details decided here and not in the spec:

- The scan's `$` rule is closure-relative: a `FROM`, `COPY --from` or `from=` reference containing `$` sets `Unnamed` only when some stage mounts a secret or an ssh key and the stage holding the reference is outside the closure once every resolvable reference has been followed, since a stage inside the closure is filtered whatever else it reads, and a Dockerfile without a mount returns the zero `Mounts` whatever it references. A `FROM` line's reference is its first field after the keyword that does not start with `--`, and its name the field after an `AS`, case-insensitive, that follows the reference, so `FROM as AS x` names `x`. A name matches any stage's name without case; an all-digit reference is a zero-based index into the stages in order; a stage in the closure without a name sets `Unnamed`. `secretID` becomes `mountID(value string) (id, kind string)`, kind `secret`, `ssh` or `""`. `Mounts` gains `Mounted() []string`, `IDs` and `SSH` together sorted and unique, the list both digests take.
- `Build` reports the removal of the secrets directory through a package variable `removeAll = os.RemoveAll`, swapped by `image/export_test.go`'s `SetRemoveAll(t testing.TB, fn func(string) error)`, since root can remove anything under `t.TempDir()`. `Build` itself returns `build user image: remove build secrets: <error>` after a build that succeeded, so hvmd's create and rebuild surface the table's text unchanged; after a build that failed the two errors are joined.
- `HookError` gains `TimedOut bool` and `Timeout string`, the declared duration string, and its text is `<hook> <i>/<n>: timed out after <timeout>` when `TimedOut`, so `hooks: {timeout: 10m}` prints `10m` and not `10m0s`. `runHook` parses `w.Hooks.Timeout` with `time.ParseDuration` once, taking 0, no limit, for an empty or unparsable string, which `spec.Validate` keeps out, and runs each command under `context.WithTimeout` when the limit is set; a parent context already done is still `interrupted`, checked first.
- `store.Store` gains `SetAgentProtocol(ctx, id string, protocol int) error` for the refused start, beside the `AgentProtocol` field `UpdateSpec` writes. `UpdateSpec` writes `create_pending = COALESCE(?, create_pending)` with the `*bool` as the parameter, nil binding NULL, so one statement serves both callers.
- `SetSecrets` keeps its equality short-circuit only when `w.SecretsPending` is false; with the flag set it replaces the rows, delivers and runs the hook as for a change.
- `cmd/hvm/main.go` gets `checkCmd(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) (handled bool, err error)`, called from `run` when the verb is `secrets` before `resolve`: a parse error is handled with that error, `--check` absent is not handled, `--check` present runs `checkSecrets`. `secretsCmd` drops its check branch. `runtimeSecrets(list []api.Secret) []api.Secret` returns the entries without `BuildOnly`, each as it is, flag included, used by `hvm secrets`, the plan request and apply's secrets step.
- The plan test table keeps its conventions: a `setup` func writes the row through `SpecUpdateOf`, so `SpecUpdateOf` carries `AgentProtocol`.
- `build_only: true` together with `ssh_key: true` is refused, since a build-only value never reaches the guest whose keyring the flag feeds: the spec's conflict error becomes `secrets[i]: build_only takes no export, path, owner, mode or ssh_key`, recorded in the 7d spec as an `Amended in 7d:` sentence in Task 11. Wherever this plan filters or copies a secret list, `secretRows`, `runtimeSecrets` and the stripped plan request, the `SSHKey` flag travels with its entry, so a flagged runtime key beside a build-only secret is stored, planned and delivered as 7e left it; an ssh mount may be fed from a flagged secret like from any other.
- The migration tests assert `len(migrations)` after `Open` in place of the version literal, so migration 11 touches no older test and the 7e item on the schema-version literals closes in Task 4.
- Decided for the 7e leftovers of Task 10: `sshkey.ParsePrivate` keeps returning the bare `ErrNotKey`, since its text is pinned by smoke checks 75 to 80, the README, the reference and the skill, and the x/crypto texts behind it, `ssh: no key found` among them, tell a user nothing to act on; the docs say `an unencrypted private key, OpenSSH or PEM` where they said `unencrypted OpenSSH private key`, while the error text stays. `Keyring.Load` with the listener up checks the socket with `Lstat` and runs `up` again when it is gone or not a socket, else chowns the socket and the directory to this load's uid and gid. A failed rename in `up` has no seam to inject, so the failed final chown alone gets a test.

## Global Constraints

- Exact texts: the plan reason `rebuild: agent outdated`; the flags `--ssh NAME=FILE`, `--no-cache-filter=STAGE` and `--no-cache`; the errors `build user image: remove build secrets: <error>`, `secrets[i]: build_only takes no export, path, owner, mode or ssh_key`, `hooks.timeout: must be a positive duration such as 10m`, `<hook> <i>/<n>: timed out after <timeout>` and `remove orphan data disk: <error>`; the log line `removed orphan data disk` with the key `workspace`; the YAML keys `build_only` and `timeout`; the JSON fields `build_only`, `timeout` and `agent_protocol`; the columns `secrets_pending` and `agent_protocol`.
- The digest is `sha256:` and 64 lower-case hex digits over `<name>\x00<value>\n` for each mounted name that has a value, in the order of `Mounts.Mounted()`, `""` when no mounted name has a value; `SecretsDigest` itself does not change.
- The user build alone gets `--secret`, `--ssh` and the cache flags, in that order after `-f FILE` and before the context directory; the provisioning build is byte for byte what it is today.
- `Unnamed` wins over `Stages`: `manager.build` passes `NoCache: mounts.Unnamed`, `NoCacheStages: mounts.Stages`, `SSH: mounts.SSH`, and `Build` writes `--no-cache` alone when `NoCache` is set.
- hvmd never stores, delivers, snapshots or reports a build-only secret; it still validates the full list with `secrets.Check` and passes it whole to the build.
- A `spec.Secret`, `api.Secret`, `store.Secret` or `wire.Secret` that this plan's code builds, filters or copies keeps its `SSHKey`; `secretsEqual` compares it already.
- Messages lower-case, no parentheses, no em-dashes anywhere in code, docs or comments; doc comments and README prose wrap at about 80 columns.
- Tests never name a real absolute path, even as a negative case: every path a test touches is under `t.TempDir()`. The suite runs as root on the development host.
- All tests pass without root, KVM or Docker and with `-race`; `go build ./... && go vet ./... && test -z "$(gofmt -l .)"` passes at every commit. Smoke checks are appended, never renumbered.
- Branch `phase7d-consolidation` off `main` in the main checkout, never a worktree. Every commit message ends with the two lines `Co-Authored-By: Claude Fable 5.1 <noreply@anthropic.com>` and `Claude-Session: https://claude.ai/code/session_01UryA57Tm8EmTh5aAvzizsh`.

## Review Focus

1. A Dockerfile that starts `ARG BASE=ubuntu:24.04` and `FROM $BASE` but mounts nothing must keep its cache: `SecretMounts` returns the zero `Mounts`, not `Unnamed`. Test in Task 1.
2. `hvm secrets` on a stopped workspace whose `secrets_pending` is set stores the rows and leaves the flag set, and the next `hvm secrets` on it running, with the same values, redelivers and runs the hook; the start in between delivers through `Setup` and clears nothing. Test in Task 5.
3. A timeout on the second of two hook commands reports `on_create 2/2: timed out after 1s` with the first command's output already in the log, and a parent context cancelled during a timed command is still `interrupted`, not `timed out`. Test in Task 6.
4. A `--mount=type=ssh,id=DEPLOY_KEY` with no secret of that name passes no `--ssh` flag at all, so BuildKit leaves the step without an agent and only `required=true` fails it; the digest is `""` and the stage is still filtered. Test in Task 2 and Task 5.
5. A rebuild that fails after a refused start keeps the recorded protocol 7, so `hvm apply` keeps planning `agent outdated` until a build succeeds; a restore from a pre-7d snapshot writes 0 and plans nothing on that account. Test in Task 8.
6. `build_only: true` beside `ssh_key: true` is refused at spec load, and a flagged runtime key declared beside a build-only secret still reaches the row and the guest's `Setup` with its flag. Tests in Task 3 and Task 5.

---

### Task 1: the closure scan, BuildKit unquoting and ssh ids (`image`)

**Files:**
- Modify: `image/secrets.go`
- Test: `image/secrets_test.go`

**Interfaces:**
- Produces: `type Mounts struct { IDs, SSH, Stages []string; Unnamed bool }`; `func (m Mounts) Mounted() []string`; `func SecretMounts(dockerfile []byte) Mounts`; `SecretsDigest` unchanged.

- [ ] **Step 1: Write the failing tests**

Extend `TestSecretMounts` in `image/secrets_test.go` with these cases, after the 7c ones, which keep their expectations except that `"secret without id in a named stage"` now gives `Mounts{Stages: []string{"base"}, Unnamed: true}`, the unreadable id failing closed:

- `FROM ubuntu AS base` with a mount of `H`, `FROM base AS priv` with a mount of `I`, `FROM ubuntu AS final`, `COPY --from=priv /x /x` gives `{IDs: [H, I], Stages: [base, final, priv]}`: the closure through `FROM` and `COPY --from`.
- `FROM ubuntu AS tokens` with a mount of `A`, `FROM ubuntu AS builder` with `RUN echo`, `FROM ubuntu AS final`, `COPY --from=builder /b /b`, `COPY --from=tokens /t /t` gives `Stages [final, tokens]`: a stage that neither mounts nor copies from one stays out.
- `FROM ubuntu AS tokens` with a mount of `A`, `FROM ubuntu AS mid`, `COPY --from=tokens /t /t`, `FROM ubuntu AS final`, `COPY --from=mid /t /t` gives `Stages [final, mid, tokens]`: transitive.
- `FROM ubuntu AS tokens` with a mount of `A`, `FROM ubuntu AS final`, `RUN --mount=type=bind,from=tokens,source=/t,target=/t cat /t` gives `Stages [final, tokens]`: a `from=` on a bind mount.
- `FROM ubuntu AS tokens` with a mount of `A`, `FROM ubuntu AS final`, `COPY --from=0 /t /t` gives `Stages [final, tokens]`: by index.
- `FROM ubuntu AS Tokens` with a mount of `A`, `FROM ubuntu AS final`, `COPY --from=tokens /t /t` gives `Stages [Tokens, final]`: a name matched without case, reported as written.
- `FROM ubuntu AS tokens` with a mount of `A`, `FROM ubuntu AS final`, `COPY --from=docker.io/library/busybox /bin/sh /sh` gives `Stages [tokens]`: an image reference ignored.
- `ARG BASE=ubuntu`, `FROM ubuntu AS tokens` with a mount of `A`, `FROM $BASE AS final`, `COPY --from=${STAGE} /t /t` gives `{IDs: [A], Stages: [tokens], Unnamed: true}`: an unresolvable reference outside the closure.
- `ARG BASE=ubuntu`, `FROM $BASE AS tokens` with a mount of `A`, `FROM ubuntu AS final`, `COPY --from=tokens /t /t` gives `Stages [final, tokens]` and `Unnamed` false: a `$` inside the closure is harmless.
- `ARG BASE=ubuntu`, `FROM $BASE`, `RUN echo` gives `Mounts{}`: no mount, no filter.
- `FROM ubuntu AS tokens` with a mount of `A`, `FROM ubuntu`, `COPY --from=tokens /t /t` gives `{IDs: [A], Stages: [tokens], Unnamed: true}`: an unnamed stage in the closure.
- `FROM ubuntu AS tokens` with a mount of `A`, `FROM tokens`, `RUN echo` gives `{IDs: [A], Stages: [tokens], Unnamed: true}` too.
- `FROM as AS x` with a mount of `A` gives `Stages [x]`.
- In `FROM ubuntu AS s`: `RUN --mount=type=secret,"id=A",target="/run/x" echo` gives `IDs [A]`; `RUN --mount=type=secret,id="A,target=/x" echo` gives `IDs [A]`, the quotes spanning two pairs removed; `RUN --mount=type=secret,id=A\"B echo` gives `IDs [A"B]`, the escaped quote kept.
- `RUN\v--mount=type=secret,id=A\fecho` with `\v` and `\f` as the separators gives `IDs [A]`; `RUN --mount=type=secret,id=A echo` with a no-break space gives `IDs [A]`.
- `FROM ubuntu AS s`, `RUN --mount=type=ssh,id=DEPLOY_KEY ssh-add -l` gives `{SSH: [DEPLOY_KEY], Stages: [s]}`; `RUN --mount=type=ssh ssh-add -l` gives `SSH [default]`; `RUN --mount=type=ssh,id=K --mount=type=secret,id=A echo` gives `{IDs: [A], SSH: [K], Stages: [s]}`; `RUN --mount=type=ssh,id=K echo` in an unnamed stage gives `{SSH: [K], Unnamed: true}`.

Add `TestMounted`: `Mounts{}.Mounted()` is nil; `Mounts{IDs: []string{"b"}, SSH: []string{"A", "b"}}.Mounted()` is `[A, b]`.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./image -run 'TestSecretMounts|TestMounted'`
Expected: FAIL to compile on `SSH` and `Mounted`.

- [ ] **Step 3: Implement**

In `image/secrets.go`: `SecretMounts` first collects the stages in order, each with its name, whether it mounts a secret or an ssh key, whether an id could not be read, and its references, the `FROM` reference plus every `COPY --from=` and every `from=` on a `--mount=` of a `RUN`; then it computes the closure to a fixed point over the resolvable references, names the closure's stages, and sets `Unnamed` for an unnamed stage in the closure, an unreadable id in a stage of the closure, or a `$` reference in a stage outside it when the closure is not empty. `unquote` drops every unescaped `"` and `'` and keeps the byte after a backslash, applied once to the whole `--mount=` value; `shellFields` decodes runes and splits on `unicode.IsSpace`. `mountID` reads `type`, `id`, `src`/`source` and the target aliases as `secretID` did and returns `default` for an ssh mount without `id=`. Update the doc comments: the cache rule is now the closure, and hvmd passes `--no-cache-filter` per stage.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./image`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add image/secrets.go image/secrets_test.go
git commit -m "feat(image): SecretMounts reports the stage closure and ssh mount ids, and unquotes as BuildKit does"
```

### Task 2: `Build` passes `--ssh` and the stage filter, and reports a leftover secrets directory (`image`)

**Files:**
- Modify: `image/builder.go:20-30` (the request), `image/builder.go:60-125` (`Build`)
- Create: `image/export_test.go`
- Test: `image/builder_test.go`

**Interfaces:**
- Produces: `BuildRequest` gains `NoCacheStages []string` and `SSH []string`; `var removeAll = os.RemoveAll`; `SetRemoveAll(t testing.TB, fn func(string) error)` in `image_test`'s reach.

- [ ] **Step 1: Write the failing tests**

In `image/builder_test.go`: extend `TestBuildPassesSecretsAndCacheFlags` with a third build, `req.SSH = []string{"B", "default"}` and `req.NoCacheStages = []string{"tokens", "final"}`, whose first call is `docker buildx build --builder default --load -t t:user -f /src/D --secret id=A,src=<secrets>/A --secret id=B,src=<secrets>/B --ssh B=<secrets>/B --no-cache-filter=tokens --no-cache-filter=final /src`: no `--ssh default=` since no secret is named `default`, the filters after the ssh flag; and a fourth with the same request plus `NoCache: true`, whose first call ends `--ssh B=<secrets>/B --no-cache /src` with no `--no-cache-filter`. Add `TestBuildReportsLeftoverSecrets`: with `SetRemoveAll` returning `errors.New("boom")` and a successful fake build, `Build` returns an error equal to `build user image: remove build secrets: boom` and empty `defaultUser` and `family`, and the provisioning call still ran; with the fake failing the user build with `bang` and the same removal, the error contains both `bang` and `remove build secrets: boom`.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./image -run 'TestBuildPassesSecretsAndCacheFlags|TestBuildReportsLeftoverSecrets'`
Expected: FAIL to compile on `SSH`, `NoCacheStages` and `SetRemoveAll`.

- [ ] **Step 3: Implement**

In `image/builder.go`: the fields with their comments; `Build` becomes a function with named results whose deferred removal calls `removeAll(secretsDir)` and, on an error, sets `err` to `fmt.Errorf("build user image: remove build secrets: %w", rerr)` with the other results zeroed when `err` was nil, else to `errors.Join(err, fmt.Errorf("remove build secrets: %w", rerr))`; after the `--secret` flags it appends `--ssh NAME=FILE` for each name of `req.SSH` that names one of `req.Secrets`, then `--no-cache` when `req.NoCache`, else one `--no-cache-filter=STAGE` per stage. `image/export_test.go` in package `image` swaps `removeAll` until `t` ends. Update `Build`'s doc comment: the closure rule replaces the whole-build sentences.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./image`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add image/builder.go image/export_test.go image/builder_test.go
git commit -m "feat(image): Build offers mounted ssh ids as --ssh, filters the cache per stage again and fails a build whose secrets directory stayed"
```

### Task 3: `build_only`, `hooks.timeout` and `agent_protocol` in the shared types (`api`, `spec`, `secrets`, examples)

**Files:**
- Modify: `api/api.go:62-77` (`Hooks`, `IsZero`), `api/api.go:128-137` (`Secret`), `api/api.go:152-179` (`Workspace`)
- Modify: `spec/secrets.go:181-220` (`Secret`, `UnmarshalYAML`), `spec/secrets.go:235-262` (`validateSecrets`), `spec/spec.go:265-287` (`validateHooks`)
- Modify: `secrets/secrets.go:82`
- Modify: `examples/ubuntu/hvm.yaml`, `examples/almalinux/hvm.yaml`
- Test: `spec/secrets_test.go`, `spec/spec_test.go`, `spec/example_test.go`, `secrets/secrets_test.go`, `api/api_test.go` if one exists, else none

**Interfaces:**
- Produces: `api.Hooks.Timeout string` with tags `json:"timeout,omitempty" yaml:"timeout"`; `api.Secret.BuildOnly bool` with `json:"build_only,omitempty"`; `api.Workspace.AgentProtocol int` with `json:"agent_protocol"`; `spec.Secret.BuildOnly bool` with `yaml:"build_only"`; `secrets.Resolve` copies `BuildOnly` into each `api.Secret`.

- [ ] **Step 1: Write the failing tests**

`spec/secrets_test.go`: in `TestValidateSecrets`, cases `build_only with export` giving `secrets[0]: build_only takes no export, path, owner, mode or ssh_key`, the same message for `build_only` with `path: /x`, with `owner: root` alone, with `mode: "0600"` alone and with `ssh_key: true`, and a valid `build_only: true` with `optional: true` and `file: k` giving no error; `TestLoadSecretsList` loads `  - name: K\n    file: k\n    build_only: true\n` to a `Secret` with `BuildOnly` true. `spec/spec_test.go`: `TestLoadHooks` loads `hooks: {timeout: 10m, on_start: ["true"]}` to `Hooks{Timeout: "10m", OnStart: ["true"]}` and `IsZero` is false for `Hooks{Timeout: "1s"}`; `TestValidateHooks` cases `timeout zero` with `Timeout: "0s"`, `timeout negative` with `-1m` and `timeout garbage` with `soon`, each giving `hooks.timeout: must be a positive duration such as 10m`, and `Timeout: "250ms"` giving nothing. `spec/example_test.go`: `TestExampleCommentedKeysAreValid` expects the names list to end `"GIT_SSH_KEY:file", "git_ssh_key:file", "DEPLOY_KEY:file"`, `w.Secrets[6].SSHKey` still true, `w.Secrets[7].BuildOnly` true and `w.Hooks.Timeout` equal to `10m`. `secrets/secrets_test.go`: a `Resolve` of a declaration with `BuildOnly` true gives an `api.Secret` with `BuildOnly` true.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./spec ./secrets`
Expected: FAIL to compile on `BuildOnly` and `Timeout`.

- [ ] **Step 3: Implement**

The fields and tags above, `build_only` in `UnmarshalYAML`'s raw struct and `knownKeys` list, `IsZero` also requiring `Timeout == ""`, `validateSecrets` adding the conflict error when `BuildOnly` and any of `Export`, `Path`, `Owner`, `Mode`, `SSHKey` is set, `validateHooks` parsing `Timeout` when not empty with `time.ParseDuration` and refusing an error or a value at most 0. In both example YAMLs: a commented `#   timeout: 10m   # each command; absent means no limit` line first under `# hooks:`, with the hooks comment block saying a command past the timeout fails the hook as a non-zero exit does; a commented secret after `git_ssh_key`, the last entry, `# - name: DEPLOY_KEY`, `#   file: ~/.ssh/id_ed25519_deploy`, `#   build_only: true   # the build alone sees it, as a secret or an ssh mount; never stored, never in the guest`, with the secrets comment block saying so and that `hvm create`, `hvm rebuild` and `hvm apply` resolve it on every build.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./api ./spec ./secrets`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add api/api.go spec/secrets.go spec/spec.go secrets/secrets.go examples/ubuntu/hvm.yaml examples/almalinux/hvm.yaml spec/secrets_test.go spec/spec_test.go spec/example_test.go secrets/secrets_test.go
git commit -m "feat(api,spec,secrets): build_only secrets, hooks.timeout and agent_protocol in the shared types; examples show both keys"
```

### Task 4: migration 11, `secrets_pending`, `agent_protocol` and `CreatePending` on `SpecUpdate` (`store`)

**Files:**
- Modify: `store/schema.go:49-51`, `store/store.go:58-125` (types and `columns`), `store/store.go:245-262` (`insert`), `store/store.go:386-410` (`SetCreatePending`, `UpdateSpec`), `store/store.go:454-482` (`scan`), `store/snapshot.go:18-42` (`Snapshot`, `snapshotColumns`), `store/snapshot.go:49-90` (`CreateSnapshot`), `store/snapshot.go:149-170` (`scanSnapshot`)
- Test: `store/store_test.go`, `store/snapshot_test.go`

**Interfaces:**
- Produces: `store.Workspace.SecretsPending bool`, `store.Workspace.AgentProtocol int`, `store.Snapshot.AgentProtocol int`, `store.SpecUpdate.AgentProtocol int`, `store.SpecUpdate.CreatePending *bool`; `func (s *Store) SetSecretsPending(ctx context.Context, id string, pending bool) error`; `func (s *Store) SetAgentProtocol(ctx context.Context, id string, protocol int) error`.

- [ ] **Step 1: Write the failing tests**

`store/store_test.go`: `TestMigrationAddsSecretsPendingAndAgentProtocol` on the pattern of `TestMigrationAddsSSHKey` with `migrations[:10]`, version 10 inserted, a workspace and a snapshot row inserted as that test inserts them, and after `Open` the version is `len(migrations)`, 11, the workspace reads `SecretsPending` false and `AgentProtocol` 0 and the snapshot `AgentProtocol` 0. `TestSecretsPendingRoundTrip`: a created row reads false; `SetSecretsPending(true)` reads true and bumps `UpdatedAt`; `SetSecretsPending(false)` reads false; `SetSecretsPending` on an unknown id is `ErrNotFound`. `TestAgentProtocolRoundTrip`: `Create` with `AgentProtocol: 8` reads 8; `UpdateSpec` with `AgentProtocol: 9` reads 9; `UpdateSpec` with 0 reads 0; `SetAgentProtocol(7)` reads 7, unknown id `ErrNotFound`; `CreateSnapshot` with `AgentProtocol: 8` reads 8 through `GetSnapshot` and `ListSnapshots`. `TestUpdateSpecCreatePending`: a row created with `CreatePending: true` keeps true through an `UpdateSpec` with `CreatePending` nil, reads false after one with a pointer to false, and true again after one with a pointer to true. Every older migration test's `assert.Equal(t, 10, v)` after `Open` becomes `assert.Equal(t, len(migrations), v)`, which closes the 7e item on the schema-version literals.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./store -run 'TestMigrationAddsSecretsPendingAndAgentProtocol|TestSecretsPendingRoundTrip|TestAgentProtocolRoundTrip|TestUpdateSpecCreatePending'`
Expected: FAIL to compile.

- [ ] **Step 3: Implement**

Migration 11, appended: `ALTER TABLE workspaces ADD COLUMN secrets_pending INTEGER NOT NULL DEFAULT 0;`, `ALTER TABLE workspaces ADD COLUMN agent_protocol INTEGER NOT NULL DEFAULT 0;`, `ALTER TABLE snapshots ADD COLUMN agent_protocol INTEGER NOT NULL DEFAULT 0;`. Both columns join `columns`, `insert`, `scan`; `agent_protocol` joins `snapshotColumns`, `CreateSnapshot` and `scanSnapshot`. `UpdateSpec` writes `agent_protocol = ?` and `create_pending = COALESCE(?, create_pending)`, passing `u.CreatePending` as is. The two setters follow `SetCreatePending`. Update the doc comments of `Workspace`, `Snapshot`, `SpecUpdate` and `UpdateSpec`, which no longer leaves `create_pending` alone when asked.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./store`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add store/schema.go store/store.go store/snapshot.go store/store_test.go store/snapshot_test.go
git commit -m "feat(store): migration 11 with secrets_pending and agent_protocol; CreatePending rides SpecUpdate"
```

### Task 5: hvmd's build takes the closure and the ssh ids, skips build-only rows and redelivers while pending (`manager`)

**Files:**
- Modify: `manager/create.go:225-335` (`buildResult`, `build`), `manager/secrets.go:46-105` (`SetSecrets`), `manager/secrets.go:216-230` (`secretRows`)
- Test: `manager/create_test.go`, `manager/secrets_test.go`, `manager/hooks_test.go`

**Interfaces:**
- Consumes: Task 1's `Mounts.SSH`, `Mounts.Stages`, `Mounts.Unnamed`, `Mounts.Mounted()`; Task 2's `BuildRequest.SSH`, `NoCacheStages`; Task 3's `api.Secret.BuildOnly`; Task 4's `SecretsPending`, `SetSecretsPending`.
- Produces: nothing new for later tasks.

- [ ] **Step 1: Write the failing tests**

`manager/create_test.go`: `TestCreateNamedStageMountNoCache` becomes `TestCreateNamedStageMountFiltersItsClosure`: the Dockerfile `FROM ubuntu:24.04 AS priv` mounting `A`, `FROM ubuntu:24.04 AS final`, `COPY --from=priv /x /x` gives a user build ending ` --no-cache-filter=final --no-cache-filter=priv <ctxDir>` with no `--no-cache`; `TestCreatePassesSecretsToTheUserBuild` keeps its unnamed stage and its `--no-cache`; add `TestCreateOffersMountedSSHKey`: secrets `DEPLOY_KEY` and `OTHER`, Dockerfile `FROM ubuntu:24.04 AS s` with `RUN --mount=type=ssh,id=DEPLOY_KEY ssh-add -l`, the user build contains ` --ssh DEPLOY_KEY=<build>/secrets/DEPLOY_KEY ` once and no `--ssh OTHER`, and the row's digest equals `image.SecretsDigest([]string{"DEPLOY_KEY"}, values)`; `TestCreateSSHMountWithoutSecret`: the same Dockerfile and a secret `OTHER` only gives no `--ssh`, ` --no-cache-filter=s ` and an empty digest; `TestCreateBuildOnlySecretReachesOnlyTheBuild`: secrets `A` with `BuildOnly`, `B`, and `K` flagged `SSHKey` holding the key `sshkeytest.Ed25519(t)` returns, the Dockerfile mounting `A`, the user build has `--secret id=A,src=`, `--secret id=B,src=` and `--secret id=K,src=`, `storeRow` secrets hold `B` and `K` with `K`'s `SSHKey` true, the digest is over `A`, and after a start the agent's `Setup` carries `B` and `K`, `K` flagged, with `f.m.Get`'s `Secrets` listing `B` and `K` and `A` nowhere. The removal error of Task 2 surfaces through `build` unchanged, so no manager test is written for it.

`manager/secrets_test.go`: `TestSetSecretsBuildOnlyIgnored`: on a stopped workspace holding the row `A`, `SetSecrets` with the same `A` plus a `K` marked `BuildOnly` returns unchanged true and stores `A` alone. `TestSetSecretsRedeliversWhilePending`, with a `hookAgent` whose `on_secrets` command `reload` succeeds and `fail` exits 1, on the pattern of `TestSetSecretsRunsHook`: on the running workspace with hooks `on_secrets: [fail]`, `SetSecrets` with `TOKEN=t1` fails with `on_secrets 1/1 failed: exit status 1; secrets delivered` and `storeRow(...).SecretsPending` is true; the same call again, values equal, delivers again, one more `Setup` and one more `Exec` recorded, returns unchanged false and the same error, flag still true; switch the hook to `reload` through `UpdateSpec`; the same call delivers, runs `reload`, returns unchanged false and nil, flag false; the same call once more returns unchanged true with no new `Setup`. `TestSetSecretsDeliveryFailureSetsPending`: on the pattern of `TestSetSecretsDeliveryFailureKeepsRows`, the flag is true after the failure. `TestSetSecretsPendingSurvivesStopAndStart`: with the flag set by a failed hook, `Stop`, then `SetSecrets` with the same values stores and returns unchanged false without any `Exec`, flag still true; `startLogged` delivers through `Setup` and the flag is still true; `SetSecrets` with the same values on the running workspace delivers and runs the hook; flag false after success. `TestSetSecretsStoredWhenStopped` and the other 7a and 7b tests keep passing.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./manager -run 'TestCreateNamedStageMountFiltersItsClosure|TestCreateOffersMountedSSHKey|TestCreateSSHMountWithoutSecret|TestCreateBuildOnlySecretReachesOnlyTheBuild|TestSetSecretsBuildOnlyIgnored|TestSetSecretsRedeliversWhilePending|TestSetSecretsDeliveryFailureSetsPending|TestSetSecretsPendingSurvivesStopAndStart'`
Expected: FAIL on the flags, the stored rows and the pending flag.

- [ ] **Step 3: Implement**

`build` passes `NoCache: mounts.Unnamed`, `NoCacheStages: mounts.Stages`, `SSH: mounts.SSH` and digests over `mounts.Mounted()`. `secretRows` checks the whole list and converts the entries without `BuildOnly`, their `SSHKey` kept. `SetSecrets` returns unchanged only when equal and `!w.SecretsPending`; on a running workspace it calls `SetSecretsPending(bg, w.ID, true)` after `ReplaceSecrets` and before `deliver`, and `SetSecretsPending(bg, w.ID, false)` once the delivery and the hook both succeeded, before the final `GetByID`. Update the doc comments of `build`, `SetSecrets` and `secretRows`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./manager`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add manager/create.go manager/secrets.go manager/create_test.go manager/secrets_test.go manager/hooks_test.go
git commit -m "feat(manager): the user build filters the stage closure and offers ssh keys; build-only secrets stop at the build; a pending delivery redelivers"
```

### Task 6: the hook timeout (`manager`)

**Files:**
- Modify: `manager/hooks.go:22-35` (`HookError`), `manager/hooks.go:82-120` (`runHook`), `manager/hooks.go:150-156` (`hooksEqual`)
- Test: `manager/hooks_test.go`, `manager/resize_test.go`

**Interfaces:**
- Consumes: Task 3's `api.Hooks.Timeout`.
- Produces: `HookError{Hook string; Index, Count int; Code int; TimedOut bool; Timeout string}`.

- [ ] **Step 1: Write the failing tests**

`manager/hooks_test.go`: `TestHookErrorText` adds `&HookError{Hook: "on_create", Index: 1, Count: 1, TimedOut: true, Timeout: "10m"}` reading `on_create 1/1: timed out after 10m` and wrapping `ErrHook`. `TestStartHookTimesOut`: a `hookAgent` with `echo one` printing `one\n` and `sleep 300` hanging, hooks `{Timeout: "200ms", OnCreate: [echo one, sleep 300], OnStart: [echo two]}`; `startLogged` returns an error whose text is `on_create 2/2: timed out after 200ms; workspace is running`, `errors.As` a `*HookError` with `TimedOut` true and `Code` 0, `ErrorIs ErrHook`, not `context.DeadlineExceeded`; the log is `hvm: on_create 1/2: echo one\none\nhvm: on_create 2/2: sleep 300\n`; `a.hung` receives `sleep 300` within 10 s; the row is `running`, `CreatePending` true, `LastError` empty; `hooksOf(a.Execs())` is `[on_create, on_create]`, no `on_start`. `TestStartHookTimeoutUnderCancel`: hooks `{Timeout: "10s", OnCreate: [sleep 300]}`, cancel the start's context 100 ms after the `Exec` is recorded as `TestStartHookInterrupted` does: the error contains `on_create 1/1 interrupted` and wraps `context.Canceled`. `TestSetSecretsHookTimesOut`: hooks `{Timeout: "200ms", OnSecrets: [sleep 300]}`, a running workspace, `SetSecrets` with a new value fails with `on_secrets 1/1: timed out after 200ms; secrets delivered`, wraps `ErrHook`, and `SecretsPending` is true. `manager/resize_test.go`: a resize changing only `Hooks.Timeout` is applied and `resizeChanges` reports `hooks`; extend the existing hooks resize test or add `TestResizeTimeoutIsAHooksChange`.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./manager -run 'TestHookErrorText|TestStartHookTimesOut|TestStartHookTimeoutUnderCancel|TestSetSecretsHookTimesOut|TestResizeTimeoutIsAHooksChange'`
Expected: FAIL to compile on `TimedOut`.

- [ ] **Step 3: Implement**

`HookError.Error` returns the timed-out text when `TimedOut`. `runHook` parses the limit once before the loop and, per command, derives `cctx` with `context.WithTimeout` when the limit is positive, cancelled after the `Exec`; its switch checks `ctx.Err() != nil` first for `hookInterrupted`, then `cctx.Err() != nil` for `&HookError{..., TimedOut: true, Timeout: w.Hooks.Timeout}`, then the existing cases. `hooksEqual` compares `Timeout` too. Update `runHook`'s doc comment.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./manager`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add manager/hooks.go manager/hooks_test.go manager/resize_test.go
git commit -m "feat(manager): hooks.timeout ends a hook command and fails the hook as timed out"
```

### Task 7: orphan data disk and one write for rebuild and restore (`manager`)

**Files:**
- Modify: `manager/rebuild.go:82-135`, `manager/restore.go:60-82`
- Test: `manager/rebuild_test.go`, `manager/restore_test.go`

**Interfaces:**
- Consumes: Task 4's `SpecUpdate.CreatePending *bool`.

- [ ] **Step 1: Write the failing tests**

`manager/rebuild_test.go`: `TestRebuildRemovesOrphanDataDisk`: a workspace created without `data`, a file written at `<f.data>/vms/<id>/data.ext4`, `captureLog`, `Rebuild` without `data` succeeds, the file is gone, the log holds `msg="removed orphan data disk" workspace=<id>`; `TestRebuildWithoutOrphanLogsNothing`: the same rebuild with no file logs no such line; `TestRebuildReplacesRootKeepsDataAndGrowsIt` gains a `captureLog` and asserts no `removed orphan data disk` line for a row with a disk; `TestRebuildOrphanRemovalFailure`: make `<id>/data.ext4` a non-empty directory, `Rebuild` fails with an error whose text starts `remove orphan data disk: ` and the build never ran, `f.r.calls()` holding no `docker buildx build`. `TestRebuildStoresHooksAndSetsCreatePending` and `TestRestoreTakesHooksAndCreatePending` keep passing and are the behaviour tests for the one-statement write; the reviewer confirms the two `SetCreatePending` calls are gone from `Rebuild` and `Restore`, since the store exposes no statement count.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./manager -run 'TestRebuildRemovesOrphanDataDisk|TestRebuildWithoutOrphanLogsNothing|TestRebuildOrphanRemovalFailure'`
Expected: FAIL: the file stays and no line is logged.

- [ ] **Step 3: Implement**

In `Rebuild`, before the build and after `planUpdate`: when `!hasData(w)`, `os.Remove(data)`; `fs.ErrNotExist` is nothing, another error returns `fmt.Errorf("remove orphan data disk: %w", err)`, success logs `slog.Info("removed orphan data disk", "workspace", w.ID)`. In the commit closure, `u.CreatePending` points at `true` and the `SetCreatePending` call goes; in `Restore`, `u.CreatePending` points at `sn.CreatePending` and that `SetCreatePending` call goes. Update both doc comments.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./manager`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add manager/rebuild.go manager/restore.go manager/rebuild_test.go manager/restore_test.go
git commit -m "fix(manager): a rebuild removes an orphan data disk; rebuild and restore write create_pending in their spec update"
```

### Task 8: the agent protocol on the row and `rebuild: agent outdated` (`manager`)

**Files:**
- Modify: `manager/create.go:76-83`, `manager/rebuild.go:112-116`, `manager/rebuild.go:170-220` (`planUpdate`, `specUpdateOf`), `manager/snapshot.go:113-141`, `manager/clone.go:44-62`, `manager/restore.go:62-68`, `manager/start.go:132-140`, `manager/manager.go:204-217` (`toAPI`), `manager/plan.go:77-93`
- Test: `manager/create_test.go`, `manager/rebuild_test.go`, `manager/snapshot_test.go`, `manager/clone_test.go`, `manager/restore_test.go`, `manager/start_test.go`, `manager/plan_test.go`

**Interfaces:**
- Consumes: Task 4's `AgentProtocol` fields and `SetAgentProtocol`; `guest.ProtocolError.Protocol`; `wire.Protocol`.

- [ ] **Step 1: Write the failing tests**

`TestCreateStoresAgentProtocol`: after `f.create` the row's `AgentProtocol` is `wire.Protocol` and `f.m.Get`'s `AgentProtocol` too. `TestRebuildStoresAgentProtocol`: set the row to 7 through `SpecUpdateOf`, `Rebuild` writes `wire.Protocol`; `TestRebuildFailedBuildKeepsAgentProtocol`: set 7, a failed build leaves 7. `TestTakeSnapshotCarriesAgentProtocol`, `TestCloneCarriesAgentProtocol`, `TestRestoreCarriesAgentProtocol`: a row at 7 snapshots 7, a clone of it reads 7, a restore of it onto a row at `wire.Protocol` reads 7; and a snapshot at 0 restored writes 0. `TestStartFailsAtOnceOnProtocolMismatch` adds: the row's `AgentProtocol` is 7 after the refused start. `TestPlan` adds cases through a `setup` writing `row.AgentProtocol`: `agent outdated` with 7 on a stopped row planning `[rebuild: agent outdated, start]`; the same running planning `[stop: workspace is running, rebuild: agent outdated, start]`; `agent outdated after image unknown` with 7 and an empty row digest planning `image unknown`; `agent outdated before build context changed` with 7 and a request digest `sha256:other` planning `agent outdated`; `unknown protocol plans nothing` with 0 and nothing else changed planning `[]` on a stopped row with `noStart`. `toAPI`'s field is covered by the create test.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./manager -run 'AgentProtocol|TestStartFailsAtOnceOnProtocolMismatch|TestPlan'`
Expected: FAIL: 0 stored everywhere and no `agent outdated` reason.

- [ ] **Step 3: Implement**

`Create` sets `w.AgentProtocol = wire.Protocol` beside the digests before `specUpdateOf(w)`; `Rebuild` sets `u.AgentProtocol = wire.Protocol` beside `u.BuildSecretsDigest`; `planUpdate` and `specUpdateOf` carry `w.AgentProtocol`; `reserveLabel`, `Clone`'s row and `Restore`'s `u` carry it from the source; `Start`'s failure branch, before `cleanup`, does `var pe *guest.ProtocolError; if errors.As(err, &pe) { err = errors.Join(err, m.st.SetAgentProtocol(bg, w.ID, pe.Protocol)) }` so a store failure is reported with the refusal; `toAPI` copies it; `Plan`'s switch gains `case w.AgentProtocol != 0 && w.AgentProtocol != wire.Protocol: rebuild = "agent outdated"` between `image unknown` and `build context changed`. Update `Plan`'s doc comment with the new reason and the 0 rule.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./manager ./daemon`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add manager/create.go manager/rebuild.go manager/snapshot.go manager/clone.go manager/restore.go manager/start.go manager/manager.go manager/plan.go manager/create_test.go manager/rebuild_test.go manager/snapshot_test.go manager/clone_test.go manager/restore_test.go manager/start_test.go manager/plan_test.go
git commit -m "feat(manager): hvmd records the agent protocol a workspace was built with and Plan rebuilds an outdated one"
```

### Task 9: the CLI: `--check` without hvmd, 130 through a context, ssh ids in the digest, build-only entries left out (`cmd/hvm`)

**Files:**
- Modify: `cmd/hvm/main.go:166-193` (`run`), `cmd/hvm/secrets.go:22-50` (`secretsCmd`, `checkCmd`), `cmd/hvm/apply.go:45-70` (the digest and the plan request), `cmd/hvm/apply.go:117-121` (the secrets step), `cmd/hvm/apply.go:136-146` (the step loop)
- Test: `cmd/hvm/secrets_test.go`, `cmd/hvm/apply_test.go`, `cmd/hvm/endpoint_test.go`, `cmd/hvm/ssh_test.go:195`

**Interfaces:**
- Consumes: Task 1's `Mounts.Mounted()`; Task 3's `api.Secret.BuildOnly`; `interrupted(ctx, remote, tty bool) bool` in `cmd/hvm/commands.go:453`; `client.Client.Remote`.

- [ ] **Step 1: Write the failing tests**

`cmd/hvm/secrets_test.go`: `TestSecretsCheckIgnoresContext`: with `remoteEnv`, no contexts file, `run(ctx, []string{"--context", "nosuch", "secrets", "--check", "-f", <hvm.yaml>}, ...)` exits 0 printing the table with `NAME` and nothing on stderr, and the same with `HVM_CONTEXT=nosuch` in the environment and no flag; the same arguments without `--check` exit 1 with a non-empty stderr, proving the endpoint failed. `TestSecretsCheckUsage`: `secrets --check --bogus` exits 2 and prints the usage once. `TestSecretsLeavesBuildOnlyOut`: a YAML with `A` and `K` where `K` is `build_only: true` with `file: k` next to it, `hvm secrets` sends `A` alone; `--check` on the same YAML lists both names. `TestSecretsInterruptAfterLostStreamExits130` on the pattern of `TestExecInterruptAfterLostStreamExits130`: a secrets handler that hijacks and closes the connection after one log line then cancels 50 ms later, through `fakeSSH(t, "relay", sock)` and `writeContexts`, exits 130 with the log line on stdout and nothing on stderr. `cmd/hvm/apply_test.go`: `TestApplyInterruptAfterLostStreamExits130`: the `lost connection` case of `TestApplyStopsAtFailedStep` through the fake ssh with the cancel 50 ms after the hijack exits 130 with nothing on stderr; `TestApplySendsBuildSecretsDigest` adds a Dockerfile with `RUN --mount=type=ssh,id=TOKEN ssh-add -l` and asserts the digest equals `image.SecretsDigest([]string{"TOKEN"}, ...)`; `TestApplyLeavesBuildOnlyOut`: a YAML with `TOKEN`, a `work_key` flagged `ssh_key: true` whose `file:` names an ed25519 key from `sshkeytest` written beside the YAML, and a `build_only` `K`, the plan request's `Spec.Secrets` holds `TOKEN` and `work_key` with no values and `work_key`'s `SSHKey` true, the `secrets` step sends those two with their values and flags, and the `create` step's body carries all three. `cmd/hvm/ssh_test.go:195`: replace the `slices.Index(rec.argv, "-l")-3` offset with a search for the `IdentityFile=` argument.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./cmd/hvm -run 'TestSecretsCheckIgnoresContext|TestSecretsCheckUsage|TestSecretsLeavesBuildOnlyOut|TestSecretsInterruptAfterLostStreamExits130|TestApplyInterruptAfterLostStreamExits130|TestApplySendsBuildSecretsDigest|TestApplyLeavesBuildOnlyOut'`
Expected: FAIL: `--context nosuch` exits 1, 125 instead of 130, build-only entries sent.

- [ ] **Step 3: Implement**

`run` calls `checkCmd` when `fs.Arg(0) == "secrets"`, before the `warn` and `resolve` lines, returning `exitCode(err, stderr)` when handled; the comment above `dial-stdio` names `secrets --check` as the third command that skips the endpoint. `secretsCmd` sends `runtimeSecrets(list)` and decides 130 with `interrupted(ctx, ep.client.Remote, false)`. `apply` digests over `image.SecretMounts(b).Mounted()`, sets `req.Spec.Secrets` from `runtimeSecrets(cs.Secrets)` stripped of values, sends `runtimeSecrets(cs.Secrets)` in the secrets step, and its loop replaces `ctx.Err() != nil` with `interrupted(ctx, ep.client.Remote, false)`. Update the doc comments of `apply`, `secretsCmd` and `run`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./cmd/hvm`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/hvm/main.go cmd/hvm/secrets.go cmd/hvm/apply.go cmd/hvm/secrets_test.go cmd/hvm/apply_test.go cmd/hvm/endpoint_test.go cmd/hvm/ssh_test.go
git commit -m "feat(cli): hvm secrets --check needs no endpoint, a remote Ctrl-C exits 130 from apply and secrets, the digest covers ssh ids and build-only entries stay out of the secrets step"
```

### Task 10: the 7e review leftovers (`agent`, `internal/sshkey`, `secrets`, `agent/wire`, tests, docs)

The items the 7e task reviews and final review set aside, listed in `docs/ROADMAP.md` under the 7e section's "Deferred to 7d from the 7e reviews"; read that list first, it is the requirement, and this task says how each item closes. The schema-version literals of `store_test.go` closed in Task 4.

**Files:**
- Modify: `agent/sshagent.go` (`Keyring` doc, `Load`, `Close` doc, `up`), `agent/secrets.go` (`SecretWriter` doc), `agent/export_test.go` (`NewRunSecrets` doc)
- Modify: `internal/sshkey/sshkey.go` (`ParsePrivate` doc), `internal/sshkey/sshkeytest/keys.go` (`Ed25519`'s result name)
- Modify: `secrets/secrets.go` (`Check`)
- Modify: `agent/wire/wire.go:192` (the `Secret` doc's key wording), `spec/secrets.go:181` (the same)
- Test: `agent/sshagent_test.go`, `agent/secrets_test.go`, `image/builder_test.go`, `image/provision_test.go`, `internal/sshkey/sshkey_test.go`, `secrets/secrets_test.go`, `agent/wire/wire_test.go`, `manager/secrets_test.go`, `manager/snapshot_test.go`
- Modify: `README.md` (the `ssh_key` passage of `Secrets`, its `--check` sentence and the known limitation), `skills/hvm/SKILL.md:97,134`, `skills/hvm/reference.md:79`, `examples/ubuntu/hvm.yaml:109`, `examples/almalinux/hvm.yaml:109`, `docs/superpowers/specs/2026-10-21-phase7a-hooks-and-runtime-extras-design.md:22`

**Interfaces:**
- Consumes: `agent.NewKeyring(dir, chown)`, `agent.NewRunSecrets(..., keys)`, `image.SecretsProfile`, `sshkeytest.Ed25519`, `sshkeytest.Encrypted`, `secrets.MaxValue`.
- Produces: nothing new; no exported signature changes.

- [ ] **Step 1: Write the failing tests**

`agent/sshagent_test.go`, with the helpers already there:

- `TestKeyringFailedChownLeavesNoSocket`: a chown func that fails with `errors.New("boom")` on its third call, the directory's final chown, and records like `chownRecorder` otherwise; `Load` of one key returns an error containing `boom`; neither `k.Socket()` nor `<Dir>/.agent.sock.tmp` exists; a second `Load` with the same keys, the chown now succeeding, returns nil and `dialAgent(t, k.Socket()).List()` has one key.
- `TestKeyringRemovesLeftoverTmp`: a regular file written at `<Dir>/.agent.sock.tmp` before the first `Load`; `Load` returns nil, the tmp path is gone and the socket serves the key.
- `TestKeyringReupsMissingSocket`: `Load`, `os.Remove(k.Socket())`, `Load` again with the same keys returns nil and a fresh `dialAgent` lists the key; the same with a regular file written at `k.Socket()` between the loads.
- `TestKeyringRechownsOnLoad`: `Load` as `2001, 3001` then as `2002, 3002`; the recorder ends with `{agent.sock 2002 3002}` and `{<Dir> 2002 3002}` as its last two entries, in that order, and holds no second `.agent.sock.tmp` entry, so the socket was not rebound.

`agent/secrets_test.go`: extend `TestWriteSecretsRefusesBadKey` with a third act after the two refusals: a good set, `A` and `K` holding `sshkeytest.Ed25519(t)`'s key flagged, is written and its key listed through `dialAgent`; then the bad set, `K` as `x`, is refused with `secret K: not an openssh private key`; `secrets/K` still reads the good key, `env` still holds the socket line, and `dialAgent(t, k.Socket()).List()` still has one key with comment `K`.

`image/provision_test.go`: `TestSecretsProfileSocketPrecedence` gains, after the loop, `t.Run("exported to children", ...)` with the first case's env file and `SSH_AUTH_SOCK=/tmp-fwd/agent.1`, skipping when `printenv` is not on the path, running `printenv SSH_AUTH_SOCK SSH_AUTH_SOCK_FORWARDED` through the same `sh -c '. script; ...'` and expecting `/run/hvm/ssh/agent.sock\n/tmp-fwd/agent.1\n`, so a child process sees both. `image/builder_test.go`: the `"hvm-secrets.sh"` row of `TestBuildWritesKeyFiles` at line 209 expects `string(image.SecretsProfile)` with mode `0o644` instead of the literal.

`internal/sshkey/sshkey_test.go`: `TestParsePrivate` becomes six subtests through `t.Run`: `ed25519`, `rsa`, `no trailing newline`, `crlf`, `passphrase` and `not a key`, with the assertions it has now.

`secrets/secrets_test.go`: `TestCheckOversizedKeyReportsSize`: a flagged secret `K` whose value is `MaxValue+1` bytes of `x` gives exactly one error, `secret K: 65 KiB is over the 64 KiB limit`, and no `not an openssh private key`. `Report` does not change: `hvm secrets --check` reports whether a source resolves and not the size limits, as the README says, and no private key is over 64 KiB, so `not an openssh private key` for an oversized flagged value is the truth.

`agent/wire/wire_test.go`: `TestProtocolEightFields` becomes `TestProtocolFields`, its comment saying it pins the fields protocols 8 and 9 added and the protocol number, with a new row `Secret{Name: "k", Value: []byte("v"), SSHKey: true}` marshalling to `{"name":"k","export":false,"value":"dg==","ssh_key":true}` and its zero form without the key.

`manager/secrets_test.go`: `TestCreateRefusesBadSSHKey` also asserts `f.r.calls()` holds no `docker buildx build`, so the refusal comes before the build, and a second act with `sshkeytest.Encrypted(t)` as the value is refused with `secret K: key has a passphrase; decrypt it with a command source or ssh-keygen -p on a copy`. One-line doc comments on `TestStartCarriesSSHKey`, `TestCreateRefusesBadSSHKey` and `manager/snapshot_test.go`'s `TestSnapshotCarriesSSHKey`.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./agent -run 'TestKeyring|TestWriteSecretsRefusesBadKey' && go test ./secrets -run 'Oversized' && go test ./agent/wire ./image ./internal/sshkey ./manager -run 'TestProtocolFields|TestSecretsProfileSocketPrecedence|TestParsePrivate|TestCreateRefusesBadSSHKey'`
Expected: FAIL: the socket left after the failed chown, the missing socket not re-upped, the second owner not applied, `Check` reporting the parse error for the oversized key, `TestProtocolFields` undefined.

- [ ] **Step 3: Implement**

`agent/sshagent.go`: `up` remembers whether the rename happened and, on the error path, removes `k.Socket()` as well as `tmp` when it did, so a failed final chown leaves no socket nobody listens on. `Load` with `k.listener != nil` does `fi, err := os.Lstat(k.Socket())`; when `err != nil` or `fi.Mode()&fs.ModeSocket == 0` it calls `k.closeListener()` and `k.up(uid, gid)`; otherwise it chowns the socket then the directory to `uid, gid` through the same `chown` as `up`, every error wrapped `ssh agent: %w`. The `Keyring.Dir` doc says `Close` leaves the socket and the directory in place, and `Close`'s doc says so too. `agent/secrets.go`: the `SecretWriter` doc lists `"secret K: key has a passphrase; decrypt it with a command source or ssh-keygen -p on a copy"` after the not-a-key text. `agent/export_test.go`: the `NewRunSecrets` doc warns that a test must never pass a flagged key with nil keys, since the package keyring's directory is fixed by the first root it sees and would then point into one test's temporary directory for the whole binary.

`internal/sshkey`: `ParsePrivate`'s doc reads `parses value as an unencrypted private key, OpenSSH or PEM, returning the key ssh.ParseRawPrivateKey returns; the error names the OpenSSH form, since that is what ssh-keygen writes`; `ErrNotKey` is returned as it is, by the decision in the plan header. `sshkeytest.Ed25519` names its first result `private`, not `pem`.

`secrets/secrets.go`: `Check` moves the per-value size check before the `SSHKey` parse and skips the parse when the size failed, so an oversized value gets one error. The `Check` doc and the `spec.Secret` and `wire.Secret` docs say `an unencrypted private key, OpenSSH or PEM`.

Docs: README's `ssh_key` passage renames its example `work_key` in the YAML block and in the two error lines below it, so the `git_ssh_key` of the `path` example above is not reused; its sentence `The value must be an unencrypted OpenSSH private key.` becomes `The value must be an unencrypted private key, OpenSSH or PEM, as ssh-keygen writes it.`, and the known limitation and the `--check` sentence at line 531 follow; the paragraph on the forwarded socket gains, after `SSH_AUTH_SOCK=$SSH_AUTH_SOCK_FORWARDED git push`, the sentence `When the workspace's key is not the one a host wants, a login has no working key under SSH_AUTH_SOCK for that host and reaches it the same way.` `skills/hvm/SKILL.md` line 97's comment reads `unencrypted private key, OpenSSH or PEM`, and the `Check secrets resolve` row at line 134 ends `; a flagged ssh_key value that is not a key is missing: <reason> and exits 1 even when optional`. `skills/hvm/reference.md:79` and both example YAMLs' `ssh_key` comment say `OpenSSH or PEM`. The 7a spec's bullet at line 22 gains `Amended in 7e: hooks and hvm exec get the in-guest agent for the keys the workspace holds under ssh_key, never the laptop's; see 2026-11-02-phase7e-in-guest-ssh-agent-design.md.` with the file name in backticks.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./agent/... ./image ./internal/sshkey/... ./secrets ./manager ./spec`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add agent/sshagent.go agent/secrets.go agent/export_test.go agent/sshagent_test.go agent/secrets_test.go agent/wire/wire.go agent/wire/wire_test.go image/builder_test.go image/provision_test.go internal/sshkey/sshkey.go internal/sshkey/sshkey_test.go internal/sshkey/sshkeytest/keys.go secrets/secrets.go secrets/secrets_test.go spec/secrets.go manager/secrets_test.go manager/snapshot_test.go README.md skills/hvm/SKILL.md skills/hvm/reference.md examples/ubuntu/hvm.yaml examples/almalinux/hvm.yaml docs/superpowers/specs/2026-10-21-phase7a-hooks-and-runtime-extras-design.md
git commit -m "fix(agent,secrets,sshkey): the 7e review leftovers: up leaves no dead socket, Load re-checks the socket and its owner, size before parse, test and doc polish"
```

### Task 11: documentation, skill, examples, spec amendments, roadmap and smoke checks 81 to 88

**Files:**
- Modify: `README.md` (the `Apply` reason list, `Hooks`, `Secrets`, `Build secrets` and `Known limitations` sections), `CLAUDE.md` (the `Create` paragraph and the `Guest sessions` sentence on `hvm forward`), `skills/hvm/SKILL.md` (rows 123, 132 to 138, line 196), `skills/hvm/reference.md` (lines 63 to 110), `examples/ubuntu/Dockerfile.hvm:10-20`, `examples/almalinux/Dockerfile.hvm` (the same block), `docs/superpowers/specs/2026-10-22-phase7c-build-secrets-design.md:18,27,33,35`, `docs/superpowers/specs/2026-10-22-phase7b-apply-design.md:19,82`, `docs/superpowers/specs/2026-10-22-phase7d-consolidation-design.md` (the `build_only` conflict bullet of `Secrets`), `docs/ROADMAP.md` (status table, the 7c and 7e sections' deferred lists, new sections), `docs/SMOKE-CHECKS.md` (append)

- [ ] **Step 1: README**

Build secrets: replace the whole-build paragraph with the closure rule in the user's terms: hvmd passes `--no-cache-filter` for every stage that mounts a secret and every stage that copies from one, directly or through another stage, through `FROM`, `COPY --from` or a `from=` mount option, so the named-stage pattern keeps unrelated stages cached again; a stage of the closure without a name, or a `FROM`, `COPY --from` or `from=` with a variable in it outside the closure, falls back to `--no-cache` for the whole build. Add an ssh mount example: a `file:` secret `DEPLOY_KEY` holding a private key, `RUN --mount=type=ssh,id=DEPLOY_KEY git clone git@github.com:org/repo /repo`, hvmd passing `--ssh DEPLOY_KEY=FILE` only for the ids the Dockerfile mounts, a secret that is not a key failing the build with `failed to parse DEPLOY_KEY: ssh: no key found`, `required=true` without a secret failing with `unset ssh forward key DEPLOY_KEY`, a rotated key planning `rebuild: build secret changed`. Add `build_only`: the entry's value goes to the build and nowhere else, never stored by hvmd, never in the guest or `hvm inspect`, left out of `hvm secrets` and the plan's `secrets: N declared`, reported by `--check`, resolved on every `hvm create`, `hvm rebuild` and `hvm apply`, and refused with `export`, `path`, `owner` or `mode`. Secrets: the `build_only` key in the YAML example and its paragraph. Hooks: the `timeout` key in the example and a paragraph replacing `A hook has no timeout:` with the per-command limit, `hvm: on_create 1/1: timed out after 10m` and exit 1, the workspace running, `on_create` pending, absent meaning no limit as before. `hvm secrets` paragraph: a failed delivery or `on_secrets` hook is remembered, so the same `hvm secrets` again redelivers and runs the hook instead of printing `unchanged`. Apply reason list: `agent outdated`, when hvmd's agent is newer than the one the workspace was built with, between `image unknown` and `build context changed`; `hvm inspect` shows `agent_protocol`. Known limitations: drop the whole-build sentence if any, replace `it does not notice an hvmd upgrade whose agent needs a rebuild` with the new reason's limit, that a workspace built before 7d plans it only after a start refused the agent once, replace the orphan `data.ext4` item with the rebuild now removing it, and add that a `build_only` secret must resolve on every build, so its source must be present wherever `hvm apply` runs. `hvm ssh` paragraph: `hvm forward` runs `ssh -N`, which opens no session, so the forwarded agent reaches nothing there; the option is kept for symmetry.

- [ ] **Step 2: CLAUDE.md, skill, examples**

CLAUDE.md `Create` paragraph: the user build gets `--no-cache-filter` for the stages that mount a secret or an ssh key and the stages depending on them, `--no-cache` when that closure holds an unnamed stage or an unresolvable reference, `--ssh NAME=FILE` for every mounted ssh id that has a secret, the digest over secret and ssh ids, and `build_only` secrets never reaching `store`; `Guest sessions`: `hvm forward` passes the option though its `ssh -N` opens no session; `Start` runs hooks under `hooks.timeout` when set; hvmd records `agent_protocol` and `Plan` gives `agent outdated`. `skills/hvm/SKILL.md`: row 123 adds `agent_protocol`; row 133 says a failed delivery or hook makes the next identical `hvm secrets` redeliver; row 137 states the closure rule and that unrelated stages stay cached; new rows `Private key the Dockerfile build needs` with the `file:` secret and `--mount=type=ssh,id=NAME`, and `Secret only the build needs` with `build_only: true`; row 138 adds `rebuild: agent outdated`; a hooks row or the YAML block at line 66 shows `timeout: 10m`; line 196 reads `the plan never carries values, so it always lists the declared secrets, and values hvmd already holds change nothing`. `skills/hvm/reference.md`: lines 63 to 67 state the closure rule, lines 90 to 95 drop `no timeout` for `a timeout only when hooks.timeout is set`, line 105's reason list gains `agent outdated`. Both example Dockerfiles' comment block: unrelated stages stay cached, only the stages that mount a secret and the stages that copy from them run again; an ssh mount line `#   RUN --mount=type=ssh,id=DEPLOY_KEY git clone git@github.com:org/repo /repo` with one sentence.

- [ ] **Step 3: spec amendments and roadmap**

7c spec: `Amended in 7d:` on line 18, the whole-build rule replaced by the stage closure with `--no-cache-filter` per stage and `--no-cache` when the closure holds an unnamed stage or an unresolvable reference, probed on 2026-10-22; on line 27, the one-pair unquoting replaced by BuildKit's removal of every unescaped quote and the split on every Unicode space; on lines 33 and 35, `NoCacheStages` and `--no-cache-filter` restored beside `--ssh`. 7b spec: `Amended in 7d:` on line 19 and line 82, `unchanged` holds only while no delivery or `on_secrets` hook is pending on the row. 7d spec: `Amended in 7d:` on the `build_only` conflict bullet of `Secrets`, `ssh_key` joining the refused keys and the message reading `secrets[i]: build_only takes no export, path, owner, mode or ssh_key`, since a build-only value never reaches the guest's keyring. Roadmap: status row `7d | Consolidation after 7c and 7e: stage-closure cache filter, ssh mounts, build-only secrets, hook timeout, redelivery after a failed hook, orphan data disk, agent protocol on the row, --check without hvmd, 130 through a context, the 7e review leftovers | Done <merge date>` after the 7e row and before the `5` row, and the row `7f | hvm validate, hvm init, presets and a Dockerfile lint; the laptop's agent relayed into hvm exec and hooks; one lock across every hvm apply step | Not started`; in the 7c section's `Deferred to later` list mark each item 7d closes with `Done in 7d; see 7d below.` and the 7f item with `See 7f below.`; in the 7e section mark the `7d, the consolidation` bullet of `Deferred to later` with `Done; see 7d below.`, the relay bullet with `See 7f below.`, and each bullet under `Deferred to 7d from the 7e reviews` with `Done in 7d.`, or with the sentence Task 10 ruled where an item closed by a decision rather than a change, the `ParsePrivate` wrapping among them; a `### 7d: consolidation after 7c and 7e` section after the 7e section, on the 7c section's pattern, naming the spec and plan, what shipped with smoke checks 81 to 88, decided during design from the spec's `Decisions carried in`, decided during implementation with the `ssh_key` and `build_only` conflict and the `Load` re-check, and deferred to 7f; a `### 7f: validate, init, presets and lint` section with its scope and why it waits, from the spec's `Out of scope` and the 7e section's relay and apply-lock items.

- [ ] **Step 4: smoke checks 81 to 88**

Append after check 80, every command run on `demo` only:

81. From the repository root, `hvm rm --force demo` if it exists, `rm -rf /tmp/hvm-build && cp -r examples/ubuntu /tmp/hvm-build && cd /tmp/hvm-build`, then `printf 'FROM ubuntu:24.04 AS builder\nRUN echo built > /built\nFROM ubuntu:24.04 AS tokens\nRUN --mount=type=secret,id=GITHUB_TOKEN,required=true wc -c < /run/secrets/GITHUB_TOKEN > /token-length\n' | cat - Dockerfile.hvm > D && mv D Dockerfile.hvm`, `sed -i 's/^FROM ubuntu:24.04$/FROM ubuntu:24.04 AS final/' Dockerfile.hvm` and `printf 'COPY --from=builder /built /built\nCOPY --from=tokens /token-length /token-length\n' >> Dockerfile.hvm`. `GITHUB_TOKEN=hvm-token-7d hvm create -f hvm.yaml` streams the build and prints `created demo (<id>)`; `hvm start demo` and `hvm exec demo -- cat /token-length` prints `12`. `hvm stop demo && GITHUB_TOKEN=hvm-token-7d hvm rebuild -f hvm.yaml` streams a build in which the `builder` stage's `RUN echo built` prints `CACHED` while the `tokens` stage's `RUN` and the `final` stage's steps run again, and prints `rebuilt demo (<id>)`. `GITHUB_TOKEN=hvm-token-7d-rotated hvm apply -f hvm.yaml` plans `rebuild: build secret changed` and `start`, and `hvm exec demo -- cat /token-length` prints `20`; `GITHUB_TOKEN=hvm-token-7d hvm apply -f hvm.yaml` plans the same and the file prints `12` again.
82. `rm -f /tmp/hvm-deploy-key* && ssh-keygen -q -t ed25519 -N '' -f /tmp/hvm-deploy-key`, `printf '  - name: DEPLOY_KEY\n    file: /tmp/hvm-deploy-key\n' >> hvm.yaml`, `sed -i 's|^RUN --mount=type=secret,id=GITHUB_TOKEN,required=true \(.*\)$|RUN --mount=type=secret,id=GITHUB_TOKEN,required=true \1\nRUN apt-get update \&\& apt-get install -y --no-install-recommends openssh-client\nRUN --mount=type=ssh,id=DEPLOY_KEY,required=true ssh-add -l > /deploy-fingerprint|' Dockerfile.hvm` and `echo 'COPY --from=tokens /deploy-fingerprint /deploy-fingerprint' >> Dockerfile.hvm`. `GITHUB_TOKEN=hvm-token-7d hvm apply -f hvm.yaml` plans `rebuild: build context changed`, the build passes, and `hvm exec demo -- cat /deploy-fingerprint` prints one line whose `SHA256:` fingerprint equals the one `ssh-keygen -lf /tmp/hvm-deploy-key.pub` prints; `hvm exec demo -- grep -rlF "$(sed -n 5p /tmp/hvm-deploy-key)" /etc /usr /srv /root /home /var /opt`, the line of the key that holds its private half, since line 2 of every ed25519 key is the same, prints nothing and exits 1; `hvm exec demo -- cat /run/hvm/secrets/DEPLOY_KEY` prints the key, since the entry is not yet `build_only`.
83. `sed -i 's|^    file: /tmp/hvm-deploy-key$|    file: /tmp/hvm-deploy-key\n    build_only: true|' hvm.yaml`, GNU sed turning the `\n` into a line break. `GITHUB_TOKEN=hvm-token-7d hvm apply -f hvm.yaml` plans and runs `secrets: 1 declared` alone, printing `secrets of demo updated` and `delivered`; `hvm exec demo -- test -e /run/hvm/secrets/DEPLOY_KEY` exits 1 and `hvm inspect demo` lists `GITHUB_TOKEN` alone under `secrets`. `rm -f /tmp/hvm-deploy-key* && ssh-keygen -q -t ed25519 -N '' -f /tmp/hvm-deploy-key`, then `GITHUB_TOKEN=hvm-token-7d hvm apply --dry-run -f hvm.yaml` plans `rebuild: build secret changed`, and `GITHUB_TOKEN=hvm-token-7d hvm apply -f hvm.yaml` rebuilds, `hvm exec demo -- cat /deploy-fingerprint` printing the new key's fingerprint. `GITHUB_TOKEN=hvm-token-7d hvm secrets --check -f hvm.yaml` lists both names as `ok`.
84. `printf 'hooks:\n  timeout: 2s\n  on_start:\n    - sleep 30\n' >> hvm.yaml`, then `GITHUB_TOKEN=hvm-token-7d hvm apply --no-start -f hvm.yaml` plans `stop: workspace is running` and `resize: hooks` and runs them. `hvm start demo` prints `hvm: on_start 1/1: sleep 30`, then `hvm: on_start 1/1: timed out after 2s; workspace is running` on stderr and exits 1 within a few seconds; `hvm ls` shows `demo running`; `hvm inspect demo` shows `"timeout": "2s"` under `hooks`.
85. `sed -i 's|^  on_start:$|  on_secrets:|; s|^    - sleep 30$|    - test -f /tmp/ok|; /^  timeout: 2s$/d' hvm.yaml`, then `GITHUB_TOKEN=hvm-token-7d hvm apply -f hvm.yaml` plans `stop`, `resize: hooks` and `start` and runs them. `GITHUB_TOKEN=hvm-token-7d-rotated hvm secrets -f hvm.yaml` prints `hvm: on_secrets 1/1: test -f /tmp/ok` and `hvm: on_secrets 1/1 failed: exit status 1; secrets delivered`, exit 1. `hvm exec demo -- touch /tmp/ok`, then the same `GITHUB_TOKEN=hvm-token-7d-rotated hvm secrets -f hvm.yaml` prints the marker line, `secrets of demo updated` and `delivered`, exit 0, instead of `unchanged`; a third run prints `secrets of demo unchanged`.
86. `hvm stop demo`, `ID=$(hvm inspect demo | sed -n 's/.*"id": "\([0-9a-f]*\)".*/\1/p')`, `sudo touch /var/lib/hvm/vms/$ID/data.ext4`, then `GITHUB_TOKEN=hvm-token-7d-rotated hvm apply -f hvm.yaml` plans `rebuild: build secret changed` and `start`, the plan naming no data disk; after it `sudo test ! -e /var/lib/hvm/vms/$ID/data.ext4` succeeds and `journalctl -u hvmd --since '-5 min' | grep 'removed orphan data disk'` shows one line with `workspace=$ID`.
87. `GITHUB_TOKEN=x hvm --context nosuch secrets --check -f hvm.yaml` prints the `NAME SOURCE STATUS` table with both names `ok` and exits 0, and `HVM_CONTEXT=nosuch GITHUB_TOKEN=x hvm secrets --check -f hvm.yaml` does the same, while `hvm --context nosuch ls` exits 1 with an error naming `nosuch`.
88. `hvm inspect demo` shows `"agent_protocol": 9`. `sed -i 's|^RUN --mount=type=secret,id=GITHUB_TOKEN,required=true |RUN --mount="type=secret,id=GITHUB_TOKEN,required=true" |' Dockerfile.hvm`, then `GITHUB_TOKEN=hvm-token-7d hvm apply -f hvm.yaml` plans `rebuild: build context changed` and `hvm exec demo -- cat /token-length` prints `12`; `GITHUB_TOKEN=hvm-token-7d-rotated hvm apply --dry-run -f hvm.yaml` plans `rebuild: build secret changed`, so the quoted mount was read, and `GITHUB_TOKEN=hvm-token-7d-rotated hvm apply -f hvm.yaml` leaves `/token-length` at `20`.

- [ ] **Step 5: Verify and commit**

Run: `go test ./spec ./scripts && ! grep -rn "$(printf '\342\200\224')" README.md CLAUDE.md docs skills examples`
Expected: PASS and no em-dash.

```bash
git add README.md CLAUDE.md skills/hvm/SKILL.md skills/hvm/reference.md examples/ubuntu/Dockerfile.hvm examples/almalinux/Dockerfile.hvm docs/superpowers/specs/2026-10-22-phase7c-build-secrets-design.md docs/superpowers/specs/2026-10-22-phase7b-apply-design.md docs/superpowers/specs/2026-10-22-phase7d-consolidation-design.md docs/ROADMAP.md docs/SMOKE-CHECKS.md
git commit -m "docs: the stage-closure cache rule, ssh mounts, build_only, hooks.timeout, redelivery, agent outdated; smoke checks 81 to 88; roadmap 7d and 7f"
```

### Task 12: whole-branch verification and the host checks

**Files:** none new.

- [ ] **Step 1: The CI gate**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./...`
Expected: PASS, every package.

- [ ] **Step 2: No em-dash, no parenthesis in a message**

Run: `! grep -rn "$(printf '\342\200\224')" --include='*.go' --include='*.md' --include='*.yaml' --include='*.sh' . && ! grep -rn 'Errorf(".*[()]' --include='*.go' image manager store spec cmd secrets | grep -v _test`
Expected: no output from either grep.

- [ ] **Step 3: Install and run the host checks**

Run: `sudo scripts/install.sh`, then smoke checks 81 to 88 in order on `demo` only, then 75 to 80 again in order, since Task 10 changed the keyring they exercise and check 75 rebuilds `/tmp/hvm-build` from the example itself. Never touch `sbx-claude`. Expected: each check as written; a deviation is fixed on the branch, or the check's expectation corrected in place when the behaviour is the intended one, before the merge.

- [ ] **Step 4: Report**

The report lists each check's outcome and any deviation, the state `demo` was left in, and the files the host state depends on: `/tmp/hvm-build`, `/tmp/hvm-deploy-key` and `/tmp/hvm-agent-key*`.
