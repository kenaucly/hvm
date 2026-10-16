# HVM

HVM boots Dockerfiles as jailed Firecracker microVM workspaces on a shared
multi-user Linux host. `hvmd`, a root daemon under systemd, builds each
workspace's Dockerfile into an ext4 root disk and runs its Firecracker, under
the jailer with a uid of its own, as a transient systemd unit. Users drive it
with the `hvm` CLI over a Unix socket; each user sees only their own
workspaces.

## Requirements

A Linux x86_64 host with `/dev/kvm`, systemd, cgroup v2, root access, Docker
with buildx, nftables, iproute2, GNU `tar`, `mke2fs`, `curl` and, for a
source build, Go 1.24, plus `iptables` where Docker is installed (guest
traffic is let through its DOCKER-USER chain). Workspaces boot Debian,
Ubuntu and RHEL-family images (AlmaLinux, Rocky Linux, RHEL, CentOS Stream 9
and later).

[docs/INSTALL.md](docs/INSTALL.md) is the full installation manual, with
host requirements, daemon configuration, upgrading and uninstalling.

## Install Firecracker and the guest kernel

```sh
sudo scripts/fetch-firecracker.sh   # firecracker and jailer v1.17.0 -> /opt/hvm/bin
sudo scripts/fetch-kernel.sh        # newest Firecracker CI kernel (>= 6.18) -> /opt/hvm/vmlinux
```

Both scripts are safe to re-run.

## Install hvmd

Releases on the repository's Releases page carry a host archive whose
`install.sh` does everything this section and the one above describe
without a Go toolchain, and client archives for laptops;
[docs/INSTALL.md](docs/INSTALL.md) has the steps.

```sh
sudo scripts/install.sh
```

Run it from the repository root. It builds `hvmd`, `hvm` and `hvm-agent`
(static) into `/opt/hvm/bin` (stamped with `git describe`), links
`/usr/local/bin/hvm`,
installs `contrib/hvmd.service` as `/etc/systemd/system/hvmd.service`, then
enables and restarts the unit. Re-run it to upgrade. `hvmd`'s log is in the
journal: `journalctl -u hvmd`.

`hvmd` flags, all optional: `--socket` (`/run/hvm/hvmd.sock`), `--data-dir`
(`/var/lib/hvm`), `--jailer-dir` (`/srv/jailer`, the jailer's chroot base, on
the filesystem of `--data-dir`), `--kernel` (`/opt/hvm/vmlinux`),
`--firecracker` and `--jailer` (under `/opt/hvm/bin`), `--agent`
(`/opt/hvm/bin/hvm-agent`, the guest agent baked into every image at create;
hvmd refuses to start without it), `--poll-interval` (`2s`, how often running
VMs are checked), `--max-context` (1 GiB, the build context limit) and the
per-user quotas `--max-workspaces`, `--max-vcpus`, `--max-memory-mib` and
`--max-disk-gib` (all unlimited by default). A workspace quota counts every
workspace the user has, running or stopped; a create that would pass one fails
with `quota exceeded`. `--max-snapshot-gib` limits the GiB one user keeps on
the host outside their workspaces, labelled snapshots at their disk sizes and
suspended workspaces at their memory, and defaults to `--max-disk-gib`'s
value; 0 makes it unlimited. `--max-sessions` (32 by default, 0 for
unlimited) caps the exec and connect sessions one user may have open at once
across their workspaces; a session past the cap fails with
`quota exceeded: sessions: 32 open`. `--version` prints `hvmd <version>` and
exits.

## Use the CLI

```sh
hvm create -f examples/ubuntu/hvm.yaml   # build; output streams as it runs
hvm rebuild -f hvm.yaml                  # stopped workspace: a fresh build and root disk; the data disk is kept
hvm resize -f hvm.yaml                   # stopped workspace: resources and disk sizes without a build; disks only grow
hvm secrets -f hvm.yaml                  # resolve the YAML's secrets here and store them; a running workspace gets them at once
hvm ls                                   # NAME STATE ADDRESS VCPUS MEMORY DISK
hvm start demo
hvm suspend demo                         # snapshot it and free its memory; hvm start resumes it
hvm snapshot take demo clean             # copy its disks to a labelled snapshot; a running one pauses for the copy
hvm snapshot ls                          # LABEL SOURCE SIZE CREATED STATE
hvm snapshot rm clean
hvm clone clean demo2                    # a new stopped workspace from the snapshot, spec and secrets included
hvm restore demo clean                   # stopped workspace: its disks replaced by the snapshot's
hvm logs -f demo                         # the serial console; Ctrl-C to leave
hvm exec demo -- id                      # run a command in the guest; exit code is the command's
hvm exec --user nobody demo -- id        # as another guest user
hvm exec demo -- cat < file              # stdin is forwarded when it is not a terminal (--stdin forces it)
hvm exec -t demo -- bash                 # an interactive shell; -t gives the command a terminal
hvm ssh demo                             # log in as the image's USER through the guest's sshd; -- passes ssh arguments
hvm ssh --user dev demo -- id            # as another guest user, running one command
hvm ssh-config demo >> ~/.ssh/config     # then ssh demo.default.hvm, or an editor's remote-SSH to demo.default.hvm
hvm forward demo 8080:3000               # laptop 127.0.0.1:8080 to the guest's port 3000, until Ctrl-C; -R goes the other way
curl http://172.16.0.2:8080/             # the example's hello.service
hvm stop demo                            # --grace 10s before it is killed
hvm rm demo                              # --force stops it first
hvm inspect demo                         # one workspace as JSON
hvm version                              # hvm, hvmd, firecracker, kernel
hvm --version                            # the client's own version, no daemon needed
hvm context add box ssh://me@box [--user NAME]  # a remote host; see "Use from a laptop"
hvm context use box                      # make it current; use default goes back to the local socket
hvm context rm box                       # forget it; the current context falls back to default
hvm context ls                           # NAME SSH SOCKET USER, * after the current one
hvm dial-stdio                           # the helper a context runs on the host over ssh; not meant to be run by hand
hvm dial-guest NAME                      # relays stdio to the workspace's sshd, the ProxyCommand of hvm ssh and ssh-config; not meant to be run by hand
```

`hvm.yaml` names the workspace and may set `build.context`,
`build.dockerfile` (default `Dockerfile.hvm`), `resources` (2 vCPUs, 2048 MiB,
10 GiB disk by default), `network.dns`, `data` and `secrets`, the last two
below. `examples/ubuntu` spells out every key with its limits: the active
values are the defaults and the optional features are commented out, and its
`hvm.secrets.yaml` and `Dockerfile.hvm` do the same for secret sources and
the image's `USER`. The first workspace gets `172.16.0.2/30` with the host at
`172.16.0.1`, the next `172.16.0.6/30`, and so on; guests reach the internet
through NAT. A guest is reachable from the host by root and by the
workspace's owner only, cannot reach other guests, and cannot open
connections to the host itself beyond pinging its gateway. Without `-f`,
`create`, `rebuild`, `resize` and `secrets` read `hvm.yaml` in the current
directory, and exit 2 when there is none.
`--socket` or `$HVM_SOCKET`
picks another local daemon socket; `--context NAME` or `$HVM_CONTEXT` picks a
context, local or remote, over the current one. A flag beats the other's
variable, so `--context default` ignores an exported `$HVM_SOCKET` and
`--socket` ignores `$HVM_CONTEXT`; both flags, or both variables without a
flag, are a usage error. Root may pass `--owner UID` to act on another user's
workspaces; `hvm ls` as root lists everyone's, with an OWNER column, which
is always shown through a context, where the local uid says nothing about the
user the context logs in as.

A `Dockerfile.hvm` may start from a Debian, Ubuntu, AlmaLinux, Rocky Linux,
RHEL or CentOS Stream image; `examples/almalinux` is the `alma` workspace,
the same hello service on `FROM almalinux:9`. Once the user's Dockerfile has
built, HVM reads the image's `/etc/os-release`, picks the family, `debian` or
`rhel`, from `ID` and then `ID_LIKE`, writes `family: rhel` or
`family: debian` to the build log, and adds its provisioning layer: systemd
as init, the guest agent, an sshd listening on loopback only with the
owner's key and the workspace's host key, and the `profile.d` snippet. The
guest's address, gateway and netmask arrive on the kernel command line, as
`ip=172.16.0.2::172.16.0.1:255.255.255.252::eth0:off` beside `selinux=0`,
so the kernel configures `eth0` before init, the guest runs no network
manager and a Dockerfile need not install one. Everything else, `hvm ssh`,
`exec`, `forward`, secrets, the data disk, suspend, snapshots, clone and
restore, is the same on both families. An image from another distribution
fails before the provisioning layer builds, as in
`hvm: invalid request: unsupported base image: alpine; supported families: debian, rhel`,
and one with no `/etc/os-release`, such as one `FROM scratch`, with
`hvm: read os-release: <docker's error>`.

The `data` key opts the workspace into a persistent data disk with `mount`,
default `/home`, and `size_gib`, default 10, so `data: {}` takes both
defaults; without the key there is none. The mount must be an absolute path
outside the directories the image owns, such as `/etc`, `/usr`, `/tmp` or
`/var/run`, a symlink into `/run`. The disk is seeded from what the image has
at that directory once, when it is made, at create or at the rebuild that
adds the key, and never again: a later `hvm rebuild` makes a new root disk
from a fresh build and keeps the data disk as it is, and a changed `mount`
only moves where the same disk appears. Every rebuild checks the new image's
mount path as create does, failing with
`data mount /home is not a directory in the image` before any disk is made
when it is a file or a symlink there, and leaves that directory empty in the
new root disk, so nothing hides under the mounted data disk. A user added to
the Dockerfile after the data disk was seeded has no home directory on it;
create it by hand in the guest. `hvm rebuild` and `hvm resize` act on the
stopped workspace the YAML's `name` picks, and neither starts it. Rebuild
applies every change in the YAML and streams its build as create does;
resize applies the vCPUs, memory, DNS, mount and disk sizes without a build
and without reading the build context or the Dockerfile, in seconds, and
refuses a YAML that adds a data disk with
`hvm.yaml adds a data disk; run hvm rebuild`. A workspace whose `data.ext4`
is missing on the host refuses `hvm start` and `hvm resize` with
`wrong workspace state: data disk is missing; run hvm rebuild`; the rebuild
seeds a new data disk from the image. `hvm ls` shows DISK as `10+20 GiB` for
a workspace with a data disk.

`hvm start` returns once the guest agent has answered and the guest's sshd
accepts a connection through it, within 30 s, so a `running` workspace takes
`hvm ssh` at once, and the kernel has set the guest's address before init.
An image whose sshd never answers fails the start with
`agent: sshd did not answer within 30s`. The agent mounts a data disk and
writes the secrets before that, so nobody logs in before they are there; a
mount or a write that fails ends the start with
`agent: setup failed: <message>`, and an agent that never answers the setup
with `agent: setup did not answer within 30s`. `exec` runs the command
without a terminal unless `-t` is given, which needs a terminal on `hvm`'s
stdin and stdout. The command's flags are never parsed by `hvm` because `--`
is required; `hvm` exits with the command's code, 125 when the agent refuses
the command, the connection to the guest is lost or the stream breaks the
protocol, 1 for any error before the stream starts, 2 for a usage error, 130
silently when interrupted.

`hvm ssh` logs into a running workspace with the system `ssh`, which must be
on PATH, through `hvm dial-guest` as its `ProxyCommand`: the guest's sshd
listens on its loopback only and is reached through the agent, never over the
network. The first run fetches the owner's key from hvmd into
`~/.config/hvm/ssh/<context>/id_ed25519`, `<context>` being `default` for the
local daemon; delete the file to fetch it again. Every run rewrites the
workspace's line in `~/.config/hvm/ssh/known_hosts` with its host key, so a
re-created workspace just works and ssh never asks whether to trust a host;
the rewrite holds a lock on `known_hosts.lock` beside it, so runs started
together keep each other's lines. Under `--owner UID` the directory and the
alias carry the uid: `~/.config/hvm/ssh/default_1000/id_ed25519` and
`demo.default_1000.hvm`. The login user is `--user`, else the context's
`user`, else the image's `USER`, else root; `hvm exec` without `--user` runs
as the image's `USER` too. Terminal handling and the exit code are ssh's,
255 on a connection failure; an error before ssh runs, such as
`hvm: workspace is stopped`, exits 1. `hvm ssh-config [NAME...]` prints a
`~/.ssh/config` stanza for the alias `NAME.<context>.hvm` of each named
workspace, or of every one when none is named, after writing the same files;
it writes absolute paths, hvm's and a relative `--socket` included, and pins
the context in the `ProxyCommand`, so the stanza works from an editor
whatever its environment. Both pass the key as `IdentityFile` and escape the
paths they give ssh, a `%` doubled and a path with a space quoted, so a home
directory holding either works. Both refuse a login user containing
whitespace or a control character and a host key containing a line break
before touching any file; `ssh-config` skips such a workspace, as it does one
without a host key, and exits 1 after printing the others.

### Port forwarding

Port forwarding rides the same path as `hvm ssh`:
`hvm forward demo 8080:3000` runs `ssh -N` through the same `ProxyCommand`,
keys and login user, so the laptop's `127.0.0.1:8080` reaches the guest's
`127.0.0.1:3000` until Ctrl-C. Each SPEC is one port, `PORT` for the same
number on both ends or `LOCAL:REMOTE`, and a command takes several; both
ends listen and connect on loopback only. `-R` turns every SPEC of the
command around: `hvm forward -R demo 5432` lets the guest's `127.0.0.1:5432`
reach a database on the laptop's `127.0.0.1:5432`, and `5432:15432` makes
guest port 5432 reach laptop port 15432; run two commands to forward both
ways. Arguments after `--` go to ssh after the host, as with `hvm ssh`, so
ssh's own `-L` and `-R` forms, with a bind address or a Unix socket, stay
available. Only ssh options are useful after `--`; a command word there is
ignored because ssh runs with `-N`. A forward holds one connect session
under `--max-sessions`, as an `hvm ssh` does, and one ssh session to the
host through a context. hvm prints one
`forwarding 127.0.0.1:8080 to demo:3000` line per SPEC on stderr and hands
over to ssh, whose exit status is the command's: a port already in use makes
ssh fail at once. A bad SPEC, such as `1:2:3`, `+8080` or port 0, or a
stopped workspace exits 1 before ssh runs. The `ssh-config` stanzas give an
editor's remote-SSH the same forwarding through its own settings.

### Secrets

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
reserved. `export: true` makes the secret a variable in the guest as well as
a file. An entry may carry one source, `env`, `file` or `command`, as the
default for everyone who uses the YAML. Where each value comes from on your
machine goes in `hvm.secrets.yaml` next to `hvm.yaml`, or in the file
`--secrets FILE` names on `create`, `rebuild` and `secrets`: a mapping from
name to exactly one source. `env` reads a variable; `file` takes a file's
bytes, with `~` expanded and a relative path resolved against the directory
of the YAML naming it; `command` runs `sh -c` in `hvm.yaml`'s directory, with
stdin from `/dev/null` and its stderr passed through, and takes its output
minus one trailing newline; `value` is the value itself, allowed in this file
only.

```yaml
GITHUB_TOKEN:
  env: GH_TOKEN_WORK
npmrc:
  file: ~/.npmrc
```

For each declared name the secrets file wins, then the source in `hvm.yaml`,
then the variable with the secret's own name. An entry replaces the whole
source, so a machine without the team's password manager overrides its
`command` with three lines:

```yaml
# hvm.secrets.yaml
OPENAI_API_KEY:
  command: pass show dev/openai
```

An entry for a name `hvm.yaml` does not declare is an error,
`hvm.secrets.yaml: secret DEPLOY_KEY is not declared in hvm.yaml`, so a typo
cannot drop a secret. Add `hvm.secrets.yaml` to `.gitignore`, as
`examples/ubuntu` does; `hvm create` and `hvm rebuild` never pack the secrets
file into the build context, the default one or the one `--secrets` names, so
`.dockerignore` need not list it. A value is at most 64 KiB and a
workspace's secrets 1 MiB in all; an exported value may not contain a NUL
byte. A `command` source runs on your machine whatever the YAML says: read a
cloned `hvm.yaml` before using it, as you would a Makefile. The example
declares `GITHUB_TOKEN`, exported, and its `hvm.secrets.yaml` reads it from
the variable of the same name, so its create and rebuild need `GITHUB_TOKEN`
set.

`hvm create`, `hvm rebuild` and `hvm secrets` resolve every secret on the
machine they run on before sending anything; one that does not resolve fails
the command, as in
`hvm: secret GITHUB_TOKEN: variable GH_TOKEN_WORK is not set`. hvmd keeps
the values, in its database that only root can read, and delivers them at
every start, so a start after a host reboot or from another machine needs no
laptop and resolves nothing. Values change only when `hvm create`,
`hvm rebuild` or `hvm secrets -f hvm.yaml` sends a new set.
`hvm secrets` is how a rotated token reaches a workspace: it prints
`secrets of demo updated` and, when the workspace is running, `delivered`
once the guest has the new set; a stopped workspace gets it at its next
start, and a running one that does not take it fails the command with
`hvm: secrets stored; delivery failed: <message>; they apply at the next start`,
or, when it still runs an agent older than hvmd's, with
`hvm: secrets stored; the guest agent is too old to take them; stop the workspace and run hvm rebuild`.
`hvm resize` takes no `--secrets`, reads no secrets file and leaves the
stored secrets alone. `hvm inspect` lists the names and export flags under
`secrets`; no command shows a value.

In the guest each secret is the file `/run/hvm/secrets/NAME`, mode 0400 and
owned by the default user, root when the image sets no `USER`, on a tmpfs
that `hvm stop` discards, so no value reaches a disk. Exported secrets also
go to `/run/hvm/env` as `export NAME='value'` lines; that file is root's,
with the default user's group and mode 0440, so the user can read it but not
change it. `/etc/profile.d/hvm-secrets.sh` sources it in the login shells of
root and the default user, `hvm ssh` and an editor's remote terminal among
them, and `hvm exec` gets the variables as root or a member of the env
file's group, mirroring the file's mode, and not as another user, so
`hvm exec --user nobody` sees no secret. A non-login shell, such as
`hvm ssh demo -- cmd` or a service's, sees them only through `bash -l` or by
sourcing `/run/hvm/env` itself; a shell already open keeps the values it had
at login after a rotation, while the files change at once; and a shell that
does not read `/etc/profile.d`, such as fish, sources the file in its own
config. A default user whose primary group is shared, such as `users`, lets
the other members of that group read `/run/hvm/env`; Debian, Ubuntu and
RHEL give each user a group of its own.

The agent reads `/run/hvm/env` again for every `hvm exec`. A line it cannot
parse there, such as one root added by hand, costs only that variable: the
agent skips from it to the next line starting with `export `, gives the
command the variables it could read, and logs a warning naming the line in
its journal, `journalctl -u hvm-agent`, as
`msg="env file" path=/run/hvm/env line=2`. The next start or `hvm secrets`
writes the file afresh.

### Suspend and resume

`hvm suspend demo` gives a running workspace's memory and CPUs back to the
host without losing what runs in it: the agent flushes the guest's
filesystems and freezes the data mount, Firecracker pauses the VM and writes
its state and memory to disk, and the VM is killed. `hvm ls` then shows the
workspace `suspended`. What ran in it is kept: processes, a `tmux` session or
a `sleep` started before the suspend, and on amd64 the guest clock, which
jumps forward by the time spent suspended when the host clocksource is `tsc`.
Exec, ssh and forward sessions open at the suspend end with
`connection to guest lost`, as at `hvm stop`.

The cost is disk: a memory file as large as the workspace's memory, counted
against `--max-snapshot-gib`. A suspend that would take its owner past that
quota fails before anything is touched, as in
`hvm: quota exceeded: snapshot_gib: 0 in use, 2 requested, limit 1`, and the
workspace stays running. A suspend that fails on the way leaves the workspace
running and names the stage that failed, as `freeze:`, `pause:`, `snapshot:`
or `keep snapshot:` followed by the reason, the last one when the files
cannot be moved out of the jail, a full disk for instance, which happens
while the VM is still paused; only when the VM cannot be resumed in place is
it stopped, with the error as its last error. A VM that outlives the kill once
the snapshot is taken fails the suspend as it fails `hvm stop`, with `unit
still active after kill`: the snapshot is dropped and the workspace recorded
`stopped` with last error `still active after kill`, its jail and tap left as
under "Restarts and reboots".

`hvm start demo` resumes a suspended workspace instead of booting it, under
the same 30 s budget: it returns once the agent has thawed the data mount,
written the secrets, and the guest's sshd answers, so secrets stored while
the workspace was suspended arrive then. A resume spends the snapshot, which
frees its place in the quota. A start that fails before the guest ran leaves
the workspace `suspended`, snapshot kept, with the error as its last error;
one that fails after leaves it `stopped`. A snapshot load that times out or
loses its connection, rather than being refused, counts as after unless
Firecracker reports the VM never started, since the guest may have run from
the snapshot and changed its disks. A snapshot is restored only by the
Firecracker version and host kernel that took it; after an upgrade of
either, `hvm start` refuses it and touches nothing:

```
hvm: wrong workspace state: snapshot was taken with firecracker <version> on kernel <release>; run hvm stop, then hvm start
```

and a workspace whose snapshot files are gone from the host fails with
`hvm: wrong workspace state: snapshot is missing; run hvm stop, then hvm start`.

`hvm stop demo` on a suspended workspace discards the snapshot and records
the workspace `stopped`; there is no VM to signal, so it returns at once. The
next `hvm start` boots it cold, and every file written before the suspend is
on its disks, since the freeze flushed them. Stopping is the only way to
discard a snapshot, and the step before `hvm rebuild`, `hvm resize` or an
upgrade of Firecracker or the host kernel: rebuild and resize refuse a
suspended workspace, before any build or grow, with
`hvm: wrong workspace state: workspace is suspended; run hvm stop first`.
`hvm exec` fails with `hvm: wrong workspace state: workspace is suspended`,
and `hvm ssh` and `hvm forward` with `hvm: workspace is suspended` before ssh
runs; `hvm logs -f` ends, as it does on a stopped workspace. `hvm secrets`
stores the values, and the next start delivers them. `hvm rm` removes a
suspended workspace as it removes a stopped one, its memory snapshot
included. `hvm suspend` works through a context like every other command.

### Snapshots

`hvm snapshot take demo clean` keeps a point in time of `demo` on the host
under the label `clean`: copies of its root disk, of its data disk when it
has one and of its ssh host key pair, with its vCPUs, memory, DNS, disk
sizes, data mount, default user and secrets as they are at that moment. A
snapshot holds no memory, so what ran in the workspace is not in it, and a
later `hvm secrets` does not change the secrets it holds. A label follows
the rules of a workspace name and is unique among the owner's snapshots.
The command works on a `running`, `stopped` or `suspended` workspace and
returns once the copies are on disk. A running workspace pauses for the
copy: the agent flushes the guest's filesystems and freezes the data mount,
as for a suspend, Firecracker pauses the VM, the disks are copied, and the
VM is resumed and the mount thawed. Processes and open exec, ssh and
forward sessions stall for the pause and carry on; new `hvm exec`, `hvm ssh`
and `hvm forward` sessions are refused meanwhile with
`hvm: wrong workspace state: workspace is snapshotting`. It is the host
filesystem under `--data-dir` that decides how long the pause lasts: on
ext4 as long as copying the blocks in use on the disks takes, on xfs or
btrfs, where the copy is a reflink, well under a second. The root disk is
copied as a power cut at the pause would have left it, and the data disk
clean. A stopped or suspended workspace is copied with nothing to pause,
the memory of a suspended one left out. `hvm snapshot ls` lists LABEL,
SOURCE, the workspace's name at the take, SIZE, root plus data GiB,
CREATED, in local time, and STATE, `creating` while the copy runs and
`ready` after, with an OWNER column where `hvm ls` has one.
`hvm snapshot rm clean` deletes one.

`hvm clone clean demo2` makes a new `stopped` workspace from the snapshot,
with a name, network index and address of its own, the snapshot's spec,
default user and secrets, its own copies of the disks and the snapshot's
host key. `hvm start demo2` boots it with its own address on the kernel
command line, and the agent gives the guest its own hostname at that start,
so `hvm ssh demo2` reaches it under its own name with the files the source
had. A clone has no image until `hvm rebuild -f hvm.yaml`, with a YAML
naming it, builds its Dockerfile and makes it a workspace like any other,
its data disk kept. The workspace quotas apply to a clone as to
`hvm create`.

`hvm restore demo clean` rolls a stopped workspace back to a snapshot: both
disks are replaced with copies of the snapshot's, a data disk the snapshot
lacks is removed, the ssh host key pair comes with the disks, so `hvm ssh`
expects the key the restored root disk carries, and the workspace takes the
snapshot's disk sizes, data mount and default user, while its vCPUs,
memory, DNS and secrets stay its own. Any of the owner's snapshots may be
restored into any of their stopped workspaces. Stopping before and starting
after are the user's, so a rollback never ends sessions behind anyone's
back; the next `hvm start` boots the restored disks cold.

A snapshot outlives its source: `hvm rm demo` leaves `clean`, and
`hvm snapshot ls` keeps printing `demo` as its source. Snapshots count
against `--max-snapshot-gib` at their root plus data GiB, beside the memory
of suspended workspaces, a suspended workspace's own included when it is
the one snapshotted. A take that would pass the quota fails before anything
is copied, as in
`hvm: quota exceeded: snapshot_gib: 0 in use, 13 requested, limit 5`, and a
restore that would pass the disk quota with
`hvm: quota exceeded: disk_gib: ...`, the disks untouched.

A label that breaks the name rules fails with
`hvm: invalid request: label: must match ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$, got "Clean"`,
and a label in use with `hvm: snapshot clean already exists`. A take on a
workspace in any other state fails as in
`hvm: wrong workspace state: workspace is stopping`, and one while another
action on the workspace runs with `hvm: workspace busy: demo`. A clone or a
restore of a label the owner does not have, or of a snapshot still
`creating`, fails with `hvm: snapshot clean not found`, as does
`hvm snapshot rm` of an unknown label; `hvm snapshot rm` of a `creating`
one fails with `hvm: workspace busy: clean`. A clone to a name in use fails
with `hvm: workspace demo2 already exists`, and a restore of a workspace
that is not stopped as in
`hvm: wrong workspace state: workspace is running; run hvm stop first`.

A take that fails on the way names the stage, as `freeze:`, `pause:` or
`copy:` followed by the reason, leaves no snapshot and leaves a running
workspace running; only when the VM cannot be resumed after the copy is it
stopped, with the error as its last error, and then the snapshot is kept. A
take whose snapshot cannot be recorded ready fails with `keep snapshot:`
and leaves it `creating` until hvmd's next restart drops it. A clone whose
copy fails leaves nothing behind, and a restore whose copy fails leaves the
old disks in place. Every snapshot command works through a context like
every other command.

## Use from a laptop

Take `hvm` for the laptop from a release's client archive, as
[docs/INSTALL.md](docs/INSTALL.md) describes, or build it from the
repository root,

```sh
GOOS=darwin GOARCH=arm64 go build -o hvm ./cmd/hvm   # or the laptop's Linux arch
```

then point it at a host where hvmd is installed and sshd lets you in:

```sh
hvm context add box ssh://me@box
hvm context use box
```

That is the whole setup: every `hvm` command above then runs against `box`'s
hvmd through the system `ssh`, with your `~/.ssh/config`, keys, agent and
`known_hosts`; the `curl` to a guest address works on the host only. You see
and manage the workspaces of the account the URL logs in as; hvmd checks that
user exactly as it checks a local one. `hvm exec -t` works through a context
too: the terminal, its size and Ctrl-C reach the command as they do locally.
`hvm ssh demo` and `hvm ssh-config` work through a context as well: their
`ProxyCommand` reaches the guest through the context like any other command.
`hvm context add box ssh://me@box --user dev` makes every `hvm ssh` and
stanza through `box` log in as `dev`; a user with whitespace or a control
character fails with `hvm: invalid user "a b"` and exit 2. A `default:` entry
under `contexts:` in `contexts.yaml` with only `user:` set does the same for
the local host.
Download or rebuild the laptop's `hvm` whenever the host is upgraded: hvmd
refuses an older one at the exec upgrade.
Contexts live in `~/.config/hvm/contexts.yaml` (`$XDG_CONFIG_HOME/hvm/` when
set). The URL may carry a port (`ssh://me@box:2222`); identities, jump hosts
and anything else belong in `~/.ssh/config` under a host alias. A field of
`contexts.yaml` this hvm does not know, one a newer hvm wrote or a typo in a
context entry, is named by its path, such as `theme` or
`contexts.box.color`, ignored with a warning on stderr and kept:
`hvm: contexts file PATH: ignoring unknown fields: theme`; `hvm dial-guest`,
the ProxyCommand, does not repeat it on each connection. `hvm context add`,
`use` and `rm` refuse to rewrite such a file, with
`hvm: contexts file PATH: fields this hvm does not know: theme; upgrade hvm to change contexts`,
so an older hvm never drops what a newer one wrote.

Each command opens one ssh session, which runs `hvm dial-stdio` on the host to
reach `/run/hvm/hvmd.sock` (`context add --socket PATH` names another). To pay
the handshake once rather than per command, let later commands reuse the first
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

## What lives on the host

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

Phase 1 left `/var/lib/hvm-spike` and `hvm-build/*` images behind; nothing
uses them any more and they can be deleted by hand.

## Restarts and reboots

Stopping or restarting `hvmd` leaves running VMs alone: they are separate
units. At startup hvmd reconciles every workspace that is neither stopped nor
suspended: a VM whose unit is active and whose Firecracker reports `Running`
is adopted as running; anything else is killed if needed, cleaned up and
recorded `stopped` with the reason in `last_error`. A suspended workspace has
no VM and is left alone. A suspend the restart cut off after its snapshot was
recorded ends `suspended` with the snapshot kept and no last error, its unit
gone or not; any other suspend the restart cut off ends `stopped` with its
partial snapshot removed, with `interrupted during suspend` while its unit is
still there and `unit not found after restart` when the unit is gone, as after
a host reboot. A resume the restart cut off goes back to `suspended` with
`interrupted before restore`, its snapshot kept, only when its unit is active
and its Firecracker reports `Not started`; any other resume, one whose unit
was never launched or is gone included, ends `stopped` with `interrupted
during restore` and its snapshot removed, since the guest may have written to
its disks. A snapshot take the restart cut off on a running workspace leaves
it `running` when its unit is active and its Firecracker answers: a VM
reported `Paused` is resumed, one reported `Running` is adopted, and either
has its data mount thawed; any other answer ends it `stopped` with
`interrupted during snapshot`, as does a unit still there but inactive, and
a unit gone ends it `stopped` with `unit not found after restart`. Once the
workspaces are done, every labelled snapshot still `creating`, which a
cut-off take left, is deleted with its files, and every directory under
`/var/lib/hvm/snapshots/` without a snapshot is removed, each logged as
`dropping interrupted snapshot`; the `.new` copies of the disks and the
host key pair a cut-off restore left beside a stopped workspace's files are
removed with their `.tmp` leftovers, and running the same `hvm restore`
again completes it. After a host reboot every workspace comes back `stopped`
except the suspended ones, which stay `suspended`; start them again with
`hvm start`. A suspended workspace resumes after a reboot only when the host
came back with the same Firecracker and kernel; otherwise `hvm start`
refuses it, as under "Suspend and resume", and `hvm stop` then `hvm start`
boots it cold. While hvmd runs, a VM that exits on its own (a guest
`reboot` or power-off, a crash) is noticed within one poll interval and
recorded `stopped`, with the unit's exit as `last_error` when it was not
clean. An `hvm exec` in flight when hvmd restarts ends with
`connection to guest lost`; the VM keeps running, and so does the command
until the agent sees the dropped connection and terminates it. On
`hvm stop` the agent closes its sessions before the commands end, so an
`hvm exec` in flight always ends with `connection to guest lost`.

A VM that outlives `hvm stop`'s kill fails the stop with
`hvm: stop: hvm-vm-<id>: unit still active after kill` and is
recorded `stopped` with last error `still active after kill`. Until its unit
is gone, `hvm start`, `hvm rebuild`, `hvm resize` and `hvm rm` refuse it
before any other check, as in
`hvm: start: hvm-vm-<id>: unit still active after kill`, so nothing
touches disks the VM may still write; the first of them after that releases
its jail and tap, clears the last error and goes on.

## Smoke checks

On a KVM host with Docker, after `sudo scripts/install.sh`, from the
repository root:

1. `GITHUB_TOKEN=x hvm create -f examples/ubuntu/hvm.yaml` bakes the agent
   in: the build log shows `COPY hvm-agent` and
   `RUN systemctl enable hvm-agent`.
2. `hvm start demo` returns once the agent has answered and the guest's sshd
   accepts a connection through it, within 30 s; if it never does, the start
   fails with the reason in `last_error`
   (`hvm inspect demo`) and the boot in `console.log`.
3. `hvm exec demo -- id` prints `uid=0(root) gid=0(root) groups=0(root)`.
4. `hvm exec demo -- sh -c 'exit 3'` exits 3.
5. `hvm exec demo -- cat < README.md | cmp - README.md` passes.
6. `hvm exec --user nobody demo -- id` runs as `uid=65534(nobody)`.
7. Killing the CLI during `hvm exec demo -- sleep 300` leaves no `sleep` in
   the guest: `hvm exec demo -- pgrep sleep` exits 1 within 6 s.
8. After `sudo systemctl restart hvmd`, `hvm exec demo -- id` works again and
   the workspace is still `running`.
9. `hvm stop demo` during `hvm exec demo -- sleep 300` ends the exec with
   `hvm: connection to guest lost` and exit code 125.
10. Open 32 execs,
    `for i in $(seq 32); do hvm exec demo -- sleep 300 & done; sleep 2`; a
    33rd, `hvm exec demo -- id`, fails with
    `hvm: quota exceeded: sessions: 32 open` and exit 1; `kill $(jobs -p)`, and
    after a few seconds `hvm exec demo -- id` works again.
11. `hvm stop demo; hvm start demo & sleep 0.5; hvm exec demo -- id` fails
    with `hvm: wrong workspace state: workspace is starting` and exit 1;
    `wait` and the start succeeds.
12. `hvm exec demo -- sh -c 'setsid sleep 300 & wait' &` then `kill -INT %1`
    (in an interactive shell, or after `set -m`, since `%1` needs job
    control); within 12 s
    `hvm exec demo -- journalctl -u hvm-agent --no-pager | tail -3` shows the
    session ending with `peer closed before the command exited`,
    `hvm exec demo -- id` works, and `hvm exec demo -- pgrep -x sleep` exits
    0: the escaped `sleep` lives, the session does not.
13. `hvm context add here ssh://USER@HOST && hvm context use here`, then
    checks 1 to 6 run unchanged through the tunnel and `hvm ls` lists USER's
    workspaces only. On the host itself, as root: a user `hvmtest`
    (`useradd -m`) with root's public key in its `~/.ssh/authorized_keys`
    (0700/0600) and `localhost` in root's `known_hosts`, the context at
    `ssh://hvmtest@localhost`; check 7 with `kill -INT %1` (job control, as in
    check 12) exits 130 silently; `hvm --socket /run/hvm/hvmd.sock ls` shows
    `demo` owned by hvmtest's uid. `hvm rm --force demo`,
    `hvm context rm here` and `userdel -r hvmtest` undo it.
14. `hvm exec -t demo -- bash` gives a prompt; `stty size` matches the window
    and follows a resize; Ctrl-C at `sleep 100` returns to the prompt;
    `exit 3` exits `hvm` with 3.
15. `hvm ssh demo` logs in as root for the example without prompts; `exit`
    ends it with 0; `hvm ssh demo -- id` prints the id. A workspace whose
    Dockerfile has `RUN useradd -m dev` and `USER dev` logs in as `dev`, and
    so does one with `RUN useradd -m -u 1001 dev` and `USER 1001`; one with
    `USER 1001` and no such user fails the create with
    `hvm: build provisioning layer: default user "1001" does not exist in the image`
    as its last line.
16. `hvm ssh-config demo >> ~/.ssh/config`, then `ssh demo.default.hvm id`
    works and an editor's remote-SSH to `demo.default.hvm` opens.
17. Through a context from another user or host, checks 14 and 15 again.
18. `hvm stop demo` during `hvm exec demo -- sleep 300` prints
    `connection to guest lost`, exit 125, in 10 of 10 runs.
19. Killing the CLI during `hvm exec -t demo -- bash` with `sleep 100` running
    at its prompt leaves neither `bash` nor `sleep` in the guest:
    `hvm exec demo -- pgrep -x sleep` exits 1 within 3 s.
20. `rm -rf /tmp/hvm-data && cp -r examples/ubuntu /tmp/hvm-data`,
    `cd /tmp/hvm-data`, `hvm rm --force demo` if it exists, and uncomment
    the `data` block of `hvm.yaml` with `size_gib: 2`; then
    `GITHUB_TOKEN=x hvm create -f hvm.yaml`, `hvm start demo`,
    `hvm exec demo -- touch /home/kept`, `hvm stop demo`, add
    `RUN apt-get update && apt-get install -y sl` to `Dockerfile.hvm`,
    `GITHUB_TOKEN=x hvm rebuild -f hvm.yaml` streams the build,
    `hvm start demo`, and
    `hvm exec demo -- ls /home/kept /usr/games/sl` prints both.
21. Change `size_gib` to 3, `hvm stop demo`, `hvm resize -f hvm.yaml` returns
    in seconds, `hvm start demo`, and `hvm exec demo -- df -h /home` shows
    about 3G.
22. `hvm forward demo 12222:22 & sleep 2`, then
    `bash -c 'exec 3<>/dev/tcp/127.0.0.1/12222; head -c 7 <&3'` prints
    `SSH-2.0`, then `kill %1`; and, with an sshd on the laptop,
    `hvm forward -R demo 12223:22 & sleep 2`, then
    `hvm exec demo -- bash -c 'exec 3<>/dev/tcp/127.0.0.1/12223; head -c 7 <&3'`
    prints `SSH-2.0`, then `kill %1`.
23. `hvm exec demo -- cat /run/hvm/secrets/GITHUB_TOKEN` prints `x`, and so
    do `hvm ssh demo -- 'bash -lc "echo \$GITHUB_TOKEN"'` and
    `hvm exec demo -- sh -c 'echo $GITHUB_TOKEN'`;
    `hvm exec demo -- stat -c %a:%U /run/hvm/secrets/GITHUB_TOKEN` prints
    `400:root` and `hvm exec demo -- stat -c %a:%U:%G /run/hvm/env` prints
    `440:root:root`, since the example sets no `USER`, while
    `hvm exec --user nobody demo -- sh -c 'echo $GITHUB_TOKEN'` prints an
    empty line.
24. From the repository root,
    `GITHUB_TOKEN=y hvm secrets -f examples/ubuntu/hvm.yaml` prints
    `secrets of demo updated` and `delivered`, and the `cat` of check 23 now
    prints `y`.
25. With `GITHUB_TOKEN` unset in the shell, `hvm stop demo; hvm start demo`,
    and the `cat` of check 23 still prints `y`.
26. In `/tmp/hvm-data` from check 20, `hvm stop demo`, then
    `sudo ls -l --time-style=full-iso /var/lib/hvm/vms/<id>/` with the `id`
    of `hvm inspect demo`; append `RUN rm -rf /home && ln -s /srv /home` to
    `Dockerfile.hvm`, and `GITHUB_TOKEN=x hvm rebuild -f hvm.yaml` streams the
    build, then fails with
    `hvm: invalid request: data mount /home is not a directory in the image`
    and exit 1; the same `ls` shows `rootfs.ext4` and `data.ext4` with their
    times unchanged, and `hvm start demo` still starts the workspace.
27. `hvm stop demo`, delete the line check 26 added to `Dockerfile.hvm`,
    `GITHUB_TOKEN=x hvm rebuild -f hvm.yaml` and `hvm start demo`; then
    `hvm exec demo -- unshare -m sh -c 'umount /home && ls -A /home'` prints
    nothing and exits 0: the rebuilt root disk has an empty `/home` under the
    data disk, while `hvm exec demo -- ls /home` still lists `kept`.
28. `hvm exec demo -- sh -c 'echo garbage >> /run/hvm/env'`, as root since
    the example sets no `USER`; `hvm exec demo -- printenv GITHUB_TOKEN`
    still prints `x`, and
    `hvm exec demo -- journalctl -u hvm-agent --no-pager | grep 'env file'`
    shows `msg="env file" path=/run/hvm/env line=2`.
    `GITHUB_TOKEN=x hvm secrets -f hvm.yaml` writes the file afresh.
29. From the repository root, a second workspace:
    `rm -rf /tmp/hvm-b && cp -r examples/ubuntu /tmp/hvm-b`,
    change `name: demo` to `name: demo2` in `/tmp/hvm-b/hvm.yaml`,
    `GITHUB_TOKEN=x hvm create -f /tmp/hvm-b/hvm.yaml` and
    `hvm start demo2`. Then `rm ~/.config/hvm/ssh/known_hosts`, and
    `hvm ssh demo -- true </dev/null & hvm ssh demo2 -- true; echo $?; wait $!; echo $?`
    prints 0 twice, both sessions exiting 0, with no host key warning, and
    `~/.config/hvm/ssh/known_hosts` holds two lines, for `demo.default.hvm`
    and `demo2.default.hvm`. Repeat it a few times; `hvm rm --force demo2`
    undoes it.
30. `hvm exec demo -- sh -c 'sleep 600 </dev/null >/dev/null 2>&1 & echo $! > /tmp/pid'`,
    `hvm suspend demo` returns with `hvm ls` showing `suspended`,
    `systemctl list-units 'hvm-vm-*'` showing none, and
    `/var/lib/hvm/vms/<id>/snapshot/memory` as large as the VM's memory.
    `hvm start demo` returns in under 2 s;
    `hvm exec demo -- sh -c 'kill -0 $(cat /tmp/pid)'` exits 0,
    `hvm exec demo -- curl -sS -m 5 -o /dev/null http://archive.ubuntu.com/`
    right after exits 0, the guest reaching the internet through its gateway
    at once, and `hvm exec demo -- date` is within a few seconds of the host's
    on a host whose clocksource is `tsc`, and otherwise behind by the
    suspended time.
31. `hvm exec demo -- sh -c 'echo kept > /home/ubuntu/kept; sync'` with a data
    disk from check 20, `hvm suspend demo`, `hvm stop demo` prints nothing,
    `hvm ls` shows `stopped` and the `snapshot/` directory is gone;
    `hvm start demo` boots and `hvm exec demo -- cat /home/ubuntu/kept` prints
    `kept`.
32. In `/tmp/hvm-data` from check 20, `hvm suspend demo`, then
    `GITHUB_TOKEN=x hvm rebuild -f hvm.yaml` and
    `GITHUB_TOKEN=x hvm resize -f hvm.yaml` both print
    `hvm: wrong workspace state: workspace is suspended; run hvm stop first`;
    `hvm exec demo -- id` prints
    `hvm: wrong workspace state: workspace is suspended`.
33. `hvm stop demo; hvm start demo`, so `demo` is running again after
    check 32. With hvmd restarted with `--max-snapshot-gib 1` and the
    example's 2048 MiB, `hvm suspend demo` prints
    `hvm: quota exceeded: snapshot_gib: 0 in use, 2 requested, limit 1` and
    the workspace stays `running`; `--max-disk-gib 1` alone, with no snapshot
    flag, gives the same.
34. With hvmd restarted with its usual flags and the workspace running,
    `hvm suspend demo`, then, with the `sqlite3` CLI installed,
    `sudo sqlite3 /var/lib/hvm/hvm.db "update workspaces set snapshot_kernel='0.0.0'"`,
    then `hvm start demo` prints
    `hvm: wrong workspace state: snapshot was taken with firecracker <version>
    on kernel 0.0.0; run hvm stop, then hvm start` and `hvm ls` still shows
    `suspended`; `hvm stop demo` then `hvm start demo` boots.
35. A workspace left from v0.2.0: `hvm start` prints
    `hvm: agent: protocol 4 not supported; run hvm rebuild` and one
    `GITHUB_TOKEN=x hvm rebuild -f hvm.yaml` makes it start.
36. In `/tmp/hvm-data` from check 20, with `demo` running on its 10 GiB root
    disk and the 3 GiB data disk of check 21,
    `hvm exec demo -- sh -c 'sleep 600 </dev/null >/dev/null 2>&1 & echo $! > /tmp/pid'`,
    then `hvm snapshot take demo clean` returns within a few seconds with
    `hvm snapshot ls` showing `clean demo 13 GiB ... ready` and
    `/var/lib/hvm/snapshots/<id>/rootfs.ext4` present;
    `hvm exec demo -- sh -c 'kill -0 $(cat /tmp/pid)'` exits 0 and `hvm ls`
    shows `running`.
37. `hvm clone clean demo2` prints nothing and `hvm ls` shows `demo2`
    `stopped` on the next free /30, `172.16.0.6/30` when `demo` is the only
    other workspace; `hvm start demo2` boots;
    `hvm ssh demo2 -- hostname` prints `demo2`,
    `hvm ssh demo2 -- ip -4 addr show eth0` shows that address, and
    `hvm exec demo2 -- cat /home/ubuntu/kept`, the file `demo` got in
    check 31, prints `kept`;
    `hvm exec demo2 -- cat /run/hvm/secrets/GITHUB_TOKEN` prints `x`.
38. `hvm exec demo -- rm /home/ubuntu/kept`, then
    `hvm restore demo clean` prints
    `hvm: wrong workspace state: workspace is running; run hvm stop first`;
    `hvm stop demo`, `hvm restore demo clean`, `hvm start demo`, and
    `hvm exec demo -- cat /home/ubuntu/kept` prints `kept`.
39. `hvm rm demo2 --force`; `hvm snapshot ls` still lists `clean`;
    `hvm clone clean demo2` works again.
40. `hvm snapshot rm clean` prints nothing; `hvm snapshot ls` prints its
    header only; `hvm clone clean demo3` prints
    `hvm: snapshot clean not found`.
41. With hvmd restarted with `--max-snapshot-gib 5`,
    `hvm snapshot take demo clean` prints
    `hvm: quota exceeded: snapshot_gib: 0 in use, 13 requested, limit 5` and
    nothing is under `/var/lib/hvm/snapshots/`; restart hvmd with its usual
    flags afterwards.
42. A workspace left from 6a: `hvm start` prints
    `hvm: agent: protocol 6 not supported; run hvm rebuild` and one
    `GITHUB_TOKEN=x hvm rebuild -f hvm.yaml` makes it start.
43. From the repository root,
    `GITHUB_TOKEN=x hvm create -f examples/almalinux/hvm.yaml` builds
    `FROM almalinux:9`, the build log showing `family: rhel`, and `hvm ls`
    shows `alma stopped`.
44. `hvm start alma` returns within 30 s;
    `hvm exec alma -- cat /etc/os-release` names AlmaLinux, as in
    `NAME="AlmaLinux"`, and `hvm exec alma -- cat /proc/cmdline` shows
    `selinux=0 ip=<address>::<gateway>:255.255.255.252::eth0:off`, with
    the address `hvm ls` shows for `alma` without its `/30`.
45. `hvm ssh alma -- true` exits 0 without prompts or a host key warning.
46. On the host, `curl -sS http://<address>:8080/` with `alma`'s address
    prints `hello from hvm`, the example's hello service.
47. `hvm exec alma -- sh -c 'sleep 600 </dev/null >/dev/null 2>&1 & echo $! > /tmp/pid'`,
    `hvm suspend alma` returns with `hvm ls` showing `alma suspended`;
    `hvm start alma` returns and
    `hvm exec alma -- sh -c 'kill -0 $(cat /tmp/pid)'` exits 0.
48. `hvm snapshot take alma clean`, `hvm clone clean alma2` and
    `hvm start alma2` boot a clone: `hvm exec alma2 -- hostname` prints
    `alma2` and `hvm exec alma2 -- ip -4 addr show eth0` shows the address
    `hvm ls` gives `alma2`, its own, and not `alma`'s. `hvm rm --force alma2`
    and `hvm snapshot rm clean` undo it.
49. In an empty directory, a `Dockerfile.hvm` holding `FROM alpine` and an
    `hvm.yaml` holding `name: alp`: `hvm create -f hvm.yaml` builds the
    Dockerfile, then prints
    `hvm: invalid request: unsupported base image: alpine; supported families: debian, rhel`
    and exits 1; `hvm ls` lists no `alp` and `docker image ls` shows no
    `hvm/<uid>/alp` image.
50. In `/tmp/hvm-data` from check 20, `hvm stop demo`, then `hvm resize`
    with no `-f` prints `resized demo (<id>)`; in an empty directory,
    `hvm resize` prints
    `hvm: no -f given and no hvm.yaml in the current directory` and exits 2.

## Measured boot time

Measured in phase 1 on the development KVM host (Firecracker v1.17.0, kernel
6.18.51, 2 vCPUs, 2 GiB, `FROM ubuntu:24.04`):

| Phase | Time |
| --- | --- |
| Build, first run / cached | 26.1 s / 2.0 s |
| Root disk (extract, finalize, mkfs) | 1.4 s |
| `vmm.Start` to root prompt | 2.5–2.7 s |
| Guest `systemd-analyze` | 0.93 s kernel + 0.98 s userspace = 1.91 s |
| Ctrl-] to spike exit | 0.5–0.7 s |

## Known limitations

- A workspace keeps the agent it was built with until `hvm rebuild`, which
  bakes the current one. Protocol 7 is current: `hvm start` refuses a
  workspace built with protocol 6 or older, every workspace of 6a and
  before among them, as in `agent: protocol 6 not supported; run hvm rebuild`,
  or `protocol 4` for one built by v0.2.0, and one rebuild makes it start.
  One that was running when hvmd was upgraded stays `running`, and every
  exec, ssh and forward fails with
  `guest unreachable: protocol 6 not supported; run hvm rebuild`, and
  `hvm suspend` and `hvm snapshot take` with
  `freeze: protocol 6 not supported; run hvm rebuild`, leaving it running,
  until it is stopped, rebuilt and started.
- A snapshot carries the agent its source was built with. A workspace cloned
  or restored from a snapshot taken before an upgrade that changed the
  protocol fails `hvm start` with
  `agent: protocol <n> not supported; run hvm rebuild`; one rebuild makes it
  start, keeping its data disk but replacing the root disk the snapshot
  gave it.
- A clone shares its source's ssh host key and machine-id, and so does a
  workspace restored from another workspace's snapshot, which takes that
  workspace's key with the disks and its machine-id with the root disk,
  since the agent never writes the machine-id. `hvm ssh` records the key
  under each workspace's own name, so both log in, but the key does not
  tell the two guests apart, and a service keyed on the machine-id sees
  them as one machine; a rebuild gives either a machine-id of its own and
  keeps the key. A clone of a workspace built before phase 6a, between its
  first boot and the agent's setup, under a second, also holds its source's
  address on its own tap, the owner's VM briefly wearing the owner's other
  VM's address and nothing else; one built since boots with its own address
  only.
- The agent writes the workspace's hostname and DNS into `/etc/hostname`,
  `/etc/hosts` and `/etc/resolv.conf` at every start and every
  `hvm secrets` delivery, writing only the files that differ, so a hand edit
  of those files in the guest is undone then; DNS servers are changed in
  `hvm.yaml`'s `network.dns` and applied with `hvm resize`. A workspace built
  before phase 6a also has its agent write
  `/etc/systemd/network/10-eth0.network` and keeps networkd running, setting
  the address the kernel already set, until its next `hvm rebuild`.
- `hvm snapshot take` of a running workspace pauses it for as long as the
  copy takes, and the host filesystem under `--data-dir` decides how long
  that is: on ext4, where the copy reads and writes every block in use on
  the disks, it grows with what is on them; on xfs and btrfs the copy is a
  reflink and the pause is well under a second. Sessions stall during the
  pause and new ones are refused; a take of a stopped workspace pauses
  nothing.
- A suspended workspace's snapshot is restored only on the host that took
  it, by the same Firecracker version on the same host kernel; after an
  upgrade of either, `hvm stop` then `hvm start` is the way on, a cold boot
  that loses what ran in the workspace but nothing written to its disks
  before the suspend.
- On arm64 the guest clock stays behind by the time spent suspended after a
  resume, until something in the guest corrects it: Firecracker's
  `clock_realtime` adjustment is x86_64 only. The same holds on an x86_64
  host whose clocksource is not `tsc`, a host that is itself a VM on
  `kvm-clock` for instance, since Firecracker records a realtime clock in the
  snapshot only on `tsc`; check
  `/sys/devices/system/clocksource/clocksource0/current_clocksource`.
- A resumed workspace's jail keeps its snapshot's memory file, up to the
  VM's memory size of disk under `--jailer-dir`, until the next stop.
- `--jailer-dir`, `/srv/jailer` by default, must be on the filesystem of
  `--data-dir`, and on the same mount of it, not a bind mount, since the
  root and data disks are hard-linked into the jail, never copied. On a host
  where the two differ, `/var` on its own partition for instance,
  `hvm start` refuses with
  `prepare jail: rootfs.ext4: jail and disks on different filesystems; put --jailer-dir on the filesystem of --data-dir`,
  leaving the workspace as it was. Stop every running workspace, suspended
  ones may stay, then restart hvmd with a `--jailer-dir` on that filesystem,
  such as `/var/lib/hvm-jailer`. A workspace still running at that restart
  is killed, recorded stopped with `api socket unreachable`, and its old jail
  under the previous base must be removed by hand.
- The data mount is frozen while a workspace is suspended. A suspend whose
  freeze does not answer within 60 s, the guest's `sync` included, is
  abandoned with the workspace running, and hvmd thaws the mount, but a thaw
  that does not reach the agent either can leave the guest with a frozen data
  mount, every write to it blocked, until `hvm stop` then `hvm start`, or a
  retried `hvm suspend`.
- Workspaces created before phase 4a-2 have no ssh host key; `hvm rebuild`
  gives them one, after which they start.
- Disks only grow: `hvm rebuild` and `hvm resize` refuse a smaller `disk_gib`
  or `size_gib`, and a YAML that drops `data`. After a grow cut off or
  failed halfway, a disk's file can be larger than its row; both then
  refuse a `disk_gib` or `size_gib` below the file's size, before any build
  or grow, and name the remedy, as in
  `data.ext4 is 25 GiB on disk; refusing to shrink it to 22 GiB; set size_gib to at least 25`.
- A successful `hvm rebuild` leaves the previous image on the host, untagged,
  until `docker image prune` removes it; HVM does not.
- A numeric `USER`, such as `USER 1001`, is resolved to its name with
  `getent passwd` in the image at create. When the image has no `getent` or
  the lookup fails, the digits are kept and `hvm ssh` passes `-l 1001`, which
  sshd rejects because it looks users up by name; pass `--user NAME` or set a
  context `user`. The create still checks that the uid exists in the image.
- Guests reach the host only through `hvm forward -R`, which lets a guest
  port reach a laptop port; nothing else on the host is reachable from a
  guest.
- Quotas are host-wide per user; there is no per-user override.
  `hvm rebuild` and `hvm resize` reserve the new sizes before they grow a
  disk, so a grow that takes minutes holds no other user's create back. A
  rebuild checks the quota twice: before its build and after it.
- A grow cut off halfway, as when hvmd restarts during `hvm resize`, leaves
  the new sizes reserved; running the same `hvm resize` again completes it,
  since what must grow is read from each disk's filesystem.
- `hvm secrets` resolves again from the YAML and the secrets file on the
  machine it runs on; hvmd stores values, not sources, so there is no
  re-resolve from stored sources.
- A default user whose primary group is shared, such as `users`, lets the
  other members of that group read `/run/hvm/env`, the exported secrets;
  Debian, Ubuntu and RHEL give each user a group of its own.
- uids and gids 10000–26383 are reserved for VMs (10000 + network index);
  do not give them to users.
- A guest `reboot` stops the workspace; it is not booted again.
- Guest images are Debian, Ubuntu, AlmaLinux, Rocky Linux, RHEL or
  CentOS Stream 9 and later. The release 8 images are refused, RHEL 8,
  CentOS Stream 8, AlmaLinux 8 and Rocky Linux 8 among them: their
  `sshd_config` lacks the
  `Include /etc/ssh/sshd_config.d/` line the drop-in with hvm's
  loopback-only settings needs, and the build fails with
  `hvm: sshd_config lacks Include /etc/ssh/sshd_config.d`, as does any image
  whose `sshd_config` lacks it. Other distributions fail with
  `hvm: invalid request: unsupported base image: <id>; supported families: debian, rhel`
  after the user's Dockerfile has built and before the provisioning layer
  builds. Fedora is detected as RHEL-family and untested. Any image whose
  `ID_LIKE` names one of the listed IDs, `debian`, `ubuntu`, `rhel`,
  `centos`, `fedora`, `almalinux` or `rocky`, as Linux Mint, Amazon Linux
  2023 and Oracle Linux do, is accepted too and untested.
- The guest's address, gateway and netmask arrive on the kernel command
  line, so a Dockerfile that installs and enables NetworkManager, `ifupdown`
  or another network manager may take `eth0` over and drop them; leave
  `eth0` alone. A guest kernel of your own needs `CONFIG_IP_PNP` and
  `CONFIG_SECURITY_SELINUX_BOOTPARAM`, as `docs/INSTALL.md` says.
