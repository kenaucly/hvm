# HVM installation manual

This manual installs `hvmd`, the root daemon, on one Linux host, and the
`hvm` command on that host and optionally on your laptop, and covers the
daemon's configuration, upgrading and uninstalling. The README in the
repository describes how to use HVM once it is installed; this manual stops
at a working first workspace.

Re-creating a workspace discards everything inside it. A workspace whose
`hvm.yaml` declares a `data` disk keeps that disk across `hvm rebuild`, which
is how it takes a changed Dockerfile or a new agent; keep work outside the
data disk in git.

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
| mke2fs, e2fsck, resize2fs | `e2fsprogs` | the ext4 disks and their offline resize |
| Go 1.24 or newer | `golang-go` | building hvmd, hvm and hvm-agent; source build only |
| git, curl | `git curl ca-certificates` | the repository for a source build, and the download scripts |

On Debian 13 (trixie), the host this version was developed on:

```sh
sudo apt-get install -y docker.io docker-buildx nftables iptables iproute2 \
    tar e2fsprogs golang-go git curl ca-certificates
sudo systemctl enable --now docker
```

A release install needs neither Go nor git, so `golang-go` and `git` can be
left out of that line.

For a source build on Ubuntu 24.04, note that `golang-go` is 1.22. Install
Go 1.24 from [go.dev/dl](https://go.dev/dl/) instead and put it on root's
PATH, since the install script runs `go build` as root.

Confirm the buildx default builder works before going on:

```sh
sudo docker buildx ls        # a "default" builder with the docker driver
```

Guest images must be Debian, Ubuntu or RHEL family (AlmaLinux, Rocky Linux,
RHEL, CentOS Stream 9 and later), with an `sshd_config` that includes
`/etc/ssh/sshd_config.d` (Debian 11+, Ubuntu 20.04+ and RHEL 9 do; the
release 8 images, RHEL 8, CentOS Stream 8, AlmaLinux 8 and Rocky Linux 8
among them, do not and are refused). hvmd picks the family from the image's
`/etc/os-release`, and also accepts, untested, any image whose `ID_LIKE`
names one of the families' IDs, `debian`, `ubuntu`, `rhel`, `centos`,
`fedora`, `almalinux` or `rocky`, as Linux Mint, Amazon Linux 2023 and
Oracle Linux do; for other distributions `hvm create` and `hvm rebuild`
both fail with
`hvm: invalid request: unsupported base image: <id>; supported families: debian, rhel`.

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

## 2. Get the source (source build only)

A release install skips this step, since the host archive carries
everything its installer needs.

```sh
git clone https://github.com/kenaucly/hvm.git
cd hvm
git checkout vX.Y.Z       # or the tag or commit you intend to install
```

Everything below runs from the repository root.

## 3. Install Firecracker and the guest kernel (source build only)

The release installer runs these two scripts itself when Firecracker or the
kernel is missing, so a release install skips this step.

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
kernel. A kernel of your own needs `CONFIG_IP_PNP` and
`CONFIG_SECURITY_SELINUX_BOOTPARAM`: hvmd puts the guest's address and
`selinux=0` on the command line.

Both are safe to re-run; they replace what is there.

## 4. Install hvmd

There are two ways in. 4a installs a release without a Go toolchain or a
clone. 4b builds from the clone of step 2, after step 3. Both end in the
same place, checked under Verify below.

### 4a. Install from a release

The repository's Releases page on GitHub carries one host archive per
version, `hvm-vX.Y.Z-linux-amd64.tar.gz`, beside `SHA256SUMS`, the laptop
clients `hvm-cli-vX.Y.Z-<os>-<arch>.tar.gz` and the Claude Code skill
`hvm-skill-vX.Y.Z.tar.gz` of step 7. The repository
is private, so download the two files in a browser signed in to GitHub, or
with a token:

```sh
gh release download vX.Y.Z --repo kenaucly/hvm \
    --pattern 'hvm-v*-linux-amd64.tar.gz' --pattern SHA256SUMS
```

The server itself never needs access to the repository. Check the archive
and copy it to the server:

```sh
sha256sum -c --ignore-missing SHA256SUMS      # hvm-vX.Y.Z-linux-amd64.tar.gz: OK
scp hvm-vX.Y.Z-linux-amd64.tar.gz SHA256SUMS me@box:
```

A Mac without `sha256sum` can skip the first line and run it on the server
after the copy. Then, on the server:

```sh
tar xzf hvm-vX.Y.Z-linux-amd64.tar.gz
cd hvm-vX.Y.Z
sudo ./install.sh --check     # reports every missing prerequisite at once, changes nothing
sudo ./install.sh
```

The archive unpacks to `hvm-vX.Y.Z/`, holding `bin/` with `hvmd`, `hvm` and
`hvm-agent`, the unit `hvmd.service`, the two fetch scripts of step 3,
`install.sh`, this manual as `INSTALL.md` and the Claude Code skill under
`skills/hvm/`, which the installer leaves where it is.

`install.sh` first checks the host and changes nothing until every check
passes. It prints one line per problem, all of them in one run, and exits 1:

- `install: run as root`
- `install: this archive is for x86_64, host is ARCH`
- `install: /dev/kvm not found; enable KVM`
- `install: systemd is required`
- `install: docker with buildx is required`
- `install: missing: nft mke2fs`, listing whichever of `nft`, `ip`,
  `mke2fs`, `tar` and `curl` are not on PATH

`--check` stops after these checks. It prints nothing and exits 0 on a
ready host.

Then the installer copies `hvmd`, `hvm-agent` and `hvm` into `/opt/hvm/bin`
and links `/usr/local/bin/hvm`. It installs `hvmd.service` as
`/etc/systemd/system/hvmd.service`. It runs the archive's
`fetch-firecracker.sh` when `/opt/hvm/bin/firecracker` or
`/opt/hvm/bin/jailer` is missing, and its `fetch-kernel.sh` when
`/opt/hvm/vmlinux` is missing. Those downloads come from Firecracker's
public GitHub release and from Amazon S3, so a first install needs outbound
HTTPS. Last, it reloads systemd, enables the unit and restarts it.

A Firecracker or kernel that is already there is kept, never replaced. The
installer says so instead of fetching:

```
install: keeping /opt/hvm/bin/firecracker; run ./fetch-firecracker.sh to refresh
install: keeping /opt/hvm/vmlinux; run ./fetch-kernel.sh to refresh
```

It ends with `hvmd vX.Y.Z installed`, the version read back from the
installed `hvmd`. The unit starts after `network-online.target` and
`docker.service`, restarts on failure, and owns `/run/hvm`, where the socket
lives.

### 4b. Build and install from source

```sh
sudo scripts/install.sh
```

The script:

1. builds `hvmd`, `hvm` and a static `hvm-agent`, stamped with
   `git describe`, and installs nothing unless all three build;
2. installs them into `/opt/hvm/bin` and links `/usr/local/bin/hvm`;
3. installs `contrib/hvmd.service` as `/etc/systemd/system/hvmd.service`;
4. runs `systemctl daemon-reload`, enables the unit, and restarts it.

It ends with `hvmd <version> installed`. The unit is the same as in 4a.

### Verify

After either way in:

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
Firecracker that does not run (`firecracker version: ...`, the Firecracker
download did not finish). A missing `/dev/kvm` shows up later, as a failed
`hvm start`.

## 5. First workspace

As any user, from the repository root. A release install has no
repository on the host: take `examples/ubuntu` from the release's source
code archive on the same Releases page, copy it to the host, and run the
commands from the directory holding `examples/`.

```sh
export GITHUB_TOKEN=x                    # the example's one secret, read from this variable; any value does
hvm create -f examples/ubuntu/hvm.yaml   # builds ubuntu:24.04 with a hello service; the build streams; without -f, ./hvm.yaml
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

The example declares one secret, `GITHUB_TOKEN`, which its
`hvm.secrets.yaml` reads from the variable of the same name; without the
`export` the create fails with
`hvm: secret GITHUB_TOKEN: variable GITHUB_TOKEN is not set`. The guest finds
the value in `/run/hvm/secrets/GITHUB_TOKEN` and, since the example exports
it, in login shells and `hvm exec`; the README describes secrets.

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
| `--jailer-dir` | `/srv/jailer` | the jailer's chroot base; must be on the same filesystem and mount as `--data-dir`, not mounted `nodev` |
| `--kernel` | `/opt/hvm/vmlinux` | guest kernel |
| `--firecracker`, `--jailer` | under `/opt/hvm/bin` | the binaries fetched in step 3 or by the release installer |
| `--agent` | `/opt/hvm/bin/hvm-agent` | the guest agent baked into every image |
| `--poll-interval` | `2s` | how often running VMs are checked |
| `--max-context` | 1 GiB | build context size limit |
| `--max-workspaces`, `--max-vcpus`, `--max-memory-mib`, `--max-disk-gib` | unlimited | per-user quotas, counting stopped workspaces too |
| `--max-snapshot-gib` | the value of `--max-disk-gib` | GiB of snapshots one user may hold, labelled ones at their disk sizes and suspended workspaces at their memory; 0 for unlimited |
| `--max-sessions` | 32 | open exec, ssh and forward sessions per user; 0 for unlimited |
| `--default-dns` | `1.1.1.1` | the resolvers of a workspace whose `hvm.yaml` names none, a comma-separated list of IP addresses, as `10.0.0.2,10.0.0.3` |
| `--reclaim-below-mib` | `15% of host memory` | squeeze guests' file cache while the host's available memory is below this many MiB; 0 never does |

Each workspace's root and data disks are hard-linked from `--data-dir` into
its jail under `--jailer-dir`, never copied, so the two directories must be
on one filesystem, and on the same mount of it: a bind mount does not do.
That filesystem must not be mounted `nodev`, since the jailer creates
`/dev/kvm` and `/dev/net/tun` in each jail. On a host where the two differ,
`/var` on its own partition for instance, `hvm start` fails with
`prepare jail: rootfs.ext4: jail and disks on different filesystems; put --jailer-dir on the filesystem of --data-dir`
and the workspace is left as it was; set `--jailer-dir` to a directory on the
data directory's filesystem, such as `/var/lib/hvm-jailer`, which hvmd
creates when it next starts a workspace.

Change `--jailer-dir` only with no workspace running: stop them first;
suspended ones are fine, their jail is already gone. hvmd looks for a
running workspace's jail under the new base, so a restart with a changed
`--jailer-dir` kills every running workspace, recording it stopped with
`api socket unreachable`, and leaves its old jail under the previous base,
to be removed by hand.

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
re-adopted when hvmd comes back. A changed `--jailer-dir` is the exception:
stop the workspaces first, as above.

Resource defaults per workspace (2 vCPUs, 2048 MiB, 10 GiB disk) are set in
each workspace's `hvm.yaml` under `resources`, not on the daemon. The DNS
default is the exception: on a host whose guests must use corporate
resolvers, set `--default-dns` once rather than `network.dns` in every
YAML. hvmd fills it in whenever a YAML without `dns` creates, rebuilds,
resizes or plans a workspace, so after a change of the flag and a restart
of hvmd, the next `hvm apply` of each such workspace plans `resize: dns`
and its next start writes the new resolvers; a YAML that names its own
keeps them. Upgrade the laptops' `hvm` together with hvmd before setting
the flag: a 0.6.1 CLI still sends `dns: [1.1.1.1]` for a YAML without
`dns`, so on a host with another `--default-dns` its `hvm apply` and a
newer CLI's would plan `resize: dns` back and forth. A bad list stops hvmd
at startup, `journalctl -u hvmd` showing
`--default-dns: must be a comma-separated list of IP addresses, got "x"`
above the usage text.

Every VM boots with a balloon device, which hvmd uses to squeeze a guest's
cold file cache back to the host while the host's available memory,
`MemAvailable` in `/proc/meminfo`, is below `--reclaim-below-mib`. Unset,
the threshold is 15% of the host's `MemTotal`, read once at startup, and
`journalctl -u hvmd` shows the value in use as
`msg="memory reclaim" below_mib=N` at every start of hvmd. `0` turns the
automatic squeeze off and leaves the device, free page reporting and
`hvm reclaim` as they are; a value below -1, the unset default, stops hvmd
at startup with `--reclaim-below-mib must be at least -1` above the usage
text. Each automatic squeeze that freed memory logs a
`msg="reclaimed memory"` line with the workspace's id and name,
`freed_mib` and `host_available_mib` after it. The README's "Memory"
section says what a squeeze takes from a guest and what it leaves.

## 7. The `hvm` command on a laptop

The daemon is driven over ssh from any machine with the `hvm` binary and an
ssh client. The first option is the client archive from the same release as
the host, `hvm-cli-vX.Y.Z-<os>-<arch>.tar.gz`, with `<os>-<arch>` one of
`darwin-arm64`, `darwin-amd64`, `linux-amd64` and `linux-arm64`. It holds a
single file, `hvm`:

```sh
mkdir -p ~/bin                                        # or any directory on PATH
tar xzf hvm-cli-vX.Y.Z-darwin-arm64.tar.gz -C ~/bin
hvm --version                                         # hvm vX.Y.Z, no daemon needed
```

The release binaries are not signed. If macOS refuses to open `hvm`, clear
the download flag with `xattr -d com.apple.quarantine ~/bin/hvm`.

The second option is to build the client from the repository root, at the
same tag or commit as the host:

```sh
GOOS=darwin GOARCH=arm64 go build -o hvm ./cmd/hvm    # Apple silicon
GOOS=linux  GOARCH=amd64 go build -o hvm ./cmd/hvm    # a Linux laptop
```

Copy it onto the laptop's PATH. Then, with an ssh login on the host that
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
from step 4 ensures. The laptop's `hvm` and the host's hvmd must come from
the same release, so download or rebuild it after every host upgrade.
Nothing checks the versions, and a binary older or newer than hvmd
misbehaves in ways that do not name the mismatch: a newer one fails even a
successful `hvm start` or `hvm secrets` with
`hvm: start: stream ended without a result`, or `secrets:`, and an older
one reads only the first streamed event and closes the connection, so hvmd
cancels the request: `hvm start` interrupts the first hook command as soon
as it starts and exits 0 with `on_create` left pending, and `hvm secrets`
does the same to `on_secrets`.

An AI coding agent that will drive `hvm`, on the host or from a laptop,
takes the Claude Code skill from the same release, `hvm-skill-vX.Y.Z.tar.gz`,
one archive for every platform, which unpacks to `hvm/SKILL.md` and
`hvm/reference.md`:

```sh
mkdir -p ~/.claude/skills                             # for every project of this user
tar xzf hvm-skill-vX.Y.Z.tar.gz -C ~/.claude/skills   # or -C path/to/project/.claude/skills for one project
```

The host archive carries the same two files under `skills/hvm/`, and a
clone has them in `skills/hvm/`. Refresh the skill with the client after a
host upgrade; it describes the CLI of its own version.

## 8. Upgrading

From a release, copy the new host archive to the server as in 4a, unpack it
and run its installer:

```sh
tar xzf hvm-vX.Y.Z-linux-amd64.tar.gz
cd hvm-vX.Y.Z
sudo ./install.sh
```

It replaces the binaries and the unit and restarts hvmd. It keeps the
installed kernel and Firecracker and prints the two `keeping` lines. To
refresh them, run the two fetch scripts from the archive when wanted, as
shown below.

From source:

```sh
cd hvm && git pull          # or checkout the new tag or commit
sudo scripts/install.sh
```

Then download or rebuild any laptop clients and the skill (step 7). Running
workspaces
keep running across the restart, with the agent they were built with; an
agent upgrade reaches a workspace through `hvm rebuild -f hvm.yaml` while it
is stopped, with nothing re-created.

A workspace built by an older agent does not start after the upgrade:
`hvm start` fails with `agent: protocol N not supported; run hvm rebuild`.
One that was running during the upgrade stays `running`, but every exec and
ssh fails with `guest unreachable: protocol N not supported; run hvm rebuild`
until it is stopped, rebuilt and started. Workspaces created before v0.2.0
also have no ssh host key: `hvm start` fails at once with
`wrong workspace state: workspace has no host key; run hvm rebuild`. In both
cases run `hvm rebuild -f hvm.yaml` on the stopped workspace, with the YAML it
was created from; the rebuild bakes the current agent and gives it a host key
when it has none.

A host whose `/srv/jailer` is on another filesystem than `/var/lib/hvm`
refuses every start after upgrading past v0.2.0, with
`jail and disks on different filesystems`. Such a host copied the disks into
the jail before, so the writes made since each start were lost at the stop;
a workspace running at the upgrade holds its writes since its start in that
copy only, and loses them at its stop too, so have its owner save what
matters out of it first. Stop its workspaces, set `--jailer-dir` on the data
directory's filesystem as in Daemon configuration, then restart hvmd.

Firecracker installs the balloon device only when a VM boots, never into a
running VM, and a snapshot carries the machine it was taken from. A
workspace running or suspended across the upgrade to a release with memory
reclaim therefore needs one `hvm stop` and `hvm start` to get the device;
until then its `memory` in `hvm inspect` shows `"balloon": false`, the
memory its guest frees stays on the host, hvmd's squeeze passes it over and
`hvm reclaim` fails with
`wrong workspace state: no balloon device: stop and start NAME`. The guest
kernel needs `CONFIG_VIRTIO_BALLOON` and `CONFIG_PAGE_REPORTING`, which the
kernels `scripts/fetch-kernel.sh` installs, 6.18 and later, have; with a
kernel that lacks the driver the VM boots as before and there is never
anything to reclaim.

Firecracker and the kernel are upgraded by re-running the two fetch scripts,
from the release directory or from the repository:

```sh
sudo ./fetch-firecracker.sh       # scripts/fetch-firecracker.sh in a clone
sudo ./fetch-kernel.sh            # scripts/fetch-kernel.sh in a clone
sudo systemctl restart hvmd
```

Restart workspaces afterwards to boot them on the new kernel. A suspended
workspace does not resume on a different Firecracker version: `hvm start`
refuses it, and `hvm stop` then `hvm start` boots it cold, losing what ran in
it. Resume suspended workspaces with `hvm start` before a Firecracker upgrade
to keep what runs in them, or stop them to discard it. A new guest kernel does
not block a resume: a resumed workspace keeps running the kernel it was
suspended with until its next cold boot. The snapshot also records the host
kernel release, so a host kernel upgrade refuses a resume the same way.

## 9. What lives on the host

- `/var/lib/hvm/hvm.db` (0600): the SQLite workspace store, holding the
  secret values of the workspaces and of their snapshots.
- `/var/lib/hvm/keys/<uid>/id_ed25519` and `.pub` (0700 directory, 0600 key,
  0644 `.pub`, all root's): the owner's ssh key, generated on first use,
  handed to the owner through the API and never removed.
- `/var/lib/hvm/vms/<id>/` (0700): `rootfs.ext4`, `data.ext4` when the
  workspace has a data disk, and `console.log` (all 0600, the log holding
  the latest boot with the previous one in `console.log.1`),
  `ssh_host_ed25519_key` and `.pub` (the guest's host key),
  `firecracker.log` (copied out of the jail when the VM stops), `build/`
  while a create or a rebuild runs, and `snapshot/` while the workspace is
  suspended: a 0700 directory holding `vmstate` and `memory`, both 0600, the
  memory file as large as the VM's memory and holding the guest's RAM.
- `/var/lib/hvm/snapshots/<id>/` (0700): one labelled snapshot,
  `rootfs.ext4`, `data.ext4` when its source had a data disk, and
  `ssh_host_ed25519_key` and `ssh_host_ed25519_key.pub`, all 0600 and
  root's; its spec and secrets are rows in `hvm.db`.
- `/run/hvm/hvmd.sock` (0666; every request is authorised by the caller's uid).
- One transient unit per running VM, `hvm-vm-<id>.service`, outside hvmd's
  cgroup, with its jail under `/srv/jailer/firecracker/<id>/`, `/srv/jailer`
  being `--jailer-dir`, the workspace's disks hard-linked into its `root/`
  and its vsock socket `root/run/vsock.socket`, and a tap device
  `hvm<index>`. The jail of a resumed VM also holds the snapshot it came
  from, `root/snapshot/vmstate` and `memory`, until the workspace stops.
- `net.ipv4.ip_forward=1` and the nftables table `ip hvm`: a `postrouting`
  chain masquerading `172.16.0.0/16`, a `forward` chain dropping traffic
  between guests and anything new forwarded into a guest, an `input` chain
  dropping connections from guests to the host (ICMP echo excepted), and an
  `output` chain admitting root and, through the `owners` set of tap and
  uid pairs, each workspace's owner. All four act on `hvm*` interfaces only
  and leave other traffic alone. A chain that exists is never rewritten.
- With Docker present, two rules at the top of `DOCKER-USER`:
  `-i hvm+ -j ACCEPT` and
  `-o hvm+ -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT`.
- One Docker image per workspace, `hvm/<uid>/<name>:user`, removed with it,
  each with `/usr/local/sbin/hvm-agent` and `hvm-agent.service` enabled;
  `openssh-server` listening on the guest's loopback only, with the
  workspace's host key and the owner's key under
  `/etc/ssh/authorized_keys.d/`; and `/etc/profile.d/hvm-secrets.sh`, which
  sources the exported secrets in login shells.

Restarting hvmd leaves running VMs alone; at startup it re-adopts every VM
whose unit is active and settles the rest, as the README's "Restarts and
reboots" describes.

## 10. Uninstalling

As root:

```sh
hvm ls                                             # root sees every user's workspaces, with OWNER
hvm rm --force --owner UID NAME                    # for each one; --force stops it first
systemctl disable --now hvmd
rm /etc/systemd/system/hvmd.service && systemctl daemon-reload
rm -rf /opt/hvm /usr/local/bin/hvm /var/lib/hvm /srv/jailer/firecracker   # or your --data-dir and --jailer-dir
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

## 11. Troubleshooting

- **`install.sh` stops with `install: docker with buildx is required`.**
  The installer runs as root, so the root user's Docker must work, not only
  yours. `sudo docker buildx version` must succeed; install `docker-buildx`
  and start Docker as in step 1.
- **`hvm create` fails with a Docker error.** Run `sudo docker buildx ls`;
  the build uses the `default` builder with the docker driver, through
  root's Docker, since hvmd runs as root.
- **`hvm start` fails with `agent: sshd did not answer within 30s`.** The
  image's sshd never came up. `hvm logs demo` shows the boot; a custom image
  that masks or removes `ssh.service` cannot be used with `hvm ssh`.
- **`hvm start` fails with `jail and disks on different filesystems`.**
  `--jailer-dir`, `/srv/jailer` by default, is on another filesystem than
  `--data-dir`, or on another mount of it, a bind mount included. Stop the
  running workspaces, set `--jailer-dir` on the data directory's filesystem,
  not mounted `nodev`, as in Daemon configuration and restart hvmd.
- **`hvm start` fails with `workspace has no host key; run hvm rebuild`.** The
  workspace predates v0.2.0; `hvm rebuild -f hvm.yaml` gives it one. See
  Upgrading.
- **`hvm start` fails with `protocol N not supported; run hvm rebuild`.** The
  workspace was built by an older agent; `hvm rebuild -f hvm.yaml` bakes the
  current one. See Upgrading.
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
