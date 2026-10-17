# HVM

HVM boots Dockerfiles as jailed Firecracker microVM workspaces on a shared
multi-user Linux host. `hvmd`, a root daemon under systemd, builds each
workspace's Dockerfile into an ext4 root disk and runs its Firecracker, under
the jailer with a uid of its own, as a transient systemd unit. Users drive it
with the `hvm` CLI over a Unix socket, locally or from a laptop over ssh;
each user sees only their own workspaces.

A workspace is long-lived: it keeps its disks across stops, can carry a
persistent data disk across image rebuilds, receives secrets at every start
without them touching the build, can be suspended to disk and resumed, and
can be snapshotted, cloned and rolled back. Guests reach the internet
through NAT and cannot reach each other or the host.

## Requirements

A Linux x86_64 host with `/dev/kvm`, systemd, cgroup v2, root access, Docker
with buildx, nftables, iproute2, GNU `tar`, `mke2fs` and `curl`, plus
`iptables` where Docker is installed and Go 1.24 for a source build. Workspaces boot Debian, Ubuntu and RHEL-family images
(AlmaLinux, Rocky Linux, RHEL, CentOS Stream 9 and later).

## Install

From a release, unpack the host archive and run its `install.sh`; from a
clone, run the three scripts below as root. Either way ends with `hvmd`
running under systemd and `hvm` on PATH.

```sh
sudo scripts/fetch-firecracker.sh   # firecracker and jailer v1.17.0 -> /opt/hvm/bin
sudo scripts/fetch-kernel.sh        # the guest kernel -> /opt/hvm/vmlinux
sudo scripts/install.sh             # build, install and (re)start hvmd; re-run to upgrade
```

[docs/INSTALL.md](docs/INSTALL.md) is the installation manual: host
requirements, the release archives, daemon flags and per-user quotas, what
HVM puts on the host, upgrading, uninstalling and troubleshooting.

## Quick start

From the repository root, as any user:

```sh
export GITHUB_TOKEN=x                    # the example's one secret; any value does
hvm create -f examples/ubuntu/hvm.yaml   # builds ubuntu:24.04 with a hello service; the build streams
hvm start demo                           # returns when the guest is ready, under 30 s
hvm exec demo -- id                      # uid=0(root) ...
hvm ssh demo                             # a shell in the guest; exit to leave
curl http://172.16.0.2:8080/             # hello from hvm, from the host only
hvm stop demo
```

`examples/ubuntu` is the standard workspace, `demo`: its `hvm.yaml` spells
out every key with its limits, and its `Dockerfile.hvm` and
`hvm.secrets.yaml` do the same for the image's `USER` and for secret
sources. `examples/almalinux` is the same workspace, `alma`, on
`FROM almalinux:9`.

## Commands

```sh
hvm create -f hvm.yaml                   # build the image and register the workspace; the build streams
hvm rebuild -f hvm.yaml                  # stopped workspace: a fresh build and root disk; the data disk is kept
hvm resize -f hvm.yaml                   # stopped workspace: resources and disk sizes without a build; disks only grow
hvm secrets -f hvm.yaml                  # resolve the YAML's secrets here and store them; a running workspace gets them at once
hvm ls                                   # NAME STATE ADDRESS VCPUS MEMORY DISK
hvm inspect demo                         # one workspace as JSON, last_error included
hvm start demo                           # boot, or resume a suspended workspace
hvm stop demo                            # --grace 10s before it is killed; discards a suspended workspace's snapshot
hvm suspend demo                         # snapshot memory and state to disk and free them; hvm start resumes
hvm snapshot take demo clean             # copy its disks to a labelled snapshot; a running one pauses for the copy
hvm snapshot ls                          # LABEL SOURCE SIZE CREATED STATE
hvm snapshot rm clean
hvm clone clean demo2                    # a new stopped workspace from the snapshot, spec and secrets included
hvm restore demo clean                   # stopped workspace: its disks replaced by the snapshot's
hvm rm demo                              # --force stops it first
hvm logs -f demo                         # the serial console; Ctrl-C to leave
hvm exec demo -- id                      # run a command in the guest; exit code is the command's
hvm exec --user nobody demo -- id        # as another guest user; --workdir DIR sets the directory
hvm exec demo -- cat < file              # stdin is forwarded when it is not a terminal; --stdin forces it
hvm exec -t demo -- bash                 # an interactive shell; -t gives the command a terminal
hvm ssh demo                             # log in as the image's USER through the guest's sshd; -- passes ssh arguments
hvm ssh --user dev demo -- id            # as another guest user, running one command
hvm ssh-config demo >> ~/.ssh/config     # then ssh demo.default.hvm, or an editor's remote-SSH to it
hvm forward demo 8080:3000               # laptop 127.0.0.1:8080 to the guest's port 3000, until Ctrl-C; -R goes the other way
hvm version                              # hvm, hvmd, firecracker, kernel
hvm --version                            # the client's own version, no daemon needed
hvm context add box ssh://me@box         # a remote host; see "Use from a laptop"
hvm context use box                      # make it current; use default goes back to the local socket
hvm context ls                           # NAME SSH SOCKET USER, * after the current one
hvm context rm box
```

`hvm dial-stdio` and `hvm dial-guest NAME` are the helpers behind contexts
and `hvm ssh`; they are not meant to be run by hand.

Without `-f`, `create`, `rebuild`, `resize` and `secrets` read `hvm.yaml` in
the current directory and exit 2 when there is none. `--socket PATH` or
`$HVM_SOCKET` picks another local daemon socket; `--context NAME` or
`$HVM_CONTEXT` picks a context over the current one. A flag beats the
other's variable, and both flags, or both variables without a flag, are a
usage error. Root may pass `--owner UID` to act on another user's
workspaces; `hvm ls` as root lists everyone's, with an OWNER column.

Errors print as `hvm: <message>` and exit 1, or 2 for a usage error, 125
when the guest refuses a session or the connection to it is lost, and 130
silently on interrupt. `hvm exec` exits with the command's own code.

## Workspace files

`hvm.yaml` names the workspace and may set `build.context` (default `.`,
relative to the YAML), `build.dockerfile` (default `Dockerfile.hvm`),
`resources` (2 vCPUs, 2048 MiB, 10 GiB root disk by default), `network.dns`
(`1.1.1.1`), `data` and `secrets`, the last two described below. A name is
1 to 31 lower-case letters, digits and `-`, starting with a letter, unique
per user. The build context is packed on the machine running `hvm`, honours
`.dockerignore` and never includes the secrets file. An unknown key is an
error.

`Dockerfile.hvm` is a plain Dockerfile `FROM` a Debian, Ubuntu, AlmaLinux,
Rocky Linux, RHEL or CentOS Stream 9 image. Once it has built, HVM reads the
image's `/etc/os-release`, writes `family: debian` or `family: rhel` to the
build log, and adds its provisioning layer: systemd as init, the guest
agent, an sshd listening on loopback only with the owner's key and the
workspace's host key, and the `profile.d` snippet that exports secrets to
login shells. Services enabled in the image start at every boot, as on any
systemd host. The image's `USER`, a name or a uid that exists in the image,
is the workspace's default user: `hvm ssh` and `hvm exec` run as it and it
owns the secrets; without one, root. An image from another distribution
fails the create after the Dockerfile has built, with
`unsupported base image: alpine; supported families: debian, rhel`.

The first workspace gets `172.16.0.2/30` with the host at `172.16.0.1`, the
next `172.16.0.6/30`, and so on. The address arrives on the kernel command
line, so the guest runs no network manager and a Dockerfile must not
install one that takes `eth0` over. A guest is reachable from the host by
root and by the workspace's owner only, cannot reach other guests, and
cannot open connections to the host beyond pinging its gateway.

## Data disk

The `data` key adds a persistent disk with `mount`, default `/home`, and
`size_gib`, default 10, so `data: {}` takes both defaults. The mount is an
absolute path outside the directories the image owns, such as `/etc`,
`/usr`, `/tmp` or `/var/run`. The disk is seeded from what the image has at
that directory once, when it is made, and never again: a later `hvm rebuild`
makes a new root disk from a fresh build and keeps the data disk as it is,
and a changed `mount` only moves where the same disk appears. A user added
to the Dockerfile after the seed has no home directory on the disk; create
it by hand in the guest. The agent mounts the disk during the start, after
the image's own services have begun, so a service that needs it must wait
for it, as with
`ExecStartPre=sh -c 'until mountpoint -q /home; do sleep 1; done'`.

`hvm rebuild` applies every change in the YAML to the stopped workspace the
YAML names and streams its build; `hvm resize` applies the vCPUs, memory,
DNS, mount and disk sizes without a build, in seconds. Adding `data` to an
existing workspace takes a rebuild; removing it, or shrinking a disk, is
refused. Neither starts the workspace. `hvm ls` shows DISK as `10+20 GiB`
for a workspace with a data disk.

## Start, exec and ssh

`hvm start` returns once the guest agent has mounted the data disk, written
the secrets, and the guest's sshd accepts a connection, within 30 s, so a
`running` workspace takes `hvm ssh` at once. An image whose sshd never
answers fails the start with `agent: sshd did not answer within 30s`; the
reason is in `last_error` of `hvm inspect` and the boot in `hvm logs`.

`hvm exec` runs one command in the guest, as the default user unless
`--user` says otherwise, without a terminal unless `-t` is given, which
needs a terminal on `hvm`'s own stdin and stdout. `--` is required, so the
command's flags are never parsed by `hvm`. Stdin is forwarded when it is
not a terminal. The exit code is the command's. A session in flight when
the workspace stops, or when hvmd restarts, ends with
`connection to guest lost` and exit 125, and the agent terminates the
command.

`hvm ssh` logs into a running workspace with the system `ssh`, which must
be on PATH, through `hvm dial-guest` as its `ProxyCommand`: the guest's
sshd is reached through the agent, never over the network. The first run
fetches the owner's key from hvmd into `~/.config/hvm/ssh/<context>/`, and
every run rewrites the workspace's line in `~/.config/hvm/ssh/known_hosts`,
so a re-created workspace just works and ssh never asks whether to trust a
host. The login user is `--user`, else the context's `user`, else the
image's `USER`, else root. The exit code is ssh's, 255 on a connection
failure. `hvm ssh-config [NAME...]` prints a `~/.ssh/config` stanza for the
alias `NAME.<context>.hvm` of each named workspace, or of every one, with
absolute paths and the context pinned, so the stanza works from an editor
whatever its environment.

`hvm forward demo 8080:3000` runs `ssh -N` through the same path, so the
laptop's `127.0.0.1:8080` reaches the guest's `127.0.0.1:3000` until
Ctrl-C. Each SPEC is `PORT`, the same number on both ends, or
`LOCAL:REMOTE`, and a command takes several; both ends listen and connect
on loopback only. `-R` turns every SPEC around: `hvm forward -R demo 5432`
lets the guest's `127.0.0.1:5432` reach the laptop's. Arguments after `--`
go to ssh, so its own `-L` and `-R` forms stay available. Each forward and
each ssh holds one session under the per-user session cap, 32 by default.

## Secrets

The `secrets` key lists the secrets a workspace needs by name; `hvm.yaml`
never holds a value, so it stays fit to commit and share:

```yaml
secrets:
  - name: GITHUB_TOKEN
    export: true
  - name: npmrc
  - name: OPENAI_API_KEY
    export: true
    command: op read op://dev/openai/credential   # a source here is a team default
```

A name is letters, digits and `_`, not starting with a digit, at most 64
bytes; `PATH`, `HOME`, `USER`, `LANG`, `TERM` and `HVM_WORKSPACE` are
reserved. `export: true` makes the secret a variable in the guest as well
as a file. An entry may carry one source, `env`, `file` or `command`, as
the default for everyone who uses the YAML. Where each value comes from on
your machine goes in `hvm.secrets.yaml` next to `hvm.yaml`, or in the file
`--secrets FILE` names: a mapping from name to exactly one source. `env`
reads a variable; `file` takes a file's bytes, `~` expanded and a relative
path resolved against the YAML's directory; `command` runs `sh -c` in
`hvm.yaml`'s directory and takes its output minus one trailing newline;
`value` is the value itself, allowed in this file only.

```yaml
# hvm.secrets.yaml
GITHUB_TOKEN:
  env: GH_TOKEN_WORK
npmrc:
  file: ~/.npmrc
```

For each declared name the secrets file wins, then the source in
`hvm.yaml`, then the variable with the secret's own name. An entry for a
name `hvm.yaml` does not declare is an error, so a typo cannot drop a
secret. Add `hvm.secrets.yaml` to `.gitignore`, as the example does; it is
never packed into the build context. A value is at most 64 KiB and a
workspace's secrets 1 MiB in all. A `command` source runs on your machine
whatever the YAML says: read a cloned `hvm.yaml` before using it, as you
would a Makefile.

`hvm create`, `hvm rebuild` and `hvm secrets` resolve every secret on the
machine they run on before sending anything; one that does not resolve
fails the command, as in
`hvm: secret GITHUB_TOKEN: variable GH_TOKEN_WORK is not set`. hvmd keeps
the values in its database, which only root can read, and delivers them at
every start, so a start after a host reboot or from another machine needs
no laptop. `hvm secrets -f hvm.yaml` is how a rotated token reaches a
workspace: it prints `secrets of demo updated` and, when the workspace is
running, `delivered`; a stopped or suspended one gets the set at its next
start. `hvm inspect` lists the names and export flags; no command shows a
value.

In the guest each secret is the file `/run/hvm/secrets/NAME`, mode 0400 and
owned by the default user, on a tmpfs that `hvm stop` discards. Exported
secrets also go to `/run/hvm/env` as `export NAME='value'` lines, readable
by root and the default user. Login shells of either, `hvm ssh` and an
editor's remote terminal among them, source it through
`/etc/profile.d/hvm-secrets.sh`, and `hvm exec` as either gets the
variables; `hvm exec --user nobody` sees no secret. A non-login shell, such
as `hvm ssh demo -- cmd` or a service's, sees them only through `bash -l`
or by sourcing `/run/hvm/env` itself, and a shell already open keeps the
values it had at login after a rotation, while the files change at once.

## Suspend and resume

`hvm suspend demo` gives a running workspace's memory and CPUs back to the
host without losing what runs in it: the agent flushes the guest's
filesystems and freezes the data mount, Firecracker writes the VM's state
and memory to disk, and the VM is killed. `hvm ls` then shows `suspended`.
Processes, a `tmux` session or a `sleep` started before the suspend are
kept, and on an x86_64 host whose clocksource is `tsc` the guest clock jumps
forward by the time spent suspended. Open exec, ssh and forward sessions
end with `connection to guest lost`, as at `hvm stop`.

`hvm start demo` resumes it instead of booting, under the same 30 s budget,
and delivers secrets stored meanwhile. The cost is disk: a memory file as
large as the workspace's memory, counted against the per-user snapshot
quota; a suspend that would pass it fails before anything is touched, as in
`hvm: quota exceeded: snapshot_gib: 0 in use, 2 requested, limit 1`, and the
workspace stays running. A snapshot is restored only by the Firecracker
version and host kernel that took it; after an upgrade of either,
`hvm start` refuses it and touches nothing:

```
hvm: wrong workspace state: snapshot was taken with firecracker <version> on kernel <release>; run hvm stop, then hvm start
```

`hvm stop demo` on a suspended workspace discards the snapshot and records
it `stopped`, so the next start boots cold with every file written before
the suspend on its disks. Stopping is the step before `hvm rebuild`,
`hvm resize` or such an upgrade: both refuse a suspended workspace with
`workspace is suspended; run hvm stop first`, and `hvm exec`, `hvm ssh` and
`hvm forward` refuse it too. `hvm rm` removes a suspended workspace as it
removes a stopped one.

## Snapshots, clone and restore

`hvm snapshot take demo clean` keeps a point in time of `demo` on the host
under the label `clean`: copies of its root disk, of its data disk when it
has one and of its ssh host key pair, with its spec, default user and
secrets as they are at that moment. It holds no memory, so what ran in the
workspace is not in it. A label follows the rules of a workspace name and
is unique among the owner's snapshots. The command works on a `running`,
`stopped` or `suspended` workspace. A running workspace pauses for the
copy, as for a suspend: processes and open sessions stall and carry on, and
new sessions are refused meanwhile with `workspace is snapshotting`. The
host filesystem under hvmd's data directory decides how long the pause
lasts: on ext4 as long as copying the blocks in use takes, on xfs or btrfs,
where the copy is a reflink, well under a second. `hvm snapshot ls` lists
LABEL, SOURCE, the workspace's name at the take, SIZE, CREATED and STATE,
`creating` while the copy runs and `ready` after.

`hvm clone clean demo2` makes a new `stopped` workspace from the snapshot,
with a name, address and copies of the disks of its own and the snapshot's
spec, secrets and host key. `hvm start demo2` boots it under its own name
and address with the files the source had. A clone has no image until
`hvm rebuild -f hvm.yaml`, with a YAML naming it, builds its Dockerfile and
makes it a workspace like any other, its data disk kept.

`hvm restore demo clean` rolls a stopped workspace back to a snapshot: both
disks are replaced with copies of the snapshot's, a data disk the snapshot
lacks is removed, and the workspace takes the snapshot's disk sizes, data
mount, default user and host key, while its vCPUs, memory, DNS and secrets
stay its own. Any of the owner's snapshots may be restored into any of
their stopped workspaces; a running one is refused with
`workspace is running; run hvm stop first`. The next `hvm start` boots the
restored disks cold.

A snapshot outlives its source: `hvm rm demo` leaves `clean`. Snapshots
count against the snapshot quota at their root plus data GiB; a take that
would pass it fails before anything is copied. A take that fails on the way
leaves no snapshot and a running workspace running; a clone whose copy
fails leaves nothing behind; a restore whose copy fails leaves the old
disks in place. A take, clone or restore while another action on the
workspace runs fails with `workspace busy: demo`.

## Use from a laptop

Take `hvm` for the laptop from a release's client archive, as
[docs/INSTALL.md](docs/INSTALL.md) describes, or build it from the
repository root with `GOOS=darwin GOARCH=arm64 go build -o hvm ./cmd/hvm`,
then point it at a host where hvmd is installed and sshd lets you in:

```sh
hvm context add box ssh://me@box      # --user NAME makes every hvm ssh through box log in as NAME
hvm context use box
```

That is the whole setup: every `hvm` command then runs against `box`'s
hvmd through the system `ssh`, with your `~/.ssh/config`, keys, agent and
`known_hosts`; `hvm exec -t`, `hvm ssh`, `hvm forward` and `hvm ssh-config`
included. You see and manage the workspaces of the account the URL logs in
as. The `curl` to a guest address works on the host only. Contexts live in
`~/.config/hvm/contexts.yaml`; the URL may carry a port, and identities,
jump hosts and anything else belong in `~/.ssh/config` under a host alias.
Download or rebuild the laptop's `hvm` whenever the host is upgraded: hvmd
refuses an older one.

Each command opens one ssh session, which runs `hvm dial-stdio` on the
host. To pay the handshake once, let later commands reuse the first
session:

```
Host box
    ControlMaster auto
    ControlPath ~/.ssh/cm-%C
    ControlPersist 10m
```

If ssh cannot connect, its own message is followed by
`hvm: connect to box: ssh exited with status 255`; a host without `hvm` on
sshd's PATH gives `hvm: hvm is not installed on box`.

## Restarts and reboots

Stopping or restarting `hvmd` leaves running VMs alone: they are separate
systemd units, re-adopted when hvmd comes back. A workspace caught in the
middle of a start, stop, suspend, resume or snapshot by the restart is
settled when hvmd comes back: it ends `running`, `suspended` or `stopped`
according to what the VM could still answer, with the reason in
`last_error` when it was cut short, and partial snapshots and `.new` disk
copies are removed. After a host reboot every workspace comes back
`stopped` except the suspended ones, which stay `suspended` and resume only
when the host came back with the same Firecracker and kernel. While hvmd
runs, a VM that exits on its own, a guest `reboot` or power-off or a crash,
is recorded `stopped` within one poll interval, with the unit's exit as
`last_error` when it was not clean; it is not booted again.

A VM that outlives `hvm stop`'s kill is recorded `stopped` with
`still active after kill`, and `hvm start`, `rebuild`, `resize` and `rm`
refuse it until its unit is gone, so nothing touches disks the VM may still
write.

## For AI agents

`skills/hvm/` is a Claude Code skill that teaches an agent to drive `hvm`:
the workflow from `hvm.yaml` to a running workspace, running commands and
tests inside, secrets, snapshots before risky changes, and what each error
means. Every release ships it as `hvm-skill-vX.Y.Z.tar.gz`, one archive for
every platform; a clone has it in `skills/hvm/`. Put it where the agent
looks for skills:

```sh
mkdir -p ~/.claude/skills && tar xzf hvm-skill-vX.Y.Z.tar.gz -C ~/.claude/skills   # for every project of this user
cp -r skills/hvm path/to/project/.claude/skills/hvm   # from a clone, for one project
```

## Known limitations

- A workspace keeps the agent it was built with until `hvm rebuild`, which
  bakes the current one. After an hvmd upgrade that changed the protocol,
  `hvm start` refuses an older workspace with
  `agent: protocol N not supported; run hvm rebuild`; one that was running
  stays `running`, with every exec, ssh and forward refused with
  `guest unreachable: protocol N not supported; run hvm rebuild` and
  suspend and snapshot with `freeze: protocol N ...`, until it is stopped,
  rebuilt and started. A
  snapshot carries the agent its source was built with, so a clone or a
  restore from before such an upgrade needs the same rebuild.
- A clone shares its source's ssh host key and machine-id, and so does a
  workspace restored from another workspace's snapshot. `hvm ssh` logs in
  to both, but a service keyed on the machine-id sees them as one machine;
  a rebuild gives either a machine-id of its own.
- The agent writes `/etc/hostname`, `/etc/hosts` and `/etc/resolv.conf` at
  every start and secrets delivery, so a hand edit of those files in the
  guest is undone then; DNS is set in `hvm.yaml` and applied with
  `hvm resize`.
- A suspended workspace's snapshot is restored only on the host that took
  it, by the same Firecracker version on the same host kernel. On arm64,
  and on an x86_64 host whose clocksource is not `tsc`, the guest clock
  stays behind by the time spent suspended until something in the guest
  corrects it. A resumed workspace's jail keeps its memory file, up to the
  VM's memory size of disk, until the next stop.
- A suspend whose freeze does not answer within 60 s is abandoned with the
  workspace running; a thaw that does not reach the agent either can leave
  the data mount frozen until `hvm stop` then `hvm start`, or a retried
  `hvm suspend`.
- Disks only grow. After a grow cut off halfway, as when hvmd restarts
  during `hvm resize`, running the same `hvm resize` again completes it; a
  YAML below the size the file reached is refused with
  `data.ext4 is 25 GiB on disk; refusing to shrink it to 22 GiB; set size_gib to at least 25`.
- A successful `hvm rebuild` leaves the previous image on the host,
  untagged, until `docker image prune` removes it.
- A numeric `USER` the image cannot resolve with `getent passwd` keeps its
  digits, which sshd rejects; pass `--user NAME` or set a context `user`.
- Guests reach the host only through `hvm forward -R`; nothing else on the
  host is reachable from a guest.
- Quotas are host-wide per user; there is no per-user override.
- `hvm secrets` resolves again from the YAML and the secrets file on the
  machine it runs on; hvmd stores values, not sources.
- A default user whose primary group is shared, such as `users`, lets the
  other members of that group read `/run/hvm/env`, the exported secrets;
  Debian, Ubuntu and RHEL give each user a group of its own.
- uids and gids 10000 to 26383 are reserved for VMs; do not give them to
  users. The guest address range `172.16.0.0/16` is not configurable.
- A guest `reboot` stops the workspace; it is not booted again.
- The release 8 images, RHEL 8, CentOS Stream 8, AlmaLinux 8 and Rocky
  Linux 8 among them, are refused: their `sshd_config` lacks the
  `Include /etc/ssh/sshd_config.d/` line the loopback-only drop-in needs,
  and the build fails with
  `hvm: sshd_config lacks Include /etc/ssh/sshd_config.d`. Fedora, and any
  image whose `ID_LIKE` names `debian`, `ubuntu`, `rhel`, `centos`,
  `fedora`, `almalinux` or `rocky`, is accepted and untested.

## Development

```sh
go build ./... && go vet ./... && test -z "$(gofmt -l .)"   # what CI runs first
go test -race ./...                                          # runs without root, KVM or Docker; such tests skip
```

[docs/SMOKE-CHECKS.md](docs/SMOKE-CHECKS.md) lists the numbered end-to-end
checks, run by hand on a KVM host after `sudo scripts/install.sh`;
[docs/ROADMAP.md](docs/ROADMAP.md) tracks the phases and
`docs/superpowers/specs/` holds each phase's design. A release is cut by
pushing a `v*` tag.
