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
HVM puts on the host, upgrading, uninstalling and troubleshooting. A
workspace whose `hvm.yaml` names no resolvers gets hvmd's `--default-dns`,
`1.1.1.1` unless the host's administrator gives another comma-separated
list, as `--default-dns 10.0.0.2,10.0.0.3` for a host behind corporate
resolvers.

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
hvm apply -f hvm.yaml                    # plan and run what the YAML needs: create, stop, rebuild, resize, secrets, start; --dry-run prints the plan
hvm create -f hvm.yaml                   # build the image and register the workspace; the build streams
hvm apply --name web-2 -f hvm.yaml       # the name from the flag in place of the YAML's; create, rebuild, resize and secrets take --name too
hvm rebuild -f hvm.yaml                  # stopped workspace: a fresh build and root disk; the data disk is kept
hvm rebuild --drop-data -f hvm.yaml      # the same for a YAML that no longer declares data: the data disk is removed
hvm resize -f hvm.yaml                   # stopped workspace: resources and disk sizes without a build; disks only grow
hvm secrets -f hvm.yaml                  # resolve the YAML's secrets here and store them; a running workspace gets them at once
hvm secrets --check -f hvm.yaml          # resolve each secret here and report ok or missing, no values, nothing sent
hvm ls                                   # NAME STATE ADDRESS VCPUS MEMORY DISK
hvm inspect demo                         # one workspace as JSON, last_error, create_pending, data_create_pending, env, workdir, image_env, image_workdir, context_digest and agent_protocol included, and memory while it runs
hvm start demo                           # boot, or resume a suspended workspace, then run its hooks
hvm stop demo                            # --grace 10s before it is killed; discards a suspended workspace's snapshot
hvm suspend demo                         # snapshot memory and state to disk and free them; hvm start resumes
hvm reclaim demo                         # squeeze a running workspace's file cache back to the host; see "Memory"
hvm snapshot take demo clean             # copy its disks to a labelled snapshot; a running one pauses for the copy
hvm snapshot ls                          # LABEL SOURCE SIZE CREATED STATE
hvm snapshot rm clean
hvm clone clean demo2                    # a new stopped workspace from the snapshot, spec and secrets included
hvm restore demo clean                   # stopped workspace: its disks replaced by the snapshot's
hvm rm demo                              # --force stops it first
hvm logs -f demo                         # the serial console; Ctrl-C to leave
hvm exec demo -- id                      # run a command in the guest; exit code is the command's
hvm exec --user nobody demo -- id        # as another guest user; --workdir DIR sets the directory over the configured workdir, '~/DIR' under the user's home
hvm exec demo -- cat < file              # stdin is forwarded when it is not a terminal; --stdin forces it
hvm exec -t demo -- bash                 # an interactive shell; -t gives the command a terminal
hvm ssh demo                             # log in as the image's USER through the guest's sshd, your ssh agent forwarded; -- passes ssh arguments, -- -a turns forwarding off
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

Without `-f`, `apply`, `create`, `rebuild`, `resize` and `secrets` read
`hvm.yaml` in the current directory and exit 2 when there is none.
`--socket PATH` or `$HVM_SOCKET` picks another local daemon socket;
`--context NAME` or `$HVM_CONTEXT` picks a context over the current one. A
flag beats the other's variable, and both flags, or both variables without
a flag, are a usage error. Root may pass `--owner UID` to act on another
user's workspaces; `hvm ls` as root lists everyone's, with an OWNER column.

Errors print as `hvm: <message>` and exit 1, or 2 for a usage error, 125
when the guest refuses a session or the connection to it is lost, and 130
silently on interrupt. `hvm exec` exits with the command's own code.

## Apply

`hvm apply -f hvm.yaml` brings the workspace the YAML names in line with the
YAML and leaves it running, without you working out which of `create`,
`stop`, `rebuild`, `resize`, `secrets` and `start` the change takes. With
`--name NAME` the plan is for the workspace NAME instead of the one the YAML
names. It resolves the secrets as `hvm create` does, from `hvm.secrets.yaml`
or `--secrets FILE`, packs the build context, asks hvmd for a plan, prints
it, then runs its steps through the same requests as the commands of the
same names:

```
plan for demo:
  stop: workspace is running
  rebuild: build context changed
  start
```

The steps come in this order, each only when it is needed:

- `create: no such workspace`, then `start` and nothing else, since a
  create carries the whole YAML.
- `stop`, with `workspace is running` or `workspace is suspended`, before
  a rebuild or a resize, or when `on_create` or `on_data_create` has yet
  to succeed, so the start after it runs the hook again;
  `on_create pending` or `on_data_create pending` is the reason when that
  is all a running workspace needs, `on_create` named when both are. A
  suspended workspace loses its memory state, as with `hvm stop`.
- `rebuild`, with the first reason that holds: `image unknown`, for a
  workspace built before apply existed, which has no recorded digest;
  `agent outdated`, when the workspace was built with a guest agent of
  another protocol than hvmd's, as after an hvmd upgrade, the protocol it
  was built with showing as `agent_protocol` in `hvm inspect`;
  `build context changed`; `build secret changed`, when a secret the
  Dockerfile mounts has another value, see "Build secrets";
  `hvm.yaml adds a data disk`;
  `data disk dropped; /home will be lost`; `data disk is missing`. A
  rebuild carries the whole YAML and the secrets, so a plan with one has
  no resize and no secrets step.
- `resize`, naming what changed in the order `vcpus`, `memory_mib`,
  `disk_gib`, `data.size_gib`, `data.mount`, `dns`, `hooks`, `env` and
  `workdir`, the sizes and the mount with both values, as in
  `resize: memory_mib 2048 to 4096, disk_gib 10 to 20`. `dns` compares
  the resolvers hvmd fills in, so after the host's administrator changes
  `--default-dns`, every workspace whose YAML names no `dns` plans
  `resize: dns` at its next apply.
- `secrets: N declared` whenever the YAML declares secrets other than
  `build_only` ones, which N does not count, and no create or rebuild is
  planned. The plan never sees a value, so the step always runs; values the
  workspace already has change nothing and run no hook, unless an earlier
  delivery or `on_secrets` hook failed, in which case the step delivers
  and runs the hook again; see "Secrets". A YAML that declares none, its
  secrets all `build_only` or its last one dropped, plans
  `secrets: none declared, N stored` while the workspace stores N, and the
  step clears the stored set, as `hvm secrets` from that YAML does; after
  a clear whose delivery or `on_secrets` hook failed, with nothing left
  stored, it plans `secrets: none declared, delivery pending` and tries
  again.
- `start` when the workspace is stopped or a stop is planned, unless
  `--no-start` is given.

A plan holding nothing but a start, or nothing at all, prints
`no changes for demo`, then `  start` when there is one. A second
`hvm apply` with nothing edited therefore plans `no changes for demo` only
for a YAML without runtime secrets; one that declares secrets other than
`build_only` ones plans `secrets: N declared` alone, and that step prints
`secrets of demo unchanged`. A suspended workspace with nothing to change
plans nothing and stays suspended; with secrets declared it plans the
secrets step alone, which the next start delivers. `--dry-run` prints the
plan and exits 0, whatever it holds.

Without `--dry-run`, apply prints `apply: STEP` before each step, then the
step's output as its command prints it, the build log or the hooks, and
its line: `created demo (<id>)`, `stopped demo`, `rebuilt demo (<id>)`,
`resized demo (<id>)`, `secrets of demo updated` or
`secrets of demo unchanged`, `started demo`. It ends with `applied demo`
and exit 0, the workspace running unless `--no-start` was given.

hvmd records a digest of the build context at every create and rebuild,
which `hvm inspect` shows as `context_digest`, `sha256:` and 64 hex
digits, empty for a workspace built before apply existed. It covers the
Dockerfile's name and every packed file's path, mode, link target, size
and content, not owners or modification times, so a `touch` changes
nothing and a comment added to the Dockerfile plans a rebuild. A snapshot
keeps its source's digest, and a clone or a restore takes the snapshot's.

A plan that would remove the data disk, the YAML no longer declaring
`data`, is printed and then refused, nothing run:

```
hvm: data disk would be dropped; run with --drop-data to lose /home
```

and exit 1. `hvm apply --drop-data` runs it, losing the disk's contents as
`hvm rebuild --drop-data` does; see "Data disk".

A step that fails prints its own `hvm:` line, as its command would, then
`hvm: apply stopped at rebuild; run hvm apply again to continue`, with the
failed step's name, and exits 1, or 125 when the connection to hvmd was
lost; Ctrl-C exits 130 silently, the step under way handling it as its
command does. The workspace is left as that command leaves it, and running
`hvm apply` again plans from where it stands and carries on: after a failed
`on_create`, the workspace running with `on_create` pending, the next apply
plans `stop: on_create pending` and a `start` that runs it again, and after
a failed `on_data_create`, `stop: on_data_create pending`.

Apply takes the workspace's lock for one step at a time, as separate
commands would, so another command can slip in between two steps; the
next apply plans from whatever it left. It packs the build context for
the digest on every run, and a second time for the upload when it creates
or rebuilds. hvmd records the protocol of the agent each create and
rebuild bakes in, so after an hvmd upgrade whose agent needs a rebuild the
next apply plans `rebuild: agent outdated`; a workspace built by a release
before that record existed shows `"agent_protocol": 0` and plans it only
once a start or an `hvm secrets` delivery has refused its agent, as
"Known limitations" says.

`hvm apply` and the `unchanged` line of `hvm secrets` need an `hvm` and an
`hvmd` of the same release: an older `hvm` cannot plan, and an older `hvmd`
has no plan route.

## Workspace files

`hvm.yaml` names the workspace and may set `build.context` (default `.`,
relative to the YAML), `build.dockerfile` (default `Dockerfile.hvm`),
`resources` (2 vCPUs, 2048 MiB, 10 GiB root disk by default), `network.dns`
(the host's default, `1.1.1.1` unless hvmd runs with `--default-dns`),
`data`, `env`, `workdir`, `hooks` and `secrets`, described below.
A name is 1 to 31 lower-case letters, digits and `-`, starting with a
letter, unique per user.

One `hvm.yaml` can make several workspaces: `--name NAME` on `hvm create`,
`hvm apply`, `hvm rebuild`, `hvm resize` and `hvm secrets` replaces the
YAML's `name`, which may then be left out of the file. `hvm apply --name
web-1` and `hvm apply --name web-2` give two workspaces of the same
Dockerfile, resources, hooks and secrets, each with the given name as its
hostname and its `HVM_WORKSPACE`, and each planned on its own. They share
the `hvm.secrets.yaml` beside the YAML unless `--secrets` names another.
Every later command that reads the YAML needs the flag again: without it
the command acts on the workspace the YAML names. A manifest meant for
several workspaces is therefore best written without `name`, where a
forgotten flag fails as
`hvm.yaml: name: must match ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$, got ""`
instead of rebuilding one of them. A NAME that does not fit, the empty one
included, as `--name "$N"` with `N` unset gives, is refused as
`hvm: --name: must match ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$, got "NAME"`
with exit 2, before anything is read or sent.

The build context is packed on the machine running
`hvm` and honours `.dockerignore`. It never includes the `hvm.yaml` that
`-f` names, nor the secrets files: the one `--secrets FILE` names and the
`hvm.secrets.yaml` beside that `hvm.yaml`. An edit of the YAML therefore
never changes the build context's digest, though a change such as adding
`data` still plans a rebuild; another `hvm.yaml` in the context, beside a
YAML of another name given to `-f`, is packed like any file. An unknown
key is an error. `hooks` maps `on_create`, `on_data_create`, `on_start`
and `on_secrets` each to a list of shell commands, at most 64 a hook and
4096 bytes a command, and `timeout` to a limit for each command;
`on_data_create` needs a `data` key, refused without one as
`hvm.yaml: hooks.on_data_create: needs a data disk`. `hooks.env` maps
names to strings that every hook command gets on top of the workspace's
environment, under the rules of `env` below. `hooks.workdir` is the
directory every hook command runs in, under the rules of `workdir` below,
and must exist when the command starts. "Hooks" below says when each hook
runs and how the two keys apply.

`env` maps variable names to strings that hooks, `hvm exec` and login
shells get on top of the image's `ENV`: at most 64 entries, a name of
letters, digits and `_` not starting with a digit, a value of at most 4096
bytes. `HOME`, `USER`, `HVM_WORKSPACE`, `HVM_HOOK`, `SSH_AUTH_SOCK` and
`SSH_AUTH_SOCK_FORWARDED` are reserved, since the agent sets them, while
`PATH`, `LANG` and `TERM` may be set. `$NAME` and `${NAME}` in a value
expand in the guest at every start, against `PATH`, `HOME`, `USER`, `LANG`
and `HVM_WORKSPACE` of the default user, the image's `ENV` entries and the
YAML's entries before it in name order; an unknown name expands to
nothing, and a `~` is kept as it is, so `$HOME` is the way to name the
home. `workdir` is where hooks and `hvm exec` start, in place of the
image's `WORKDIR`: an absolute, clean path, or `~/` for the home of the
user a command runs as, as `~/app` for a directory under it. A refused
entry reads as `hvm.yaml: env.HOME: name is reserved`,
`env.NAME: name must match [A-Za-z_][A-Za-z0-9_]*`,
`env.X: value is longer than 4096 bytes`,
`env: 65 entries is over the limit of 64` or
`workdir: must be an absolute path or start with ~/`. Both keys apply
without a build, through `hvm resize` or `hvm apply`; "Start, exec and
ssh" says how commands see them. `env` is not for secrets: the guest
writes it to `/etc/hvm/env`, which every user in the guest can read, and
`hvm inspect` prints it; a value that must stay private belongs in
`secrets`.

`Dockerfile.hvm` is a plain Dockerfile `FROM` a Debian, Ubuntu, AlmaLinux,
Rocky Linux, RHEL or CentOS Stream 9 image. Once it has built, HVM reads the
image's `/etc/os-release`, writes `family: debian` or `family: rhel` to the
build log, and adds its provisioning layer: systemd as init, the guest
agent, an sshd listening on loopback only with the owner's key and the
workspace's host key, and the `profile.d` snippets that give login shells
the environment and the exported secrets. Services enabled in the image
start at every boot, as on any systemd host; `CMD` and `ENTRYPOINT` are
ignored. HVM also reads the image's `ENV` and `WORKDIR` once the Dockerfile
has built, which `hvm inspect` shows as `image_env` and `image_workdir`:
hooks and `hvm exec` get both, and login shells the `ENV`; a change to
either takes a rebuild, which `hvm apply` plans from the Dockerfile. The
image's `USER`, a name or a uid that exists in the image, is the workspace's
default user: `hvm ssh` and `hvm exec` run as it and it owns the secrets;
without one, root. An image from another distribution fails the create after
the Dockerfile has built, with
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
the image's own services have begun. Setup that needs it belongs in a hook,
which runs once the disk is mounted; a service that needs it must wait for
it, as with
`ExecStartPre=sh -c 'until mountpoint -q /home; do sleep 1; done'`.

Setup of what lives on the disk, a clone or a dependency install under
`/home`, belongs in `hooks.on_data_create`, which runs once per data disk,
at the first start after hvmd makes the disk: at `hvm create` with a
`data` key, at the rebuild that adds `data`, and at a rebuild that
recreates a missing `data.ext4`. It never runs for a disk that already
exists, so adding the hook to the YAML of a workspace that has a disk
plans a hooks change and nothing more; to run it again, drop the disk with
`hvm apply --drop-data -f nodata.yaml`, a copy of the YAML without `data`
and the hook, which needs the key, then `hvm apply -f hvm.yaml`, which
makes a fresh disk. "Hooks" says how it runs.

`hvm rebuild` applies every change in the YAML to the stopped workspace the
YAML names and streams its build; `hvm resize` applies the vCPUs, memory,
DNS, mount, disk sizes, hooks, `env` and `workdir` without a build, in
seconds. Only a rebuild makes `on_create` pending again, as it gives a
fresh root disk, and `on_data_create` becomes pending only when hvmd
makes a data disk.
Adding `data` to an existing workspace takes a rebuild, and shrinking a
disk is refused. Neither starts the workspace; `hvm apply` picks the one
the change needs and starts it. `hvm ls` shows DISK as `10+20 GiB` for a
workspace with a data disk.

Removing `data` from the YAML of a workspace that has the disk takes
`hvm rebuild --drop-data -f hvm.yaml`, or `hvm apply --drop-data`: the
rebuild removes the data disk once the new root disk is in place, and
everything on it is lost. Without the flag the rebuild, and a resize from
the same YAML, is refused with

```
hvm: invalid request: hvm.yaml has no data disk but the workspace has one; run hvm rebuild --drop-data to lose /home, or hvm apply --dry-run to see the plan
```

A failed build leaves the disk in place. A `hvm snapshot take` before the
drop is the way back: `hvm restore` of that snapshot brings both disks back.

## Start, exec and ssh

`hvm start` boots the workspace until the guest agent has mounted the data
disk, written the secrets, and the guest's sshd accepts a connection,
within 30 s, then runs the workspace's hooks and returns, so a `running`
workspace takes `hvm ssh` at once and has its setup done. An image whose
sshd never answers fails the start with
`agent: sshd did not answer within 30s`; the reason is in `last_error` of
`hvm inspect` and the boot in `hvm logs`.

`hvm exec` runs one command in the guest, as the default user unless
`--user` says otherwise, without a terminal unless `-t` is given, which
needs a terminal on `hvm`'s own stdin and stdout. `--` is required, so the
command's flags are never parsed by `hvm`. Stdin is forwarded when it is
not a terminal. The exit code is the command's. A session in flight when
the workspace stops, or when hvmd restarts, ends with
`connection to guest lost` and exit 125, and the agent terminates the
command.

Every `hvm exec` and every hook command gets its environment in this
order, a later entry replacing an earlier one of the same name: `PATH` as
the agent's
`/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`, `HOME`,
`USER`, `LANG=C.UTF-8` and `HVM_WORKSPACE`, for the user it runs as; the
image's `ENV` entries, then the YAML's `env` entries in name order, which
the agent writes to `/etc/hvm/env` at every start, a YAML name replacing
the image's entry of that name; the exported secrets, for root and the
default user; then, for a hook, the `hooks.env` entries in name order and
`HVM_HOOK`; and `TERM` under `-t`. A bare command name is looked up along
the `PATH` that results, so a tool the Dockerfile puts on its `ENV PATH`
runs by name. The agent leaves out an image `ENV` entry whose name is not
a shell variable name, as `ENV foo.bar=1`, which Docker accepts, and one
naming a variable it sets, `HOME`, `USER`, `HVM_WORKSPACE`, `HVM_HOOK`,
`SSH_AUTH_SOCK` or `SSH_AUTH_SOCK_FORWARDED`, logging
`image env entry skipped` with the name each time it writes
`/etc/hvm/env`. The YAML's values are expanded once, for the default user,
so another user sees the default user's `$HOME` in them. A tool installed
under `~/.local/bin` by a hook, as `pip install --user` and the poetry
installer do, runs by name once the YAML says

```yaml
env:
  PATH: $HOME/.local/bin:$PATH
```

the `$PATH` there being the image's. A `~` in a value is kept as it is,
and the agent skips a `PATH` entry that is not absolute, so write `$HOME`.

The working directory is `--workdir` when given, which must exist, a leading
`~/` resolved against the home of the user the command runs as, so
`--workdir '~/app'` names `app` under that home in the guest, quoted so that
the local shell leaves the `~` alone; a hook runs in `hooks.workdir`
instead, see "Hooks". Otherwise the YAML's `workdir`, else the image's
`WORKDIR`, which the agent writes to `/etc/hvm/workdir`, `~/` resolved
against the home of the user the command runs as, when it is a directory;
otherwise that user's home, else `/`. A configured directory that does not
exist yet, as a `workdir: ~/app` that an `on_data_create` clone makes, falls
back to the home without failing the command, the agent writing a warning
that names it to its own log, in the guest's journal:
`journalctl -u hvm-agent` in the guest shows it. Each command reads both
files afresh, so the hook command after the clone already starts in `~/app`.

`hvm ssh` logs into a running workspace with the system `ssh`, which must be
on PATH, through `hvm dial-guest` as its `ProxyCommand`: the guest's sshd is
reached through the agent, never over the network. The first run fetches the
owner's key from hvmd into `~/.config/hvm/ssh/<context>/`, and every run
rewrites the workspace's line in `~/.config/hvm/ssh/known_hosts`, so a
re-created workspace just works and ssh never asks whether to trust a host.
The login user is `--user`, else the context's `user`, else the image's
`USER`, else root. A login lands in the user's home directory, as any ssh
login does, whatever the `workdir`. A login shell sources `/etc/hvm/env`
through `/etc/profile.d/hvm-env.sh`, before the exported secrets, so it gets
the image's `ENV` and the YAML's `env`, a `PATH` among them replacing
sshd's; a non-login shell, as `hvm ssh demo -- cmd` runs, gets them
through `bash -l`. The exit code is ssh's, 255 on a connection failure.
Arguments after `--` go to ssh. Your ssh agent is forwarded into
the guest by default, as `-o ForwardAgent=yes`, so `git` and `ssh` there use
the keys of the machine running `hvm`; it also means any process in the
guest, code an agent runs there included, can sign with those keys while the
session is open. `hvm ssh NAME -- -a` turns forwarding off for one session,
and with no agent running ssh forwards nothing and says nothing. A process
started from an `hvm ssh` login inherits that session's forwarded socket,
which sshd removes when the laptop sleeps and the session dies, so a
long-running process such as an AI agent goes keyless. A secret flagged
`ssh_key: true` gives the workspace an agent of its own that such a process
keeps; see "Secrets". `hvm ssh-config [NAME...]` prints a `~/.ssh/config`
stanza for the alias `NAME.<context>.hvm` of each named workspace, or of
every one, with absolute paths and the context pinned, so the stanza works
from an editor whatever its environment; its `ForwardAgent yes` line
forwards the agent the same way, and removing the line turns it off.

`hvm forward demo 8080:3000` runs `ssh -N` through the same path, so the
laptop's `127.0.0.1:8080` reaches the guest's `127.0.0.1:3000` until
Ctrl-C. Each SPEC is `PORT`, the same number on both ends, or
`LOCAL:REMOTE`, and a command takes several; both ends listen and connect
on loopback only. `-R` turns every SPEC around: `hvm forward -R demo 5432`
lets the guest's `127.0.0.1:5432` reach the laptop's. Arguments after `--`
go to ssh, so its own `-L` and `-R` forms stay available. `hvm forward`
passes `-o ForwardAgent=yes` as `hvm ssh` does, but `ssh -N` opens no
session, so the forwarded agent reaches nothing there; the option is kept
for symmetry. Each forward and each ssh holds one session under the
per-user session cap, 32 by default.

### Copying files

`rsync` and `scp` reach the guest as `hvm ssh` does, through the stanza
`hvm ssh-config` prints, given to ssh with `-F`:

```sh
hvm ssh-config demo > demo.ssh
rsync -a -e "ssh -F demo.ssh" ./src/ demo.default.hvm:src
scp -F demo.ssh notes.txt demo.default.hvm:/tmp/
```

`./src/` with its slash copies the directory's contents into `~/src`;
without it, rsync copies the directory itself there, making `~/src/src`.
With the stanza appended to `~/.ssh/config` once, `-e` and `-F` can be
left out. `rsync` must be installed in the guest as well; `scp` needs only
the guest's sshd. Each copy holds one session, as an ssh does.

## Hooks

The `hooks` key gives setup that needs the data disk or the secrets a place
in `hvm.yaml`, run by hvmd in the guest at fixed points of the workspace's
life:

```yaml
hooks:
  timeout: 10m                  # each command's limit; absent means none
  on_create:                    # once per root disk: after create and after each rebuild
    - curl -fsSL https://github.com/acme/app/raw/main/install-tools | sh
  on_data_create:               # once per data disk: the first start after hvmd makes it
    - GIT_SSH_COMMAND='ssh -o StrictHostKeyChecking=accept-new' git clone git@github.com:acme/app ~/app
    - cd ~/app && poetry install
  on_start:                     # after every boot, after on_create and on_data_create
    - ~/app/scripts/warm-cache
  on_secrets:                   # after hvm secrets delivers to a running workspace, and at
                                # the next start, after the others, when that one failed
    - ~/app/scripts/reload-secrets
```

`on_create` holds the setup of the root disk, which every rebuild replaces,
and `on_data_create` the setup of what lives on the data disk, which a
rebuild keeps, so a checkout and its dependencies under `/home` are made
once rather than guarded with `[ -d ~/app ] ||` at every rebuild. Here the
default user is `dev`, whose home is on the data disk, and `poetry` comes
with the image; one that a hook installs under `~/.local/bin` runs by name
through the `env` entry "Start, exec and ssh" shows.

Each entry is one command, run as `/bin/sh -c COMMAND` as the default user
in `hooks.workdir` when it is set, otherwise in the working directory
`hvm exec` would pick, the `workdir` or the image's `WORKDIR`, else the home
directory, without a terminal and with stdin closed. It gets the environment
`hvm exec` gives the default user, the image's `ENV`, the YAML's `env` and
the exported secrets included, and with them the in-guest ssh agent when the
workspace holds a key flagged `ssh_key`, plus the `hooks.env` entries and
`HVM_HOOK` set to the hook's name. A hook holds at most 64 commands of at
most 4096 bytes each, and an empty list is the same as no key; longer setup
belongs in a script the Dockerfile copies in, named by one entry. A hook has
no terminal and never the laptop's ssh agent, so the clone above reads the
key the `git_ssh_key` entry of "Secrets" copies to `~/.ssh/id_ed25519`, or
signs through the in-guest agent when the entry says `ssh_key: true`, and
accepts GitHub's host key itself, as there is no one to confirm it.

`hooks.workdir` and `hooks.env` give every command of every hook a working
directory and variables of their own, and apply to nothing else, so
`hvm exec` and login shells never see them:

```yaml
hooks:
  workdir: ~/app
  env:
    POETRY_VIRTUALENVS_IN_PROJECT: "1"
    PATH: $HOME/.local/bin:$PATH
  on_data_create:
    - git clone git@github.com:acme/app .
    - poetry install
```

A hook command's environment is built in the order "Start, exec and ssh"
gives: the agent's base, the image's `ENV` and the YAML's `env`, the
exported secrets, then the `hooks.env` entries in name order, then
`HVM_HOOK`, a later entry replacing an earlier one of its name; `HVM_HOOK`
comes after the hook's entries, so a `hooks.env` value cannot expand it. Each
`hooks.env` value is expanded in the guest as the command starts, `$NAME`
and `${NAME}` against the environment built so far, the earlier
`hooks.env` entries included, so the `$PATH` above is the one the image
and `env` left; an unknown name expands to nothing and a `~` is kept, as
in `env`. A bare command is looked up along the `PATH` that results, so a
tool one hook command installs under `~/.local/bin` runs by name in the
next. `hooks.env` has the limits and reserved names of `env`, refused with
the `hooks.` prefix, as `hvm.yaml: hooks.env.HOME: name is reserved`, and
`hooks.workdir` the rules of `workdir`, refused as
`hvm.yaml: hooks.workdir: must be an absolute path or start with ~/`. A
change to either is a hooks change, which `hvm resize` and `hvm apply`
apply without a build, and neither is for secrets, as "Known limitations"
says.

Unlike `workdir`, which falls back to the home, `hooks.workdir` must exist
when each command starts: the example's `~/app` is an empty directory the
Dockerfile makes under `/home/dev`, which the data disk is seeded with,
for the clone to fill. A missing one fails the command before it runs,
after its marker line,

```
hvm: on_data_create 1/2: guest unreachable: dir /home/dev/app: stat /home/dev/app: no such file or directory
```

and the start exits 1, the workspace `running` and the hook still pending,
as after a failed command.

`hvm start` runs the hooks once the boot is done, the data disk mounted,
the secrets written and sshd answering, in this order: `on_create` when it
is pending, then `on_data_create` when it is pending, then `on_start`,
then `on_secrets` when a delivery's `on_secrets` has still to succeed, as
the end of this section says.
`on_create` is pending from `hvm create`, and again from each
`hvm rebuild` since the root disk is fresh, until a start has run all of
its commands with exit status 0. `on_data_create` is pending from the
moment hvmd makes a data disk, as "Data disk" lists, until a start has run
all of its commands with exit status 0; a rebuild that keeps the disk, a
resize and a change of the hook leave it as it is. A pending hook whose
list has since been emptied clears at the next start without running
anything. A clone or a restore takes the snapshot's `hooks` and whether
each hook was pending. A resume runs a pending `on_create` and
`on_data_create` only, never `on_start`, since what it started is still
running. Before each command `hvm start` prints a marker line, and the
command's output follows as it arrives; output that does not end in a
newline gets one, so each marker starts a line of its own:

```
hvm: on_create 1/1: curl -fsSL https://github.com/acme/app/raw/main/install-tools | sh
hvm: on_data_create 1/2: GIT_SSH_COMMAND='ssh -o StrictHostKeyChecking=accept-new' git clone git@github.com:acme/app ~/app
Cloning into '/home/dev/app'...
hvm: on_data_create 2/2: cd ~/app && poetry install
```

`hvm start` returns after the last hook, so its exit status says whether
the setup finished. The first command that exits other than 0 ends its
hook and the start with

```
hvm: on_create 1/1 failed: exit status 2; workspace is running
```

and exit 1, or for the data hook
`hvm: on_data_create 2/2 failed: exit status 1; workspace is running`.
The boot itself succeeded, so the workspace stays `running` with no
`last_error`, for `hvm ssh` to look at what went wrong; `hvm inspect`
shows the `hooks` and `"create_pending": true` until `on_create` succeeds,
or `"data_create_pending": true` until `on_data_create` does, and the next
start, after `hvm stop` or from a suspend, runs the failed hook again from
its first command, so write commands that can run twice. A failed
`on_create` ends the start before `on_data_create` runs, so a pending
`on_data_create` stays pending too.

`timeout`, a duration such as `30s`, `10m` or `1h30m`, limits each command
of every hook. A command still running when it expires is terminated in
the guest and ends its hook and the start as a failed command does:

```
hvm: on_create 1/1: timed out after 10m; workspace is running
```

and exit 1, the workspace `running` and `on_create` still pending; under
`hvm secrets` the line ends in `; secrets delivered`. Without the key a
command runs as long as it takes. A zero, negative or unparsable value is
refused as `hvm.yaml: hooks.timeout: must be a positive duration such as 10m`,
and a changed `timeout` is a hooks change, which `hvm resize` and
`hvm apply` apply as they do the others. A command that loses the agent
before its time is up fails as
`on_create 1/1: guest unreachable: <message>`, not as timed out. Ctrl-C
ends `hvm start`, as it ends `hvm secrets`, silently with exit 130,
terminates the command in the guest and leaves the same state as a
failure. While a hook runs the start still holds the workspace, so
`hvm stop`, `hvm suspend`, `hvm exec`, `hvm ssh` and `hvm forward` on it
fail with `workspace busy: demo`. If hvmd restarts during a hook, the
command is terminated, `hvm start` fails as the connection drops, and the
workspace stays `running`; an `on_create` or `on_data_create` cut off
this way stays pending for the next start, and an `on_start` runs again
only at the next boot.

`hvm secrets` on a running workspace runs `on_secrets` once the new set is
delivered, its output streaming before `secrets of demo updated` and
`delivered`; a failed command prints
`hvm: on_secrets 1/1 failed: exit status 1; secrets delivered` and exits 1.
The delivery and the hook hold the workspace as a start does, so the same
commands fail with `workspace busy: demo` while they run.
A set with nothing changed is not delivered and runs no `on_secrets`,
unless the last delivery or `on_secrets` failed: hvmd remembers the
failure, so the same `hvm secrets` again delivers the set and runs the hook
instead of printing `unchanged`; see "Secrets". A stopped or suspended
workspace stores the set and runs nothing then: its next start writes the
secrets before any hook, so a boot's `on_start` sees them, while a resume
runs no `on_start`.

A start runs `on_secrets` itself only for a delivery whose `on_secrets`
has still to succeed, the record a failed or cut-off delivery or hook
leaves: once its other hooks have succeeded, on a boot or a resume, it
runs `on_secrets` after them, the markers following theirs, as in

```
hvm: on_start 1/1: ~/app/scripts/warm-cache
hvm: on_secrets 1/1: ~/app/scripts/reload-secrets
```

and clears the record once every command exits 0. A failed one ends the
start as any hook does, with
`hvm: on_secrets 1/1 failed: exit status 1; workspace is running` and exit
1, the record kept for the next start or `hvm secrets`, and a failed
earlier hook runs no `on_secrets` at all. So `hvm secrets` on a stopped or
suspended workspace that prints `secrets of demo updated` for a set that
has not changed is storing such a record's set: the next start runs
`on_secrets`.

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
  - name: CLAUDE_CODE_OAUTH_TOKEN
    export: true
    optional: true                                # skipped when it does not resolve
  - name: git_ssh_key
    file: ~/.ssh/id_ed25519_work
    path: ~/.ssh/id_ed25519                       # also a copy here, for ssh
  - name: NPM_BUILD_TOKEN
    build_only: true                              # the image build alone sees it
```

A name is letters, digits and `_`, not starting with a digit, at most 64
bytes; `PATH`, `HOME`, `USER`, `LANG`, `TERM`, `HVM_WORKSPACE`, `HVM_HOOK`,
`SSH_AUTH_SOCK` and `SSH_AUTH_SOCK_FORWARDED` are reserved. `export: true`
makes the secret a variable in the guest as well as a file, while
`build_only: true` keeps it out of the workspace altogether, for the
Dockerfile build alone; see "Build secrets". An entry may carry one
source, `env`, `file` or `command`, as the default for everyone who uses
the YAML. Where each value comes from on your machine goes in
`hvm.secrets.yaml` next to `hvm.yaml`, or in the file `--secrets FILE`
names: a mapping from name to exactly one source. `env` reads a variable;
`file` takes a file's bytes, `~` expanded and a relative path resolved
against the YAML's directory; `command` runs `sh -c` in `hvm.yaml`'s
directory and takes its output minus one trailing newline; `value` is the
value itself, allowed in this file only.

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
workspace's secrets 1 MiB in all. A start sends the secrets, the YAML's
`env` and the image's `ENV` to the guest in one frame of at most 2 MiB,
which hvmd measures before it stores any of them, so `hvm secrets`,
`hvm create`, `hvm rebuild` and `hvm resize` refuse a set that would not
fit with
`hvm: invalid request: secrets and environment do not fit the setup frame of 2 MiB`,
create and rebuild once the build has run. A `command` source runs on
your machine whatever the YAML says: read a cloned `hvm.yaml` before using
it, as you would a Makefile.

`hvm create`, `hvm rebuild` and `hvm secrets` resolve every secret on the
machine they run on before sending anything; one that does not resolve
fails the command, as in
`hvm: secret GITHUB_TOKEN: variable GH_TOKEN_WORK is not set`, unless the
entry says `optional: true`: then the secret is left out of the set, so the
guest has no file and no variable for it, and the command prints
`secret CLAUDE_CODE_OAUTH_TOKEN: not set, skipped` on stderr and carries
on. An empty variable or command output counts as not set; only an empty
file gives an empty value. hvmd keeps the values in its database,
which only root can read, and delivers them at every start, so a start
after a host reboot or from another machine needs no laptop.
`hvm secrets -f hvm.yaml` is how a rotated token reaches a workspace: it
prints `secrets of demo updated` and, when the workspace is running,
`delivered`; a stopped or suspended one gets the set at its next start.
When the names, values, export and `ssh_key` flags, paths, owners and
modes are the ones hvmd already holds, it prints
`secrets of demo unchanged` instead, and stores nothing, delivers nothing
and runs no `on_secrets`. A delivery or an `on_secrets` hook that failed,
or was cut off, is the exception: hvmd remembers it, so the same
`hvm secrets` again stores the set, delivers it and runs `on_secrets`
again, printing `updated` and `delivered`, until both succeed. A start
delivers the set too and runs `on_secrets` for it once its other hooks
are done, so the next start settles the record as well; see "Hooks".
`hvm inspect` lists the names, export and `ssh_key` flags, paths, owners
and modes; no command shows a value.

A YAML that declares no secret, or only `build_only` ones, gives an empty
set: `hvm secrets` from it removes the stored secrets, printing
`secrets of demo updated`, and a running workspace loses its files under
`/run/hvm/secrets`, the copies at their paths, the exported variables and
the loaded keys at once, `on_secrets` running after; with nothing stored
it prints `unchanged`. `hvm apply` plans the same step as
`secrets: none declared, N stored`; see "Apply".

`hvm secrets --check -f hvm.yaml` resolves every declared secret on this
machine as `hvm create` would and prints a table instead of sending
anything, with no value on screen and no request to hvmd, even through a
context; it never resolves the endpoint, so an unknown `--context` or
`$HVM_CONTEXT` does not stop it:

```
NAME                     SOURCE                              STATUS
GITHUB_TOKEN             env GH_TOKEN_WORK                   missing: variable GH_TOKEN_WORK is not set
npmrc                    file /home/me/.npmrc                ok
OPENAI_API_KEY           command                             ok
CLAUDE_CODE_OAUTH_TOKEN  env CLAUDE_CODE_OAUTH_TOKEN         optional, missing: variable CLAUDE_CODE_OAUTH_TOKEN is not set
git_ssh_key              file /home/me/.ssh/id_ed25519_work  ok
```

A source is `env NAME`, `file PATH`, `command` or `value`. The exit status
is 1 when a required secret is missing and 0 otherwise. The check is whether
each source resolves, not whether a value passes the size limits, and a
`command` source still runs. A secret flagged `ssh_key: true` whose value is
not a private key, OpenSSH or PEM, shows
`missing: not an openssh private key`, an encrypted key without a
`passphrase` shows
`missing: key has a passphrase; give it as passphrase beside the source, or decrypt a copy with ssh-keygen -p`
and one whose passphrase does not decrypt it `missing: wrong passphrase`,
and the exit status is then 1, even when the entry is optional. An entry
with a `passphrase` names both sources in SOURCE, as below.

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

`path` also writes a copy of the value at that path in the guest at every
start and every delivery, for a program that reads a fixed file, as ssh
reads `~/.ssh/id_ed25519`; the file under `/run/hvm/secrets` stays. The
path is absolute or starts with `~/`, which means the owner's home, and
must not lie under `/run/hvm`, `/var/lib/hvm`, `/proc`, `/sys` or `/dev`.
`owner` names the guest user that owns the copy, the default user unless
given, and `mode` its permissions, `0600` unless given, from `0400` to
`0777`; both need `path`. Missing parent directories are made with mode
0700 for the owner. Two entries may not give the same path for the same
owner, refused as `secrets[1].path: duplicate of secrets[0]`; paths are
compared as written, a `~/` one with its `owner`, so `~/a` for two owners,
or `~/a` and `/root/a`, do not collide, as the CLI does not know the
guest's homes, while an absolute path is one file whoever owns it. An owner
the guest does not have fails the start with
`agent: setup failed: secret git_ssh_key: owner alice: unknown user`, and a
delivery by `hvm secrets` with
`secrets stored; delivery failed: secret git_ssh_key: owner alice: unknown user; they apply at the next start`.
When a secret leaves the set or its path changes, the next start or
delivery removes the old copy if it is still a regular file, and forgets it
when it is gone, or no longer a regular file, or unreachable; one it could
not remove is tried again at the one after, and the agent keeps its list of
the copies it wrote in `/var/lib/hvm/paths`. The trade-off is the tmpfs: a
copy outside `/run` rests in plaintext on the root disk, or on the data
disk under its mount, and so in any snapshot taken meanwhile, until it is
removed; a path under `/run` keeps it in memory. The agent writes the copy
as root through a fresh file renamed into place, so a symlink at the path
itself is replaced, never followed, while a symlinked parent directory is
followed, so a copy given to another user lands where that user's links
point. `optional`, `path`, `owner` and `mode` belong in `hvm.yaml` only;
`hvm.secrets.yaml` gives sources and nothing else.

A `file` source with a `path` carries a file from the laptop as it is,
such as the laptop's verified `known_hosts` lines, so `git` and `ssh` in
the guest, hooks included, trust the hosts the laptop trusts and a clone
over ssh needs no `StrictHostKeyChecking=accept-new`:

```yaml
  - name: known_hosts
    file: ~/.ssh/known_hosts
    path: ~/.ssh/known_hosts
```

The copy is written again at every start and delivery, so a host ssh adds
to it inside the guest is lost then; add it on the laptop and run
`hvm secrets`.

`ssh_key: true` gives the workspace an ssh agent of its own:

```yaml
  - name: work_key
    ssh_key: true
    file: ~/.ssh/id_ed25519_work
```

The value must be a private key, OpenSSH or PEM, as ssh-keygen writes it,
unencrypted or with a `passphrase` as below. It is loaded into an
in-memory ssh agent inside the guest, part of the guest agent, at every
start, resume and delivery, and served on `/run/hvm/ssh/agent.sock`, mode
0600 in a 0700 directory owned by the default user, which exists exactly
while a key is loaded; `ssh-add -l` in the guest names the key after its
secret. The key leaves that agent only as signatures, while the file under
`/run/hvm/secrets` is readable by the owner as every secret is, so an
entry that wants only the agent's exposure gives no `path`. The flag
belongs in `hvm.yaml` only, and combines with `export`, `path`, `owner`
and `mode`.

The in-guest agent wins: while a key is loaded, `/run/hvm/env` exports
`SSH_AUTH_SOCK` as its socket, so login shells, `hvm exec` and the hooks
see it, and whatever they start keeps its keys when the laptop sleeps. A
login with a forwarded agent keeps that socket as
`SSH_AUTH_SOCK_FORWARDED`, for the rare command that needs a laptop-only
key: `SSH_AUTH_SOCK=$SSH_AUTH_SOCK_FORWARDED git push`. When the
workspace's key is not the one a host wants, a login has no working key
under `SSH_AUTH_SOCK` for that host and reaches it the same way. Without a
loaded key nothing changes, and a forwarded agent stays `SSH_AUTH_SOCK`. A
non-login shell, `hvm ssh demo -- cmd` among them, keeps the forwarded
socket sshd gave it, and gets the in-guest one through `bash -l` or by
sourcing `/run/hvm/env`, as for the exported secrets.

A key under a passphrase takes a `passphrase` beside its source, itself a
source of the same four kinds, `value` allowed in `hvm.secrets.yaml` only,
as for the secret's own; for a `GIT_SSH_KEY` declared with `ssh_key: true`:

```yaml
# hvm.secrets.yaml
GIT_SSH_KEY:
  file: ~/.ssh/id_ed25519
  passphrase:
    env: ID_ED25519_PASS
```

The passphrase never leaves the machine running `hvm`: the CLI resolves it
there, decrypts the key in memory and sends the key unencrypted, as every
`ssh_key` value travels, so hvmd, its database and the guest never see the
passphrase, and nothing writes, logs or shows it. The decrypted key is the
same bytes every run, so a rerun reports unchanged: `hvm secrets` prints
`secrets of demo unchanged` and `hvm apply` plans no `build secret changed`
for a key the Dockerfile mounts. A passphrase from a `file` loses one
trailing newline, as a command's output does, so `echo pass > f` makes a
usable file; an empty one is refused as
`hvm: secret GIT_SSH_KEY: passphrase: value is empty`, and one that does not
resolve fails the command as
`hvm: secret GIT_SSH_KEY: passphrase: variable ID_ED25519_PASS is not set`,
or skips an optional secret as its own source would. A passphrase that does
not decrypt the key fails `hvm create`, `hvm rebuild`, `hvm secrets` and
`hvm apply` before anything is sent with
`hvm: secret GIT_SSH_KEY: wrong passphrase`, an optional entry included,
while an unencrypted key given a passphrase is taken as it is. `passphrase`
goes only on an entry flagged `ssh_key`, refused elsewhere as
`hvm.yaml: secrets[0].passphrase: needs ssh_key`, or
`hvm.secrets.yaml: secret NAME: passphrase: needs ssh_key` from that file,
and takes no passphrase of its own,
`secrets[0].passphrase: passphrase is not allowed here`. An entry in
`hvm.secrets.yaml` replaces the declaration's source and passphrase
together. `hvm secrets --check` shows both sources and never either value:

```
NAME         SOURCE                                                          STATUS
GIT_SSH_KEY  file /home/me/.ssh/id_ed25519 + passphrase env ID_ED25519_PASS  ok
```

with `missing: wrong passphrase` as the status when the passphrase does
not match.

Without a `passphrase` an encrypted key is refused, not prompted for:
those commands fail before sending anything with
`hvm: secret work_key: key has a passphrase; give it as passphrase beside the source, or decrypt a copy with ssh-keygen -p`,
and any other value that is not a key with
`hvm: secret work_key: not an openssh private key`. `ssh-add -D`, or
`ssh-add` of another key, in the guest changes the agent until the next
start or delivery loads the workspace's keys again.

### Build secrets

Every secret `hvm.yaml` declares is also a BuildKit secret of the
Dockerfile build, under its name, passed as `--secret id=NAME,src=PATH`.
BuildKit copies an unmounted secret nowhere, so a step opts in by name with
a secret mount, and the value is the file `/run/secrets/NAME` during that
step only:

```dockerfile
RUN --mount=type=secret,id=GITHUB_TOKEN,required=true sh -c 'git clone https://$(cat /run/secrets/GITHUB_TOKEN)@github.com/org/repo /repo && git -C /repo remote set-url origin https://github.com/org/repo'
```

A mount is `required=false` by default, so an optional secret that was
skipped leaves the step without the file; `required=true` fails the build
instead, with `secret NAME: not found` in the build output and the command
failing as `build user image: ...`. Nothing from the mount reaches a layer
unless the Dockerfile copies it out, which, as with `ARG`, puts the value
in the image for anyone who has the image. A clone's `.git/config` is such
a copy, since git keeps the URL it cloned from, token included, so the
examples set it back to the bare URL with `remote set-url`.

BuildKit does not key a step by a secret's content, and the build cache
is one per Docker daemon, shared by every owner on the host, so a cached
step could serve one owner's token to another, or an old token after a
rotation; and it serves a `COPY --from` of a rerun stage from the cache,
with a previous build's output. A Dockerfile that mounts a secret or an
ssh key therefore reruns every stage that mounts one and every stage that
copies from one, directly or through another stage, by a `FROM`, a
`COPY --from` or a `from=` option of a `--mount`: hvmd passes
`--no-cache-filter` for each of those stages, and the others build from
the cache as before. When a stage among them has no name, no `AS name` on
its `FROM`, or a stage outside them makes such a reference with a variable
in it, as `COPY --from=$BUILDER`, which hvmd cannot follow, the whole
build runs with `--no-cache` instead, every step run again; so does a
secret mount whose id hvmd cannot read. Put the steps that need a secret in
a named stage and copy their results out, so the stage that handles the
secret is left behind, only what it copies out reaches the image, and a
stage that neither mounts a secret nor copies from one, as `deps` below,
stays cached:

```dockerfile
FROM ubuntu:24.04 AS deps
RUN apt-get update && apt-get install -y --no-install-recommends python3

FROM ubuntu:24.04 AS private
RUN apt-get update && apt-get install -y ca-certificates git
RUN --mount=type=secret,id=GITHUB_TOKEN,required=true sh -c 'git clone https://$(cat /run/secrets/GITHUB_TOKEN)@github.com/org/repo /repo && git -C /repo remote set-url origin https://github.com/org/repo'

FROM deps AS final
COPY --from=private /repo /srv/repo
```

Here `private` and `final`, which copies from it, run again on every
build, while `deps` and its package install come from the cache. A final
stage without `AS final` would make the whole build run without the
cache.

A step that needs a private key, as a `git clone` over ssh does, mounts it
with `--mount=type=ssh`, fed from a secret that holds the key:

```yaml
secrets:
  - name: DEPLOY_KEY
    file: ~/.ssh/id_ed25519_deploy
    build_only: true
```

```dockerfile
RUN mkdir -p -m 0700 ~/.ssh && ssh-keyscan github.com >> ~/.ssh/known_hosts
RUN --mount=type=ssh,id=DEPLOY_KEY git clone git@github.com:org/repo /repo
```

hvmd passes `--ssh DEPLOY_KEY=FILE`, the same root-only file as the
secret, for each id the Dockerfile mounts as ssh and only for those, since
BuildKit refuses a value that is not a key whether a step mounts it or not;
a mount without `id=` asks for the secret named `default`. During the step
BuildKit serves the key through an agent at `SSH_AUTH_SOCK`, so `git` and
`ssh` sign with it and no key file is in the step's filesystem. A secret
that is not a private key fails the build with
`failed to parse DEPLOY_KEY: ssh: no key found` in the build output, and a
mount with `required=true` and no secret of that id, as an optional one
that was skipped, fails it with `unset ssh forward key DEPLOY_KEY`. A key
under a passphrase fails the build too, since buildx's ssh provider has no
terminal to ask on. A `passphrase` decrypts it on the laptop only for an
entry flagged `ssh_key`, which then loads the key into the workspace's
agent as well; for a `build_only` entry, which takes no `ssh_key`, decrypt
a copy with `ssh-keygen -p -f COPY` and point `file:` at it. A rotated
key makes `hvm apply` plan `rebuild: build secret changed`, as a mounted
secret does.

`build_only: true`, as on the key above, keeps a secret's value in the
build: hvmd passes it to the Dockerfile build and to nothing else. It is
never stored by hvmd, so the guest has no `/run/hvm/secrets` file for it,
`hvm inspect` does not list it and no snapshot holds it; `hvm secrets`
leaves it out of what it sends and the plan's `secrets: N declared` does
not count it, while `hvm secrets --check` reports it as any other. hvmd
keeps only its share of the build-secrets digest below, so the value is
resolved on every `hvm create`, `hvm rebuild` and `hvm apply`, and by
`hvm secrets` with the rest, and must resolve on each unless the entry is
`optional`. An entry with `build_only: true` takes no `export`, `path`,
`owner`, `mode` or `ssh_key`, refused as
`hvm.yaml: secrets[0]: build_only takes no export, path, owner, mode or ssh_key`.

hvmd keeps a digest of the values of the secrets the Dockerfile mounts as
secrets or ssh keys, so a mounted secret whose value changed makes
`hvm apply` plan `rebuild: build secret changed`, and the rebuild reruns
the step with the new value. A secret the Dockerfile does not mount never plans a rebuild,
and `hvm secrets` alone leaves the image as built: it stores and delivers
the new value as before, and the next `hvm apply` plans the rebuild. hvmd
and `hvm apply` find the mounts and the stages by reading the `FROM`,
`COPY` and `RUN` instructions, after joining backslash continuations, and
remove the quotes from a `--mount` flag as BuildKit does, so
`--mount="type=secret,id=NAME"` reads as the unquoted form; the body of a
heredoc is never read as an instruction.

## Suspend and resume

`hvm suspend demo` gives a running workspace's memory and CPUs back to the
host without losing what runs in it: the agent flushes the guest's
filesystems and freezes the data mount, Firecracker writes the VM's state
and memory to disk, and the VM is killed. `hvm ls` then shows `suspended`.
Processes, a `tmux` session or a `sleep` started before the suspend are
kept, and on every resume the agent steps the guest clock forward to the
host's time, so it does not stay behind by the time spent suspended. Open
exec, ssh and forward sessions end with `connection to guest lost`, as at
`hvm stop`.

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

## Memory

A workspace costs the host what its guest has ever touched, not what it
uses: the host hands a page over the first time the guest touches it and
never learns that the guest stopped needing it. So every VM boots with a
virtio balloon device with free page reporting, with no setting in
`hvm.yaml` or on hvmd to turn it off. Memory the guest frees, a file
deleted from `/dev/shm` or a process that exits, goes back to the host by
itself within seconds, with no command. The guest's file cache is not
freed memory and stays on the host until a squeeze returns it.

A squeeze inflates the balloon, so that the guest's own reclaim drops its
coldest file cache to make room, and lets the balloon go again at once.
`hvm reclaim demo` squeezes one running workspace and prints what came
back:

```
reclaimed 1310 MiB from demo
```

or `nothing to reclaim from demo` when the guest has under 64 MiB to give
or has not reported its figures yet; both exit 0. The balloon is given at
most 10 s to inflate, so a reclaim returns within seconds. A workspace
that is not running fails as other commands do, as in
`hvm: wrong workspace state: workspace is stopped`; one booted before the
upgrade that brought the device, or suspended then and resumed since,
fails with `hvm: wrong workspace state: no balloon device: stop and start demo`,
and `hvm stop demo` then `hvm start demo` gives it the device. While
another command holds the workspace, `hvm reclaim` fails with
`workspace busy: demo`, and so it does, having let the balloon go, when
your own `hvm suspend` or `hvm snapshot take` interrupts it.

A squeezed guest still sees all of its memory: the balloon is empty again
within about a second, and a process that asks for memory while it is
inflated gets it, the balloon giving way. The guest keeps its processes,
the memory they use, its warmest cache and a reserve of available memory,
an eighth of its `memory_mib` and at least 128 MiB, that a squeeze never
asks for. What it loses is its cold cache: those files are read from disk
again the next time something reads them. The pages the balloon gave back
stay off the host until the guest touches them again.

hvmd squeezes guests by itself when the host runs short. Every 5 s it
reads the host's available memory, `MemAvailable` in `/proc/meminfo`, and
while that is below hvmd's `--reclaim-below-mib`, 15% of the host's memory
unless the admin set another value, it squeezes the running workspaces of
every owner, the one expected to give the most first, until the host is
back at or above it. It passes over a workspace another command holds and
one squeezed in the last 60 s, by hvmd or by `hvm reclaim`, and logs each
squeeze that freed memory as `reclaimed memory` with the workspace and the
MiB. hvmd's squeeze never makes a command of yours fail as busy:
`hvm exec`, `hvm ssh`, `hvm secrets` and `hvm stop` run beside it,
`hvm suspend` and `hvm snapshot take` wait the second it takes to let the
balloon go, and `hvm reclaim` waits for it, then squeezes again.
`--reclaim-below-mib 0` turns the automatic squeeze off and leaves the
device, free page reporting and `hvm reclaim` as they are. Whatever the
threshold, every 5 s the loop also retries letting go a balloon that a
squeeze, hvmd's or yours, failed to let go, until that succeeds or the
workspace stops, and logs each retry that fails. Quotas do not
change: `--max-memory-mib` counts every workspace at its full
`memory_mib`.

`hvm inspect demo` on a running workspace ends with what the host holds
for it:

```json
  "memory": {
    "host_mib": 1497,
    "balloon": true,
    "guest_total_mib": 1983,
    "guest_available_mib": 1694,
    "guest_cache_mib": 1176,
    "guest_free_mib": 489
  }
```

`host_mib` is the anonymous resident memory of the VM's Firecracker
process: what the host holds for the guest's memory, and the figure a
squeeze lowers. For a resumed workspace it leaves out the pages of the
snapshot's memory file that the VM has only read, which are the host's own
file cache of that file and which the host drops by itself. `balloon`
says whether the VM has the device; with it, the `guest_` figures are the
guest's total, available, cache and free memory as its balloon last
reported them, the total a little under `memory_mib` since it leaves out
what the guest kernel keeps for itself. They are left out until the
guest's first report, about a second after it boots, and for good with a
guest kernel that lacks the balloon driver. A VM without the device shows
`host_mib` and `"balloon": false` alone. The object is left out for a
workspace that is not running and when the figures cannot be read, which
hvmd logs; `hvm ls` never reads it.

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

That is the whole setup: every `hvm` command then runs against `box`'s hvmd
through the system `ssh`, with your `~/.ssh/config`, keys, agent and
`known_hosts`; `hvm exec -t`, `hvm ssh`, `hvm forward` and `hvm ssh-config`
included. You see and manage the workspaces of the account the URL logs in
as. The `curl` to a guest address works on the host only. Contexts live in
`~/.config/hvm/contexts.yaml`; the URL may carry a port, and identities,
jump hosts and anything else belong in `~/.ssh/config` under a host alias.
Download or rebuild the laptop's `hvm` whenever the host is upgraded: the
CLI and hvmd must come from the same release. Nothing checks the versions,
so a mismatch fails in ways that do not name it, or does not fail at all;
an `hvm` newer than hvmd, for one, fails even a successful `hvm start` or
`hvm secrets` with `hvm: start: stream ended without a result`, or
`secrets:` in place of `start:`, while one older than hvmd reads only the
first streamed event and closes the connection, so hvmd cancels the
request: `hvm start` interrupts the first hook command as soon as it starts
and exits 0 with `on_create` left pending, and `hvm secrets` does the same
to `on_secrets`.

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
  `guest unreachable: protocol N not supported; run hvm rebuild` and suspend
  and snapshot with `freeze: protocol N ...`, until it is stopped, rebuilt
  and started. A snapshot carries the agent its source was built with, so a
  clone or a restore from before such an upgrade needs the same rebuild. The
  release with the in-guest ssh agent speaks protocol 9: a workspace built
  before it, refused with
  `agent: protocol 8 not supported; run hvm rebuild`, starts again after one
  `hvm rebuild`. The release with `env`, `workdir` and the image's `ENV` and
  `WORKDIR` speaks protocol 10, so a workspace built before it is refused
  with `agent: protocol 9 not supported; run hvm rebuild` until rebuilt,
  and the release with `hooks.env` and `hooks.workdir` speaks protocol 11,
  refusing one built before it with
  `agent: protocol 10 not supported; run hvm rebuild`.
  `hvm apply` plans that rebuild as `rebuild: agent outdated` from the
  protocol hvmd records at every create and rebuild; a workspace built by a
  release that did not record it, `"agent_protocol": 0` in `hvm inspect`,
  plans it only after a start or an `hvm secrets` delivery has refused its
  agent once, which records the protocol the agent announced.
- A clone shares its source's ssh host key and machine-id, and so does a
  workspace restored from another workspace's snapshot. `hvm ssh` logs in
  to both, but a service keyed on the machine-id sees them as one machine;
  a rebuild gives either a machine-id of its own.
- The agent writes `/etc/hostname`, `/etc/hosts`, `/etc/resolv.conf`,
  `/etc/hvm/env` and `/etc/hvm/workdir` at every start and secrets
  delivery, so a hand edit of those files in the guest is undone then;
  DNS, `env` and `workdir` are set in `hvm.yaml` and applied with
  `hvm resize` or `hvm apply`.
- A workspace running or suspended since before the upgrade that brought
  the balloon device has none until `hvm stop` then `hvm start`: its
  `memory` shows `"balloon": false`, the memory its guest frees stays on
  the host, hvmd's squeeze passes it over and `hvm reclaim` fails with
  `wrong workspace state: no balloon device: stop and start NAME`.
- Reclaim is best effort: it works through the guest's balloon driver, a
  guest that allocates faster than hvmd's 5 s loop squeezes can still
  exhaust the host, and nothing refuses a start or a create on a host that
  is short of memory.
- A squeezed guest reads its files from disk again, so the first build or
  `git status` after a squeeze is slower.
- A suspend's memory file is as large as before, the workspace's full
  memory, however much a squeeze returned.
- A suspended workspace's snapshot is restored only on the host that took
  it, by the same Firecracker version on the same host kernel. A resumed
  workspace's jail keeps its memory file, up to the VM's memory size of
  disk, until the next stop.
- Hooks run as the default user only, in `hooks.workdir`, else the workdir,
  else its home directory, without a terminal, and with no time limit unless
  `hooks.timeout` sets one; `hooks.env` and `hooks.workdir`, as `env` and
  `workdir`, are the same for every hook, with no per-hook form. Hooks and
  `hvm exec` get no forwarded laptop agent, only the in-guest one when a key
  is flagged `ssh_key`; a step that needs a laptop-only key runs through
  `hvm ssh demo -- CMD`.
- A secret flagged `ssh_key` must be a private key, OpenSSH or PEM, and
  one under a passphrase needs a `passphrase` source, never a prompt;
  certificates are not loaded. A suspended workspace's memory file on the
  host holds the loaded keys, as it holds the secrets tmpfs.
- The in-guest ssh agent's keyring lives in `hvm-agent`'s memory, so after
  an agent crash and its systemd restart the socket is gone until the next
  `hvm start` or an `hvm secrets` delivery with a changed set; a resume
  restores it with the agent's memory.
- `hvm ssh`, `hvm forward` and the `hvm ssh-config` stanza forward the ssh
  agent by default, which lets any process in the guest, including code an
  agent runs there, sign with the keys of the machine running `hvm` while a
  session is open. `hvm ssh NAME -- -a` opts out for one session; an editor
  using the `hvm ssh-config` stanza removes its `ForwardAgent` line.
- `hvm rebuild` replaces the root disk and with it the agent's list of the
  secret copies it wrote, so a copy under the data mount whose secret, or
  `path`, was dropped in the same change as the rebuild stays on the data
  disk until removed by hand.
- `hvm apply` holds the workspace's lock one step at a time, so another
  command can run between two steps; it packs the build context twice for
  a create or a rebuild, once for the digest and once for the upload; and
  it plans `rebuild: agent outdated` for a workspace built before hvmd
  recorded the agent's protocol only once a start or a delivery has
  refused that agent.
  See "Apply".
- A `data.ext4` that `hvm rebuild --drop-data` failed to remove, which
  hvmd logs as `rebuild: remove data disk`, or did not reach because hvmd
  stopped after recording the drop, stays in the workspace's directory on
  the host until the next rebuild, which removes it before building,
  logging `removed orphan data disk`, or fails as
  `remove orphan data disk: <error>` when it cannot; `hvm rm` removes it
  with the workspace.
- A `build_only` secret is kept nowhere but in the build, so it must
  resolve on every build: its source has to be present wherever
  `hvm apply`, `hvm create` or `hvm rebuild` runs, and `hvm secrets`
  resolves it too, though it sends nothing of it.
- A suspend whose freeze does not answer within 60 s is abandoned with the
  workspace running; a thaw that does not reach the agent either can leave
  the data mount frozen until `hvm stop` then `hvm start`, or a retried
  `hvm suspend`.
- Disks only grow. After a grow cut off halfway, as when hvmd restarts
  during `hvm resize`, running the same `hvm resize` again completes it; a
  YAML below the size the file reached is refused with
  `data.ext4 is 25 GiB on disk; refusing to shrink it to 22 GiB; set size_gib to at least 25`.
- `hvm ssh` lands in the home directory, not in the `workdir` or the
  image's `WORKDIR`, which only hooks and `hvm exec` start in; `cd` there
  after logging in.
- A `$` before a letter, `_`, `{`, a digit or one of `$*#@!?-` expands in
  a YAML `env` value, an unknown name and the shell's special ones to
  nothing, so `$$` is not an escape; any other `$`, as one at the end of
  the value or before `/`, is kept. Set a variable that needs a `$` before
  a name with `ENV` in the Dockerfile, whose entries are never expanded
  again.
- `hooks.env` is not for secrets, as `env` is not: `hvm inspect` prints
  it under `hooks` and a snapshot copies it with the spec, so a value that
  must stay private belongs in `secrets`, whose exported entries hooks get
  anyway.
- A change to the image's `ENV` or `WORKDIR` takes a rebuild, as any
  Dockerfile change does, which `hvm apply` plans from the Dockerfile as
  `rebuild: build context changed`; the YAML's `env` and `workdir` apply
  without one.
- `on_data_create` runs only for a disk hvmd makes, so a workspace whose
  data disk predates the hook never runs it; `hvm apply --drop-data` of a
  copy of the YAML without `data` and the hook, then `hvm apply` of the
  full YAML, makes a fresh disk that does, losing what the old one held.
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
