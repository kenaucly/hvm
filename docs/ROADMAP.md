# HVM roadmap

The phase order comes from the architecture spec's "Suggested build order"
(`docs/superpowers/specs/2026-10-12-hvm-architecture.md`). This file tracks
where each phase stands, what each one delivers, and the follow-ups that
earlier phases parked. Update it when a phase starts or ends. The smoke
checks it cites by number are in `docs/SMOKE-CHECKS.md`.

## Status

| Phase | Scope | Status |
| --- | --- | --- |
| 1 | Boot a Dockerfile (spike) | Done 2026-10-12 |
| 2a | hvmd core: SQLite state, systemd units with re-adoption, owner from `SO_PEERCRED`, local CLI | Done 2026-10-13 |
| 2b | vsock guest agent, `agent` readiness stage, `hvm exec` | Done 2026-10-13 |
| 2c | Consolidation of the follow-ups parked by the 2b review | Done 2026-10-13 |
| 3 | Remote contexts | Done 2026-10-13 |
| 4a | Interactive shell: PTY exec, `hvm ssh`, guest user convention | Done 2026-10-13 |
| 4b-1 | Durable disks: data disk, rebuild, resize | Done 2026-10-14 |
| 4b-2 | Runtime: port forwarding, secrets | Done 2026-10-14 |
| 4c | Consolidation of the follow-ups parked by the 3 to 4b-2 reviews | Done 2026-10-15 |
| 5a | Snapshots: suspend and resume | Done 2026-10-15 |
| 5b | Snapshots: labelled, clone and restore | Done 2026-10-15 |
| 6a | Provisioning families: RHEL guests, address from the kernel | Done 2026-10-16 |
| 6b | Consolidation after 6a: protocol 7, provisioning error, command line, test precision | Done 2026-10-16 |
| 7a | Hooks and runtime extras: lifecycle hooks, secret copies at a path, optional secrets, `hvm secrets --check`, clock step on resume, protocol 8 | Done 2026-10-22 |
| 7b | `hvm apply` with a dry run, a build-context digest, `hvm rebuild --drop-data` and a clearer dropped-disk error, unchanged secrets left alone | Done 2026-10-22 |
| 7c | Build secrets through BuildKit's secret mount, with the whole build run without the cache when the Dockerfile mounts one, and agent forwarding by default | Done 2026-10-22 |
| 7e | In-guest ssh agent: a secret flagged `ssh_key` is loaded into an agent inside `hvm-agent` on `/run/hvm/ssh/agent.sock`, protocol 9, the forwarded agent kept as `SSH_AUTH_SOCK_FORWARDED` | Done 2026-11-02 |
| 7d | Consolidation after 7c and 7e: stage-closure cache filter, ssh mounts, build-only secrets, hook timeout, redelivery after a failed hook, orphan data disk, agent protocol on the row, --check without hvmd, 130 through a context, the 7e review leftovers | Done 2026-11-03 |
| 7g | Data-disk hook `on_data_create`, the image's `ENV` and `WORKDIR` and the `env` and `workdir` keys for hooks, `hvm exec` and login shells, protocol 10, hvmd's `--default-dns` | Done 2026-11-03 |
| 7h | Consolidation after 7g: `hooks.env` and `hooks.workdir` over protocol 11, a `passphrase` for an `ssh_key` secret decrypted on the laptop, a secrets step that clears a set the YAML dropped, `on_secrets` at a start for a pending delivery, the setup frame measured by hvmd, the 7d and 7g review minors | Done 2026-11-03 |
| 8a | Memory reclaim: a balloon device with free page reporting on every VM, hvm reclaim, and a squeeze by hvmd when the host runs short | Done 2026-11-17 |
| 8b | A name given on the command line: --name on create, apply, rebuild, resize and secrets, so one hvm.yaml makes several workspaces | Done 2026-11-17 |
| 7f | hvm validate, hvm init, presets and a Dockerfile lint; the laptop's agent relayed into hvm exec and hooks; one lock across every hvm apply step | Not started |
| 5 | Later: egress policies, `devcontainer.json`, prebuilt bases, multi-host | Not started |

Each phase gets its own design spec under `docs/superpowers/specs/` and plan
under `docs/superpowers/plans/` before implementation.

## Phases

### 2c: consolidation (small)

Done; spec at
`docs/superpowers/specs/2026-10-13-phase2c-consolidation-design.md`. Every
item below was fixed with a unit test except the stdin queue, which stayed
unbounded until 4a-1 bounded it with the credit window.

Follow-ups the phase 2b final review parked as minor; worth closing before
anything builds on exec:

- A per-owner cap on open exec sessions (the one cheap shared-host denial of
  service exec opens).
- The agent's accept loop treats `EMFILE`/`ENFILE` as fatal and kills every
  live session; sleep and retry instead.
- `guest.Dial` registers its cancel `AfterFunc` before setting the CONNECT
  deadline, so a cancel landing in that window waits the full 5 s (two-line
  reorder).
- `hvm-agent.service`: `StartLimitIntervalSec=0`, so five quick bind failures
  do not leave the unit failed for good (spec text change).
- `Manager.Exec` during a start reports `busy: NAME` (409) rather than the
  spec's `workspace is starting`; amend the spec table or report the state.
- Agent `terminate` waits on a descendant that left the process group but
  holds stdout/stderr; document, as ssh behaves the same.
- The agent's stdin queue is unbounded (inside the owner's own VM); a
  flow-control frame would bound it.
- A clean exit whose guest side ends first with `ECONNRESET` still logs a
  warning in hvmd.

### 3: remote contexts

Done; spec at
`docs/superpowers/specs/2026-10-13-phase3-remote-contexts-design.md`. A
context is a name, an `ssh://` URL and the remote socket path, stored in
`~/.config/hvm/contexts.yaml` and managed with `hvm context add/use/rm/ls`;
`--context` and `$HVM_CONTEXT` pick one per command, exclusive with
`--socket` and `$HVM_SOCKET`. Every command against a remote context runs the
system `ssh` once, `ssh -T ... -- HOST hvm dial-stdio --socket PATH`, and
`hvm dial-stdio` on the host relays the session to hvmd's socket. There is no
multiplexer: every command makes one request, so one ssh session per command
is enough, and `ControlMaster` in `~/.ssh/config` saves the repeated
handshake. hvmd did not change: it authorizes the ssh login user from
`SO_PEERCRED` as it does a local one. The exec stream rides the tunnel
unchanged, piped stdin and Ctrl-C included (smoke check 13).

Deferred to later (section 5):

- The embedded Go ssh client of the architecture spec; the system binary
  already gives `~/.ssh/config`, jump hosts, agents and `known_hosts`.
- Windows; contexts work from Linux and macOS.
- The OpenAPI document, once the API has an external audience.

### 4a: interactive shell

Done; spec at
`docs/superpowers/specs/2026-10-13-phase4a-interactive-shell-design.md`, in
two plans, both done: 4a-1, PTY exec
(`docs/superpowers/plans/2026-10-13-phase4a1-pty-exec.md`), and 4a-2,
`hvm ssh` (`docs/superpowers/plans/2026-10-13-phase4a2-hvm-ssh.md`).

4a shipped PTY exec in the agent (`hvm exec -t`: resize, Ctrl-C through the
pty), `hvm ssh` and `hvm ssh-config` reaching the guest's loopback-only sshd
through `hvm dial-guest` as the `ProxyCommand`, the default user taken from
the image's `USER` with a per-context `user` override, and hvmd-managed keys
baked into the image at create: one ed25519 key per owner, one host key per
workspace. Nothing in 4a depends on phase 3, which shipped first; the data
disk the default user will own arrives in 4b.

4a-1 fixed the agent's shutdown ordering: with `KillMode=mixed` in
`hvm-agent.service` systemd SIGTERMs only the agent, which closes its sessions
without `Exit` before the commands end, so `hvm stop` during an exec always
gives `connection to guest lost` (smoke checks 9 and 18).

### 4b-1: durable disks

Done; spec at
`docs/superpowers/specs/2026-10-14-phase4b1-durable-disks-design.md`, plan at
`docs/superpowers/plans/2026-10-14-phase4b1-durable-disks.md`. 4b-1 shipped
the opt-in data disk, declared by a `data` key in `hvm.yaml` with a mount
point, default `/home`, and a size, default 10 GiB, seeded from the image once
when it is made, at create or at the rebuild that adds it, and mounted by the
agent at every start through a `Setup` request, which bumped the protocol to
3; `hvm rebuild -f hvm.yaml`, which builds a new root disk for a stopped
workspace, keeps its data disk, index, address, jail and host key, and is how
an agent upgrade reaches an existing workspace; and `hvm resize -f hvm.yaml`,
which grows either disk offline with `e2fsck` and `resize2fs` and applies the
other resources without a build. Disks only grow, and a data disk is never
dropped (smoke checks 20 and 21).

### 4b-2: runtime

Done; spec at `docs/superpowers/specs/2026-10-14-phase4b2-runtime-design.md`,
plan at `docs/superpowers/plans/2026-10-14-phase4b2-runtime.md`. 4b-2 shipped
`hvm forward [-R] NAME SPEC...`, a thin layer over the system `ssh -N` with
`hvm ssh`'s `ProxyCommand`, keys and login user, forwarding laptop ports to
the guest's loopback or, with `-R`, guest ports to the laptop's; and runtime
secrets: `hvm.yaml` declares names and export flags, a machine-specific
`hvm.secrets.yaml` kept out of git says where each value comes from (`env`,
`file`, `command` or `value`), and the CLI resolves them at `hvm create`,
`hvm rebuild` and `hvm secrets` without ever packing the secrets file into
the build context. hvmd keeps the values in its root-only SQLite file and
delivers them in the `Setup` request at every start, which bumped the
protocol to 4, so a host reboot or a start from another machine needs no
laptop; `hvm secrets` rotates them in a running workspace without a restart.
In the guest each secret is a 0400 file under `/run/hvm/secrets` on a tmpfs,
and the exported ones reach login shells through `/etc/profile.d` and every
`hvm exec` (smoke checks 22 to 25).

Port forwarding rides the system ssh through `hvm forward`, one ssh session
per command as `hvm ssh`, so yamux inside `dial-stdio` is not needed.

### 4c: consolidation

Done; spec at
`docs/superpowers/specs/2026-10-15-phase4c-consolidation-design.md`, plan at
`docs/superpowers/plans/2026-10-15-phase4c-consolidation.md`. 4c closed every
follow-up the reviews of phases 3, 4a-1, 4a-2, release packaging, 4b-1 and
4b-2 parked, with no new feature and the agent still at protocol 4, so a
workspace built by v0.2.0 starts without a rebuild. Start, Rebuild and
Resize release or refuse a stuck workspace before anything else; a rebuild
with a data disk checks and empties the new image's mount path, refuses a
data size below the file on disk before its build, and checks the quota
again before it commits, as Resize does before it grows; a missing
`data.ext4` says to run `hvm rebuild`; `/var/run` and `/var/lock` are
refused as mount paths. `hvm secrets` to an older agent says to rebuild, the
agent skips a line of `/run/hvm/env` it cannot parse and logs it,
`contexts.yaml` is read leniently and written strictly, ssh options escape
`%` and spaces, `known_hosts` is rewritten under a lock, a relative socket is
pinned absolute, `hvm resize` takes no `--secrets`, the secrets file is kept
out of the build context by file identity, and the interrupt grace applies
only to a remote endpoint without a tty. Two flaky tests were fixed and CI
moved to actions on Node 24 (smoke checks 26 to 29).

Closed without a change:

- The agent's Credit write that can stall while the host does not read:
  shutdown bounds it, as documented in 4a-1.
- The N+1 reads of `hvm ls`, one host key file and one secrets query per
  row: ruled acceptable in 4b-2.
- Frames of up to 2 MiB of every type from both peers: ruled in 4b-2.
- The old image left untagged after a rebuild: a documented limitation.
- A failure after `PrepareSeed`'s rename leaving the work tree without its
  mount directory: callers discard the tree.

Follow-up, done 2026-10-15: Rebuild and Resize no longer hold `createMu`
across e2fsck and resize2fs. They reserve the new sizes with `UpdateSpec`
under the lock, grow outside it, and on a failed grow write back what is on
disk. Whether a disk must grow is read from its ext4 superblock
(`storage.NeedsGrow`), so rerunning a resize cut off halfway completes it.

### 5a: snapshots

Done; spec at
`docs/superpowers/specs/2026-10-15-phase5a-snapshots-design.md`, plan at
`docs/superpowers/plans/2026-10-15-phase5a-snapshots.md`. 5a shipped
`hvm suspend NAME`, which has the agent flush the guest's filesystems and
freeze its data mount through a new `Freeze` request, pauses the VM, writes
a full Firecracker snapshot, keeps the state and memory files under
`vms/<id>/snapshot/` and kills the unit, leaving the workspace `suspended` with its
RAM and CPUs free. `hvm start` on a suspended workspace restores it instead
of booting, loads the snapshot, thaws the data mount with `Thaw` and runs
`Setup` and the sshd probe under the same 30 s budget. `hvm stop` discards
the snapshot and is the step before `hvm rebuild` and `hvm resize`, which
refuse a suspended workspace, and before a Firecracker or kernel upgrade,
after which `hvm start` refuses the snapshot by the Firecracker version and
host kernel the row records.
`Freeze` and `Thaw` bumped the protocol to 5, so a workspace built by v0.2.0
needs one `hvm rebuild`. Snapshots have their own per-user quota,
`--max-snapshot-gib`, defaulting to `--max-disk-gib`'s value, and
`Reconcile` leaves suspended rows alone, so they survive an hvmd restart and
a host reboot, and resolves rows a restart cut off mid-suspend or mid-resume
(smoke checks 30 to 35).

Decided during implementation:

- A failed `Freeze` is followed by one best-effort `Thaw`, only logged, since
  the reply deadline can expire after the agent has frozen the mount; the
  workspace stays running.
- The snapshot leaves the jail and is recorded while the VM is still paused,
  before the kill, so a failed move resumes the workspace in place.
- A snapshot load that times out or loses its connection spends the
  snapshot unless Firecracker reports `Not started`, as `Reconcile` does.
- Every tap gets a fixed MAC, `06:01:` and the host address, so a resumed
  guest reaches its gateway at once.
- The `Freeze` reply is awaited for 60 s, for the guest's `sync`; `Setup`
  and `Thaw` keep 5 s.
- The snapshot quota also counts the owner's other `suspending` rows, the
  reservation that makes the check under `createMu` hold, and is its own
  check, `checkSnapshotQuota`, rather than a row in `checkQuota`'s table.
- `hvm logs -f` ends on a suspended workspace, as on a stopped one, rather
  than failing with `workspace is suspended`.
- `hvm rm` removes a suspended workspace without `--force`, as a stopped
  one.
- The root and data disks are only ever hard-linked into the jail, never
  copied, since a copy lost the guest's writes when the jail was removed; a
  jail on another filesystem than `--data-dir` is refused at start, and
  hvmd's new `--jailer-dir` names the chroot base.

### 5b: labelled snapshots

Done; spec at
`docs/superpowers/specs/2026-10-15-phase5b-labelled-snapshots-design.md`,
plan at `docs/superpowers/plans/2026-10-15-phase5b-labelled-snapshots.md`.
5b shipped `hvm snapshot take NAME LABEL`, which copies a running, stopped
or suspended workspace's root and data disks and host key pair to
`snapshots/<id>/` under a label its owner picks, with the spec and secrets
in a `snapshots` table of migration 6, and pauses a running VM behind a
`Freeze` for the copy, a reflink on xfs and btrfs and a sparse copy
elsewhere through the new `internal/fscopy`; `hvm snapshot ls` and
`hvm snapshot rm`; `hvm clone LABEL NAME`, a new stopped workspace with the
snapshot's spec, secrets, disks and host key; and `hvm restore NAME LABEL`,
which replaces a stopped workspace's disks and host key pair with the
snapshot's. Snapshots outlive their source and count under
`--max-snapshot-gib` beside the memory of suspended workspaces. `Setup`
now carries the workspace's identity, rendered by `storage.IdentityFiles`
for `Finalize` and the agent alike, so a cloned disk takes its own name and
address at its first start; that bumped the protocol to 6, so a workspace
built by 5a or v0.2.0 needs one `hvm rebuild`. `Reconcile` resumes or
adopts a VM a restart caught mid-take and drops interrupted snapshots and
restore leftovers (smoke checks 36 to 42).

Decided during design:

- Disks only: a snapshot holds no memory, and a clone or a restore boots
  cold, so nothing depends on the Firecracker version or the host kernel.
- A snapshot records the spec and the secrets, so a clone needs only a name
  and comes up as the source was, after the source is gone.
- Restore requires a stopped workspace, as rebuild and resize do.
- The agent applies the identity at every start, rather than the image
  being rewritten before a clone's first boot or mounted on the host.
- Snapshots count under `--max-snapshot-gib` at their root plus data GiB,
  rather than under a flag of their own.

Decided during implementation:

- A take of a suspended workspace counts that workspace's own suspended
  memory in the snapshot quota, while a suspend still leaves its own
  request out of the usage.
- `Reconcile` thaws a snapshotting guest found `Running` as well as one
  found `Paused`, since hvmd may have died between the freeze and the pause
  or between the resume and the thaw.
- A resent `Setup` redoes a networkd reload or a hostname change that failed
  earlier in the same boot, rather than finding the files equal and
  answering done.
- `api.Snapshot` carries the owner's uid, so `hvm snapshot ls` shows an
  OWNER column where `hvm ls` does.
- Restore and `Reconcile` remove the `.new` copies a crashed restore left,
  and their `.tmp` leftovers, before a copy would trip over them.

### 6a: provisioning families

Done; spec at
`docs/superpowers/specs/2026-10-16-phase6a-provisioning-families-design.md`,
plan at `docs/superpowers/plans/2026-10-16-phase6a-provisioning-families.md`.
6a made the provisioning layer a set of compiled-in distro families in
`image`, `debian` and `rhel`, each a Go struct literal in a file of its own
spliced into one common template, so the next distribution is one new file
with its tests, plus its entry in `families` in `image/family.go` and the
tests that spell the `supported families:` list. hvmd reads the user's
image's `/etc/os-release` in a throwaway container after the user's
Dockerfile builds, picks the family from `ID` and then `ID_LIKE`, and
refuses any other distribution with
`unsupported base image: <id>; supported families: debian, rhel` before
the provisioning layer builds, replacing the shell `case` on `ID` that
phase 1 put in the Dockerfile. RHEL-family images, AlmaLinux, Rocky Linux,
RHEL and CentOS Stream 9 and later, boot beside Debian and Ubuntu, with
`examples/almalinux` as a second example workspace; the release 8 images
are refused by the existing `sshd_config` check and Fedora is detected but
untested. The
guest takes its address, gateway and netmask from an `ip=` parameter on the
kernel command line, beside `selinux=0` for root disks that carry no
SELinux labels, so no family needs a network manager: the image no longer
enables systemd-networkd, `storage.IdentityFiles` no longer renders the
networkd file, and the agent no longer reloads networkd or waits for the
system bus. The protocol stays 6, so a workspace built under 5b starts
without a rebuild, its old agent and networkd setting the address the
kernel already set (smoke checks 43 to 49; the no-rebuild property
lasted until 6b took the protocol to 7).

Decided during design:

- Families are code, not configuration: neither operator-editable recipes
  nor per-workspace overrides in `hvm.yaml`.
- A family is data spliced into one template, not a renderer of its own.
- The family is detected from `os-release` before rendering, not from the
  presence of a package manager.
- The address comes from the kernel rather than from a NetworkManager
  keyfile beside the networkd file.
- The protocol stays 6 rather than bumping to 7 to drop two fields, which
  would have forced every workspace through `hvm rebuild`.

Deferred to later:

- Drop `Addr` and `Gateway` from `wire.Identity` at the next protocol bump:
  done in 6b, protocol 7.

### 6b: consolidation

Done; spec at
`docs/superpowers/specs/2026-10-16-phase6b-consolidation-design.md`, plan
at `docs/superpowers/plans/2026-10-16-phase6b-consolidation.md`. 6b closed
the follow-ups the 6a reviews and smoke run parked:

- Protocol 7: `wire.Identity` carries hostname and DNS only, the address
  and gateway having moved to the kernel command line in 6a. Every
  workspace built under 6a or before needs one `hvm rebuild`, as
  smoke check 42 now shows; a clone or restore of a 6a snapshot meets the
  same message.
- A failed provisioning stage is named by the `hvm:` line it printed, as in
  `build provisioning layer: default user "1001" does not exist in the image`,
  instead of the last 4 KiB of buildx output the line was buried in.
  BuildKit prefixes every streamed line with `#<step> <seconds> `, so the
  timestamped line is found anywhere in the runner's error and cut at its
  end, never the Dockerfile's echoed `echo 'hvm: ...'` source; without one
  the error is unchanged.
- The kernel command line no longer repeats `pci=off root=/dev/vda rw`: a
  boot on the host with those left out of `BootArgs` showed Firecracker
  v1.17.0 appends both itself, after our arguments and before its
  `virtio_mmio.device` entries.
- `Detect` returns a family whose `IDs` is a copy, so a caller cannot change
  the package table.
- Tests pin what the reviews found unpinned: `ID` beating `ID_LIKE`, the
  first `ID_LIKE` token winning, the stale kernel hostname set once, a
  failed `sethostname` keeping the old name and succeeding on the resent
  `Setup`, the unsupported and unreadable image cleanups, the provisioning
  error's text through `Create`, the exact `case "` and `os-release`
  absences in the template, the `ok` of the rhel tail cut.
- Wording: "the release 8 images" for the refused RHEL-family releases, the
  family list named once in the README, the family detection outside the
  list of what the provisioning layer adds in CLAUDE.md.

### 7a: hooks and runtime extras

Done; spec at
`docs/superpowers/specs/2026-10-21-phase7a-hooks-and-runtime-extras-design.md`,
plan at `docs/superpowers/plans/2026-10-21-phase7a-hooks-and-runtime-extras.md`.
The first of three phases cut from the feedback of AI agents that drove
`hvm` to set up development workspaces. A `hooks` mapping in `hvm.yaml`
gives `on_create`, once per root disk, `on_start`, after every boot, and
`on_secrets`, after a delivery to a running workspace, each a list of
`/bin/sh -c` commands that hvmd runs in the guest as the default user
through `guest.Exec`, after the data disk mount, the secrets and the sshd
probe, streaming their output through `hvm start` and `hvm secrets`. A
failed command fails the command with exit 1 and leaves the workspace
running, `create_pending` kept in `hvm inspect` so the next start runs
`on_create` again. A secret gains `optional`, which skips one whose source
does not resolve, and `path`, `owner` and `mode`, a copy of the value at a
fixed path in the guest, recorded by the agent in `/var/lib/hvm/paths` on
the root disk so a dropped copy is removed at the next `Setup`.
`hvm secrets --check` reports whether each secret resolves without a value
or a request to hvmd. Protocol 8 adds the copies and the host's time in
`Thaw`, from which the agent steps the guest clock forward on every
resume, so the clock no longer lags on arm64 or a non-`tsc` host; every
workspace built under 6b needs one `hvm rebuild`. Agent forwarding through
`hvm ssh -- -A`, `systemctl enable` in a Dockerfile, and `rsync` and `scp`
through `hvm ssh-config` already worked and are documented (smoke checks
51 to 59).

Decided during design:

- Hooks run in hvmd, not in the CLI, so an API caller gets them and a
  remote context pays no ssh session per command.
- A hook is a list of shell commands, not a script file.
- A failed hook leaves the workspace running, for the user to look.
- `on_create` is once per root disk: after create and each rebuild; a
  clone or restore inherits it from the snapshot.
- Hooks are spec, not image: `hvm resize` and `hvm rebuild` apply them.
- The clock is stepped by the agent from a timestamp hvmd sends, not by
  `ptp_kvm` and chrony in every image.
- A secret's `path` is a copy, not a move; `optional` means skipped, not
  empty.

Decided during implementation: the agent's record of the copies it wrote
lives on the root disk at `/var/lib/hvm/paths` rather than on the tmpfs,
so a `path` dropped while the workspace is stopped is still removed, and
the CLI refuses a `path` under `/var/lib/hvm` or holding a newline.

Deferred to later:

- 7b: `hvm apply` with a dry run, a build-context digest,
  `hvm rebuild --drop-data` and a clearer dropped-disk error. Done; see
  7b below.
- 7c: build-time secrets through BuildKit `--secret`, without ssh mounts.
  Done; see 7c below.
- A later phase: persisted paths instead of a whole data mount, and a
  rebuild warning when the image changes files under the mount.
- A copy under the data mount whose secret is dropped in the same change
  as an `hvm rebuild` lingers, the rebuild having replaced the record with
  the root disk; documented as a known limitation.
- Agent forwarding into `hvm exec` and hooks, a hook timeout, hooks as
  another user or with a pty, `hvm cp`, `hvm init` and presets.

### 7b: hvm apply

Done; spec at `docs/superpowers/specs/2026-10-22-phase7b-apply-design.md`,
plan at `docs/superpowers/plans/2026-10-22-phase7b-apply.md`. The second
of the three phases cut from the agents' feedback. `hvm apply` asks hvmd
over a new route, `POST /v1/workspaces/{name}/plan`, for the steps that
bring a workspace to its `hvm.yaml`, in the fixed order create, stop,
rebuild, resize, secrets and start, prints them with a reason each, and
runs them through the routes the commands of the same names use, printing
`apply: STEP` before each; `--dry-run` stops after the plan, and the run
ends with the workspace running unless `--no-start`. A failed step ends it
with `apply stopped at STEP; run hvm apply again to continue`, and a rerun
plans again from the live row. hvmd records a digest of the build
context, over the packed entries' names, modes, link targets, sizes and
contents but not their times or owners, at create and rebuild, shows it as
`context_digest` in `hvm inspect` and carries it through snapshots, clones
and restores, so apply tells a Dockerfile change from a `touch`.
`hvm rebuild --drop-data` removes the data disk of a workspace whose YAML
no longer declares `data`, keeping its name, address, host key and
snapshots; without the flag the rebuild and resize refusal names it and
`hvm apply --dry-run`, and apply refuses a plan that drops the disk
unless given the same flag. `hvm secrets` with the values hvmd already
holds prints `secrets of demo unchanged`, delivers nothing and runs no
`on_secrets` (smoke checks 60 to 68).

Decided during design:

- The plan is computed by hvmd, where the row is; the steps run through
  the existing routes, so each step fails and leaves the workspace as its
  command does, and the lock is released between steps.
- Apply stops a running or suspended workspace when a rebuild or resize
  needs it, creates a missing one, and always ends with it running unless
  `--no-start`.
- The digest is over the entries of the packed context, not the tar
  bytes, and hvmd stores its own computation of what it received.
- Dropping the data disk is a rebuild flag, not a recreate, so the
  workspace keeps everything but the disk.

Decided during implementation: `image unknown` is the first rebuild
reason, since an empty recorded digest always differs from the one sent;
apply refuses without `--drop-data` whenever the plan drops the disk,
whatever reason its rebuild line gives; a suspended workspace with nothing
to change plans nothing, or the secrets step alone; a secrets step is
planned whenever secrets are declared, since the plan never sees values,
and is a no-op when they are unchanged; apply prints its own
`stopped NAME` and `started NAME` lines; a connection to hvmd lost under a
step exits 125.

Deferred to later:

- Apply takes the workspace lock per step, so another command can run
  between two steps; one route holding the lock across every step was
  left out. See 7f below.
- The build context is packed twice for a create or a rebuild, once for
  the digest and once for the upload. Kept in 7d: Dmitry chose the two
  streamed passes over a temp file.
- Apply does not notice an hvmd upgrade whose agent needs a rebuild;
  recording the agent version per row would let it plan one. Such a
  workspace still takes `hvm rebuild`. Done in 7d; see 7d below.
- A `data.ext4` left behind when its removal after a drop failed, or hvmd
  died between the row update and the removal, is not removed by a later
  rebuild without `data`; `hvm rm` removes it with the workspace. Done in
  7d; see 7d below.
- After a failed `on_secrets`, `hvm secrets` with the same values does
  nothing; the hook's command is run with `hvm exec`, or a value changed.
  A row flag recording a failed delivery would let a retry redeliver. Done
  in 7d; see 7d below.
- 7c: build-time secrets through BuildKit `--secret`, without ssh mounts.
  Done; see 7c below.
- A Dockerfile lint, `hvm validate`, `hvm init` and presets. See 7f below.

### 7c: build secrets and agent forwarding

Done; spec at
`docs/superpowers/specs/2026-10-22-phase7c-build-secrets-design.md`, plan
at `docs/superpowers/plans/2026-10-22-phase7c-build-secrets.md`. The last
of the three phases cut from the agents' feedback. Every secret `hvm.yaml`
declares is passed to the user's Dockerfile build as a BuildKit secret
under its name, `--secret id=NAME,src=PATH` from a root-only file removed
after the build, and a step reads it with
`RUN --mount=type=secret,id=NAME`, at `/run/secrets/NAME` for that step
only; a mount is `required=false` by default, and `required=true` fails
the build with `secret NAME: not found`. A step that mounts a secret
never runs from the cache: hvmd scans the Dockerfile's `RUN` instructions
and passes `--no-cache` for the whole build when the Dockerfile mounts a
secret in any stage. hvmd stores a digest of the mounted secrets' values
beside the context digest at create and rebuild and carries it through
snapshots, clones and restores; `hvm apply` sends the digest of the values
it resolved, and the plan gains the rebuild reason `build secret changed`,
after `image unknown` and `build context changed`. `hvm ssh`,
`hvm forward` and the `hvm ssh-config` stanza forward the ssh agent by
default, `-o ForwardAgent=yes` and `ForwardAgent yes`, and
`hvm ssh NAME -- -a` turns it off (smoke checks 57, corrected, and 69 to
74).

Decided during design:

- No new YAML key: every declared secret is available to the build, since
  the Dockerfile opts in by name and BuildKit copies an unmounted secret
  nowhere. Only the user's Dockerfile build gets them, not the
  provisioning build.
- The values reach `docker buildx build` as files, since the host command
  seam takes no environment.
- A build secret is also a runtime secret, stored and delivered as before.
- `hvm apply` rebuilds when a secret the Dockerfile mounts changed, not
  when any secret changed: the CLI and hvmd each digest the mounted
  secrets' values, and a secret the Dockerfile does not mount never plans
  a rebuild, while `hvm secrets` alone leaves the image as built.
- BuildKit keys a step by its command and inputs, not by a mounted
  secret's content, and its cache is one per Docker daemon, shared by
  every owner on the host, so a step that mounts a secret never runs from
  the cache; the README shows a named stage for those steps, planned to
  keep the rest cached, which the implementation found unsafe, below.
- Agent forwarding is on by default wherever the ssh arguments reach, the
  editor's stanza included; OpenSSH's `-a` beats `-o ForwardAgent=yes`
  whatever the order, so `-- -a` is the opt-out and no flag was added.
  `hvm exec` and hooks still get no agent.

Decided during implementation: the scan skips the bodies of the heredocs
a `RUN`, `COPY` or `ADD` opens, so their text is never read as an
instruction. The per-stage filter first shipped, `--no-cache-filter` for
every named stage that mounts a secret, was replaced by `--no-cache` for
the whole build after a probe on the host: BuildKit reruns the filtered
stage, but serves the final stage's `COPY --from` of it `CACHED` with a
previous build's content, since it keys that step by its definition and
its inputs' cache keys, not by the rerun stage's output. `--no-cache` gave
the right content every time, and a `FROM` of the filtered stage reran and
was not stale; only `COPY --from` was.

Deferred to later:

- A cache for the steps that mount a secret.
- A stage-closure filter: `--no-cache-filter` for the stages that mount a
  secret and every stage that copies from one transitively, so stages
  that neither mount a secret nor copy from such a stage stay cached, with
  `--no-cache` when any stage in the closure has no name. Done in 7d; see
  7d below.
- Ssh mounts in the build, `--mount=type=ssh`. Done in 7d; see 7d below.
- A build-only secret, kept out of the store and the guest; it would make
  `hvm apply` carry values on every run to detect a change. Done in 7d;
  see 7d below.
- Agent forwarding into `hvm exec` and hooks. Amended in 7e: exec and
  hooks get the in-guest agent for the keys the workspace holds; see 7e
  below. A relayed laptop agent stays deferred. See 7f below.
- The 7b leftovers: a row flag recording a failed delivery, so a retry of
  `hvm secrets` redelivers, and the orphan `data.ext4` a failed drop
  leaves; the per-step lock, the double pack and the agent-version
  check of apply; a Dockerfile lint, `hvm validate`, `hvm init` and
  presets. Done in 7d for the flag, the orphan disk and the agent-version
  check, and the double pack kept by Dmitry's choice; see 7d below. The
  per-step lock, the lint, `hvm validate`, `hvm init` and presets: see 7f
  below.

### 7e: in-guest ssh agent

Done; spec at
`docs/superpowers/specs/2026-11-02-phase7e-in-guest-ssh-agent-design.md`,
plan at `docs/superpowers/plans/2026-11-02-phase7e-in-guest-ssh-agent.md`.
Cut from a daily pain: a process started over `hvm ssh` inherits that
session's forwarded agent socket, which sshd removes when the laptop
sleeps and the session dies, so a long-running process such as a Claude
session goes keyless. A secret gains `ssh_key: true`, which takes an
unencrypted OpenSSH private key: the CLI and hvmd refuse any other value
with `secret NAME: not an openssh private key`, or with
`secret NAME: key has a passphrase; decrypt it with a command source or ssh-keygen -p on a copy`,
which `hvm secrets --check` shows after `missing:`. At every start,
resume and delivery the agent's `Setup` loads the flagged secrets into an
in-memory keyring inside `hvm-agent`, each named after its secret, served
on `/run/hvm/ssh/agent.sock`, 0600 in a 0700 directory owned by the
default user, which exists exactly while a key is loaded, and exports
`SSH_AUTH_SOCK` in `/run/hvm/env` meanwhile, so login shells, `hvm exec`
and hooks sign with the workspace's own keys; the profile snippet keeps a
forwarded agent as `SSH_AUTH_SOCK_FORWARDED`, and non-login shells keep
the forwarded socket. Store migration 10 adds the flag to secrets and
snapshot secrets, carried by snapshots and clones, while a restore keeps
the workspace's own secrets, flag included; `SSH_AUTH_SOCK` and
`SSH_AUTH_SOCK_FORWARDED` become reserved secret names; protocol 9
carries the flag, so every workspace built before it needs one
`hvm rebuild` (smoke checks 75 to 80).

Decided during design:

- The key may leave the laptop: it is a secret like every other, resolved
  on the machine running `hvm`, stored in hvmd's root-only database and
  delivered at every start, so a start needs no laptop. A user whose keys
  must stay in the laptop's agent keeps forwarding.
- The agent is an in-memory keyring inside `hvm-agent`,
  `golang.org/x/crypto/ssh/agent`, not the guest's `ssh-agent` binary:
  nothing to install in the image and no child process to supervise. The
  agent protocol has no key export, so a process in the guest can sign
  with the key, not copy it.
- The in-guest agent wins over a forwarded one in login shells, `hvm exec`
  and hooks, since OpenSSH cannot chain agents and the other order would
  leave a process started from a login on the dying socket; the forwarded
  socket stays reachable as `SSH_AUTH_SOCK_FORWARDED`.
- One boolean on the secret entry, `ssh_key`, in `hvm.yaml` only; no new
  command and no new flag, `hvm ssh` forwarding by default as before.
- A passphrase-protected key is refused, not prompted for; certificates
  are out of scope.
- The socket exists exactly while a key is loaded, so a workspace without
  one is untouched and no empty agent shadows a forwarded one.
- The 7d spec's 7e, agent forwarding into `hvm exec` and hooks through a
  relay session, moves to a later phase: the keys the workspace holds are
  what exec and hooks needed, and a relay would not survive a sleeping
  laptop either.

Decided during implementation: a restore keeps the workspace's own
secrets, as the 5b spec says, so the flag survives a restore rather than
coming from the snapshot, while a clone takes the snapshot's secrets, flag
included; and the CLI, hvmd and the agent parse a flagged value through
one function, `internal/sshkey.ParsePrivate`, so the three refuse it with
the same words. A load builds a fresh keyring and swaps it in once every
key is added, so a ring a user locked with `ssh-add -x` or a key that
fails to add never touches the set being served, and a connection opened
before a load keeps the ring it connected to, emptied by the load that
replaced it, so it never signs with a dropped key or sees a later set.

Deferred to later:

- A relayed laptop agent into `hvm exec` and hooks. See 7f below.
- A passphrase, or a `passphrase:` secret, for an encrypted key. Done in
  7h as a `passphrase` source beside the key's, resolved and used on the
  laptop; see 7h below.
- Ssh certificates; key lifetimes and confirmation; an agent socket the
  user chooses.
- Feeding 7d's ssh mounts from this keyring rather than from the secret's
  value, since the build runs on the host, where the keyring does not.
- 7d, the consolidation designed in
  `docs/superpowers/specs/2026-10-22-phase7d-consolidation-design.md` and
  not yet implemented, is the phase that follows, its migration renumbered
  11 and its smoke checks 81 to 88. Done; see 7d below.

Deferred to 7d from the 7e reviews, every item the task reviews and the
final review set aside as minor:

- `agent/sshagent.go`: a failed final chown of the directory in `up`
  leaves a renamed `agent.sock` with nothing listening; remove it on that
  error path. `Load` with the listener up does not re-check that the
  socket file still exists, nor re-apply a changed uid; an `Lstat` for a
  socket before the early return, falling through to `up`, closes both.
  The `Keyring.Dir` doc should say `Close` leaves the socket and the
  directory in place. Done in 7d.
- `agent/secrets.go`: the `SecretWriter` doc names the not-a-key text but
  not the passphrase text; the `NewRunSecrets` doc should warn that a test
  must never pass a flagged key with nil keys, since the package keyring's
  directory is fixed by the first root it sees. Done in 7d.
- Agent tests: a failed chown or rename leaving no `.agent.sock.tmp`; the
  leftover tmp removed before the bind; a refusal after a successful
  flagged set keeping the old keys and files; the no-socket assertion of
  `TestWriteSecretsRefusesBadKey` cannot fail on a fresh keyring; the
  snippet test reads shell variables, so a `printenv` through a child
  would pin the `export`; `builder_test.go` pins the snippet as a second
  escaped literal. Done in 7d.
- `internal/sshkey`: `ParsePrivate` drops the underlying parse error
  behind `ErrNotKey`; its doc, the README, the example comment and the
  reference say "unencrypted OpenSSH private key" though PEM RSA, EC and
  PKCS#8 keys parse too; the `pem` result of `sshkeytest.Ed25519` shadows
  the `encoding/pem` import; `TestParsePrivate` has no subtests. Done in
  7d, except the wrapping. Decided in 7d: `ParsePrivate` keeps the bare
  error, since its text is pinned by checks 75 to 80 and the docs, and the
  `x/crypto` texts behind it say nothing a user can act on; the docs now
  say OpenSSH or PEM.
- `secrets.Check` parses an oversized flagged value before the size line
  refuses it, and `Report` shows only the parse error. Done in 7d for the
  order, the size now checked first. Decided in 7d: `Report` is unchanged,
  since `--check` reports whether a source resolves and not the size
  limits, and no private key is over 64 KiB.
- Test polish: `TestProtocolEightFields` asserts 9 under a name about 8;
  nine schema-version literals in `store_test.go` could be
  `len(migrations)`; `TestCreateRefusesBadSSHKey` passed before the change
  it sits beside; two new `manager` tests lack a one-line comment. Done in
  7d, the schema versions through `len(migrations)`.
- Docs: the 7a spec's decision bullet ending "hooks and `hvm exec` still
  get none" lacks a 7e amendment; the README's `ssh_key` example reuses
  the name `git_ssh_key` from the `path` example above it; the skill's
  "Check secrets resolve" row omits that an unparsable flagged key exits 1
  even when optional; the README's mixed-set wording could say a login then
  has no working agent under `SSH_AUTH_SOCK` and should use
  `SSH_AUTH_SOCK_FORWARDED`. Done in 7d.

### 7d: consolidation after 7c and 7e

Done; spec at
`docs/superpowers/specs/2026-10-22-phase7d-consolidation-design.md`, plan
at `docs/superpowers/plans/2026-10-22-phase7d-consolidation.md`. Closes
the items the 7a, 7b, 7c and 7e reviews deferred, around one design
change: a Dockerfile that mounts a secret no longer rebuilds every stage.
hvmd passes `--no-cache-filter` for the stage closure, the stages that
mount a secret or an ssh key and every stage that depends on one,
transitively, through `FROM`, `COPY --from` or a `from=` mount option, and
`--no-cache` for the whole build only when the closure holds a stage
without a name or a stage outside it makes a reference with `$`, so
unrelated stages stay cached again; the scan removes the quotes of a
`--mount` flag as BuildKit does. A `RUN --mount=type=ssh,id=NAME` is fed
from a secret holding a private key, `--ssh NAME=FILE` for the mounted ids
only, and the build-secrets digest covers the ssh ids with the secret
ids. `build_only: true` keeps a secret to the build: hvmd never stores,
delivers, snapshots or reports it, the CLI leaves it out of `hvm secrets`
and the plan's count, and it takes no `export`, `path`, `owner`, `mode`
or `ssh_key`. `hooks.timeout` limits each hook command, which past it
fails as `<hook> <i>/<n>: timed out after <timeout>`, the workspace
running. Store migration 11 adds `secrets_pending`, so a failed delivery
or `on_secrets` hook makes the same `hvm secrets` deliver and run the hook
again instead of printing `unchanged`, and `agent_protocol` on workspaces
and snapshots, recorded at create and rebuild and by a start that refuses
an old agent, shown by `hvm inspect`, so `hvm apply` plans
`rebuild: agent outdated`. A rebuild removes an orphan `data.ext4`,
logging `removed orphan data disk`; a build whose secrets directory could
not be removed fails as `build user image: remove build secrets: <error>`;
`hvm secrets --check` runs before the endpoint is resolved, so an unknown
context does not stop it; a Ctrl-C that tears a context's tunnel down
exits 130 from `hvm apply` and `hvm secrets`; rebuild and restore write
`create_pending` in their one spec update. The items the 7e reviews set
aside are closed or ruled on, as the 7e section above marks them (smoke
checks 81 to 88).

Decided during design:

- The cache rule is a closure. 7c's `--no-cache-filter` on the mounting
  stage alone served the final stage's `COPY --from` of it from the cache;
  probes on 2026-10-22 with a 12, 12, 20, 12, 20, 12 sequence of values
  found the filter on the mounting stage and on the stage that copies from
  it right every time, as `--no-cache` is. A `FROM` child, a `from=` mount
  and a `COPY --from=0` by index join the closure anyway, since a filtered
  stage never consults the cache.
- Every reference the scan cannot resolve fails closed to `--no-cache`.
- A failed delivery or `on_secrets` hook is recorded on the row, not
  inferred from the values, so a retry with the same values redelivers.
- The agent protocol is recorded per row at create and rebuild, and by a
  start that refuses an old agent, so a row built before 7d, which has
  none, plans nothing on that account until a start has seen its agent.
- The double pack of the build context in `hvm apply` stays: Dmitry chose
  the two streamed passes over a temp file.
- Ssh mounts are fed from a secret's value, not from a relayed agent.
  BuildKit's `--ssh ID=PATH` takes a private key file and fails the build
  on a file that is not a key even when nothing mounts it, so hvmd offers
  only the ids the Dockerfile mounts as ssh.
- A build-only secret leaves no value in hvmd: its share of the
  build-secrets digest is all hvmd keeps, and the CLI provides the value on
  every command that builds.
- A hook timeout applies per command, and absent means no limit.

Decided during implementation: `ssh_key` joined the keys `build_only`
refuses, since a build-only value never reaches the guest whose keyring
the flag feeds, the message reading
`secrets[i]: build_only takes no export, path, owner, mode or ssh_key`;
`SetSecrets` sets the pending flag before it replaces the rows, so a
failed write of the rows leaves the flag set and the next call
redelivers; the `$` rule is relative to the closure, a `$` reference
setting `--no-cache` only from a stage outside it when some stage mounts a
secret or a key; the in-guest agent's `Load` with its listener up checks
the socket and rebinds it through `up` when it is gone, not a socket, or
for another owner, rather than chowning inside the user's directory, so
root never touches a path in a directory the user owns; the migration
tests assert `len(migrations)` rather than a schema-version literal;
`Restore`'s write-back after a failed copy restores the row's own
`create_pending`; and only an expired limit is `timed out`, a guest
failure under a limit staying `guest unreachable`.

Deferred to later:

- The laptop's agent relayed into `hvm exec` and hooks, and one lock
  across every `hvm apply` step. See 7f below.
- `hvm validate`, `hvm init`, presets and a Dockerfile lint. See 7f
  below.
- A secrets step when the runtime list becomes empty: a YAML whose
  secrets are all `build_only`, or that drops its last secret, plans none,
  so the stored rows stay until a rebuild or `hvm secrets`. A 7f
  candidate. Done in 7h: the plan's `secrets: none declared, N stored`
  step clears them.
- A cache for the steps that mount a secret; feeding the ssh mounts from
  the in-guest keyring rather than from the secret's value, since the
  build runs on the host.
- Hooks as another user or with a pty, `hvm cp`, persisted paths instead
  of a whole data mount, the Windows context client, the OpenAPI document.

Deferred from the 7d final review, all judged minor:

- A rebuild leaves `secrets_pending` as it was, so after a failed
  `on_secrets` an apply that rebuilds runs the hook once more at its next
  `secrets` step, for a set the rebuild already delivered.
- A delivery refused by an old agent in `SetSecrets` does not record the
  agent's protocol the way a refused start does, so a pre-7d workspace left
  running across the upgrade needs a stop and a refused start before
  `agent outdated` is planned.
- `hvm secrets` on a stopped workspace with the flag set prints `updated`
  for an equal set, by design.
- `store.SpecUpdate.AgentProtocol` is a plain int where 0 clears, so a
  future writer that omits it resets the column; a `*int` would be safer.
- The plan runs the `secrets` step before `start` on a stopped workspace,
  so a fixed `on_secrets` runs at the second apply, the pending flag making
  that apply correct.

7h closed all five: a start runs `on_secrets` for a set flag, which settles
the first, third and fifth; a refused delivery records the protocol; and
`AgentProtocol` is a `*int`. See 7h below.

### 7g: data-disk hook, image environment, host DNS default

Done; spec at
`docs/superpowers/specs/2026-11-03-phase7g-data-hook-env-dns-design.md`,
plan at `docs/superpowers/plans/2026-11-03-phase7g-data-hook-env-dns.md`.
Cut from the boilerplate a team driving HVM through an agent carried in
its `hvm.yaml` files, taking only the asks that close a gap in what
shipped. `hooks.on_data_create` runs once per data disk, at the first
start after hvmd makes it: store migration 12 adds `data_create_pending`
to workspaces and snapshots, set where `makeDataDisk` seeds a disk, at a
create with `data` and at a rebuild that adds or recreates one, and
nowhere else, so a disk that existed before never runs the hook; the
hooks run `on_create`, `on_data_create`, `on_start`, a failure keeping the
flag, and `hvm apply` plans `stop: on_data_create pending`; a YAML that
names the hook without `data` is refused with
`hooks.on_data_create: needs a data disk`. `image.Build` reads the user
image's `Env` and `WorkingDir` from one `docker image inspect`, stored as
`image_env` and `image_workdir`, and `hvm.yaml` gains `env`, a map of at
most 64 entries with `HOME`, `USER`, `HVM_WORKSPACE`, `HVM_HOOK`,
`SSH_AUTH_SOCK` and `SSH_AUTH_SOCK_FORWARDED` reserved, and `workdir`,
both no-build settings that `Resize` writes and the plan names after
`hooks`. Protocol 10 carries them in `Setup` at every start; the agent
writes `/etc/hvm/env`, the image's entries then the YAML's in name order,
its values expanded for the default user, and `/etc/hvm/workdir`, which
every exec, hooks included, reads for its environment, the bare command
looked up along its `PATH`, and for its working directory after
`--workdir`, a missing one falling back to the home with a warning in the
agent's log; `/etc/profile.d/hvm-env.sh` gives login shells the same
variables. hvmd's `--default-dns`, `1.1.1.1` unless set, fills the
resolvers of a spec whose YAML names none, so a changed flag plans `dns`
on every such workspace; the CLI sends the list as written (smoke checks
89 to 96).

Answered without a feature:

- The git identity and `glab auth login` commands both hooks repeated
  belong in a script in the build context that both hooks call.
- Verified `known_hosts` lines reach the guest through a secret with a
  `file` source and a `path`, both `~/.ssh/known_hosts`, which 7a
  shipped; the README shows it.
- A checkout matching the laptop's is the README's rsync recipe through
  `hvm ssh-config`.

Amended: the 7a spec on the hook list and the hook order, the 7b spec on
`env` and `workdir` in the plan, `on_data_create pending` and the DNS
default filled by hvmd, the 6a spec on the two files the agent writes
beside the identity files, and the 7g spec itself on the agent's hook-name
check, which had to gain `on_data_create`.

Deferred to later:

- `WORKDIR` for `hvm ssh`, which lands in the home directory as any ssh
  login does, since a `profile.d` `cd` would surprise editors and tools
  that run commands over ssh.
- `env` or `workdir` per hook. Closed in part by 7h: `hooks.env` and
  `hooks.workdir` apply to every hook command, while a per-hook form stays
  out.
- A per-user secrets file under `~/.config/hvm/secrets/`, a candidate for
  7f's CLI work.
- `dns: host`: the host's resolver is often a loopback stub the guest
  cannot reach, and `--default-dns` covers the corporate case.

### 7h: consolidation after 7g

Done; spec at
`docs/superpowers/specs/2026-11-03-phase7h-consolidation-design.md`, plan
at `docs/superpowers/plans/2026-11-03-phase7h-consolidation.md`. Closes
what the 7a to 7g reviews parked and the small deferrals the roadmap
carried, before 7f opens new CLI surface. `hooks.env` and `hooks.workdir`
give every hook command variables and a working directory of their own,
under the rules of `env` and `workdir`, carried in the `hooks` JSON column
with no migration: protocol 11 adds `env` to the exec request, which
`runHook` fills from `hooks.env` in name order beside `dir` from
`hooks.workdir`; the agent resolves a leading `~/` in `dir`, for
`hvm exec --workdir` too, fails a command whose `dir` is not a directory,
applies the entries after the exported secrets and before `HVM_HOOK`, each
value expanded against the environment so far, and looks a bare command up
along the `PATH` that results. A `passphrase` source beside an `ssh_key`
secret's, of the same four kinds, is resolved on the laptop and decrypts
the key there through `sshkey.Decrypt`, which re-encodes it as an
unencrypted OpenSSH key, so hvmd, the store and the agent change nothing;
`hvm secrets --check` prints `file PATH + passphrase env NAME` and
`missing: wrong passphrase`. `hvm apply` plans
`secrets: none declared, N stored` when the YAML declares no runtime
secret and the workspace stores N, or `none declared, delivery pending`
after such a clear failed, and the step sends the empty list, which clears
the guest's secrets. `secrets_pending` means a delivery whose `on_secrets`
has still to succeed: a start whose other hooks succeeded runs
`on_secrets` for a set flag, on a boot or a resume, and clears it. Every
workspace plans `rebuild: agent outdated` once for protocol 11 (smoke
checks 97 to 104).

What each review minor became:

- The 7d final review's five, listed at the end of the 7d section: the
  rebuild that left `secrets_pending`, the plan that ran a fixed
  `on_secrets` only at the second apply and the `updated` a stopped
  workspace prints for an equal set are settled by the start running
  `on_secrets` for a set flag, the last now documented as meaning the next
  start runs it; a delivery refused by an old agent records the agent's
  protocol as a refused start does; `store.SpecUpdate.AgentProtocol` is a
  `*int`, nil leaving the column.
- A `--drop-data` rebuild writes `data_create_pending` false in the update
  that removes the disk, so `hvm inspect` never shows a pending data hook
  on a workspace without a data disk.
- The setup frame limit, a known limitation since 7g, became a check:
  hvmd encodes the `Setup` a start would send before `hvm secrets`,
  `hvm create`, `hvm rebuild` or `hvm resize` stores secrets or
  environment and refuses one over 2 MiB with
  `secrets and environment do not fit the setup frame of 2 MiB`, create
  and rebuild after the build. The spec's arithmetic pin gave way to a
  boundary test of that check, since nothing bounds the number of secrets
  and JSON escaping can make a path or a value up to six times its
  length.
- `hvmLineRE` captures `([^\r\n]*)` with `\r?` before its anchor and
  `hvmLine` falls back to the full text on an empty capture;
  `storage.WriteFile` has tests for a stale `.tmp` and a directory at its
  path; the doc comments 7g left over 80 columns are reflowed.

Decided during implementation: the agent refuses a malformed request
`env` entry with the bare `bad env entry "X"`, as it refuses a relative
`dir`; the bare command lookup runs after the request's entries, so a
`hooks.env` `PATH` reaches it; `sshkey.Decrypt` replaces the two random
check values of the OpenSSH block with bytes of the public key's sha256,
so the same key and passphrase give the same bytes and a rerun reports
`unchanged` rather than a new secret or `build secret changed`; a
passphrase read from a `file` loses one trailing newline and an empty one
is refused; the empty secrets step also plans
`none declared, delivery pending`, so a clear whose delivery or
`on_secrets` failed is retried; and the message for an encrypted key
without a passphrase became
`key has a passphrase; give it as passphrase beside the source, or decrypt a copy with ssh-keygen -p`.

Amended: the 7a spec on `hooks.env`, `hooks.workdir` and `on_secrets` at
a start; the 7b spec on the empty secrets step; the 7d spec on the flag's
rule, the recorded protocol and the pointer; the 7e spec on the
passphrase; the 7g spec on `--drop-data` and the frame check; and the 7h
spec itself on the `bad env entry` text, the deterministic re-encoding,
the second reason of the empty secrets step and the frame check that
replaced the arithmetic pin.

Deferred to later:

- A per-user secrets file under `~/.config/hvm/secrets/` and `WORKDIR` for
  `hvm ssh`, as 7g left them.
- A per-hook `env` or `workdir`, and an `--env` flag on `hvm exec`.
- A passphrase prompt, or a passphrase kept by hvmd.
- 7f: `hvm validate`, `hvm init`, presets, a Dockerfile lint, the laptop's
  agent relayed into `hvm exec` and hooks, one lock across every
  `hvm apply` step. See 7f below.
- `hvm cp`, persisted paths, the Windows context client, the OpenAPI
  document, a cache for build steps that mount a secret, ssh mounts fed
  from the in-guest keyring.

### 8a: memory reclaim

Done; spec at
`docs/superpowers/specs/2026-11-16-phase8a-memory-reclaim-design.md`, plan
at `docs/superpowers/plans/2026-11-16-phase8a-memory-reclaim.md`. A
workspace cost its host what its guest had ever touched, so every
long-lived one drifted up to its full `memory_mib`. `vmm.Configure` now
installs a virtio balloon on every boot, inflated to nothing, deflating
when the guest runs out of memory, its statistics polled every second and
free page reporting on, as the last call before the start; store migration 13
adds `balloon` to workspaces, set by a boot and left alone by a resume,
whose snapshot carries the machine. Free page reporting hands memory the
guest frees back to the host within seconds with no command. A squeeze
returns the guest's cold file cache: it reads the `RssAnon` of the VM's
Firecracker process and the balloon's statistics, inflates the balloon to
the guest's available memory, never more than `memory_mib`, less a reserve
of an eighth of `memory_mib` and at least 128 MiB, waits up to 10 s, and
always lets it go again; under 64 MiB of target or of expected gain it
touches nothing. It takes no workspace lock but a registration beside it,
so an owner's command never fails as busy because of hvmd, `Suspend` and
`TakeSnapshot` settle a squeeze before the freeze, and an adopt or a
resume resets the balloon. `hvm reclaim NAME` squeezes one workspace and
prints `reclaimed N MiB from NAME` or `nothing to reclaim from NAME`;
a loop beside `Watch` wakes every 5 s whatever the threshold and, while
the host's `MemAvailable` is below hvmd's `--reclaim-below-mib`, 15% of
the host's memory unless set, 0 for never, squeezes guests of every
owner, largest expected gain first, a squeezed workspace resting 60 s;
`internal/hostmem` reads
the host's and a process's memory behind seams in `manager.Config`.
`hvm inspect` gains a `memory` object, `host_mib`, `balloon` and the
guest's total, available, cache and free MiB. The guest agent and
`wire.Protocol` do not change, so nothing is rebuilt; a workspace running
or suspended across the upgrade gets the device at its next stop and start
(smoke checks 105 to 110).

Decided during implementation: the route is
`POST /v1/workspaces/{name}/reclaim`, under the prefix every route has;
the state errors print with their sentinel,
`wrong workspace state: workspace is stopped` and
`wrong workspace state: no balloon device: stop and start NAME`;
`PUT /balloon` is the last configuration call, directly before the start;
the `memory` object is read only when asked for, `hvm inspect` sending
`GET /v1/workspaces/{name}?memory=1`, which `Manager.Inspect` serves, while
the plain route behind `hvm ssh`, `hvm forward` and `hvm ssh-config`
reads no memory; a pass of the loop skips without a warning a
workspace that stopped or that an action took after the pass listed it,
and only another failure logs one; the reads of a squeeze and of an
inspect and the patch that inflates the balloon each run under hvmd's
Firecracker call timeout, so a Firecracker that never answers neither
hangs `hvm inspect` nor parks the loop on one VM; the loop measures
each candidate once to rank it, and the squeeze measures it again; a
patch back to 0 that fails records the workspace, and the loop, which
therefore runs at a threshold of 0 too, retries it at every tick until it
succeeds or the row is gone, not running or without the device; a squeeze
that the owner's own `hvm suspend` or `hvm snapshot take` cancels fails
as `workspace busy: NAME`; the loop's silent skip holds whenever the
stop, the removal or the action lands, during the measure or the squeeze
included; and the `memory` object leaves the guest's four figures out
while the guest has reported no statistics.

Amended: the 8a spec itself on the route's prefix, the state errors as
printed, the position of `PUT /balloon`, the bound on the Firecracker
calls, the memory object read only for `hvm inspect`, the loop's silent
skip and its second measure, the retry of a failed release, the busy
error of a cancelled squeeze and the guest figures left out before the
first report.

Deferred to later, the spec's non-goals:

- Changing `memory_mib` of a running workspace, which is memory hotplug,
  a different Firecracker device.
- Refusing a start or a create because the host is short of memory.
- A quota change: `--max-memory-mib` still counts every workspace at its
  full `memory_mib`.
- A smaller suspend snapshot: the memory file stays the VM's full memory,
  squeezed or not.
- A per-workspace setting in `hvm.yaml`, which on a shared host would
  defeat the point.

### 8b: a name given on the command line

Done; spec at
`docs/superpowers/specs/2026-11-17-phase8b-name-override-design.md`, plan
at `docs/superpowers/plans/2026-11-17-phase8b-name-override.md`. One
`hvm.yaml` described one workspace, its name being a key of the file, so
several workspaces of one Dockerfile took a copy of the YAML each.
`hvm create`, `hvm apply`, `hvm rebuild`, `hvm resize` and `hvm secrets`,
`--check` included, now take `--name NAME`, which `spec.LoadAs` puts in
place of the YAML's `name` before the file is validated, so the file may
leave it out. The CLI checks NAME against `spec.NamePattern` right after
the command line parses, before `-f` is resolved, and refuses one that
does not fit, the empty one included, as
`hvm: --name: must match ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$, got "NAME"`
with exit 2: a flag that is given is never taken as absent, so
`--name "$N"` with `N` unset does not fall back to the YAML's name. hvmd,
the agent, `wire.Protocol`, `api` and the store do not change: the
hostname, `HVM_WORKSPACE` and every printed line come from the row, and
the `hvm.yaml` is left out of the build context, so the workspaces of one
manifest plan on their own (smoke checks 111 and 112).

Deferred to later, the spec's non-goals:

- A `count` or `replicas` key, or one command that makes several
  workspaces.
- Values that differ per workspace inside one manifest.
- hvmd remembering which manifest a workspace came from, so a command
  without the flag could be refused for a workspace made with it.

### 7f: validate, init, presets and lint

Not started; no spec yet. The scope, from the 7d spec's out-of-scope list
and the items 7e moved out:

- `hvm validate`, `hvm init`, presets and a Dockerfile lint, deferred
  since 7b: new CLI surface, each with a design of its own.
- The laptop's ssh agent relayed into `hvm exec` and hooks, which needs an
  agent relay session in the wire protocol and a protocol bump, so every
  workspace rebuilds once.
- One lock held across every `hvm apply` step, which needs a lease or an
  apply route in hvmd.
- The minors deferred from the 7d final review, listed at the end of the
  7d section above. Done in 7h.

It waits because none of it closes a gap in what shipped: 7e gave
`hvm exec` and hooks the workspace's own keys, so a relay would add only
the laptop-only ones and would not survive a sleeping laptop either;
apply's per-step lock leaves a race that the next apply plans around; and
the new commands want a design of their own rather than a
consolidation's.

### 5: later

Egress policies, `devcontainer.json` import, prebuilt base images,
multi-host scheduling if ever needed. From phase 3: the embedded ssh client,
Windows support for contexts, and the OpenAPI document.

## Open ordering decision

Decided 2026-10-13: 3 before 4a.
