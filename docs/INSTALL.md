# HVM installation manual

This manual covers the version at commit `7fff135` (phase 4a complete: build,
run, `hvm exec`, `hvm ssh`, remote contexts). It installs `hvmd`, the root
daemon, on one Linux host, and the `hvm` command on that host and optionally
on your laptop. The [README](../README.md) describes how to use HVM once it
is installed; this manual stops at a working first workspace.

Workspaces made with this version are disposable: re-creating one discards
everything inside it. Keep your work in git until the durable data disk
arrives (roadmap phase 4b).

## 1. Host requirements

Hardware and kernel:

- x86_64 with hardware virtualisation and `/dev/kvm` present. On a cloud VM
  that means nested virtualisation enabled. Check with `ls -l /dev/kvm`.
- cgroup v2 (the default on Debian 11+, Ubuntu 22.04+ and Fedora). Check with
  `stat -fc %T /sys/fs/cgroup`, which prints `cgroup2fs`.
- systemd as init.
- Root access: the install and the daemon run as root.

Software on the host:

| Need | Debian 13 package | Used for |
| --- | --- | --- |
| Docker with buildx | `docker.io docker-buildx` | building workspace images |
| nftables | `nftables` | guest NAT and isolation (`ip hvm` table) |
| iptables | `iptables` | the two `DOCKER-USER` rules when Docker is present |
| iproute2 | `iproute2` | tap devices |
| GNU tar | `tar` | extracting the image into the root disk |
| mke2fs | `e2fsprogs` | the ext4 root disk |
| Go 1.24 or newer | `golang-go` | building hvmd, hvm and hvm-agent |
| git, curl | `git curl ca-certificates` | the repository and the download scripts |

On Debian 13 (trixie), the host this version was developed on:

```sh
sudo apt-get install -y docker.io docker-buildx nftables iptables iproute2 \
    tar e2fsprogs golang-go git curl ca-certificates
sudo systemctl enable --now docker
```

On Ubuntu 24.04, `golang-go` is 1.22; install Go 1.24 from
[go.dev/dl](https://go.dev/dl/) instead and put it on root's PATH, since the
install script runs `go build` as root.

Confirm the buildx default builder works before going on:

```sh
sudo docker buildx ls        # a "default" builder with the docker driver
```

Guest images must be Debian or Ubuntu based, with an `sshd_config` that
includes `/etc/ssh/sshd_config.d` (Debian 11+ and Ubuntu 20.04+ do). Other
distributions fail the build with a message saying so.

Networking facts to know before installing on a shared host:

- Guests get addresses in `172.16.0.0/16` (`172.16.0.2/30`, `172.16.0.6/30`,
  and so on) and reach the internet through NAT. If that range is in use on
  the host's network, it will conflict; the range is not configurable in
  this version.
- hvmd sets `net.ipv4.ip_forward=1` at start and creates an nftables table
  `ip hvm`. Both touch only `hvm*` interfaces, and an existing chain is never
  rewritten.
- uids and gids 10000 to 26383 are reserved for the jailed VMs. Do not give
  them to users.

## 2. Get the source

```sh
git clone https://github.com/kenaucly/hvm.git
cd hvm
git checkout 7fff135      # or the tag or commit you intend to install
```

Everything below runs from the repository root.

## 3. Install Firecracker and the guest kernel

```sh
sudo scripts/fetch-firecracker.sh
sudo scripts/fetch-kernel.sh
```

The first downloads Firecracker and the jailer v1.17.0 from the GitHub
release, verifies the published SHA-256, and installs them as
`/opt/hvm/bin/firecracker` and `/opt/hvm/bin/jailer`. It prints the
Firecracker version on success.

The second downloads the newest Firecracker CI guest kernel (6.18 or newer)
to `/opt/hvm/vmlinux` and prints the version it chose. It refuses an older
kernel.

Both are safe to re-run; they replace what is there.

## 4. Build and install hvmd

```sh
sudo scripts/install.sh
```

The script:

1. builds `hvmd`, `hvm` and a static `hvm-agent`, stamped with
   `git describe`, and installs nothing unless all three build;
2. installs them into `/opt/hvm/bin` and links `/usr/local/bin/hvm`;
3. installs `contrib/hvmd.service` as `/etc/systemd/system/hvmd.service`;
4. runs `systemctl daemon-reload`, enables the unit, and restarts it.

It ends with `hvmd <version> installed`. The unit starts after
`network-online.target` and `docker.service`, restarts on failure, and owns
`/run/hvm`, where the socket lives.

Verify:

```sh
systemctl status hvmd          # active (running)
hvm version                    # hvm, hvmd, firecracker and kernel lines
ls -l /run/hvm/hvmd.sock       # srw-rw-rw- root root
```

Every local user may talk to the socket; hvmd identifies the caller by uid
and shows each user only their own workspaces. No group membership is
needed.

If the unit fails, read `journalctl -u hvmd`. The two refusals seen at start
are a missing agent (`agent binary: ...`, the install was incomplete) and a
Firecracker that does not run (`firecracker version: ...`, step 3 did not
finish). A missing `/dev/kvm` shows up later, as a failed `hvm start`.

## 5. First workspace

As any user, from the repository root:

```sh
hvm create -f examples/ubuntu/hvm.yaml   # builds ubuntu:24.04 with a hello service; the build streams
hvm start demo                           # returns when the agent and the guest's sshd answer, under 30 s
hvm exec demo -- id                      # uid=0(root) ...
hvm ssh demo                             # a root shell in the guest; exit to leave
curl http://172.16.0.2:8080/             # hello from hvm (from the host only)
hvm stop demo
```

The first build pulls `ubuntu:24.04` and installs `openssh-server` into it,
so it takes a minute or two; later builds are cached. `hvm ls` shows the
state and address, `hvm logs -f demo` the serial console, and
`hvm inspect demo` everything as JSON, including `last_error` when a start
failed.

To open a shell from an editor, add the ssh stanza once:

```sh
hvm ssh-config demo >> ~/.ssh/config
ssh demo.default.hvm
```

and point the editor's remote-SSH feature at `demo.default.hvm`.

## 6. Daemon configuration

`hvmd` takes its settings as flags, all optional:

| Flag | Default | Meaning |
| --- | --- | --- |
| `--socket` | `/run/hvm/hvmd.sock` | the API socket |
| `--data-dir` | `/var/lib/hvm` | database, keys, root disks, logs |
| `--kernel` | `/opt/hvm/vmlinux` | guest kernel |
| `--firecracker`, `--jailer` | under `/opt/hvm/bin` | the binaries from step 3 |
| `--agent` | `/opt/hvm/bin/hvm-agent` | the guest agent baked into every image |
| `--poll-interval` | `2s` | how often running VMs are checked |
| `--max-context` | 1 GiB | build context size limit |
| `--max-workspaces`, `--max-vcpus`, `--max-memory-mib`, `--max-disk-gib` | unlimited | per-user quotas, counting stopped workspaces too |
| `--max-sessions` | 32 | open exec and ssh sessions per user; 0 for unlimited |

To change them, override the unit's command line with a drop-in rather than
editing the installed unit file, which the next `install.sh` replaces:

```sh
sudo systemctl edit hvmd
```

```ini
[Service]
ExecStart=
ExecStart=/opt/hvm/bin/hvmd --max-workspaces 4 --max-memory-mib 8192
```

then `sudo systemctl restart hvmd`. Restarting hvmd does not touch running
workspaces; they are separate systemd units (`hvm-vm-<id>.service`) and are
re-adopted when hvmd comes back.

Resource defaults per workspace (2 vCPUs, 2048 MiB, 10 GiB disk) are set in
each workspace's `hvm.yaml` under `resources`, not on the daemon.

## 7. The `hvm` command on a laptop

The daemon is driven over ssh from any machine with the `hvm` binary and an
ssh client. Build the client for the laptop from the repository root, at the
same commit as the host:

```sh
GOOS=darwin GOARCH=arm64 go build -o hvm ./cmd/hvm    # Apple silicon
GOOS=linux  GOARCH=amd64 go build -o hvm ./cmd/hvm    # a Linux laptop
```

Copy it onto the laptop's PATH, then, with an ssh login on the host that
works without prompting:

```sh
hvm context add box ssh://me@box      # add --user NAME to log into guests as NAME
hvm context use box
hvm ls
```

Every `hvm` command now runs against the host's hvmd through the system
`ssh`, using the laptop's `~/.ssh/config`, keys and agent; `hvm ssh` and
`hvm ssh-config` work the same way. Contexts live in
`~/.config/hvm/contexts.yaml`. To avoid one ssh handshake per command, let
ssh reuse the connection:

```
Host box
    ControlMaster auto
    ControlPath ~/.ssh/cm-%C
    ControlPersist 10m
```

`hvm` must be on sshd's PATH on the host, which the `/usr/local/bin` link
from step 4 ensures. A laptop binary older than the host's hvmd is refused;
rebuild it after every host upgrade.

## 8. Upgrading

```sh
cd hvm && git pull          # or checkout the new commit
sudo scripts/install.sh
```

Then rebuild any laptop clients (step 7). Running workspaces keep running
across the restart, with the agent they were built with; an agent upgrade
reaches a workspace only when it is re-created (rebuild in place is a 4b
feature).

Workspaces created by a version before this one (phase 4a-2) have no ssh
host key and will not start after the upgrade: `hvm start` fails at once
with `wrong workspace state: workspace has no host key; re-create it`.
Remove them with `hvm rm --force NAME` and create them again. A pre-4a
workspace that was running during the upgrade stays `running`, but every exec
fails with `guest unreachable: protocol 1 not supported` until it is stopped.

Firecracker and the kernel are upgraded by re-running the two fetch scripts;
restart hvmd afterwards, and restart workspaces to boot them on the new
kernel.

## 9. Uninstalling

As root:

```sh
hvm ls                                             # root sees every user's workspaces, with OWNER
hvm rm --force --owner UID NAME                    # for each one; --force stops it first
systemctl disable --now hvmd
rm /etc/systemd/system/hvmd.service && systemctl daemon-reload
rm -rf /opt/hvm /usr/local/bin/hvm /var/lib/hvm /srv/jailer/firecracker
nft delete table ip hvm
iptables -D DOCKER-USER -i hvm+ -j ACCEPT
iptables -D DOCKER-USER -o hvm+ -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
docker image ls 'hvm/*/*' -q | xargs -r docker image rm   # catches leftovers; hvm rm removes its own image
```

`hvm rm` already removes each workspace's Docker image, root disk and tap
device, so the last line normally finds nothing. `net.ipv4.ip_forward`
stays at 1 until reboot or `sysctl -w net.ipv4.ip_forward=0`. Users'
`~/.config/hvm/` directories (contexts, cached ssh keys and `known_hosts`)
are theirs to delete.

## 10. Troubleshooting

- **`hvm create` fails with a Docker error.** Run `sudo docker buildx ls`;
  the build uses the `default` builder with the docker driver. hvmd runs as
  root, so the root user's Docker must work, not only yours.
- **`hvm start` fails with `agent: sshd did not answer within 30s`.** The
  image's sshd never came up. `hvm logs demo` shows the boot; a custom image
  that masks or removes `ssh.service` cannot be used with `hvm ssh`.
- **`hvm start` fails with `workspace has no host key; re-create it`.** The
  workspace predates this version. See Upgrading.
- **The guest has no internet.** Check `nft list table ip hvm` exists,
  `sysctl net.ipv4.ip_forward` is 1, and that the host's own firewall does
  not drop forwarded traffic from `hvm*` interfaces before the `ip hvm`
  table sees it. With Docker installed, the two `DOCKER-USER` rules must be
  at the top of that chain.
- **`hvm` from the laptop says `hvm is not installed on box`.** The host's
  sshd PATH lacks `/usr/local/bin`, or step 4 was not run on that host.
- **`ssh exited with status 255`.** Plain `ssh me@box` does not work
  non-interactively; fix the ssh setup first, then retry.
- **A guest `reboot` stops the workspace.** By design in this version; start
  it again with `hvm start`.

The daemon's log is `journalctl -u hvmd`; each VM's unit is
`hvm-vm-<id>.service` (`hvm inspect NAME` shows the id), its console
`/var/lib/hvm/vms/<id>/console.log` and its Firecracker log beside it after
the VM stops.
