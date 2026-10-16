# Phase 6a: provisioning families Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** The provisioning layer is built from compiled-in distro families, so an AlmaLinux 9 Dockerfile boots as a workspace beside Debian and Ubuntu, and the guest takes its address from the kernel command line instead of systemd-networkd.

**Architecture:** Bottom up, green at every commit. The kernel command line first, with networkd still in the image, since both configure the same address; then `storage` stops rendering the network file and the agent loses its networkd path; then the `image` package gains `Family`, `Detect` and the two literals, the template takes a family, and the builder detects it from the image's `/etc/os-release`; then the example and the docs; then the smoke checks on the host.

**Tech Stack:** Go 1.24, no new dependency; testify; the existing `run.Fake`, `seqRunner`, `fcapitest.Server`, `guesttest` and `agent` seams.

**Spec:** `docs/superpowers/specs/2026-10-16-phase6a-provisioning-families-design.md`. Three details are decided here and not in the spec: `Detect` splits `ID_LIKE` on spaces and strips one pair of surrounding quotes from values, ignoring blank lines and `#` comments as os-release allows; the agent's `Apply` keeps the `wire.Identity` fields it no longer reads unparsed, so a malformed address in `Setup` is no longer an error; the manager test fixture registers the Ubuntu os-release output once for every build, so existing create tests do not change.

## Global Constraints

- `wire.Protocol` stays 6. No wire type changes. A workspace built under 5b starts without a rebuild.
- Messages lower-case, no parentheses, no em-dashes in code, docs or comments; CLI errors print `hvm: <message>` and exit 1.
- Exact texts: `unsupported base image: <id>; supported families: debian, rhel` with `<id>` the unquoted `ID` or `unknown`; `read os-release: <error>`; the boot command line `console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda rw selinux=0 ip=<addr>::<gw>:<mask>::eth0:off`, `keep_bootcon ` prefixed on arm64; the in-build messages `hvm: sshd_config lacks Include /etc/ssh/sshd_config.d` and `hvm: default user "<u>" does not exist in the image` unchanged; `hvm: phase 1 supports Debian/Ubuntu images only` no longer exists anywhere.
- The family literals are exactly the spec's `Install`, `SSHUnit` and `Extras` strings (spec section "Families").
- All tests pass without root, KVM, Docker or vsock and with `-race`. `go build ./... && go vet ./... && test -z "$(gofmt -l .)"` passes at every commit.
- Work on branch `phase6a-provisioning-families` off `main` in the main checkout, never a worktree. Every commit message ends with the `Co-Authored-By` line of the model that made it, as the harness instructs.
- Doc comments and README prose wrap at about 80 columns.

## Review Focus

1. An os-release with quoted values, comments, blank lines and `ID` after `ID_LIKE`, as real images ship it, detects the same family as a bare one. Test in Task 4.
2. An image whose `ID` no family lists but whose `ID_LIKE` names one, such as Linux Mint's `ID=linuxmint`, `ID_LIKE="ubuntu debian"`, detects debian. Test in Task 4.
3. A family with no `Extras` renders a first `RUN` that ends at the `mkdir -p` line with no dangling ` && ` or trailing backslash, so Docker does not fail the build on syntax. Test in Task 5.
4. `BootArgs` renders the netmask from the prefix length, so a /24 renders `255.255.255.0` and a /30 `255.255.255.252`; a wrong mask would leave the gateway unreachable. Test in Task 1.
5. When `cat /etc/os-release` fails or the family is unsupported, no provisioning build runs and no `provision/` directory is written, so a refused image leaves nothing for `commit` to pick up. Test in Task 6.

---

### Task 1: the kernel command line

**Files:**
- Modify: `vmm/configure.go:24-32` (`DefaultBootArgs`), `vmm/configure_test.go:15-18`
- Modify: `manager/start.go:280`, `manager/start_test.go:33-69` (`TestStartHappyPath`)

**Interfaces:**
- Produces:
  ```go
  // BootArgs returns the kernel command line for a guest on goarch at addr
  // behind gw: the console, reboot and root settings, selinux=0, and an ip=
  // parameter that has the kernel configure eth0 with addr's address and
  // prefix and gw as the default route before init runs. On arm64 the boot
  // console is kept so early output reaches the serial port.
  func BootArgs(goarch string, addr netip.Prefix, gw netip.Addr) string
  ```
  `DefaultBootArgs` is removed.

- [ ] **Step 1: Write the failing tests**

Replace `TestDefaultBootArgs` with:

```go
func TestBootArgs(t *testing.T) {
	addr, gw := netip.MustParsePrefix("172.16.0.2/30"), netip.MustParseAddr("172.16.0.1")
	assert.Equal(t, "console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda rw selinux=0 ip=172.16.0.2::172.16.0.1:255.255.255.252::eth0:off", BootArgs("amd64", addr, gw))
	assert.Equal(t, "keep_bootcon console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda rw selinux=0 ip=172.16.0.2::172.16.0.1:255.255.255.252::eth0:off", BootArgs("arm64", addr, gw))
	assert.Contains(t, BootArgs("amd64", netip.MustParsePrefix("10.0.0.5/24"), netip.MustParseAddr("10.0.0.1")), "ip=10.0.0.5::10.0.0.1:255.255.255.0::eth0:off")
}
```

In `TestStartHappyPath`, after the `guest_mac` assertions, add:

```go
assert.Contains(t, f.rec.At(len(lines)-5).Body, `"boot_args":"console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda rw selinux=0 ip=172.16.0.2::172.16.0.1:255.255.255.252::eth0:off"`)
```

(`PUT /boot-source` is the second of the last six lines; adjust the index if the JSON encoder escapes differently, the asserted value is what matters.)

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./vmm ./manager -run 'TestBootArgs|TestStartHappyPath'`
Expected: FAIL, `undefined: BootArgs` and the boot_args mismatch.

- [ ] **Step 3: Implement `BootArgs` and call it from `boot`**

In `vmm/configure.go`, the netmask comes from `net.CIDRMask(addr.Bits(), 32)` formatted as dotted quad. In `manager/start.go:280`, `BootArgs: vmm.BootArgs(runtime.GOARCH, plan.GuestAddr, plan.Gateway)`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./vmm ./manager`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add vmm/configure.go vmm/configure_test.go manager/start.go manager/start_test.go
git commit -m "feat(vmm): the guest's address and selinux=0 on the kernel command line"
```

---

### Task 2: `storage` stops rendering the network file

**Files:**
- Modify: `storage/finalize.go:17-24` (`GuestIdentity`), `storage/finalize.go:58-74` (`IdentityFiles`), `storage/finalize_test.go`
- Modify: `manager/create.go:275-290` (the `PlanFor` and `Finalize` call), the `network` import if now unused
- Modify: `agent/identity.go:112` (the `GuestIdentity` literal only)

**Interfaces:**
- Produces:
  ```go
  type GuestIdentity struct {
  	Hostname string
  	DNS      []string
  }
  // IdentityFiles renders the four files Finalize writes for id, in Finalize's
  // order: etc/hostname, etc/hosts, etc/resolv.conf, etc/machine-id.
  func IdentityFiles(id GuestIdentity) []IdentityFile
  ```

- [ ] **Step 1: Write the failing tests**

In `storage/finalize_test.go`: drop `Addr` and `Gateway` from every `GuestIdentity` literal; in `TestFinalizeWritesGuestIdentity` replace the `10-eth0.network` assertion with `assert.NoFileExists(t, filepath.Join(root, "etc/systemd/network/10-eth0.network"))`; in `TestIdentityFilesMatchFinalize` the expected `rels` are `[]string{"etc/hostname", "etc/hosts", "etc/resolv.conf", "etc/machine-id"}`.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./storage -run 'TestFinalize|TestIdentityFiles'`
Expected: compile failure on the removed fields.

- [ ] **Step 3: Implement**

Remove the two fields, the `dnsLines` builder and the fifth entry from `IdentityFiles`; fix its doc comment. In `manager/create.go` remove the `network.PlanFor` call and pass `storage.GuestIdentity{Hostname: w.Name, DNS: w.DNS}`; drop the `network` import if nothing else in the file uses it. In `agent/identity.go:112` the literal becomes `storage.GuestIdentity{Hostname: id.Hostname, DNS: id.DNS}`; leave the rest of `Apply` for Task 3.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./storage ./manager ./agent`
Expected: PASS. (`agent`'s network-file tests still pass: the agent still has its reload path, it just never sees the file change.)

- [ ] **Step 5: Commit**

```bash
git add storage manager/create.go agent/identity.go
git commit -m "feat(storage): the identity is four files; no networkd file"
```

---

### Task 3: the agent loses the networkd path

**Files:**
- Modify: `agent/identity.go` (constants 18-36, `Identifier` 38-49, `OSIdentifier` 51-72, `Apply` 73-150, `reloadAfterBus` 178-200), `agent/identity_test.go`, `agent/export_test.go:43-49`
- Modify: `agent/agent.go` doc comment where it names networkd, if it does

**Interfaces:**
- Produces: `Identifier.Apply`'s contract reads "writes the identity files under /etc that differ from what id renders and sets the kernel hostname when it changed; errors read `identity: write /etc/hostname: <error>` or `identity: sethostname: <error>`". `OSIdentifier` keeps `root`, `kernelHostname`, `sethostname`, `hostname`. `NewOSIdentifier(root string, kernelHostname func() (string, error), sethostname func(name string) error) *OSIdentifier` in `export_test.go`; `ReloadAfterBus` is removed.

- [ ] **Step 1: Rewrite the tests**

In `agent/identity_test.go`: `identitySeams` loses `reloads`, `reloadErr`, `reloadFails` and the reload func; `TestOSIdentifierWritesOnlyChangedFiles` asserts the four files and no `etc/systemd/network` directory is created; `TestOSIdentifierRetriesOwedWork` becomes a test that a second `Apply` with the hostname already on disk but a kernel hostname that differs calls `sethostname` once (keep the kernel-hostname branch pinned, drop the reload half); `TestOSIdentifierErrors` loses the `bad address`, `bad gateway` and reload cases and keeps the write and sethostname cases; `TestReloadAfterBus` is deleted. Add:

```go
// TestOSIdentifierLeavesUnrenderedFiles pins that a file the agent does not
// render, such as the networkd file an older build left, is not touched.
func TestOSIdentifierLeavesUnrenderedFiles(t *testing.T)  // write etc/systemd/network/10-eth0.network with "old" under root; Apply; the file still reads "old"
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./agent -run TestOSIdentifier`
Expected: compile failure on `NewOSIdentifier`'s arity.

- [ ] **Step 3: Implement**

Remove `networkFile`, `systemBusSocket`, `busWait`, the `reload` field, `reloadOwed`, `reloadAfterBus`, `networkctlReload`, the `netip` parsing of `id.Address` and `id.Gateway`, and the `time`, `exec` and `netip` imports if unused. `Apply` keeps the mutex, the file loop, the hostname branch and `o.hostname.Store`. Update the comment block at the top of the file (machine-id and hostname are the two special files now) and `Identifier`'s doc. In `export_test.go` drop the `reload` parameter and `ReloadAfterBus`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./agent ./cmd/hvm-agent`
Expected: PASS; `grep -rn networkctl agent cmd` prints nothing.

- [ ] **Step 5: Commit**

```bash
git add agent
git commit -m "feat(agent): no networkd reload; the kernel owns the address"
```

---

### Task 4: `image.Family` and `Detect`

**Files:**
- Create: `image/family.go`, `image/debian.go`, `image/rhel.go`, `image/family_test.go`, `image/export_test.go`

**Interfaces:**
- Produces:
  ```go
  type Family struct {
  	Name    string
  	IDs     []string
  	Install string
  	SSHUnit string
  	Extras  string
  }
  var families = []Family{debian, rhel}
  var ErrUnsupported = errors.New("unsupported base image")
  func Detect(osRelease []byte) (Family, error)
  ```
  `debian` and `rhel` are unexported package-level literals with the spec's exact strings; `Families() []Family` is not needed and not added. `image/export_test.go` exposes them to the `image_test` package as `Debian()` and `RHEL()`.

- [ ] **Step 1: Write the failing tests**

```go
func TestDetectByID(t *testing.T)        // table: "ID=ubuntu\nID_LIKE=debian\n" -> debian; "ID=debian\n" -> debian; `ID="almalinux"\nID_LIKE="rhel centos fedora"\n` -> rhel; "ID=rocky" -> rhel; `ID="centos"` -> rhel; "ID=rhel" -> rhel; "ID=fedora" -> rhel
func TestDetectByIDLike(t *testing.T)    // `ID=linuxmint\nID_LIKE="ubuntu debian"\n` -> debian; "ID=amzn\nID_LIKE=\"centos rhel fedora\"\n" -> rhel; "ID=mystery\nID_LIKE=debian\n" -> debian
func TestDetectRealFiles(t *testing.T)   // a quoted, commented file with blank lines and ID after ID_LIKE, as almalinux:9 ships it (PRETTY_NAME, VERSION_ID, PLATFORM_ID, ID_LIKE then ID), -> rhel; the same with CRLF line ends -> rhel
func TestDetectUnsupported(t *testing.T) // "ID=alpine\nID_LIKE=\n" -> error "unsupported base image: alpine; supported families: debian, rhel", errors.Is ErrUnsupported; "" -> "unsupported base image: unknown; supported families: debian, rhel"; "ID_LIKE=suse\n" -> "... unknown ..."
func TestFamilyLiterals(t *testing.T)    // image.Debian() equals Detect("ID=debian") and has Name "debian", SSHUnit "ssh", Extras "", Install starting "apt-get update" and containing no "networkd"; image.RHEL() equals Detect("ID=almalinux") and has Name "rhel", SSHUnit "sshd", Extras "systemctl mask sshd-keygen@rsa.service sshd-keygen@ecdsa.service", Install containing "microdnf" and "systemd-udev dbus iproute iputils ca-certificates openssh-server"
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./image -run 'TestDetect|TestFamilyLiterals'`
Expected: FAIL, `undefined: image.Detect`.

- [ ] **Step 3: Implement**

`family.go`: the type, `families`, `ErrUnsupported`, `Detect` and an unexported `parseOSRelease([]byte) map[string]string` that trims `\r`, skips blank and `#` lines, cuts at the first `=` and strips one pair of `"` or `'`. `Detect` returns the first family whose `IDs` contain `ID`, else iterates `strings.Fields(ID_LIKE)` in order and returns the first family claiming a token; the error lists `families` by `Name` joined with `, `. `debian.go` and `rhel.go` hold one literal each with the spec's strings verbatim and a doc comment naming what the family covers.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go vet ./image && test -z "$(gofmt -l .)" && go test -race ./image`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add image/family.go image/debian.go image/rhel.go image/family_test.go
git commit -m "feat(image): distro families with Detect over os-release"
```

---

### Task 5: the template takes a family

**Files:**
- Modify: `image/provision.go:23-69`, `image/provision_test.go`
- Create: `image/debian_test.go`, `image/rhel_test.go`
- Modify: `image/builder.go:63,127,137` (the two callers; `writeProvisionContext` gains a `Family` parameter, `Build` passes `debian` for now so the package compiles; Task 6 replaces it)

**Interfaces:**
- Produces: `func ProvisionDockerfile(f Family, baseRef, defaultUser string) string`; `writeProvisionContext(dir, baseRef, agentPath, defaultUser string, f Family, req BuildRequest) error`.

- [ ] **Step 1: Write the failing tests**

`provision_test.go`: every call becomes `image.ProvisionDockerfile(image.Debian(), ...)`, with `Debian()` and `RHEL()` from Task 4's `export_test.go`. `TestProvisionDockerfileGuardsDistro` becomes `TestProvisionDockerfileRunsAsRoot`: the prefix assertion stays, the `phase 1` and `networkd` assertions become `assert.NotContains` for `case`, `os-release`, `networkd`. `TestProvisionDockerfileInstallsSSHD`'s first `Contains` becomes the exact debian first `RUN`:

```
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends systemd systemd-sysv udev dbus iproute2 iputils-ping ca-certificates openssh-server \
 && rm -rf /var/lib/apt/lists/* \
 && { grep -q '^Include /etc/ssh/sshd_config.d/' /etc/ssh/sshd_config || { echo 'hvm: sshd_config lacks Include /etc/ssh/sshd_config.d' >&2; exit 1; }; } \
 && (systemctl disable ssh.socket 2>/dev/null || true) && systemctl enable ssh \
 && rm -f /etc/ssh/ssh_host_* \
 && mkdir -p /etc/ssh/sshd_config.d /etc/ssh/authorized_keys.d && chmod 0755 /etc/ssh/authorized_keys.d \
 && mkdir -p /etc/systemd/system/serial-getty@ttyS0.service.d
COPY autologin.conf
```

(asserted as one string ending in `COPY autologin.conf`, which pins Review Focus 3: no dangling operator when `Extras` is empty). The other tests keep their assertions.

`debian_test.go`: `TestDebianDockerfile` asserts no `dnf`, no `microdnf`, no `sshd.socket`, no `systemctl mask`. `rhel_test.go`: `TestRHELDockerfile` asserts the first `RUN` contains, in order, the `if command -v dnf` line, ` && $pm clean all \`, the `Include` check, ` && (systemctl disable sshd.socket 2>/dev/null || true) && systemctl enable sshd \`, the `mkdir -p /etc/systemd/system/serial-getty@ttyS0.service.d \` line followed by ` && systemctl mask sshd-keygen@rsa.service sshd-keygen@ecdsa.service\nCOPY autologin.conf`, and no `apt-get`; and that the rest of the file equals the debian rendering from `COPY autologin.conf` on.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./image -run 'TestProvisionDockerfile|TestDebianDockerfile|TestRHELDockerfile'`
Expected: compile failure on `ProvisionDockerfile`'s arity.

- [ ] **Step 3: Implement**

Rewrite `provisionTemplate`'s first `RUN` as `RUN {{install}} \` newline ` && { grep ... } \` and so on with `{{sshUnit}}` in the ssh line, ending at the `mkdir -p .../serial-getty@ttyS0.service.d` line followed by `{{extras}}`; `ProvisionDockerfile` renders `{{extras}}` as `" \\\n && " + f.Extras` when set and `""` otherwise, through the same `strings.NewReplacer`. Remove the `case` line and `systemctl enable systemd-networkd`. Update the doc comment. `writeProvisionContext` passes `f` through; `Build` passes `debian` until Task 6.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./image`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add image
git commit -m "feat(image): the provisioning template takes a family"
```

---

### Task 6: the builder detects the family; the manager refuses unsupported images

**Files:**
- Modify: `image/builder.go:40-75` (`Build`), `image/builder_test.go`
- Modify: `manager/create.go:262-272` (the `Build` call, its error wrapping, the log line), `manager/manager_test.go:227` (`newFixtureWithRecorder`), `manager/create_test.go`

**Interfaces:**
- Produces: `func (b DockerBuildx) Build(ctx context.Context, req BuildRequest) (defaultUser, family string, err error)`. The detection call is exactly `docker run --rm --network none --entrypoint cat <Tag>:user /etc/os-release`, run after the default user is resolved and before `writeProvisionContext`. `manager.build` wraps an error satisfying `errors.Is(err, image.ErrUnsupported)` as `fmt.Errorf("%w: %w", ErrInvalid, err)` and writes `family: <name>\n` to the build log after a successful `Build`.

- [ ] **Step 1: Write the failing tests**

`image/builder_test.go`: add a helper `osRelease` constant `"ID=ubuntu\nID_LIKE=debian\n"` and give every `run.Fake` in the file `Outputs["docker run --rm --network none --entrypoint cat"] = osRelease`; narrow the existing `"docker run"` output keys to `"docker run --rm --network none --entrypoint getent"` so the two calls do not collide. Every `Build` call takes the third return. Then:

```go
func TestBuildDetectsFamily(t *testing.T)          // Calls contains "docker run --rm --network none --entrypoint cat t:user /etc/os-release" between the inspect and the second buildx build; family "debian"; with the cat output `ID="almalinux"\nID_LIKE="rhel centos fedora"\n` family "rhel" and the written Dockerfile contains "microdnf"
func TestBuildUnsupportedWritesNothing(t *testing.T) // cat output "ID=alpine\n": err "unsupported base image: alpine; supported families: debian, rhel", errors.Is image.ErrUnsupported, no <WorkDir>/provision directory, no second "docker buildx build" in Calls
func TestBuildOSReleaseFailure(t *testing.T)       // Fail["docker run --rm --network none --entrypoint cat"] = errors.New("exit status 1"): err "read os-release: exit status 1", no provision directory
```

`manager/manager_test.go`: in `newFixtureWithRecorder`, after the runner is made, `f.r.output("docker run --rm --network none --entrypoint cat", "ID=ubuntu\nID_LIKE=debian\n")`. `manager/create_test.go`: in `TestCreateBuildsAndRegisters`, assert the `cat` call is in `calls` and the log contains `family: debian`; add:

```go
func TestCreateUnsupportedImageIsInvalid(t *testing.T) // f.r.output("docker run --rm --network none --entrypoint cat", "ID=alpine\n"); Create fails with errors.Is ErrInvalid and message containing "unsupported base image: alpine; supported families: debian, rhel"; the row is gone and `docker rmi` of the :user tag was called, since the image build had started
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./image ./manager -run 'TestBuild|TestCreate'`
Expected: compile failure on `Build`'s return count.

- [ ] **Step 3: Implement**

`Build`: after `userName`, `out, err := b.Run.Output(ctx, "docker", "run", "--rm", "--network", "none", "--entrypoint", "cat", userRef, "/etc/os-release")`, wrap as `read os-release: %w`; `f, err := Detect(out)` returned as is; pass `f` to `writeProvisionContext`; return `f.Name`. `manager.build`: take the family, wrap `ErrUnsupported` in `ErrInvalid`, `fmt.Fprintf(log, "family: %s\n", family)`; `imaged` is `true` on both new errors, since `<Tag>:user` exists. Update the `build` doc comment and `Build`'s.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race ./image ./manager`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add image/builder.go image/builder_test.go manager
git commit -m "feat(image): detect the family from the image's os-release"
```

---

### Task 7: the AlmaLinux example and the docs

**Files:**
- Create: `examples/almalinux/hvm.yaml`, `examples/almalinux/Dockerfile.hvm`, `examples/almalinux/hello.service`, `examples/almalinux/hvm.secrets.yaml`, `examples/almalinux/.gitignore`, `examples/almalinux/.dockerignore`
- Modify: `examples/ubuntu/Dockerfile.hvm:1-5`, `README.md:15-16,312,939,943-947`, `README.md` smoke checks after 42, the create section where it describes the provisioning layer, `docs/INSTALL.md:104-106`, `CLAUDE.md:30,45`, `docs/ROADMAP.md` status table and before `### 5: later`, `docs/superpowers/specs/2026-10-12-phase2a-hvmd-core-design.md:87`, `docs/superpowers/specs/2026-10-15-phase5b-labelled-snapshots-design.md:33,173`
- Test: `scripts` and `TestRelease` stat the examples? Run `go test -short ./...` to be sure nothing packs by name.

- [ ] **Step 1: The example**

Copy `examples/ubuntu/` to `examples/almalinux/`. `hvm.yaml`: `name: alma`, comments unchanged. `Dockerfile.hvm`: header comment says a Debian, Ubuntu or RHEL-family base; `FROM almalinux:9`; `RUN dnf install -y curl git python3 && dnf clean all`; the rest as the ubuntu one. `hello.service` unchanged (`/usr/bin/python3` exists on Alma). The ubuntu `Dockerfile.hvm` header names the families too.

- [ ] **Step 2: README**

Requirements: "Workspaces boot Debian, Ubuntu and RHEL-family images (AlmaLinux, Rocky Linux, RHEL, CentOS Stream 9 and later)." Line 312 and 939: "Debian, Ubuntu and RHEL give each user a group of its own." Known limitations entry replaced by: the family list with "RHEL 8 and CentOS Stream 8 are refused: their `sshd_config` lacks the `Include /etc/ssh/sshd_config.d/` line the drop-in needs, and the build fails with `hvm: sshd_config lacks Include /etc/ssh/sshd_config.d`"; "other distributions fail with `hvm: unsupported base image: <id>; supported families: debian, rhel` before the provisioning layer builds"; "Fedora is detected as RHEL-family and untested"; "the guest's address, gateway and netmask arrive on the kernel command line, so a Dockerfile that installs and enables NetworkManager, ifupdown or another network manager may take `eth0` over and drop them; leave `eth0` alone". Smoke checks 43 to 50 as the spec's Documentation section lists them, in the list's style.

- [ ] **Step 3: INSTALL, CLAUDE, ROADMAP, spec amendments**

`docs/INSTALL.md` after line 106: "A kernel of your own needs `CONFIG_IP_PNP` and `CONFIG_SECURITY_SELINUX_BOOTPARAM`: hvmd puts the guest's address and `selinux=0` on the command line." `CLAUDE.md:30`: after "the image's `USER` resolved to a name", add "the family, debian or rhel, detected from the image's `/etc/os-release` in `image.Detect`"; `CLAUDE.md:45`: "Guest images are Debian or RHEL family; the guest's address comes from the kernel command line, not a network manager;". `docs/ROADMAP.md`: a status row `| 6a | Provisioning families: RHEL guests, address from the kernel | Done <date> |` and a `### 6a: provisioning families` section before `### 5: later` in the style of 5b's, with the deferred minor "drop `Addr` and `Gateway` from `wire.Identity` at the next protocol bump". Phase 2a spec line 87: append "Amended in 6a: `GuestIdentity` carries hostname and DNS only; the address and gateway go on the kernel command line as `ip=`, see 2026-10-16-phase6a-provisioning-families-design.md." Phase 5b spec line 33: append "Amended in 6a: the networkd file is no longer among them; the kernel configures `eth0` from `ip=`." Line 173: append "Amended in 6a: the agent no longer reloads networkd and the bus wait is gone; the identity is the four other files."

- [ ] **Step 4: Verify**

Run: `go build ./... && go vet ./... && test -z "$(gofmt -l .)" && go test -race -short ./... && grep -rn "phase 1 supports\|Debian and Ubuntu only\|Debian/Ubuntu images only" --include=*.go --include=*.md --include=*.sh . | grep -v docs/superpowers`
Expected: PASS and the grep prints nothing.

- [ ] **Step 5: Commit**

```bash
git add examples README.md docs CLAUDE.md
git commit -m "docs: phase 6a, families, the almalinux example, address from the kernel"
```

---

### Task 8: the smoke checks on the host

**Files:** none; `docs/ROADMAP.md` status date if it was left as a placeholder.

- [ ] **Step 1: Install and re-create the standard workspace**

`sudo scripts/install.sh`, then `hvm rm demo` if present and `GITHUB_TOKEN=x hvm create -f examples/ubuntu/hvm.yaml`.

- [ ] **Step 2: Run the ubuntu checks**

README smoke checks 1 to 42 as they stand, the clone check among them. Expected: all pass; `hvm logs demo` shows `IP-Config: Complete` and no networkd unit started.

- [ ] **Step 3: Run checks 43 to 50**

As written in Task 7. Expected: all pass. Before `hvm create` of the alpine Dockerfile, note `docker image ls` so the "no provisioning image" check has a baseline.

- [ ] **Step 4: Record**

Fill the roadmap's date, commit as `docs: roadmap, 6a done`, then finish the branch per `superpowers:finishing-a-development-branch`: fast-forward merge into `main`.
