# Phase 8b: a name given on the command line Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `hvm create`, `hvm apply`, `hvm rebuild`, `hvm resize` and `hvm secrets` take `--name NAME`, which replaces the name the `hvm.yaml` gives, so one manifest makes and maintains several workspaces.

**Architecture:** Three tasks. The first is the whole behaviour: `spec.LoadAs` loads a YAML under a given name, and `cmd/hvm` declares `--name` where `-f` is parsed, checks it against `spec.NamePattern` before reading anything and loads through `LoadAs`. The second is the docs with smoke check 111. The third runs check 111 on the host. hvmd, the agent, `wire.Protocol`, `api` and the store do not change.

**Tech Stack:** Go 1.24, no new dependency; testify; the stub servers of `cmd/hvm`'s tests.

**Spec:** `docs/superpowers/specs/2026-11-17-phase8b-name-override-design.md`. Details decided here and not in the spec:

- The flag is checked right after the command line parses, before `-f` is resolved, so a bad `--name` wins over a missing `hvm.yaml`.
- `hvm secrets` checks the flag in `checkCmd`'s parse, which every `hvm secrets` passes through before an endpoint is resolved, so a bad `--name` exits 2 even with a bad context.

## Global Constraints

- Exact texts: the flag `--name`; its error `--name: must match ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$, got "NAME"`, printed as `hvm: --name: ...` with exit 2, built from `spec.NamePattern` and `%q` and never from a copied pattern; the usage fragment `[--name NAME]`; the function `spec.LoadAs`.
- The flag counts as given whenever it appears on the command line: `--name ""` and `--name=` are refused, never treated as absent. Use `flag.FlagSet.Visit`, not a comparison with the default.
- With the flag given the YAML's own `name` is not looked at and may be missing; without it nothing changes.
- The five commands are `create`, `apply`, `rebuild`, `resize` and `secrets`, `secrets --check` included. No other command gains the flag, and there is no environment variable.
- hvmd, the agent, `wire.Protocol`, `api` and the store do not change.
- Messages lower-case, no parentheses, no em-dashes anywhere in code, docs or comments; doc comments and README prose wrap at about 80 columns.
- Tests never name a real absolute path, even as a negative case: every path a test writes or reads is under `t.TempDir()` or the package's `testdata`. The suite runs as root on the development host.
- All tests pass without root, KVM or Docker and with `-race`; `go build ./... && go vet ./... && test -z "$(gofmt -l .)"` passes at every commit. Smoke checks are appended, never renumbered.
- Branch `phase-8b-name-override` off `main` in the main checkout, never a worktree; it exists and holds the spec and this plan. Every commit message ends with a `Co-Authored-By:` line naming the model that wrote the commit and the line `Claude-Session: https://claude.ai/code/session_01UryA54ef8ZXzUH5H5sH9wb`.

## Review Focus

1. `--name "$N"` with `N` unset must be refused, not fall back to the YAML's name: a `rebuild` would otherwise hit the wrong workspace. Test in Task 1 (`TestNameFlagRefused`, the `--name ""` and `--name=` rows).
2. `hvm apply --name` must aim every step at the given name, not only the plan request: a stop, resize, secrets or start sent to the YAML's name would act on another workspace. Test in Task 1 (`TestApplyNameFlagAimsEveryStep`).
3. A manifest without `name`, run without the flag, must fail before anything is sent, on each of the five commands. Test in Task 1 (`TestNamelessSpecNeedsFlag`).
4. A bad `--name` on `hvm secrets --check` must exit 2 and print no table. Test in Task 1 (`TestNameFlagRefused`, the `secrets --check` row).
5. A `--name` equal to the YAML's own name must behave as no flag. Test in Task 1 (`TestNameFlagResize`, second run).

---

### Task 1: `spec.LoadAs` and `--name` on the five commands

**Files:**
- Modify: `spec/spec.go` (`Load`, new `LoadAs`)
- Test: `spec/spec_test.go`
- Modify: `cmd/hvm/commands.go` (`parseSpecFlags`, `buildFromSpec`, `resize`), `cmd/hvm/apply.go`, `cmd/hvm/secrets.go` (`secretsFlags`, `secretsCmd`, `checkCmd`), `cmd/hvm/main.go` (usage text)
- Test: create `cmd/hvm/name_test.go`; update the usage expectation in `cmd/hvm/main_test.go` if `TestUsage` pins the text

**Interfaces:**
- Produces: `spec.LoadAs(path, name string) (*Workspace, error)`: as `Load`, with a non-empty `name` stored as the document's name after the decode and before `ApplyDefaults` and `Validate`. `spec.Load(path)` becomes `LoadAs(path, "")`.
- Produces, inside `cmd/hvm`: `parseSpecFlags(fs, args, stderr) (path, secretsPath, name string, err error)` and `secretsFlags(args, stderr) (path, secretsPath, name string, check bool, err error)`, both declaring `--name`; `checkNameFlag(fs *flag.FlagSet, name string) error`, which returns `&exitError{Code: 2, Err: fmt.Errorf("--name: must match %s, got %q", spec.NamePattern, name)}` when `fs.Visit` saw `name` set and `name` does not match `spec.NamePattern`, else nil. `resize`, which parses its own `-f`, declares `--name` and calls `checkNameFlag` itself.

- [ ] **Step 1: Write the failing `spec` tests**

```go
func TestLoadAsReplacesName(t *testing.T) {
	w, err := LoadAs("testdata/minimal/hvm.yaml", "web-2") // the file says name: demo
	require.NoError(t, err)
	assert.Equal(t, "web-2", w.Name)

	w, err = LoadAs("testdata/minimal/hvm.yaml", "")
	require.NoError(t, err)
	assert.Equal(t, "demo", w.Name)

	_, err = LoadAs("testdata/minimal/hvm.yaml", "Bad")
	require.ErrorContains(t, err, `name: must match`)
	require.ErrorContains(t, err, `got "Bad"`)
}

func TestLoadAsAcceptsMissingName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hvm.yaml")
	require.NoError(t, os.WriteFile(path, []byte("resources:\n  vcpus: 1\n"), 0o644))
	w, err := LoadAs(path, "web-2")
	require.NoError(t, err)
	assert.Equal(t, "web-2", w.Name)
	assert.Equal(t, 1, w.Resources.VCPUs)

	for _, load := range []func() (*Workspace, error){
		func() (*Workspace, error) { return LoadAs(path, "") },
		func() (*Workspace, error) { return Load(path) },
	} {
		_, err := load()
		require.ErrorContains(t, err, `name: must match`)
		require.ErrorContains(t, err, `got ""`)
	}
}
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./spec -run 'TestLoadAs' -v`
Expected: build failure, `undefined: LoadAs`.

- [ ] **Step 3: Implement `LoadAs` in `spec/spec.go`**

`Load`'s body moves to `LoadAs`; `Load` calls it with `""`. Update both doc comments.

- [ ] **Step 4: Run the `spec` tests**

Run: `go test -race ./spec`
Expected: PASS.

- [ ] **Step 5: Write the failing `cmd/hvm` tests in `cmd/hvm/name_test.go`**

All of them use `writeSecretsSpec(t)`, whose `hvm.yaml` says `name: demo`, and `envWith(sock, map[string]string{"TOKEN": "t"})`, unless they say otherwise. `namePattern` below stands for the literal `^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$`, written out in the test as a string constant.

- `TestNameFlagCreate`: `buildStub(t, "POST /v1/workspaces", &got)`; `create -f PATH --name web-2` exits 0, one request, `got[0].spec.Name == "web-2"`.
- `TestNameFlagRebuild`: `buildStub(t, "POST /v1/workspaces/web-2/rebuild", &got)`; `rebuild -f PATH --name web-2` exits 0, one request, `got[0].spec.Name == "web-2"`.
- `TestNameFlagResize`: a mux serving only `POST /v1/workspaces/web-2/resize`, answering `api.Workspace{Name: "web-2", ID: "1a2b3c4d5e6f"}` and asserting the decoded `api.CreateSpec`'s `Name` is `web-2`; `resize -f PATH --name web-2` exits 0 and prints `resized web-2 (1a2b3c4d5e6f)\n`. Second run: a mux serving only `POST /v1/workspaces/demo/resize`, and `resize -f PATH --name demo` exits 0 with the decoded `Name` `demo`.
- `TestNameFlagSecrets`: a mux serving only `PUT /v1/workspaces/web-2/secrets`, answering `api.CreateEvent{Workspace: &api.Workspace{Name: "web-2", State: "stopped"}}`; `secrets -f PATH --name web-2` exits 0 and prints `secrets of web-2 updated\n`.
- `TestApplyNameFlagAimsEveryStep`: a mux serving `POST /v1/workspaces/web-2/plan` with `api.Plan{Steps: []api.PlanStep{{Op: "stop", Reason: "workspace is running"}, {Op: "resize", Reason: "memory_mib 2048 to 4096"}, {Op: "secrets", Reason: "2 declared"}, {Op: "start"}}}`, and `POST .../web-2/stop`, `POST .../web-2/resize`, `PUT .../web-2/secrets` and `POST .../web-2/start`, each answering as `applyStub` answers its `demo` route with the name `web-2`, and each appending `METHOD PATH` to a list under a mutex. `apply -f PATH --name web-2` exits 0; the list is exactly the plan, stop, resize, secrets and start requests of `web-2` in that order; the decoded plan request's `Spec.Name` is `web-2`; stdout starts with `plan for web-2:\n` and ends with `applied web-2\n`. No `demo` route exists, so a request for `demo` fails the command.
- `TestNamelessSpecNeedsFlag`: a directory from `t.TempDir()` holding `hvm.yaml` with the body `resources:\n  vcpus: 1\n` and a `Dockerfile.hvm`, and a stub server with an empty mux. For each of `create`, `apply`, `rebuild`, `resize`, `secrets` and `secrets --check`, `CMD -f PATH` exits 1 with stderr exactly `hvm: PATH: name: must match namePattern, got ""\n` and empty stdout. Then `secrets --check -f PATH --name web-2` exits 0 and prints the header line `NAME  SOURCE  STATUS` alone, and with a mux serving only `POST /v1/workspaces/web-2/resize`, `resize -f PATH --name web-2` exits 0.
- `TestNameFlagRefused`: an empty mux. For each of `create`, `apply`, `rebuild`, `resize`, `secrets` and `secrets --check`, and for each of the argument forms `--name Bad` with `got "Bad"`, `--name ""` with `got ""`, `--name=` with `got ""` and `--name web-` with `got "web-"`, `CMD -f PATH ARGS` exits 2 with stderr exactly `hvm: --name: must match namePattern, got "..."\n` and empty stdout. One more row runs `resize --name Bad` with `t.Chdir(t.TempDir())` and no `-f`: the same `--name` error and exit 2, not the missing `hvm.yaml` one.

- [ ] **Step 6: Run them to see them fail**

Run: `go test ./cmd/hvm -run 'Name' -v`
Expected: FAIL, the commands answering `flag provided but not defined: -name` with exit 2 and the usage.

- [ ] **Step 7: Implement the flag in `cmd/hvm`**

`parseSpecFlags` declares `--name` with the help text `workspace name, in place of the YAML's name`, parses, calls `checkNameFlag` before `specPath`, and returns the name. `buildFromSpec`, `apply`, `secretsCmd` and `checkCmd` load with `spec.LoadAs(path, name)`; `resize` declares and checks the flag itself and loads the same way. Update the doc comments of every function whose behaviour changed.

In `cmd/hvm/main.go`'s usage text add ` [--name NAME]` after `[-f hvm.yaml]` on the `apply`, `create`, `rebuild`, `resize` and `secrets` lines, keeping each line's description and the column the short lines align their descriptions to.

- [ ] **Step 8: Run the whole gate**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./...`
Expected: PASS in every package.

- [ ] **Step 9: Commit**

```bash
git add spec cmd/hvm
git commit -m "feat(spec,hvm): --name on create, apply, rebuild, resize and secrets"
```

### Task 2: docs and smoke check 111

**Files:**
- Modify: `README.md`, `skills/hvm/SKILL.md`, `skills/hvm/reference.md`, `docs/ROADMAP.md`, `docs/SMOKE-CHECKS.md`, `CLAUDE.md`, `examples/ubuntu/hvm.yaml` (the comment over `name`)

**Interfaces:**
- Consumes: the behaviour and exact texts of Task 1 and the spec.

- [ ] **Step 1: `README.md`**

In "Commands", add after the `hvm create` line a line `hvm apply --name web-2 -f hvm.yaml` with the comment that the name comes from the flag in place of the YAML's, for `create`, `rebuild`, `resize` and `secrets` too. In "Workspace files", after the sentence on what a name is, a paragraph: `--name NAME` on those five commands replaces the YAML's `name`, which may then be left out; the hostname and `HVM_WORKSPACE` are the given name; the workspaces of one manifest share its `hvm.secrets.yaml` unless `--secrets` names another; every later command that reads the YAML needs the flag again, and without it acts on the workspace the YAML names, so a manifest meant for several workspaces is best written without `name`, where a forgotten flag fails as `hvm.yaml: name: must match ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$, got ""`; a NAME that does not fit, the empty one included, is refused with the `--name` error and exit 2. In "Apply", one sentence that `--name` picks the workspace the plan is for.

- [ ] **Step 2: the skill**

`skills/hvm/SKILL.md`: a row in the task table, "Several workspaces from one hvm.yaml", giving `hvm apply --name NAME -f hvm.yaml`, the five commands, the need to repeat the flag and the advice to leave `name` out of such a manifest. `skills/hvm/reference.md`: a row for `--name: must match ..., got "NAME"` (exit 2) and one for the nameless manifest's `name: must match ..., got ""` (exit 1) with `pass --name NAME`.

- [ ] **Step 3: `docs/SMOKE-CHECKS.md`, appended**

```
111. From the repository root, `export GITHUB_TOKEN=x`, then
    `hvm create -f examples/ubuntu/hvm.yaml --name demo-2` prints
    `created demo-2 (<id>)`, and `hvm ls` lists `demo` and `demo-2`;
    `hvm start demo-2`, then
    `hvm exec demo-2 -- sh -c 'hostname; echo $HVM_WORKSPACE'` prints
    `demo-2` twice.
    `rm -rf /tmp/hvm-name && cp -r examples/ubuntu /tmp/hvm-name && sed -i '/^name:/d' /tmp/hvm-name/hvm.yaml`,
    then `hvm apply --dry-run -f /tmp/hvm-name/hvm.yaml` fails with
    `hvm: /tmp/hvm-name/hvm.yaml: name: must match ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$, got ""`,
    exit 1, and `hvm apply --dry-run -f /tmp/hvm-name/hvm.yaml --name demo-2`
    prints `plan for demo-2:` and `  secrets: 1 declared` alone, exit 0:
    the copy's build context has the digest `demo-2` was built from.
    `hvm resize -f /tmp/hvm-name/hvm.yaml --name Demo` fails with
    `hvm: --name: must match ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$, got "Demo"`,
    exit 2, as does `hvm apply -f /tmp/hvm-name/hvm.yaml --name ""` with
    `got ""`. `hvm rm --force demo-2`, after which `hvm ls` lists `demo`
    alone and `hvm inspect demo` shows it untouched, `running`.
```

- [ ] **Step 4: `docs/ROADMAP.md`, `CLAUDE.md`, the example**

Roadmap: a row `| 8b | A name given on the command line: --name on create, apply, rebuild, resize and secrets, so one hvm.yaml makes several workspaces | Done 2026-11-17 |` after the 8a row, and a section `### 8b: a name given on the command line` after the 8a section, in the 8a section's shape: the spec and plan paths, what changed, smoke check 111, and "Deferred to later, the spec's non-goals". `CLAUDE.md`, in the request path paragraph: a clause that `create`, `apply`, `rebuild`, `resize` and `secrets` take `--name`, which `spec.LoadAs` puts in place of the YAML's name before validation. `examples/ubuntu/hvm.yaml`: one sentence in the comment over `name` that `--name` on those commands gives it instead.

- [ ] **Step 5: Check and commit**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race -short ./... && ! grep -n $'\u2014' README.md skills/hvm/SKILL.md skills/hvm/reference.md docs/ROADMAP.md docs/SMOKE-CHECKS.md CLAUDE.md examples/ubuntu/hvm.yaml`
Expected: PASS, and no em-dash found.

```bash
git add README.md skills docs CLAUDE.md examples
git commit -m "docs: --name on the commands that read hvm.yaml; smoke check 111; roadmap 8b"
```

### Task 3: check 111 on the host

**Files:**
- Modify: `docs/SMOKE-CHECKS.md` only if the check's expected text proved wrong.

- [ ] **Step 1: Install and run**

Run `sudo scripts/install.sh`, confirm `hvm ls` still lists `demo` running, then run check 111 exactly as written, from the repository root. Record each command's output and exit status in the report.

- [ ] **Step 2: Settle a mismatch**

If an expected text is wrong and the behaviour is what the spec says, correct the check's text and commit `docs: smoke check 111 as run on the host`. If the behaviour is wrong, stop and report it.

- [ ] **Step 3: Leave the host as found**

`hvm ls` lists `demo` alone, running; `rm -rf /tmp/hvm-name`.
