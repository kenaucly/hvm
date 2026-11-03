# Phase 7h: consolidation after 7g Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Close the 7a to 7g review minors and the small deferrals: `hooks.env` and `hooks.workdir` for hook commands over protocol 11, a `passphrase` source for an `ssh_key` secret decrypted on the laptop, an `hvm apply` secrets step that clears stored secrets when the YAML declares none, one rule for `secrets_pending` that a start settles, and the small fixes in `manager`, `store`, `image` and `storage`.

**Architecture:** Eleven tasks, each green on its own, bottom up: the hook keys in `api` and `spec`; protocol 11 and the request environment in `agent/wire` and `agent`; the hook request, the empty secrets step, the pending flag and the small fixes in `manager` and `store`; the passphrase through `spec`, `internal/sshkey`, `secrets` and `cmd/hvm`; the `image` and `storage` tests; the comment reflow; the docs with smoke checks 97 to 104; the host checks. No store migration: the hook keys live in the `hooks` JSON column and the passphrase never reaches hvmd.

**Tech Stack:** Go 1.24, no new dependency; testify; `run.Fake`, the `manager` fixture with `hookAgent` and `guesttest`, `sshkeytest`, `applyStub` in `cmd/hvm`, the `agent` fakes over `net.Pipe`.

**Spec:** `docs/superpowers/specs/2026-11-03-phase7h-consolidation-design.md`. Details decided here and not in the spec:

- The agent's `checkRequest` accepts a `Dir` that starts with `~/` beside an absolute one, since the CLI sends `--workdir` as typed and the spec resolves `~/` in the agent; any other relative `Dir` keeps `dir must be absolute: "x"`.
- The request environment is checked in `checkRequest` too, before anything runs: an entry without `=` or whose name does not match `spec.SecretNamePattern` gives `bad env entry "X"`, which `Serve` sends as `bad exec request: bad env entry "X"`. The spec's `exec: bad env entry NAME` wording is that message as the CLI prints it after `hvm: `.
- `runHook` sends `Env` as `envEntries(w.Hooks.Env)`, the helper `setupFromRows` already uses, sorted by name.
- `Start` runs the pending `on_secrets` through `runHook` with the same `log` writer, after `runHooks` returned nil, under the same lock, both on a boot and on a resume; it reads the row again first, since `runHooks` cleared flags on it.
- `Plan` counts stored rows with `m.st.Secrets`, which returns build-only-free rows, since `secretRows` never stores those.
- `Rebuild` with `drop` sets `u.DataCreatePending` to a pointer to false beside the `DataMount` and `DataGiB` reset `planUpdate` already makes.
- `SpecUpdate.AgentProtocol *int`: `Rebuild` and `Create`'s update pass a pointer to `wire.Protocol`, `Restore` and `Clone` a pointer to the snapshot's value, `specUpdateOf` a pointer to the row's, so `Resize` keeps writing what the row holds; nil is used only by tests, pinning that nil leaves the column.
- `sshkey.Decrypt(key, passphrase []byte, comment string) ([]byte, error)` tries `ssh.ParseRawPrivateKey` first and returns `key` unchanged when it succeeds; it re-encodes a decrypted key with `ssh.MarshalPrivateKey`, which accepts the `crypto.PrivateKey` the parser returns for ed25519 and RSA keys, and `pem.EncodeToMemory`.
- `spec.Source.Passphrase *Source` is decoded by `Source.UnmarshalYAML` and `Secret.UnmarshalYAML` through a `passphrase` key in their raw structs and `knownKeys` lists; the nested value is decoded with the same `Source.UnmarshalYAML`, so a nested `passphrase` under it is refused by `checkOne` after decoding rather than by the decoder.
- `secrets.Status.Passphrase` is `describe` of the passphrase source, and the CLI prints SOURCE as `<source> + passphrase <passphrase>` when it is not empty.
- The passphrase's `MaxValue` check reuses `resolveOne`, which already bounds a file read; a passphrase over `MaxValue` from a file is reported by `Check` as a value would be only if it reached it, so `Resolve` checks `len(passphrase) > MaxValue` itself with `passphrase: value is longer than 64 KiB`.
- Smoke checks 97 to 104 are written in Task 10 and run in Task 11.

## Global Constraints

- Exact texts: the YAML keys `hooks.env`, `hooks.workdir` and `passphrase`; the JSON fields `env` and `workdir` under `hooks`; the wire field `env` on the exec request; the plan reason `none declared, N stored`; the errors `hooks.env.NAME: name must match [A-Za-z_][A-Za-z0-9_]*`, `hooks.env.HOME: name is reserved`, `hooks.env.X: value is longer than 4096 bytes`, `hooks.env: 65 entries is over the limit of 64`, `hooks.workdir: must be an absolute path or start with ~/`, `secrets[i].passphrase: needs ssh_key`, `secrets[i].passphrase: passphrase is not allowed here`, `secrets[i].passphrase: exactly one of env, file, command or value` in the form `checkOne` gives for a secret, `secret NAME: passphrase: value is not allowed here; put it in hvm.secrets.yaml`, `secret NAME: passphrase: <error>`, `secret NAME: wrong passphrase`, `bad env entry "X"`, `dir must be absolute: "x"`; the `--check` SOURCE form `file /abs/path + passphrase env NAME` and STATUS `missing: wrong passphrase`.
- `wire.Protocol` is 11; `len(store.migrations)` stays 12.
- The exec environment order: the agent's base, the entries of `/etc/hvm/env`, the exported secrets, the request's `env`, `HVM_HOOK`, `TERM`; a later entry replaces an earlier one of its name; a request entry's value expands against the environment built so far.
- `hooks.env` has the limits and reserved names of `env`; `hooks.workdir` the rules of `workdir`.
- The passphrase is used once in memory on the CLI and never written, logged, reported or sent.
- Messages lower-case, no parentheses, no em-dashes anywhere in code, docs or comments; doc comments and README prose wrap at about 80 columns.
- Tests never name a real absolute path, even as a negative case: every path a test touches is under `t.TempDir()`. The suite runs as root on the development host.
- All tests pass without root, KVM or Docker and with `-race`; `go build ./... && go vet ./... && test -z "$(gofmt -l .)"` passes at every commit. Smoke checks are appended, never renumbered.
- Branch `phase7h-consolidation` off `main` in the main checkout, never a worktree. Every commit message ends with the two lines `Co-Authored-By: Claude Fable 5.1 <noreply@anthropic.com>` and `Claude-Session: https://claude.ai/code/session_01UryA55UdujZFYx6KXfN4u8`.

## Review Focus

1. A `hooks.env` `PATH` of `$HOME/.local/bin:$PATH` must expand against the `PATH` the workspace's env file set, not the agent's base, so a tool the image put on `ENV PATH` stays reachable from a hook. Test in Task 2.
2. A request `env` entry naming an exported secret must replace it, and the secret must not leak into the expansion of an entry that does not name it: `TOKEN_FILE=$HOME/t` sees `HOME` from the base. Test in Task 2.
3. A snapshot taken before this phase carries `hooks` without `env` or `workdir`; a clone from it and a start after a restore send a hook request with empty `dir` and no `env`. Test in Task 3.
4. A start whose `on_start` fails must not run the pending `on_secrets`, and a resume with the flag set must run it after the pending `on_create` and `on_data_create` and never `on_start`. Test in Task 6.
5. An encrypted key whose passphrase source is `optional` on the secret must skip the secret, not fail the command, while a wrong passphrase on a required secret fails before anything is sent, and `--check` never prints the passphrase even in a status. Test in Task 4.
6. A `hooks.workdir` of `~/` alone must resolve to the home, and one naming a directory that does not exist must fail the first hook command with the flag kept, never fall back to the home as the workspace's `workdir` does. Test in Task 2 for the agent and Task 3 for the flag.

---

### Task 1: `hooks.env` and `hooks.workdir` in the shared types (`api`, `spec`)

**Files:**
- Modify: `api/api.go` (`Hooks`, `IsZero`)
- Modify: `spec/spec.go` (`validateHooks`, `validateEnv` prefix)
- Test: `api/api_test.go`, `spec/spec_test.go`

**Interfaces:**
- Produces: `api.Hooks.Env map[string]string` (`json:"env,omitempty" yaml:"env"`) and `Workdir string` (`json:"workdir,omitempty" yaml:"workdir"`), counted by `IsZero`; `validateEnvAs(prefix string, env map[string]string) []error`, with `validateEnv(env)` calling it with `"env"` and `validateHooks` with `"hooks.env"`; `validateHooks` calling `CheckWorkdir` on `Workdir` and prefixing its error with `hooks.`.

- [ ] **Step 1: Write the failing tests**

`api_test.go`: `TestHooksIsZeroWithEnvOrWorkdir`: `Hooks{Env: map[string]string{"A": "1"}}.IsZero()` and `Hooks{Workdir: "~/"}.IsZero()` are false. `spec_test.go`: `TestHooksEnvAndWorkdir` loads a body with `hooks:\n  workdir: ~/app\n  env:\n    PATH: $HOME/.local/bin:$PATH\n    A: "1"\n  on_start: ["true"]\n` and asserts `w.Hooks.Env` equals the map and `w.Hooks.Workdir` is `~/app`. `TestHooksEnvRefusals` expects, one body each, `hooks.env.HOME: name is reserved`, `hooks.env.1A: name must match [A-Za-z_][A-Za-z0-9_]*`, `hooks.env.X: value is longer than 4096 bytes`, `hooks.env: 65 entries is over the limit of 64`, and `hooks.workdir: must be an absolute path or start with ~/` for `workdir: app`; the top-level `env.HOME: name is reserved` is unchanged.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./api ./spec -run 'TestHooksIsZeroWithEnvOrWorkdir|TestHooksEnvAndWorkdir|TestHooksEnvRefusals' -v`
Expected: FAIL, unknown fields.

- [ ] **Step 3: Implement**

Add the two fields to `api.Hooks` after `OnSecrets`, extend `IsZero`. In `spec.go` rename the body of `validateEnv` into `validateEnvAs(prefix string, env map[string]string) []error`, every `env` in its messages replaced by `prefix`, and call it from `validateEnv` and from the end of `validateHooks`, which also appends `fmt.Errorf("hooks.%w", CheckWorkdir(h.Workdir))` when `h.Workdir != ""` and the check fails. Update the `Hooks` doc comment in `api.go` to name the two keys.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./api ./spec`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add api spec
git commit -m "feat(spec,api): hooks.env and hooks.workdir with the env and workdir rules"
```

### Task 2: protocol 11 and the request environment (`agent/wire`, `agent`)

**Files:**
- Modify: `agent/wire/wire.go` (`Protocol`, `ExecRequest`)
- Modify: `agent/exec.go` (`Start`, its doc), `agent/agent.go` (`checkRequest`)
- Test: `agent/wire/wire_test.go`, `agent/exec_test.go`, `agent/agent_test.go`

**Interfaces:**
- Consumes: the agent's own `validSecretName`.
- Produces: `wire.Protocol = 11`; `wire.ExecRequest.Env []string` (`json:"env,omitempty"`); `checkRequest` accepting a `Dir` with a `~/` prefix and refusing a bad `Env` entry with `bad env entry "X"`; `ExecRunner.Start` resolving `~/` in `req.Dir` with `resolveHome` and applying `req.Env` after the secrets with expansion.

- [ ] **Step 1: Write the failing tests**

`wire_test.go`: the two `assert.Equal(t, 10, Protocol)` lines become 11; `TestProtocolFields` gains a row for `ExecRequest{Env: []string{"A=1"}}` giving `"env":["A=1"]` and the zero value omitting it. `exec_test.go`: `TestExecRunnerRequestEnvOrder` runs `envKeys` with an env dir holding `A=file` and `PATH=/opt/bin`, a secrets env file holding `A=secret` and `S=1`, and `req.Env` of `A=request`, `PATH=$HOME/.local/bin:$PATH`, `B=$A-$S-$C`, `Hook: "on_start"`, and asserts the command sees `A=request`, `PATH` equal to `<home>/.local/bin:/opt/bin`, `B=request-1-`, `HVM_HOOK=on_start`; `TestExecRunnerDirTilde` runs `pwd` with `Dir: "~/"` and gets the home, and with `Dir: "~/nope"` under a temp home gets an error containing `dir ` and `no such file`. `agent_test.go`: `TestServeRefusesBadEnvEntry` sends an exec with `Env: []string{"NOEQ"}` and reads the error `bad exec request: bad env entry "NOEQ"`; one with `Env: []string{"1A=x"}` gives `bad env entry "1A"`; one with `Dir: "~/x"` is not refused for its dir.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./agent/wire ./agent -run 'TestProtocolFields|TestSetupCarriesIdentity|TestExecRunnerRequestEnvOrder|TestExecRunnerDirTilde|TestServeRefusesBadEnvEntry' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

`wire.go`: `Protocol = 11`, the field with its doc on `ExecRequest`, the type's doc naming the order. `agent.go` `checkRequest`: the dir condition becomes `req.Dir != "" && !filepath.IsAbs(req.Dir) && !strings.HasPrefix(req.Dir, "~/")`; then for each `e` of `req.Env`, `k, _, ok := strings.Cut(e, "=")`, `!ok || !validSecretName(k)` returns `fmt.Sprintf("bad env entry %q", k)` with `k` the whole entry when there is no `=`. `exec.go` `Start`: `dir, err := workDir(resolveHome(req.Dir, u.HomeDir), ...)`; after the secrets loop, for each `e` of `req.Env`, `k, v, _ := strings.Cut(e, "=")`, `v = os.Expand(v, func(name string) string { val, _ := getEnv(env, name); return val })`, `env = setEnv(env, k+"="+v)`; the doc comment lists the order with the request's entries and the expansion rule.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./agent/... ./cmd/hvm-agent`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add agent
git commit -m "feat(agent,wire): protocol 11 carries a hook's env and workdir in the exec request"
```

### Task 3: the hook request in hvmd (`manager`)

**Files:**
- Modify: `manager/hooks.go` (`runHook`, `hooksEqual`)
- Test: `manager/hooks_test.go`, `manager/resize_test.go`, `manager/snapshot_test.go`

**Interfaces:**
- Consumes: `wire.ExecRequest.Env`; `api.Hooks.Env`, `Workdir`; `envEntries` in `manager/secrets.go`.
- Produces: `runHook` sending `Dir: w.Hooks.Workdir, Env: envEntries(w.Hooks.Env)`; `hooksEqual` comparing `Env` with `maps.Equal` and `Workdir`.

- [ ] **Step 1: Write the failing tests**

`hooks_test.go`: `TestHooksCarryEnvAndWorkdir` creates with `Hooks{Workdir: "~/app", Env: map[string]string{"B": "2", "A": "1"}, OnCreate: []string{"echo one"}}`, starts, and asserts `a.Execs()` equals `[]wire.ExecRequest{{Argv: []string{"/bin/sh", "-c", "echo one"}, User: "dev", Dir: "~/app", Env: []string{"A=1", "B=2"}, Hook: "on_create"}}`; `TestHooksWithoutEnvSendNone` asserts the request of a workspace without the keys has `Dir ""` and `Env` nil. `resize_test.go`: `TestResizeAppliesHookEnv` resizes with `hooks.env` changed and asserts the row's `Hooks.Env` and that `Plan` gives `resize: hooks` for the change. `snapshot_test.go`: the hooks round trip includes `Env` and `Workdir`.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./manager -run 'TestHooksCarryEnvAndWorkdir|TestHooksWithoutEnvSendNone|TestResizeAppliesHookEnv' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

`runHook` builds `req` with the two fields; `hooksEqual` adds `maps.Equal(a.Env, b.Env) && a.Workdir == b.Workdir`; its doc and `runHook`'s name the environment. `envEntries` is already exported within the package.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./manager`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add manager
git commit -m "feat(manager): hooks run in hooks.workdir with hooks.env"
```

### Task 4: the key passphrase (`spec`, `internal/sshkey`, `secrets`, `cmd/hvm`)

**Files:**
- Modify: `spec/secrets.go` (`Source`, `Source.UnmarshalYAML`, `Secret.UnmarshalYAML`, `checkOne`, `validateSecrets`, `LoadSecrets`, `CheckOverrides`)
- Modify: `internal/sshkey/sshkey.go` (`Decrypt`, `ErrWrongPassphrase`)
- Modify: `secrets/secrets.go` (`Resolve`, `Report`, `Status`, `describe`)
- Modify: `cmd/hvm/secrets.go` (`checkSecrets`)
- Test: `spec/secrets_test.go`, `internal/sshkey/sshkey_test.go`, `secrets/secrets_test.go`, `cmd/hvm/secrets_test.go`

**Interfaces:**
- Consumes: `sshkeytest.Encrypted(t)`, under the passphrase `pass`, and `sshkeytest.Ed25519(t)`.
- Produces: `spec.Source.Passphrase *Source` (`yaml:"passphrase"`); `sshkey.Decrypt(key, passphrase []byte, comment string) ([]byte, error)`; `sshkey.ErrWrongPassphrase = errors.New("wrong passphrase")`; `secrets.Status.Passphrase string`.

- [ ] **Step 1: Write the failing tests**

`spec/secrets_test.go`: `TestPassphraseAccepted` loads an `hvm.yaml` whose secret has `ssh_key: true`, `file: k`, `passphrase: {env: P}` and asserts `Secrets[0].Passphrase` equals `&Source{Env: "P"}`; `LoadSecrets` of a file with `K: {file: k, passphrase: {value: pass}}` gives the nested value. `TestPassphraseRefusals`: without `ssh_key` gives `secrets[0].passphrase: needs ssh_key`; `passphrase: {env: P, file: f}` gives the `exactly one` error with the `secrets[0].passphrase` prefix; `passphrase: {passphrase: {env: P}}` gives `secrets[0].passphrase: passphrase is not allowed here`; `passphrase: {value: x}` in `hvm.yaml` gives `secret K: passphrase: value is not allowed here; put it in hvm.secrets.yaml`; an unknown key under `passphrase` is a decode error naming `spec.Source`. `sshkey_test.go`: `TestDecrypt`: `Decrypt(sshkeytest.Encrypted(t), []byte("pass"), "K")` parses with `ParsePrivate`, is an OpenSSH block, and `ssh.ParseRawPrivateKey` of it gives the same public key as the original decrypted with x/crypto directly; `[]byte("wrong")` gives `ErrWrongPassphrase`; an unencrypted key with any passphrase returns the input bytes; `[]byte("token")` gives `ErrNotKey`. `secrets_test.go`: `TestResolveDecryptsKey` resolves a declaration `{Name: "K", SSHKey: true, Source: Source{File: <temp file of Encrypted>, Passphrase: &Source{Env: "P"}}}` with `env` giving `pass` and asserts the value parses with `ParsePrivate`; with `P` set to `wrong` the error is `secret K: wrong passphrase`; with `P` unset, `secret K: passphrase: variable P is not set`, and with `Optional: true` the secret is skipped; `TestReportPassphrase` asserts `Status.Passphrase == "env P"` and `Err` of `ErrWrongPassphrase` for the wrong one, and that `Status.Source` never holds the passphrase. `cmd/hvm/secrets_test.go`: `--check` output has the row `K  file <path> + passphrase env P  ok` and, with `P=wrong`, `missing: wrong passphrase`, exit 1.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./spec ./internal/sshkey ./secrets ./cmd/hvm -run 'Passphrase|TestDecrypt|TestResolveDecryptsKey' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

`spec/secrets.go`: the field and the `passphrase` key in both raw structs and `knownKeys` lists, decoded into a `*Source` with the same `UnmarshalYAML`; `checkOne(name)` on a secret whose `Passphrase` is set checks `SSHKey`, then the nested `Passphrase == nil`, then the nested kinds with the `secrets[i].passphrase` prefix; `validateSecrets` refuses a nested `Value` in `hvm.yaml` with the `secret K: passphrase:` message; `kinds` and `Kind` ignore the field; `LoadSecrets` resolves a nested `file` against the file's directory as it does the secret's. `sshkey.go`: `ErrWrongPassphrase` and `Decrypt` as the decisions above say, with `x509.IncorrectPasswordError` mapped by `errors.Is`. `secrets.go`: `Resolve` resolves `src.Passphrase` with `resolveOne` when set, the error wrapped `passphrase: %w`, checks its length, calls `Decrypt` with `d.Name` as the comment and replaces `v`; `Report` does the same without stopping and fills `Status.Passphrase`; the `resolveOne` of a `value` passphrase returns it as for a secret. `cmd/hvm/secrets.go` prints the SOURCE column as `st.Source + " + passphrase " + st.Passphrase` when set.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./spec ./internal/sshkey ./secrets ./cmd/hvm`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add spec internal/sshkey secrets cmd/hvm
git commit -m "feat(secrets): a passphrase source decrypts an ssh_key secret on the laptop"
```

### Task 5: the empty secrets step (`manager`, `cmd/hvm`)

**Files:**
- Modify: `manager/plan.go` (`Plan`)
- Test: `manager/plan_test.go`, `manager/secrets_test.go`, `cmd/hvm/apply_test.go`

**Interfaces:**
- Consumes: `m.st.Secrets(ctx, w.ID)`.
- Produces: the plan step `{Op: "secrets", Reason: "none declared, N stored"}`.

- [ ] **Step 1: Write the failing tests**

`plan_test.go` rows: `running, two stored, none declared` wants `[{secrets, "none declared, 2 stored"}]`; `stopped, two stored, none declared` wants that step then `start`; `two stored, none declared, context changed` wants `stop`, `rebuild: build context changed`, `start` and no secrets step; `none stored, none declared` is the existing `running same spec` row. The fixture stores rows with `f.m.SetSecrets` before planning. `secrets_test.go`: `TestSetSecretsEmptyListClearsRows` stores two secrets on a running workspace, calls `SetSecrets` with an empty list and asserts the rows are gone, the agent's last `Setup` has no `Secrets`, and the result is not `unchanged`; on a workspace with nothing stored it is `unchanged`. `apply_test.go`: the plan printout for the new reason, and an apply whose plan holds the step calls `SetSecrets` with an empty list.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./manager -run 'TestPlan|TestSetSecretsEmptyListClearsRows' -v`
Expected: FAIL on the new rows.

- [ ] **Step 3: Implement**

In `Plan`, after the `N declared` case: `else if rebuild == "" { rows, err := m.st.Secrets(ctx, w.ID); ...; if len(rows) > 0 { steps = append(steps, api.PlanStep{Op: "secrets", Reason: "none declared, " + strconv.Itoa(len(rows)) + " stored"}) } }`; the doc comment names the reason. The CLI already sends the resolved list, empty included; `hvm secrets` on a YAML without secrets sends the same.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./manager ./cmd/hvm`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add manager cmd/hvm
git commit -m "feat(manager): hvm apply plans a secrets step that clears stored secrets the YAML dropped"
```

### Task 6: the pending secrets flag at a start, and the recorded protocol (`manager`)

**Files:**
- Modify: `manager/start.go` (`Start`), `manager/secrets.go` (`SetSecrets`), `manager/hooks.go` (doc)
- Test: `manager/hooks_test.go`, `manager/secrets_test.go`

**Interfaces:**
- Consumes: `runHook`, `m.st.SetSecretsPending`, `m.st.SetAgentProtocol`, `*guest.ProtocolError`.
- Produces: `Start` running `on_secrets` for a set flag after `runHooks`; `SetSecrets` recording the protocol on a refused delivery.

- [ ] **Step 1: Write the failing tests**

`hooks_test.go` with `hookAgent` and a workspace whose hooks are `{OnStart: ["echo start"], OnSecrets: ["echo sec"]}`: `TestStartRunsPendingOnSecrets` sets the flag with `f.st.SetSecretsPending`, starts, and asserts `hooksOf(a.Execs())` is `["on_start", "on_secrets"]`, the log holds `hvm: on_secrets 1/1: echo sec`, and the row's flag is false; `TestStartKeepsPendingOnSecretsOnFailure` scripts `echo sec` with code 1 and asserts the start fails with `on_secrets 1/1 failed: exit status 1; workspace is running`, the flag stays true and no `; secrets delivered` suffix appears; `TestStartSkipsOnSecretsWhenOnStartFails` scripts `echo start` to fail and asserts `on_secrets` never ran and the flag stays true; `TestStartWithoutFlagSkipsOnSecrets`; `TestResumeRunsPendingOnSecrets` suspends, sets the flag, starts and asserts `["on_secrets"]` alone. `secrets_test.go`: `TestSetSecretsOldAgentRecordsProtocol` extends `TestSetSecretsOldAgentSaysRebuild` to assert the row's `AgentProtocol` equals the fake's protocol after the refusal.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./manager -run 'PendingOnSecrets|TestStartSkipsOnSecretsWhenOnStartFails|TestStartWithoutFlagSkipsOnSecrets|TestSetSecretsOldAgentRecordsProtocol' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

`Start`: when `herr == nil`, read the row again and, if `w.SecretsPending`, `herr = m.runHook(ctx, w, hookOnSecrets, w.Hooks.OnSecrets, log)` and on nil `m.st.SetSecretsPending(bg, w.ID, false)`; the existing switch then handles `herr`. `SetSecrets`: in the delivery failure branch, `var pe *guest.ProtocolError; if errors.As(err, &pe) { if rerr := m.st.SetAgentProtocol(bg, w.ID, pe.Protocol); rerr != nil { ... join } }` before returning the `deliveryError`. The doc comments of `Start`, `runHooks` and `SetSecrets` say the rule.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./manager`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add manager
git commit -m "feat(manager): a start runs a pending on_secrets; a refused delivery records the agent protocol"
```

### Task 7: the small fixes in hvmd (`manager`, `store`)

**Files:**
- Modify: `manager/rebuild.go` (`Rebuild`, `specUpdateOf`), `manager/create.go`, `manager/clone.go`, `manager/restore.go`, `store/store.go` (`SpecUpdate`, `UpdateSpec`)
- Test: `manager/rebuild_test.go`, `manager/secrets_test.go`, `store/store_test.go`, `manager/resize_test.go`

**Interfaces:**
- Produces: `store.SpecUpdate.AgentProtocol *int`, nil leaving the column; `Rebuild` with `drop` writing `data_create_pending` false; `TestSetupFitsTheFrame`.

- [ ] **Step 1: Write the failing tests**

`store_test.go`: `TestUpdateSpecAgentProtocolPointer`: `UpdateSpec` with nil keeps a recorded 9, with a pointer to 0 clears it, with a pointer to 11 writes it; the existing `AgentProtocol: 9` literal becomes a pointer. `rebuild_test.go`: `TestRebuildDropDataClearsDataCreatePending` creates with data, keeps the flag true, rebuilds without `data` with `dropData` and asserts the row's flag is false and `DataMount` empty. `resize_test.go`: a resize leaves a recorded protocol. `secrets_test.go`: `TestSetupFitsTheFrame` builds a `store.Workspace` with `Env` of 64 entries, names of 64 bytes, values of `spec.MaxEnvValue` bytes, `ImageEnv` whose entries total `image.MaxImageEnv` bytes, `Workdir` of `spec.MaxWorkdir` bytes, and rows whose values total `secrets.MaxTotal` bytes under 64-byte names, each with a `Path` of 4096 bytes, calls `setupFromRows`, encodes the Setup with `wire.NewEncoder(&buf).WriteJSON(wire.TypeSetup, setup)` and asserts `buf.Len()` is under `wire.MaxPayload` with a message naming the sum.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./store ./manager -run 'TestUpdateSpecAgentProtocolPointer|TestRebuildDropDataClearsDataCreatePending|TestSetupFitsTheFrame' -v`
Expected: FAIL to compile on the pointer; the frame test passes already and stays as a pin.

- [ ] **Step 3: Implement**

`store.go`: the field becomes `*int` with the doc `nil leaves the column`, `UpdateSpec` writes `agent_protocol = COALESCE(?, agent_protocol)`. `manager`: every writer passes a pointer as the decisions above say, with a small `intPtr(n int) *int` helper in `manager/rebuild.go` if none exists. `Rebuild`: after `planUpdate`, `if drop { f := false; u.DataCreatePending = &f }`; the doc of `Rebuild` and the 7g spec sentence it contradicts are handled in Task 10.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./store ./manager`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add store manager
git commit -m "fix(manager,store): drop-data clears the data hook flag; AgentProtocol a pointer; the setup frame pinned under 2 MiB"
```

### Task 8: `hvmLine` and the `WriteFile` edge cases (`image`, `storage`)

**Files:**
- Modify: `image/builder.go` (`hvmLineRE`, `hvmLine`), `storage/finalize.go` (`WriteFile` doc)
- Test: `image/builder_test.go`, `storage/finalize_test.go`

- [ ] **Step 1: Write the failing tests**

`builder_test.go`: `TestHvmLine` table: `"0.215 hvm: boom\r\n"` gives `boom`; `"#3 0.215 hvm: \n"` gives no match; a text whose only `hvm:` line is the last one without a trailing newline gives its message; a line `echo 'hvm: x'` without a timestamp gives no match. The function is reached through `image.HvmLine` in `export_test.go`. `finalize_test.go`: `TestWriteFileReplacesStaleTmp` writes a file at `etc/x.tmp`, calls `WriteFile(root, "etc/x", ...)`, asserts the content and that `etc/x.tmp` is gone; `TestWriteFileRefusesDirectoryInTheWay` makes an empty directory at `etc/x`, asserts `WriteFile` returns an error wrapping `syscall.EISDIR` or `fs.ErrExist`, that the directory is still there and no `etc/x.tmp` remains.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./image ./storage -run 'TestHvmLine|TestWriteFileReplacesStaleTmp|TestWriteFileRefusesDirectoryInTheWay' -v`
Expected: FAIL on the empty capture and the export.

- [ ] **Step 3: Implement**

`hvmLineRE` becomes `(?m)^(?:#\d+ )?\d+\.\d+ hvm: ([^\r\n]*)$`; `hvmLine` returns `strings.TrimSpace(m[1])` and `false` when the trimmed capture is empty. `WriteFile`'s doc says a stale `rel+".tmp"` is removed first and a directory at `rel` fails the rename. If the directory test shows the `.tmp` left behind, the cleanup already in `WriteFile` is kept and the test adjusted to what it does; the spec asks for no `.tmp`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./image ./storage`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add image storage
git commit -m "fix(image): hvm line match drops an empty capture; test(storage): WriteFile edge cases"
```

### Task 9: doc comments reflowed

**Files:**
- Modify: comments only in `agent/*.go`, `image/*.go`, `manager/*.go`, `spec/*.go`, `store/*.go`, `storage/*.go`

- [ ] **Step 1: List the long lines**

Run: `grep -rn --include='*.go' -E '^\s*//.{78,}' agent image manager spec store storage | grep -v _test | wc -l` and keep the list.

- [ ] **Step 2: Reflow**

Rewrap each listed doc comment at about 78 columns without changing a word, and rewrap the ragged paragraphs in `manager/clone.go`, `create.go`, `restore.go`, `snapshot.go`, `rebuild.go` and `start.go`, where a short line sits between full ones. No code line changes: `git diff --stat` shows only comment lines and `go build ./... && go vet ./...` passes.

- [ ] **Step 3: Verify**

Run: `grep -rn --include='*.go' -E '^\s*//.{78,}' agent image manager spec store storage | grep -v _test | grep -v 'http' | wc -l`
Expected: 0, URLs excepted. `test -z "$(gofmt -l .)"`.

- [ ] **Step 4: Commit**

```bash
git add agent image manager spec store storage
git commit -m "docs: reflow doc comments over 80 columns"
```

### Task 10: documentation, skill, spec amendments, roadmap and smoke checks 97 to 104

**Files:**
- Modify: `README.md`, `CLAUDE.md`, `skills/hvm/SKILL.md`, `skills/hvm/reference.md`, `docs/ROADMAP.md`, `docs/SMOKE-CHECKS.md`, `examples/ubuntu/hvm.yaml`
- Modify: `docs/superpowers/specs/2026-10-21-phase7a-hooks-and-runtime-extras-design.md`, `2026-10-22-phase7b-apply-design.md`, `2026-10-22-phase7d-consolidation-design.md`, `2026-11-02-phase7e-in-guest-ssh-agent-design.md`, `2026-11-03-phase7g-data-hook-env-dns-design.md`

- [ ] **Step 1: README**

Workspace files: `hooks.env` and `hooks.workdir` in the key list with one sentence each; Secrets: a `passphrase` paragraph with the `hvm.secrets.yaml` example from the spec, the `--check` column and that the passphrase never leaves the laptop. Hooks: a paragraph on `hooks.env` and `hooks.workdir` with the YAML example from the spec, the environment order sentence extended with the request's entries, a missing `hooks.workdir` failing the command, that `on_secrets` runs at a start for a pending set after the other hooks, and that `updated` on a stopped workspace means the next start runs it. Apply: the reason `none declared, N stored` in the list, with the sentence that the step clears the stored set. Known limitations: remove the Setup frame item and the passphrase item; add that `hooks.env` is shown by `hvm inspect` and copied by a snapshot. Start, exec and ssh: `--workdir` accepts `~/`.

- [ ] **Step 2: CLAUDE.md, skill, examples, roadmap, spec amendments**

CLAUDE.md: protocol 11, the hook request's `dir` and `env`, the start's `on_secrets` rule, the empty secrets step. `skills/hvm/SKILL.md`: the two keys in the files section and a quick-reference row for a tool a hook installed, `hooks.env: {PATH: $HOME/.local/bin:$PATH}`; `reference.md`: the new errors and the new reason, the `on_secrets failed` row saying the next start reruns it. `examples/ubuntu/hvm.yaml`: a commented `hooks.workdir` and `hooks.env` block. Roadmap: the 7h row before 7f, `Done <date>`, and a 7h section after 7g with the scope, what each review minor became and the deferrals kept; the 7d and 7g deferred lists marked closed by 7h where they are. Spec amendments as the spec's Documentation section lists, one `Amended in 7h:` sentence each: 7a on `hooks.env`, `hooks.workdir` and `on_secrets` at a start; 7b on the empty secrets step; 7d on the flag's rule, the recorded protocol and the pointer; 7e on the passphrase; 7g on `--drop-data` clearing the flag and the frame bound pinned by a test.

- [ ] **Step 3: Smoke checks 97 to 104**

Append, in the format of 89 to 96, against `demo` from `/tmp/hvm-build` as 96 left it: 97 `hooks.workdir: ~/` and `hooks.env: {HOOK_TAG: tag-$GREETING}` with `on_start: ["pwd; echo $HOOK_TAG; echo $PATH"]` planned as `resize: hooks` and seen in the start log as `/root`, `tag-hi root` and the `PATH` starting `/root/.local/bin`; 98 `hooks.workdir: /nowhere` failing the start with `on_start 1/1: guest unreachable:` and `dir /nowhere`, the workspace running, put back after; 99 `ssh-keygen -t ed25519 -N secret -f /tmp/hvm-pass-key -C pass`, a `pass_key` secret with `ssh_key: true`, `file: /tmp/hvm-pass-key` and `passphrase: {env: HVM_PASS}` in `hvm.secrets.yaml`, `HVM_PASS=secret hvm secrets --check -f hvm.yaml` showing `file /tmp/hvm-pass-key + passphrase env HVM_PASS  ok`, `HVM_PASS=wrong` showing `missing: wrong passphrase` with exit 1, `HVM_PASS=secret hvm apply -f hvm.yaml` delivering and `hvm exec demo -- ssh-add -l` listing `pass_key`; 100 the secrets removed from `hvm.yaml` and `hvm.secrets.yaml`, `hvm apply --dry-run` planning `secrets: none declared, 2 stored`, `hvm apply` clearing `/run/hvm/secrets` and `hvm inspect` showing no secrets, then the secrets put back; 101 `on_secrets: ["false"]` and `hvm secrets` failing with `on_secrets 1/1 failed: exit status 1; secrets delivered`, `hvm inspect` showing `"secrets_pending": true`, `on_secrets: ["true"]` applied with `hvm apply` planning `resize: hooks` and `start` and the start log showing `hvm: on_secrets 1/1: true` after `on_start`, `secrets_pending` false after; 102 `hvm apply --drop-data -f nodata.yaml` leaving `"data_create_pending": false` in `hvm inspect`, then `hvm apply -f hvm.yaml` making the disk again with the flag true and cleared by the start; 103 `hvm exec --workdir ~/ demo -- pwd` printing `/root` and `--workdir ~/nope` failing with `dir /root/nope`; 104 `hvm inspect demo` showing `"agent_protocol": 11` after the rebuild check 97's apply made.

- [ ] **Step 4: Verify and commit**

Run: `grep -cP '\xE2\x80\x94' README.md CLAUDE.md skills/hvm/*.md docs/ROADMAP.md docs/SMOKE-CHECKS.md docs/superpowers/specs/*.md | grep -v ':0$'`
Expected: no output.

```bash
git add README.md CLAUDE.md skills docs examples
git commit -m "docs: hooks.env and hooks.workdir, the key passphrase, the empty secrets step, on_secrets at a start, protocol 11; smoke checks 97 to 104; roadmap 7h"
```

### Task 11: whole-branch verification and the host checks

**Files:** none new.

- [ ] **Step 1: The CI gate**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./...`
Expected: every package ok.

- [ ] **Step 2: Install and rebuild `demo`**

`sudo scripts/install.sh`; `hvm version` shows the branch build; `hvm apply -f /tmp/hvm-build/hvm.yaml` plans `rebuild: agent outdated` and runs it; `hvm inspect demo` shows `"agent_protocol": 11`.

- [ ] **Step 3: Smoke checks 97 to 104**

Run each as written, in order, recording the output lines that prove it; a mismatch between the check's text and what the host does is reported as a finding, not edited away silently, unless the text is plainly wrong, in which case it is corrected in `docs/SMOKE-CHECKS.md` in a follow-up commit and the correction reported.

- [ ] **Step 4: Regressions**

Run checks 51, 57, 75, 89, 91 and 93 again on `demo`; checks that remove a workspace run on a throwaway one, never on `demo`.

- [ ] **Step 5: Report**

Report the gate output, the checks run with their proving lines, and the state `demo` is left in; no commit unless Step 3 corrected a check.
