# Phase 7e: in-guest ssh agent Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A secret flagged `ssh_key: true` in `hvm.yaml` is loaded into an in-memory ssh agent inside `hvm-agent` at every start, resume and delivery, served on `/run/hvm/ssh/agent.sock`, so `git` and `ssh` in the guest, `hvm exec`, the hooks and every login shell sign with the workspace's keys whether or not a laptop is attached, while the laptop's forwarded agent stays reachable as `SSH_AUTH_SOCK_FORWARDED`.

**Architecture:** Ten tasks, bottom up: the key parse and the test keys in `internal/sshkey`; protocol 9 in `agent/wire`; the flag through `spec`, `api` and `secrets`, with the parse in `secrets.Check` and `secrets.Report`; migration 10 in `store`; the flag through hvmd's rows, infos, `Setup` and equality in `manager`; the `Keyring` in `agent`, then its wiring into `WriteSecrets`; the profile snippet in `image`; the docs with smoke checks 75 to 80; the host checks. No new frame type and no CLI code: the CLI's `hvm inspect` and `hvm secrets --check` pick the flag up through `api` and `secrets`.

**Tech Stack:** Go 1.24, no new dependency: `golang.org/x/crypto/ssh` and `golang.org/x/crypto/ssh/agent` are in the module already; testify; `guesttest` and the `manager` fixture; `run.Fake`.

**Spec:** `docs/superpowers/specs/2026-11-02-phase7e-in-guest-ssh-agent-design.md`. Details decided here and not in the spec:

- The parse lives in `internal/sshkey`, which the CLI, hvmd and the agent all import: `ParsePrivate(value []byte) (any, error)` wraps `ssh.ParseRawPrivateKey` and returns one of two sentinel errors whose texts are the spec's messages after the `secret NAME: ` prefix, `ErrPassphrase`, `key has a passphrase; decrypt it with a command source or ssh-keygen -p on a copy`, for a `*ssh.PassphraseMissingError`, and `ErrNotKey`, `not an openssh private key`, for any other error. Callers wrap as `fmt.Errorf("secret %s: %w", name, err)`; `secrets.Report` puts the bare sentinel in `Status.Err`, so the table reads `missing: not an openssh private key`. A parse failure is never `optional, missing`: `Resolve` fails on a bad flagged value whether or not the entry is optional, since the value resolved and `Check` refused it, so `Report` clears `Optional` on a Status whose error is the parse's, and the table exits 1 for it. Test keys come from a new `internal/sshkey/sshkeytest` package so four test packages share them.
- `agent/sshagent.go` imports `golang.org/x/crypto/ssh/agent` as `sshagent`, since the file's own package is `agent`.
- `agent.Keyring` is `struct { Dir string; ... }`, `Dir` the socket directory, its socket `Dir/agent.sock`; `Socket() string` returns that path, and the env line carries it, so a test under a temporary `Root` asserts `Root/ssh/agent.sock` and production gets `/run/hvm/ssh/agent.sock`. Its chown is by path, `func(path string, uid, gid int) error`, nil meaning `os.Chown`, since a bound socket cannot be opened as a file; `agent/export_test.go` gains `NewKeyring(dir string, chown func(path string, uid, gid int) error) *Keyring`. `Load` with at least one key adds the keys to the ring first, then brings the listener up, so a client never connects to an empty ring; the socket is bound at `Dir/.agent.sock.tmp`, chmodded 0600, chowned and renamed over `Dir/agent.sock`, which replaces a stale socket file without following it.
- `RunSecrets.Keys` nil: when the set holds no flagged secret and no package-level keyring has been made yet, nothing is made and nothing is touched; a flagged secret makes the package-level keyring under `Root/ssh` once, through `sync.Once`, and from then on every `WriteSecrets` loads it, with no keys included, which removes the socket and the directory. A fresh guest without a key therefore never creates `/run/hvm/ssh`, and the existing tests that build a `RunSecrets` without `Keys` touch no socket.
- `WriteSecrets` parses the flagged values right after the name check and before the user lookup, so a refused set writes nothing, as the spec's rule says; the keyring is loaded last, after `placeCopies`, so a listener that cannot come up leaves the files written and the copies placed, the spec's mixed set.
- The env line is `EnvLine("SSH_AUTH_SOCK", []byte(keys.Socket()))`, after the exported secrets' lines, so `ParseEnvFile` reads it like any other entry and `ExecRunner` injects it as today.
- `api.Secret` and `api.SecretInfo` carry `SSHKey bool` with the tag `ssh_key,omitempty`, so `hvm inspect` shows `"ssh_key": true` on a flagged secret and nothing on the others; the JSON of an unflagged secret is byte for byte what 7c sends.
- The snippet is tested through `image/export_test.go`'s `SecretsProfile`, the embedded bytes, with `/run/hvm/env` replaced by a temporary path, run under `sh`.

## Global Constraints

- Exact texts: `secret NAME: not an openssh private key`; `secret NAME: key has a passphrase; decrypt it with a command source or ssh-keygen -p on a copy`; `agent: setup failed: secret NAME: not an openssh private key`; `ssh agent: <error>`; the YAML key `ssh_key`; the JSON field `ssh_key`; the column `ssh_key`; the env line `export SSH_AUTH_SOCK='/run/hvm/ssh/agent.sock'`; the variable `SSH_AUTH_SOCK_FORWARDED`; the reserved names `SSH_AUTH_SOCK` and `SSH_AUTH_SOCK_FORWARDED`.
- The socket is `/run/hvm/ssh/agent.sock`, 0600, in `/run/hvm/ssh`, 0700, both owned by the Setup's user; both exist exactly while at least one key is loaded.
- `wire.Protocol` is 9; a `wire.Secret` without the flag marshals exactly as under protocol 8.
- The key's comment in the ring is the secret's name, so `ssh-add -l` names it.
- Messages lower-case, no parentheses, no em-dashes anywhere in code, docs or comments; doc comments and README prose wrap at about 80 columns.
- Tests never name a real absolute path, even as a negative case: every path a test touches is under `t.TempDir()`. The suite runs as root on the development host.
- All tests pass without root, KVM or Docker and with `-race`; a test that needs a unix socket skips with a message when the bind fails, as the pty and vsock tests skip. `go build ./... && go vet ./... && test -z "$(gofmt -l .)"` passes at every commit. Smoke checks are appended, never renumbered.
- Branch `phase7e-ssh-agent` off `main` in the main checkout, never a worktree. Every commit message ends with the line `Co-Authored-By: Claude Fable 5.1 <noreply@anthropic.com>`.

## Review Focus

1. A `command:` source trims one trailing newline, so a key whose PEM lost its final newline must still parse, and a key with CRLF line ends must too. Test in Task 1.
2. Two flagged secrets of which the second is not a key: `WriteSecrets` writes no file, no env line and loads nothing, and the error names the second. Test in Task 7.
3. A set that drops the key while a client holds a connection to the agent: `Load` with no keys removes the socket and the directory, a new dial fails, and the env file loses its `SSH_AUTH_SOCK` line in the same `WriteSecrets`. Tests in Tasks 6 and 7.
4. A stale socket file at `Dir/agent.sock` from an agent that crashed: the bind succeeds and the new socket answers. Test in Task 6.
5. A flagged secret that also has a `path`: the copy is written at the path and the key is loaded, and `hvm inspect` shows both `path` and `ssh_key`. Tests in Tasks 5 and 7.

---

### Task 1: the key parse and the test keys (`internal/sshkey`)

**Files:**
- Modify: `internal/sshkey/sshkey.go`
- Create: `internal/sshkey/sshkeytest/keys.go`
- Test: `internal/sshkey/sshkey_test.go`

**Interfaces:**
- Produces: `var ErrPassphrase = errors.New("key has a passphrase; decrypt it with a command source or ssh-keygen -p on a copy")`; `var ErrNotKey = errors.New("not an openssh private key")`; `func ParsePrivate(value []byte) (any, error)`, the key `ssh.ParseRawPrivateKey` returns, or an error that `errors.Is` one of the two.
- Produces in `sshkeytest`: `func Ed25519(t testing.TB) (pem []byte, pub ssh.PublicKey)`, a fresh unencrypted OpenSSH ed25519 key; `func RSA(t testing.TB) []byte`, a 2048-bit RSA key in the OpenSSH format; `func Encrypted(t testing.TB) []byte`, an ed25519 key under the passphrase `pass`. Each marshals with `ssh.MarshalPrivateKey` or `ssh.MarshalPrivateKeyWithPassphrase` and `pem.EncodeToMemory`.

- [ ] **Step 1: Write the failing tests**

Add `TestParsePrivate` to `internal/sshkey/sshkey_test.go`:

- `ParsePrivate(sshkeytest.Ed25519(t))` returns a `*ed25519.PrivateKey` or `ed25519.PrivateKey` and no error; `ParsePrivate(sshkeytest.RSA(t))` returns a `*rsa.PrivateKey`.
- `ParsePrivate(bytes.TrimRight(pem, "\n"))` and `ParsePrivate(bytes.ReplaceAll(pem, []byte("\n"), []byte("\r\n")))` both succeed.
- `ParsePrivate(sshkeytest.Encrypted(t))` returns an error that `errors.Is` `ErrPassphrase`, with `EqualError` `key has a passphrase; decrypt it with a command source or ssh-keygen -p on a copy`.
- `ParsePrivate([]byte("ghp_token"))`, `ParsePrivate(nil)` and `ParsePrivate` of the key's public line each return an error that `errors.Is` `ErrNotKey`, `EqualError` `not an openssh private key`.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./internal/sshkey -run TestParsePrivate`
Expected: FAIL to compile on `ParsePrivate` and `sshkeytest`.

- [ ] **Step 3: Implement `ParsePrivate` and the `sshkeytest` package**

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/sshkey/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/sshkey
git commit -m "feat(sshkey): ParsePrivate tells an unencrypted openssh key from a passphrase-protected one and from anything else; test keys"
```

### Task 2: protocol 9 (`agent/wire`)

**Files:**
- Modify: `agent/wire/wire.go`
- Test: `agent/wire/wire_test.go`

**Interfaces:**
- Produces: `wire.Secret.SSHKey bool` with the tag `json:"ssh_key,omitempty"`; `wire.Protocol = 9`.

- [ ] **Step 1: Write the failing tests**

In `agent/wire/wire_test.go` every `assert.Equal(t, 8, Protocol)` becomes 9, and `TestProtocolNineFields` is added after `TestProtocolEightFields`: `Secret{Name: "k", Value: []byte("v"), SSHKey: true}` marshals to `{"name":"k","export":false,"value":"dg==","ssh_key":true}`, and `Secret{Name: "k", Value: []byte("v")}` to `{"name":"k","export":false,"value":"dg=="}`; both round-trip through `NewEncoder`'s `WriteJSON` and `Frame.Unmarshal`.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./agent/wire`
Expected: FAIL on the protocol number and the `SSHKey` field.

- [ ] **Step 3: Implement**

Set `Protocol = 9` with the comment saying 9 adds a secret's `ssh_key` flag, which an agent of 8 would silently ignore; add the field to `Secret` with a doc sentence: with `SSHKey`, the value is an unencrypted OpenSSH private key the agent also loads into its ssh agent under the secret's name.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./agent/... ./guest/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add agent/wire
git commit -m "feat(wire): protocol 9, a secret's ssh_key flag"
```

### Task 3: the flag in the YAML, the API and the resolver (`spec`, `api`, `secrets`, `cmd/hvm` tests)

**Files:**
- Modify: `spec/secrets.go`, `api/api.go`, `secrets/secrets.go`
- Test: `spec/secrets_test.go`, `api/api_test.go`, `secrets/secrets_test.go`, `cmd/hvm/secrets_test.go`

**Interfaces:**
- Consumes: `sshkey.ParsePrivate`, `sshkey.ErrPassphrase`, `sshkey.ErrNotKey` from Task 1.
- Produces: `spec.Secret.SSHKey bool` under `yaml:"ssh_key"`, read by `UnmarshalYAML` and in `knownKeys`; `spec.ReservedNames` gains `"SSH_AUTH_SOCK"` and `"SSH_AUTH_SOCK_FORWARDED"` at the end; `api.Secret.SSHKey bool` and `api.SecretInfo.SSHKey bool`, both `json:"ssh_key,omitempty"`; `secrets.Resolve` copies the flag into each `api.Secret`; `secrets.Check` parses every flagged value; `secrets.Report` parses a flagged value that resolved and puts the sentinel in `Status.Err`.

- [ ] **Step 1: Write the failing tests**

`spec/secrets_test.go`:
- `TestLoadSecretsListSSHKey`: a YAML with `- name: git_ssh_key\n  ssh_key: true\n  path: ~/.ssh/id_ed25519` loads with `SSHKey: true` and `Path: "~/.ssh/id_ed25519"`; `ssh_key: true` with `export: true`, `owner: dev` and `mode: "0600"` loads without error; an unknown key `agent: true` is still refused with the `field agent not found in type spec.Secret` message.
- In `TestValidateSecrets`'s reserved loop, add `assert.Contains(t, ReservedNames, "SSH_AUTH_SOCK")` and `assert.Contains(t, ReservedNames, "SSH_AUTH_SOCK_FORWARDED")`; the loop already asserts `secrets[0].name: <n> is reserved` for each.

`api/api_test.go`, `TestSecretSSHKeyOmitted`: `json.Marshal(Secret{Name: "k", Value: []byte("v")})` has no `ssh_key`; `Secret{Name: "k", SSHKey: true, Value: []byte("v")}` contains `"ssh_key":true`; the same two for `SecretInfo`.

`secrets/secrets_test.go`:
- In `TestCheck`: `Check([]api.Secret{{Name: "K", SSHKey: true, Value: sshkeytest.Ed25519(t)}})` and the RSA key pass; `{Name: "K", SSHKey: true, Value: []byte("ghp_x")}` fails `secret K: not an openssh private key`; `{Name: "K", SSHKey: true, Value: sshkeytest.Encrypted(t)}` fails `secret K: key has a passphrase; decrypt it with a command source or ssh-keygen -p on a copy`; `{Name: "K", Value: []byte("ghp_x")}` without the flag passes; two bad flagged entries report both lines joined by `\n` in order.
- `TestResolveCarriesSSHKey`: a declaration `{Name: "K", SSHKey: true}` with override `{Value: string(sshkeytest.Ed25519(t))}` resolves to an `api.Secret` with `SSHKey: true`; with the value `x` `Resolve` fails `secret K: not an openssh private key`.
- In `TestReport`: a flagged declaration whose source gives `x` has `Status{Name: "K", Source: "value", Err: sshkey.ErrNotKey}`; one whose source gives the encrypted key has `Err: sshkey.ErrPassphrase`; one whose source gives a good key has `Err` nil; one whose source does not resolve keeps the resolve error, not the parse's, and keeps `Optional` as declared; a flagged `Optional: true` declaration whose source gives `x` has `Optional: false` and `Err: sshkey.ErrNotKey`, as `Resolve` fails on it too.

`cmd/hvm/secrets_test.go`, in `TestSecretsCheckTable`: a third spec `checkA + "  - name: K\n    ssh_key: true\n    env: K\n"` with `K` set to `nope` prints the `K` row as `env K` and `missing: not an openssh private key`, exit 1, and the value `nope` is not in the output.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./spec ./api ./secrets ./cmd/hvm -run 'SSHKey|TestCheck|TestReport|TestValidateSecrets|TestSecretsCheckTable'`
Expected: FAIL to compile on `SSHKey`.

- [ ] **Step 3: Implement**

`spec`: the field, the raw struct's field, the `knownKeys` entry after `mode`, the two reserved names. `api`: the two fields after `Export`. `secrets`: `Resolve` sets `SSHKey: d.SSHKey`; `Check`, in the per-secret loop after the NUL check, `if s.SSHKey { if _, err := sshkey.ParsePrivate(s.Value); err != nil { errs = append(errs, fmt.Errorf("secret %s: %w", s.Name, err)) } }`; `Report`, when `resolveOne` succeeded and `d.SSHKey`, sets `Err` to the parse's error and `Optional` to false. `Status`'s doc comment says so.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./spec ./api ./secrets ./cmd/hvm`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add spec api secrets cmd/hvm
git commit -m "feat(spec,api,secrets): the ssh_key flag; Check and Report refuse a value that is not an unencrypted openssh key; two reserved names"
```

### Task 4: migration 10 (`store`)

**Files:**
- Modify: `store/schema.go`, `store/store.go`
- Test: `store/store_test.go`

**Interfaces:**
- Produces: `store.Secret.SSHKey bool`, written by `insertSecrets` and read by `querySecrets` for both tables, so `Create`, `ReplaceSecrets`, `Secrets`, `CreateSnapshot` and `SnapshotSecrets` carry it.

- [ ] **Step 1: Write the failing tests**

`TestMigrationAddsSSHKey`, on the pattern of `TestMigrationAddsBuildSecretsDigest`: apply `migrations[:9]`, set the version to 9, insert a workspace, a secret row for it and a snapshot with a `snapshot_secrets` row, each without an `ssh_key` column; `Open` brings the version to 10 and both `Secrets` and `SnapshotSecrets` read the rows back with `SSHKey` false.

`TestSecretsSSHKeyRoundTrip`: `Create` with `[]Secret{{Name: "A", Value: []byte("1")}, {Name: "K", Value: []byte("k"), SSHKey: true, Path: "~/.ssh/id"}}` reads back equal through `Secrets`; `ReplaceSecrets` with the flag cleared reads back false; `CreateSnapshot` with the flagged row reads back through `SnapshotSecrets` with `SSHKey` true.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./store -run 'SSHKey'`
Expected: FAIL to compile on `SSHKey`.

- [ ] **Step 3: Implement**

Append migration 10: `ALTER TABLE secrets ADD COLUMN ssh_key INTEGER NOT NULL DEFAULT 0;\nALTER TABLE snapshot_secrets ADD COLUMN ssh_key INTEGER NOT NULL DEFAULT 0;`. Add the field to `Secret`, the column to `insertSecrets`'s statement and `querySecrets`'s select, scanned as an int like `export`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./store`
Expected: PASS, `TestOpenMigratesAndIsIdempotent` included.

- [ ] **Step 5: Commit**

```bash
git add store
git commit -m "feat(store): migration 10, the ssh_key flag on secrets and snapshot_secrets"
```

### Task 5: hvmd carries the flag (`manager`)

**Files:**
- Modify: `manager/secrets.go`
- Test: `manager/secrets_test.go`, `manager/snapshot_test.go` or `manager/clone_test.go`

**Interfaces:**
- Consumes: `store.Secret.SSHKey` from Task 4, `wire.Secret.SSHKey` from Task 2, `api.Secret.SSHKey` and `api.SecretInfo.SSHKey` from Task 3.
- Produces: `secretRows` copies the flag into `store.Secret`; `secretInfos` into `api.SecretInfo`; `setupFromRows` into `wire.Secret`; `secretsEqual` compares it.

- [ ] **Step 1: Write the failing tests**

- `TestSetupFromRows`: a row `{Name: "K", Value: key, SSHKey: true, Path: "~/.ssh/id"}` gives `wire.Secret{Name: "K", Value: key, SSHKey: true, Path: "~/.ssh/id"}`.
- `TestSetSecretsSSHKeyFlagChangeStores`: a workspace created with `{Name: "K", Value: sshkeytest.Ed25519(t)}`; `SetSecrets` with the same value and `SSHKey: true` returns `unchanged` false, the rows carry the flag, and `got.Secrets` is `[]api.SecretInfo{{Name: "K", SSHKey: true}}`; the same call again returns `unchanged` true.
- `TestStartCarriesSSHKey`: with `guesttest.Mounting` as the agent, a workspace created with the flagged key starts, and the last `f.agent.Setups()` entry's `Secrets` is `[]wire.Secret{{Name: "K", Value: key, SSHKey: true}}`.
- `TestCreateRefusesBadSSHKey`: `Create` with `{Name: "K", SSHKey: true, Value: []byte("x")}` fails with an error that `errors.Is` `ErrInvalid` and whose text contains `secret K: not an openssh private key`, and no workspace row exists after.
- In the existing snapshot and clone tests, or a new `TestSnapshotCarriesSSHKey`: take a snapshot of a workspace with the flagged row, clone it, and `secretRows` of the clone carry `SSHKey` true; restore into another stopped workspace likewise.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./manager -run 'SSHKey|TestSetupFromRows'`
Expected: FAIL, the flag not carried.

- [ ] **Step 3: Implement**

Four one-field additions in `manager/secrets.go`: `secretRows`, `secretInfos`, `setupFromRows` and `secretsEqual`. Update `secretsEqual`'s doc comment to list the flag.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./manager`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add manager
git commit -m "feat(manager): the ssh_key flag through rows, infos, Setup and the unchanged rule"
```

### Task 6: the keyring (`agent`)

**Files:**
- Create: `agent/sshagent.go`
- Modify: `agent/export_test.go`
- Test: `agent/sshagent_test.go`

**Interfaces:**
- Produces: `type LoadedKey struct { Name string; Key any }`; `type Keyring struct { Dir string; ... }` with `func (k *Keyring) Load(keys []LoadedKey, uid, gid int) error`, `func (k *Keyring) Close() error` and `func (k *Keyring) Socket() string`, `Dir/agent.sock`. Unexported: `chown func(path string, uid, gid int) error`, nil meaning `os.Chown`; the `agent.Agent` ring made by `agent.NewKeyring()` on first use; the `net.Listener`; a mutex.
- Produces in `export_test.go`: `func NewKeyring(dir string, chown func(path string, uid, gid int) error) *Keyring`.

`Load` replaces the ring's contents, `RemoveAll` then one `Add` of `agent.AddedKey{PrivateKey: k.Key, Comment: k.Name}` per key, an `Add` error returned as `ssh agent: <error>`. With at least one key and no listener up: `Dir` made 0700 through `makeDir` and chowned; the socket bound at `Dir/.agent.sock.tmp` with `net.Listen("unix", ...)`, chmodded 0600, chowned, renamed to `Dir/agent.sock`; a failure is `ssh agent: <error>` with the temporary file removed. The accept loop runs in a goroutine and serves each connection with `agent.ServeAgent(ring, conn)` in its own goroutine, closing the connection after. With no keys: close the listener if up, remove `Dir/agent.sock` and `Dir`, each ignoring `fs.ErrNotExist`; a `Dir` that is not empty is an error `ssh agent: <error>`. `Close` closes the listener and waits for nothing; the serving goroutines end with their connections.

- [ ] **Step 1: Write the failing tests**

`agent/sshagent_test.go`, each test making a `Keyring` under `t.TempDir()` with a recording chown, and a helper `dialAgent(t, sock) agent.ExtendedAgent` that dials the socket and returns `agent.NewClient(conn)`; a helper `skipWithoutUnixSocket(t)` that binds a throwaway socket in `t.TempDir()` and skips with the error when the bind fails:

- `TestKeyringServesKeys`: load `ed` and `rsa` under the names `git_ssh_key` and `deploy` with uid 2001, gid 3001; `Socket()` is `Dir/agent.sock`; the directory is mode 0700 and the socket 0600; the chowns recorded are the directory and the socket, each 2001, 3001; `List()` through the client returns two keys whose `Comment`s are `git_ssh_key` and `deploy` and whose `Marshal()` equal the public keys'; `Sign` of `[]byte("data")` with the ed25519 key verifies with `pub.Verify`.
- `TestKeyringReplacesSet`: load `ed`, then load `rsa` alone: `List()` has one key, the RSA one; the socket path is unchanged and the first client, still connected, sees the new list too.
- `TestKeyringEmptySetRemovesSocket`: load `ed`, hold a client, load nothing: `Dir/agent.sock` and `Dir` are gone, a new dial fails, and a second load of nothing is not an error.
- `TestKeyringReplacesStaleSocket`: before the first load, `net.Listen("unix", Dir/agent.sock)` and close the listener, leaving the file; load `ed`: the dial succeeds and `List()` has one key.
- `TestKeyringTwoClients`: two clients connected at once each `List()` one key; one client's connection closed mid-way does not affect the other.
- `TestKeyringRefusesBadKey`: load `LoadedKey{Name: "k", Key: "not a key"}` fails with an error whose text starts with `ssh agent: `, and no socket exists.
- `TestKeyringClose`: after `Close`, a new dial fails; the socket file may remain.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./agent -run TestKeyring`
Expected: FAIL to compile on `NewKeyring`.

- [ ] **Step 3: Implement `agent/sshagent.go` and the export**

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./agent -run TestKeyring -count=3`
Expected: PASS, no race.

- [ ] **Step 5: Commit**

```bash
git add agent/sshagent.go agent/sshagent_test.go agent/export_test.go
git commit -m "feat(agent): Keyring, an in-memory ssh agent on a unix socket that exists while a key is loaded"
```

### Task 7: `WriteSecrets` parses, loads and exports the agent (`agent`)

**Files:**
- Modify: `agent/secrets.go`, `agent/export_test.go`
- Test: `agent/secrets_test.go`

**Interfaces:**
- Consumes: `Keyring`, `LoadedKey` from Task 6; `sshkey.ParsePrivate` from Task 1; `wire.Secret.SSHKey` from Task 2.
- Produces: `RunSecrets.Keys *Keyring`, nil meaning the package-level keyring under `Root/ssh` as decided above; `export_test.go`'s `NewRunSecrets` gains a trailing `keys *Keyring` parameter.

- [ ] **Step 1: Write the failing tests**

Update every `NewRunSecrets` call in the agent tests to pass `nil` for `keys`, and add a `secretsWithKeys(t) (RunSecrets, root, *fakeLookup, *Keyring)` helper that passes a `Keyring` under `root/ssh` with the fake lookup's chown adapted to the path signature. Then:

- `TestWriteSecretsLoadsSSHKey`: `WriteSecrets("dev", []wire.Secret{{Name: "git_ssh_key", Value: ed, SSHKey: true}, {Name: "TOKEN", Export: true, Value: []byte("t")}})`: the file `root/secrets/git_ssh_key` holds the key; the env file is exactly `EnvLine("TOKEN", "t") + EnvLine("SSH_AUTH_SOCK", root/ssh/agent.sock)`; `dialAgent` lists one key with the comment `git_ssh_key`; the keyring's directory and socket are chowned to `devUID`, `devGID`.
- `TestWriteSecretsEnvFileForKeyAlone`: a flagged key and no exported secret: the env file holds the `SSH_AUTH_SOCK` line alone, mode 0440, owned by root with the user's group as today's env file is.
- `TestWriteSecretsNoKeyNoSocketLine`: a set without a flagged secret, after one with: the env file has no `SSH_AUTH_SOCK` line, `root/ssh` is gone; with nothing exported either, the env file is removed.
- `TestWriteSecretsRefusesBadKey`: `[]wire.Secret{{Name: "A", Value: []byte("1")}, {Name: "K", Value: []byte("x"), SSHKey: true}}` fails with `secret K: not an openssh private key`, nothing under `root` exists and the keyring has no socket; the encrypted key fails with `secret K: key has a passphrase; decrypt it with a command source or ssh-keygen -p on a copy`.
- `TestWriteSecretsKeyWithPath`: a flagged key with `Path: "~/.ssh/id"`: the copy exists at `home/dev/.ssh/id` and the agent lists the key.
- `TestWriteSecretsKeyringFailureAfterFiles`: a `Keyring` whose `Dir` is a regular file under `root`, so the directory cannot be made: `WriteSecrets` fails with an error starting `ssh agent: `, and the secret files and the env file exist.
- `TestWriteSecretsNilKeysWithoutKeyTouchesNothing`: `NewRunSecrets(root, record, yes, lookup, chown, nil, nil)` with an unflagged set succeeds and `root/ssh` does not exist.
- `TestServeSetupFailedNamesKey` in `agent/agent_test.go`, if `Serve`'s error path is not already pinned for a `WriteSecrets` error: a `fakeSecrets` returning `errors.New("secret K: not an openssh private key")` makes the Setup answer an `Error` frame with that text, which hvmd prefixes as `agent: setup failed: `.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./agent -run 'TestWriteSecrets'`
Expected: FAIL to compile on the new `NewRunSecrets` arity.

- [ ] **Step 3: Implement**

In `WriteSecrets`: after the name check, `for _, sec := range secrets { if sec.SSHKey { key, err := sshkey.ParsePrivate(sec.Value); if err != nil { return fmt.Errorf("secret %s: %w", sec.Name, err) }; loaded = append(loaded, LoadedKey{Name: sec.Name, Key: key}) } }`; resolve `keys := s.Keys`, and when nil, `keys = packageKeyring(filepath.Join(root, "ssh"))` only if `len(loaded) > 0` or the package keyring already exists, else leave `keys` nil; after the exported lines, `if len(loaded) > 0 { env.WriteString(EnvLine("SSH_AUTH_SOCK", []byte(keys.Socket()))) }`; after `placeCopies` succeeded, `if keys != nil { if err := keys.Load(loaded, uid, gid); err != nil { return err } }`. Update the method's doc comment with the parse, the env line and the load. In `cmd/hvm-agent/main.go` nothing changes: `agent.RunSecrets{}` keeps `Keys` nil.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./agent/... && go build ./cmd/hvm-agent`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add agent cmd/hvm-agent
git commit -m "feat(agent): WriteSecrets loads flagged secrets into the keyring and exports SSH_AUTH_SOCK"
```

### Task 8: the profile snippet (`image`)

**Files:**
- Modify: `image/assets/hvm-secrets.sh`, `image/export_test.go`
- Test: `image/provision_test.go`

**Interfaces:**
- Produces in `export_test.go`: `var SecretsProfile = secretsProfile`.

- [ ] **Step 1: Write the failing tests**

`TestSecretsProfileSocketPrecedence`, skipping with a message when `exec.LookPath("sh")` fails: write `strings.ReplaceAll(string(image.SecretsProfile), "/run/hvm/env", envPath)` to `dir/hvm-secrets.sh`, with `envPath` under `t.TempDir()`, then for each case run `sh -c '. DIR/hvm-secrets.sh; printf "%s|%s" "${SSH_AUTH_SOCK-unset}" "${SSH_AUTH_SOCK_FORWARDED-unset}"'` with `cmd.Env` holding `PATH` and, when the case says so, `SSH_AUTH_SOCK=/tmp-fwd/agent.1`:

| env file | forwarded socket | output |
| --- | --- | --- |
| `export SSH_AUTH_SOCK='/run/hvm/ssh/agent.sock'` | set | `/run/hvm/ssh/agent.sock\|/tmp-fwd/agent.1` |
| `export SSH_AUTH_SOCK='/run/hvm/ssh/agent.sock'` | unset | `/run/hvm/ssh/agent.sock\|unset` |
| `export TOKEN='t'` | set | `/tmp-fwd/agent.1\|unset` |
| none | set | `/tmp-fwd/agent.1\|unset` |
| `export SSH_AUTH_SOCK='/run/hvm/ssh/agent.sock'` | set to the same path | `/run/hvm/ssh/agent.sock\|unset` |

Also assert `_hvm_sock` is unset after sourcing, and `TestProvisionDockerfileInstallsSecretsSnippet` still passes.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./image -run TestSecretsProfile`
Expected: FAIL to compile on `SecretsProfile`.

- [ ] **Step 3: Implement**

Replace `image/assets/hvm-secrets.sh` with the spec's snippet, byte for byte, and add the export.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./image`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add image
git commit -m "feat(image): the profile snippet keeps a forwarded agent as SSH_AUTH_SOCK_FORWARDED when the in-guest agent wins"
```

### Task 9: documentation, skill, example, spec amendments, roadmap and smoke checks 75 to 80

**Files:**
- Modify: `README.md`, `CLAUDE.md`, `docs/SMOKE-CHECKS.md`, `docs/ROADMAP.md`, `skills/hvm/SKILL.md`, `skills/hvm/reference.md`, `examples/ubuntu/hvm.yaml`, `docs/superpowers/specs/2026-10-21-phase7a-hooks-and-runtime-extras-design.md`, `docs/superpowers/specs/2026-10-22-phase7c-build-secrets-design.md`, `docs/superpowers/specs/2026-10-22-phase7d-consolidation-design.md`

- [ ] **Step 1: README**

Secrets section: after the `path` paragraph and before "Build secrets", an `ssh_key` paragraph with the example entry

```yaml
  - name: git_ssh_key
    ssh_key: true
    file: ~/.ssh/id_ed25519_work
```

saying the value must be an unencrypted OpenSSH private key, loaded into an ssh agent inside the guest at every start, resume and delivery and served on `/run/hvm/ssh/agent.sock`, which exists exactly while a key is loaded; `ssh-add -l` in the guest names it after the secret; the key leaves the agent only as signatures, while the file under `/run/hvm/secrets` is readable by the owner as every secret is, so an entry that wants only the agent's exposure gives no `path`; the precedence rule, login shells, `hvm exec` and hooks see the in-guest socket whenever a key is loaded, and a login with a forwarded agent keeps it as `SSH_AUTH_SOCK_FORWARDED`, `SSH_AUTH_SOCK=$SSH_AUTH_SOCK_FORWARDED git push` for a laptop-only key; the non-login rule, `hvm ssh demo -- cmd` keeps the forwarded socket and gets the in-guest one through `bash -l` or by sourcing `/run/hvm/env`; the passphrase refusal with its message and the `command:` source or `ssh-keygen -p` on a copy as the way; `ssh-add -D` or `ssh-add` by hand change the ring until the next start or delivery. The reserved-names sentence gains `SSH_AUTH_SOCK` and `SSH_AUTH_SOCK_FORWARDED`. The `hvm secrets --check` paragraph says a flagged value that is not an unencrypted key reports `missing: not an openssh private key` or the passphrase message, exit 1.

Start, exec and ssh section: after the forwarding sentences, the sleeping-laptop story in two sentences: a process started from an `hvm ssh` login inherits that session's forwarded socket, which sshd removes when the laptop sleeps and the session dies, so a long-running process such as an AI agent goes keyless; a secret flagged `ssh_key: true` gives the workspace an agent of its own that such a process keeps, see "Secrets".

Hooks section: the sentence on the hook environment says hooks get the in-guest agent when the workspace holds a key. Commands block: the `hvm inspect` comment unchanged; the `hvm secrets --check` comment unchanged.

Known limitations: the protocol bullet's last sentence becomes `The release with the in-guest ssh agent speaks protocol 9: a workspace built before it, refused with agent: protocol 8 not supported; run hvm rebuild, starts again after one hvm rebuild.`; the hooks bullet's agent sentence becomes: hooks and `hvm exec` get no forwarded laptop agent, only the in-guest one when a key is flagged, and a step that needs a laptop-only key runs through `hvm ssh demo -- CMD`; a new bullet: a flagged key must be an unencrypted OpenSSH private key, certificates are not loaded, and a suspended workspace's memory file on the host holds the keys, as it holds the secrets tmpfs.

- [ ] **Step 2: CLAUDE.md, example, skill**

`CLAUDE.md` guest sessions paragraph: `protocol 9`; after the `Setup` description, that `Setup` loads the secrets flagged `ssh_key` into the agent's in-memory keyring on `/run/hvm/ssh/agent.sock` and exports `SSH_AUTH_SOCK` in `/run/hvm/env` while a key is loaded; the last sentence of the ssh part becomes: hooks and `hvm exec` get the in-guest agent when the workspace holds a key and never the laptop's. `examples/ubuntu/hvm.yaml`: the secrets comment's reserved list gains the two names, and after the `GIT_SSH_KEY` block a commented entry

```yaml
  # - name: git_ssh_key
  #   ssh_key: true       # loaded into an ssh agent in the guest; must be an unencrypted OpenSSH key
  #   file: ~/.ssh/id_ed25519_work
```

`spec/example_test.go` still passes since the entry is commented. `skills/hvm/SKILL.md`: the secrets schema gains `ssh_key: true  # loaded into an in-guest ssh agent on /run/hvm/ssh/agent.sock; unencrypted OpenSSH key only` on the `deploy_key` entry's pattern; a new row `Keys that survive a laptop sleep` with `ssh_key: true` on the entry, `ssh-add -l` naming the secret, login shells, `hvm exec` and hooks using it, the forwarded agent as `SSH_AUTH_SOCK_FORWARDED`, non-login shells keeping the forwarded one; the row `Use the laptop's ssh keys in the guest` ends with: hooks and `hvm exec` get the in-guest agent when the workspace holds a flagged key, never the laptop's. `skills/hvm/reference.md`: the errors table gains `secret NAME: not an openssh private key` and the passphrase message with the fix, decrypt with a `command:` source or `ssh-keygen -p` on a copy; the guest bullet names `/run/hvm/ssh/agent.sock` and the two variables; the hooks bullet's `no ssh agent` becomes `the in-guest ssh agent when a key is flagged, never the laptop's`; the protocol row says `agent: protocol 8 not supported; run hvm rebuild` is what a pre-7e workspace prints.

- [ ] **Step 3: Smoke checks 75 to 80**

Append after check 74, every command run on `demo` only, the example's default user being root:

75. From the repository root, `hvm rm --force demo` if it exists, `rm -rf /tmp/hvm-build && cp -r examples/ubuntu /tmp/hvm-build && cd /tmp/hvm-build`, `rm -f /tmp/hvm-agent-key* && ssh-keygen -q -t ed25519 -N '' -f /tmp/hvm-agent-key`, then `printf '  - name: git_ssh_key\n    ssh_key: true\n    file: /tmp/hvm-agent-key\n' >> hvm.yaml`. `GITHUB_TOKEN=x hvm create -f hvm.yaml && hvm start demo`; `hvm exec demo -- ssh-add -l` prints one line whose `SHA256:` fingerprint equals the one `ssh-keygen -lf /tmp/hvm-agent-key.pub` prints and which ends in `git_ssh_key (ED25519)`; `hvm exec demo -- sh -c 'echo $SSH_AUTH_SOCK'` prints `/run/hvm/ssh/agent.sock`; `hvm exec demo -- stat -c '%a %U' /run/hvm/ssh /run/hvm/ssh/agent.sock` prints `700 root` and `600 root`; `hvm exec demo -- grep -rlF "$(sed -n 2p /tmp/hvm-agent-key)" /etc /usr /srv /root /home /var /opt` prints nothing and exits 1; `hvm inspect demo` shows `"ssh_key": true` on `git_ssh_key` and none on `GITHUB_TOKEN`.
76. With an ssh agent holding a key where `hvm` runs, `hvm ssh demo -- 'bash -l -c "echo \$SSH_AUTH_SOCK; echo \$SSH_AUTH_SOCK_FORWARDED"'` prints `/run/hvm/ssh/agent.sock` and a `/tmp/ssh-` path; `hvm ssh demo -- 'bash -l -c "ssh-add -l"'` lists `git_ssh_key` alone; `hvm ssh demo -- 'bash -l -c "SSH_AUTH_SOCK=\$SSH_AUTH_SOCK_FORWARDED ssh-add -l"'` lists the laptop's key; `hvm ssh demo -- ssh-add -l`, a non-login shell, lists the laptop's key.
77. `hvm exec demo -- sh -c 'apt-get update -qq && apt-get install -y -qq tmux >/dev/null'`, then `hvm ssh demo -- 'bash -l -c "tmux new -d -s keep \"while sleep 2; do ssh-add -l >> /tmp/keep.log 2>&1; done\""'` and `hvm ssh demo -- 'tmux new -d -s fwd "while sleep 2; do ssh-add -l >> /tmp/fwd.log 2>&1; done"'`; both ssh sessions have ended. After `sleep 6`, `hvm exec demo -- tail -n 1 /tmp/keep.log` prints the `git_ssh_key` line and `hvm exec demo -- tail -n 1 /tmp/fwd.log` prints `Could not open a connection to your authentication agent.`: the process started from a login shell kept its keys when its ssh session died, the one on the forwarded socket did not. `hvm exec demo -- tmux kill-server`.
78. `ssh-keygen -q -t ed25519 -N '' -f /tmp/hvm-agent-key2 && sed -i 's|/tmp/hvm-agent-key$|/tmp/hvm-agent-key2|' hvm.yaml`, then `GITHUB_TOKEN=x hvm secrets -f hvm.yaml` prints `secrets of demo updated` and `delivered`, and `hvm exec demo -- ssh-add -l` lists key2's fingerprint alone. `ssh-keygen -q -t ed25519 -N pass -f /tmp/hvm-agent-key3 && sed -i 's|/tmp/hvm-agent-key2$|/tmp/hvm-agent-key3|' hvm.yaml`: `GITHUB_TOKEN=x hvm secrets -f hvm.yaml` fails with `hvm: secret git_ssh_key: key has a passphrase; decrypt it with a command source or ssh-keygen -p on a copy`, exit 1, and `GITHUB_TOKEN=x hvm secrets --check -f hvm.yaml` prints that text after `missing: ` in the `STATUS` column, exit 1; `echo nope > /tmp/hvm-agent-key4 && sed -i 's|/tmp/hvm-agent-key3$|/tmp/hvm-agent-key4|' hvm.yaml` fails the same two commands with `not an openssh private key`; `hvm exec demo -- ssh-add -l` still lists key2. `sed -i 's|/tmp/hvm-agent-key4$|/tmp/hvm-agent-key2|' hvm.yaml`.
79. `hvm suspend demo && hvm start demo`, then `hvm exec demo -- ssh-add -l` lists key2 and `hvm exec demo -- sh -c 'echo $SSH_AUTH_SOCK'` prints `/run/hvm/ssh/agent.sock`.
80. `sed -i '/^    ssh_key: true$/d' hvm.yaml`, then `GITHUB_TOKEN=x hvm secrets -f hvm.yaml` prints `secrets of demo updated`; `hvm exec demo -- ssh-add -l` prints `Could not open a connection to your authentication agent.` and exits 2; `hvm exec demo -- test ! -e /run/hvm/ssh` succeeds; `hvm exec demo -- cat /run/hvm/secrets/git_ssh_key` prints key2; with the laptop's agent, `hvm ssh demo -- 'bash -l -c "ssh-add -l; echo \${SSH_AUTH_SOCK_FORWARDED-unset}"'` lists the laptop's key and prints `unset`.

- [ ] **Step 4: Roadmap and spec amendments**

`docs/ROADMAP.md`: status row `7e | In-guest ssh agent: a secret flagged ssh_key is loaded into an agent inside hvm-agent on /run/hvm/ssh/agent.sock, protocol 9, the forwarded agent kept as SSH_AUTH_SOCK_FORWARDED | Done <date>` after the 7c row; in the 7c section's `Deferred to later` list, the `Agent forwarding into hvm exec and hooks.` item gains `Amended in 7e: exec and hooks get the in-guest agent for the keys the workspace holds; see 7e below. A relayed laptop agent stays deferred.`; a `### 7e: in-guest ssh agent` section after 7c's, on its pattern, naming the spec and this plan, what shipped with smoke checks 75 to 80, the spec's `Decisions carried in` as decided during design, and the out-of-scope list as deferred, with 7d, designed and not yet implemented, named as the phase that follows. The 7a spec's out-of-scope sentence on agent forwarding into `hvm exec` and hooks gets `Amended in 7e:` saying they get the workspace's own agent for flagged keys, the relay still deferred. The 7c spec's two sentences, line 19's `hvm exec and hooks still get no agent, as ruled in 7a` and line 21's out-of-scope item, get the same `Amended in 7e:`. The 7d spec's documentation paragraph on the `7e` roadmap row and its out-of-scope `7e` item get `Amended in 7e:` saying 7e shipped as the in-guest agent, the relay and the apply lock moving to a later phase, and that 7d's migration becomes 11 and its smoke checks 81 to 88, since 7e took 10 and 75 to 80.

- [ ] **Step 5: Verify and commit**

Run: `grep -rnP "\xe2\x80\x94" README.md CLAUDE.md docs skills examples | grep -v superpowers/plans` prints nothing; `go test ./spec ./scripts` passes, the example and the skill being stat'ed.

```bash
git add README.md CLAUDE.md docs skills examples
git commit -m "docs: the in-guest ssh agent, ssh_key, SSH_AUTH_SOCK_FORWARDED, protocol 9; smoke checks 75 to 80; roadmap 7e"
```

### Task 10: whole-branch verification and the host checks

- [ ] **Step 1: The CI gate**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./...`
Expected: all PASS.

- [ ] **Step 2: Install on the host**

Run: `sudo scripts/install.sh`, then `hvm version` shows the branch's version for `hvm` and `hvmd`. Every existing workspace now needs `hvm stop`, `hvm rebuild` and `hvm start` once; `sbx-claude` is rebuilt only when Dmitry says so.

- [ ] **Step 3: Smoke checks**

Run checks 75 to 80 from `docs/SMOKE-CHECKS.md`, then 22 to 25, 57 and 74 again. `demo` is the only workspace the checks use. Record each check's result and any deviation in the ledger; a deviation is a defect to fix on the branch before the final review, not a note.
