# Phase 6b: consolidation Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Close the 6a follow-ups: protocol 7 with an identity of hostname and DNS only, a provisioning failure that names its `hvm:` line, a kernel command line without duplicated arguments, and the test and doc precisions the 6a reviews deferred.

**Architecture:** Six tasks, each green on its own. The command line first, since it starts with a spike on the host; then the `image` package's error and tests; then the agent and manager test precisions; then the protocol bump, hvmd and agent in one commit; then the docs; then the host checks after `install.sh`.

**Tech Stack:** Go 1.24, no new dependency; testify; `run.Fake`, `seqRunner`, `fcapitest`, `guesttest`, the agent seams.

**Spec:** `docs/superpowers/specs/2026-10-16-phase6b-consolidation-design.md`. One detail is decided here and not in the spec: BuildKit prefixes every streamed line with `#<step> <seconds> `, so the provisioning stage's message does not begin a line; `Build` takes the text from the first `hvm: ` in the runner's error to the end of that line, which is what the spec's "a line beginning `hvm: `" means in practice.

## Global Constraints

- `wire.Protocol` becomes 7; `wire.Identity` is `{Hostname string; DNS []string}` with JSON names `hostname` and `dns`. Older agents are refused with the existing texts carrying the announced number: `agent: protocol 6 not supported; run hvm rebuild`, `guest unreachable: protocol 6 not supported; run hvm rebuild`, `freeze: protocol 6 not supported; run hvm rebuild`.
- Exact error texts: `build provisioning layer: default user "1001" does not exist in the image`, `build provisioning layer: sshd_config lacks Include /etc/ssh/sshd_config.d`; without an `hvm: ` segment the error stays `build provisioning layer: <runner error>`; the user stage stays `build user image: <runner error>`. The runner's error is always wrapped (`%w`).
- The kernel command line change is whatever the spike in Task 1 proves; the three outcomes are spelled out there, and no other outcome is allowed.
- Messages lower-case, no parentheses, no em-dashes anywhere in code, docs or comments; doc comments and README prose wrap at about 80 columns.
- All tests pass without root, KVM or Docker and with `-race`; `go build ./... && go vet ./... && test -z "$(gofmt -l .)"` passes at every commit.
- Branch `phase6b-consolidation` off `main` in the main checkout, never a worktree. Every commit message ends with the `Co-Authored-By` line of the model that made it and `Claude-Session: https://claude.ai/code/session_01414Dz4qADs2DuDTEgZVBnp`.

## Review Focus

1. A provisioning failure whose stderr tail holds no `hvm: ` text keeps the full runner error unchanged, so a Docker-level failure is not silently shortened. Test in Task 2.
2. The `hvm: ` segment is found behind BuildKit's `#14 0.456 ` prefix and cut at the line end, so the CLI ends with exactly the stage's message and nothing of the next progress line. Test in Task 2.
3. A caller that appends to the `IDs` of a detected family does not change the package table, so a later `Detect` still matches the same IDs. Test in Task 2.
4. The guest-side fake agent announces the current protocol by constant, so bumping to 7 changes no fixture, and an agent announcing 6 is refused with `protocol 6` in the text. Test in Task 4.
5. The command line after Task 1 still carries `console=ttyS0`, `reboot=k`, `panic=1`, `selinux=0` and `ip=` whatever the spike found, so a typo in the trimmed prefix cannot land. Test in Task 1.

---

### Task 1: the kernel command line, after a spike

**Files:**
- Modify: `vmm/configure.go:27-42` (`BootArgs`), `vmm/configure_test.go` (`TestBootArgs`), `manager/start_test.go` (the `boot_args` assertion in `TestStartHappyPath`)

**Interfaces:**
- Produces: `BootArgs(goarch string, addr netip.Prefix, gw netip.Addr) string`, unchanged signature; the rendered prefix is one of the three below.

- [ ] **Step 1: The spike on the host**

Build a throwaway binary with `BootArgs` rendering `console=ttyS0 reboot=k panic=1 selinux=0 ip=...` (no `pci=off`, no `root=/dev/vda rw`), install it with `sudo scripts/install.sh`, `hvm start demo`, run `hvm exec demo -- cat /proc/cmdline`, then `hvm stop demo` and `git checkout vmm/configure.go`. Record the line in the task report. The outcome decides the prefix:

| `/proc/cmdline` shows | New rendered prefix |
| --- | --- |
| `pci=off` and `root=/dev/vda rw` once each | `console=ttyS0 reboot=k panic=1 selinux=0 ip=...` |
| `root=/dev/vda rw` but no `pci=off` | `console=ttyS0 reboot=k panic=1 pci=off selinux=0 ip=...` |
| neither | unchanged; skip to Step 5 with only the `Sprintf` split, and note it for the roadmap |

If the guest does not boot or has no address, the spike has answered "neither"; stop demo and proceed accordingly.

- [ ] **Step 2: Write the failing tests**

`TestBootArgs` asserts the full string for the /30 case on amd64 and arm64 with the prefix the spike chose, and the /24 `ip=` substring as today. `TestStartHappyPath`'s `boot_args` assertion takes the same string.

- [ ] **Step 3: Run the tests to verify they fail**

Run: `go test ./vmm ./manager -run 'TestBootArgs|TestStartHappyPath'`
Expected: FAIL on the string mismatch (or PASS if the outcome was "neither", in which case only Step 4's split happens).

- [ ] **Step 4: Implement**

Change the literal in `BootArgs` to the chosen prefix and split the `Sprintf` so no line passes about 100 columns (the constant prefix in one string, the `ip=` part formatted). Update the doc comment's first sentence to list what the line carries.

- [ ] **Step 5: Run the tests to verify they pass**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./vmm ./manager`
Expected: PASS.

- [ ] **Step 6: Commit**

```bash
git add vmm/configure.go vmm/configure_test.go manager/start_test.go
git commit -m "fix(vmm): no duplicated kernel arguments; firecracker adds <what the spike found>"
```

---

### Task 2: the provisioning stage's error and the `image` tests

**Files:**
- Modify: `image/builder.go:85-88` (the provisioning build error), `image/family.go:34-43` (`Detect` returns a copy of `IDs`), `image/builder_test.go`, `image/family_test.go`, `image/provision_test.go:14`, `image/rhel_test.go:38`
- Modify: `manager/create_test.go` (one new test)

**Interfaces:**
- Produces: on a failed provisioning build whose runner error holds `hvm: `, `Build` returns an error whose text is `build provisioning layer: <msg>` and which wraps the runner's error without printing it. A `%w` format cannot do that, so use a small error type in `image/builder.go`:
  ```go
  // stageError names the hvm: line a failed provisioning stage printed and
  // wraps the runner's error for errors.Is and errors.As.
  type stageError struct{ msg string; err error }
  func (e *stageError) Error() string { return "build provisioning layer: " + e.msg }
  func (e *stageError) Unwrap() error { return e.err }
  ```
  and `hvmLine(err error) (string, bool)`, which finds the first `hvm: ` in `err.Error()` and returns the text after it up to the first `\r` or `\n`, trimmed. Without a match the error stays `fmt.Errorf("build provisioning layer: %w", err)`.

- [ ] **Step 1: Write the failing tests**

`image/builder_test.go`:
```go
func TestBuildProvisioningFailureNamesHVMLine(t *testing.T) // Fail["docker buildx build --builder default --output"] = errors.New("exit status 1: #14 0.456 hvm: default user \"1001\" does not exist in the image\n#14 ERROR: process did not complete successfully"); err.Error() == `build provisioning layer: default user "1001" does not exist in the image`; errors.Is(err, theFailErr) is true
func TestBuildProvisioningFailureWithoutHVMLine(t *testing.T) // Fail[...] = errors.New("exit status 1: #6 ERROR: apt-get failed"); err.Error() == "build provisioning layer: exit status 1: #6 ERROR: apt-get failed"
```
`image/family_test.go`:
```go
func TestDetectIDBeatsIDLike(t *testing.T)     // "ID=ubuntu\nID_LIKE=rhel\n" -> debian
func TestDetectIDLikeTokenOrder(t *testing.T)  // `ID=x\nID_LIKE="rhel debian"` -> rhel; `ID=x\nID_LIKE="debian rhel"` -> debian
func TestDetectReturnsCopy(t *testing.T)       // f, _ := Detect("ID=debian"); f.IDs = append(f.IDs, "alpine"); f.IDs[0] = "zzz"; a second Detect("ID=debian") still returns Name "debian" and Detect("ID=alpine") still errors
```
`image/provision_test.go:14`: `NotContains(df, "case")` becomes two assertions, `NotContains(df, "case \"")` and `NotContains(df, "os-release")`. `image/rhel_test.go:38`: keep the `ok` of the `strings.Cut` and `require.True(t, ok)`.
`manager/create_test.go`:
```go
func TestCreateProvisioningFailureNamesHVMLine(t *testing.T) // f.r.fail("docker buildx build --builder default --output", errors.New("exit status 1: #14 0.456 hvm: default user \"1001\" does not exist in the image\n#14 ERROR: x")); Create fails with message exactly `build provisioning layer: default user "1001" does not exist in the image`; the row is gone and docker rmi ran
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./image ./manager -run 'TestBuildProvisioning|TestDetectIDBeats|TestDetectIDLikeToken|TestDetectReturnsCopy|TestCreateProvisioningFailure'`
Expected: FAIL on the error text and on `TestDetectReturnsCopy`.

- [ ] **Step 3: Implement**

`stageError`, `hvmLine` and the branch in `Build`; `Detect` returns `f` with `IDs: append([]string(nil), f.IDs...)` (in `claiming` or at both return sites, whichever is one place). Update `Build`'s doc comment: a failed provisioning stage is named by its `hvm:` line when it printed one.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./image ./manager`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add image manager/create_test.go
git commit -m "fix(image): a failed provisioning stage is named by its hvm: line; Detect returns a copy"
```

---

### Task 3: agent and manager test precision

**Files:**
- Modify: `agent/identity_test.go:118-130` (`TestOSIdentifierRetriesOwedWork`), `:160-` (`TestOSIdentifierErrors`), `manager/create_test.go:324-` (`TestCreateUnsupportedImageIsInvalid`) and one new test

**Interfaces:** none; tests only.

- [ ] **Step 1: Rewrite and add the tests**

- Rename `TestOSIdentifierRetriesOwedWork` to `TestOSIdentifierSetsStaleKernelHostname`, doc comment to match (a kernel hostname that differs from the files is set once, not again on a second Apply).
- In `TestOSIdentifierErrors`' sethostname case: after the failing `Apply` returns `identity: sethostname: boom`, assert `idf.Hostname() == "demo"`; then set `seams.sethostnameErr = nil`, `Apply` again with the same identity, assert `rewritten(root)` is empty, `seams.hostnames` has one more entry `"demo2"`, and `idf.Hostname() == "demo2"`.
- `TestCreateUnsupportedImageIsInvalid`: `require.ErrorIs` on the first check; assert `vms/` under `f.data` is empty (as `TestCreateFailureLeavesNothing` does).
- Add:
```go
func TestCreateOSReleaseReadFailureRemovesImage(t *testing.T) // f.r.fail("docker run --rm --network none --entrypoint cat", errors.New("exit status 1")); Create fails with a message containing "read os-release: exit status 1"; calls contain "docker rmi hvm/1000/demo:user"; the row is gone; vms/ is empty
```

- [ ] **Step 2: Run the tests**

Run: `go test -race ./agent ./manager -run 'TestOSIdentifier|TestCreateUnsupported|TestCreateOSRelease'`
Expected: PASS (these pin existing behaviour; if the retry assertion fails, the agent has a bug and the task reports it rather than weakening the test).

- [ ] **Step 3: Commit**

```bash
git add agent/identity_test.go manager/create_test.go
git commit -m "test: pin the stale-hostname retry, the unsupported and unreadable image cleanups"
```

---

### Task 4: protocol 7

**Files:**
- Modify: `agent/wire/wire.go:30-31,176-181`, `agent/wire/wire_test.go:101-115`, `manager/secrets.go:123-134` (`identityOf`, and the `network` import if unused), `agent/identity_test.go` (the `wire.Identity` literals at 88, 122, 138), any other `wire.Identity` literal the compiler finds
- Test: `guest/guest_test.go`, `manager/exec_test.go`, `manager/start_test.go` (`TestStartSendsIdentity`) as they stand; one new assertion

**Interfaces:**
- Produces: `wire.Protocol == 7`; `wire.Identity{Hostname string "json:hostname"; DNS []string "json:dns"}`.

- [ ] **Step 1: Write the failing tests**

`wire_test.go`: `TestSetupCarriesIdentity` asserts `7`, builds the identity without address and gateway, and asserts the payload contains `"identity":{"hostname":"demo2","dns":["1.1.1.1"]}`. `manager/start_test.go` `TestStartSendsIdentity`: the fake's received identity equals `wire.Identity{Hostname: "demo", DNS: ...}`. Add to `manager/exec_test.go` next to the existing protocol-1 test:
```go
func TestExecRefusesProtocolSix(t *testing.T) // withAgent announcing wire.Hello{Protocol: 6}; exec error message contains "protocol 6 not supported; run hvm rebuild"
```
Confirm `guesttest`'s default `Hello` uses `wire.Protocol` (grep `guesttest` for `Protocol:`); if it hard-codes 6, change it to the constant in this step.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./agent/wire ./manager -run 'TestSetupCarriesIdentity|TestStartSendsIdentity|TestExecRefusesProtocolSix'`
Expected: FAIL on the constant and the payload.

- [ ] **Step 3: Implement**

`Protocol = 7` with its doc comment noting 7 as "identity without address and gateway"; drop the two fields; `identityOf` returns `wire.Identity{Hostname: w.Name, DNS: w.DNS}` and loses the `PlanFor` call and the comment about the address; fix the literals in `agent/identity_test.go`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./...` (the full suite: the bump touches hvmd, the agent and the fakes)
Expected: PASS; `grep -rn "Address:\|Gateway:" agent manager guest --include=*.go` shows no `wire.Identity` use.

- [ ] **Step 5: Commit**

```bash
git add agent manager
git commit -m "feat(wire): protocol 7, the identity is hostname and DNS"
```

---

### Task 5: docs

**Files:**
- Modify: `README.md:700` (check 15's last sentence), `:838-841` (check 42), `:888-897` (the protocol limitation), the "the 8 releases" sentence and `:996-1000` (the family entry); `docs/INSTALL.md` ("the 8 releases"); `CLAUDE.md:30,34`; `docs/ROADMAP.md` (status row, new `### 6b: consolidation` section before `### 5: later`, `:296` wording, `:321` closed); the 6a spec lines 18 and 125 and the 5b spec line 33 (`Amended in 6b:` sentences appended)

- [ ] **Step 1: README**

Check 15's last sentence: the create "fails with `hvm: build provisioning layer: default user "1001" does not exist in the image` as its last line". Check 42: "A workspace left from 6a: `hvm start` prints `hvm: agent: protocol 6 not supported; run hvm rebuild` and one `GITHUB_TOKEN=x hvm rebuild -f hvm.yaml` makes it start." Limitation entry: "Protocol 7 is current: `hvm start` refuses a workspace built with protocol 6 or older, every workspace of 6a and before among them, as in `agent: protocol 6 not supported; run hvm rebuild`", with the `guest unreachable` and `freeze` messages carrying 6 and the rest of the entry kept. "the 8 releases" becomes "the release 8 images" in README and INSTALL. The family entry names the list once: "Guest images are Debian, Ubuntu, AlmaLinux, Rocky Linux, RHEL or CentOS Stream 9 and later; ..." with the rest of the entry kept.

- [ ] **Step 2: CLAUDE.md, roadmap, spec amendments**

CLAUDE.md:34 "(protocol 7)"; CLAUDE.md:30 moves the family detection out of the parenthetical list into its own clause: "...and builds with `docker buildx`; the family, debian or rhel, is detected from the image's `/etc/os-release` by `image.Detect` before the provisioning layer builds". Roadmap: row `| 6b | Consolidation after 6a: protocol 7, provisioning error, command line, test precision | Done 2026-10-16 |`; a `### 6b: consolidation` section in the style of 4c's listing each item and its outcome, the Task 1 spike's finding and the Task 2 BuildKit-prefix detail among them; line 296 takes the release-8 wording; line 321 becomes "- Drop `Addr` and `Gateway` from `wire.Identity` at the next protocol bump: done in 6b, protocol 7." 6a spec line 18: "Amended in 6b: the protocol is 7 and `wire.Identity` carries hostname and DNS only; every 6a workspace needs one `hvm rebuild`." 6a spec line 125 (the command line): "Amended in 6b: <the spike's finding>, so `BootArgs` renders `<new prefix>`." 5b spec line 33: "Amended in 6b: the address and gateway left the wire with protocol 7."

- [ ] **Step 3: Verify**

Run: `go test -short ./... && grep -rn "protocol 5 or older\|Protocol 6 is current\|the 8 releases" README.md docs/INSTALL.md CLAUDE.md; grep -rnP "\x{2014}" README.md docs/INSTALL.md CLAUDE.md docs/ROADMAP.md docs/superpowers/specs/2026-10-16-phase6*.md docs/superpowers/specs/2026-10-15-phase5b*.md`
Expected: tests pass; both greps print nothing.

- [ ] **Step 4: Commit**

```bash
git add README.md docs CLAUDE.md
git commit -m "docs: phase 6b, protocol 7, the provisioning error's last line, release 8 wording"
```

---

### Task 6: the host checks

**Files:** `docs/ROADMAP.md` only if a date or finding needs correcting.

- [ ] **Step 1: Install and prove the refusal**

`sudo scripts/install.sh`; `hvm start demo` and `hvm start alma` each print `hvm: agent: protocol 6 not supported; run hvm rebuild`; `GITHUB_TOKEN=x hvm rebuild -f examples/ubuntu/hvm.yaml` and `hvm rebuild -f examples/almalinux/hvm.yaml`; both start; `hvm exec demo -- cat /proc/cmdline` and the same in alma show `pci=off`, `root=/dev/vda` and `rw` once each.

- [ ] **Step 2: The provisioning error's last line**

In a copy of `examples/ubuntu` with `USER 1001` appended to the Dockerfile and `name: nouser`, `hvm create -f hvm.yaml 2>&1 | tail -1` prints `hvm: build provisioning layer: default user "1001" does not exist in the image`; `hvm ls` has no `nouser`.

- [ ] **Step 3: Smoke checks**

README checks 1 to 50 as they stand after Task 5, with the methods 6a's run settled: tmux for 14, 15, 17 and 19; a throwaway `hvmtest` user for 13 and 17; `python3 -c 'import sqlite3 ...'` for 34; 35 skipped (no v0.2.0 workspace); the new 42 proven by Step 1, which is the same refusal and rebuild on `demo` and `alma`. Clean up as 6a's run did.

- [ ] **Step 4: Finish**

Correct the roadmap if needed and commit; then `superpowers:finishing-a-development-branch`, fast-forward into `main`.
