# HVM architecture proposal

Oct 12, 2026 · Dmitry

> Markdown export of the Claude Doc at https://claude.ai/code/artifact/a3afab50-97e7-4763-b2c1-eb201edf459b (revision 12). The architecture diagram is redrawn in Mermaid.

## In short

Keep the design: Dockerfile plus YAML, a library, hvmd, and a CLI tunnelling over the host's sshd is the same shape E2B, Slicer, Flintlock and Docker contexts converged on. Six changes make it hold up.

1. **Authorize per user at the hvmd socket** with `SO_PEERCRED`. Otherwise "SSH access = hvmd access" means every user is root on the host.
2. **Add a guest agent** (`hvm-agent`) over vsock for exec, files, ports, secrets and shutdown. hvmd is the only thing that talks to VMs.
3. **Build the Dockerfile with BuildKit, then add an HVM provisioning layer** (systemd, agent, networking) and flatten to ext4. Ship HVM's own kernel.
4. **Split each workspace into a rebuildable root disk and a persistent data disk**, so rebuilding the image never loses work. Firecracker cannot share host folders, so code lives in the VM.
5. **Run each VM as its own systemd unit with the jailer**, so hvmd can restart or upgrade without killing workspaces.
6. **Use the system `ssh` with one multiplexed tunnel per command**, not one SSH connection per request as Docker does.

Decided so far: shared multi-user hosts, Go, and long-lived workspaces. The remaining open decisions are at the end.

## What you proposed

Your design has a workspace definition and three components, with SSH access to a host doubling as access to its daemon.

- **Workspace definition:** a `Dockerfile.hvm` in Dockerfile syntax (`FROM ubuntu:24.04`, `RUN ...`) that builds the workspace, plus a YAML file for the workspace name, secrets and other settings.
- **Manager library:** primitives that make creating and managing Firecracker microVMs easier.
- **hvmd:** a daemon built on the library that exposes a JSON REST API.
- **CLI:** keeps its own config of servers you can add and switch between, like Docker contexts, and reaches hvmd through the host's existing sshd. No extra SSH server is deployed.

The overall shape is sound, and the rest of this doc mostly sharpens it rather than replacing it. The main changes are about what sits *between* the pieces: how images become bootable disks, what runs inside the guest, and how the SSH tunnel authorizes users.

## How comparable tools do it

Every serious tool in this space converged on the same shape: an OCI image flattened to an ext4 disk, a kernel supplied by the tool, a small agent in the guest over vsock, and a host daemon owning networking and state. Nobody uses the image's own kernel, and nobody relies on Firecracker for image management, because Firecracker explicitly does none.

| Tool | Image to disk | Guest side | Status (Oct 2026) | Lesson for HVM |
| --- | --- | --- | --- | --- |
| [E2B](https://github.com/e2b-dev/infra) | Pull image, inject agent and systemd units, extract to ext4; every build step cached as a layer; host grows the disk | `envd` agent started early by systemd; fixed 6.1 kernel | Very active | Closest pipeline to Dockerfile.hvm. Distro-aware provisioning step after the user's build |
| [Slicer](https://blog.alexellis.io/slicer-bare-metal-preview/) | Kernel and rootfs as OCI images; per-VM cloned disk sized by `storage_size`; users extend with a Dockerfile | systemd and sshd preinstalled; first boot runs a bash `userdata` script, deliberately not cloud-init | Preview, proprietary | Closest UX: YAML config plus a daemon with a REST API |
| [Flintlock](https://github.com/liquidmetal-dev/flintlock) | Kernel, initrd and volumes as OCI images via containerd | cloud-init metadata; optional vsock agent since v0.11 | Active, v0.11.0 (Jul 2026) | Good model for the daemon API: declarative spec, gRPC, Firecracker and Cloud Hypervisor backends |
| [fly.io](https://fly.io/blog/docker-without-docker/) | containerd devmapper snapshots on an LVM thin pool, one per VM | Rust init on a second disk reads a `run.json` (IP, env, mounts, entrypoint) | Production | `run.json` is a ready model for per-VM boot config |
| [Weaveworks Ignite](https://github.com/weaveworks/ignite) | Docker export to tar, extract into ext4, devmapper snapshot per VM | Base images add systemd and sshd; `ignite ssh` | Archived Dec 2023 | Nearly HVM's UX. Don't size the disk to exactly the image |
| [firecracker-containerd](https://github.com/firecracker-microvm/firecracker-containerd) | Container images as extra block devices on a fixed guest OS | Agent runs runc inside the VM, over vsock | Alive, low activity | Wrong model for HVM (container inside VM), but shows the attach-every-drive-before-boot pattern |
| [Kata Containers](https://github.com/kata-containers/kata-containers) | Fixed guest image; with Firecracker requires devmapper since there is no virtio-fs | `kata-agent` over vsock | Very active, 4.2.0 | Container isolation, not persistent workspaces. TC-redirect networking applies directly |
| [Docker contexts](https://docs.docker.com/engine/manage-resources/contexts/), [Podman remote](https://docs.podman.io/en/latest/markdown/podman-system-connection-add.1.html) | n/a | n/a | Mature | Two proven ways to tunnel a CLI to a daemon over sshd; both have sharp edges, covered below |

Incus is a useful negative data point: running OCI images as VMs is an open issue there ([#1360](https://github.com/lxc/incus/issues/1360)) that the maintainer calls "quite the huge one", which suggests HVM is aiming at a real gap. CodeSandbox and devcontainer tools like DevPod and Codespaces all run a container *inside* a VM rather than booting the image as the VM.

## Review of each piece

### Dockerfile.hvm and the YAML file: keep both, but treat the Dockerfile as a plain Dockerfile

The split is right: the Dockerfile says what is *in* the workspace, the YAML says how it *runs* (CPU, memory, disk, secrets, ports). Three changes make it work for VMs.

- **Build with BuildKit, then provision.** Build the user's Dockerfile unchanged with BuildKit, then apply an HVM-owned provisioning layer: systemd, the guest agent, a serial getty, network config, an empty `/etc/machine-id`, and first-boot SSH host key generation. A stock `ubuntu:24.04` image cannot boot as a VM on its own. E2B does exactly this, and it means users never write VM plumbing.
- **No special syntax.** If `Dockerfile.hvm` is just a Dockerfile, users can reuse existing ones and editors highlight it. Let the YAML point at it (`build: { dockerfile: ./Dockerfile }`), defaulting to `Dockerfile.hvm`. HVM-published base images (`hvm/ubuntu:24.04` with systemd preinstalled) make builds faster but stay optional.
- **Secrets never enter the image.** Build-time secrets use BuildKit `--mount=type=secret`. Runtime secrets are delivered at boot by the agent into a tmpfs or as environment, never written to the root disk. The YAML references secrets by name and source (env, file, password manager), never inline values.

Optionally, HVM can later import `devcontainer.json`: its `build.dockerfile`, `postCreateCommand`, `forwardPorts` and `remoteUser` map cleanly. It cannot replace the YAML, because it has no place for VM concerns like vCPUs, disk size, kernel or egress policy.

### Manager library: right idea, but make it several small packages and own the Firecracker client

- Firecracker's official Go SDK has had no tagged release since v1.0.0 in 2022, and there is no official Rust SDK. Firecracker ships a Swagger spec, so generate a thin client from it and pin it to the Firecracker version HVM ships.
- "Create a microVM" is the easy 10%. The hard parts are image-to-disk, copy-on-write disks, tap and NAT setup, jailer setup, and cleanup after crashes. Give each its own package (`vmm`, `image`, `storage`, `network`, `guest`) so they can be tested alone and reused.
- Use the **jailer** for every VM from day one. Firecracker's docs say production should start Firecracker only through it, with a unique uid/gid per VM.

### hvmd: right idea; make VMs outlive the daemon and design streaming up front

- **VMs must survive an hvmd restart or upgrade.** If Firecracker processes are hvmd's children, restarting hvmd kills every workspace. Launch each VM as its own systemd unit (or reparent it) and have hvmd reconcile from its state store on startup. *Inferred, not from a source; Flintlock and E2B are structured this way.*
- **JSON REST is fine for control**, but a workspace tool lives on streams: exec with a PTY, console, logs, port forwarding and SSH. Plan an upgrade-to-raw-stream endpoint (Docker's `101 UPGRADED` pattern) with explicit frames for stdin close, terminal resize and exit code. Kubernetes added those frames late and had to change protocol.
- **Listen only on a Unix socket**, version the API (`/v1`), and publish an OpenAPI spec so the CLI client is generated.

### CLI and SSH transport: the right call, with two fixes

Using the host's sshd is what Docker, libvirt and Podman all do, and it gives you keys, bastions, certificates and `known_hosts` for free. Two things need fixing.

- **"SSH access = hvmd access" silently means root.** If the socket is group-owned, every group member is effectively root on the host (Docker [says so](https://docs.docker.com/engine/install/linux-postinstall/) about its own group). Instead, hvmd reads the caller's uid with `SO_PEERCRED` on every request: users see and manage only their own workspaces, and an `hvm-admin` group gets host-level operations. This works through the SSH tunnel because sshd's child runs as the logged-in user. Incus's `incus-user` daemon is the precedent.
- **One SSH handshake per CLI command, not per HTTP request.** Docker spawns a new `ssh` process per connection, which costs seconds per command and trips sshd's `MaxStartups` under Compose. Open one tunnel per CLI invocation and multiplex inside it (yamux or HTTP/2).

Recommended mechanics: run the system `ssh` binary with `ssh -T host hvmd dial-stdio`. The system binary honours the user's `~/.ssh/config`, ProxyJump, agents like 1Password, and FIDO keys. Compose v1 dropped its embedded SSH library for exactly this reason. Keep an embedded Go SSH client as an opt-in fallback for Windows machines without a usable OpenSSH.

## Proposed architecture

Keep your three components and the SSH model. Add a guest agent as a fourth piece, put an authorization check at the hvmd socket, and make hvmd the only thing that talks to VMs.

```mermaid
flowchart LR
    subgraph laptop["Laptop"]
        cli["hvm CLI<br/>contexts = named hosts<br/>uses your ssh config"]
    end
    subgraph host["Host: Linux with KVM"]
        sshd["sshd (already there)<br/>authenticates you as usual<br/>keys, bastions, known_hosts"]
        dial["hvmd dial-stdio<br/>runs as you, not setuid<br/>pipes into the hvmd socket"]
        hvmd["hvmd (root daemon)<br/>Unix socket only; checks the caller uid with SO_PEERCRED<br/>JSON REST for control, upgraded streams for exec, ports, ssh<br/>State store; re-adopts running VMs after a restart<br/>Library: image (BuildKit to ext4), storage, network, vmm"]
        vm1["Workspace VM<br/>jailed Firecracker, own uid<br/>systemd + hvm-agent on vsock<br/>root disk + data disk"]
        vm2["Workspace VM<br/>its own systemd unit<br/>survives hvmd restarts<br/>reached only through hvmd"]
    end
    cli -- ssh --> sshd --> dial --> hvmd
    hvmd -- "vsock, tap and NAT" --> vm1
    hvmd -- "vsock, tap and NAT" --> vm2
```

A command flows left to right and down: the CLI opens one SSH session per command, sshd runs `hvmd dial-stdio` as you, and hvmd checks your uid before acting. `hvm ssh` and port forwarding ride the same tunnel as streams, so users never need TCP forwarding on the host or direct VM addresses.

**What each piece owns:**

- **CLI (`hvm`):** contexts, `hvm.yaml` parsing, sending the build context, and a `ProxyCommand` helper so plain `ssh` and editor remote-SSH reach a workspace through hvmd.
- **hvmd:** the API, authorization, state, image builds and cache, per-VM networking, and VM lifecycle as separate systemd units it re-adopts after a restart.
- **Library:** `vmm` (generated Firecracker client, jailer, process lifecycle), `image` (BuildKit build, provisioning layer, ext4), `storage` (copy-on-write root disks, data disks, offline resize), `network` (tap, nftables NAT, egress), `guest` (agent protocol).
- **hvm-agent (new):** a small static binary in every guest, started by systemd, talking to hvmd over vsock. It handles exec with a PTY, file copy, port forwarding, secrets delivery, readiness and clean shutdown. E2B (`envd`), Kata (`kata-agent`) and Apple (`vminitd`) all use this pattern, and it avoids depending on sshd or network config inside the guest.
- **Per-VM boot config:** a small read-only config disk with IP, hostname, SSH keys and env, modelled on fly.io's `run.json`. This is faster than cloud-init, which Slicer avoided for boot speed.

## Pitfalls to design around

Most of these come from Firecracker being a minimal VMM built for serverless, not long-lived dev machines. Each one is cheap to plan for now and expensive to retrofit.

| Area | Pitfall | What to do |
| --- | --- | --- |
| Files | No virtio-fs or 9p, and it is [not on the roadmap](https://github.com/firecracker-microvm/firecracker/issues/1180). You cannot mount a host folder into the workspace. | Code lives inside the VM on a data disk. Sync with git, `hvm cp`, or an agent-based sync. Decide this early: it shapes the whole UX. |
| Disks | Device hotplug is developer preview (v1.16+, needs PCI). Resizing a mounted root disk is unsafe. | Attach every disk before boot. Resize offline: stop, `truncate`, `e2fsck`, `resize2fs`, start. |
| Disks | Sizing the root disk to the image leaves no room to work (Ignite's mistake). | Split disks: a rebuildable root disk from the image, plus a persistent data disk for `/home` and code. Rebuilding the image then never touches user work. |
| Image | Layers must be applied with whiteouts, ownership and file capabilities intact. Hand-rolled tar extraction gets this wrong. | Let BuildKit or containerd flatten, then `mkfs.ext4 -d` into a sparse file. No mount or root needed. |
| Kernel | Images carry no usable kernel, and HVM's kernel has no matching modules, so `modprobe` fails inside. | Ship HVM's own kernel built from Firecracker's guest configs (6.1 or 6.18). Build in what users need, including what Docker-in-VM needs (nf_tables, bridge, overlayfs). |
| Shutdown | On x86, `poweroff` in the guest leaves the Firecracker process running. | Boot with `reboot=k`. `hvm stop` sends CtrlAltDel, waits, then kills. |
| Network | Firecracker gives only a TAP device and does no filtering. Tap names are capped at 15 bytes. | hvmd creates tap and nftables NAT per VM with generated short names, and owns an egress policy. Expose ports through hvmd streams, not host ports. |
| Access | vsock has no host-side access control: any host process can reach any VM's vsock port. | Only hvmd connects to guest vsock. Users reach VMs through hvmd, which checks ownership. |
| Identity | Copying one disk to many VMs copies machine-id and SSH host keys. | Empty `/etc/machine-id` in the image, host keys generated on first boot, and hvmd records each VM's host key to write `known_hosts` entries. |
| Clock | Guest clocks drift, especially after pause or restore. | chrony with the KVM PTP clock (`/dev/ptp0`), as Firecracker's FAQ recommends. |
| Snapshots | Restore requires identical hardware and software, network connections may drop, and restoring one snapshot twice duplicates random state. | Treat snapshots as same-host suspend and resume only, and leave them for a later phase. Amended in 5b: labelled snapshots also keep copies of a workspace's disks on the same host, without memory, to clone new workspaces from and restore stopped ones to; a clone boots cold and shares its source's host key and machine-id; see 2026-10-15-phase5b-labelled-snapshots-design.md. |
| Limits | Max 32 vCPUs, no GPU, no USB, no live migration. | State these as non-goals. If GPU workspaces matter, that points to Cloud Hypervisor instead. |
| Upgrades | Each Firecracker binary reads one snapshot format version; guest kernels have support windows. | Pin the Firecracker version per host, record it per VM, and upgrade deliberately. |

## Suggested build order

Build from the inside out, so each phase ends with something you can actually use. The riskiest part is the image-to-bootable-disk pipeline, so it comes first.

1. **Boot a Dockerfile.** A library spike plus a throwaway command: Dockerfile in, BuildKit build, provisioning layer, ext4 disk, HVM kernel, jailed Firecracker, shell over the serial console. Done when `FROM ubuntu:24.04` boots in a few seconds with systemd and networking.
2. **hvmd on one host.** State store, VM lifecycle as systemd units, reconcile on restart, tap and NAT, the guest agent over vsock, and a local CLI over the Unix socket. Done when `hvm create`, `start`, `stop`, `rm` and `exec` work and VMs survive an hvmd restart.
   Split on 2026-10-12 into **2a** (daemon, SQLite state, systemd units with re-adoption, owner from `SO_PEERCRED`, local CLI; design in `2026-10-12-phase2a-hvmd-core-design.md`) and **2b** (the vsock guest agent and `exec`; design in `2026-10-13-phase2b-guest-agent-exec-design.md`). Phase 1 was completed the same day.
3. **Remote contexts.** `hvmd dial-stdio`, `hvm context add/use`, one multiplexed tunnel per command, and `SO_PEERCRED` authorization. Done when the CLI on a laptop drives a remote host with no extra setup beyond SSH.
4. **Workspace UX.** `hvm ssh` through a `ProxyCommand` stream, port forwarding, secrets delivery, the separate data disk, rebuild-without-losing-work, and offline disk resize. Done when it is pleasant to work in daily.
5. **Later.** Suspend and resume via snapshots, egress policies, `devcontainer.json` import, prebuilt base images, and multi-host scheduling if ever needed.

## Decisions only you can make

Decided on 2026-10-12: hosts are shared by several users, HVM is written in Go, and workspaces are long-lived. The remaining rows still have a recommendation you can accept or override.

| Decision | Options | Recommendation | Why |
| --- | --- | --- | --- |
| Who uses a host? | One person per host, or several users sharing hosts | Design for several users, build for one first | Per-uid authorization is cheap if the API carries an owner from day one, and painful to add later |
| Language | Go or Rust | Go | containerd, BuildKit, Go's SSH library, yamux, nftables libraries, Flintlock and E2B are all Go. Rust has no official Firecracker SDK either |
| How long do workspaces live? | Long-lived pets with persistent data, or disposable rebuilt each session | Long-lived, with root disk and data disk split | Fits "workspace". The split still gives clean rebuilds |
| Guest init | systemd, or a minimal custom init like fly.io's | systemd | Users expect services, cron, sshd and Docker inside. Costs about a second of boot |
| Where code lives | Inside the VM only, or synced from the laptop | Inside the VM, reached by `hvm ssh` and editor remote-SSH | Firecracker cannot share host folders, so sync is a big separate feature |
| Where images are built | On the host by hvmd, or on the laptop and pushed | On the host | Keeps the laptop thin and the cache next to the VMs |
| File names | `Dockerfile.hvm` plus a YAML, or YAML pointing at any Dockerfile | YAML (`hvm.yaml`) pointing at a Dockerfile, default `Dockerfile.hvm` | Reuses existing Dockerfiles and editor support |
| Hosts without Firecracker | Firecracker only, or room for Cloud Hypervisor later | Firecracker only, behind a small `vmm` interface | Keeps the door open for GPU or virtio-fs needs without paying for it now |

## Sources and confidence

Firecracker facts were checked against the repository's docs, Swagger spec and CHANGELOG on 2026-10-12 (latest release [v1.17.0](https://github.com/firecracker-microvm/firecracker/releases/tag/v1.17.0), 2026-09-10). Transport claims were checked against Docker, Podman, libvirt, Incus and OpenSSH source or docs. Statements marked *inferred* in this doc, the build order, and the recommendations in the decisions table are my judgment, not sourced facts. Not verified: DevPod's current maintenance, and whether `mkfs.ext4 -d` from a tarball preserves every xattr.

- Firecracker: [design](https://github.com/firecracker-microvm/firecracker/blob/main/docs/design.md), [jailer](https://github.com/firecracker-microvm/firecracker/blob/main/docs/jailer.md), [production host setup](https://github.com/firecracker-microvm/firecracker/blob/main/docs/prod-host-setup.md), [network setup](https://github.com/firecracker-microvm/firecracker/blob/main/docs/network-setup.md), [snapshots](https://github.com/firecracker-microvm/firecracker/blob/main/docs/snapshotting/snapshot-support.md), [device hotplug](https://github.com/firecracker-microvm/firecracker/blob/main/docs/device-hotplug.md), [kernel policy](https://github.com/firecracker-microvm/firecracker/blob/main/docs/kernel-policy.md), [rootfs and kernel setup](https://github.com/firecracker-microvm/firecracker/blob/main/docs/rootfs-and-kernel-setup.md), [patch-block](https://github.com/firecracker-microvm/firecracker/blob/main/docs/api_requests/patch-block.md), [Swagger spec](https://github.com/firecracker-microvm/firecracker/blob/main/src/firecracker/swagger/firecracker.yaml), [FAQ](https://github.com/firecracker-microvm/firecracker/blob/main/FAQ.md), [virtio-fs issue #1180](https://github.com/firecracker-microvm/firecracker/issues/1180)
- Firecracker clients: [firecracker-go-sdk releases](https://github.com/firecracker-microvm/firecracker-go-sdk/releases), [tc-redirect-tap](https://github.com/awslabs/tc-redirect-tap)
- Comparable tools: [E2B architecture](https://github.com/e2b-dev/infra/blob/main/docs/ARCHITECTURE.md), [Slicer preview](https://blog.alexellis.io/slicer-bare-metal-preview/), [Flintlock](https://github.com/liquidmetal-dev/flintlock), [fly.io: Docker without Docker](https://fly.io/blog/docker-without-docker/), [fly.io init-snapshot](https://github.com/superfly/init-snapshot), [Ignite](https://github.com/weaveworks/ignite), [firecracker-containerd architecture](https://github.com/firecracker-microvm/firecracker-containerd/blob/main/docs/architecture.md), [Kata with Firecracker](https://github.com/kata-containers/kata-containers/blob/main/docs/how-to/how-to-use-kata-containers-with-firecracker.md), [Incus OCI-as-VM issue](https://github.com/lxc/incus/issues/1360), [Apple Containerization](https://github.com/apple/containerization)
- Image building: [OCI layer spec (whiteouts)](https://github.com/opencontainers/image-spec/blob/main/layer.md), [mke2fs(8)](https://manpages.opensuse.org/Tumbleweed/e2fsprogs/mke2fs.8.en.html), [BuildKit tar exporter](https://docs.docker.com/build/exporters/local-tar/), [devcontainer spec](https://containers.dev/implementors/spec/)
- Transport: [Docker connhelper source](https://github.com/docker/cli/tree/master/cli/connhelper), [Docker socket protection](https://docs.docker.com/engine/security/protect-access/), [Docker group is root](https://docs.docker.com/engine/install/linux-postinstall/), [Compose MaxStartups issue](https://github.com/docker/compose/issues/10117), [Podman remote](https://github.com/containers/podman/blob/main/docs/tutorials/remote_client.md), [libvirt URIs](https://libvirt.org/uri.html), [Incus security](https://linuxcontainers.org/incus/docs/main/explanation/security/), [sshd_config(5)](https://man.openbsd.org/sshd_config), [OpenSSH 9.4 release notes](https://www.openssh.org/txt/release-9.4), [systemd-ssh-generator(8)](https://man.archlinux.org/man/systemd-ssh-generator.8.en), [Kubernetes WebSocket transition](https://kubernetes.io/blog/2024/08/20/websockets-transition/), [Win32-OpenSSH scope](https://github.com/PowerShell/Win32-OpenSSH/wiki/Project-Scope)
