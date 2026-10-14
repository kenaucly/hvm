# Phase 4b-2: runtime Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `hvm forward` opens laptop and guest ports to each other through ssh, and secrets declared in `hvm.yaml` and sourced from `hvm.secrets.yaml` reach the guest's tmpfs at every start and on `hvm secrets`, with hvmd as the store.

**Architecture:** Forwarding is a new CLI command that composes the same ssh invocation as `hvm ssh` with `-N` and `-L` or `-R` options and hands over to ssh. Secrets are resolved on the laptop by a new `secrets` package, sent as values in `api.CreateSpec` and on a new `PUT .../secrets` route, kept by hvmd in a new `secrets` table, and delivered inside the `Setup` request every start already sends, which becomes protocol 4; the agent writes them under `/run/hvm` and exports the flagged ones through a profile.d snippet and the exec environment.

**Tech Stack:** Go 1.24, no new dependency, SQLite migration 4, testify, the existing `run.Fake`, `fcapitest` and `guesttest` fakes, the `execve` recorder of `cmd/hvm/ssh_test.go`.

**Spec:** `docs/superpowers/specs/2026-10-14-phase4b2-runtime-design.md`. Two details are pinned here and amended in the spec by Task 8: the names `PATH`, `HOME`, `USER`, `LANG`, `TERM` and `HVM_WORKSPACE` are reserved, since the agent sets them for every exec (`secrets[0].name: PATH is reserved`); and an exported value may not contain a NUL byte, since a shell cannot export one (`secret TOKEN: exported value contains a NUL byte`).

## Global Constraints

- `hvm forward [-R] [--user NAME] NAME SPEC... [-- SSH-ARGS]`: SPEC is `PORT` or `LOCAL:REMOTE`, ports 1 to 65535 (`port must be 1 to 65535`), anything else `bad forward spec "1:2:3"; want PORT or LOCAL:REMOTE`; no SPEC is a usage error (exit 2). ssh runs with `-N`, `-o ExitOnForwardFailure=yes`, then `hvm ssh`'s seven options from `sshArgs`, then one `-L 127.0.0.1:LOCAL:127.0.0.1:REMOTE` per SPEC, or `-R 127.0.0.1:REMOTE:127.0.0.1:LOCAL` under `-R`, then the alias, then the arguments after `--`. Before `execve`, one stderr line per SPEC: `forwarding 127.0.0.1:8080 to demo:3000`, or `forwarding demo:5432 to 127.0.0.1:5432` under `-R`. Prerequisites, files and errors are `hvm ssh`'s.
- `hvm.yaml` `secrets` list entries: `name` matches `^[A-Za-z_][A-Za-z0-9_]*$`, at most 64 bytes, unique, not reserved; `export` bool default false; at most one of `env`, `file`, `command`; never `value`. `hvm.secrets.yaml` is a mapping name to exactly one of `env`, `file`, `command`, `value`; every name must be declared in `hvm.yaml`. Messages: `secrets[1].name: "my-token" is not a valid name; use letters, digits and _`, `secrets[2].name: GITHUB_TOKEN is declared twice`, `secrets[0].name: PATH is reserved`, `secret npmrc: env and file given; use one`, `secret npmrc: one of env, file, command is required` (secrets file: `one of env, file, command, value is required`), `hvm.yaml: secret DEPLOY_KEY: value is not allowed here; put it in hvm.secrets.yaml`, `hvm.secrets.yaml: secret DEPLOY_KEY is not declared in hvm.yaml`. A strict decoder: an unknown field in either file is an error naming it.
- Resolution order per declared name: secrets-file entry, `hvm.yaml` source, environment variable of the secret's own name. `env`: unset or empty is `secret GITHUB_TOKEN: variable GH_TOKEN_WORK is not set`. `file`: `~` expands to the home directory, a relative path resolves against the directory of the file naming it, the bytes are used verbatim; an open error is `secret npmrc: open /home/me/.npmrc: no such file or directory`. `command`: `sh -c COMMAND` in `hvm.yaml`'s directory, stdin `/dev/null`, stderr passed through; one trailing `\n` stripped; `secret OPENAI_API_KEY: command exited with status 1`, `secret OPENAI_API_KEY: command printed nothing`. `value`: as given.
- Limits, checked by `secrets.Check` on the CLI and by hvmd (`ErrInvalid`, 400): a value at most 65536 bytes, `secret DEPLOY_KEY: 70 KiB is over the 64 KiB limit` (KiB rounded up); all values together at most 1048576 bytes, `secrets: 1.2 MiB in all is over the 1 MiB limit` (one decimal); an exported value without NUL.
- Store migration 4: `CREATE TABLE secrets (workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE, name TEXT NOT NULL, export INTEGER NOT NULL, value BLOB NOT NULL, PRIMARY KEY (workspace_id, name));`. Replacing a set is one transaction and bumps `updated_at`.
- Protocol 4: `wire.Setup{Mounts, Secrets []wire.Secret{Name, Export, Value}, User}`, JSON keys `mounts`, `secrets`, `user`; no frame type added; `Done` or `Error` as the reply. `wire.Protocol = 4`. An older agent is refused with the existing `protocol N not supported; run hvm rebuild` texts.
- Guest paths: `/run/hvm` 0755 root; `/run/hvm/secrets` 0700 owned by the default user (root when `User` is ""); `/run/hvm/secrets/NAME` 0400 same owner, written through a temporary file in the same directory and `rename`; files not in the set removed; `/run/hvm/env` 0400 same owner with one `export NAME='VALUE'` line per exported secret, `'` written as `'\''`; no exported secret means no env file. `/run` must be a tmpfs: `setup failed: /run is not a tmpfs` is answered before anything is written. Agent messages: `secret npmrc: write: <os error>`, `user dev: unknown user`.
- hvmd: `Start` sends the rows and the default user in `Setup`; the deadline stage is named `setup` (`setup did not answer within 30s`). `SetSecrets` takes the workspace lock (`ErrBusy` 409 while another action holds it), checks the limits, replaces the rows, delivers once when running; a failed delivery is `secrets stored; delivery failed: <message>; they apply at the next start` wrapping `ErrGuest` (502). `Create` stores, `Rebuild` replaces, `Resize` keeps. `PUT /v1/workspaces/{name}/secrets`, body `{"secrets":[...]}`, answers the workspace. No response, list or error carries a value.
- Messages lower-case, no parentheses, no em-dashes in prose or doc comments; CLI errors print `hvm: <message>` and exit 1, usage errors 2.
- All tests pass without root, KVM, Docker, vsock or a real `/run` and with `-race`. `go build ./... && go vet ./... && test -z "$(gofmt -l .)"` passes at every commit. Every commit ends with the two trailers the session uses. Work happens on the branch `phase4b2-runtime` off `main` in the main checkout, no worktree.

## Review Focus

1. A `file` source whose content ends in a newline, such as a `.npmrc`, reaches the guest byte for byte: only `command` output loses a trailing newline. Test in Task 3.
2. `hvm forward demo 8080 -- -v`: the `-L` options come before the alias and `-v` after it, so ssh treats the extra arguments as its own and not as a remote command. Test in Task 1.
3. A `Setup` whose secret set is empty after an earlier non-empty one removes every file under `/run/hvm/secrets` and `/run/hvm/env`, so a dropped secret is gone, not stale. Test in Task 5.
4. A secret named `PATH` or `HOME` with `export: true` would silently replace what every exec relies on; it is refused at load as reserved. Test in Task 2.
5. `hvm secrets` while a `hvm start` of the same workspace is in flight fails with the busy error and leaves the rows as they were, instead of racing the boot's `Setup`. Test in Task 6.

---

### Task 1: `hvm forward`

**Files:**
- Create: `cmd/hvm/forward.go`, `cmd/hvm/forward_test.go`
- Modify: `cmd/hvm/main.go` (`usage`, `commands`), `README.md` (usage list, a "Port forwarding" paragraph after the `hvm ssh` paragraph, the two known limitations, smoke check 22)

**Interfaces:**
- Consumes: `sshArgs`, `proxyCommand`, `loginUser`, `ensureIdentity`, `writeKnownHost`, `sshDir`, `sshAlias`, `sshLabel`, `errNoHostKey`, `execve`, `executable` from `cmd/hvm/ssh.go` and `cmd/hvm/sshfiles.go`; `recordExec`, `sshEnv`, `fakeSSH`, `runHVM`, `demoWS`, `testKey` from `cmd/hvm/ssh_test.go`.
- Produces:
  ```go
  package main // cmd/hvm
  // forwardSpec is one parsed SPEC.
  type forwardSpec struct{ Local, Remote int }
  // parseForwardSpec parses "PORT" or "LOCAL:REMOTE".
  func parseForwardSpec(s string) (forwardSpec, error)
  // forwardOption is the ssh -L or -R value for f.
  func forwardOption(f forwardSpec, reverse bool) string
  func forward(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error
  // sshLogin does what sshCmd does up to the argv: checks the workspace,
  // resolves the login user, finds ssh and hvm, writes the key files, and
  // returns the ssh path, the option list from sshArgs, and the alias.
  func sshLogin(ctx context.Context, ep *endpoint, name, user string) (ssh string, opts []string, alias string, err error)
  ```

- [ ] **Step 1: Write the failing tests** in `cmd/hvm/forward_test.go`:
  - `TestParseForwardSpec`: `"8080"` gives `{8080, 8080}`; `"8080:3000"` gives `{8080, 3000}`; `"0"`, `"65536:1"` fail with `port must be 1 to 65535`; `"a:b"`, `"1:2:3"`, `""` fail with `bad forward spec "1:2:3"; want PORT or LOCAL:REMOTE` (the spec quoted as given).
  - `TestForwardOption`: `forwardOption({8080, 3000}, false)` is `127.0.0.1:8080:127.0.0.1:3000`; `forwardOption({5432, 15432}, true)` is `127.0.0.1:5432:127.0.0.1:15432`, that is `REMOTE:...:LOCAL`.
  - `TestForwardComposesCommand`: with `sshEnv`, `fakeSSH` and `recordExec` as `TestSSHComposesCommand`, `hvm --socket SOCK forward demo 8080:3000 9000 -- -v` exits 0, prints `forwarding 127.0.0.1:8080 to demo:3000\nforwarding 127.0.0.1:9000 to demo:9000\n` on stderr and nothing on stdout, and records argv `ssh -N -o ExitOnForwardFailure=yes <the seven sshArgs pairs with -l vscode> -L 127.0.0.1:8080:127.0.0.1:3000 -L 127.0.0.1:9000:127.0.0.1:9000 demo.default.hvm -v`; the identity and known_hosts files exist as in the ssh test.
  - `TestForwardReverse`: `hvm --socket SOCK forward -R --user bob demo 5432` records `-R 127.0.0.1:5432:127.0.0.1:5432` and `-l bob`, and prints `forwarding demo:5432 to 127.0.0.1:5432`.
  - `TestForwardErrors`: table as `TestSSHErrors`: stopped workspace `hvm: workspace is stopped`, no host key `hvm: workspace demo has no host key; run hvm rebuild`, bad spec `hvm: bad forward spec "x"; want PORT or LOCAL:REMOTE`, port 0 `hvm: port must be 1 to 65535`; each exits 1, runs no ssh, writes no key file. `hvm forward demo` with no SPEC exits 2 with the usage.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./cmd/hvm -run 'Forward' -v`
Expected: FAIL to compile (`parseForwardSpec` undefined).

- [ ] **Step 3: Implement** `cmd/hvm/forward.go`: `parseForwardSpec` with `strings.Cut` on `:` and `strconv.Atoi`; `forward` splits `--` as `sshCmd` does, parses `-R` and `--user` with `newFlagSet("forward", stderr)` and `parseArgs(fs, args, -1, stderr)`, requires at least two positionals, parses every SPEC before touching the daemon, calls `sshLogin`, prints the lines, closes `ep.client`, and `execve`s `[]string{"ssh", "-N", "-o", "ExitOnForwardFailure=yes"} + opts + per-spec "-L"/"-R" pairs + alias + extra`. Extract `sshLogin` from `sshCmd` in `cmd/hvm/ssh.go` so both use it; `sshCmd`'s behaviour and tests do not change. Register `"forward": forward` in `commands` and add to `usage`, after the `ssh-config` line:

```
  forward [-R] [--user NAME] NAME SPEC... [-- SSH-ARGS]  forward laptop ports to the guest (SPEC is PORT or LOCAL:REMOTE); -R forwards guest ports to the laptop
```

- [ ] **Step 4: Run the tests**

Run: `go test -race ./cmd/hvm`
Expected: PASS, including the unchanged ssh tests.

- [ ] **Step 5: README**: add `hvm forward demo 8080:3000                # laptop 127.0.0.1:8080 to the guest's port 3000, until Ctrl-C; -R goes the other way` to the usage block after the `hvm ssh-config` line; after the `hvm ssh-config` paragraph add a "Port forwarding" paragraph: `hvm forward` runs `ssh -N` through the same `ProxyCommand`, one SPEC per port, `-R` for guest to laptop, `--` for ssh's own `-L`/`-R` forms with bind addresses, one connect session per command, loopback on both ends, the `ssh-config` stanzas give editors the same thing, and the exit status is ssh's; replace the known limitations `No port forwarding: guests are reachable from the host at their address only.` and `Guests cannot reach services on the host, even the owner's own.` with one: `Guests reach the host only through hvm forward -R, which lets a guest port reach a laptop port; nothing else on the host is reachable from a guest.`; add smoke check 22: `hvm forward demo 12222:22 & sleep 2; bash -c 'exec 3<>/dev/tcp/127.0.0.1/12222; head -c 7 <&3'` prints `SSH-2.0`, then `kill %1`; and `hvm forward -R demo 12223:22 & sleep 2; hvm exec demo -- bash -c 'exec 3<>/dev/tcp/127.0.0.1/12223; head -c 7 <&3'` prints `SSH-2.0`, then `kill %1`.

- [ ] **Step 6: Verify and commit**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./cmd/hvm && ! grep -q '—' README.md`
Expected: PASS.

```bash
git add cmd/hvm README.md
git commit -m "feat(hvm): forward ports through ssh"
```

---

### Task 2: `secrets` in `hvm.yaml` and `hvm.secrets.yaml` (`spec`)

**Files:**
- Create: `spec/secrets.go`, `spec/secrets_test.go`, `spec/testdata/secrets/hvm.yaml`, `spec/testdata/secrets/hvm.secrets.yaml`
- Modify: `spec/spec.go` (`Workspace.Secrets`, `Validate`)

**Interfaces:**
- Produces:
  ```go
  package spec
  // Source says where a secret's value comes from; exactly one field is set.
  type Source struct {
  	Env     string `yaml:"env"`
  	File    string `yaml:"file"`    // absolute after Load or LoadSecrets
  	Command string `yaml:"command"`
  	Value   string `yaml:"value"`   // hvm.secrets.yaml only
  }
  // Kind returns "env", "file", "command", "value" or "" for an empty Source.
  func (s Source) Kind() string
  // Secret is one entry of hvm.yaml's secrets list.
  type Secret struct {
  	Name   string `yaml:"name"`
  	Export bool   `yaml:"export"`
  	Source `yaml:",inline"`
  }
  type Workspace struct { ...; Secrets []Secret `yaml:"secrets"` }
  // LoadSecrets reads an hvm.secrets.yaml: a mapping from name to Source,
  // strict, file paths resolved against the file's directory with ~ expanded.
  func LoadSecrets(path string) (map[string]Source, error)
  // CheckOverrides fails for a name in overrides that decls does not declare.
  func CheckOverrides(decls []Secret, overrides map[string]Source) error
  var ReservedNames = []string{"PATH", "HOME", "USER", "LANG", "TERM", "HVM_WORKSPACE"}
  var SecretNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
  ```

- [ ] **Step 1: Write the failing tests** in `spec/secrets_test.go`:
  - `TestLoadSecretsList`: `testdata/secrets/hvm.yaml` holds `name: demo` and the spec's three-entry list; `Load` returns `Secrets` of `{GITHUB_TOKEN, export true, empty Source}`, `{npmrc, false, empty}`, `{OPENAI_API_KEY, true, Source{Command: "op read op://dev/openai/credential"}}`.
  - `TestValidateSecrets`: table over `Workspace` values with the Global Constraints messages: invalid name (`"my-token"`), duplicate, reserved `PATH`, two sources (`env` and `file`), `value` set in `hvm.yaml` (`Validate` says `secret DEPLOY_KEY: value is not allowed here; put it in hvm.secrets.yaml`, and `Load` prefixes it with the file's path as it does every error), a 65-byte name; a `file` source relative path is resolved against the YAML's directory and `~/x` against `$HOME` (set `HOME` with `t.Setenv`).
  - `TestLoadSecretsFile`: `testdata/secrets/hvm.secrets.yaml` holds the spec's example (`GITHUB_TOKEN: {env: GH_TOKEN_WORK}`, `npmrc: {file: ~/.npmrc}`, `DEPLOY_KEY: {value: "..."}`); `LoadSecrets` returns the map with `File` absolute under `$HOME`; an entry with two fields fails `secret npmrc: env and file given; use one`; an empty entry fails `secret npmrc: one of env, file, command, value is required`; an unknown field `foo` fails naming `foo`; a missing file returns an error wrapping `fs.ErrNotExist`.
  - `TestCheckOverrides`: an undeclared name fails `hvm.secrets.yaml: secret DEPLOY_KEY is not declared in hvm.yaml`; declared names pass.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./spec -run 'Secrets|Overrides' -v`
Expected: FAIL to compile.

- [ ] **Step 3: Implement**: `Source.UnmarshalYAML` enforcing known fields as `Data.UnmarshalYAML` does; `Secret.UnmarshalYAML` likewise over `name`, `export`, `env`, `file`, `command`, `value`; `Validate` appends the secrets checks with `secrets[i].name:` and `secrets[i]:` prefixes; `resolvePaths` resolves each `File` against the spec directory after `~` expansion through `os.UserHomeDir`; `LoadSecrets` decodes with `KnownFields(true)` into `map[string]Source`, refuses a second document as `Load` does, checks each entry has exactly one field, and resolves `File` against the file's directory.

- [ ] **Step 4: Run the tests**

Run: `go test -race ./spec`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add spec
git commit -m "feat(spec): secrets list in hvm.yaml and hvm.secrets.yaml"
```

---

### Task 3: resolution and the API types (`secrets`, `api`)

**Files:**
- Create: `secrets/secrets.go`, `secrets/secrets_test.go`
- Modify: `api/api.go`

**Interfaces:**
- Consumes: `spec.Secret`, `spec.Source`, `spec.CheckOverrides`.
- Produces:
  ```go
  package api
  // Secret is one secret as create, rebuild and the secrets route carry it.
  type Secret struct {
  	Name   string `json:"name"`
  	Export bool   `json:"export"`
  	Value  []byte `json:"value"`
  }
  // SecretInfo is a secret as GET reports it: never the value.
  type SecretInfo struct {
  	Name   string `json:"name"`
  	Export bool   `json:"export"`
  }
  // SecretsRequest is the body of PUT /v1/workspaces/{name}/secrets.
  type SecretsRequest struct{ Secrets []Secret `json:"secrets"` }
  type CreateSpec struct { ...; Secrets []Secret `json:"secrets,omitempty"` }
  type Workspace struct { ...; Secrets []SecretInfo `json:"secrets"` }

  package secrets
  const MaxValue = 64 << 10   // bytes per secret
  const MaxTotal = 1 << 20    // bytes per workspace
  // Runner runs a command source: sh -c command in dir, returning stdout.
  type Runner func(command, dir string) ([]byte, error)
  // ShellRunner returns the Runner production uses, stderr passed to w and
  // stdin from /dev/null; a non-zero exit is an *exec.ExitError.
  func ShellRunner(w io.Writer) Runner
  // Resolve resolves every declared secret, overrides first, then the
  // declaration's own source, then env(name). dir is hvm.yaml's directory.
  func Resolve(dir string, decls []spec.Secret, overrides map[string]spec.Source, env func(string) string, run Runner) ([]api.Secret, error)
  // Check validates names, uniqueness, reserved names, the NUL rule for
  // exported values and both size limits; the CLI and hvmd both call it.
  func Check(list []api.Secret) error
  ```

- [ ] **Step 1: Write the failing tests** in `secrets/secrets_test.go` with a fake `env` map and a fake `Runner` that records `(command, dir)`:
  - `TestResolvePrecedence`: decls `GITHUB_TOKEN` (no source, export), `npmrc` (`file` of a temp file holding `//registry\n`), `OPENAI_API_KEY` (`command: op read x`); overrides `GITHUB_TOKEN: {env: GH_TOKEN_WORK}`, `OPENAI_API_KEY: {command: pass show y}`; env `GH_TOKEN_WORK=t1`, `GITHUB_TOKEN=wrong`; the runner returns `sk\n` for `pass show y` and fails the test for `op read x`. Expect `[{GITHUB_TOKEN true "t1"} {npmrc false "//registry\n"} {OPENAI_API_KEY true "sk"}]` in declaration order and the runner called with `dir`.
  - `TestResolveDefaultsToOwnVariable`: a decl with no source and no override reads `env(NAME)`; unset fails `secret GITHUB_TOKEN: variable GITHUB_TOKEN is not set`; an override `env: GH_TOKEN_WORK` unset fails naming `GH_TOKEN_WORK`.
  - `TestResolveValueAndFileErrors`: override `value: v` is used as is; a missing file fails `secret npmrc: open <path>: no such file or directory`.
  - `TestResolveCommandErrors`: exit status 1 (an `*exec.ExitError` built by running `sh -c 'exit 1'` with `ShellRunner(io.Discard)`) fails `secret OPENAI_API_KEY: command exited with status 1`; empty output fails `secret OPENAI_API_KEY: command printed nothing`; output `x\n\n` becomes `x\n`.
  - `TestShellRunner`: `ShellRunner(&buf)("echo out; echo err >&2; pwd", dir)` returns `out\n<dir>\n`, `buf` holds `err\n`.
  - `TestCheck`: a 70 KiB value fails `secret DEPLOY_KEY: 70 KiB is over the 64 KiB limit`; seventeen 64 KiB values fail `secrets: 1.1 MiB in all is over the 1 MiB limit`; an exported value with a NUL fails `secret TOKEN: exported value contains a NUL byte`, the same value unexported passes; duplicate, invalid and reserved names fail with the Task 2 messages prefixed `secrets[i].name:`.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./secrets -v`
Expected: FAIL to compile.

- [ ] **Step 3: Implement** the `api` types and `secrets/secrets.go`; `Resolve` calls `spec.CheckOverrides`, then per decl picks the source, resolves it, and finishes with `Check`.

- [ ] **Step 4: Run the tests**

Run: `go test -race ./secrets ./api ./spec`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add api secrets
git commit -m "feat(secrets): resolve declared secrets from the laptop"
```

---

### Task 4: store migration 4

**Files:**
- Modify: `store/schema.go`, `store/store.go`, `store/store_test.go`, `manager/create.go:122-133` (`insert` passes `nil` for now)

**Interfaces:**
- Produces:
  ```go
  package store
  // Secret is one stored secret of a workspace.
  type Secret struct {
  	Name   string
  	Export bool
  	Value  []byte
  }
  // Create inserts w and its secrets in one transaction.
  func (s *Store) Create(ctx context.Context, w Workspace, secrets []Secret) (Workspace, error)
  // ReplaceSecrets replaces workspace id's secrets in one transaction and
  // bumps updated_at, or returns ErrNotFound.
  func (s *Store) ReplaceSecrets(ctx context.Context, id string, secrets []Secret) error
  // Secrets returns workspace id's secrets in name order.
  func (s *Store) Secrets(ctx context.Context, id string) ([]Secret, error)
  ```

- [ ] **Step 1: Write the failing tests** in `store/store_test.go`:
  - `TestMigrationAddsSecrets`: as `TestMigrationAddsDataDisk` with `migrations[:3]` and version 3; after `Open`, `schemaVersion` is 4, the old row reads back, and `Secrets` of it is empty.
  - `TestSecretsRoundTrip`: `Create` with two secrets returns them from `Secrets` in name order with the bytes intact (include a 0x00 byte and a 70000-byte value: the store has no limit); `ReplaceSecrets` with one secret leaves exactly that one and bumps `UpdatedAt`; with an empty list leaves none; on `"nope"` returns `ErrNotFound`; `Delete` of the workspace removes its rows (query `SELECT count(*) FROM secrets` through `s.db`).

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./store -run 'Secrets' -v`
Expected: FAIL to compile.

- [ ] **Step 3: Implement**: append the migration from Global Constraints to `migrations`; `Create` inserts the rows after `insert` in the same transaction; `ReplaceSecrets` runs `DELETE`, the inserts and the `updated_at` update in one transaction, checking the workspace exists first (`ErrNotFound`); update every `Create` caller (`manager/create.go`'s `insert`, the store tests' helpers) to pass `nil`.

- [ ] **Step 4: Run the tests**

Run: `go build ./... && go test -race ./store ./manager`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add store manager/create.go
git commit -m "feat(store): secrets table, migration 4"
```

---

### Task 5: protocol 4, the agent's secrets writer and `guest.Setup`

**Files:**
- Create: `agent/secrets.go`, `agent/secrets_test.go`, `image/assets/hvm-secrets.sh`
- Modify: `agent/wire/wire.go`, `agent/wire/wire_test.go` (`TestProtocolIsFour`), `agent/agent.go` (`Serve`, the `Setup` case), `agent/mount.go` (`mountMu` renamed `setupMu`), `agent/exec.go` (`ExecRunner.EnvFile`, the environment), `agent/exec_test.go`, `agent/agent_test.go` (`serveSession`), `cmd/hvm-agent/main.go`, `guest/guest.go` (`Setup`, `setupExchange`), `guest/guest_test.go`, `guest/guesttest/server.go` (`Setups`), `image/provision.go` (template, embed), `image/builder.go` (file list), `image/provision_test.go`, `image/builder_test.go`

**Interfaces:**
- Consumes: `lookupUser` from `agent/exec.go`.
- Produces:
  ```go
  package wire
  const Protocol = 4
  type Secret struct {
  	Name   string `json:"name"`
  	Export bool   `json:"export"`
  	Value  []byte `json:"value"`
  }
  type Setup struct {
  	Mounts  []Mount  `json:"mounts"`
  	Secrets []Secret `json:"secrets"`
  	User    string   `json:"user"`
  }

  package agent
  // SecretWriter writes a Setup's secret set for a user.
  type SecretWriter interface {
  	// WriteSecrets makes the secret files match secrets exactly and the
  	// env file hold the exported ones; user "" is root. Errors read
  	// "/run is not a tmpfs", "user dev: unknown user" or
  	// "secret npmrc: write: <os error>".
  	WriteSecrets(user string, secrets []wire.Secret) error
  }
  // RunSecrets is the real SecretWriter under Root, default /run/hvm.
  type RunSecrets struct {
  	Root    string
  	isTmpfs func(dir string) (bool, error) // nil: statfs of Root's parent
  	lookup  func(user string) (uid, gid int, err error)
  }
  // EnvLine returns "export NAME='VALUE'\n" with ' as '\''.
  func EnvLine(name string, value []byte) string
  // ParseEnvFile reads EnvLine output back as NAME=VALUE strings.
  func ParseEnvFile(r io.Reader) ([]string, error)
  type ExecRunner struct { Hostname string; EnvFile string /* "" means /run/hvm/env */ }
  func Serve(ctx context.Context, conn io.ReadWriteCloser, r Runner, mnt Mounter, sw SecretWriter, version string) error

  package guest
  func Setup(ctx context.Context, socketPath string, uid int, req wire.Setup) error

  package guesttest
  // Setups returns every Setup request received so far, in order.
  func (s *Server) Setups() []wire.Setup
  ```

- [ ] **Step 1: Write the failing agent tests** in `agent/secrets_test.go`, with `RunSecrets{Root: t.TempDir() + "/hvm", isTmpfs: yes, lookup: fake}` where the fake maps `""` and `root` to the test's own uid and gid, `dev` to the same ids, and anything else to an error (tests do not run as root, so ownership is asserted through the fake's recorded calls and the modes through `Stat`):
  - `TestWriteSecretsCreatesFiles`: two secrets, one exported with a value `a'b\nc`; `Root/secrets` is 0700, `Root/secrets/TOKEN` is 0400 holding the bytes, `Root/env` is 0400 holding `export TOKEN='a'\''b\nc'\n`; `Root` is 0755; lookup was called with `dev`.
  - `TestWriteSecretsReplacesAndRemoves`: a second call with one renamed secret and no exported ones leaves exactly that file and no env file; a third call with an empty set leaves `Root/secrets` empty.
  - `TestWriteSecretsNotTmpfs`: `isTmpfs` false answers `/run is not a tmpfs` and creates nothing.
  - `TestWriteSecretsUnknownUser`: `user nobody2: unknown user`.
  - `TestEnvLineAndParse`: `ParseEnvFile(strings.NewReader(EnvLine("A", []byte("x'y")) + EnvLine("B", nil)))` is `[]string{"A=x'y", "B="}`.
  - In `agent/agent_test.go`: `TestServeSetupWritesSecretsAfterMounts`: a `Setup` with one mount and one secret calls the fake mounter then a fake `SecretWriter` recording `(user, secrets)` and answers `Done`; a writer error answers `Error` with its message and no `Done`.
  - In `agent/exec_test.go`: `TestExecRunnerExportsEnvFile`: `ExecRunner{EnvFile: path}` with the file holding `EnvLine("TOKEN", "t")` runs `sh -c 'echo $TOKEN $HOME'` and prints `t <home>`; a missing file prints just the home.

- [ ] **Step 2: Write the failing guest tests**: in `guest/guest_test.go` the `Setup` test sends `wire.Setup{Mounts: ..., Secrets: [{"TOKEN", true, "t"}], User: "dev"}` and the fake sees that payload; in `guest/guesttest`, `Setups()` returns the decoded requests and `Mounts()` keeps working. In `image/provision_test.go`, `TestProvisionDockerfileInstallsSecretsSnippet`: the Dockerfile contains `COPY hvm-secrets.sh /etc/profile.d/hvm-secrets.sh`; in `image/builder_test.go`'s `TestBuildWritesKeyFiles`, `hvm-secrets.sh` is written 0644 with the content `# hvm: exported secrets, written by hvm-agent at every start\n[ -r /run/hvm/env ] && . /run/hvm/env\n`. In `agent/wire/wire_test.go`, `TestProtocolIsFour`.

- [ ] **Step 3: Run them to verify they fail**

Run: `go test ./agent/... ./guest/... ./image`
Expected: FAIL to compile.

- [ ] **Step 4: Implement**: the wire types and `Protocol = 4`; `RunSecrets.WriteSecrets` under `setupMu`: tmpfs check through `unix.Statfs` against `unix.TMPFS_MAGIC` on `filepath.Dir(Root)` (`/run`), `MkdirAll` and `Chmod` of `Root` and `Root/secrets`, `Chown` of the directory, each file written with `os.CreateTemp` in the directory, `Chmod(0400)`, `Chown`, `Rename`; a `ReadDir` sweep removing names not in the set; the env file written the same way or removed; `Serve`'s `Setup` case calls `sw.WriteSecrets(req.User, req.Secrets)` after the mounts, with `Error` on failure; `ExecRunner.Start` appends `ParseEnvFile` of `EnvFile` to `cmd.Env` after the fixed five entries and before `TERM`, a missing file adding nothing; `cmd/hvm-agent/main.go` passes `agent.RunSecrets{}` and `agent.ExecRunner{Hostname: hostname}`; `guest.Setup` and `setupExchange` take `wire.Setup`; the asset file and its `COPY` line in the provisioning template after the `hvm.conf` line; `writeProvisionContext` writes it 0644.

- [ ] **Step 5: Run the tests**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./agent/... ./guest/... ./image ./cmd/hvm-agent ./manager`
Expected: PASS. The module must build at this commit, so `manager/start.go`'s `setupLoop` and `waitForAgent` take a `wire.Setup` and `boot` passes `wire.Setup{Mounts: mounts}`; the manager's existing `Mounts()` assertions keep passing and Task 6 fills the rest of the request.

- [ ] **Step 6: Commit**

```bash
git add agent guest image cmd/hvm-agent manager/start.go
git commit -m "feat(agent): protocol 4, Setup delivers secrets to /run/hvm"
```

---

### Task 6: hvmd stores and delivers secrets (`manager`, `daemon`)

**Files:**
- Create: `manager/secrets.go`, `manager/secrets_test.go`
- Modify: `manager/create.go`, `manager/start.go`, `manager/rebuild.go`, `manager/resize.go`, `manager/manager.go` (`toAPI`, `Config` unchanged), `manager/start_test.go`, `manager/rebuild_test.go`, `manager/resize_test.go`, `manager/manager_test.go` (fixture helper), `daemon/server.go` (`Manager` interface, route), `daemon/server_test.go` (fake manager, route tests)

**Interfaces:**
- Consumes: `store.Secret`, `Store.Create`, `Store.ReplaceSecrets`, `Store.Secrets`, `secrets.Check`, `guest.Setup(ctx, path, uid, wire.Setup)`, `guesttest.Server.Setups`.
- Produces:
  ```go
  package manager
  // SetSecrets replaces ownerUID's workspace name's secrets and, when it
  // runs, delivers them at once.
  func (m *Manager) SetSecrets(ctx context.Context, ownerUID int, name string, list []api.Secret) (api.Workspace, error)
  // setupRequest builds the Setup a start sends: the data mount, the
  // workspace's secrets and its default user.
  func (m *Manager) setupRequest(ctx context.Context, w store.Workspace) (wire.Setup, error)

  package daemon // Manager interface gains:
  SetSecrets(ctx context.Context, ownerUID int, name string, list []api.Secret) (api.Workspace, error)
  ```

- [ ] **Step 1: Write the failing manager tests**; add `func (f *fixture) createWithSecrets(t, owner, name string, list []api.Secret) api.Workspace` beside `createWithData`:
  - In `manager/start_test.go`: `TestStartDeliversSecrets`: a workspace created with secrets `[{TOKEN, true, "t"}]` and default user `dev` (set through `f.r.output` of the `getent` command as `TestCreateRecordsDefaultUser` does) starts, and `f.agent.Setups()` has one request `{Mounts: nil, Secrets: [{TOKEN true "t"}], User: "dev"}`; `TestStartSetupHangIsNamed` now expects `setup did not answer within` in `last_error`; the start-without-data test asserts a `Setup` with no mounts and no secrets is still sent (rename it `TestStartWithoutDataDiskSendsEmptySetup`).
  - In `manager/secrets_test.go`: `TestSetSecretsStoredWhenStopped`: rows replaced, `Setups()` empty, the returned workspace lists `Secrets: [{TOKEN true}]`; `TestSetSecretsDeliversWhenRunning`: after a start, `SetSecrets` with a new value sends a second `Setup` carrying the mounts, the new set and the user, and the rows hold the new value; `TestSetSecretsDeliveryFailureKeepsRows`: with `guesttest.FailingSetup(... "secret TOKEN: write: boom")` for the second request the error is `secrets stored; delivery failed: secret TOKEN: write: boom; they apply at the next start`, `errors.Is(err, ErrGuest)`, and `Secrets()` holds the new set; `TestSetSecretsBusyDuringStart`: take `Lock(m, 1000, "demo")` and assert `ErrBusy` and unchanged rows; `TestSetSecretsLimits`: a 70 KiB value is `ErrInvalid` with `secret DEPLOY_KEY: 70 KiB is over the 64 KiB limit`; `TestSetSecretsNotFound`: `store.ErrNotFound`.
  - In `manager/rebuild_test.go`: `TestRebuildReplacesSecrets`: a rebuild whose `CreateSpec` carries a different list leaves exactly that list. In `manager/resize_test.go`: `TestResizeKeepsSecrets`: a resize with `Secrets` in the spec leaves the rows alone. In `manager/manager_test.go`: `toAPI` lists `Secrets` as `[]api.SecretInfo` in name order (through `Get`), and an empty list marshals as `[]` not `null`.

- [ ] **Step 2: Write the failing daemon tests** in `daemon/server_test.go`: `TestSetSecretsAnswersTheWorkspace`: `PUT /v1/workspaces/demo/secrets` with `{"secrets":[{"name":"TOKEN","export":true,"value":"dA=="}]}` reaches the fake's `setSecrets` with the decoded bytes and answers 200 with the workspace; the response body does not contain `"value"`; `TestSetSecretsErrorMapping`: `ErrInvalid` 400, `ErrBusy` 409, `ErrGuest` 502, `store.ErrNotFound` 404; `TestSetSecretsRejectsANonJSONBody`: 400 `bad request: secrets request: ...` in the style of the resize test; `?owner=` as the other routes.

- [ ] **Step 3: Run them to verify they fail**

Run: `go test ./manager ./daemon -run 'Secrets|Setup' -v`
Expected: FAIL to compile.

- [ ] **Step 4: Implement**: `setupRequest` reading `Store.Secrets` and converting to `wire.Secret`; `boot` calls it and passes the request to `waitForAgent`; `stageData` becomes `stageSetup = "setup"`; `Create` converts `cs.Secrets` through `secrets.Check` (wrapping `ErrInvalid`) and passes `[]store.Secret` to `Store.Create`; `Rebuild` calls `ReplaceSecrets` right after `UpdateSpec`; `Resize` ignores `cs.Secrets`; `SetSecrets` as the spec's hvmd section says, delivering with `guest.Setup` once, whose own 5 s reply timeout bounds the wait, through the jail path from `m.cfg.VsockSocket(jail, jc.UID)` as `openSession` computes it; `toAPI` fills `Secrets` from `Store.Secrets` (a read error logs at warn and leaves it empty, as the host key read does silently); the daemon route `PUT ws+"/{name}/secrets"` with `readRequest(r.Body, "secrets request", &req)`, and the `Manager` interface and fake.

- [ ] **Step 5: Run the tests**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./manager ./daemon ./store`
Expected: PASS.

- [ ] **Step 6: Commit**

```bash
git add manager daemon
git commit -m "feat(hvmd): store secrets, deliver them at start and on demand"
```

---

### Task 7: `hvm secrets`, `--secrets` and the client

**Files:**
- Create: `cmd/hvm/secrets.go`, `cmd/hvm/secrets_test.go`, `examples/ubuntu/hvm.secrets.yaml`, `examples/ubuntu/.gitignore`
- Modify: `client/client.go`, `client/client_test.go`, `cmd/hvm/commands.go` (`specFlag`, `loadBuildSpec`, `create`, `rebuild`, `resize`), `cmd/hvm/main.go` (`usage`, `commands`), `cmd/hvm/main_test.go`, `examples/ubuntu/hvm.yaml`, `api/api.go` (path comment)

**Interfaces:**
- Consumes: `secrets.Resolve`, `secrets.ShellRunner`, `spec.LoadSecrets`, `api.SecretsRequest`.
- Produces:
  ```go
  package client
  // SetSecrets replaces the workspace name's secrets and returns it.
  func (c *Client) SetSecrets(ctx context.Context, name string, list []api.Secret) (api.Workspace, error)

  package main // cmd/hvm
  // specFlags parses -f (required) and --secrets (default: hvm.secrets.yaml
  // next to the -f file when it exists, else none).
  func specFlags(name string, args []string, stderr io.Writer) (path, secretsPath string, err error)
  // resolveSecrets loads secretsPath when it is not "" and resolves ws's
  // declarations with the process environment and ShellRunner(stderr).
  func resolveSecrets(ws *spec.Workspace, secretsPath string, getenv func(string) string, stderr io.Writer) ([]api.Secret, error)
  func secretsCmd(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error
  ```

- [ ] **Step 1: Write the failing client test** `TestSetSecretsPutsJSON` in `client/client_test.go`: `PUT /v1/workspaces/demo/secrets`, `Content-Type: application/json`, body `{"secrets":[{"name":"TOKEN","export":true,"value":"dA=="}]}`, decodes the workspace; a 400 surfaces as `*client.Error`.

- [ ] **Step 2: Write the failing CLI tests** against the fake daemon of `main_test.go`, with a temp directory holding `hvm.yaml` (`name: demo`, `secrets: [{name: TOKEN, export: true}, {name: npmrc}]`) and `hvm.secrets.yaml` (`npmrc: {file: ./npmrc}`) and the file `npmrc` holding `reg\n`, `getenv` giving `TOKEN=t`:
  - `TestSecretsCommandUpdates`: `hvm secrets -f DIR/hvm.yaml` sends the PUT with `[{TOKEN true "t"} {npmrc false "reg\n"}]` and prints `secrets of demo updated\n` when the returned workspace is stopped, plus `delivered\n` when it is running.
  - `TestSecretsCommandFlag`: `--secrets OTHER` reads that file instead; a missing default file is fine; an unset `TOKEN` prints `hvm: secret TOKEN: variable TOKEN is not set` and exits 1 with no request made.
  - `TestCreateSendsSecrets`: `hvm create -f DIR/hvm.yaml` puts the resolved list in the multipart `spec` part; `TestRebuildSendsSecrets` likewise; `TestResizeIgnoresSecrets`: `hvm resize -f DIR/hvm.yaml` with `TOKEN` unset still succeeds and sends no `secrets` field.
  - `TestInspectShowsSecretInfo`: the JSON has `"secrets": [{"name": "TOKEN", "export": true}]` as the daemon returned it.
  - `hvm secrets` without `-f` exits 2 with the usage.

- [ ] **Step 3: Run them to verify they fail**

Run: `go test ./client ./cmd/hvm -run 'Secrets|SendsSecrets|IgnoresSecrets' -v`
Expected: FAIL to compile.

- [ ] **Step 4: Implement**: `client.SetSecrets` modelled on `Resize` with `http.MethodPut`; `specFlags` replacing `specFlag` (its two callers updated); `loadBuildSpec` returning the `*spec.Workspace` too, or a sibling helper, so `create` and `rebuild` call `resolveSecrets` before `buildctx.Pack` and `resize` never does; `secretsCmd` loading the spec, resolving, calling `SetSecrets` and printing the two lines; `"secrets": secretsCmd` in `commands`; usage lines:

```
  create -f hvm.yaml [--secrets FILE]   build and register a workspace; secrets come from hvm.secrets.yaml next to it
  rebuild -f hvm.yaml [--secrets FILE]  rebuild a stopped workspace from a fresh build; its data disk is kept
  secrets -f hvm.yaml [--secrets FILE]  resolve the YAML's secrets on this machine and store them; a running workspace gets them at once
```

and the `api.PathWorkspaces` comment listing `/secrets`. `examples/ubuntu/hvm.yaml` gains `secrets: [{name: GITHUB_TOKEN, export: true}]`; `examples/ubuntu/hvm.secrets.yaml` holds `GITHUB_TOKEN:\n  env: GITHUB_TOKEN\n`; `examples/ubuntu/.gitignore` holds `hvm.secrets.yaml\n`. Since the example now declares a secret, `hvm create -f examples/ubuntu/hvm.yaml` needs `GITHUB_TOKEN` set; smoke check 1 in Task 8 says so.

- [ ] **Step 5: Run the tests**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./client ./cmd/hvm`
Expected: PASS.

- [ ] **Step 6: Commit**

```bash
git add client cmd/hvm examples api/api.go
git commit -m "feat(hvm): secrets command and --secrets on create and rebuild"
```

---

### Task 8: documentation, roadmap and spec amendments

**Files:**
- Modify: `README.md`, `CLAUDE.md`, `docs/INSTALL.md`, `docs/ROADMAP.md`, `docs/superpowers/specs/2026-10-13-phase4a-interactive-shell-design.md`, `docs/superpowers/specs/2026-10-14-phase4b2-runtime-design.md`

- [ ] **Step 1: README**: in the `hvm.yaml` paragraph add `secrets`; add a "Secrets" section after the `data` paragraph covering: the `secrets` list with `name` and `export`, the optional team-default source, `hvm.secrets.yaml` next to it with `env`, `file`, `command` and `value`, the precedence rule with the three-line override example from the spec, `.gitignore` advice, that hvmd keeps the values and every start delivers them so a reboot or a start from another machine needs no laptop, `hvm secrets -f hvm.yaml` to rotate, `/run/hvm/secrets/NAME` 0400 owned by the default user, exported ones in login shells and `hvm exec`, the three shell limits from the spec's security notes, the size limits, and that `hvm resize` leaves secrets alone; in smoke check 1 prefix the create with `GITHUB_TOKEN=x`; add smoke checks 23 to 25: 23 `hvm exec demo -- cat /run/hvm/secrets/GITHUB_TOKEN` prints `x` and `hvm ssh demo -- 'bash -lc "echo \$GITHUB_TOKEN"'` prints `x`, `hvm exec demo -- sh -c 'echo $GITHUB_TOKEN'` prints `x`, and `hvm exec demo -- stat -c %a:%U /run/hvm/secrets/GITHUB_TOKEN` prints `400:root`; 24 `GITHUB_TOKEN=y hvm secrets -f examples/ubuntu/hvm.yaml` prints `secrets of demo updated` and `delivered`, and the `cat` now prints `y`; 25 `hvm stop demo; hvm start demo` and the `cat` still prints `y` with `GITHUB_TOKEN` unset in the shell. Update the first known limitation's protocol text to say protocol 4 is current and a protocol 3 workspace is rebuilt. Add a limitation: `hvm secrets` needs the YAML and the secrets file; there is no re-resolve from stored sources.

- [ ] **Step 2: CLAUDE.md**: in "Guest sessions", `protocol 3` becomes `protocol 4` and `Setup, which mounts the data disk at every start` becomes `Setup, which mounts the data disk and writes the workspace's secrets under /run/hvm at every start`; in "Create", add that secrets are resolved on the CLI and stored by hvmd; in "Remote contexts", add `hvm forward` beside `hvm ssh` as a command that hands over to the system ssh.

- [ ] **Step 3: INSTALL**: the intro's `(phase 4a complete: build, run, hvm exec, hvm ssh, remote contexts)` becomes `(phase 4b complete: build, run, hvm exec, hvm ssh, remote contexts, data disks, port forwarding, secrets)`.

- [ ] **Step 4: ROADMAP**: the status row `4b-2 | Runtime: port forwarding, secrets | Done 2026-10-14` (the date of the merge); replace the "4b-2: runtime" section with a paragraph naming the spec and this plan and what shipped, and replace the yamux note with: `Port forwarding rides the system ssh through hvm forward, one ssh session per command as hvm ssh, so yamux inside dial-stdio is not needed.`

- [ ] **Step 5: spec amendments**: in the 4a spec, after `4b's port forwarding uses the same session kind`, add `Amended in 4b-2: port forwarding rides ssh through hvm forward instead; the connect session kind still serves only port 22.`; in the 4b-2 spec's YAML section add `Amended in 4b-2: the names PATH, HOME, USER, LANG, TERM and HVM_WORKSPACE are reserved, since the agent sets them for every exec; an exported value may not contain a NUL byte.`

- [ ] **Step 6: Verify and commit**

Run: `grep -n '—' README.md CLAUDE.md docs/INSTALL.md docs/ROADMAP.md docs/superpowers/specs/2026-10-13-phase4a-interactive-shell-design.md docs/superpowers/specs/2026-10-14-phase4b2-runtime-design.md; go test -count=1 ./scripts`
Expected: no grep output; PASS.

```bash
git add README.md CLAUDE.md docs
git commit -m "docs: port forwarding and secrets; roadmap 4b-2 done"
```

---

### Task 9: whole-branch verification

- [ ] **Step 1: Full suite**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./... && go test -count=1 ./scripts`
Expected: PASS, `TestRelease` included.

- [ ] **Step 2: Protocol and copy sweep**

Run: `grep -rn 'protocol 3\|Protocol: 3\|mountMu\|stageData' --include=*.go --include=*.md . | grep -v 'superpowers/specs\|superpowers/plans\|ROADMAP'`
Expected: no output, except README lines that explain a protocol 3 workspace is rebuilt.

- [ ] **Step 3: Host checks**, on this KVM host after `sudo scripts/install.sh`: README smoke checks 1, 2, 22, 23, 24 and 25, and a workspace left from 4b-1 refused at start with `agent: protocol 3 not supported; run hvm rebuild` and starting after `hvm rebuild`. Record the outcomes in the ledger; no commit.
