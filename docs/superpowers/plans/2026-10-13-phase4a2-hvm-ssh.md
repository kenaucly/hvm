# Phase 4a-2: hvm ssh Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `hvm ssh demo` logs into a workspace's own sshd as the image's user with no setup, locally or through a context, and `hvm ssh-config` makes an editor's remote-SSH work.

**Architecture:** hvmd generates one ed25519 keypair per owner and one host keypair per workspace at create and bakes both into the provisioning layer with an sshd listening on the guest's loopback. A new `connect` endpoint upgrades an HTTP connection to the agent's `Connect 22` byte pipe (shipped in 4a-1), and `hvm dial-guest` relays that pipe as an ssh `ProxyCommand`. `hvm ssh` fetches the owner's key and the host key over the already-authenticated API, writes them where OpenSSH wants them, and replaces itself with the system `ssh`.

**Tech Stack:** Go 1.24, `golang.org/x/crypto/ssh` (key encoding, the one new dependency), `crypto/ed25519`, SQLite migration, system OpenSSH client, testify.

**Spec:** `docs/superpowers/specs/2026-10-13-phase4a-interactive-shell-design.md`, the 4a-2 half named in its "Execution" section. 4a-1 (protocol 2, pty, agent `Connect` sessions, credits, `hvm exec -t`) is merged; nothing in `agent/` or `agent/wire` changes here.

## Global Constraints

- One new dependency: `golang.org/x/crypto v0.47.0` (it requires `x/sys v0.40.0` and `x/term v0.39.0`, below the pinned `v0.41.0` and `v0.40.0`, so `go.mod` gains one line and bumps nothing; `go 1.24.0` stays).
- Key files: owner `/var/lib/hvm/keys/<uid>/id_ed25519` and `.pub` (directory 0700, key 0600, `.pub` 0644, root-owned, created at the first create or `GET /v1/ssh-key` by that owner, never removed); host `/var/lib/hvm/vms/<id>/ssh_host_ed25519_key` and `.pub` (0600 and 0644, gone with the directory on `Remove`). Private keys are OpenSSH PEM (`ssh.MarshalPrivateKey`), public keys one authorized-keys line with a comment (`hvm owner <uid>`, `hvm host <id>`) and a trailing newline.
- Default user: `docker image inspect --format {{.Config.User}} <tag>:user`, trimmed, cut at the first colon, stored as given (`""` for an image without `USER`); `api.Workspace.DefaultUser` is `"root"` when the stored value is empty. Precedence for `hvm ssh`: `--user`, the context's `user`, `DefaultUser`.
- `POST /v1/workspaces/{name}/connect`, body `{"port":22}`, `Upgrade: hvm-connect/1` (`api.ConnectUpgrade`); errors before the upgrade: 400 `port 22 only`, 400 `bad request: want Upgrade: hvm-connect/1`, 404, 409 as for exec, 502 `guest unreachable: connect 127.0.0.1:22: connection refused` (the agent's message under `ErrGuest`, as every guest failure is wrapped). `GET /v1/ssh-key` returns `api.SSHKey{"private","public"}` for the caller, root may pass `?owner=UID`.
- A connect session takes a slot of `Quota.Sessions` like an exec; `quota exceeded: sessions: 32 open` unchanged.
- `hvm start`'s `agent` stage keeps its 30 s budget for both waits; sshd not answering fails with `agent: sshd did not answer within 30s`.
- sshd drop-in, host-key and authorized-keys paths, modes and the `getent` check are exactly the spec's "Image provisioning" section; the create fails with `default user "1001" does not exist in the image` in the build output when `USER` names nobody.
- CLI: `~/.config/hvm/ssh/<endpoint>/id_ed25519` 0600 in a 0700 directory, fetched once; `~/.config/hvm/ssh/known_hosts` 0600, one line per alias `NAME.<endpoint>.hvm`, rewritten atomically; `<endpoint>` is the context name or `default`; `$XDG_CONFIG_HOME/hvm/ssh` when set. `hvm: ssh not found in PATH` exit 1. `ProxyCommand` always pins its endpoint: `<hvm> --context NAME dial-guest WS`, or `<hvm> --socket PATH dial-guest WS` when a socket was given, plus `--owner UID` when set, where `<hvm>` is the absolute path of the running binary.
- All tests run without root, KVM, Docker or vsock and pass with `-race`. Every commit carries the two trailers the session uses.
- Prose and doc comments: no em-dashes, no parentheses in error messages, messages lower-case as elsewhere in the repo.

## Review Focus

1. `hvm ssh` to a workspace that has no host key (created by a 4a-1 hvmd, or `host_key` empty from an older daemon): `hvm: workspace demo has no host key; re-create it`, exit 1, before ssh runs and before `known_hosts` is touched. Test in Task 10.
2. A `known_hosts` with a stale line for the alias and lines for other aliases: only the alias's line is replaced, the others and the 0600 mode survive. Test in Task 10.
3. `Manager.Connect` whose agent closes or answers a frame other than `Connected` or `Error`: `ErrGuest`, and the session slot is released. Test in Task 5.
4. A `USER` of `vscode:vscode` or `1001:1001`, and docker's trailing newline: the stored default user is `vscode` or `1001`, and the Dockerfile's `getent` line gets the same. Tests in Tasks 3 and 4.
5. `GET /v1/ssh-key` by an owner who has never created a workspace: the key is generated then (0700 directory), not an error. Test in Task 4.

---

### Task 1: ed25519 keys

**Files:**
- Create: `internal/sshkey/sshkey.go`
- Test: `internal/sshkey/sshkey_test.go`
- Modify: `go.mod`, `go.sum`

**Interfaces:**
- Produces:
  ```go
  package sshkey
  // Generate returns a new ed25519 keypair: the private key as OpenSSH PEM
  // carrying comment, the public key as one authorized-keys line
  // "ssh-ed25519 AAAA... comment\n".
  func Generate(comment string) (private, public []byte, err error)
  // Ensure returns the keypair at path, generating it when path does not
  // exist: path's directory is created 0700, path written 0600 with O_EXCL
  // and path+".pub" 0644. An existing path is parsed and its public line
  // derived from it with comment, so a missing or stale .pub is harmless and
  // two concurrent calls agree on one key.
  func Ensure(path, comment string) (private, public []byte, err error)
  ```

- [ ] **Step 1: Add the dependency**

Run: `go get golang.org/x/crypto@v0.47.0 && git diff go.mod`
Expected: `go.mod` gains `golang.org/x/crypto v0.47.0` and no other version changes (`go mod tidy` runs in Step 5, once the package imports it).

- [ ] **Step 2: Write the failing tests** in `internal/sshkey/sshkey_test.go`

```go
func TestGenerateRoundTrips(t *testing.T) {
    priv, pub, err := sshkey.Generate("hvm owner 1000")
    require.NoError(t, err)
    assert.True(t, bytes.HasPrefix(priv, []byte("-----BEGIN OPENSSH PRIVATE KEY-----\n")), string(priv))
    assert.True(t, bytes.HasPrefix(pub, []byte("ssh-ed25519 AAAA")), string(pub))
    assert.True(t, bytes.HasSuffix(pub, []byte(" hvm owner 1000\n")), string(pub))
    signer, err := ssh.ParsePrivateKey(priv)
    require.NoError(t, err)
    parsed, comment, _, _, err := ssh.ParseAuthorizedKey(pub)
    require.NoError(t, err)
    assert.Equal(t, "hvm owner 1000", comment)
    assert.Equal(t, signer.PublicKey().Marshal(), parsed.Marshal())
    _, pub2, _ := sshkey.Generate("x")
    assert.NotEqual(t, pub, pub2, "every call is a new key")
}

func TestEnsureCreatesOnceAndReuses(t *testing.T) {
    path := filepath.Join(t.TempDir(), "keys", "1000", "id_ed25519")
    priv, pub, err := sshkey.Ensure(path, "hvm owner 1000")
    require.NoError(t, err)
    info, err := os.Stat(filepath.Dir(path)); require.NoError(t, err)
    assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
    info, err = os.Stat(path); require.NoError(t, err)
    assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
    info, err = os.Stat(path + ".pub"); require.NoError(t, err)
    assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
    onDisk, _ := os.ReadFile(path + ".pub")
    assert.Equal(t, string(pub), string(onDisk))
    priv2, pub2, err := sshkey.Ensure(path, "hvm owner 1000")
    require.NoError(t, err)
    assert.Equal(t, priv, priv2)
    assert.Equal(t, pub, pub2)
}

func TestEnsureDerivesPublicFromPrivate(t *testing.T) {
    path := filepath.Join(t.TempDir(), "k")
    _, pub, err := sshkey.Ensure(path, "c")
    require.NoError(t, err)
    require.NoError(t, os.Remove(path+".pub"))
    _, pub2, err := sshkey.Ensure(path, "c")
    require.NoError(t, err)
    assert.Equal(t, pub, pub2)
    assert.NoFileExists(t, path+".pub", "an existing key is not rewritten")
}

func TestEnsureRejectsGarbage(t *testing.T) {
    path := filepath.Join(t.TempDir(), "k")
    require.NoError(t, os.WriteFile(path, []byte("not a key"), 0o600))
    _, _, err := sshkey.Ensure(path, "c")
    assert.ErrorContains(t, err, path)
}
```

- [ ] **Step 3: Run to verify they fail**

Run: `go test ./internal/sshkey/ -v`
Expected: compile failure, package missing.

- [ ] **Step 4: Implement** `internal/sshkey/sshkey.go`: `ed25519.GenerateKey(rand.Reader)`, `ssh.MarshalPrivateKey(priv, comment)` then `pem.EncodeToMemory`, `ssh.NewPublicKey(pub)` then `ssh.MarshalAuthorizedKey` with the comment spliced before the newline. `Ensure`: `os.MkdirAll(dir, 0o700)`; `os.OpenFile(path, O_WRONLY|O_CREATE|O_EXCL, 0o600)`; on `fs.ErrExist` read the file, `ssh.ParseRawPrivateKey`, type-assert `ed25519.PrivateKey` (a pointer or value, as x/crypto returns it) and derive the public line; errors prefixed with the path. Chmod after writing, as `image.writeProvisionContext` does, since the umask applies.

- [ ] **Step 5: Run the tests**

Run: `go test -race ./internal/sshkey/ && go mod tidy && git diff --stat go.mod go.sum`
Expected: PASS; `go.mod` changed by one require line.

- [ ] **Step 6: Commit**

```bash
git add go.mod go.sum internal/sshkey
git commit -m "feat(sshkey): ed25519 keypairs in OpenSSH form"
```

---

### Task 2: the default_user column

**Files:**
- Modify: `store/schema.go`, `store/store.go`
- Test: `store/store_test.go`

**Interfaces:**
- Produces: `store.Workspace.DefaultUser string`; `(*Store).SetDefaultUser(ctx context.Context, id, user string) error` (ErrNotFound for an unknown id); `Create` stores `w.DefaultUser`; every read returns it.

- [ ] **Step 1: Write the failing tests** in `store/store_test.go` (package `store`, so `migrations` and `schemaVersion` are reachable)

```go
func TestMigrationAddsDefaultUser(t *testing.T) {
    path := filepath.Join(t.TempDir(), "hvm.db")
    db, err := sql.Open("sqlite", path)
    require.NoError(t, err)
    _, err = db.ExecContext(ctx, migrations[0])
    require.NoError(t, err)
    _, err = db.ExecContext(ctx, "INSERT INTO schema_version (version) VALUES (1)")
    require.NoError(t, err)
    _, err = db.ExecContext(ctx, `INSERT INTO workspaces (id, name, owner_uid, idx, state, last_error, vcpus, memory_mib, disk_gib,
        dns, image_tag, firecracker_version, kernel_path, created_at, updated_at)
        VALUES ('abc', 'old', 1000, 0, 'stopped', '', 2, 2048, 10, '["1.1.1.1"]', 'hvm/1000/old', 'v', '/k', '2026-10-13T00:00:00Z', '2026-10-13T00:00:00Z')`)
    require.NoError(t, err)
    require.NoError(t, db.Close())

    s, err := Open(path)
    require.NoError(t, err)
    defer s.Close()
    v, err := s.schemaVersion(ctx)
    require.NoError(t, err)
    assert.Equal(t, 2, v)
    w, err := s.GetByID(ctx, "abc")
    require.NoError(t, err)
    assert.Equal(t, "", w.DefaultUser, "existing rows have no default user")
}

func TestDefaultUserRoundTrip(t *testing.T) {
    s := open(t)
    d := demo("a", 1)
    d.DefaultUser = "vscode"
    w, err := s.Create(ctx, d)
    require.NoError(t, err)
    got, err := s.Get(ctx, 1, "a")
    require.NoError(t, err)
    assert.Equal(t, "vscode", got.DefaultUser)
    require.NoError(t, s.SetDefaultUser(ctx, w.ID, "1001"))
    got, _ = s.GetByID(ctx, w.ID)
    assert.Equal(t, "1001", got.DefaultUser)
    assert.ErrorIs(t, s.SetDefaultUser(ctx, "nope", "x"), ErrNotFound)
}
```

`TestOpenMigratesAndIsIdempotent` changes its expected schema version from 1 to 2.

- [ ] **Step 2: Run to verify they fail**

Run: `go test ./store/ -run 'TestMigrationAddsDefaultUser|TestDefaultUserRoundTrip|TestOpenMigrates' -v`
Expected: compile failure on `DefaultUser`.

- [ ] **Step 3: Implement**: append migration 2, `ALTER TABLE workspaces ADD COLUMN default_user TEXT NOT NULL DEFAULT '';`; add `default_user` to `columns` (last, after `updated_at`), to `insert`'s placeholders and arguments, to `scan`; add `SetDefaultUser` through `s.exec`, bumping `updated_at` as `SetState` does.

- [ ] **Step 4: Run the suite**

Run: `go test -race ./store/ ./manager/`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add store
git commit -m "feat(store): default_user column"
```

---

### Task 3: sshd in the provisioning layer, keys baked at create

**Files:**
- Create: `image/assets/hvm.conf`, `internal/shellquote/shellquote.go`, `internal/shellquote/shellquote_test.go`, `manager/keys.go`
- Modify: `image/provision.go`, `image/builder.go`, `tunnel/tunnel.go` (use `shellquote.Quote`, drop its own), `manager/create.go`
- Test: `image/provision_test.go`, `image/builder_test.go`, `manager/create_test.go`

**Interfaces:**
- Produces:
  ```go
  package shellquote
  // Quote returns s single-quoted for a POSIX shell or fish: each embedded
  // single quote ends the quoting, is escaped as \' and restarts it.
  func Quote(s string) string
  // Join returns args separated by spaces, each quoted with Quote unless it
  // consists only of [A-Za-z0-9_./:@%+=,-].
  func Join(args []string) string
  ```
  ```go
  package image
  // ProvisionDockerfile returns the Dockerfile that layers HVM's boot
  // requirements on baseRef, with the owner's key authorized for root and,
  // when defaultUser is neither empty nor root, for defaultUser.
  func ProvisionDockerfile(baseRef, defaultUser string) string
  type BuildRequest struct {
      ContextDir, Dockerfile, Tag, OutputTar string // as today
      HostKey, HostKeyPub, AuthorizedKey []byte     // the guest's host keypair and the owner's public line
  }
  // ErrNoKeys reports a BuildRequest without the three key files.
  var ErrNoKeys = errors.New("ssh keys not set")
  // Build builds <Tag>:user, reads its default user with docker image
  // inspect, builds the provisioning layer for that user and returns the
  // user: {{.Config.User}} trimmed and cut at the first colon, "" when the
  // image sets none.
  func (b DockerBuildx) Build(ctx context.Context, req BuildRequest) (defaultUser string, err error)
  ```
  The spec lists `DefaultUser` on `BuildRequest`; it is `Build`'s result instead, because it is only known between the two stages. In the manager:
  ```go
  func (m *Manager) keyPath(ownerUID int) string // <DataDir>/keys/<uid>/id_ed25519
  func hostKeyPath(dir string) string            // <dir>/ssh_host_ed25519_key
  ```
  `Create`'s `build` calls `sshkey.Ensure(m.keyPath(owner), "hvm owner <uid>")` and `sshkey.Ensure(hostKeyPath(dir), "hvm host <id>")` before the build and passes the three byte slices in the `BuildRequest`; the default user `Build` returns is ignored until Task 4 (`_, err :=`). The provisioning Dockerfile becomes:

  ```
  FROM {{baseRef}}
  RUN . /etc/os-release && case " $ID $ID_LIKE " in *" debian "*|*" ubuntu "*) ;; *) echo "hvm: phase 1 supports Debian/Ubuntu images only (found $ID)" >&2; exit 1;; esac \
   && apt-get update \
   && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends systemd systemd-sysv udev dbus iproute2 iputils-ping ca-certificates openssh-server \
   && rm -rf /var/lib/apt/lists/* \
   && systemctl enable systemd-networkd \
   && (systemctl disable ssh.socket 2>/dev/null || true) && systemctl enable ssh \
   && rm -f /etc/ssh/ssh_host_* \
   && mkdir -p /etc/ssh/sshd_config.d /etc/ssh/authorized_keys.d && chmod 0755 /etc/ssh/authorized_keys.d \
   && mkdir -p /etc/systemd/system/serial-getty@ttyS0.service.d
  COPY autologin.conf /etc/systemd/system/serial-getty@ttyS0.service.d/autologin.conf
  COPY hvm.conf /etc/ssh/sshd_config.d/hvm.conf
  COPY ssh_host_ed25519_key /etc/ssh/ssh_host_ed25519_key
  COPY ssh_host_ed25519_key.pub /etc/ssh/ssh_host_ed25519_key.pub
  COPY authorized_key /etc/ssh/authorized_keys.d/root
  RUN chmod 0600 /etc/ssh/ssh_host_ed25519_key && chmod 0644 /etc/ssh/ssh_host_ed25519_key.pub /etc/ssh/authorized_keys.d/root
  {{userLine}}COPY hvm-agent /usr/local/sbin/hvm-agent
  COPY hvm-agent.service /etc/systemd/system/hvm-agent.service
  RUN systemctl enable hvm-agent
  ```

  `{{userLine}}` is empty for `""` and `root`, else for `vscode` exactly:

  ```
  RUN u=$(getent passwd 'vscode') || { echo 'hvm: default user "vscode" does not exist in the image' >&2; exit 1; }; install -m 0644 /etc/ssh/authorized_keys.d/root "/etc/ssh/authorized_keys.d/${u%%:*}"
  ```

  with both quoted strings produced by `shellquote.Quote` (`getent passwd` takes a name or a uid, and the exit status of the command substitution is `getent`'s, 2 when nobody matches). `image/assets/hvm.conf` is the spec's six-line drop-in, byte for byte, newline-terminated.

- [ ] **Step 1: Write the failing tests**

`internal/shellquote/shellquote_test.go`:

```go
func TestQuote(t *testing.T) {
    assert.Equal(t, `'/run/hvm/hvmd.sock'`, shellquote.Quote("/run/hvm/hvmd.sock"))
    assert.Equal(t, `'it'\''s'`, shellquote.Quote("it's"))
}

func TestJoinQuotesOnlyWhenNeeded(t *testing.T) {
    assert.Equal(t, `/usr/local/bin/hvm --context box dial-guest demo`, shellquote.Join([]string{"/usr/local/bin/hvm", "--context", "box", "dial-guest", "demo"}))
    assert.Equal(t, `hvm --socket '/tmp/my sock/hvmd.sock' dial-guest demo`, shellquote.Join([]string{"hvm", "--socket", "/tmp/my sock/hvmd.sock", "dial-guest", "demo"}))
    assert.Equal(t, `''`, shellquote.Join([]string{""}))
}
```

`image/provision_test.go`, replacing `TestProvisionDockerfileInstallsAgent`:

```go
func TestProvisionDockerfileInstallsSSHD(t *testing.T) {
    df := image.ProvisionDockerfile("hvm-build/demo:user", "")
    assert.Contains(t, df, "ca-certificates openssh-server \\\n")
    assert.Contains(t, df, " && (systemctl disable ssh.socket 2>/dev/null || true) && systemctl enable ssh \\\n && rm -f /etc/ssh/ssh_host_* \\\n")
    assert.Contains(t, df, "COPY hvm.conf /etc/ssh/sshd_config.d/hvm.conf\nCOPY ssh_host_ed25519_key /etc/ssh/ssh_host_ed25519_key\nCOPY ssh_host_ed25519_key.pub /etc/ssh/ssh_host_ed25519_key.pub\nCOPY authorized_key /etc/ssh/authorized_keys.d/root\nRUN chmod 0600 /etc/ssh/ssh_host_ed25519_key && chmod 0644 /etc/ssh/ssh_host_ed25519_key.pub /etc/ssh/authorized_keys.d/root\n")
    assert.True(t, strings.HasSuffix(df, "COPY hvm-agent /usr/local/sbin/hvm-agent\nCOPY hvm-agent.service /etc/systemd/system/hvm-agent.service\nRUN systemctl enable hvm-agent\n"))
    assert.NotContains(t, df, "getent")
    assert.Equal(t, df, image.ProvisionDockerfile("hvm-build/demo:user", "root"), "root needs no extra file")
}

func TestProvisionDockerfileAuthorizesDefaultUser(t *testing.T) {
    df := image.ProvisionDockerfile("hvm-build/demo:user", "vscode")
    assert.Contains(t, df, "/etc/ssh/authorized_keys.d/root\nRUN u=$(getent passwd 'vscode') || { echo 'hvm: default user \"vscode\" does not exist in the image' >&2; exit 1; }; install -m 0644 /etc/ssh/authorized_keys.d/root \"/etc/ssh/authorized_keys.d/${u%%:*}\"\nCOPY hvm-agent")
    df = image.ProvisionDockerfile("hvm-build/demo:user", "1001")
    assert.Contains(t, df, "getent passwd '1001'")
    assert.Contains(t, df, `default user "1001" does not exist in the image`)
}
```

`image/builder_test.go`: a helper `keyed(req image.BuildRequest) image.BuildRequest` sets `HostKey: []byte("PRIV\n"), HostKeyPub: []byte("ssh-ed25519 HOST\n"), AuthorizedKey: []byte("ssh-ed25519 OWNER\n")`; every existing `Build` call goes through it and takes the new result (`_, err :=`). `TestBuildRunsUserThenProvisionStage` expects three calls, the inspect in the middle: `docker image inspect --format {{.Config.User}} hvm-build/demo:user`. Add:

```go
func TestBuildReadsDefaultUser(t *testing.T) {
    for in, want := range map[string]string{"": "", "root\n": "root", "vscode\n": "vscode", "vscode:vscode\n": "vscode", "1001:1001\n": "1001", "  1001 \n": "1001"} {
        f := &run.Fake{Outputs: map[string]string{"docker image inspect": in}}
        work := t.TempDir()
        got, err := image.DockerBuildx{Run: f, WorkDir: work, Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
        require.NoError(t, err, in)
        assert.Equal(t, want, got, "%q", in)
        df, _ := os.ReadFile(filepath.Join(work, "provision", "Dockerfile"))
        assert.Equal(t, image.ProvisionDockerfile("t:user", want), string(df), "%q", in)
    }
}

func TestBuildWritesKeyFiles(t *testing.T) {
    work := t.TempDir()
    _, err := image.DockerBuildx{Run: &run.Fake{}, WorkDir: work, Agent: agentFile(t)}.Build(ctx, keyed(image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"}))
    require.NoError(t, err)
    for name, want := range map[string]struct{ content string; mode os.FileMode }{
        "hvm.conf":                {"ListenAddress 127.0.0.1\nHostKey /etc/ssh/ssh_host_ed25519_key\nPasswordAuthentication no\nKbdInteractiveAuthentication no\nPermitRootLogin prohibit-password\nAuthorizedKeysFile /etc/ssh/authorized_keys.d/%u\n", 0o644},
        "ssh_host_ed25519_key":     {"PRIV\n", 0o600},
        "ssh_host_ed25519_key.pub": {"ssh-ed25519 HOST\n", 0o644},
        "authorized_key":           {"ssh-ed25519 OWNER\n", 0o644},
    } {
        b, err := os.ReadFile(filepath.Join(work, "provision", name))
        require.NoError(t, err, name)
        assert.Equal(t, want.content, string(b), name)
        info, _ := os.Stat(filepath.Join(work, "provision", name))
        assert.Equal(t, want.mode, info.Mode().Perm(), name)
    }
}

func TestBuildRequiresKeys(t *testing.T) {
    f := &run.Fake{}
    _, err := image.DockerBuildx{Run: f, WorkDir: t.TempDir(), Agent: agentFile(t)}.Build(ctx, image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"})
    assert.ErrorIs(t, err, image.ErrNoKeys)
    assert.Empty(t, f.Calls, "checked before docker runs")
}
```

`manager/create_test.go`:

```go
func TestCreateBakesKeys(t *testing.T) {
    f := newFixture(t)
    w := f.create(t, 1000, "a")
    ownerKey := filepath.Join(f.data, "keys", "1000", "id_ed25519")
    hostKey := filepath.Join(f.data, "vms", w.ID, "ssh_host_ed25519_key")
    for path, mode := range map[string]os.FileMode{filepath.Dir(ownerKey): 0o700, ownerKey: 0o600, ownerKey + ".pub": 0o644, hostKey: 0o600, hostKey + ".pub": 0o644} {
        info, err := os.Stat(path)
        require.NoError(t, err, path)
        assert.Equal(t, mode, info.Mode().Perm(), path)
    }
    hostPub, _ := os.ReadFile(hostKey + ".pub")
    assert.True(t, strings.HasPrefix(string(hostPub), "ssh-ed25519 AAAA"), string(hostPub))
    assert.True(t, strings.HasSuffix(string(hostPub), " hvm host "+w.ID+"\n"), string(hostPub))
    ownerPub, _ := os.ReadFile(ownerKey + ".pub")
    assert.True(t, strings.HasSuffix(string(ownerPub), " hvm owner 1000\n"), string(ownerPub))

    b := f.create(t, 1000, "b")
    hostPub2, _ := os.ReadFile(filepath.Join(f.data, "vms", b.ID, "ssh_host_ed25519_key.pub"))
    assert.NotEqual(t, string(hostPub), string(hostPub2), "one host key per workspace")
    ownerPub2, _ := os.ReadFile(ownerKey + ".pub")
    assert.Equal(t, string(ownerPub), string(ownerPub2), "the owner key is reused across creates")

    require.NoError(t, f.m.Remove(ctx, 1000, "a", false))
    assert.NoFileExists(t, hostKey)
    assert.FileExists(t, ownerKey, "the owner key outlives the workspace")
}
```

- [ ] **Step 2: Run to verify they fail**

Run: `go test ./image/ ./internal/shellquote/ ./manager/ 2>&1 | head`
Expected: compile failures.

- [ ] **Step 3: Implement**: `shellquote` (move `tunnel.shellQuote`'s body, `tunnel` imports it; `tunnel_test.go`'s argv assertion is unchanged); `image/provision.go` with the template above, the `{{userLine}}` built with `shellquote.Quote`; `builder.go`: `ErrNoKeys` check first, after the user stage `b.Run.Output(ctx, "docker", "image", "inspect", "--format", "{{.Config.User}}", userRef)` parsed by an unexported `parseDefaultUser(out []byte) string`, then `writeProvisionContext(dir, baseRef, agentPath, defaultUser string, req BuildRequest)` writes the four new files with the modes above (chmod after `WriteFile`); `manager/keys.go` and the `build` wiring. The README's "What lives on the host" is Task 11's.

- [ ] **Step 4: Run the suite**

Run: `go test -race ./...`
Expected: PASS (`TestCreateBuildsAndRegisters` now sees the inspect as `calls[1]`: the provisioning build moves to `calls[2]`, tar to `calls[3]`, mkfs to `calls[4]`).

- [ ] **Step 5: Commit**

```bash
git add image internal/shellquote tunnel manager
git commit -m "feat(image): sshd and ssh keys in the provisioning layer"
```

---

### Task 4: default user and the API shape in the manager

**Files:**
- Modify: `manager/create.go`, `manager/keys.go`, `manager/manager.go` (`toAPI` becomes a method), `manager/exec.go`, `api/api.go`
- Test: `manager/create_test.go`, `manager/exec_test.go`, `manager/manager_test.go` (fixture helpers)

**Interfaces:**
- Consumes: `sshkey.Ensure`, `image.DockerBuildx.Build` returning the default user, `store.SetDefaultUser`.
- Produces:
  ```go
  // api
  type Workspace struct { /* as today, plus */
      DefaultUser string `json:"default_user"` // the user hvm ssh and exec default to; "root" when the image sets none
      HostKey     string `json:"host_key"`     // the guest sshd's public host key line, "" when the workspace has none
  }
  type SSHKey struct {
      Private string `json:"private"` // OpenSSH PEM
      Public  string `json:"public"`  // one authorized-keys line
  }
  // manager
  // SSHKey returns ownerUID's keypair, generating it when the owner has none yet.
  func (m *Manager) SSHKey(ctx context.Context, ownerUID int) (api.SSHKey, error)
  func (m *Manager) toAPI(w store.Workspace) api.Workspace // reads <dir>/ssh_host_ed25519_key.pub, trimmed; missing is ""
  // openSession dials w's agent and says hello, returning the connection.
  func (m *Manager) openSession(ctx context.Context, w store.Workspace) (net.Conn, error)
  ```
  `Create` stores the default user `Build` returns with `SetDefaultUser` before returning. `Exec` becomes: argv check; `w := m.runningWorkspace(...)`; an empty `req.User` takes `w.DefaultUser`; marshal and the size check; `claimSession`; `openSession(ctx, w)`; the `Exec` frame. Every refusal still happens before any dial, and `runningWorkspace` is read once (Task 5's `Connect` follows the same order).

- [ ] **Step 1: Write the failing tests**

`manager/manager_test.go`: `seqRunner` gains `func (r *seqRunner) output(prefix, value string)` setting `r.fake.Outputs[prefix]`.

`manager/create_test.go`:

```go
func TestHostKeyInAPIAndSSHKeyPerOwner(t *testing.T) {
    f := newFixture(t)
    w := f.create(t, 1000, "a")
    hostPub, _ := os.ReadFile(filepath.Join(f.data, "vms", w.ID, "ssh_host_ed25519_key.pub"))
    assert.Equal(t, strings.TrimSpace(string(hostPub)), w.HostKey)
    got, err := f.m.Get(ctx, 1000, "a")
    require.NoError(t, err)
    assert.Equal(t, w.HostKey, got.HostKey, "Get reads the key too")
    list, _ := f.m.List(ctx, 1000, false)
    assert.Equal(t, w.HostKey, list[0].HostKey)

    ownerPub, _ := os.ReadFile(filepath.Join(f.data, "keys", "1000", "id_ed25519.pub"))
    key, err := f.m.SSHKey(ctx, 1000)
    require.NoError(t, err)
    assert.Equal(t, string(ownerPub), key.Public)
    assert.True(t, strings.HasPrefix(key.Private, "-----BEGIN OPENSSH PRIVATE KEY-----\n"))
    other, err := f.m.SSHKey(ctx, 1001)
    require.NoError(t, err)
    assert.NotEqual(t, key.Public, other.Public, "one key per owner")
    info, err := os.Stat(filepath.Join(f.data, "keys", "1001"))
    require.NoError(t, err, "SSHKey creates the key of an owner without workspaces")
    assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
}

func TestCreateRecordsDefaultUser(t *testing.T) {
    for in, want := range map[string]string{"": "", "root\n": "root", "vscode\n": "vscode", "vscode:vscode\n": "vscode", "1001\n": "1001"} {
        f := newFixture(t)
        f.r.output("docker image inspect", in)
        w := f.create(t, 1000, "demo")
        row, err := f.st.Get(ctx, 1000, "demo")
        require.NoError(t, err)
        assert.Equal(t, want, row.DefaultUser, "%q", in)
        wantAPI := want
        if wantAPI == "" {
            wantAPI = "root"
        }
        assert.Equal(t, wantAPI, w.DefaultUser, "%q", in)
        assert.Contains(t, f.r.calls(), "docker image inspect --format {{.Config.User}} hvm/1000/demo:user")
    }
}
```

`TestCreateBuildsAndRegisters` also asserts `w.DefaultUser == "root"` and `w.HostKey != ""`.

`manager/exec_test.go`:

```go
func TestExecFillsDefaultUser(t *testing.T) {
    f := newFixture(t)
    f.r.output("docker image inspect", "vscode\n")
    got := make(chan wire.ExecRequest, 2)
    f.running(t, 1000, "demo")
    f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, func(c net.Conn) {
        fr, err := wire.NewDecoder(c).Read()
        if err != nil {
            return
        }
        var req wire.ExecRequest
        _ = fr.Unmarshal(&req)
        got <- req
    })))
    s, err := f.m.Exec(ctx, 1000, "demo", wire.ExecRequest{Argv: []string{"id"}})
    require.NoError(t, err)
    s.Close()
    assert.Equal(t, "vscode", (<-got).User)
    s, err = f.m.Exec(ctx, 1000, "demo", wire.ExecRequest{Argv: []string{"id"}, User: "nobody"})
    require.NoError(t, err)
    s.Close()
    assert.Equal(t, "nobody", (<-got).User, "a given user is left alone")
}
```

(`f.running` is the existing helper that creates and starts; the custom agent is installed after the start as `TestExecDialFailureIsErrGuest` does.)

- [ ] **Step 2: Run to verify they fail**

Run: `go test ./manager/ -run 'TestHostKeyInAPI|TestCreateRecordsDefaultUser|TestExecFillsDefaultUser' 2>&1 | head`
Expected: compile failures on the new fields.

- [ ] **Step 3: Implement** as the Interfaces block says. `toAPI` as a method means `List` and every other caller change to `m.toAPI`; `api.Workspace.DefaultUser` is filled with `"root"` for an empty row value.

- [ ] **Step 4: Run the suite**

Run: `go test -race ./...`
Expected: PASS (`daemon` compiles because the `Manager` interface does not yet name `SSHKey`).

- [ ] **Step 5: Commit**

```bash
git add api manager
git commit -m "feat(manager): the image's default user, host key and owner key in the API"
```

---

### Task 5: Manager.Connect and start waiting for sshd

**Files:**
- Create: `manager/connect.go`
- Modify: `guest/guest.go`, `guest/guesttest/server.go`, `manager/exec.go` (`session`), `manager/start.go`, `manager/manager.go` (`ErrPort`)
- Test: `guest/guest_test.go`, `manager/connect_test.go`, `manager/start_test.go`, `manager/exec_test.go`, `manager/manager_test.go`

**Interfaces:**
- Produces:
  ```go
  // guest
  // ConnectError is the agent's Error answer to a Connect, as in
  // "connect 127.0.0.1:22: connection refused".
  type ConnectError struct{ Message string }
  func (e *ConnectError) Error() string { return e.Message }
  // Connect sends Connect{port} on conn, past its Hello, and waits under
  // replyTimeout, or ctx's deadline if earlier, for the answer: nil on
  // Connected, after which conn is a raw byte pipe; a *ConnectError on
  // Error; "connect: expected connected, got <type>" on anything else.
  func Connect(ctx context.Context, conn net.Conn, port int) error
  // ProbeConnect is Dial, Hello, Connect, Close: it reports whether the
  // guest accepts connections on port.
  func ProbeConnect(ctx context.Context, socketPath string, uid int, port int) error
  // guesttest
  // HoldOpen is a serve func for Agent: it reads the frame after Hello,
  // answers a Connect with Connected, then reads until the peer closes. It
  // stands in for an agent whose sessions never end and lets a start's
  // sshd probe succeed.
  func HoldOpen(conn net.Conn)
  // manager
  // ErrPort reports a Connect for a port other than 22: "port 22 only".
  var ErrPort = errors.New("port 22 only")
  // Connect opens a byte pipe to port 22 of ownerUID's running workspace
  // name and returns it; closing it gives back the session slot. Any other
  // port is ErrPort before any dial; quota, state and dial failures as Exec;
  // an agent that refuses or answers wrongly is ErrGuest with its message.
  func (m *Manager) Connect(ctx context.Context, ownerUID int, name string, port int) (io.ReadWriteCloser, error)
  ```
  `Connect`: port check; `runningWorkspace`; `claimSession`; `openSession(ctx, w)`; `guest.Connect`. `execStream` is renamed `session` and shared with `Exec`. `start.go`: `probeError` gains `stage string` (`"guest agent"` or `"sshd"`); the readiness func passed to `waitWithUnit` runs `probeLoop` then `connectLoop(ctx, path, owner)`, which calls `guest.ProbeConnect(ctx, path, owner, 22)` at once and every `statusPoll` until it returns nil; a deadline gives `<stage> did not answer within 30s` and a warning log `agent: sshd probe failed` with the last error for the sshd stage.

- [ ] **Step 1: Write the failing tests**

`guest/guest_test.go` (beside the existing Hello tests, with the package's test server):

```go
func TestConnectAnswers(t *testing.T) {
    for name, tc := range map[string]struct {
        reply func(enc *wire.Encoder)
        check func(t *testing.T, err error)
    }{
        "connected": {func(enc *wire.Encoder) { enc.Write(wire.Frame{Type: wire.TypeConnected}) }, func(t *testing.T, err error) { assert.NoError(t, err) }},
        "refused": {func(enc *wire.Encoder) { enc.WriteJSON(wire.TypeError, wire.Error{Message: "connect 127.0.0.1:22: connection refused"}) }, func(t *testing.T, err error) {
            var ce *guest.ConnectError
            require.ErrorAs(t, err, &ce)
            assert.EqualError(t, err, "connect 127.0.0.1:22: connection refused")
        }},
        "other frame": {func(enc *wire.Encoder) { enc.Write(wire.Frame{Type: wire.TypeStdout, Payload: []byte("x")}) }, func(t *testing.T, err error) { assert.EqualError(t, err, "connect: expected connected, got stdout") }},
        "closed": {func(enc *wire.Encoder) {}, func(t *testing.T, err error) { assert.ErrorIs(t, err, io.EOF) }},
    } {
        t.Run(name, func(t *testing.T) {
            srv := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, func(c net.Conn) {
                f, err := wire.NewDecoder(c).Read()
                require.NoError(t, err)
                assert.Equal(t, wire.TypeConnect, f.Type)
                assert.JSONEq(t, `{"port":22}`, string(f.Payload))
                tc.reply(wire.NewEncoder(c))
            }))
            conn, err := guest.Dial(ctx, srv.Socket, os.Getuid(), wire.Port)
            require.NoError(t, err)
            defer conn.Close()
            _, err = guest.Hello(ctx, conn)
            require.NoError(t, err)
            tc.check(t, guest.Connect(ctx, conn, 22))
        })
    }
}

func TestProbeConnect(t *testing.T) {
    srv := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, guesttest.HoldOpen))
    assert.NoError(t, guest.ProbeConnect(ctx, srv.Socket, os.Getuid(), 22))
    silent := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, nil))
    cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
    defer cancel()
    err := guest.ProbeConnect(cctx, silent.Socket, os.Getuid(), 22)
    assert.Error(t, err, "a peer that never answers is bounded by ctx")
}
```

`manager/connect_test.go`:

```go
func TestConnectRefusesOtherPorts(t *testing.T) {
    f := newFixture(t)
    f.running(t, 1000, "demo")
    before := f.agent.Connections()
    _, err := f.m.Connect(ctx, 1000, "demo", 23)
    assert.ErrorIs(t, err, ErrPort)
    assert.EqualError(t, err, "port 22 only")
    assert.Equal(t, before, f.agent.Connections(), "not dialed")
}

func TestConnectRelaysBytes(t *testing.T) {
    f := newFixture(t)
    f.running(t, 1000, "demo")
    f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, func(c net.Conn) {
        fr, _ := wire.NewDecoder(c).Read()
        assert.Equal(t, wire.TypeConnect, fr.Type)
        wire.NewEncoder(c).Write(wire.Frame{Type: wire.TypeConnected})
        b := make([]byte, 4)
        io.ReadFull(c, b)
        c.Write(bytes.ToUpper(b))
    })))
    s, err := f.m.Connect(ctx, 1000, "demo", 22)
    require.NoError(t, err)
    defer s.Close()
    _, err = s.Write([]byte("ping"))
    require.NoError(t, err)
    b := make([]byte, 4)
    _, err = io.ReadFull(s, b)
    require.NoError(t, err)
    assert.Equal(t, "PING", string(b))
}

func TestConnectErrorsAreErrGuestAndReleaseTheSlot(t *testing.T) {
    for name, serve := range map[string]func(c net.Conn){
        "refused": func(c net.Conn) { wire.NewDecoder(c).Read(); wire.NewEncoder(c).WriteJSON(wire.TypeError, wire.Error{Message: "connect 127.0.0.1:22: connection refused"}) },
        "wrong frame": func(c net.Conn) { wire.NewDecoder(c).Read(); wire.NewEncoder(c).Write(wire.Frame{Type: wire.TypeStdout}) },
        "closed": func(c net.Conn) { wire.NewDecoder(c).Read() },
    } {
        t.Run(name, func(t *testing.T) {
            f := capped(t, 1)
            f.running(t, 1000, "demo")
            good := f.agent
            f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, serve)))
            _, err := f.m.Connect(ctx, 1000, "demo", 22)
            require.ErrorIs(t, err, ErrGuest)
            if name == "refused" {
                assert.EqualError(t, err, "guest unreachable: connect 127.0.0.1:22: connection refused")
            }
            f.withAgent(t, good)
            s, err := f.m.Connect(ctx, 1000, "demo", 22)
            require.NoError(t, err, "the slot was released")
            s.Close()
        })
    }
}

func TestConnectStateAndNotFound(t *testing.T) {
    f := newFixture(t)
    f.create(t, 1000, "demo")
    _, err := f.m.Connect(ctx, 1000, "demo", 22)
    assert.ErrorIs(t, err, ErrState)
    _, err = f.m.Connect(ctx, 1000, "ghost", 22)
    assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestSessionCapCountsConnectAndExecTogether(t *testing.T) {
    f := capped(t, 2)
    f.running(t, 1000, "demo")
    e, err := f.m.Exec(ctx, 1000, "demo", idReq)
    require.NoError(t, err)
    defer e.Close()
    c, err := f.m.Connect(ctx, 1000, "demo", 22)
    require.NoError(t, err)
    defer c.Close()
    _, err = f.m.Connect(ctx, 1000, "demo", 22)
    assert.EqualError(t, err, "quota exceeded: sessions: 2 open")
    _, err = f.m.Exec(ctx, 1000, "demo", idReq)
    assert.EqualError(t, err, "quota exceeded: sessions: 2 open")
}
```

`manager/start_test.go`:

```go
func TestStartFailsWhenSSHDNeverAnswers(t *testing.T) {
    f := newFixture(t)
    ShortenAgentTimeout(t, 500*time.Millisecond)
    f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, nil))) // hello, then nothing
    w := f.create(t, 1000, "demo")
    f.r.show = []string{showActive}
    f.r.afterKill = showKilled
    logs := captureLog(t)
    _, err := f.m.Start(ctx, 1000, "demo")
    require.EqualError(t, err, "agent: sshd did not answer within 500ms")
    row, _ := f.st.GetByID(ctx, w.ID)
    assert.Equal(t, "stopped", row.State)
    assert.Equal(t, err.Error(), row.LastError)
    assert.Contains(t, logs.String(), `level=WARN msg="agent: sshd probe failed" workspace=`+w.ID)
}

func TestStartWaitsForLateSSHD(t *testing.T) {
    f := newFixture(t)
    ShortenAgentTimeout(t, 3*time.Second)
    var connects atomic.Int32
    f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, func(c net.Conn) {
        fr, err := wire.NewDecoder(c).Read()
        if err != nil || fr.Type != wire.TypeConnect {
            return
        }
        if connects.Add(1) < 3 { // sshd not up yet: refused twice
            wire.NewEncoder(c).WriteJSON(wire.TypeError, wire.Error{Message: "connect 127.0.0.1:22: connection refused"})
            return
        }
        wire.NewEncoder(c).Write(wire.Frame{Type: wire.TypeConnected})
        io.Copy(io.Discard, c)
    })))
    f.create(t, 1000, "demo")
    f.r.show = []string{showActive}
    got, err := f.m.Start(ctx, 1000, "demo")
    require.NoError(t, err)
    assert.Equal(t, "running", got.State)
    assert.GreaterOrEqual(t, connects.Load(), int32(3))
}
```

Existing tests: the fixture's default agent and every `guesttest.Agent(wire.Hello{...}, nil)` that a start must get past become `guesttest.Agent(..., guesttest.HoldOpen)` (`manager_test.go` `newFixtureWithRecorder`, `start_test.go` `TestStartWaitsForLateAgent`, `exec_test.go` `TestExecDuringStartIsStarting`); `exec_test.go`'s `holdOpen` is deleted in favour of `guesttest.HoldOpen`; `TestExecReturnsGuestStream` installs its agent after `f.running`; `TestStartFailsWhenAgentNeverAnswers` keeps its message `agent: guest agent did not answer within 500ms`. Any other start-based test that now fails with `sshd did not answer` is fixed the same way.

- [ ] **Step 2: Run to verify they fail**

Run: `go test ./guest/ ./manager/ 2>&1 | head`
Expected: compile failures.

- [ ] **Step 3: Implement** per the Interfaces block. `guest.Connect` reads with an unbuffered `wire.NewDecoder(conn)` and the same deadline and `AfterFunc` pattern as `Hello`; once it returns nil, nothing past the `Connected` frame has been consumed. `Manager.Connect` wraps a `*guest.ConnectError` as `fmt.Errorf("%w: %w", ErrGuest, err)`.

- [ ] **Step 4: Run the suite**

Run: `go test -race ./...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add guest manager
git commit -m "feat(manager): connect sessions and a start that waits for sshd"
```

---

### Task 6: the connect and ssh-key routes

**Files:**
- Create: `daemon/connect.go`
- Modify: `daemon/server.go` (`Manager` interface, routes, `statusOf`), `api/api.go`
- Test: `daemon/connect_test.go`, `daemon/server_test.go` (fake manager)

**Interfaces:**
- Consumes: `manager.ErrPort`, `(*Manager).Connect`, `(*Manager).SSHKey`.
- Produces:
  ```go
  // api
  const PathSSHKey = "/v1/ssh-key"
  const ConnectUpgrade = "hvm-connect/1" // the Upgrade token of POST /v1/workspaces/{name}/connect
  type ConnectRequest struct { Port int `json:"port"` }
  // daemon.Manager gains
  Connect(ctx context.Context, ownerUID int, name string, port int) (io.ReadWriteCloser, error)
  SSHKey(ctx context.Context, ownerUID int) (api.SSHKey, error)
  ```
  `statusOf`: `manager.ErrPort` is 400. Routes: `POST /v1/workspaces/{name}/connect` and `GET /v1/ssh-key`. The connect handler mirrors `exec`: owner, `Upgrade` check (`bad request: want Upgrade: hvm-connect/1`), body of at most `maxExecRequest` bytes decoded as `api.ConnectRequest`, `s.m.Connect`, hijack, the 101 with `Upgrade: hvm-connect/1`, then `relayBytes(client net.Conn, clientR io.Reader, guest io.ReadWriteCloser, name string, owner int)`: `io.Copy` both ways (client side read through `clientR`, the hijacked reader), the first direction to end closes both, wait for the other, a debug log with the ending error when it is not EOF.

- [ ] **Step 1: Write the failing tests**

`daemon/server_test.go`: `fakeManager` gains `connect func(owner int, name string, port int) (io.ReadWriteCloser, error)` and `sshKey func(owner int) (api.SSHKey, error)` with the usual nil-fails methods.

`daemon/connect_test.go`:

```go
// postConnect posts {"port":port} with the connect upgrade headers, each overridden by headers as postExec does.
func postConnect(t *testing.T, c *http.Client, name string, port int, headers map[string]string) *http.Response

func TestConnectRoundTrip(t *testing.T) {
    guestCh := make(chan net.Conn, 1)
    var got struct{ owner, port int; name string }
    fm := &fakeManager{connect: func(owner int, name string, port int) (io.ReadWriteCloser, error) {
        got.owner, got.name, got.port = owner, name, port
        daemonEnd, testEnd := net.Pipe()
        t.Cleanup(func() { testEnd.Close() })
        guestCh <- testEnd
        return daemonEnd, nil
    }}
    resp := postConnect(t, serve(t, fm), "demo", 22, nil)
    require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
    assert.Equal(t, "hvm-connect/1", resp.Header.Get("Upgrade"))
    assert.Equal(t, 22, got.port)
    assert.Equal(t, "demo", got.name)
    stream, ok := resp.Body.(io.ReadWriteCloser)
    require.True(t, ok)
    guest := <-guestCh
    _, err := stream.Write([]byte("SSH-2.0-client\r\n"))
    require.NoError(t, err)
    b := make([]byte, 16)
    _, err = io.ReadFull(guest, b)
    require.NoError(t, err)
    assert.Equal(t, "SSH-2.0-client\r\n", string(b))
    _, err = guest.Write([]byte("SSH-2.0-OpenSSH\r\n"))
    require.NoError(t, err)
    b = make([]byte, 17)
    _, err = io.ReadFull(stream, b)
    require.NoError(t, err)
    assert.Equal(t, "SSH-2.0-OpenSSH\r\n", string(b))
    require.NoError(t, guest.Close())
    err = errWithin(t, func() error { _, err := stream.Read(make([]byte, 1)); return err })
    assert.ErrorIs(t, err, io.EOF, "the client stream ends when the guest side does")
}

func TestConnectClientCloseClosesGuest(t *testing.T) // as TestExecClientDisconnectClosesGuest, through postConnect

func TestConnectErrorsBeforeUpgrade(t *testing.T) {
    for _, tc := range []struct {
        name    string
        headers map[string]string
        port    int
        err     error
        status  int
        msg     string
    }{
        {"port", nil, 23, manager.ErrPort, 400, "port 22 only"},
        {"upgrade", map[string]string{"Upgrade": "hvm-exec/2"}, 22, nil, 400, "bad request: want Upgrade: hvm-connect/1"},
        {"not found", nil, 22, store.ErrNotFound, 404, "workspace not found"},
        {"state", nil, 22, fmt.Errorf("%w: workspace is stopped", manager.ErrState), 409, "wrong workspace state: workspace is stopped"},
        {"guest", nil, 22, fmt.Errorf("%w: connect 127.0.0.1:22: connection refused", manager.ErrGuest), 502, "guest unreachable: connect 127.0.0.1:22: connection refused"},
        {"quota", nil, 22, fmt.Errorf("%w: sessions: 32 open", manager.ErrQuota), 403, "quota exceeded: sessions: 32 open"},
    } {
        t.Run(tc.name, func(t *testing.T) {
            fm := &fakeManager{connect: func(int, string, int) (io.ReadWriteCloser, error) { return nil, tc.err }}
            resp := postConnect(t, serve(t, fm), "demo", tc.port, tc.headers)
            assert.Equal(t, tc.status, resp.StatusCode)
            assert.Equal(t, tc.msg, decodeError(t, resp))
        })
    }
}

func TestSSHKey(t *testing.T) {
    fm := &fakeManager{sshKey: func(owner int) (api.SSHKey, error) {
        return api.SSHKey{Private: "PEM " + strconv.Itoa(owner), Public: "ssh-ed25519 AAAA hvm owner " + strconv.Itoa(owner) + "\n"}, nil
    }}
    c := serve(t, fm)
    resp, err := c.Get("http://hvmd/v1/ssh-key")
    require.NoError(t, err)
    defer resp.Body.Close()
    require.Equal(t, 200, resp.StatusCode)
    var key api.SSHKey
    require.NoError(t, json.NewDecoder(resp.Body).Decode(&key))
    me := os.Getuid()
    assert.Equal(t, api.SSHKey{Private: "PEM " + strconv.Itoa(me), Public: "ssh-ed25519 AAAA hvm owner " + strconv.Itoa(me) + "\n"}, key)
    resp, err = c.Get("http://hvmd/v1/ssh-key?owner=1000")
    require.NoError(t, err)
    defer resp.Body.Close()
    if me == 0 {
        assert.Equal(t, 200, resp.StatusCode)
        require.NoError(t, json.NewDecoder(resp.Body).Decode(&key))
        assert.Equal(t, "PEM 1000", key.Private)
    } else {
        assert.Equal(t, 403, resp.StatusCode)
    }
}
```

- [ ] **Step 2: Run to verify they fail**

Run: `go test ./daemon/ 2>&1 | head`
Expected: compile failures.

- [ ] **Step 3: Implement** per the Interfaces block; `api.PathWorkspaces`'s doc comment lists `/connect`; the package doc of `daemon` mentions the connect route.

- [ ] **Step 4: Run the suite**

Run: `go test -race ./...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add api daemon
git commit -m "feat(daemon): connect upgrade and ssh-key routes"
```

---

### Task 7: client Connect and SSHKey

**Files:**
- Create: `client/connect.go`
- Modify: `client/exec.go` (`upgrade` takes the action, token and body)
- Test: `client/connect_test.go`

**Interfaces:**
- Produces:
  ```go
  // Connect opens a byte pipe to port of the workspace name's guest and
  // returns it; the caller closes it, and ctx bounds the request only. A
  // non-101 answer is an *Error.
  func (c *Client) Connect(ctx context.Context, name string, port int) (io.ReadWriteCloser, error)
  // SSHKey returns the caller's (or Owner's) ssh keypair.
  func (c *Client) SSHKey(ctx context.Context) (api.SSHKey, error)
  ```
  `upgrade(ctx, path, token string, body []byte) (io.ReadWriteCloser, error)` is the shared upgrade with the error texts parameterised (`connect: upgraded to %q, want %q`).

- [ ] **Step 1: Write the failing tests** in `client/connect_test.go`

```go
// connectHandler is execHandler's twin: it decodes an api.ConnectRequest, hijacks, writes the 101 with api.ConnectUpgrade and runs h.
func connectHandler(t *testing.T, h func(port int, conn net.Conn)) http.HandlerFunc

func TestConnectRoundTrip(t *testing.T) {
    mux := http.NewServeMux()
    mux.Handle("POST /v1/workspaces/{name}/connect", connectHandler(t, func(port int, conn net.Conn) {
        assert.Equal(t, 22, port)
        b := make([]byte, 4)
        io.ReadFull(conn, b)
        conn.Write(bytes.ToUpper(b))
    }))
    c := stub(t, mux)
    s, err := c.Connect(ctx, "demo", 22)
    require.NoError(t, err)
    defer s.Close()
    _, err = s.Write([]byte("ping"))
    require.NoError(t, err)
    b := make([]byte, 4)
    _, err = io.ReadFull(s, b)
    require.NoError(t, err)
    assert.Equal(t, "PING", string(b))
    _, err = s.Read(b)
    assert.ErrorIs(t, err, io.EOF, "the stream ends when the server closes")
}

func TestConnectSendsUpgradeHeadersAndOwner(t *testing.T) {
    mux := http.NewServeMux()
    mux.HandleFunc("POST /v1/workspaces/{name}/connect", func(w http.ResponseWriter, r *http.Request) {
        assert.Equal(t, "Upgrade", r.Header.Get("Connection"))
        assert.Equal(t, "hvm-connect/1", r.Header.Get("Upgrade"))
        assert.Equal(t, "1000", r.URL.Query().Get("owner"))
        body, _ := io.ReadAll(r.Body)
        assert.JSONEq(t, `{"port":22}`, string(body))
        http.Error(w, `{"error":"port 22 only"}`, 400)
    })
    c := stub(t, mux)
    c.Owner = "1000"
    _, err := c.Connect(ctx, "demo", 22)
    var e *Error
    require.ErrorAs(t, err, &e)
    assert.Equal(t, 400, e.Status)
    assert.EqualError(t, err, "port 22 only")
}

func TestConnectWrongUpgradeToken(t *testing.T) // a handler answering 101 with Upgrade: hvm-exec/2: error "connect: upgraded to \"hvm-exec/2\", want \"hvm-connect/1\""

func TestSSHKey(t *testing.T) {
    mux := http.NewServeMux()
    mux.HandleFunc("GET /v1/ssh-key", func(w http.ResponseWriter, r *http.Request) {
        assert.Equal(t, "1000", r.URL.Query().Get("owner"))
        json.NewEncoder(w).Encode(api.SSHKey{Private: "PEM", Public: "ssh-ed25519 AAAA\n"})
    })
    c := stub(t, mux)
    c.Owner = "1000"
    key, err := c.SSHKey(ctx)
    require.NoError(t, err)
    assert.Equal(t, api.SSHKey{Private: "PEM", Public: "ssh-ed25519 AAAA\n"}, key)
}
```

- [ ] **Step 2: Run to verify they fail**

Run: `go test ./client/ 2>&1 | head`
Expected: compile failures.

- [ ] **Step 3: Implement**; the existing exec tests keep passing with the refactored `upgrade`.

- [ ] **Step 4: Run the suite**

Run: `go test -race ./client/`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add client
git commit -m "feat(client): Connect and SSHKey"
```

---

### Task 8: contexts with a user, and the endpoint the commands see

**Files:**
- Modify: `contexts/contexts.go`, `cmd/hvm/context.go`, `cmd/hvm/endpoint.go`, `cmd/hvm/main.go`, `cmd/hvm/commands.go`
- Test: `contexts/contexts_test.go`, `cmd/hvm/context_test.go`, `cmd/hvm/endpoint_test.go`

**Interfaces:**
- Produces:
  ```go
  // contexts
  type Context struct { SSH *url.URL; Socket string; User string } // User: the guest user hvm ssh logs in as, "" for the image's default
  // ConfigDir is hvm's configuration directory: $XDG_CONFIG_HOME/hvm, else
  // $HOME/.config/hvm; an error when neither is set. Path is its contexts.yaml.
  func ConfigDir(getenv func(string) string) (string, error)
  // DefaultUser is the user of the "default" entry, "" when there is none.
  func (s *Store) DefaultUser() string
  ```
  The file may hold `default:` with only `user:`; `ssh` or `socket` on it fails `Load` with `context "default": only user may be set`. `Save` writes the entry when the user is set. `Add("default", ...)` still fails with `invalid context name "default"`; the entry is file-only in this phase. `fileContext.User` is `yaml:"user,omitempty"`.

  ```go
  // cmd/hvm
  // endpoint is the daemon a command talks to and how it was chosen.
  type endpoint struct {
      client *client.Client
      name   string // the context's name; contexts.Default for the local daemon
      socket string // the socket path when --socket or $HVM_SOCKET chose it, else ""
      user   string // the context's user, "" when unset
      owner  string // the --owner value, "" when unset; run sets it and client.Owner
      getenv func(string) string // the environment run was given
  }
  func resolve(socket, ctxName string, getenv func(string) string, stderr io.Writer) (*endpoint, error) // was endpoint(); fills all but owner
  type command func(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error
  ```
  Every command in `commands.go` uses `ep.client` where it used `c`. `resolve` keeps today's selection order and, for the default endpoint reached through a context name (not through a socket), fills `user` from the file's `default` entry when the file loads; a file that fails to load does not fail `--context default`, as today. `hvm context add NAME URL [--socket PATH] [--user NAME]`; `hvm context ls` prints `NAME SSH SOCKET USER`, a row without a user ends after its socket (no trailing tab).

- [ ] **Step 1: Write the failing tests**

`contexts/contexts_test.go`:

```go
func TestUserRoundTrips(t *testing.T) {
    path := filepath.Join(t.TempDir(), "contexts.yaml")
    s, _ := Load(path)
    u, _ := ParseURL("ssh://box")
    require.NoError(t, s.Add("box", Context{SSH: u, User: "me"}))
    require.NoError(t, s.Save())
    s, err := Load(path)
    require.NoError(t, err)
    c, _ := s.Get("box")
    assert.Equal(t, "me", c.User)
    assert.Equal(t, "", s.DefaultUser())
}

func TestDefaultEntryWithUserOnly(t *testing.T) {
    path := filepath.Join(t.TempDir(), "contexts.yaml")
    require.NoError(t, os.WriteFile(path, []byte("contexts:\n  default:\n    user: dev\n  box:\n    ssh: ssh://box\n"), 0o600))
    s, err := Load(path)
    require.NoError(t, err)
    assert.Equal(t, "dev", s.DefaultUser())
    assert.Equal(t, []string{"default", "box"}, s.Names())
    _, err = s.Get("default")
    assert.ErrorIs(t, err, ErrNotFound)
    require.NoError(t, s.Save())
    b, _ := os.ReadFile(path)
    assert.Contains(t, string(b), "default:\n        user: dev\n")

    require.NoError(t, os.WriteFile(path, []byte("contexts:\n  default:\n    ssh: ssh://box\n"), 0o600))
    _, err = Load(path)
    assert.EqualError(t, err, "contexts file "+path+`: context "default": only user may be set`)
}

func TestConfigDir(t *testing.T) {
    d, err := ConfigDir(func(k string) string { if k == "XDG_CONFIG_HOME" { return "/x" }; return "" })
    require.NoError(t, err)
    assert.Equal(t, "/x/hvm", d)
    d, _ = ConfigDir(func(k string) string { if k == "HOME" { return "/home/me" }; return "" })
    assert.Equal(t, "/home/me/.config/hvm", d)
}
```

(The `Save` assertion's indentation follows `yaml.v3`'s default of four spaces, as the existing save tests show; adjust to what they assert.)

`cmd/hvm/context_test.go`: `TestContextAddUseLs` expects `"NAME SSH SOCKET USER\n" + "default - /run/hvm/hvmd.sock\n" + "box* ssh://me@box /run/hvm/hvmd.sock\n"` after collapse; add:

```go
func TestContextAddUser(t *testing.T) {
    getenv, path := contextEnv(t)
    code, _, errb := runContext(getenv, "add", "box", "ssh://me@box", "--user", "dev")
    require.Equal(t, 0, code, errb)
    b, _ := os.ReadFile(path)
    assert.Contains(t, string(b), "user: dev")
    require.NoError(t, os.WriteFile(path, append(b, "    default:\n        user: root\n"...), 0o600)) // hand-edited default entry, indentation as yaml.v3 writes contexts
    code, out, errb := runContext(getenv, "ls")
    require.Equal(t, 0, code, errb)
    assert.Equal(t, "NAME SSH SOCKET USER\n"+
        "default* - /run/hvm/hvmd.sock root\n"+
        "box ssh://me@box /run/hvm/hvmd.sock dev\n", collapse(out))
}
```

`cmd/hvm/endpoint_test.go`:

```go
func TestResolveCarriesContextUser(t *testing.T) {
    getenv, path := remoteEnv(t, map[string]string{})
    require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
    require.NoError(t, os.WriteFile(path, []byte("contexts:\n  default:\n    user: dev\n  box:\n    ssh: ssh://me@localhost\n    user: me\n"), 0o600))
    ep, err := resolve("", "box", getenv, io.Discard)
    require.NoError(t, err)
    assert.Equal(t, "box", ep.name)
    assert.Equal(t, "me", ep.user)
    assert.Empty(t, ep.socket)
    ep, err = resolve("", "", getenv, io.Discard)
    require.NoError(t, err)
    assert.Equal(t, "default", ep.name)
    assert.Equal(t, "dev", ep.user, "the default entry's user applies to the local daemon")
    ep, err = resolve("/tmp/x.sock", "", getenv, io.Discard)
    require.NoError(t, err)
    assert.Equal(t, "/tmp/x.sock", ep.socket)
    assert.Equal(t, "default", ep.name)
    assert.Empty(t, ep.user, "a socket never reads the file")
    require.NoError(t, os.WriteFile(path, []byte("contexts:\n  default:\n    ssh: ssh://nope\n"), 0o600))
    ep, err = resolve("", "default", getenv, io.Discard)
    require.NoError(t, err, "--context default survives a broken file")
    assert.Empty(t, ep.user)
}
```

- [ ] **Step 2: Run to verify they fail**

Run: `go test ./contexts/ ./cmd/hvm/ 2>&1 | head`
Expected: compile failures.

- [ ] **Step 3: Implement** per the Interfaces block. `contexts.Path` becomes `ConfigDir` plus `contexts.yaml`. `usage` gains `[--user NAME]` on `context add` and `NAME SSH SOCKET USER` on `context ls`.

- [ ] **Step 4: Run the suite**

Run: `go test -race ./contexts/ ./cmd/hvm/`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add contexts cmd/hvm
git commit -m "feat(contexts): a user per context, endpoint carried to commands"
```

---

### Task 9: hvm dial-guest

**Files:**
- Create: `cmd/hvm/dialguest.go`
- Modify: `cmd/hvm/main.go` (`commands` map, `usage`)
- Test: `cmd/hvm/dialguest_test.go`

**Interfaces:**
- Consumes: `(*client.Client).Connect`, `endpoint`, `stdinSource`.
- Produces: `dialGuest(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error`, registered as `dial-guest`; `relayStream(ctx context.Context, stream io.ReadWriteCloser, in io.Reader, out io.Writer) error` copies `in` to the stream and the stream to `out`, returns nil when the stream-to-out copy ends however it ends (the agent's relay closes both ends, so the host side never waits for a half-close), and closes the stream when ctx is done, which ends the copy; the command then exits 130 silently as `dial-stdio` does. `hvm dial-guest NAME` takes exactly one positional; it goes through `resolve` like every command, so `--context`, `$HVM_CONTEXT`, `--socket` and `--owner` apply; an error before the upgrade is `hvm: <message>`, exit 1. The usage line: `dial-guest NAME          relay stdio to the workspace's sshd; the ProxyCommand of hvm ssh, not meant to be run by hand`.

- [ ] **Step 1: Write the failing tests** in `cmd/hvm/dialguest_test.go`

```go
// connectStub starts a stub hvmd whose POST /v1/workspaces/{name}/connect hijacks, writes the 101 with api.ConnectUpgrade and runs h on the raw connection (a bufConn over the hijacked reader), closing it when h returns; it records the request's owner query and port in rec.
type connectCall struct{ name, owner string; port int }
func connectStub(t *testing.T, rec *connectCall, h func(conn net.Conn)) string

func TestDialGuestRelays(t *testing.T) {
    var rec connectCall
    sock := connectStub(t, &rec, func(conn net.Conn) {
        b := make([]byte, 5)
        io.ReadFull(conn, b)
        conn.Write(bytes.ToUpper(b))
    })
    fakeStdin(t, strings.NewReader("hello"), false)
    var out, errb bytes.Buffer
    code := run(ctx, []string{"--socket", sock, "--owner", "1000", "dial-guest", "demo"}, &out, &errb, noEnv)
    assert.Equal(t, 0, code, errb.String())
    assert.Equal(t, "HELLO", out.String())
    assert.Empty(t, errb.String())
    assert.Equal(t, connectCall{name: "demo", owner: "1000", port: 22}, rec)
}

func TestDialGuestEndsWhenGuestCloses(t *testing.T) {
    sock := connectStub(t, &connectCall{}, func(conn net.Conn) { conn.Write([]byte("bye")) })
    pr, pw := io.Pipe()
    t.Cleanup(func() { pw.Close() })
    fakeStdin(t, pr, false) // stdin never ends
    var out, errb bytes.Buffer
    done := make(chan int, 1)
    go func() { done <- run(ctx, []string{"--socket", sock, "dial-guest", "demo"}, &out, &errb, noEnv) }()
    select {
    case code := <-done:
        assert.Equal(t, 0, code)
    case <-time.After(2 * time.Second):
        t.Fatal("dial-guest did not exit after the guest closed")
    }
    assert.Equal(t, "bye", out.String())
}

func TestDialGuestErrorBeforeUpgrade(t *testing.T) {
    mux := http.NewServeMux()
    mux.HandleFunc("POST /v1/workspaces/{name}/connect", func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(409)
        io.WriteString(w, `{"error":"wrong workspace state: workspace is stopped"}`)
    })
    var out, errb bytes.Buffer
    code := run(ctx, []string{"--socket", stubServer(t, mux), "dial-guest", "demo"}, &out, &errb, noEnv)
    assert.Equal(t, 1, code)
    assert.Equal(t, "hvm: wrong workspace state: workspace is stopped\n", errb.String())
    assert.Empty(t, out.String())
}

func TestDialGuestUsage(t *testing.T) {
    var out, errb bytes.Buffer
    assert.Equal(t, 2, run(ctx, []string{"dial-guest"}, &out, &errb, noEnv))
    assert.Equal(t, 2, run(ctx, []string{"dial-guest", "a", "b"}, &out, &errb, noEnv))
    assert.Contains(t, errb.String(), usage)
}

func TestDialGuestThroughContext(t *testing.T) {
    sock := connectStub(t, &connectCall{}, func(conn net.Conn) { b := make([]byte, 2); io.ReadFull(conn, b); conn.Write(b) })
    fakeSSH(t, "relay", sock)
    getenv, path := remoteEnv(t, map[string]string{"HVM_CONTEXT": "box"})
    writeContexts(t, path, "default")
    fakeStdin(t, strings.NewReader("ok"), false)
    code, out, errb := runHVM(getenv, "dial-guest", "demo")
    assert.Equal(t, 0, code, errb)
    assert.Equal(t, "ok", out, "$HVM_CONTEXT picks the tunnel, unlike dial-stdio")
}

func TestDialGuestInterrupted(t *testing.T) // as TestRunDialStdioInterrupted: a stub that answers 101 then stays silent, ctx cancelled after 100 ms, exit 130, nothing on stderr
```

- [ ] **Step 2: Run to verify they fail**

Run: `go test ./cmd/hvm/ -run DialGuest 2>&1 | head`
Expected: compile failures.

- [ ] **Step 3: Implement** per the Interfaces block.

- [ ] **Step 4: Run the suite**

Run: `go test -race ./cmd/hvm/`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/hvm
git commit -m "feat(hvm): dial-guest, the ProxyCommand"
```

---

### Task 10: hvm ssh and hvm ssh-config

**Files:**
- Create: `cmd/hvm/ssh.go`, `cmd/hvm/sshfiles.go`
- Modify: `cmd/hvm/main.go` (`commands`, `usage`), `cmd/hvm/commands.go` (`parseArgs` accepts `want < 0` as any count)
- Test: `cmd/hvm/ssh_test.go`

**Interfaces:**
- Consumes: `endpoint`, `(*client.Client).Get/List/SSHKey`, `contexts.ConfigDir`, `shellquote.Join`.
- Produces, in `sshfiles.go`:
  ```go
  // sshDir is where hvm keeps ssh material: <ConfigDir>/ssh.
  func sshDir(getenv func(string) string) (string, error)
  // ensureIdentity returns <dir>/<endpoint>/id_ed25519, fetching the key with fetch when the file is missing and writing it 0600 in a 0700 directory; an existing file is never refreshed.
  func ensureIdentity(dir, endpoint string, fetch func() (api.SSHKey, error)) (string, error)
  // writeKnownHost replaces the line for alias in <dir>/known_hosts (0600, written atomically through a temp file) with "<alias> <hostKey>\n", keeping every other line, and returns the file's path.
  func writeKnownHost(dir, alias, hostKey string) (string, error)
  // proxyCommand returns the ProxyCommand for name: hvm's absolute path, then
  // --context NAME or --socket PATH, --owner UID when ep.owner is set, and
  // dial-guest NAME, joined with shellquote.Join.
  func proxyCommand(hvm string, ep *endpoint, name string) string
  // sshArgs returns the ssh options for alias: -o ProxyCommand=..., -o HostKeyAlias=alias, -o UserKnownHostsFile=knownHosts, -o StrictHostKeyChecking=yes, -o IdentitiesOnly=yes, -i identity, -l user, in that order.
  func sshArgs(proxy, alias, knownHosts, identity, user string) []string
  // stanza returns the ~/.ssh/config block: "Host alias\n" then seven four-space-indented lines (User, ProxyCommand, HostKeyAlias, UserKnownHostsFile, StrictHostKeyChecking, IdentitiesOnly, IdentityFile), newline-terminated.
  func stanza(proxy, alias, knownHosts, identity, user string) string
  ```
  and in `ssh.go`: `sshCmd(ctx, ep, args, stdout, stderr) error` registered as `ssh`, `sshConfig(...)` as `ssh-config`; `var execve = syscall.Exec` and `var executable = os.Executable` as test seams. `hvm ssh [--user NAME] NAME [-- SSH-ARGS...]`: `--` is optional; before it, flags and one positional. Steps: `Get` the workspace; not `running` is `workspace is <state>`; empty `HostKey` is `workspace NAME has no host key; re-create it`; `exec.LookPath("ssh")` failing is `ssh not found in PATH`; `ensureIdentity`, `writeKnownHost`; user by precedence; `ep.client.Close()`; `execve(ssh, append([]string{"ssh"}, sshArgs(...)..., alias, sshArgsAfterDashDash...), os.Environ())`, and its error as `exec ssh: <err>`. `hvm ssh-config [NAME...]`: each named workspace, or `List` when none, in that order; a workspace without a host key prints `hvm: workspace NAME has no host key; re-create it` to stderr and is skipped, and the command exits 1 at the end when any was; stanzas go to stdout separated by one blank line; the identity is ensured once, the known_hosts line per workspace. The usage lines:
  ```
    ssh [--user NAME] NAME [-- SSH-ARGS]  log into a workspace with the system ssh
    ssh-config [NAME...]    print ~/.ssh/config stanzas for workspaces (all of them when none is named)
  ```

- [ ] **Step 1: Write the failing tests** in `cmd/hvm/ssh_test.go`

```go
// sshEnv returns a getenv with XDG_CONFIG_HOME at a fresh directory (HOME and PATH passed through), the directory, and a stub hvmd serving ws as "demo" and key from GET /v1/ssh-key, counting key fetches in *fetches; sockets set by vars as remoteEnv does.
func sshEnv(t *testing.T, ws api.Workspace, key api.SSHKey, fetches *int32, vars map[string]string) (getenv func(string) string, cfgDir, sock string)

// recordExec replaces execve with a recorder until t ends and returns the recorded argv and path.
func recordExec(t *testing.T) *struct{ path string; argv []string }

var demoWS = api.Workspace{Name: "demo", State: "running", DefaultUser: "vscode", HostKey: "ssh-ed25519 AAAAHOST hvm host 1a2b"}
var testKey = api.SSHKey{Private: "-----BEGIN OPENSSH PRIVATE KEY-----\nX\n-----END OPENSSH PRIVATE KEY-----\n", Public: "ssh-ed25519 AAAAOWNER hvm owner 1000\n"}

func TestSSHComposesCommand(t *testing.T) {
    var fetches int32
    getenv, cfgDir, sock := sshEnv(t, demoWS, testKey, &fetches, nil)
    fakeSSH(t, "exit0", "")
    rec := recordExec(t)
    hvm, _ := os.Executable()
    code, out, errb := runHVM(getenv, "--socket", sock, "ssh", "demo", "--", "-v", "id")
    require.Equal(t, 0, code, errb)
    assert.Empty(t, out)
    identity := filepath.Join(cfgDir, "hvm", "ssh", "default", "id_ed25519")
    known := filepath.Join(cfgDir, "hvm", "ssh", "known_hosts")
    assert.True(t, strings.HasSuffix(rec.path, "/ssh"), rec.path)
    assert.Equal(t, []string{"ssh",
        "-o", "ProxyCommand=" + hvm + " --socket " + sock + " dial-guest demo",
        "-o", "HostKeyAlias=demo.default.hvm",
        "-o", "UserKnownHostsFile=" + known,
        "-o", "StrictHostKeyChecking=yes", "-o", "IdentitiesOnly=yes",
        "-i", identity, "-l", "vscode", "demo.default.hvm", "-v", "id"}, rec.argv)
    b, err := os.ReadFile(identity)
    require.NoError(t, err)
    assert.Equal(t, testKey.Private, string(b))
    info, _ := os.Stat(identity)
    assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
    info, _ = os.Stat(filepath.Dir(identity))
    assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
    b, _ = os.ReadFile(known)
    assert.Equal(t, "demo.default.hvm ssh-ed25519 AAAAHOST hvm host 1a2b\n", string(b))
    info, _ = os.Stat(known)
    assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

    code, _, errb = runHVM(getenv, "--socket", sock, "ssh", "--user", "bob", "demo")
    require.Equal(t, 0, code, errb)
    assert.Equal(t, int32(1), atomic.LoadInt32(&fetches), "the key is fetched once")
    assert.Equal(t, "bob", rec.argv[slices.Index(rec.argv, "-l")+1])
    assert.Equal(t, "demo.default.hvm", rec.argv[len(rec.argv)-1])
}

func TestSSHKnownHostsRewrite(t *testing.T) {
    getenv, cfgDir, sock := sshEnv(t, demoWS, testKey, new(int32), nil)
    fakeSSH(t, "exit0", "")
    recordExec(t)
    known := filepath.Join(cfgDir, "hvm", "ssh", "known_hosts")
    require.NoError(t, os.MkdirAll(filepath.Dir(known), 0o700))
    require.NoError(t, os.WriteFile(known, []byte("other.default.hvm ssh-ed25519 AAAAOTHER\ndemo.default.hvm ssh-ed25519 AAAASTALE\n"), 0o600))
    code, _, errb := runHVM(getenv, "--socket", sock, "ssh", "demo")
    require.Equal(t, 0, code, errb)
    b, _ := os.ReadFile(known)
    assert.Equal(t, "other.default.hvm ssh-ed25519 AAAAOTHER\ndemo.default.hvm ssh-ed25519 AAAAHOST hvm host 1a2b\n", string(b))
}

func TestSSHThroughContextUsesContextUser(t *testing.T) {
    getenv, cfgDir, sock := sshEnv(t, demoWS, testKey, new(int32), map[string]string{"HVM_CONTEXT": "box"})
    fakeSSH(t, "relay", sock)
    path := filepath.Join(cfgDir, "hvm", "contexts.yaml")
    require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
    require.NoError(t, os.WriteFile(path, []byte("contexts:\n  box:\n    ssh: ssh://me@localhost\n    socket: /run/hvm/hvmd.sock\n    user: me\n"), 0o600))
    rec := recordExec(t)
    hvm, _ := os.Executable()
    code, _, errb := runHVM(getenv, "ssh", "demo")
    require.Equal(t, 0, code, errb)
    assert.Equal(t, "ProxyCommand="+hvm+" --context box dial-guest demo", rec.argv[2])
    assert.Equal(t, "HostKeyAlias=demo.box.hvm", rec.argv[4])
    assert.Equal(t, "me", rec.argv[slices.Index(rec.argv, "-l")+1])
    assert.FileExists(t, filepath.Join(cfgDir, "hvm", "ssh", "box", "id_ed25519"))
    code, _, errb = runHVM(getenv, "ssh", "--user", "root", "demo")
    require.Equal(t, 0, code, errb)
    assert.Equal(t, "root", rec.argv[slices.Index(rec.argv, "-l")+1], "--user wins over the context")
}

func TestSSHDefaultContextIsPinned(t *testing.T) {
    getenv, _, sock := sshEnv(t, demoWS, testKey, new(int32), nil)
    orig := defaultSocket
    defaultSocket = sock
    t.Cleanup(func() { defaultSocket = orig })
    fakeSSH(t, "exit0", "")
    rec := recordExec(t)
    hvm, _ := os.Executable()
    code, _, errb := runHVM(getenv, "ssh", "demo")
    require.Equal(t, 0, code, errb)
    assert.Equal(t, "ProxyCommand="+hvm+" --context default dial-guest demo", rec.argv[2])
}

func TestSSHOwnerIsPassedToTheProxy(t *testing.T) // --owner 1000: ProxyCommand ends "--owner 1000 dial-guest demo" after the endpoint flag, and the Get carried ?owner=1000

func TestSSHErrors(t *testing.T) {
    for name, tc := range map[string]struct {
        ws   api.Workspace
        args []string
        ssh  bool // an ssh on PATH
        msg  string
    }{
        "stopped":     {api.Workspace{Name: "demo", State: "stopped", HostKey: "k"}, []string{"ssh", "demo"}, true, "hvm: workspace is stopped\n"},
        "no host key": {api.Workspace{Name: "demo", State: "running"}, []string{"ssh", "demo"}, true, "hvm: workspace demo has no host key; re-create it\n"},
        "no ssh":      {demoWS, []string{"ssh", "demo"}, false, "hvm: ssh not found in PATH\n"},
    } {
        t.Run(name, func(t *testing.T) {
            getenv, cfgDir, sock := sshEnv(t, tc.ws, testKey, new(int32), nil)
            if tc.ssh { fakeSSH(t, "exit0", "") } else { noSSH(t) }
            rec := recordExec(t)
            code, out, errb := runHVM(getenv, append([]string{"--socket", sock}, tc.args...)...)
            assert.Equal(t, 1, code)
            assert.Equal(t, tc.msg, errb)
            assert.Empty(t, out)
            assert.Nil(t, rec.argv, "ssh was not run")
            assert.NoFileExists(t, filepath.Join(cfgDir, "hvm", "ssh", "known_hosts"))
        })
    }
    getenv, _, sock := sshEnv(t, demoWS, testKey, new(int32), nil)
    code, _, errb := runHVM(getenv, "--socket", sock, "ssh")
    assert.Equal(t, 2, code)
    assert.Contains(t, errb, usage)
}

func TestSSHConfigPrintsStanzas(t *testing.T) {
    // sshEnv's stub also serves GET /v1/workspaces with [demoWS, other] where other is demoWS renamed "other" with DefaultUser "root" and HostKey "ssh-ed25519 AAAAOTHER"; and GET /v1/workspaces/other.
    getenv, cfgDir, sock := sshEnv(t, demoWS, testKey, new(int32), nil)
    fakeSSH(t, "exit0", "")
    hvm, _ := os.Executable()
    identity := filepath.Join(cfgDir, "hvm", "ssh", "default", "id_ed25519")
    known := filepath.Join(cfgDir, "hvm", "ssh", "known_hosts")
    code, out, errb := runHVM(getenv, "--socket", sock, "ssh-config", "demo")
    require.Equal(t, 0, code, errb)
    assert.Equal(t, "Host demo.default.hvm\n"+
        "    User vscode\n"+
        "    ProxyCommand "+hvm+" --socket "+sock+" dial-guest demo\n"+
        "    HostKeyAlias demo.default.hvm\n"+
        "    UserKnownHostsFile "+known+"\n"+
        "    StrictHostKeyChecking yes\n"+
        "    IdentitiesOnly yes\n"+
        "    IdentityFile "+identity+"\n", out)
    assert.FileExists(t, identity)
    b, _ := os.ReadFile(known)
    assert.Equal(t, "demo.default.hvm ssh-ed25519 AAAAHOST hvm host 1a2b\n", string(b))

    code, out, errb = runHVM(getenv, "--socket", sock, "ssh-config")
    require.Equal(t, 0, code, errb)
    assert.Equal(t, 2, strings.Count(out, "Host "))
    assert.Contains(t, out, "\n\nHost other.default.hvm\n    User root\n")
    b, _ = os.ReadFile(known)
    assert.Equal(t, "demo.default.hvm ssh-ed25519 AAAAHOST hvm host 1a2b\nother.default.hvm ssh-ed25519 AAAAOTHER\n", string(b))
}

func TestSSHConfigSkipsWorkspacesWithoutHostKey(t *testing.T) // a listing with one keyless workspace: its stanza is absent, stderr has "hvm: workspace old has no host key; re-create it", the others print, exit 1

func TestSSHConfigNoWorkspaces(t *testing.T) // an empty listing: no output, exit 0, no known_hosts written
```

- [ ] **Step 2: Run to verify they fail**

Run: `go test ./cmd/hvm/ -run 'TestSSH' 2>&1 | head`
Expected: compile failures.

- [ ] **Step 3: Implement** per the Interfaces block. `ensureIdentity` writes through `O_EXCL` as `sshkey.Ensure` does and reads back on `ErrExist`; `writeKnownHost` keeps lines whose first field differs from the alias, drops blank duplicates, and uses the temp-file-and-rename of `contexts.Save`.

- [ ] **Step 4: Run the suite**

Run: `go test -race ./... && go vet ./...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/hvm
git commit -m "feat(hvm): ssh and ssh-config"
```

---

### Task 11: docs, roadmap and spec amendments

**Files:**
- Modify: `README.md`, `docs/ROADMAP.md`, `docs/superpowers/specs/2026-10-13-phase4a-interactive-shell-design.md`

- [ ] **Step 1: README**
  - Command list in "Use the CLI": after the `exec -t` line add `hvm ssh demo                             # log in as the image's USER through the guest's sshd; -- passes ssh arguments`, `hvm ssh --user dev demo -- id`, `hvm ssh-config demo >> ~/.ssh/config    # then ssh demo.default.hvm, or an editor's remote-SSH to demo.default.hvm`; `context add` line gains `[--user NAME]`; `context ls` shows `USER`; after `dial-stdio` add `hvm dial-guest NAME                      # the ProxyCommand hvm ssh and ssh-config use; not meant to be run by hand`.
  - A paragraph after the exec paragraph: what `hvm ssh` does (the key fetched once into `~/.config/hvm/ssh/<context>/id_ed25519`, `known_hosts` rewritten on every run so a re-created workspace just works, the user precedence `--user`, the context's `user`, the image's `USER`, root; exit codes are ssh's, 255 on a connection failure; `hvm ssh` needs the system `ssh` on PATH; `ssh-config` writes absolute paths and pins the context, so the stanza works from an editor whatever its environment).
  - "Use from a laptop": `hvm ssh demo` and `hvm ssh-config` work through a context; `hvm context add box ssh://me@box --user dev` makes every `hvm ssh` through `box` log in as `dev`; a `default:` entry with only `user:` in `contexts.yaml` does the same for the local host.
  - "What lives on the host": `/var/lib/hvm/keys/<uid>/id_ed25519` and `.pub` (0700/0600/0644, root; the owner's key, fetched through the API, never removed); `ssh_host_ed25519_key` and `.pub` in each `vms/<id>/`; the image bullet gains `openssh-server` listening on the guest's loopback only with the host key and the owner's key under `/etc/ssh/authorized_keys.d/`.
  - Smoke checks: insert 15 `hvm ssh demo` (logs in as root for the example without prompts; `exit` ends it with 0; `hvm ssh demo -- id` prints the id; a workspace whose Dockerfile has `RUN useradd -m dev` and `USER dev` logs in as `dev`; one with `USER 1001` and no such user fails the create with `default user "1001" does not exist in the image`), 16 (`hvm ssh-config demo >> ~/.ssh/config`, then `ssh demo.default.hvm id` works and an editor's remote-SSH to `demo.default.hvm` opens), 17 (through a context from another user or host, checks 14 and 15 again); the 4a-1 checks 15 and 16 become 18 and 19; remove the sentence `Phase 4a-2 will add checks 15 to 17 and renumber the stop check to 18.`
  - Known limitations: the pre-4a bullet becomes "Workspaces created before phase 4a-2 cannot start: an agent speaking protocol 1 fails `hvm start` with `agent: protocol 1 not supported`, an image without sshd with `agent: sshd did not answer within 30s`; remove and re-create them (rebuild arrives in 4b). One that was running when hvmd was upgraded ..." (keep the rest).
- [ ] **Step 2: Roadmap**: the 4a row becomes `Done 2026-10-13`; the 4a section says both plans are done, links `docs/superpowers/plans/2026-10-13-phase4a2-hvm-ssh.md`, and its last paragraph becomes past tense (what shipped: pty exec, `hvm ssh` and `ssh-config` through `dial-guest`, the default user from `USER` with a per-context override, hvmd-managed keys baked at create).
- [ ] **Step 3: Spec amendments**, each one sentence at the place it changes, prefixed `Amended in 4a-2:`: `image.BuildRequest` carries the keys and `Build` returns the default user; the 502's message is wrapped as `guest unreachable: <agent message>` like every guest failure; the `ProxyCommand` uses hvm's absolute path and always pins the endpoint with `--context NAME` or `--socket PATH`; the `default` context entry is file-only; a 4a-1 workspace fails `hvm start` with `sshd did not answer`.
- [ ] **Step 4: Verify** `go test -race ./...` passes and `git grep -n '4a-2 will' README.md` prints nothing.
- [ ] **Step 5: Commit**

```bash
git add README.md docs
git commit -m "docs: README, roadmap and spec amendments for phase 4a-2"
```

---

## Manual e2e (controller, after the final review)

On this host: `go build ./... && sh scripts/install.sh`; confirm `hvm start` of a 4a-1 workspace fails with `agent: sshd did not answer within 30s`, then re-create `demo` from `examples/ubuntu/hvm.yaml` (the build log shows `openssh-server`, the `COPY` of the keys and the `getent` line is absent for root); README smoke checks 3 to 12 (check 10's 33rd session may be a `hvm ssh`), 14, 15 to 17 (16 without the editor part, which Dmitry does from a laptop; a second workspace with `USER dev` and a failing `USER 1001` create), 18 and 19, and 15 again through a context (`ssh://root@localhost` with root's own key temporarily in its `authorized_keys`, or an `hvmtest` user as phase 3's check 13 did).
