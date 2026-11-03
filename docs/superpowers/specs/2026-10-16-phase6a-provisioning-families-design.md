# HVM phase 6a: provisioning families

2026-10-16. A new phase after the snapshot work of phase 5: the provisioning layer becomes a set of compiled-in distro families, RHEL-family images (AlmaLinux first) boot beside Debian and Ubuntu, and the guest takes its address from the kernel command line instead of systemd-networkd. Builds on the phase 1 pipeline as `2026-10-12-phase2a-hvmd-core-design.md` describes it (`image.DockerBuildx.Build`, `storage.Finalize`), `2026-10-15-phase5b-labelled-snapshots-design.md` (the agent applying the identity at every start) and `2026-10-13-phase2b-guest-agent-exec-design.md` (the static agent). It amends the phase 2a and 5b specs where they say networkd.

## Goal

A user's Dockerfile may start `FROM almalinux:9` as well as `FROM ubuntu:24.04`, and adding the next distribution to HVM is one new Go file with its tests, not an edit to a template string. Done when, on a KVM host with Docker: `hvm create -f examples/almalinux/hvm.yaml` builds; `hvm start alma` returns; `hvm exec alma -- cat /etc/os-release` names AlmaLinux; `hvm ssh alma -- true` exits 0; the host reaches the example's hello service at the guest's address; `hvm suspend alma` and `hvm start alma` round-trip; `hvm snapshot take alma clean`, `hvm clone clean alma2` and `hvm start alma2` boot a clone that answers on its own address; `hvm create` of a `FROM alpine` Dockerfile fails with `unsupported base image: alpine; supported families: debian, rhel` before Docker builds anything; the ubuntu example's smoke checks pass unchanged, the clone check among them; and a workspace built before this phase starts without a rebuild.

## Decisions carried in

Decided during design on 2026-10-16:

- **Families are code, not configuration.** Each family is a Go struct literal in its own file under `image`, with its tests. Provisioning recipes on disk that an operator edits, and per-workspace overrides in `hvm.yaml`, were considered and rejected: neither has a user asking for it, and both make a support surface where a recipe can drift from what the agent and hvmd expect. Nothing here blocks the roadmap's prebuilt base images later.
- **A family is data spliced into one common template**, not an interface rendering its own Dockerfile stage. The two families share four fifths of their lines; separate renderers would duplicate them and let one family forget a check the other has.
- **hvmd detects the family before rendering**, by reading `/etc/os-release` from the user's image in a throwaway container, as it already reads a numeric `USER` with `getent`. The shell `case` on `ID` inside the Dockerfile, which is how phase 1 refused other distributions, goes: the error now comes from hvmd before any provisioning context is written, and the Dockerfile never needs to know which family it is for. Detection by the presence of a package manager was rejected: an image that claims a family it is not should fail, not half work.
- **The guest's address comes from the kernel.** The boot command line carries `ip=<addr>::<gateway>:<netmask>::eth0:off`, so the kernel configures `eth0` before init and no family needs a network manager. systemd-networkd is not in RHEL's base repositories, and the alternative, a NetworkManager keyfile for RHEL beside the networkd file for Debian, would have kept networking per family and kept the agent's `networkctl reload` from 5b. The guest kernel `scripts/fetch-kernel.sh` installs has `CONFIG_IP_PNP=y`, checked in its embedded config.
- **`selinux=0` on the command line.** The root disk is made by `mkfs.ext4` from a tarball and carries no SELinux labels; a RHEL image that pulls in `selinux-policy` and boots enforcing over it would deny sshd and the agent. The kernel has `CONFIG_SECURITY_SELINUX_BOOTPARAM=y`, so the parameter is honoured; it is a no-op on Debian.
- **The wire protocol stays 6.** `wire.Identity` keeps its address and gateway on the wire and the new agent ignores them, so a workspace built under 5b boots on the new command line with its old agent writing the same `10-eth0.network` it always did, and networkd in it configuring the address the kernel already set. Bumping to 7 to drop two fields, which would force every workspace through `hvm rebuild`, was rejected; dropping them is parked for the next bump that has a reason. Amended in 6b: the protocol is 7 and `wire.Identity` carries hostname and DNS only; every 6a workspace needs one `hvm rebuild`.
- **The minimal RHEL images are supported** since telling `dnf` from `microdnf` is one `command -v`. RHEL 8 is not: its `sshd_config` lacks the `Include /etc/ssh/sshd_config.d/` line the drop-in needs, and the existing check refuses it with its existing message.

Out of scope: Alpine, SUSE and any family beyond the two; operator-editable recipes; per-workspace provisioning overrides; prebuilt base images; removing systemd-networkd from images that already have it; a new protocol; the other phase 5 items.

## What the user sees

A `Dockerfile.hvm` may start from a Debian, Ubuntu, AlmaLinux, Rocky Linux, RHEL or CentOS Stream image; Fedora is detected too and documented as untested. HVM reads the image's `/etc/os-release`, picks the family from `ID` and then `ID_LIKE`, and adds its provisioning layer: systemd as init, the guest agent, an sshd listening on loopback only with the owner's key and the workspace's host key, and the `profile.d` snippet. The guest's address, gateway and netmask arrive on the kernel command line, so the guest runs no network manager and a Dockerfile need not install one. Everything else about a workspace, `hvm ssh`, `exec`, `forward`, secrets, the data disk, suspend, snapshots, clone and restore, is the same on both families.

- `hvm create` and `hvm rebuild` of an image from another distribution fail with `hvm: unsupported base image: <id>; supported families: debian, rhel` after the user's Dockerfile has built and before the provisioning layer starts. An image with no `/etc/os-release`, such as one `FROM scratch`, fails with `hvm: read os-release: <docker's error>`. Amended in 6a: the refusal wraps `manager.ErrInvalid`, which the CLI renders with its `invalid request: ` prefix, so the user sees `hvm: invalid request: unsupported base image: <id>; supported families: debian, rhel`.
- An image whose `sshd_config` does not include `/etc/ssh/sshd_config.d`, RHEL 8 and CentOS Stream 8 among them, fails as today with `hvm: sshd_config lacks Include /etc/ssh/sshd_config.d`.
- `examples/almalinux/` is a second example workspace, `alma`, mirroring `examples/ubuntu/`: `FROM almalinux:9`, the same hello service on port 8080, the same `hvm.yaml` keys.
- A workspace built before this phase starts without a rebuild and keeps networkd running inside; it loses nothing and gains nothing until its next `hvm rebuild`.

**Limitations, documented.** A Dockerfile that installs and enables NetworkManager, `ifupdown` or another network manager may take `eth0` over and drop the kernel's address; `eth0` is to be left alone. A custom guest kernel needs `CONFIG_IP_PNP` and `CONFIG_SECURITY_SELINUX_BOOTPARAM`. Fedora is detected but not in the smoke checks. RHEL 8 is refused.

## Families (`image`)

```go
// Family is one distribution family the provisioning layer knows how to
// build on. It is data: ProvisionDockerfile splices it into the one
// template.
type Family struct {
	Name    string   // "debian", "rhel"; in errors, docs and the roadmap
	IDs     []string // os-release ID or ID_LIKE tokens that select it
	Install string   // one shell command: install the packages, clean caches
	SSHUnit string   // "ssh" or "sshd": <unit>.socket is disabled, <unit> enabled
	Extras  string   // one shell command run after the common steps; "" for none
}

// families is every family, in the order Detect tries them and the error
// lists them.
var families = []Family{debian, rhel}

// ErrUnsupported is wrapped by the error Detect returns for an os-release
// no family claims.
var ErrUnsupported = errors.New("unsupported base image")

// Detect returns the family for an os-release file: the one whose IDs hold
// ID, else the first whose IDs hold a token of ID_LIKE, in token order.
// Values may be quoted as os-release allows. No match is
// "unsupported base image: <id>; supported families: debian, rhel", with
// <id> the ID or "unknown" when the file has none, wrapping ErrUnsupported.
func Detect(osRelease []byte) (Family, error)
```

`image/debian.go` and `image/rhel.go` hold the two literals and nothing else; `image/family.go` holds the type, the table and `Detect`.

**debian**: `IDs` `debian`, `ubuntu`. `Install` is today's line without networkd:

```sh
apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends systemd systemd-sysv udev dbus iproute2 iputils-ping ca-certificates openssh-server \
 && rm -rf /var/lib/apt/lists/*
```

`SSHUnit` `ssh`, `Extras` empty.

**rhel**: `IDs` `rhel`, `centos`, `fedora`, `almalinux`, `rocky`. AlmaLinux and Rocky carry `ID_LIKE="rhel centos fedora"`, so `ID_LIKE` alone would select them; the explicit IDs make `Detect` hit them directly and keep the list honest. `Install`:

```sh
if command -v dnf >/dev/null 2>&1; then pm=dnf; else pm=microdnf; fi \
 && $pm install -y systemd systemd-udev dbus iproute iputils ca-certificates openssh-server \
 && $pm clean all
```

`SSHUnit` `sshd`. `Extras` `systemctl mask sshd-keygen@rsa.service sshd-keygen@ecdsa.service`: RHEL's `sshd-keygen.target`, wanted by `sshd.service`, would otherwise regenerate the RSA and ECDSA host keys the common steps delete, on every first boot; the `ed25519` instance finds the workspace's key and exits. RHEL 9's `/etc/ssh/sshd_config.d/50-redhat.conf` sorts before `hvm.conf` and sets none of the keys `hvm.conf` sets, and `sshd_config` has its `Include` at the top, so the drop-in works as on Debian.

What needs no field because it holds on both: `agetty` is `/sbin/agetty`; `useradd` gives each user a group of its own, so the README's note on the secrets' group stands; `/var/run` and `/var/lock` are symlinks into `/run`; bash reads `/etc/profile.d/*.sh` for login shells; `systemctl enable` and `mask` work in a build container without systemd running.

## The template (`image/provision.go`)

`ProvisionDockerfile(f Family, baseRef, defaultUser string) string`. The template keeps one skeleton with three splice points beside the two it has:

- `{{install}}`, in the first `RUN`, where the `. /etc/os-release && case ...` and the `apt-get` lines were. The `case` goes entirely.
- `{{sshUnit}}`, in `(systemctl disable {{sshUnit}}.socket 2>/dev/null || true) && systemctl enable {{sshUnit}}`.
- `{{extras}}`, appended to the first `RUN` as ` \` newline ` && <Extras>` when `Extras` is not empty, nothing otherwise.
- `systemctl enable systemd-networkd` is removed.

The `Include` check, the host key cleanup, `authorized_keys.d`, the autologin drop-in, `hvm.conf`, `hvm-secrets.sh`, the keys, the user line, the agent and its unit are unchanged. The assets under `image/assets/` are unchanged.

## The builder (`image/builder.go`)

`Build` returns `(defaultUser, family string, err error)`. Between reading the default user and writing the provisioning context it runs

```
docker run --rm --network none --entrypoint cat <Tag>:user /etc/os-release
```

through the runner, wraps a failure as `read os-release: %w`, and calls `Detect` on the output; `Detect`'s error is returned as is. Both return before `writeProvisionContext`, so a refused image leaves `<Tag>:user` behind, as a failed provisioning build does today, and no `provision/` directory. `writeProvisionContext` takes the family through to `ProvisionDockerfile`. `manager.build` passes `ErrUnsupported` on wrapped in `ErrInvalid`, as it does `storage.ErrSeed`, so the CLI exits 1 with the message; the family name goes to the build log as `family: rhel` and is not stored.

## The command line (`vmm`, `manager`)

`vmm.DefaultBootArgs(goarch string)` becomes

```go
// BootArgs returns the kernel command line for a guest on goarch at addr
// behind gw: the console, reboot and root settings, selinux=0, and an ip=
// parameter that has the kernel configure eth0 with addr's address and
// prefix and gw as the default route before init runs. On arm64 the boot
// console is kept so early output reaches the serial port.
func BootArgs(goarch string, addr netip.Prefix, gw netip.Addr) string
```

rendering, for the first /30,

```
console=ttyS0 reboot=k panic=1 pci=off root=/dev/vda rw selinux=0 ip=172.16.0.2::172.16.0.1:255.255.255.252::eth0:off
```

The `ip=` fields are client, server, gateway, netmask, hostname, device, autoconf; server and hostname are empty, the agent owning the hostname as before. Amended in 6b: Firecracker v1.17.0 appends `pci=off` and `root=/dev/vda rw` itself, so `BootArgs` renders `console=ttyS0 reboot=k panic=1 selinux=0 ip=...`. `manager.Start`'s boot branch passes `plan.GuestAddr` and `plan.Gateway` from the `network.PlanFor` it already calls. The resume branch is untouched: the snapshot carries its command line and the kernel keeps the address in memory. `KernelPath` and the rest of `MachineConfig` are unchanged.

## Build time (`storage`)

`GuestIdentity` loses `Addr` and `Gateway`; `IdentityFiles` renders four files, `etc/hostname`, `etc/hosts`, `etc/resolv.conf` and `etc/machine-id`, and no longer `etc/systemd/network/10-eth0.network`. `Finalize` and `WriteFile` are otherwise unchanged. `manager.build` stops passing the plan to `Finalize` and no longer needs `network.PlanFor` there. Amended in 7g: beside the identity files, the agent's `Setup` writes `/etc/hvm/env`, the image's `ENV` merged with the YAML's `env`, and `/etc/hvm/workdir`, the working directory every exec starts in, root-owned 0644 in a 0755 directory through `storage.WriteFile`, removing either when its content is empty; they are not part of `IdentityFiles`, so `Finalize` never writes them; see 2026-11-03-phase7g-data-hook-env-dns-design.md.

## The agent (`agent`)

`OSIdentifier.Apply` keeps writing the identity files that differ and setting the kernel hostname, and loses the network path: `networkFile`, `reloadOwed`, `systemBusSocket`, `busWait`, `reloadAfterBus`, the `networkctl` field and its `exec.Command("networkctl", "reload")` in `cmd/hvm-agent` go, with their tests, and `Identifier.Apply`'s contract reads "writes the identity files under /etc that differ from what id renders and sets the kernel hostname when it changed". `Setup` no longer waits for the system bus, so the 5b case of a late bus making hvmd resend `Setup` cannot arise from the identity. `wire.Identity` is unchanged, `Protocol` stays 6; the agent passes `Hostname` and `DNS` to `storage.IdentityFiles` and reads nothing else from it. `HVM_WORKSPACE` keeps coming from the `Identifier`'s `Hostname`.

## Error handling

- `unsupported base image: <id>; supported families: debian, rhel`: from `Detect`, wrapping `ErrUnsupported`, wrapped in `manager.ErrInvalid`; the CLI exits 1. `<id>` is the `ID` value with quotes stripped, `unknown` when the file has no `ID`.
- `read os-release: <error>`: `docker run` failed or `cat` did; the Docker output is in the build log as for any other runner failure.
- `build provisioning layer: <error>` for a failing `Install` or `Extras`, as today, with the in-build messages `hvm: sshd_config lacks Include /etc/ssh/sshd_config.d` and `hvm: default user "<u>" does not exist in the image` unchanged. The message `hvm: phase 1 supports Debian/Ubuntu images only` no longer exists.
- A guest kernel without `CONFIG_IP_PNP` boots with no address; `hvm start` still returns, since its sshd probe runs over vsock, and the guest has no network until the user reads the `IP-Config` absence in `hvm logs` and the `INSTALL.md` note. No runtime check is added.

## Security notes

Detection runs `cat` from the user's image in a container with no network, as the `getent` lookup already runs the image's `getent`; both execute the user's own image on the user's behalf and nothing new is trusted. `selinux=0` is a guest kernel setting with no bearing on the host. The family's `Install` and `Extras` are HVM's literals, never user input; `baseRef` and `defaultUser` enter the template as before, the latter shell-quoted.

## Testing

- `image/family_test.go`: `Detect` on os-release samples for Ubuntu 24.04, Debian 12, AlmaLinux 9 full and minimal, Rocky 9, CentOS Stream 9, Fedora, Alpine, one with only `ID_LIKE=debian`, quoted and unquoted values, and an empty file; the error text and `errors.Is(err, ErrUnsupported)`.
- `image/debian_test.go`, `image/rhel_test.go`: `ProvisionDockerfile` with each family contains its `Install`, disables and enables its `SSHUnit`, carries the extras when set and no `case`, no `apt-get` in the rhel rendering, no `dnf` in the debian one, and no `networkd` in either; the common lines are asserted once in `provision_test.go` as today.
- `image/builder_test.go`: the `run.Fake` script gains the `cat` step; the unsupported path returns before any `provision/` directory exists; a failing `cat` is `read os-release`; the family comes back beside the default user.
- `vmm`: `BootArgs` on both arches for a /30, the netmask rendered from the prefix.
- `storage`: `IdentityFiles` is four files; `Finalize` writes no network file.
- `agent`: the reload, bus wait and `networkctl` tests go; the hostname, file and `HVM_WORKSPACE` tests stay.
- `manager`: the start test asserts the `ip=` and `selinux=0` arguments in the boot source the fake Firecracker received; the create test's runner script gains the `cat` step and the unsupported image is `ErrInvalid`.
- End to end, on the KVM host: the smoke checks below, and the ubuntu checks unchanged.

## Documentation

- README: the two "Debian and Ubuntu only" sentences and the known-limitations entry become the family list with RHEL 8 refused and Fedora untested; the NetworkManager note; the create section names the kernel command line; new smoke checks 43 to 50: `hvm create -f examples/almalinux/hvm.yaml` builds and `hvm ls` shows `alma stopped`; `hvm start alma` returns and `hvm exec alma -- cat /etc/os-release` names AlmaLinux; `hvm ssh alma -- true` exits 0; `curl` from the host reaches the hello service at the guest's address; `hvm suspend alma` then `hvm start alma` round-trips and a `sleep` survives; `hvm snapshot take alma clean`, `hvm clone clean alma2`, `hvm start alma2` and `hvm exec alma2 -- ip -4 addr show eth0` show the clone's own address; `hvm create` of a workspace whose Dockerfile is `FROM alpine` prints `hvm: unsupported base image: alpine; supported families: debian, rhel` and `docker image ls` shows no provisioning image for it; a workspace built under 5b starts without a rebuild and `hvm exec` into it works. Amended in 6a: the alpine check prints the message with the CLI's `invalid request: ` prefix, `hvm: invalid request: unsupported base image: alpine; supported families: debian, rhel`.
- `docs/INSTALL.md`: a custom guest kernel needs `CONFIG_IP_PNP` and `CONFIG_SECURITY_SELINUX_BOOTPARAM`.
- `examples/almalinux/`: `hvm.yaml`, `Dockerfile.hvm`, `hello.service`, `hvm.secrets.yaml`, `.gitignore`, the comments of the ubuntu example adapted; the ubuntu example's header comment names the families.
- `CLAUDE.md`: the Create paragraph says the family is detected from `os-release` and the address comes from the kernel command line; the convention line drops "Debian or Ubuntu only" for "Debian and RHEL families".
- `docs/ROADMAP.md`: a row and a section for 6a; the deferred minor, dropping `Addr` and `Gateway` from `wire.Identity` at the next protocol bump.
- Amendments: phase 2a spec, `Finalize` no longer writes the network file and the address comes from `ip=`; phase 5b spec, the agent no longer reloads networkd and the bus wait is gone. The architecture spec does not mention networkd and needs none.

## Execution

A plan in `docs/superpowers/plans/` on a branch off `main`, fast-forwarded back. The order that keeps the tree green at every step: the command line and `storage` first with networkd still enabled in the image, since both configurations agree on the address; then the agent; then the families, the template and the builder; then the example and the docs; then the smoke checks on the host, re-creating `demo` from the ubuntu example and `alma` from the new one.
