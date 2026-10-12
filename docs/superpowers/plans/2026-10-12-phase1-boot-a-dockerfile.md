# HVM Phase 1: Boot a Dockerfile — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A throwaway `hvm-spike up` command that takes an `hvm.yaml` plus a Dockerfile, builds it, turns it into an ext4 root disk, and boots it as a jailed Firecracker microVM with systemd, networking and a root shell on the serial console.

**Architecture:** The reusable library packages (`spec`, `image`, `storage`, `network`, `vmm`) are the start of HVM's manager library; `cmd/hvm-spike` is glue that phase 2's `hvmd` replaces. Every host-side command (`docker`, `tar`, `mkfs.ext4`, `ip`, `nft`, `iptables`) goes through one `run.Runner` interface, so all packages are unit-testable without root or KVM. Only the final end-to-end check needs a KVM host.

**Tech Stack:** Go 1.24, stdlib plus `gopkg.in/yaml.v3` and `golang.org/x/term`; Firecracker and jailer v1.17.0; Docker with BuildKit (`docker buildx`, default builder); e2fsprogs; iproute2; nftables.

**Spec:** `docs/superpowers/specs/2026-10-12-hvm-architecture.md` (exported from the Claude Doc "HVM architecture proposal", https://claude.ai/code/artifact/a3afab50-97e7-4763-b2c1-eb201edf459b). This plan implements its "Suggested build order" step 1. Everything an implementer needs from the spec is copied into Global Constraints below.

## Global Constraints

- Module path: `github.com/kenaucly/hvm` (change it if the repository lives elsewhere).
- Go 1.24 or newer. Non-stdlib dependencies are limited to `gopkg.in/yaml.v3` and `golang.org/x/term`.
- Firecracker and jailer: release **v1.17.0**, x86_64 first. aarch64 boot args are handled but untested in phase 1.
- Guest kernel: the newest `vmlinux-*` from Firecracker's CI artifacts bucket (expected 6.18.x, supported until at least 2028-06-01). Do not use 6.1: its minimum support ended 2026-09-02.
- Host: Linux with `/dev/kvm`, cgroup v2, and root for the spike. Tools: `docker` with buildx, `mkfs.ext4`, GNU `tar`, `ip`, `nft`, plus `iptables` only when Docker is installed.
- Every VM runs through the jailer, never bare Firecracker. API socket inside the jail: `/run/firecracker.socket`.
- Guest network: `172.16.0.0/16`, one `/30` per VM, host side `.1`, guest side `.2`. Tap names `hvm<index>`, always 15 bytes or fewer.
- Per-VM uid and gid: `10000 + index`.
- Kernel boot args (x86_64): `console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda rw`. aarch64 prefixes `keep_bootcon `.
- Guest init is systemd. Phase 1 supports Debian and Ubuntu base images only.
- Decided by Dmitry: hosts are multi-user, Go, long-lived workspaces. Phase 1 builds none of the multi-user parts, but nothing may assume a single user (no global singletons keyed only by workspace name outside `cmd/hvm-spike`).
- Out of scope for phase 1: hvmd, the REST API, the SSH transport, the guest agent, the data disk, authorization, and snapshots.

## Review Focus

1. **Docker is installed on the host** (it is required for builds). Docker sets the iptables FORWARD policy to DROP, so the guest silently has no internet. Expected: `network.AllowForwardThroughDocker` adds `DOCKER-USER` accept rules for `hvm+` interfaces. Test: Task 4, `TestAllowForwardThroughDocker*`.
2. **A previous run crashed or was killed with `kill -9`.** The tap device, nft table and jail directory are left behind. Expected: the next run succeeds without manual cleanup. Tests: Task 4 `TestSetupTearsDownFirst`, Task 6 `TestPrepareJailReplacesStaleJail`.
3. **The Dockerfile starts from a non-Debian image**, for example `alpine`. Expected: the build fails with `hvm: phase 1 supports Debian/Ubuntu images only (found alpine)`, not an obscure `apt-get: not found`. Test: Task 2, `TestProvisionDockerfileGuardsDistro`.
4. **The image is bigger than `disk_gib`.** Expected: a clear `storage.ErrDiskTooSmall` naming both sizes before `mkfs.ext4` runs. Test: Task 3, `TestMakeExt4RejectsTooSmallDisk`.
5. **`hvm.yaml` has a typo in a key or an invalid name** (`memory_mb`, `My_Workspace`). Expected: a load error naming the key or field, not silently applied defaults. Test: Task 1, `TestLoadRejectsUnknownKey` and `TestValidateRejects`.

---

### Task 1: Workspace spec (`hvm.yaml`)

**Files:**
- Create: `go.mod`, `spec/spec.go`
- Test: `spec/spec_test.go`, `spec/testdata/minimal/hvm.yaml`, `spec/testdata/unknown-key/hvm.yaml`

**Interfaces:**
- Produces:
  ```go
  type Workspace struct {
      Name      string    `yaml:"name"`
      Build     Build     `yaml:"build"`
      Resources Resources `yaml:"resources"`
      Network   Network   `yaml:"network"`
  }
  type Build struct {
      Context    string `yaml:"context"`    // absolute after Load
      Dockerfile string `yaml:"dockerfile"` // absolute after Load
  }
  type Resources struct {
      VCPUs     int `yaml:"vcpus"`
      MemoryMiB int `yaml:"memory_mib"`
      DiskGiB   int `yaml:"disk_gib"`
  }
  type Network struct {
      DNS []string `yaml:"dns"`
  }
  func Load(path string) (*Workspace, error)
  func (w *Workspace) Validate() error
  ```
- Defaults applied by `Load`: `build.context` = `.`, `build.dockerfile` = `Dockerfile.hvm`, `vcpus` = 2, `memory_mib` = 2048, `disk_gib` = 10, `dns` = `["1.1.1.1"]`. Relative paths resolve against the directory holding `hvm.yaml`, and the Dockerfile path resolves against the context.
- Validation rules: name matches `^[a-z][a-z0-9-]{0,30}$`; `vcpus` 1–32; `memory_mib` ≥ 256; `disk_gib` 1–1024; every DNS entry parses with `netip.ParseAddr`. Unknown keys are rejected (`yaml.Decoder.KnownFields(true)`).

- [ ] **Step 1: Write the failing tests**

```go
func TestLoadDefaults(t *testing.T) {
    w, err := Load("testdata/minimal/hvm.yaml") // contains only: name: demo
    require.NoError(t, err)
    dir, _ := filepath.Abs("testdata/minimal")
    assert.Equal(t, "demo", w.Name)
    assert.Equal(t, dir, w.Build.Context)
    assert.Equal(t, filepath.Join(dir, "Dockerfile.hvm"), w.Build.Dockerfile)
    assert.Equal(t, Resources{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10}, w.Resources)
    assert.Equal(t, []string{"1.1.1.1"}, w.Network.DNS)
}

func TestLoadRejectsUnknownKey(t *testing.T) {
    _, err := Load("testdata/unknown-key/hvm.yaml") // name: demo, resources: {memory_mb: 512}
    require.ErrorContains(t, err, "memory_mb")
}

func TestValidateRejects(t *testing.T) {
    base := func() Workspace { return Workspace{Name: "demo", Resources: Resources{2, 2048, 10}, Network: Network{DNS: []string{"1.1.1.1"}}} }
    cases := map[string]func(*Workspace){
        "uppercase name":  func(w *Workspace) { w.Name = "My_Workspace" },
        "32-char name":    func(w *Workspace) { w.Name = "a" + strings.Repeat("b", 31) },
        "zero vcpus":      func(w *Workspace) { w.Resources.VCPUs = 0 },
        "33 vcpus":        func(w *Workspace) { w.Resources.VCPUs = 33 },
        "128 MiB memory":  func(w *Workspace) { w.Resources.MemoryMiB = 128 },
        "zero disk":       func(w *Workspace) { w.Resources.DiskGiB = 0 },
        "bad dns":         func(w *Workspace) { w.Network.DNS = []string{"dns.google"} },
    }
    for name, mutate := range cases {
        t.Run(name, func(t *testing.T) { w := base(); mutate(&w); assert.Error(t, w.Validate()) })
    }
}
```

Use `github.com/stretchr/testify` in tests only (test dependency, not shipped).

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./spec/...`
Expected: FAIL, `undefined: Load`

- [ ] **Step 3: Implement `Load` and `Validate` in `spec/spec.go`**

Each validation error names the field, for example `resources.vcpus: must be 1-32, got 33`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./spec/...`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add go.mod go.sum spec/
git commit -m "feat(spec): load and validate hvm.yaml"
```

---

### Task 2: Command runner and image build

**Files:**
- Create: `internal/run/run.go`, `image/provision.go`, `image/builder.go`, `image/assets/autologin.conf`
- Test: `internal/run/run_test.go`, `image/provision_test.go`, `image/builder_test.go`

**Interfaces:**
- Produces (`internal/run`):
  ```go
  type Runner interface {
      Run(ctx context.Context, name string, args ...string) error
  }
  type Exec struct{ Stdout io.Writer } // error includes the last 4 KiB of stderr
  type Fake struct {
      Calls []string         // each entry: name and args joined by single spaces
      Fail  map[string]error // a call fails if its joined string has this key as a prefix
  }
  ```
- Produces (`image`):
  ```go
  func ProvisionDockerfile(baseRef string) string
  type BuildRequest struct {
      ContextDir string // absolute
      Dockerfile string // absolute
      Tag        string // e.g. "hvm-build/demo"
      OutputTar  string // absolute path of the flattened rootfs tarball
  }
  type DockerBuildx struct {
      Run     run.Runner
      WorkDir string // scratch dir for the generated provisioning context
  }
  func (b DockerBuildx) Build(ctx context.Context, req BuildRequest) error
  ```

The provisioning Dockerfile is exact copy:

```dockerfile
FROM {{baseRef}}
RUN . /etc/os-release && case " $ID $ID_LIKE " in *" debian "*|*" ubuntu "*) ;; *) echo "hvm: phase 1 supports Debian/Ubuntu images only (found $ID)" >&2; exit 1;; esac \
 && apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends systemd systemd-sysv udev dbus iproute2 iputils-ping ca-certificates \
 && rm -rf /var/lib/apt/lists/* \
 && systemctl enable systemd-networkd \
 && mkdir -p /etc/systemd/system/serial-getty@ttyS0.service.d
COPY autologin.conf /etc/systemd/system/serial-getty@ttyS0.service.d/autologin.conf
```

`image/assets/autologin.conf` is exact copy, embedded with `//go:embed`:

```ini
[Service]
ExecStart=
ExecStart=-/sbin/agetty --autologin root --noclear --keep-baud 115200,57600,38400,9600 %I $TERM
```

`Build` runs exactly two commands, in this order:
1. `docker buildx build --builder default --load -t <Tag>:user -f <Dockerfile> <ContextDir>`
2. `docker buildx build --builder default --output type=tar,dest=<OutputTar> <WorkDir>/provision`

The `default` builder uses the docker driver, which is what lets step 2's `FROM` see the image step 1 loaded. Before step 2, `Build` writes `<WorkDir>/provision/Dockerfile` (from `ProvisionDockerfile("<Tag>:user")`) and `<WorkDir>/provision/autologin.conf`.

- [ ] **Step 1: Write the failing tests**

```go
func TestFakeRecordsAndFails(t *testing.T) {
    f := &run.Fake{Fail: map[string]error{"ip link del": errors.New("Cannot find device")}}
    require.NoError(t, f.Run(ctx, "ip", "addr", "add", "x"))
    require.Error(t, f.Run(ctx, "ip", "link", "del", "hvm0"))
    assert.Equal(t, []string{"ip addr add x", "ip link del hvm0"}, f.Calls)
}

func TestProvisionDockerfileGuardsDistro(t *testing.T) {
    df := image.ProvisionDockerfile("hvm-build/demo:user")
    assert.True(t, strings.HasPrefix(df, "FROM hvm-build/demo:user\n"))
    assert.Contains(t, df, `hvm: phase 1 supports Debian/Ubuntu images only (found $ID)`)
    assert.Contains(t, df, "systemctl enable systemd-networkd")
}

func TestBuildRunsUserThenProvisionStage(t *testing.T) {
    f := &run.Fake{}
    work := t.TempDir()
    b := image.DockerBuildx{Run: f, WorkDir: work}
    req := image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/Dockerfile.hvm", Tag: "hvm-build/demo", OutputTar: "/out/rootfs.tar"}
    require.NoError(t, b.Build(ctx, req))
    assert.Equal(t, []string{
        "docker buildx build --builder default --load -t hvm-build/demo:user -f /src/Dockerfile.hvm /src",
        "docker buildx build --builder default --output type=tar,dest=/out/rootfs.tar " + filepath.Join(work, "provision"),
    }, f.Calls)
    assert.FileExists(t, filepath.Join(work, "provision", "Dockerfile"))
    assert.FileExists(t, filepath.Join(work, "provision", "autologin.conf"))
}

func TestBuildStopsWhenUserStageFails(t *testing.T) {
    f := &run.Fake{Fail: map[string]error{"docker buildx build --builder default --load": errors.New("boom")}}
    err := image.DockerBuildx{Run: f, WorkDir: t.TempDir()}.Build(ctx, image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"})
    require.ErrorContains(t, err, "boom")
    assert.Len(t, f.Calls, 1)
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/run/... ./image/...`
Expected: FAIL, undefined symbols

- [ ] **Step 3: Implement `run.Exec`, `run.Fake`, `ProvisionDockerfile` and `DockerBuildx.Build`**

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/run/... ./image/...`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/run image
git commit -m "feat(image): build Dockerfile and HVM provisioning layer with buildx"
```

---

### Task 3: Root disk (`storage`)

**Files:**
- Create: `storage/finalize.go`, `storage/ext4.go`
- Test: `storage/finalize_test.go`, `storage/ext4_test.go`

**Interfaces:**
- Consumes: `run.Runner` (Task 2).
- Produces:
  ```go
  type GuestIdentity struct {
      Hostname string
      Addr     netip.Prefix // guest address with /30, e.g. 172.16.0.2/30
      Gateway  netip.Addr   // e.g. 172.16.0.1
      DNS      []string
  }
  var ErrDiskTooSmall = errors.New("disk too small for image")
  func ExtractTar(ctx context.Context, r run.Runner, tarPath, destDir string) error
  func Finalize(rootDir string, id GuestIdentity) error
  func MakeExt4(ctx context.Context, r run.Runner, rootDir, outPath string, sizeBytes int64) error
  ```

`Finalize` exists because BuildKit bind-mounts `/etc/hosts` and `/etc/resolv.conf` during `RUN`, so a Dockerfile cannot set them. It writes these files into the extracted tree, replacing any symlink at those paths:

| Path | Content |
| --- | --- |
| `/etc/hostname` | `<Hostname>\n` |
| `/etc/hosts` | `127.0.0.1 localhost\n127.0.1.1 <Hostname>\n` |
| `/etc/resolv.conf` | one `nameserver <ip>` line per DNS entry |
| `/etc/machine-id` | empty file, mode 0444 (systemd fills it on first boot) |
| `/etc/systemd/network/10-eth0.network` | `[Match]\nName=eth0\n\n[Network]\nAddress=<Addr>\nGateway=<Gateway>\n` plus one `DNS=<ip>` line per entry |

`ExtractTar` runs exactly `tar --numeric-owner --xattrs --xattrs-include=* -xpf <tarPath> -C <destDir>`, which needs root to keep ownership and file capabilities.

Note for phase 2: e2fsprogs 1.47.1 and newer accept a tar archive as the `-d` argument of `mkfs.ext4`, which would remove the extraction step and its root requirement. Phase 1 keeps the extract-then-populate path because `Finalize` must edit the tree and the spec has not verified that the tar path preserves every xattr. Record the outcome of a quick check (`setcap` a file, `mkfs.ext4 -d <tar>`, inspect with `debugfs -R "ea_list <path>"`) in the README if time allows.

`MakeExt4`:
- sums regular file sizes under `rootDir` and returns an error wrapping `ErrDiskTooSmall` with both sizes in MiB when the sum exceeds 85% of `sizeBytes`;
- creates `outPath` sparse with `os.Truncate`;
- runs exactly `mkfs.ext4 -F -q -L hvm-root -E root_owner=0:0 -d <rootDir> <outPath>`.

- [ ] **Step 1: Write the failing tests**

```go
func TestFinalizeWritesGuestIdentity(t *testing.T) {
    root := t.TempDir()
    os.MkdirAll(filepath.Join(root, "etc"), 0o755)
    os.Symlink("../run/systemd/resolve/stub-resolv.conf", filepath.Join(root, "etc/resolv.conf"))
    id := GuestIdentity{Hostname: "demo", Addr: netip.MustParsePrefix("172.16.0.2/30"), Gateway: netip.MustParseAddr("172.16.0.1"), DNS: []string{"1.1.1.1", "9.9.9.9"}}
    require.NoError(t, Finalize(root, id))
    assertFile(t, root, "etc/hostname", "demo\n")
    assertFile(t, root, "etc/resolv.conf", "nameserver 1.1.1.1\nnameserver 9.9.9.9\n")
    assertFile(t, root, "etc/machine-id", "")
    assertFile(t, root, "etc/systemd/network/10-eth0.network",
        "[Match]\nName=eth0\n\n[Network]\nAddress=172.16.0.2/30\nGateway=172.16.0.1\nDNS=1.1.1.1\nDNS=9.9.9.9\n")
    fi, _ := os.Lstat(filepath.Join(root, "etc/resolv.conf"))
    assert.True(t, fi.Mode().IsRegular())
}

func TestMakeExt4RejectsTooSmallDisk(t *testing.T) {
    root := t.TempDir()
    os.WriteFile(filepath.Join(root, "big"), make([]byte, 900<<10), 0o644) // 900 KiB
    f := &run.Fake{}
    err := MakeExt4(ctx, f, root, filepath.Join(t.TempDir(), "r.ext4"), 1<<20) // 1 MiB
    require.ErrorIs(t, err, ErrDiskTooSmall)
    assert.Empty(t, f.Calls)
}

func TestMakeExt4Command(t *testing.T) {
    f := &run.Fake{}
    out := filepath.Join(t.TempDir(), "r.ext4")
    require.NoError(t, MakeExt4(ctx, f, "/tmp/root", out, 64<<20)) // 64 MiB: a sparse file this small works on tmpfs and quota-limited CI runners
    assert.Equal(t, []string{"mkfs.ext4 -F -q -L hvm-root -E root_owner=0:0 -d /tmp/root " + out}, f.Calls)
    fi, _ := os.Stat(out)
    assert.EqualValues(t, 64<<20, fi.Size())
}

func TestMakeExt4Real(t *testing.T) {
    if os.Geteuid() != 0 { t.Skip("needs root") }
    if _, err := exec.LookPath("mkfs.ext4"); err != nil { t.Skip("needs mkfs.ext4") }
    // build a tiny tree, MakeExt4 at 64 MiB with run.Exec{}, then `e2fsck -fn <out>` exits 0
}
```

Note: `"/tmp/root"` does not exist in `TestMakeExt4Command`; a missing root dir sums to 0 bytes, which is fine because only the fake runs.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./storage/...`
Expected: FAIL, undefined symbols

- [ ] **Step 3: Implement `ExtractTar`, `Finalize` and `MakeExt4`**

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./storage/... && sudo -E go test ./storage/... -run Real -v`
Expected: PASS. The `Real` test passes as root and is skipped otherwise.

- [ ] **Step 5: Commit**

```bash
git add storage
git commit -m "feat(storage): finalize guest identity and build sparse ext4 root disk"
```

---

### Task 4: Host networking (`network`)

**Files:**
- Create: `network/plan.go`, `network/setup.go`
- Test: `network/plan_test.go`, `network/setup_test.go`

**Interfaces:**
- Consumes: `run.Runner` (Task 2).
- Produces:
  ```go
  type Plan struct {
      Index     int
      Tap       string       // "hvm<Index>"
      HostAddr  netip.Prefix // base + 4*Index + 1, /30
      GuestAddr netip.Prefix // base + 4*Index + 2, /30
      Gateway   netip.Addr   // HostAddr.Addr()
      MAC       string       // "06:00:" + the 4 guest IPv4 bytes as uppercase hex, colon-separated
  }
  func PlanFor(index int) (Plan, error) // valid index 0..16383
  func Setup(ctx context.Context, r run.Runner, p Plan, ownerUID int) error
  func Teardown(ctx context.Context, r run.Runner, p Plan) error
  func EnsureNAT(ctx context.Context, r run.Runner) error
  func AllowForwardThroughDocker(ctx context.Context, r run.Runner) error
  ```

Exact commands:
- `Teardown`: `ip link del <Tap>`. A "Cannot find device" error counts as success.
- `Setup`: calls `Teardown` first, then
  1. `ip tuntap add dev <Tap> mode tap user <ownerUID>`
  2. `ip addr add <HostAddr> dev <Tap>`
  3. `ip link set dev <Tap> up`
  4. `sysctl -w net.ipv4.ip_forward=1`
- `EnsureNAT`: if `nft list table ip hvm` succeeds, stop. Otherwise run
  1. `nft add table ip hvm`
  2. `nft add chain ip hvm postrouting { type nat hook postrouting priority 100 ; }`
  3. `nft add rule ip hvm postrouting ip saddr 172.16.0.0/16 oifname != "hvm*" masquerade`
- `AllowForwardThroughDocker`: if `iptables -n -L DOCKER-USER` fails, return nil (no Docker). Otherwise, for each of these two rule specs, run `iptables -C DOCKER-USER <spec>` and, only if that fails, `iptables -I DOCKER-USER <spec>`:
  - `-i hvm+ -j ACCEPT`
  - `-o hvm+ -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT`

- [ ] **Step 1: Write the failing tests**

```go
func TestPlanFor(t *testing.T) {
    p, err := PlanFor(0)
    require.NoError(t, err)
    assert.Equal(t, "hvm0", p.Tap)
    assert.Equal(t, "172.16.0.1/30", p.HostAddr.String())
    assert.Equal(t, "172.16.0.2/30", p.GuestAddr.String())
    assert.Equal(t, "06:00:AC:10:00:02", p.MAC)
    p, _ = PlanFor(1)
    assert.Equal(t, "172.16.0.6/30", p.GuestAddr.String())
    p, _ = PlanFor(16383)
    assert.Equal(t, "172.16.255.253/30", p.HostAddr.String())
    assert.Equal(t, "hvm16383", p.Tap)
    _, err = PlanFor(16384); assert.Error(t, err)
    _, err = PlanFor(-1); assert.Error(t, err)
}

func TestSetupTearsDownFirst(t *testing.T) {
    f := &run.Fake{Fail: map[string]error{"ip link del": errors.New("Cannot find device \"hvm0\"")}}
    p, _ := PlanFor(0)
    require.NoError(t, Setup(ctx, f, p, 10000))
    assert.Equal(t, []string{
        "ip link del hvm0",
        "ip tuntap add dev hvm0 mode tap user 10000",
        "ip addr add 172.16.0.1/30 dev hvm0",
        "ip link set dev hvm0 up",
        "sysctl -w net.ipv4.ip_forward=1",
    }, f.Calls)
}

func TestEnsureNATIsIdempotent(t *testing.T) {
    f := &run.Fake{}
    require.NoError(t, EnsureNAT(ctx, f))
    assert.Equal(t, []string{"nft list table ip hvm"}, f.Calls)
}

func TestAllowForwardThroughDockerSkipsWithoutDocker(t *testing.T) {
    f := &run.Fake{Fail: map[string]error{"iptables -n -L DOCKER-USER": errors.New("No chain")}}
    require.NoError(t, AllowForwardThroughDocker(ctx, f))
    assert.Len(t, f.Calls, 1)
}

func TestAllowForwardThroughDockerInsertsMissingRules(t *testing.T) {
    f := &run.Fake{Fail: map[string]error{"iptables -C DOCKER-USER": errors.New("Bad rule")}}
    require.NoError(t, AllowForwardThroughDocker(ctx, f))
    assert.Contains(t, f.Calls, "iptables -I DOCKER-USER -i hvm+ -j ACCEPT")
    assert.Contains(t, f.Calls, "iptables -I DOCKER-USER -o hvm+ -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT")
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./network/...`
Expected: FAIL, undefined symbols

- [ ] **Step 3: Implement `PlanFor`, `Setup`, `Teardown`, `EnsureNAT` and `AllowForwardThroughDocker`**

Pass the nft chain spec as separate argv words (`{`, `type`, `nat`, ...); no shell is involved.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./network/...`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add network
git commit -m "feat(network): per-VM tap, NAT and Docker forward rules"
```

---

### Task 5: Firecracker API client (`vmm/fcapi`)

**Files:**
- Create: `vmm/fcapi/client.go`
- Test: `vmm/fcapi/client_test.go`

**Interfaces:**
- Produces:
  ```go
  type Client struct{ /* http.Client dialing a unix socket */ }
  func New(socketPath string) *Client
  type MachineConfig struct {
      VCPUCount  int `json:"vcpu_count"`
      MemSizeMiB int `json:"mem_size_mib"`
  }
  type BootSource struct {
      KernelImagePath string `json:"kernel_image_path"`
      BootArgs        string `json:"boot_args"`
  }
  type Drive struct {
      DriveID      string `json:"drive_id"`
      PathOnHost   string `json:"path_on_host"`
      IsRootDevice bool   `json:"is_root_device"`
      IsReadOnly   bool   `json:"is_read_only"`
  }
  type NetworkInterface struct {
      IfaceID     string `json:"iface_id"`
      GuestMAC    string `json:"guest_mac"`
      HostDevName string `json:"host_dev_name"`
  }
  type APIError struct {
      Status       int
      FaultMessage string // from the response body {"fault_message": "..."}
  }
  func (c *Client) WaitReady(ctx context.Context) error // polls GET /version every 10ms until 200 or ctx is done
  func (c *Client) PutMachineConfig(ctx context.Context, m MachineConfig) error       // PUT /machine-config
  func (c *Client) PutBootSource(ctx context.Context, b BootSource) error             // PUT /boot-source
  func (c *Client) PutDrive(ctx context.Context, d Drive) error                        // PUT /drives/{drive_id}
  func (c *Client) PutNetworkInterface(ctx context.Context, n NetworkInterface) error // PUT /network-interfaces/{iface_id}
  func (c *Client) Start(ctx context.Context) error                                    // PUT /actions {"action_type":"InstanceStart"}
  func (c *Client) SendCtrlAltDel(ctx context.Context) error                           // PUT /actions {"action_type":"SendCtrlAltDel"}
  ```

Hand-write these seven calls rather than generating a client: Firecracker's spec is Swagger 2.0, which oapi-codegen does not read, and phase 1 needs only these calls. Phase 2 revisits code generation.

- [ ] **Step 1: Write the failing tests**

Start an `httptest.Server` on a unix listener in `t.TempDir()` that records method, path and body.

```go
func TestPutDrive(t *testing.T) {
    srv, got := newRecorder(t, 204)
    c := New(srv.socket)
    require.NoError(t, c.PutDrive(ctx, Drive{DriveID: "rootfs", PathOnHost: "/rootfs.ext4", IsRootDevice: true}))
    assert.Equal(t, "PUT /drives/rootfs", got.Last().Line())
    assert.JSONEq(t, `{"drive_id":"rootfs","path_on_host":"/rootfs.ext4","is_root_device":true,"is_read_only":false}`, got.Last().Body)
}

func TestStartAndCtrlAltDel(t *testing.T) {
    srv, got := newRecorder(t, 204)
    c := New(srv.socket)
    require.NoError(t, c.Start(ctx))
    require.NoError(t, c.SendCtrlAltDel(ctx))
    assert.JSONEq(t, `{"action_type":"InstanceStart"}`, got.At(0).Body)
    assert.JSONEq(t, `{"action_type":"SendCtrlAltDel"}`, got.At(1).Body)
}

func TestAPIErrorCarriesFaultMessage(t *testing.T) {
    srv, _ := newRecorderBody(t, 400, `{"fault_message":"Invalid kernel path"}`)
    err := New(srv.socket).PutBootSource(ctx, BootSource{KernelImagePath: "/nope"})
    var apiErr *APIError
    require.ErrorAs(t, err, &apiErr)
    assert.Equal(t, 400, apiErr.Status)
    assert.Equal(t, "Invalid kernel path", apiErr.FaultMessage)
}

func TestWaitReadyTimesOutWithoutSocket(t *testing.T) {
    ctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond); defer cancel()
    require.Error(t, New(filepath.Join(t.TempDir(), "missing.sock")).WaitReady(ctx))
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./vmm/fcapi/...`
Expected: FAIL, undefined symbols

- [ ] **Step 3: Implement the client**

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./vmm/fcapi/...`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add vmm/fcapi
git commit -m "feat(vmm): minimal Firecracker API client over unix socket"
```

---

### Task 6: Jailer layout (`vmm`)

**Files:**
- Create: `vmm/jail.go`
- Test: `vmm/jail_test.go`

**Interfaces:**
- Produces:
  ```go
  type JailConfig struct {
      ID             string // the workspace name, already validated by spec
      JailerBin      string
      FirecrackerBin string
      ChrootBase     string // default "/srv/jailer"
      UID, GID       int
      KernelPath     string // on the host
      RootfsPath     string // on the host
  }
  type Jail struct {
      Dir        string // <ChrootBase>/<basename(FirecrackerBin)>/<ID>, removed on cleanup
      Root       string // Dir + "/root"
      SocketPath string // Root + "/run/firecracker.socket"
  }
  const KernelInJail = "/vmlinux"
  const RootfsInJail = "/rootfs.ext4"
  func PrepareJail(cfg JailConfig) (*Jail, error)
  func JailerCommand(cfg JailConfig) *exec.Cmd
  func RemoveJail(j *Jail) error
  ```

`PrepareJail`:
- removes any existing `Dir`, then creates `Root` and `Root/run`;
- hard-links the kernel to `Root/vmlinux` and the rootfs to `Root/rootfs.ext4`, copying instead when the link fails with `EXDEV`;
- chowns `Root/run` and `Root/rootfs.ext4` to `UID:GID` when running as root. It never chowns or chmods the kernel: a hard link shares the inode, so that would change the owner of the shared `/opt/hvm/vmlinux` for every VM. Firecracker only reads the kernel, and `fetch-kernel.sh` installs it mode 0644, which is enough for the jailed uid.

`JailerCommand` args are exactly: `--id <ID> --exec-file <FirecrackerBin> --uid <UID> --gid <GID> --chroot-base-dir <ChrootBase> --cgroup-version 2 -- --api-sock /run/firecracker.socket`.

- [ ] **Step 1: Write the failing tests**

```go
func TestJailerCommandArgs(t *testing.T) {
    cmd := JailerCommand(JailConfig{ID: "demo", JailerBin: "/opt/hvm/jailer", FirecrackerBin: "/opt/hvm/firecracker", ChrootBase: "/srv/jailer", UID: 10000, GID: 10000})
    assert.Equal(t, []string{"/opt/hvm/jailer", "--id", "demo", "--exec-file", "/opt/hvm/firecracker", "--uid", "10000", "--gid", "10000",
        "--chroot-base-dir", "/srv/jailer", "--cgroup-version", "2", "--", "--api-sock", "/run/firecracker.socket"}, cmd.Args)
}

func TestPrepareJailLinksResources(t *testing.T) {
    base, src := t.TempDir(), t.TempDir()
    os.WriteFile(filepath.Join(src, "vmlinux"), []byte("k"), 0o644)
    os.WriteFile(filepath.Join(src, "rootfs.ext4"), []byte("r"), 0o644)
    j, err := PrepareJail(JailConfig{ID: "demo", FirecrackerBin: "/x/firecracker", ChrootBase: base, KernelPath: filepath.Join(src, "vmlinux"), RootfsPath: filepath.Join(src, "rootfs.ext4")})
    require.NoError(t, err)
    assert.Equal(t, filepath.Join(base, "firecracker", "demo", "root"), j.Root)
    assert.Equal(t, filepath.Join(j.Root, "run", "firecracker.socket"), j.SocketPath)
    assert.FileExists(t, filepath.Join(j.Root, "vmlinux"))
    assert.FileExists(t, filepath.Join(j.Root, "rootfs.ext4"))
}

func TestPrepareJailLeavesKernelOwnerAlone(t *testing.T) {
    if os.Geteuid() != 0 { t.Skip("needs root") }
    // kernel in src owned by 0:0 mode 0644; after PrepareJail with UID/GID 10000, os.Stat(src kernel) still reports uid 0,
    // while the rootfs inside the jail reports uid 10000.
}

func TestPrepareJailReplacesStaleJail(t *testing.T) {
    // create <base>/firecracker/demo/root/stale, run PrepareJail, assert "stale" is gone
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./vmm/ -run Jail`
Expected: FAIL, undefined symbols

- [ ] **Step 3: Implement `PrepareJail`, `JailerCommand` and `RemoveJail`**

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./vmm/ -run Jail`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add vmm/jail.go vmm/jail_test.go
git commit -m "feat(vmm): jailer chroot layout and command"
```

---

### Task 7: Machine lifecycle (`vmm`)

**Files:**
- Create: `vmm/machine.go`
- Test: `vmm/machine_test.go`

**Interfaces:**
- Consumes: `fcapi.Client` and its types (Task 5); `JailConfig`, `PrepareJail`, `JailerCommand`, `RemoveJail`, `KernelInJail`, `RootfsInJail` (Task 6).
- Produces:
  ```go
  type MachineConfig struct {
      Jail      JailConfig
      VCPUs     int
      MemoryMiB int
      BootArgs  string
      Tap       string
      MAC       string
  }
  func DefaultBootArgs(goarch string) string
  type Machine struct{ /* cmd *exec.Cmd, api *fcapi.Client, jail *Jail, exited chan struct{} */ }
  func Start(ctx context.Context, cfg MachineConfig, console io.Reader, out io.Writer) (*Machine, error)
  func (m *Machine) Wait() error
  func (m *Machine) Stop(ctx context.Context, grace time.Duration) error
  ```

`DefaultBootArgs("amd64")` returns `console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda rw`; `"arm64"` returns the same with `keep_bootcon ` in front.

`Start` order:
1. `PrepareJail`.
2. Start `JailerCommand` with `Stdin = console`, `Stdout = Stderr = out`. Firecracker's serial console is its stdio.
3. `WaitReady` with a 5 s timeout.
4. Call `configure`.
5. On any failure, kill the process and `RemoveJail` before returning the error.

`configure(ctx, api, cfg)` is unexported but tested. It makes these calls in this order:
1. `PutMachineConfig{VCPUs, MemoryMiB}`
2. `PutBootSource{KernelInJail, BootArgs}`
3. `PutDrive{"rootfs", RootfsInJail, root: true, readOnly: false}`
4. `PutNetworkInterface{"eth0", MAC, Tap}`
5. `Start`

`Stop`:
1. Send `SendCtrlAltDel` and ignore its error, since the guest may already be gone.
2. Wait up to `grace` for the process to exit, then SIGKILL it.
3. Always `RemoveJail`.
4. Safe to call twice.

- [ ] **Step 1: Write the failing tests**

```go
func TestDefaultBootArgs(t *testing.T) {
    assert.Equal(t, "console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda rw", DefaultBootArgs("amd64"))
    assert.Equal(t, "keep_bootcon console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda rw", DefaultBootArgs("arm64"))
}

func TestConfigureOrder(t *testing.T) {
    srv, got := fcapitest.NewRecorder(t, 204) // export the Task 5 recorder from vmm/fcapi/fcapitest
    cfg := MachineConfig{VCPUs: 2, MemoryMiB: 2048, BootArgs: "x", Tap: "hvm0", MAC: "06:00:AC:10:00:02"}
    require.NoError(t, configure(ctx, fcapi.New(srv.Socket), cfg))
    assert.Equal(t, []string{"PUT /machine-config", "PUT /boot-source", "PUT /drives/rootfs", "PUT /network-interfaces/eth0", "PUT /actions"}, got.Lines())
}

func TestStopKillsAfterGrace(t *testing.T) {
    m := newTestMachine(t, exec.Command("sleep", "30")) // fake API answers 204; jail in t.TempDir()
    start := time.Now()
    require.NoError(t, m.Stop(ctx, 100*time.Millisecond))
    assert.Less(t, time.Since(start), 2*time.Second)
    assert.NoDirExists(t, m.jail.Dir)
    require.NoError(t, m.Stop(ctx, 100*time.Millisecond)) // second call is a no-op
}
```

To share the recorder, move Task 5's test recorder into `vmm/fcapi/fcapitest` (exported `NewRecorder`, `Socket`, `Lines()`), and update Task 5's tests to use it.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./vmm/...`
Expected: FAIL, undefined symbols

- [ ] **Step 3: Implement `DefaultBootArgs`, `Start`, `configure`, `Wait` and `Stop`**

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./vmm/...`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add vmm
git commit -m "feat(vmm): start, configure and stop a jailed Firecracker VM"
```

---

### Task 8: `hvm-spike up` and end-to-end boot on a KVM host

**Files:**
- Create: `cmd/hvm-spike/main.go`, `scripts/fetch-firecracker.sh`, `scripts/fetch-kernel.sh`, `examples/ubuntu/hvm.yaml`, `examples/ubuntu/Dockerfile.hvm`, `README.md`

**Interfaces:**
- Consumes: everything above.
- Produces: `hvm-spike up -f <hvm.yaml> --kernel <vmlinux> --firecracker <bin> --jailer <bin> [--workdir /var/lib/hvm-spike] [--index 0]`.

Flow of `up`:
1. Exit unless root.
2. `spec.Load`.
3. `network.PlanFor(index)`.
4. Build into `<workdir>/<name>/rootfs.tar`.
5. `ExtractTar` into `<workdir>/<name>/root`.
6. `Finalize` with the plan's guest address, gateway and DNS.
7. `MakeExt4` into `<workdir>/<name>/rootfs.ext4` at `disk_gib`.
8. Remove `<workdir>/<name>/root` and the tar.
9. `network.Setup` with uid `10000 + index`, then `EnsureNAT`, then `AllowForwardThroughDocker`.
10. Put the terminal in raw mode (`x/term`).
11. `vmm.Start`.

The console reader intercepts **Ctrl-]** (byte `0x1d`) and calls `Stop(ctx, 10*time.Second)`. Every other byte, Ctrl-C included, goes to the guest. SIGINT and SIGTERM to the spike also stop the VM. On every exit path, deferred cleanup runs `Stop`, `network.Teardown` and restores the terminal. Print the elapsed time for build, disk and boot-to-exit to stderr.

Scripts:
- `fetch-firecracker.sh` downloads `firecracker-v1.17.0-$(uname -m).tgz` from `https://github.com/firecracker-microvm/firecracker/releases/download/v1.17.0/` and installs `firecracker` and `jailer` into `/opt/hvm/bin`.
- `fetch-kernel.sh` lists bucket `https://s3.amazonaws.com/spec.ccfc.min` with `?prefix=firecracker-ci/&delimiter=/&list-type=2`, picks the newest prefix matching `firecracker-ci/<YYYYMMDD>-<sha>-<n>/`, then the newest `<prefix>x86_64/vmlinux-X.Y.Z` key (skipping `debug/`), and installs it to `/opt/hvm/vmlinux` mode 0644. It prints the kernel version and fails if the major.minor is below 6.18. Checked 2026-10-12: prefix `20261008-40f3a4819490-0` holds `vmlinux-6.18.51`; the `firecracker-ci/v1.N/` prefixes stop at v1.15 and carry only 5.10 and 6.1.

Example workspace:
- `examples/ubuntu/hvm.yaml`: `name: demo`
- `examples/ubuntu/Dockerfile.hvm`:
  ```dockerfile
  FROM ubuntu:24.04
  RUN apt-get update && apt-get install -y --no-install-recommends curl git && rm -rf /var/lib/apt/lists/*
  ```

- [ ] **Step 1: Implement `cmd/hvm-spike`, the scripts, the example and a short README with the commands below**

- [ ] **Step 2: Unit suite stays green without root**

Run: `go vet ./... && go test ./...`
Expected: PASS, with the `Real` test skipped

- [ ] **Step 3: Install Firecracker and kernel on the KVM host**

Run: `sudo scripts/fetch-firecracker.sh && sudo scripts/fetch-kernel.sh && ls -l /dev/kvm`
Expected: `/opt/hvm/bin/firecracker --version` prints `Firecracker v1.17.0`; kernel version is 6.18 or newer; `/dev/kvm` exists.

- [ ] **Step 4: Boot the example**

Run: `go build -o hvm-spike ./cmd/hvm-spike && sudo ./hvm-spike up -f examples/ubuntu/hvm.yaml --kernel /opt/hvm/vmlinux --firecracker /opt/hvm/bin/firecracker --jailer /opt/hvm/bin/jailer`
Expected: systemd boot messages, then a root shell. Inside the guest:
- `systemctl is-system-running` prints `running`. If it prints `degraded`, list `systemctl --failed`, then mask or fix those units in the provisioning Dockerfile (Task 2) and re-run.
- `hostname` prints `demo`.
- `ip -4 addr show eth0` shows `172.16.0.2/30`.
- `curl -sI https://example.com | head -1` prints an `HTTP/` status line. This is Review Focus 1 when Docker is installed.

On the host while the VM runs: `cat /proc/$(pgrep -f 'firecracker --id demo')/cgroup`. The jailer is given `--cgroup-version 2` and no `--cgroup` settings, so it must not have created or moved into a cgroup of its own. If the jailer failed to start with a cgroup error instead (systemd's "no internal processes" rule on cgroup v2), pass `--parent-cgroup` pointing at a dedicated slice, or launch under `systemd-run --scope`, and record the choice for phase 2.

- [ ] **Step 5: Clean stop**

Press Ctrl-], then run on the host: `ip link show hvm0; sudo ls /srv/jailer/firecracker/demo`
Expected: both report "does not exist" or "No such file", and the spike exits 0.

- [ ] **Step 6: Crash recovery (Review Focus 2)**

Run the Step 4 command, run `sudo pkill -9 hvm-spike` from another terminal while the VM boots, then run the Step 4 command again.
Expected: the second run boots normally with no manual cleanup. A leftover Firecracker process from the killed run may need `sudo pkill -f 'firecracker --id demo'` first; if so, record that as a known phase 2 item: hvmd owns VM processes as systemd units.

- [ ] **Step 7: Non-Debian image (Review Focus 3)**

Run the spike against a copy of the example with `FROM alpine:3.20`.
Expected: the build fails with `hvm: phase 1 supports Debian/Ubuntu images only (found alpine)`.

- [ ] **Step 8: Commit**

```bash
git add cmd scripts examples README.md
git commit -m "feat: hvm-spike boots a Dockerfile as a jailed Firecracker microVM"
```

Phase 1 is done when Steps 4–7 pass on the KVM host and `FROM ubuntu:24.04` reaches a shell within a few seconds of `vmm.Start`. Record the measured boot time in the README.
