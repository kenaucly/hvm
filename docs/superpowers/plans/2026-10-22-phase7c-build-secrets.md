# Phase 7c: build secrets and agent forwarding by default Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every secret of `hvm.yaml` is a BuildKit secret of the user's Dockerfile build, a step that mounts one never runs from the cache, `hvm apply` plans `rebuild: build secret changed` when a mounted secret's value changed, and `hvm ssh` forwards the ssh agent by default.

**Architecture:** Nine tasks, each green on its own, bottom up: the Dockerfile scan and the digest in `image`; `Build` passing the secrets and the cache flags; the API field and store migration 9; hvmd computing, storing and carrying the digest; the plan reason; the CLI sending the digest; the ssh option; the docs; the host checks. hvmd and the CLI compute the digest with the same two functions, hvmd from the Dockerfile it extracted and the secrets it received, the CLI from the files it is about to send, as 7b did with the context digest.

**Tech Stack:** Go 1.24, no new dependency; testify; `run.Fake`, the `manager` fixture, `stubServer` in `cmd/hvm`.

**Spec:** `docs/superpowers/specs/2026-10-22-phase7c-build-secrets-design.md`. Details decided here and not in the spec: `checkDockerfile` in `manager/create.go` becomes `readDockerfile(ctxDir, dockerfile string) ([]byte, error)`, the same `os.OpenRoot` check returning the bytes, so hvmd reads the file once; `m.build` takes the secrets as a parameter; `BuildSecret` values are written in the request's order and the `--secret` flags follow the `-f` pair, before the context directory; a directory that cannot be made fails as `write build secrets: <error>`, a file as `write build secret NAME: <error>`; the CLI reads the Dockerfile with `os.ReadFile` at the resolved context path and reports a failure as `build.dockerfile: <error>`, the prefix `buildSpec` uses for it; the plan test table gains a `secretDigest` column with the same convention as its `digest` column.

## Global Constraints

- Exact texts: the plan reason `rebuild: build secret changed`; the build flags `--secret id=NAME,src=PATH`, `--no-cache-filter=STAGE` and `--no-cache`; the errors `write build secrets: <error>` and `write build secret NAME: <error>`; the ssh option `-o ForwardAgent=yes` and the stanza line `    ForwardAgent yes`; the CLI line `hvm ssh NAME -- -a` as the opt-out in every doc.
- The digest is `sha256:` and 64 lower-case hex digits over `<name>\x00<value>\n` for each mounted name that has a value, in the sorted order `SecretMounts` returns, and `""` when no mounted name has a value.
- `SecretMounts` reads `RUN` instructions only, case-insensitive, after joining backslash continuations and dropping comment lines; a `--mount=` flag with `type=secret` gives its `id=`, else the base name of `target=` or `dst=`, else nothing; `FROM ... AS name` names the stage, `AS` case-insensitive; a stage without a name sets `Unnamed` when it mounts a secret.
- Only the user build, the first `docker buildx build`, gets the secrets and the cache flags; the provisioning build is byte for byte what it is today.
- Messages lower-case, no parentheses, no em-dashes anywhere in code, docs or comments; doc comments and README prose wrap at about 80 columns.
- Tests never name a real absolute path, even as a negative case: every path a test touches is under `t.TempDir()`. The suite runs as root on the development host.
- All tests pass without root, KVM or Docker and with `-race`; `go build ./... && go vet ./... && test -z "$(gofmt -l .)"` passes at every commit.
- Branch `phase7c-build-secrets` off `main` in the main checkout, never a worktree. Every commit message ends with the two lines `Co-Authored-By: Claude Fable 5.1 <noreply@anthropic.com>` and `Claude-Session: https://claude.ai/code/session_012spfGy9mtMM8X7Vbd9noU5`.

## Review Focus

1. A Dockerfile whose `RUN` mounts a secret on a continuation line, or with `--mount` after another flag such as `--network=none`, is scanned the same as a one-line `RUN --mount=...`, so a reformatted Dockerfile does not silently lose its no-cache and its digest. Test in Task 1.
2. A build that fails, at the user stage or the provisioning stage, leaves no secret file under the work directory, so a value never outlives the build on disk. Test in Task 2.
3. A rebuild whose build fails keeps the row's old build-secrets digest, so the next apply still plans the rebuild instead of believing the new value is in the image. Test in Task 4.
4. A row whose digest is empty and a request whose digest is empty plan no rebuild, so every pre-7c workspace and every Dockerfile without a mount is untouched by the upgrade; a row digest that is empty against a request's that is not plans `build secret changed`. Test in Task 5.
5. `hvm apply` with a Dockerfile that mounts an optional secret that did not resolve sends the digest of the secrets that did, so a skipped secret never counts as a change. Test in Task 6.

---

### Task 1: the Dockerfile scan and the digest (`image`)

**Files:**
- Create: `image/secrets.go`
- Test: `image/secrets_test.go`

**Interfaces:**
- Produces: `type Mounts struct { IDs, Stages []string; Unnamed bool }`; `func SecretMounts(dockerfile []byte) Mounts`; `func SecretsDigest(mounted []string, values map[string][]byte) string`.

- [ ] **Step 1: Write the failing tests**

In `image/secrets_test.go`, package `image_test`. `TestSecretMounts`: a table of Dockerfiles and the `Mounts` each gives, in this order: `RUN --mount=type=secret,id=A echo` in a single unnamed stage gives `{IDs: [A], Unnamed: true}`; `RUN --mount=type=secret,target=/run/secrets/B echo` gives `IDs [B]`; `dst=/x/C` gives `[C]`; `id=D` on the second line of a backslash continuation after `RUN --network=none \` gives `[D]`; a `# RUN --mount=type=secret,id=E` comment line gives nothing; `run --mount=type=secret,id=F echo` lower-case gives `[F]`; `RUN --mount=type=cache,target=/c echo` gives nothing; `RUN --mount=type=secret echo` gives nothing and `Unnamed` false; `RUN --mount=type=secret,id=G echo` twice gives `[G]` once; `FROM ubuntu AS base`, a mount of `H` there, `FROM base as priv`, a mount of `I` there, `FROM base` and a `COPY --from=priv` gives `{IDs: [H, I], Stages: [base, priv], Unnamed: false}`; the same with the `I` mount in the final unnamed stage gives `Stages [base]` and `Unnamed` true; a mount in the Dockerfile with the ids `b` and `A` gives `IDs [A, b]`, sorted by bytes. `TestSecretsDigest`: `SecretsDigest(nil, nil)` and `SecretsDigest([]string{"A"}, nil)` are `""`; with `A` mounted and `A: one` the digest matches `^sha256:[0-9a-f]{64}$` and equals the hex SHA-256 of `A\x00one\n` computed in the test; it changes when the value is `two`, when the name is `B`, and when a second mounted name `C` has a value; it does not change when an unmounted `Z` is added to the values or when a mounted `M` has no value.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./image -run 'TestSecretMounts|TestSecretsDigest'`
Expected: FAIL to compile on `SecretMounts`, `SecretsDigest` and `Mounts`.

- [ ] **Step 3: Implement**

In `image/secrets.go`: `SecretMounts` splits on lines, joins a line ending in `\` with the next, skips blank lines and lines whose first non-space byte is `#`, takes the first field as the keyword upper-cased, tracks the stage name at `FROM` from an `AS` field, case-insensitive, and at `RUN` reads the fields after the keyword while they start with `--`, parsing each `--mount=` value as comma-separated `k=v` pairs. The result's slices are sorted and unique, `nil` when empty. `SecretsDigest` hashes with `crypto/sha256` and returns `""` when nothing was written.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./image`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add image/secrets.go image/secrets_test.go
git commit -m "feat(image): SecretMounts scans a Dockerfile's secret mounts; SecretsDigest over the mounted values"
```

### Task 2: `Build` passes the secrets and the cache flags (`image`)

**Files:**
- Modify: `image/builder.go` (`BuildRequest`, `Build`)
- Test: `image/builder_test.go`

**Interfaces:**
- Produces: `BuildRequest` gains `Secrets []BuildSecret`, `NoCacheStages []string` and `NoCache bool`; `type BuildSecret struct { Name string; Value []byte }`. `Build`'s signature is unchanged.

- [ ] **Step 1: Write the failing tests**

In `image/builder_test.go`: `TestBuildPassesSecretsAndCacheFlags`: with a `WorkDir` under `t.TempDir()` and `Secrets: [{A, "one"}, {B, "two"}]`, `NoCacheStages: ["priv", "base"]`, the first call is `docker buildx build --builder default --load -t t:user -f /src/D --secret id=A,src=<WorkDir>/secrets/A --secret id=B,src=<WorkDir>/secrets/B --no-cache-filter=priv --no-cache-filter=base /src`, the provisioning call contains neither `--secret` nor `--no-cache`, and `<WorkDir>/secrets` does not exist after `Build` returns; with `NoCache: true` and no stages the first call ends `--secret id=A,src=... --no-cache /src`; with no secrets and neither flag the call is today's, pinned by `TestBuildRunsUserThenProvisionStage`. `TestBuildSecretFilesExistDuringTheBuild`: a `run.Runner` wrapping `run.Fake` whose `Run` reads `<WorkDir>/secrets/A` on the first buildx call, records its content and its mode, and delegates; the content is `one`, the mode `0600`, the directory `0700`. `TestBuildRemovesSecretsAfterFailure`: with `Fail` on the user build and, in a second case, on the provisioning build, the directory is gone after the error. `TestBuildSecretWriteFailure`: with `<WorkDir>/secrets` created as a regular file beforehand, `Build` fails with an error containing `write build secrets:` and `f.Calls` is empty.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./image -run 'TestBuildPassesSecrets|TestBuildSecretFiles|TestBuildRemovesSecrets|TestBuildSecretWrite'`
Expected: FAIL to compile on `Secrets`, `NoCacheStages`, `NoCache` and `BuildSecret`.

- [ ] **Step 3: Implement**

In `image/builder.go`: `func writeBuildSecrets(dir string, secrets []BuildSecret) error` makes `dir` with 0700, after removing what is there, and writes each file with 0600. `Build` calls it after the key and agent checks and before the first command, defers `os.RemoveAll(dir)`, and appends the flags of the Global Constraints after the `-f` pair. Update `Build`'s doc comment with one sentence on the secrets and the cache flags.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./image`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add image
git commit -m "feat(image): Build passes the secrets as BuildKit secrets and skips the cache for the stages that mount one"
```

### Task 3: the API field and store migration 9 (`api`, `store`)

**Files:**
- Modify: `api/api.go` (`PlanRequest`)
- Modify: `store/schema.go`, `store/store.go`, `store/snapshot.go`
- Test: `store/store_test.go`

**Interfaces:**
- Produces: `api.PlanRequest.BuildSecretsDigest string` with the JSON tag `build_secrets_digest`; `store.Workspace.BuildSecretsDigest`, `store.Snapshot.BuildSecretsDigest` and `store.SpecUpdate.BuildSecretsDigest`, all `string`, written by `Create`, `UpdateSpec` and `CreateSnapshot` and read back by every scan, beside `ContextDigest`.

- [ ] **Step 1: Write the failing tests**

In `store/store_test.go`, after `TestMigrationAddsContextDigest` and `TestContextDigestRoundTrip` and shaped like them: `TestMigrationAddsBuildSecretsDigest`: a database at schema 8, built as the earlier migration tests build theirs, opens at version 9 with `build_secrets_digest` in `workspaces` and `snapshots`, and an existing row of each reads back `""`. `TestBuildSecretsDigestRoundTrip`: a workspace created with `sha256:aa` reads back with it; `UpdateSpec` with `sha256:bb` replaces it and with `""` clears it; a snapshot created with `sha256:cc` reads it back from `GetSnapshot` and from the list.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./store -run 'BuildSecretsDigest'`
Expected: FAIL to compile on the field.

- [ ] **Step 3: Implement**

Append migration 9 to `migrations` in `store/schema.go`: `ALTER TABLE workspaces ADD COLUMN build_secrets_digest TEXT NOT NULL DEFAULT '';` and the same on `snapshots`. Add the field to the three structs and the column to every insert, update, column list and scan that carries `context_digest`. Add the field to `api.PlanRequest` after `ContextDigest` with a comment that it is `image.SecretsDigest` of the mounted secrets; `api.Workspace` and `api.Snapshot` do not gain it, so `hvm inspect` never shows it.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./store ./api`
Expected: PASS, `TestOpenMigratesAndIsIdempotent` included.

- [ ] **Step 5: Commit**

```bash
git add api store
git commit -m "feat(api,store): build-secrets digest on the plan request, the workspace and the snapshot; migration 9"
```

### Task 4: hvmd computes, stores and carries the digest (`manager`)

**Files:**
- Modify: `manager/create.go` (`buildResult`, `build`, `readDockerfile`, the post-commit update), `manager/rebuild.go` (`Rebuild`'s write-back, `specUpdateOf`, the `next` row), `manager/snapshot.go`, `manager/clone.go`, `manager/restore.go`
- Test: `manager/create_test.go`, `manager/rebuild_test.go`, `manager/snapshot_test.go`

**Interfaces:**
- Consumes: Task 1's `SecretMounts` and `SecretsDigest`; Task 2's `BuildRequest` fields; Task 3's store fields.
- Produces: `func (m *Manager) build(ctx, w store.Workspace, dockerfile string, secrets []api.Secret, buildCtx io.Reader, log io.Writer, seedData bool) (buildResult, bool, error)` with `buildResult.BuildSecretsDigest string`; `func readDockerfile(ctxDir, dockerfile string) ([]byte, error)` replacing `checkDockerfile` with the same error.

- [ ] **Step 1: Write the failing tests**

Using the fixture, `contextTarWith` and a new helper `contextTarWithDockerfile(t, name, content string) io.Reader` next to it. `TestCreatePassesSecretsToTheUserBuild` in `create_test.go`: `f.m.Create` called directly, as `TestCreateRequiresRegularDockerfile` calls it, with secrets `GITHUB_TOKEN: x` and `OTHER: y` and a Dockerfile `FROM ubuntu:24.04\nRUN --mount=type=secret,id=GITHUB_TOKEN true\n`; the first recorded call contains `--secret id=GITHUB_TOKEN,src=` and `--secret id=OTHER,src=` and ends `--no-cache <ctxDir>`; the provisioning call contains neither; the row's `BuildSecretsDigest` equals `image.SecretsDigest([]string{"GITHUB_TOKEN"}, map[string][]byte{"GITHUB_TOKEN": []byte("x")})`. `TestCreateNoCacheFilterForNamedStage`: the Dockerfile `FROM ubuntu:24.04 AS priv\nRUN --mount=type=secret,id=A true\nFROM ubuntu:24.04\nCOPY --from=priv /x /x\n` gives `--no-cache-filter=priv` and no `--no-cache`. `TestCreateWithoutMountPassesSecretsOnly`: the plain context gives `--secret` flags, no cache flag, and an empty digest. `TestRebuildReplacesBuildSecretsDigest` and `TestRebuildFailedBuildKeepsBuildSecretsDigest` in `rebuild_test.go`, shaped like their `ContextDigest` neighbours: a rebuild with the value `z` stores the new digest; a rebuild whose user build fails keeps the old one. `TestSnapshotCloneRestoreCarryBuildSecretsDigest` in `snapshot_test.go`, shaped like `TestSnapshotCloneRestoreCarryContextDigest`.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./manager -run 'BuildSecretsDigest|PassesSecrets|NoCacheFilter|WithoutMount'`
Expected: FAIL to compile on the field and the helper, or on the build's argument list.

- [ ] **Step 3: Implement**

`readDockerfile` returns the bytes after the regular-file check. `m.build` computes `mounts := image.SecretMounts(b)`, the values map from `secrets`, the digest, and fills `BuildRequest.Secrets` with every secret in order, `NoCacheStages: mounts.Stages`, `NoCache: mounts.Unnamed`. `Create` passes `cs.Secrets` and writes `w.BuildSecretsDigest = res.BuildSecretsDigest` beside the context digest in the post-commit update; `Rebuild` passes `cs.Secrets`, sets `u.BuildSecretsDigest` beside `u.ContextDigest`, and `specUpdateOf` and the `next` row carry it. `TakeSnapshot`, `Clone` and `Restore` copy it where they copy `ContextDigest`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./manager`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add manager
git commit -m "feat(manager): the user build gets the secrets; the build-secrets digest is stored at create and rebuild and carried through snapshots"
```

### Task 5: the plan reason `build secret changed` (`manager`)

**Files:**
- Modify: `manager/plan.go`
- Test: `manager/plan_test.go`

**Interfaces:**
- Consumes: `api.PlanRequest.BuildSecretsDigest`, `store.Workspace.BuildSecretsDigest`.

- [ ] **Step 1: Write the failing tests**

In `TestPlan`'s table add a `secretDigest string` column, the request's build-secrets digest, `""` meaning the row's own, and a setup helper that writes a row digest through `UpdateSpec` from `specUpdateOf`. Cases: `build secret changed` with the row at `sha256:aa` and the request at `sha256:bb` on a running workspace wants `stop: workspace is running`, `rebuild: build secret changed`, `start`; the same on a stopped one wants `rebuild: build secret changed`, `start`; a changed context digest and a changed secret digest together want `rebuild: build context changed`; row `""` and request `""` with nothing else changed wants `secrets: 2 declared` alone with the two-secret spec, as the existing secrets-only case; row `""` and request `sha256:bb` wants `rebuild: build secret changed`.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./manager -run TestPlan`
Expected: FAIL on the new cases, which plan `secrets` or nothing instead of the rebuild.

- [ ] **Step 3: Implement**

In `Plan`'s `switch`, after the `build context changed` case: `case w.BuildSecretsDigest != req.BuildSecretsDigest: rebuild = "build secret changed"`. Update the doc comment's reason list.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./manager -run 'TestPlan|TestPlanRoute'`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add manager/plan.go manager/plan_test.go
git commit -m "feat(manager): Plan rebuilds when a secret the Dockerfile mounts changed"
```

### Task 6: `hvm apply` sends the digest (`cmd/hvm`)

**Files:**
- Modify: `cmd/hvm/apply.go`
- Test: `cmd/hvm/apply_test.go`

**Interfaces:**
- Consumes: Task 1's functions, `api.PlanRequest.BuildSecretsDigest`.

- [ ] **Step 1: Write the failing tests**

`TestApplySendsBuildSecretsDigest`: with the test workspace's Dockerfile replaced by one that mounts `GITHUB_TOKEN` and the environment giving it `x`, `s.planReq.BuildSecretsDigest` equals `image.SecretsDigest([]string{"GITHUB_TOKEN"}, map[string][]byte{"GITHUB_TOKEN": []byte("x")})`; with the Dockerfile the fixture has, it is `""`. `TestApplySkippedOptionalSecretIsNoChange`: a Dockerfile mounting `GITHUB_TOKEN` and an optional `MISSING`, with `MISSING` unset, sends the digest of `GITHUB_TOKEN` alone, the same as without the `MISSING` mount. `TestApplyPrintsBuildSecretReason`: a stubbed plan of `stop`, `rebuild: build secret changed`, `start` prints the three lines under `plan for demo:`. `TestApplyUnreadableDockerfile`: the Dockerfile removed after `spec.Load` would pass, that is a context without one, exits 1 with `hvm: build.dockerfile:` on stderr and sends nothing.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./cmd/hvm -run 'TestApplySendsBuildSecrets|TestApplySkippedOptional|TestApplyPrintsBuildSecret|TestApplyUnreadableDockerfile'`
Expected: FAIL, the digest empty or the request sent.

- [ ] **Step 3: Implement**

In `apply`, after `resolveSecrets` and before `contextDigest`: read `filepath.Join(ctxDir, cs.Dockerfile)`, failing as `build.dockerfile: %w`, build the values map from `cs.Secrets`, set `req.BuildSecretsDigest = image.SecretsDigest(image.SecretMounts(b).IDs, values)`. One sentence in `apply`'s doc comment.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./cmd/hvm -run TestApply`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/hvm/apply.go cmd/hvm/apply_test.go
git commit -m "feat(cli): hvm apply sends the digest of the secrets the Dockerfile mounts"
```

### Task 7: agent forwarding by default (`cmd/hvm`)

**Files:**
- Modify: `cmd/hvm/sshfiles.go` (`sshArgs`, `stanza` and their doc comments)
- Test: `cmd/hvm/sshfiles_test.go`, `cmd/hvm/ssh_test.go`, `cmd/hvm/forward_test.go`

- [ ] **Step 1: Update the failing tests**

Every test that pins the option list, found by `grep -n IdentitiesOnly cmd/hvm/*_test.go`: `TestSSHArgsEscapePaths`, `TestSSHComposesCommand`, `TestSSHOwnerIsPassedToTheProxy` if it pins the list, the forward test, `TestSSHConfigPrintsStanzas`, `TestStanzaEscapesPaths` and `TestSSHConfigEscapesPaths`, gain `"-o", "ForwardAgent=yes"` after the `IdentityFile` pair, or the line `    ForwardAgent yes\n` after `IdentityFile` in a stanza. Add `TestSSHExtraArgsFollowTheOptions`: `hvm ssh demo -- -a` gives an argv ending `demo.default.hvm -a`, so ssh's `-a` comes after `-o ForwardAgent=yes` as the README documents.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./cmd/hvm -run 'TestSSH|TestStanza|TestForward'`
Expected: FAIL on the option lists.

- [ ] **Step 3: Implement**

Add the option and the line in `sshArgs` and `stanza`, and the count and the name to their doc comments: eight lines in the stanza.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./cmd/hvm`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/hvm
git commit -m "feat(cli): hvm ssh, hvm forward and the ssh-config stanza forward the ssh agent by default"
```

### Task 8: documentation, skill, examples, roadmap and spec amendments

**Files:**
- Modify: `README.md`, `CLAUDE.md`, `docs/SMOKE-CHECKS.md`, `docs/ROADMAP.md`, `skills/hvm/SKILL.md`, `skills/hvm/reference.md`, `examples/ubuntu/Dockerfile.hvm`, `examples/almalinux/Dockerfile.hvm`, `docs/superpowers/specs/2026-10-14-phase4b2-runtime-design.md`, `docs/superpowers/specs/2026-10-21-phase7a-hooks-and-runtime-extras-design.md`

- [ ] **Step 1: README**

Under "Secrets", before "Suspend and resume", a `### Build secrets` subsection: every declared secret is a BuildKit secret of the Dockerfile build under its name; the mount `RUN --mount=type=secret,id=GITHUB_TOKEN,required=true sh -c 'git clone https://$(cat /run/secrets/GITHUB_TOKEN)@github.com/org/repo'` as the example; a mount is `required=false` by default, so a skipped optional secret leaves the step without the file, and `required=true` fails the build with `secret NAME: not found`; nothing from the mount reaches a layer unless the Dockerfile copies it out, which, as with `ARG`, puts the value in the image; a step that mounts a secret never runs from the cache, since BuildKit does not key a step by a secret's content and the cache is shared by every owner on the host, so put the steps that need a secret in a named stage, `FROM ubuntu:24.04 AS private`, and copy their results out, and the other stages stay cached; a mounted secret whose value changed makes `hvm apply` plan `rebuild: build secret changed`, while `hvm secrets` alone leaves the image as built. The apply section's `rebuild` bullet gains `build secret changed` after `build context changed`. The commands block's `hvm ssh` comment and the ssh section say the agent is forwarded by default and `-- -a` turns it off; the known limitation about hooks keeps its no-agent sentence with `hvm ssh demo -- CMD` as the way and gains a bullet that forwarding by default lets any process in the guest, including code an agent runs there, sign with the keys of the machine running `hvm` while a session is open, and that an editor using the `hvm ssh-config` stanza removes its `ForwardAgent` line to opt out.

- [ ] **Step 2: CLAUDE.md, examples, skill**

`CLAUDE.md`: the create paragraph says every secret is passed to the user build as a BuildKit secret, with `--no-cache-filter` for the named stages that mount one and `--no-cache` for an unnamed one, and that hvmd stores a digest of the mounted secrets' values beside the context digest; the guest-sessions paragraph says `hvm ssh` forwards the ssh agent by default. Both example Dockerfiles gain a commented block after the `apt-get` line: a named stage with `RUN --mount=type=secret,id=GITHUB_TOKEN,required=true ...` and the two sentences on the cache and the copy-out. `skills/hvm/SKILL.md`: the row "Use the laptop's ssh keys in the guest" becomes `hvm ssh NAME -- CMD` forwards the agent by default, `-- -a` turns it off, hooks and `hvm exec` get none; a row "Secret the Dockerfile needs" with the mount line, `required=true`, the named-stage pattern and that `hvm apply` plans `rebuild: build secret changed`; the "Dockerfile changed" row adds the new reason. `skills/hvm/reference.md`: the reason list gains `build secret changed` after `build context changed`, and the secrets bullet one sentence on the mount.

- [ ] **Step 3: Smoke checks**

Check 57 corrected in place: `hvm ssh demo -- ssh-add -l` lists the same key, and `hvm ssh demo -- -a ssh-add -l` prints `Could not open a connection to your authentication agent.` and exits 2. Appended:

69. From the repository root, `hvm rm --force demo` if it exists, `rm -rf /tmp/hvm-build && cp -r examples/ubuntu /tmp/hvm-build && cd /tmp/hvm-build`, then put a stage in front of the Dockerfile with `printf 'FROM ubuntu:24.04 AS tokens\nRUN --mount=type=secret,id=GITHUB_TOKEN,required=true wc -c < /run/secrets/GITHUB_TOKEN > /token-length\n' | cat - Dockerfile.hvm > D && mv D Dockerfile.hvm` and `echo 'COPY --from=tokens /token-length /token-length' >> Dockerfile.hvm`. `GITHUB_TOKEN=hvm-token-7c hvm create -f hvm.yaml` streams the build, in which the `tokens` stage's `RUN` line shows no `CACHED`, and prints `created demo (<id>)`; `hvm start demo`, then `hvm exec demo -- cat /token-length` prints `12`, and `hvm exec demo -- grep -rlF hvm-token-7c /etc /usr /srv /root /home /var /opt` prints nothing and exits 1.
70. `hvm stop demo && GITHUB_TOKEN=hvm-token-7c hvm rebuild -f hvm.yaml` streams a build in which every step of the stage without a name prints `CACHED` and the `tokens` stage's `RUN` runs again, and prints `rebuilt demo (<id>)`; `hvm start demo`.
71. `GITHUB_TOKEN=hvm-token-7c hvm apply --dry-run -f hvm.yaml` prints `plan for demo:` and `  secrets: 1 declared` alone. `GITHUB_TOKEN=hvm-token-7c-rotated hvm apply --dry-run -f hvm.yaml` prints `  stop: workspace is running`, `  rebuild: build secret changed` and `  start`. `GITHUB_TOKEN=hvm-token-7c-rotated hvm apply -f hvm.yaml` runs it, prints `applied demo` and exits 0, and `hvm exec demo -- cat /token-length` prints `20`.
72. `printf '  - name: OTHER\n    export: true\n' >> hvm.yaml`, then `OTHER=1 GITHUB_TOKEN=hvm-token-7c-rotated hvm apply -f hvm.yaml` plans and runs `  secrets: 2 declared` alone, and `OTHER=2 GITHUB_TOKEN=hvm-token-7c-rotated hvm apply --dry-run -f hvm.yaml` plans `  secrets: 2 declared` alone again: a secret the Dockerfile does not mount never plans a rebuild.
73. `printf '  - name: MISSING\n    optional: true\n' >> hvm.yaml` and `sed -i 's|^RUN --mount=type=secret,id=GITHUB_TOKEN|RUN --mount=type=secret,id=MISSING test ! -e /run/secrets/MISSING\nRUN --mount=type=secret,id=GITHUB_TOKEN|' Dockerfile.hvm`, GNU sed turning the `\n` into a line break,, then `OTHER=2 GITHUB_TOKEN=hvm-token-7c-rotated hvm apply -f hvm.yaml` prints `secret MISSING: not set, skipped`, plans `rebuild: build context changed`, and the build passes, the `test` step running without the file; `sed -i 's|id=MISSING test|id=MISSING,required=true test|' Dockerfile.hvm` and the same apply fails with `secret MISSING: not found` in the build output and `apply stopped at rebuild`, exit 1, the workspace stopped.
74. With an ssh agent holding a key where `hvm` runs, `hvm ssh demo -- ssh-add -l` lists the same key, `hvm ssh demo -- -a ssh-add -l` prints `Could not open a connection to your authentication agent.` and exits 2, and `hvm ssh-config demo` prints a `    ForwardAgent yes` line after `IdentityFile`.

- [ ] **Step 4: Roadmap and spec amendments**

`docs/ROADMAP.md`: the 7c row becomes `Build secrets through BuildKit's secret mount, with the cache skipped for the stages that mount one, and agent forwarding by default` with `Done 2026-10-22`; a `### 7c: build secrets and agent forwarding` section after 7b in the shape of 7b's, with the spec and plan paths, what shipped, the design decisions from the spec's "Decisions carried in", and the deferred items: a cache for the steps that mount a secret, ssh mounts, a build-only secret, the 7b leftovers restated; the two `- 7c:` bullets in 7a's and 7b's deferred lists gain `Done; see 7c below.`. The 4b-2 spec's out-of-scope list gets `Amended in 7c:` saying build-time secrets are no longer out of scope and naming this spec; the 7a spec's sentence on agent forwarding gets `Amended in 7c:` saying the agent is forwarded by default and `-- -a` turns it off.

- [ ] **Step 5: Verify and commit**

Run: `grep -rnP "\xe2\x80\x94" README.md CLAUDE.md docs skills examples | grep -v superpowers/plans` prints nothing, the bytes being the em-dash; `go test ./scripts` passes, since the release test stats the skill.

```bash
git add README.md CLAUDE.md docs skills examples
git commit -m "docs: build secrets, the cache rule, agent forwarding by default; smoke checks 69 to 74; roadmap 7c"
```

### Task 9: whole-branch verification and the host checks

- [ ] **Step 1: The CI gate**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./...`
Expected: all PASS.

- [ ] **Step 2: Install on the host**

Run: `sudo scripts/install.sh`, then `hvm version` shows the branch's version for `hvm` and `hvmd`.

- [ ] **Step 3: Smoke checks**

Run checks 69 to 74 from `docs/SMOKE-CHECKS.md`, then 57, 60, 61, 63 and 68 again. Never touch the `sbx-claude` workspace; `demo` is the only workspace the checks use. Record each check's result and any deviation in the ledger; a deviation is a defect to fix on the branch before the final review, not a note.
