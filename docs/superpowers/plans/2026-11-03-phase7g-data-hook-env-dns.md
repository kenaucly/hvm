# Phase 7g: data-disk hook, image environment, host DNS default Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A `hooks.on_data_create` list runs once per data disk, at the first start after hvmd seeds the disk, with `on_create`'s pending and retry rules; the image's `ENV` and `WORKDIR`, with `env` and `workdir` keys of `hvm.yaml` layered over them as no-build settings, reach hooks, `hvm exec` and login shells through protocol 10; and hvmd fills the DNS default from `--default-dns` instead of the CLI.

**Architecture:** Ten tasks, each green on its own, bottom up: the YAML and API types in `api` and `spec`; migration 12 in `store`; the image inspect and the profile snippet in `image`; protocol 10, the environment writer and the exec environment in `agent/wire`, `agent` and `cmd/hvm-agent`; the data-disk hook, then the environment, then the DNS default in `manager` with hvmd's flag in `cmd/hvmd`; the CLI; the docs with smoke checks 89 to 96; the host checks. The agent writes `/etc/hvm/env` and `/etc/hvm/workdir` at every `Setup` from what hvmd sends and reads them back at every exec, so no value is baked into the image.

**Tech Stack:** Go 1.24, no new dependency; testify; `run.Fake`, the `manager` fixture with `hookAgent` and `guesttest`, `applyStub` in `cmd/hvm`, the `agent` fakes over `net.Pipe`.

**Spec:** `docs/superpowers/specs/2026-11-03-phase7g-data-hook-env-dns-design.md`. Details decided here and not in the spec:

- The agent refuses an `ExecRequest` whose `Hook` is not one of its known names (`agent.go`, `hook %q: unknown name`), so the agent does change for the hook: `on_data_create` joins the list. The spec's sentence that the agent needs no change for the hook is corrected with an `Amended in 7g:` sentence in Task 9.
- `image.DockerBuildx.Build` returns `(BuildInfo, error)`, `type BuildInfo struct { DefaultUser, Family, WorkDir string; Env []string }`, in place of `(defaultUser, family string, err error)`, so the two new values ride beside the two old ones; `manager.build` copies them into `buildResult` as `ImageEnv` and `ImageWorkdir`.
- The image's values travel on the wire as `Setup.ImageEnv`, and the YAML's as `Setup.Env`, separately, since the agent expands `$NAME` in the YAML's entries only.
- The agent gains one interface, `Environment`, with the real `OSEnvironment` over an `os.Root`, as `Identifier` and `OSIdentifier` are, and `Serve` takes it as one more parameter after `idf`. `ExecRunner` gains `EnvDir string`, "" meaning `/etc/hvm`, and `findCommand` takes the PATH to search.
- The merged list is built by `MergeEnv(base, imageEnv, env []string) []string`, exported from `agent` for its tests: the image's entries in order, then each YAML entry, expanded with `os.Expand` against base, the image's entries and the YAML entries before it, replacing an entry of its name in place or appended. The file holds the merged list and never the base.
- `store.Workspace.Env` is `map[string]string`, stored as a JSON object, "" when empty; `ImageEnv` is `[]string`, stored as a JSON list, "" when empty. `SpecUpdate` carries all four new string fields and `DataCreatePending *bool` with the `COALESCE` pattern of `CreatePending`.
- `specFromCreate(cs api.CreateSpec, defaultDNS []string)` fills the DNS default after `ApplyDefaults`; `manager.Config.DefaultDNS` is it, and `New` sets it to `spec.DefaultDNS` when empty, so every existing test and caller keeps `1.1.1.1`.
- `spec.defaultDNS` becomes the exported `spec.DefaultDNS`, the one value hvmd's flag defaults to.
- `examples/ubuntu/hvm.yaml` comments its `dns` list out, since an active `1.1.1.1` would override a host default, and its comment says the default is the host's.
- `Plan`'s stop reason for a suspended workspace with a pending hook stays `workspace is suspended`, as today for `create_pending`; `on_data_create pending` appears only for a running one, after `on_create pending`.
- The YAML `env` entries are sent and stored sorted by name; the API reports `env` as the map.
- Smoke checks 89 to 96 are written in Task 9 and run in Task 10.

## Global Constraints

- Exact texts: the YAML keys `on_data_create`, `env` and `workdir`; the JSON fields `on_data_create`, `data_create_pending`, `env`, `workdir`, `image_env` and `image_workdir`; the columns `data_create_pending`, `image_env`, `image_workdir`, `env` and `workdir`; the wire fields `image_env`, `env` and `workdir`; the plan reasons `on_data_create pending`, `env` and `workdir`; the hook name `on_data_create` in markers and errors; the errors `hooks.on_data_create: needs a data disk`, `env.NAME: name must match [A-Za-z_][A-Za-z0-9_]*`, `env.HOME: name is reserved`, `env.X: value is longer than 4096 bytes`, `env: 65 entries is over the limit of 64`, `workdir: must be an absolute path or start with ~/`, `read image config: <error>`, `image env is over 64 KiB`, `env file: <error>`, `workdir file: <error>`, `--default-dns: must be a comma-separated list of IP addresses, got "x"`; the files `/etc/hvm/env`, `/etc/hvm/workdir` and `/etc/profile.d/hvm-env.sh`; the flag `--default-dns`.
- `wire.Protocol` is 10; migration 12 is the twelfth entry of `store.migrations` and the migration tests assert `len(migrations)`.
- Limits: 64 `env` entries of at most 4096 bytes each, names matching `spec.SecretNamePattern`; `workdir` at most 4096 bytes, no NUL, absolute or `~/`-prefixed, cleaned; the image's `Env` at most 64 KiB counted as the lengths of its entries plus one byte each.
- `env` reserves `HOME`, `USER`, `HVM_WORKSPACE`, `HVM_HOOK`, `SSH_AUTH_SOCK` and `SSH_AUTH_SOCK_FORWARDED` and allows `PATH`, `LANG` and `TERM`.
- The exec environment order: the agent's base (`PATH` the constant, `HOME`, `USER`, `LANG`, `HVM_WORKSPACE`), the entries of `/etc/hvm/env`, the exported secrets, `HVM_HOOK`, `TERM`; a later entry replaces an earlier one of its name.
- The data-disk flag is set only where hvmd seeds a data disk: `Create` with `data`, `Rebuild` with `seed`, which covers a spec that gains a disk and a row whose `data.ext4` is missing. Nothing else sets it.
- Messages lower-case, no parentheses, no em-dashes anywhere in code, docs or comments; doc comments and README prose wrap at about 80 columns.
- Tests never name a real absolute path, even as a negative case: every path a test touches is under `t.TempDir()`. The suite runs as root on the development host.
- All tests pass without root, KVM or Docker and with `-race`; `go build ./... && go vet ./... && test -z "$(gofmt -l .)"` passes at every commit. Smoke checks are appended, never renumbered.
- Branch `phase7g-data-hook-env-dns` off `main` in the main checkout, never a worktree. Every commit message ends with the two lines `Co-Authored-By: Claude Fable 5.1 <noreply@anthropic.com>` and `Claude-Session: https://claude.ai/code/session_01UryA55UdujZFYx6KXfN4u8`.

## Review Focus

1. A rebuild that fails after the data disk was seeded for a spec that gains one must leave `data_create_pending` as it was, false, since the row is not written; and a rebuild of a row with the flag still set, whose disk is kept, must keep it set. Test in Task 5.
2. An image whose `ENV` sets `PATH` must not lose the agent's directories a hook needs: the file's `PATH` replaces the base, as Docker's does, so a Dockerfile that sets `ENV PATH=/opt/bin` gets exactly that and `/bin/sh` is still found by its slash. Test in Task 4 that `findCommand` with a bare name searches the file's PATH and a slashed argv0 is returned as it is.
3. An image entry holding a literal `$`, such as `PS1=\$ `, must reach the file unchanged, while a YAML `PATH: $HOME/.local/bin:$PATH` expands against the base `HOME` and the image's `PATH`, and a `~` in a value is kept as it is, since only `$NAME` expands. Test in Task 4.
4. A YAML `env` entry with a single quote or a newline in its value must round-trip through `EnvLine` and `ParseEnvFile`, and a value over 2 MiB in all cannot arise, since 64 entries of 4096 bytes are bounded. Test in Task 4.
5. A row created by an older hvmd holds `1.1.1.1` while the new hvmd's flag names corporate resolvers: `Plan` must report `dns` for a YAML without the key and nothing for a YAML naming `1.1.1.1` explicitly. Test in Task 7.
6. A snapshot taken before this phase restores with `data_create_pending` false and empty environment columns, and a start after it sends a `Setup` with no `ImageEnv`, no `Env` and an empty `Workdir`, which the agent answers by removing both files. Test in Task 4 for the agent and Task 6 for the `Setup`.

---

### Task 1: `on_data_create`, `env`, `workdir` and the DNS default in the shared types (`api`, `spec`, examples)

**Files:**
- Modify: `api/api.go` (`Hooks`, `CreateSpec`, `Workspace`)
- Modify: `spec/spec.go` (`Workspace`, constants, `ApplyDefaults`, `Validate`, `validateHooks`), `spec/secrets.go` (nothing but the reuse of `SecretNamePattern`)
- Modify: `examples/ubuntu/hvm.yaml`
- Test: `spec/spec_test.go`, `api/api_test.go` (`IsZero` with `OnDataCreate` alone is false)

**Interfaces:**
- Produces: `api.Hooks.OnDataCreate []string` (`json:"on_data_create,omitempty" yaml:"on_data_create"`), counted by `IsZero`; `api.CreateSpec.Env map[string]string` (`json:"env,omitempty"`) and `Workdir string` (`json:"workdir,omitempty"`); `api.Workspace.DataCreatePending bool` (`json:"data_create_pending"`), `Env map[string]string` (`json:"env,omitempty"`), `Workdir string` (`json:"workdir,omitempty"`), `ImageEnv []string` (`json:"image_env,omitempty"`), `ImageWorkdir string` (`json:"image_workdir,omitempty"`); `spec.Workspace.Env map[string]string` (`yaml:"env"`) and `Workdir string` (`yaml:"workdir"`); `spec.DefaultDNS = []string{"1.1.1.1"}` exported; `spec.MaxEnvEntries = 64`, `spec.MaxEnvValue = 4096`, `spec.MaxWorkdir = 4096`; `spec.EnvReservedNames`; `func CheckWorkdir(p string) error`; `func validateEnv(env map[string]string) []error`; `validateHooks(h api.Hooks, hasData bool) []error`.

- [ ] **Step 1: Write the failing tests**

In `spec/spec_test.go`:

```go
func TestApplyDefaultsLeavesDNSEmpty(t *testing.T) {
	var w Workspace
	w.ApplyDefaults()
	assert.Empty(t, w.Network.DNS)
	assert.NoError(t, w.Validate()) // after setting w.Name = "a": an empty list validates
}

func TestLoadDataHook(t *testing.T) {
	// a YAML with data: {} and hooks.on_data_create: [echo] loads with OnDataCreate == []string{"echo"}
	// the same YAML without data fails with "hooks.on_data_create: needs a data disk"
	// 65 commands fail with "hooks.on_data_create: 65 commands is over the limit of 64"
	// an empty command fails with "hooks.on_data_create[0]: command is empty"
}

func TestLoadEnvAndWorkdir(t *testing.T) {
	// env: {PATH: "$HOME/.local/bin:$PATH", LANG: C} and workdir: ~/app load as given
	// workdir: /srv/app loads; workdir: app fails "workdir: must be an absolute path or start with ~/"
	// workdir: /srv/../app fails the same way (not clean); a 4097-byte workdir fails the same way
}

func TestValidateEnv(t *testing.T) {
	for _, c := range []struct{ env map[string]string; want string }{
		{map[string]string{"1X": "a"}, "env.1X: name must match [A-Za-z_][A-Za-z0-9_]*"},
		{map[string]string{"HOME": "/x"}, "env.HOME: name is reserved"},
		{map[string]string{"SSH_AUTH_SOCK": "/x"}, "env.SSH_AUTH_SOCK: name is reserved"},
		{map[string]string{"X": strings.Repeat("v", 4097)}, "env.X: value is longer than 4096 bytes"},
		{sixtyFive(), "env: 65 entries is over the limit of 64"},
	} { /* Validate on a Workspace with Name "a", defaults applied and c.env; assert.ErrorContains */ }
	// PATH, LANG and TERM are accepted; two errors come out sorted by name
}
```

`TestApplyDefaults` and `TestLoadDefaults` change their DNS expectation to empty. Add a test that `DefaultDNS` equals `[]string{"1.1.1.1"}`.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./spec -run 'TestApplyDefaultsLeavesDNSEmpty|TestLoadDataHook|TestLoadEnvAndWorkdir|TestValidateEnv' -v`
Expected: FAIL, unknown fields and the DNS default still filled.

- [ ] **Step 3: Implement the types and the validation**

`api/api.go`: the fields in the Interfaces block; `Hooks`' doc gains `OnDataCreate once per data disk, at the first start after it is made`; `IsZero` counts it. `spec/spec.go`: the fields, constants and `EnvReservedNames = []string{"HOME", "USER", "HVM_WORKSPACE", "HVM_HOOK", "SSH_AUTH_SOCK", "SSH_AUTH_SOCK_FORWARDED"}`; `ApplyDefaults` drops its DNS branch; `Validate` calls `validateHooks(w.Hooks, w.Data != nil)`, then `validateEnv(w.Env)`, then `CheckWorkdir(w.Workdir)` when `w.Workdir != ""`. `validateHooks` iterates `on_create`, `on_data_create`, `on_start`, `on_secrets` and, when `len(h.OnDataCreate) > 0 && !hasData`, appends `hooks.on_data_create: needs a data disk` before the per-command checks of that list. `validateEnv` checks the count first, then each name in sorted order against `SecretNamePattern` and `EnvReservedNames`, then the value length. `CheckWorkdir`: `strings.ContainsRune(p, 0)`, `len(p) > MaxWorkdir`, not (`filepath.IsAbs(p)` or `strings.HasPrefix(p, "~/")`), or `filepath.Clean(p) != p` all give the one error. `examples/ubuntu/hvm.yaml`: the `dns` list commented out with `# default: the host's, 1.1.1.1 unless hvmd runs with --default-dns`, and a commented `env:` and `workdir:` block after `data`, and `#   on_data_create:` in the hooks block with a `git clone` line.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./spec ./api`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add api spec examples/ubuntu/hvm.yaml
git commit -m "feat(spec,api): hooks.on_data_create, env and workdir keys, the DNS default left to hvmd"
```

---

### Task 2: migration 12 and the five new columns (`store`)

**Files:**
- Modify: `store/schema.go`, `store/store.go`, `store/snapshot.go`
- Test: `store/store_test.go`, `store/snapshot_test.go`

**Interfaces:**
- Produces: `store.Workspace.DataCreatePending bool`, `ImageEnv []string`, `ImageWorkdir string`, `Env map[string]string`, `Workdir string`; the same five on `store.Snapshot`; `SpecUpdate.ImageEnv []string`, `ImageWorkdir string`, `Env map[string]string`, `Workdir string`, `DataCreatePending *bool`; `func (s *Store) SetDataCreatePending(ctx context.Context, id string, pending bool) error`; `CreateSnapshot` writes the five; `Create` writes `DataCreatePending`, `Env`, `Workdir` from the row (image values come from `UpdateSpec` after the build, as the digests do).

- [ ] **Step 1: Write the failing tests**

`TestMigrationAddsDataHookAndEnv` opens a database written by a schema-11 `Open` (build it as `TestMigrationAddsSecretsPendingAndAgentProtocol` builds its schema-10 file), reopens it, asserts `len(migrations)` as the version and that `PRAGMA table_info` of both tables lists the five columns with default `0` or `''`. `TestDataCreatePendingRoundTrip`: `Create` with `DataCreatePending: true` reads back true; `SetDataCreatePending(false)` reads back false; `UpdateSpec` with nil leaves it, with a pointer writes it. `TestEnvRoundTrip`: `Create` with `Env: map[string]string{"PATH": "/x", "A": "it's"}` and `Workdir: "~/app"` reads back equal; `UpdateSpec` with `ImageEnv: []string{"PATH=/usr/bin", "PS1=\\$ "}`, `ImageWorkdir: "/srv"` reads back equal; an empty map and list read back nil. `TestSnapshotRoundTrip` gains the five fields.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./store -run 'TestMigrationAddsDataHookAndEnv|TestDataCreatePendingRoundTrip|TestEnvRoundTrip|TestSnapshotRoundTrip' -v`
Expected: FAIL, unknown fields.

- [ ] **Step 3: Implement**

Append to `migrations`:

```sql
ALTER TABLE workspaces ADD COLUMN data_create_pending INTEGER NOT NULL DEFAULT 0;
ALTER TABLE workspaces ADD COLUMN image_env TEXT NOT NULL DEFAULT '';
ALTER TABLE workspaces ADD COLUMN image_workdir TEXT NOT NULL DEFAULT '';
ALTER TABLE workspaces ADD COLUMN env TEXT NOT NULL DEFAULT '';
ALTER TABLE workspaces ADD COLUMN workdir TEXT NOT NULL DEFAULT '';
ALTER TABLE snapshots ADD COLUMN data_create_pending INTEGER NOT NULL DEFAULT 0;
ALTER TABLE snapshots ADD COLUMN image_env TEXT NOT NULL DEFAULT '';
ALTER TABLE snapshots ADD COLUMN image_workdir TEXT NOT NULL DEFAULT '';
ALTER TABLE snapshots ADD COLUMN env TEXT NOT NULL DEFAULT '';
ALTER TABLE snapshots ADD COLUMN workdir TEXT NOT NULL DEFAULT '';
```

`columns` and `snapshotColumns` gain the five in that order at the end; `scan` and `scanSnapshot` read them, decoding `image_env` and `env` with two helpers beside `hooksJSON` and `parseHooks`: `listJSON([]string) (string, error)` and `parseList(string) ([]string, error)` for the list, `mapJSON(map[string]string)` and `parseMap(string)` for the map, "" for empty and nil back from "". `Create` inserts the row's `DataCreatePending`, `Env` and `Workdir`; `UpdateSpec` writes `image_env`, `image_workdir`, `env`, `workdir` and `data_create_pending = COALESCE(?, data_create_pending)`; `SetDataCreatePending` mirrors `SetCreatePending`; `CreateSnapshot` writes the five.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./store`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add store
git commit -m "feat(store): migration 12, data_create_pending, image_env, image_workdir, env and workdir on both tables"
```

---

### Task 3: the image's `Env` and `WorkingDir` from one inspect, and the profile snippet (`image`)

**Files:**
- Modify: `image/builder.go`, `image/provision.go`
- Create: `image/assets/hvm-env.sh`
- Test: `image/builder_test.go`, `image/provision_test.go`

**Interfaces:**
- Produces: `type BuildInfo struct { DefaultUser, Family, WorkDir string; Env []string }`; `func (b DockerBuildx) Build(ctx context.Context, req BuildRequest) (BuildInfo, error)`; `MaxImageEnv = 64 << 10`; the inspect call `docker image inspect --format {{json .Config}} <tag>:user`; `hvm-env.sh` copied to `/etc/profile.d/hvm-env.sh` by the provisioning Dockerfile.

- [ ] **Step 1: Write the failing tests**

Every existing `Build` test switches its inspect fake to a JSON `Config`, such as `{"User":"","Env":["PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"],"WorkingDir":""}`, and its call assertion to `docker image inspect --format {{json .Config}} t:user`. New:

```go
func TestBuildReadsEnvAndWorkDir(t *testing.T) {
	// inspect answers {"User":"dev","Env":["PATH=/opt/bin:/usr/bin","PS1=\\$ "],"WorkingDir":"/srv/app"}
	// info.Env == []string{"PATH=/opt/bin:/usr/bin", "PS1=\\$ "}, info.WorkDir == "/srv/app", info.DefaultUser == "dev"
}

func TestBuildEmptyEnv(t *testing.T) { /* "Env":null and "WorkingDir":"" give nil and "" */ }

func TestBuildRefusesHugeEnv(t *testing.T) {
	// one entry of 64 KiB fails "image env is over 64 KiB" before the os-release read, and nothing is written under WorkDir/provision
}

func TestBuildInspectFailure(t *testing.T) {
	// a failing inspect gives "read image config: <error>"; an inspect answering "1001\n" gives "read image config: " with the JSON error
}
```

`TestBuildWritesProvisionContext` expects `hvm-env.sh` beside `hvm-secrets.sh` with mode 0644, and the provisioning Dockerfile test in `provision_test.go` expects the line `COPY hvm-env.sh /etc/profile.d/hvm-env.sh` before the `hvm-secrets.sh` one.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./image -run 'TestBuild|TestProvision' -v`
Expected: FAIL on the return type and the inspect format.

- [ ] **Step 3: Implement**

`Build` decodes the inspect output into `struct { User string; Env []string; WorkingDir string }`, `read image config: <error>` on a failed command or decode; the user goes through `parseDefaultUser` as today; the sum of `len(e)+1` over `Env` above `MaxImageEnv` fails with `image env is over 64 KiB`, before the os-release read. Write the asset:

```sh
# hvm: the image's ENV and the workspace's env, written by hvm-agent at every start
if [ -r /etc/hvm/env ]; then
  . /etc/hvm/env
fi
```

Embed it as `envProfile`, add the `COPY` line to `provisionTemplate` before `hvm-secrets.sh`, and list it in `writeProvisionContext` with mode 0644. Update `Build`'s doc comment.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./image`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add image
git commit -m "feat(image): Build returns the image's Env and WorkingDir from one inspect; hvm-env.sh in profile.d"
```

---

### Task 4: protocol 10, the environment writer and the exec environment (`agent/wire`, `agent`, `cmd/hvm-agent`)

**Files:**
- Modify: `agent/wire/wire.go` (`Protocol`, `Setup`, `ExecRequest` doc)
- Create: `agent/environment.go`
- Modify: `agent/agent.go` (`Serve`, the hook names), `agent/exec.go`, `agent/export_test.go`, `cmd/hvm-agent/main.go`
- Test: `agent/wire/wire_test.go`, `agent/environment_test.go` (new), `agent/exec_test.go`, `agent/agent_test.go`, `cmd/hvm-agent/main_test.go`

**Interfaces:**
- Consumes: `storage.WriteFile`, `EnvLine`, `ParseEnvFile`, `lookupUser` from this package.
- Produces: `wire.Protocol = 10`; `wire.Setup.ImageEnv []string` (`json:"image_env,omitempty"`), `Env []string` (`json:"env,omitempty"`), `Workdir string` (`json:"workdir,omitempty"`); `type Environment interface { Write(user string, imageEnv, env []string, workdir string) error }`; `type OSEnvironment struct { root string; lookup func(name string) (*user.User, error) }` with its zero value real; `func MergeEnv(base, imageEnv, env []string) []string`; `const defaultEnvDir = "/etc/hvm"`; `ExecRunner.EnvDir string`; `func Serve(ctx, conn, r Runner, mnt Mounter, sw SecretWriter, fz Freezer, idf Identifier, env Environment, version string) error`; `agent.NewOSEnvironment(root string, lookup func(string) (*user.User, error)) *OSEnvironment` in `export_test.go`.

- [ ] **Step 1: Write the failing tests**

`wire_test.go`: `Protocol == 10` and a `Setup` with the three fields round-trips through a frame. `agent/environment_test.go`:

```go
func TestMergeEnv(t *testing.T) {
	base := []string{"PATH=/usr/bin", "HOME=/home/dev", "USER=dev"}
	image := []string{"PATH=/opt/bin:/usr/bin", "PS1=\\$ "}
	env := []string{"LANG=C.UTF-8", "PATH=$HOME/.local/bin:${PATH}", "X=$NOPE"}
	assert.Equal(t, []string{"PATH=/home/dev/.local/bin:/opt/bin:/usr/bin", "PS1=\\$ ", "LANG=C.UTF-8", "X="}, MergeEnv(base, image, env))
	assert.Nil(t, MergeEnv(base, nil, nil))
}

func TestOSEnvironmentWritesFiles(t *testing.T) {
	// Write(self, []string{"PATH=/opt/bin"}, []string{"A=it's", "B=two\nlines"}, "~/app") under a temp root makes
	// etc/hvm/env == EnvLine("PATH", "/opt/bin")+EnvLine("A", "it's")+EnvLine("B", "two\nlines") mode 0644 and etc/hvm/workdir == "~/app\n" mode 0644
	// ParseEnvFile of the file returns the three entries (Review Focus 4)
	// a second Write with nil, nil, "" removes both files and leaves etc/hvm
}

func TestOSEnvironmentWriteError(t *testing.T) {
	// etc/hvm present as a regular file: "env file: <error>"; etc/hvm/workdir as a directory: "workdir file: <error>"
}

func TestOSEnvironmentUnknownUser(t *testing.T) { /* lookup failing gives its error, nothing written */ }
```

`exec_test.go` (the `ExecRunner` tests run as `self(t)`):

```go
func TestExecRunnerUsesEnvDir(t *testing.T) {
	// EnvDir holds env with PATH=<tempdir>/bin and FOO=bar, bin holding an executable "hello" script; a request with Argv {"hello"} runs it and $FOO is bar
	// the request with Argv {"/bin/sh", "-c", "pwd"} and EnvDir's workdir naming an existing temp directory prints it
	// workdir naming a missing directory prints $HOME and the log holds one warning line "workdir" with the path
	// Dir set in the request wins over the file; Dir naming a missing directory is still "dir X: ..." as today
	// an env file entry FOO beside an exported secret FOO: the secret's value wins; HVM_HOOK after both
	// a missing EnvDir is as today
}
```

`agent_test.go`: `TestServeSetupWritesEnvironment` sends a `Setup` with the three fields to a `fakeEnvironment` recording its arguments and asserts them and `Done`; `TestServeSetupWithoutEnvironment` sends a zero-environment `Setup` with `nil` for `env` and gets `Done`; a non-zero one with `nil` gets `Error` `no environment`; the three `serve*` helpers pass `nil`, and a new `serveEnvironment` passes one. `TestServeExecRefusesUnknownHook` adds `on_data_create` to the accepted names. `cmd/hvm-agent/main_test.go`: `serve` takes the environment.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./agent/... ./cmd/hvm-agent -run 'TestMergeEnv|TestOSEnvironment|TestExecRunnerUsesEnvDir|TestServeSetup|TestServeExecRefusesUnknownHook|TestProtocol' -v`
Expected: FAIL, undefined names.

- [ ] **Step 3: Implement**

`environment.go`: `MergeEnv` as the Interfaces block says, with a `setEnv(list []string, entry string) []string` that replaces by name or appends and `os.Expand` over a lookup that searches base, then the image's entries, then the YAML entries already merged, "" when absent. `OSEnvironment.Write` resolves `user` with `lookup`, `lookupUser` when nil, builds the base `PATH=commandPath`, `HOME=<home>`, `USER=<name>`, `LANG=C.UTF-8`, merges, opens `os.OpenRoot(root)`, "/" when "", and writes `etc/hvm/env` as the concatenated `EnvLine`s with mode 0o644 through `storage.WriteFile`, or removes it when the list is empty, then `etc/hvm/workdir` as `workdir+"\n"` or removes it; errors `env file: <error>` and `workdir file: <error>`; it holds `setupMu` as `Apply` does. `exec.go`: `readEnvDir(dir string) (env []string, workdir string)` reads `env` through `ParseEnvFile`, warning on bad lines as `readEnvFile` does, and `workdir` trimmed of one trailing newline, a missing file meaning none; `Start` builds `cmd.Env` with `setEnv` in the Global Constraints' order, resolves `~/` in the file's workdir against `u.HomeDir`, and takes `workDir(req.Dir, configured, u.HomeDir)` where a missing configured directory falls back to the home with `slog.Warn("workdir", "path", p, "err", err)`; `findCommand(argv0, path string)` searches the final `PATH`. `agent.go`: `on_data_create` in the hook switch; `Serve` writes the environment after the identity and before the mounts, `no environment` when `env` is nil and any field is set. `cmd/hvm-agent/main.go` passes `&agent.OSEnvironment{}`. `wire.go` docs: `Setup` names the three fields and the protocol comment the bump.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./agent/... ./cmd/hvm-agent`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add agent cmd/hvm-agent
git commit -m "feat(agent): protocol 10, /etc/hvm/env and /etc/hvm/workdir written at Setup and read at every exec, on_data_create accepted"
```

---

### Task 5: the data-disk hook in hvmd (`manager`)

**Files:**
- Modify: `manager/hooks.go`, `manager/create.go`, `manager/rebuild.go`, `manager/plan.go`, `manager/snapshot.go`, `manager/clone.go`, `manager/restore.go`, `manager/manager.go` (`toAPI`)
- Test: `manager/hooks_test.go`, `manager/create_test.go`, `manager/rebuild_test.go`, `manager/plan_test.go`, `manager/snapshot_test.go`, `manager/clone_test.go`, `manager/restore_test.go`

**Interfaces:**
- Consumes: Task 1's `OnDataCreate`, Task 2's columns and `SetDataCreatePending`.
- Produces: `hookOnDataCreate = "on_data_create"`; `runHooks` order `on_create`, `on_data_create`, `on_start`; `hooksEqual` compares `OnDataCreate`; `specUpdateOf` is unchanged by this task, the flag being set explicitly where it changes; `toAPI` reports `DataCreatePending`.

- [ ] **Step 1: Write the failing tests**

```go
func TestCreateWithDataSetsDataCreatePending(t *testing.T)   // createWithData: row true; create without data: false
func TestRebuildGainingDataSetsDataCreatePending(t *testing.T) // create without data, rebuild with data: true
func TestRebuildReseedSetsDataCreatePending(t *testing.T)    // after a clear, remove data.ext4, rebuild: true
func TestRebuildKeepingDataLeavesTheFlag(t *testing.T)       // set false by hand then rebuild with the disk kept: still false; set true: still true
func TestRebuildFailureLeavesDataCreatePending(t *testing.T) // Review Focus 1: a failing user build after a gain leaves false
func TestStartRunsDataHookOnceInOrder(t *testing.T)
	// hookAgent scripts for "c", "d", "s"; hooks on_create [c], on_data_create [d], on_start [s] on a data workspace:
	// first start execs c, d, s with HVM_HOOK on_create, on_data_create, on_start and the log holds "hvm: on_data_create 1/1: d";
	// stop and start: c, d absent, s present; the row's both flags false
func TestStartDataHookFailureKeepsPending(t *testing.T)
	// d exits 1: error "on_data_create 1/1 failed: exit status 1; workspace is running", data_create_pending true, create_pending false; a start after stop runs d again and not c
func TestStartResumeRunsPendingDataHook(t *testing.T)        // a suspended workspace with the flag set runs d on resume and no on_start
func TestStartEmptiedDataHookClears(t *testing.T)            // flag set, hooks without the list: the start runs nothing for it and clears the flag
```

`TestPlan` cases: a running workspace with `DataCreatePending` plans `stop: on_data_create pending` then `start`; with both flags `stop: on_create pending`; a suspended one with the data flag plans `stop: workspace is suspended` and `start`. `TestTakeSnapshotRecordsHooksAndCreatePending`, `TestCloneTakesHooksAndCreatePending` and `TestRestoreTakesHooksAndCreatePending` gain the data flag, and `TestRestoreCopyFailureWritesSpecBack` asserts the flag written back. `hooksEqual` test: lists differing in `OnDataCreate` are not equal.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./manager -run 'DataCreatePending|DataHook|TestPlan$|TestTakeSnapshotRecordsHooks|TestCloneTakesHooks|TestRestoreTakesHooks' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

`create.go`: `row.DataCreatePending = sp.Data != nil`. `rebuild.go`: after the missing-disk check, `if seed { p := true; u.DataCreatePending = &p }`; `planUpdate` leaves `DataCreatePending` nil. `hooks.go`: the constant, `runHooks` running the data hook after `on_create` and clearing with `SetDataCreatePending`, `hooksEqual` with the fourth list, `runHook`'s doc naming the four hooks. `plan.go`: the `switch` gains `case w.DataCreatePending:` after the `CreatePending` case with reason `on_data_create pending`, and the suspended condition reads `w.State == store.StateSuspended && (w.CreatePending || w.DataCreatePending)`. `snapshot.go` `reserveLabel`, `clone.go`, `restore.go` copy the flag as they copy `CreatePending`, restore's write-back included. `toAPI` sets `DataCreatePending`. Doc comments of `Create`, `Rebuild`, `Plan`, `Start` and `runHooks` name the hook.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./manager`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add manager
git commit -m "feat(manager): on_data_create runs once per data disk, data_create_pending set where a disk is seeded and carried by snapshots"
```

---

### Task 6: the image environment and the YAML keys in hvmd (`manager`)

**Files:**
- Modify: `manager/create.go` (`specFromCreate`, `buildResult`, `build`, `Create`), `manager/rebuild.go` (`planUpdate`, `Rebuild`, `applyUpdate`, `specUpdateOf`), `manager/resize.go`, `manager/plan.go` (`resizeChanges`), `manager/secrets.go` (`setupFromRows`), `manager/snapshot.go`, `manager/clone.go`, `manager/restore.go`, `manager/manager.go` (`toAPI`)
- Test: `manager/create_test.go`, `manager/rebuild_test.go`, `manager/resize_test.go`, `manager/plan_test.go`, `manager/secrets_test.go`, `manager/start_test.go`, `manager/snapshot_test.go`, `manager/restore_test.go`

**Interfaces:**
- Consumes: Task 3's `BuildInfo`, Task 4's `Setup` fields, Task 2's columns.
- Produces: `buildResult.ImageEnv []string`, `ImageWorkdir string`; `specFromCreate` copies `cs.Env` and `cs.Workdir` into `sp`; `func envEntries(env map[string]string) []string` sorted `NAME=value`; `setupFromRows` fills `ImageEnv`, `Env` and `Workdir`; `resizeChanges` appends `env` and `workdir` after `hooks`.

- [ ] **Step 1: Write the failing tests**

The fixture's inspect fake, where a test sets one, answers JSON as Task 3's do; `newFixture` sets `f.r.output("docker image inspect", `{"User":"","Env":null,"WorkingDir":""}`)`.

```go
func TestCreateStoresImageEnvAndWorkdir(t *testing.T)  // inspect answers Env ["PATH=/opt/bin","PS1=\\$ "], WorkingDir "/srv": the row and the API carry them
func TestCreateStoresEnvAndWorkdir(t *testing.T)       // CreateSpec with Env {"PATH":"$HOME/.local/bin:$PATH"} and Workdir "~/app": row and API carry them; an invalid name is ErrInvalid with "env.1X: name must match"
func TestRebuildReplacesImageEnv(t *testing.T)         // a second inspect answer replaces the row's image values; a failed build keeps the old ones
func TestResizeAppliesEnvAndWorkdir(t *testing.T)      // Resize with a new Env or Workdir writes them and is not a no-op; equal values are a no-op
func TestSetupCarriesEnvironment(t *testing.T)
	// setupFromRows of a row with ImageEnv, Env {"B":"2","A":"1"}, ImageWorkdir "/srv", Workdir "": Setup.ImageEnv as stored, Env ["A=1","B=2"], Workdir "/srv"; Workdir "~/app" on the row wins; Review Focus 6: an empty row gives nil, nil, ""
func TestStartSendsEnvironment(t *testing.T)           // the guesttest Setups() of a start carry the three fields
```

`TestPlan` cases: a changed `Env` plans `resize: env`; a changed `Workdir` plans `resize: workdir`; both with hooks plan `resize: hooks, env, workdir`. `TestRestoreReplacesDisksAndSpec` and the snapshot and clone tests assert the four environment fields follow the snapshot.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./manager -run 'ImageEnv|EnvAndWorkdir|TestSetupCarriesEnvironment|TestStartSendsEnvironment|TestPlan$' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

`build` takes `info.Env` and `info.WorkDir` into `res`; `Create` writes `w.ImageEnv, w.ImageWorkdir = res.ImageEnv, res.ImageWorkdir` beside the digests and the row's `Env` and `Workdir` from `sp`; `planUpdate` sets `u.Env, u.Workdir = sp.Env, sp.Workdir` and keeps `w.ImageEnv`, `w.ImageWorkdir`; `Rebuild` sets `u.ImageEnv, u.ImageWorkdir` from `res` after the build; `applyUpdate` and `specUpdateOf` carry the four; `Resize`'s no-op condition adds `maps.Equal(u.Env, w.Env) && u.Workdir == w.Workdir`; `resizeChanges` appends `env` when `!maps.Equal` and `workdir` when they differ; `setupFromRows` fills the three with `envEntries` and the workdir precedence; `reserveLabel`, `Clone` and `Restore` copy the four, restore taking the snapshot's for all four; `toAPI` reports them. The fixture's `createWithEnv` helper may be added.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./manager`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add manager
git commit -m "feat(manager): the image's ENV and WORKDIR stored at build, env and workdir as no-build settings, all sent in Setup"
```

---

### Task 7: the DNS default from hvmd (`manager`, `cmd/hvmd`)

**Files:**
- Modify: `manager/manager.go` (`Config`, `New`), `manager/create.go` (`specFromCreate` and its callers in `create.go`, `rebuild.go`, `resize.go`, `plan.go`), `cmd/hvmd/main.go`
- Test: `manager/create_test.go`, `manager/plan_test.go`, `cmd/hvmd/main_test.go`

**Interfaces:**
- Consumes: `spec.DefaultDNS`.
- Produces: `manager.Config.DefaultDNS []string`, defaulted by `New` to `spec.DefaultDNS`; `specFromCreate(cs api.CreateSpec, defaultDNS []string) (spec.Workspace, error)`; hvmd's `--default-dns` flag, `config.defaultDNS []string`, parsed by `parseDNS(s string) ([]string, error)`.

- [ ] **Step 1: Write the failing tests**

```go
func TestCreateFillsDefaultDNS(t *testing.T)           // a fixture with DefaultDNS {"10.0.0.2","10.0.0.3"}: Create without DNS stores both; Create with DNS {"1.1.1.1"} stores that; a fixture without DefaultDNS stores 1.1.1.1
func TestRebuildAndResizeFillDefaultDNS(t *testing.T)  // a row at 1.1.1.1, a fixture at 10.0.0.2: Resize with an empty list writes 10.0.0.2
```

`TestPlan` cases with the fixture at `10.0.0.2` (Review Focus 5): a row at `1.1.1.1` and a spec without DNS plans `resize: dns`; a spec naming `1.1.1.1` plans nothing. `cmd/hvmd/main_test.go`: `TestParseFlagsDefaults` expects `defaultDNS == []string{"1.1.1.1"}`; `TestParseFlagsDefaultDNS` accepts `--default-dns 10.0.0.2,10.0.0.3` and refuses `x`, `10.0.0.2,` and `""` with `--default-dns: must be a comma-separated list of IP addresses, got "..."`; `serve` passes it through to `manager.Config` (assert through `parseFlags` only, as the other flags are).

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./manager ./cmd/hvmd -run 'DefaultDNS|TestPlan$|TestParseFlags' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

`specFromCreate` takes the default and, after `ApplyDefaults`, sets `sp.Network.DNS = slices.Clone(defaultDNS)` when empty; its four callers pass `m.cfg.DefaultDNS`. `New` fills `cfg.DefaultDNS` from `spec.DefaultDNS` when empty. hvmd: `fs.StringVar(&dns, "default-dns", strings.Join(spec.DefaultDNS, ","), "resolvers of a workspace whose hvm.yaml names none, comma-separated")`, `parseDNS` splitting on `,` and checking each with `netip.ParseAddr`, the error in the `switch` with the others, `c.defaultDNS` passed as `DefaultDNS`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./manager ./cmd/hvmd`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add manager cmd/hvmd
git commit -m "feat(hvmd): --default-dns fills the resolvers of a workspace whose hvm.yaml names none"
```

---

### Task 8: the CLI sends `env` and `workdir`, and `hvm exec` names the configured workdir (`cmd/hvm`)

**Files:**
- Modify: `cmd/hvm/commands.go` (`createSpec`, `exec`), `cmd/hvm/main.go` (the usage text for `exec`)
- Test: `cmd/hvm/main_test.go`, `cmd/hvm/apply_test.go`

**Interfaces:**
- Consumes: Task 1's `spec.Workspace.Env`, `Workdir` and `api.CreateSpec` fields.
- Produces: `createSpec` copies `Env` and `Workdir`; `--workdir`'s help `run in this directory (default the configured workdir, else the user's home)`.

- [ ] **Step 1: Write the failing tests**

`TestCreateSpecCarriesEnvAndWorkdir`: a YAML with `env` and `workdir` produces a `CreateSpec` with them, and one without gives nil and "". `TestApplyDryRunPrintsPlan`'s stub answers `stop: on_data_create pending`, `resize: env, workdir` and `start`, and the printed plan shows the lines as `  stop: on_data_create pending`, `  resize: env, workdir`, `  start`. The `exec` usage test, if one asserts the flag text, expects the new help.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./cmd/hvm -run 'TestCreateSpecCarriesEnvAndWorkdir|TestApplyDryRunPrintsPlan' -v`
Expected: FAIL.

- [ ] **Step 3: Implement**

`createSpec` sets `Env: ws.Env, Workdir: ws.Workdir`; the `exec` flag and the usage text change.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -race ./cmd/hvm`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add cmd/hvm
git commit -m "feat(cli): env and workdir reach hvmd; hvm exec --workdir names the configured default"
```

---

### Task 9: documentation, skill, spec amendments, roadmap and smoke checks 89 to 96

**Files:**
- Modify: `README.md`, `CLAUDE.md`, `docs/INSTALL.md`, `docs/SMOKE-CHECKS.md`, `docs/ROADMAP.md`, `skills/hvm/SKILL.md`, `skills/hvm/reference.md`, `docs/superpowers/specs/2026-10-21-phase7a-hooks-and-runtime-extras-design.md`, `docs/superpowers/specs/2026-10-22-phase7b-apply-design.md`, `docs/superpowers/specs/2026-10-16-phase6a-provisioning-families-design.md`, `docs/superpowers/specs/2026-11-03-phase7g-data-hook-env-dns-design.md`
- Test: `go test ./scripts` still passes; `grep -rn "—" README.md docs CLAUDE.md skills` prints nothing.

- [ ] **Step 1: README**

Workspace files: `env`, `workdir` and `hooks.on_data_create` in the key list with their limits and reserved names. Data disk: the hook runs once per data disk at the first start after hvmd makes it, never for a disk that already exists, and `hvm rebuild --drop-data` then the key put back is how to run it again. Hooks: the example gains `on_data_create:` with the clone and `poetry install` lines and `on_create` keeps root-disk setup; the order `on_create`, `on_data_create`, `on_start`; the pending rule, the transcript `hvm: on_data_create 1/2: ...`, and the failure wording. Start, exec and ssh: the environment order, the working directory rule with `--workdir` first, that a configured directory which does not exist yet falls back to the home with a warning in hvmd's journal, the `~/.local/bin` pattern with `env: {PATH: $HOME/.local/bin:$PATH}`, a `~` in a value being kept as it is, that a login shell gets the same variables and its `PATH` becomes the image's, and that `hvm ssh` lands in the home directory. Apply: `env` and `workdir` in the no-build list, `on_data_create pending` in the reason list. Secrets: a one-line `known_hosts` example, `- name: known_hosts` with `file: ~/.ssh/known_hosts` and `path: ~/.ssh/known_hosts`, as a copy of the laptop's verified lines. Requirements or Install: `--default-dns` names the resolvers of a YAML without `dns`, `1.1.1.1` by default. Known limitations: `hvm ssh` and the working directory; a literal `$` cannot be written in a YAML `env` value, use the Dockerfile; `ENV` and `WORKDIR` changes need a rebuild, which `hvm apply` plans from the Dockerfile. The security paragraph: `env` is not for secrets, it is world-readable in the guest and printed by `hvm inspect`.

- [ ] **Step 2: CLAUDE.md, INSTALL, skill**

CLAUDE.md: the create paragraph says `image.Build` also reads the image's `Env` and `WorkingDir`, stored as `image_env` and `image_workdir`; the guest-sessions paragraph says protocol 10 and that `Setup` also writes `/etc/hvm/env` and `/etc/hvm/workdir`, which every exec reads, the YAML's `env` expanded at Setup; the start paragraph names `on_data_create` after `on_create`; the architecture's request path mentions `--default-dns`. INSTALL: the flag row in the table. `SKILL.md`: the workflow's hook paragraph names `on_data_create pending`; the schema section lists `env`, `workdir` and `on_data_create`; the rule that a secret never goes in `env`. `reference.md`: error rows for the five `spec` errors and `on_data_create 1/1 failed: ...`, and behaviour rows for the environment order, the workdir fallback and the DNS default.

- [ ] **Step 3: Spec amendments and the roadmap**

7a spec: `Amended in 7g:` on the hook order, `on_create`, `on_data_create`, `on_start`, and on the hook list gaining `on_data_create`. 7b spec: `Amended in 7g:` on `env` and `workdir` as no-build settings in the plan and on the DNS default filled by hvmd, the CLI sending the list as written. 6a spec: `Amended in 7g:` on the two files the agent writes beside the identity files. 7g spec: `Amended in 7g:` that the agent's hook-name check gains `on_data_create`, so the agent does change for the hook. Roadmap: the 7g row before 7f in the table, `Done <date>` left for Task 10 to fill as `Done 2026-11-0x`, and a `### 7g` section before `### 7f` with the scope, the asks answered without a feature, the amendments and a `Deferred to later` list: `WORKDIR` for `hvm ssh`, `env` per hook, a per-user secrets file, `dns: host`.

- [ ] **Step 4: Smoke checks 89 to 96**

Append to `docs/SMOKE-CHECKS.md`, each starting from the state the previous one leaves: `demo` running from `/tmp/hvm-build` as check 88 left it, its default user root, its YAML declaring one runtime secret, so every plan without a rebuild also lists `secrets: 1 declared` and every `hvm apply` below runs with `GITHUB_TOKEN=hvm-token-7d-rotated` in front of it, written once in check 89 and implied after. After `sudo scripts/install.sh`:

89. `hvm inspect demo` shows `"agent_protocol": 9`;
    `GITHUB_TOKEN=hvm-token-7d-rotated hvm apply --dry-run -f hvm.yaml` plans
    `stop: workspace is running`, `rebuild: agent outdated` and `start`;
    the same `hvm apply -f hvm.yaml` runs them and `hvm inspect demo` shows
    `"agent_protocol": 10`.
90. `printf '  on_data_create:\n    - date > ~/made\n' >> hvm.yaml` joins the
    `hooks:` block check 85 left at the end of the file, then
    `printf 'data:\n  mount: /home\n' >> hvm.yaml`; `hvm apply -f hvm.yaml`
    plans `stop: workspace is running`, `rebuild: hvm.yaml adds a data disk`
    and `start`, prints `hvm: on_data_create 1/1: date > ~/made` after
    `apply: start`, and `hvm exec demo -- cat ~/made` prints a date;
    `hvm inspect demo` shows `"data_create_pending": false`.
91. `sed -i 's|date > ~/made|false|' hvm.yaml`, then `hvm apply -f hvm.yaml`
    plans `stop: workspace is running`, `resize: hooks`, `secrets: 1 declared`
    and `start`, prints no `on_data_create` marker, since the disk exists,
    and `hvm exec demo -- cat ~/made` still prints the date.
92. `cp hvm.yaml nodata.yaml && sed -i '/^data:$/,/^  mount: \/home$/d; /^  on_data_create:$/,/^    - false$/d' nodata.yaml`,
    `hvm stop demo`, `hvm rebuild --drop-data -f nodata.yaml`, then
    `hvm apply -f hvm.yaml` plans `rebuild: hvm.yaml adds a data disk` and
    `start` and fails at the start with
    `hvm: on_data_create 1/1 failed: exit status 1; workspace is running`,
    exit 1; `hvm inspect demo` shows `"data_create_pending": true`;
    `hvm apply --dry-run -f hvm.yaml` plans `stop: on_data_create pending`,
    `secrets: 1 declared` and `start`;
    `sed -i 's|    - false|    - date > ~/made|' hvm.yaml` and
    `hvm apply -f hvm.yaml` plans `stop: on_data_create pending`,
    `resize: hooks`, `secrets: 1 declared` and `start`, prints the marker
    line, `hvm exec demo -- cat ~/made` prints a date newer than check 90's
    and `hvm inspect demo` shows `"data_create_pending": false`.
93. `printf 'RUN mkdir -p /opt/tools /srv/app && printf "#!/bin/sh\\necho tool ok\\n" > /opt/tools/tool && chmod 0755 /opt/tools/tool\nENV PATH=/opt/tools:$PATH TOOLS=/opt/tools\nWORKDIR /srv/app\n' >> Dockerfile.hvm`,
    then `hvm apply -f hvm.yaml` plans `stop: workspace is running`,
    `rebuild: build context changed` and `start`; `hvm exec demo -- tool`
    prints `tool ok`, `hvm exec demo -- pwd` prints `/srv/app`,
    `hvm exec demo -- sh -c 'echo $TOOLS'` prints `/opt/tools`,
    `hvm ssh demo -- pwd` prints `/root` and
    `hvm ssh demo -- 'echo $TOOLS'` prints `/opt/tools`; `hvm inspect demo`
    shows `"image_workdir": "/srv/app"` and `"TOOLS=/opt/tools"` under
    `image_env`.
94. `printf 'env:\n  PATH: $HOME/.local/bin:$PATH\n  GREETING: hi $USER\nworkdir: ~/\n' >> hvm.yaml`,
    then `hvm apply -f hvm.yaml` plans `stop: workspace is running`,
    `resize: env, workdir`, `secrets: 1 declared` and `start`;
    `hvm exec demo -- sh -c 'echo $GREETING'` prints `hi root`,
    `hvm exec demo -- sh -c 'echo $PATH'` starts with
    `/root/.local/bin:/opt/tools:`, `hvm exec demo -- pwd` prints `/root`,
    `hvm exec demo -- tool` still prints `tool ok`,
    `hvm exec demo -- cat /etc/hvm/env` shows `export GREETING='hi root'`
    and `hvm exec demo -- cat /etc/hvm/workdir` prints `~/`;
    `hvm inspect demo` shows `"workdir": "~/"`.
95. `sed -i 's|^workdir: ~/$|workdir: /nowhere|' hvm.yaml`, then
    `hvm apply -f hvm.yaml` plans `stop: workspace is running`,
    `resize: workdir`, `secrets: 1 declared` and `start`;
    `hvm exec demo -- pwd` prints `/root` and
    `hvm exec demo -- journalctl -u hvm-agent --since '-2 min' | grep workdir`
    shows one line naming `/nowhere`;
    `printf 'env:\n  HOME: /x\n' > bad.yaml` and
    `hvm apply --dry-run -f bad.yaml` exits 1 with `env.HOME: name is reserved`.
96. `sed -i '/^network:$/,/^    # - 9.9.9.9$/d' hvm.yaml`, then
    `hvm apply --dry-run -f hvm.yaml` plans `secrets: 1 declared` alone,
    since hvmd's default is the `1.1.1.1` the row holds;
    `sudo mkdir -p /etc/systemd/system/hvmd.service.d && printf '[Service]\nExecStart=\nExecStart=/opt/hvm/bin/hvmd --default-dns 9.9.9.9,1.1.1.1\n' | sudo tee /etc/systemd/system/hvmd.service.d/dns.conf && sudo systemctl daemon-reload && sudo systemctl restart hvmd`,
    then `hvm apply -f hvm.yaml` plans `stop: workspace is running`,
    `resize: dns`, `secrets: 1 declared` and `start` and runs them, and
    `hvm exec demo -- cat /etc/resolv.conf` prints `nameserver 9.9.9.9`
    then `nameserver 1.1.1.1`; `printf 'network:\n  dns: [1.1.1.1]\n' >> hvm.yaml`
    and `hvm apply -f hvm.yaml` plans `resize: dns` again with its stop,
    secrets and start, after which `cat /etc/resolv.conf` in the guest
    prints `nameserver 1.1.1.1` alone;
    `sudo rm /etc/systemd/system/hvmd.service.d/dns.conf && sudo systemctl daemon-reload && sudo systemctl restart hvmd`,
    and `hvm apply --dry-run -f hvm.yaml` plans `secrets: 1 declared` alone.

- [ ] **Step 5: Verify and commit**

Run: `go test ./scripts && grep -rn "—" README.md docs CLAUDE.md skills examples; test $? -eq 1`
Expected: PASS and no em-dash.

```bash
git add README.md CLAUDE.md docs skills
git commit -m "docs: on_data_create, env and workdir, the image's ENV and WORKDIR, --default-dns, protocol 10; smoke checks 89 to 96; roadmap 7g"
```

---

### Task 10: whole-branch verification and the host checks

**Files:**
- Modify: `docs/ROADMAP.md` (the 7g row's date), `docs/SMOKE-CHECKS.md` only if a check's expected text proves wrong on the host, recorded as a correction in place.

- [ ] **Step 1: The CI gate**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./...`
Expected: all PASS, `TestRelease` included.

- [ ] **Step 2: Install and run the host checks**

Run: `sudo scripts/install.sh`, then smoke checks 89 to 96 in order from `/tmp/hvm-build`, then 51, 60, 75 and 84 again as regressions of the hooks, apply, ssh agent and timeout paths. Record each check's outcome; a check whose expected text differs from the host is fixed in the docs when the code is right and in the code when the docs are right, each as its own commit.

- [ ] **Step 3: Fill the roadmap date and commit**

```bash
git add docs/ROADMAP.md
git commit -m "docs: roadmap 7g done"
```

- [ ] **Step 4: Report**

State which checks passed, which needed a fix and what the host runs now, for the fast-forward merge Dmitry decides on.
