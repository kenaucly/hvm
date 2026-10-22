# HVM phase 4b-1: durable disks

2026-10-14. The first half of phase 4b of `docs/ROADMAP.md`: a persistent data disk, `hvm rebuild` and `hvm resize`. Builds on `2026-10-12-phase2a-hvmd-core-design.md` (store, create, start), `2026-10-13-phase2b-guest-agent-exec-design.md` (the frame protocol) and `2026-10-13-phase4a-interactive-shell-design.md` (default user, baked keys, protocol 2). The second half, 4b-2, is port forwarding and secrets, designed separately once this phase has shipped, so that its protocol bump reaches existing workspaces through `hvm rebuild` instead of forcing re-creates.

## Goal

A workspace that survives its own image. Done when, on a KVM host with Docker: `hvm create -f hvm.yaml` with a `data` key gives a workspace whose `/home` is a separate disk; a file written there survives `hvm stop`, `hvm rebuild -f hvm.yaml` and `hvm start`, while a package added to the Dockerfile between the two appears; `hvm resize -f hvm.yaml` with a larger `size_gib` grows `/home` in seconds; and a workspace created under phase 4a, or before it, starts again after one `hvm rebuild` with the current agent and a host key, with nothing re-created.

## Decisions carried in

Decided during design on 2026-10-14:

- **4b is two specs.** This one is disks on the host side: data disk, rebuild, resize. 4b-2 is the runtime side: port forwarding and secrets. Rebuild is the dependency between them.
- **The data disk is opt-in**, declared in `hvm.yaml` with a mount point the user chooses; without the key nothing changes from today.
- **The YAML is the source of truth.** Rebuild applies every change in it, resize applies the subset that needs no build. Neither shrinks a disk, neither drops a data disk. Amended in 7b: `hvm rebuild --drop-data` drops the data disk of a workspace whose YAML no longer declares `data`, removing `data.ext4` once the new root disk and the row are in place, and `hvm apply --drop-data` plans and runs that rebuild; see 2026-10-22-phase7b-apply-design.md.
- **Rebuild needs a stopped workspace**, like resize. One state transition, no sessions to interrupt.
- **Rebuild reuses create's build step** on the existing row, so the workspace keeps its index, address, uid, jail and `known_hosts` line.
- **The agent mounts the data disk** on hvmd's instruction at every start, a `Setup` request after `Hello`, rather than an `fstab` line baked into the image. That bumps the protocol to 3; `hvm rebuild` is what delivers the new agent, so no one re-creates a workspace.
- **Seeding happens once, at create**, from whatever the image has at the mount path.

Out of scope: secrets and port forwarding (4b-2); shrinking a disk; more than one data disk; host key rotation; rebuilding a running workspace; `hvm cp`.

## `hvm.yaml` (`spec`)

An optional `data` mapping; the key itself is the opt-in:

```yaml
name: demo
resources:
  disk_gib: 10      # the root disk, as today
data:
  mount: /home      # default /home
  size_gib: 20      # default 10
```

- `mount` is an absolute, clean path (`filepath.Clean` leaves it unchanged, no trailing slash), not `/` and not `/etc`, `/usr`, `/bin`, `/sbin`, `/lib`, `/lib32`, `/lib64`, `/libx32`, `/boot`, `/dev`, `/proc`, `/sys`, `/run` or `/tmp`, nor anything under them. The message names the path: `data.mount: /usr/local is under /usr, which the image owns`. Amended in 4c: `/var/run` and `/var/lock` are refused too, as exact paths and as prefixes like the others, since both are symlinks into `/run` on Debian and Ubuntu and a data disk mounted there would land on the tmpfs the agent needs; `/var` and every other path under it stay allowed.
- `size_gib` follows the `resources` rule: given as 0 it is refused with `data.size_gib: must not be 0; leave it out for the default`.
- `data: {}` means the defaults; `data:` with a null value is the same as no key. Amended in 4b-1: a null value cannot be told from an absent key by the YAML decoder. `Workspace.Data` is a pointer, nil without the key.

`api.CreateSpec` gains `Data *DataSpec` with `Mount string` and `SizeGiB *int`, nil without the key; the manager applies the defaults as it does for resources. `api.Workspace` gains `DataMount string` and `DataGiB int`, empty and 0 without a data disk.

## Store (`store`)

Migration 3: `ALTER TABLE workspaces ADD COLUMN data_mount TEXT NOT NULL DEFAULT ''; ALTER TABLE workspaces ADD COLUMN data_gib INTEGER NOT NULL DEFAULT 0;`. A workspace has a data disk exactly when `data_mount` is not empty. `Workspace` gains `DataMount` and `DataGiB`; `UpdateSpec(ctx, id, vcpus, memoryMiB, diskGiB, dns, dataMount, dataGiB, defaultUser)` writes a rebuild's or resize's result in one statement.

The disk quota counts `disk_gib + data_gib` per workspace; `checkQuota` takes the workspace whose sizes are being set and excludes that workspace's current sizes from the usage, so a rebuild or resize is judged by the growth it asks for.

## Disks on the host (`storage`, `manager`, `vmm`)

Layout under `/var/lib/hvm/vms/<id>/`: `rootfs.ext4` as today, plus `data.ext4` when the workspace has a data disk.

**Seeding at create.** After `Finalize` and before the root disk is made, when the spec has a data disk:

1. `storage.SeedDir(root, mount)` resolves the mount path inside the extracted tree through `os.Root`, as `Finalize` does. The path must be absent or a directory; a file, a symlink or a path leading outside the tree fails the create with `data mount /home is not a directory in the image`.
2. `storage.MakeExt4` makes `data.ext4` from that directory, or from an empty one when it is absent, labelled `hvm-data`, sized `size_gib`, with `root_owner=UID:GID`: the owner of the directory in the image, or the default user's uid and primary gid when the directory is absent, resolved from the tree's `/etc/passwd` and `/etc/group` by `storage.LookupUser(root, name)`. `MakeExt4` grows a `Label` and an `Owner` parameter for this; the root disk keeps `hvm-root` and `0:0`. The existing size check applies: a directory larger than `size_gib` fails with the same message the root disk gives.
3. The directory in the tree is emptied and left in place as the mount point, so the root disk carries no hidden copy of the seed.

Seeding never runs again. A rebuild of a workspace that has a data disk does not open `data.ext4`; a rebuild that adds one seeds from the rebuilt image. Amended in 4b-1: a rebuild of a workspace whose row has a data disk but whose `data.ext4` is missing, as a create interrupted after its row was written leaves it, makes and seeds the disk from the rebuilt image as a rebuild that adds one does.

**Start.** `vmm.Configure` takes an optional data disk and puts a second drive, `drive_id data`, `path_on_host /data.ext4`, not the root device, writable, before the network interface. `vmm.JailConfig` gains `DataPath`, empty without a disk; `PrepareJail` links or copies it to `/data.ext4` in the chroot and chowns it to the VM's uid and gid as it does the root disk. Stop, remove and reconcile need no change: remove deletes the directory, reconcile adopts the unit.

**Growing.** `storage.Grow(ctx, r, path, sizeBytes)` runs, through `internal/run`, `truncate -s <bytes> <path>`, `e2fsck -f -p <path>` and `resize2fs <path>`. `e2fsck -p` exits 0 when clean, 1 when it fixed something, 2 when the system should reboot, which does not apply to an unmounted image; any other status aborts with the command's output in the error, `e2fsck data.ext4: exit status 4: <output>`. The file has already been grown by then, which ext4 does not mind, and the next resize or rebuild retries. Amended in 4b-1: `Grow` stats the file first. A file larger than the requested size fails with `data.ext4 is 30 GiB on disk; refusing to shrink it to 20 GiB` before any command runs, since the row can lag the file after a partial resize; a file already at the requested size skips `truncate` but still runs `e2fsck` and `resize2fs`, so a grow that stopped halfway completes. Amended in 4c: an `e2fsck` failure is returned as `internal/run` reports it, naming the command once, as in `e2fsck -f -p /var/lib/hvm/vms/<id>/data.ext4: exit status 4: <output>`; `Grow` no longer adds a prefix of its own. The host's `e2fsprogs`, already required for `mkfs.ext4`, provides both tools; `docs/INSTALL.md` names them.

## Wire protocol (`agent/wire`), `Protocol = 3`

Same framing. Two new frames:

| Frame | Direction | Payload |
| --- | --- | --- |
| `Setup` (13) | host → agent | JSON `{"mounts": [{"label": "hvm-data", "path": "/home"}]}` |
| `Done` (14) | agent → host | none |

`Setup` is a session kind like `Exec` and `Connect`: `Dial`, `Hello`, `Setup`, then `Done` or `Error`, then close. `Hello` announces protocol 3. The exec and connect streams are unchanged, so `hvm-exec/2` and `hvm-connect/1` stay. Amended in 5a: protocol 5 adds Freeze and Thaw; see 2026-10-15-phase5a-snapshots-design.md.

## The agent (`agent`, `cmd/hvm-agent`)

On `Setup` the agent, for each mount in order: finds the block device whose ext4 label matches by reading `/dev/disk/by-label/<label>`, falling back to scanning `/sys/block/*` and reading each device's superblock label, since udev's symlink may lag the agent's start; creates the path with `MkdirAll` if missing; mounts the device there as ext4 with default options; then answers `Done`. A failure answers `Error` with the step and the system error, `mount /home: no such device` or `label hvm-data: no such disk`, and ends the session.

`Setup` is idempotent: a path already mounted from that same device answers `Done` at once, so an agent or hvmd restart does no harm. The user lookup, sessions, EMFILE handling and shutdown ordering are unchanged.

## hvmd (`manager`, `daemon`, `guest`, `api`)

**Start.** A stage between the two that exist: boot, probe until `Hello` answers, then when the workspace has a data disk `guest.Setup(ctx, path, uid, []wire.Mount{...})` once, then the sshd probe, all within the same 30 s budget. A `Setup` error ends the start at once with `agent: setup failed: <message>`; the VM is killed and the workspace recorded `stopped` with that as its last error, as every other failed stage does. The stage's name in the deadline message is `data disk`, so a hang reads `data disk did not answer within 30s`. Amended in 4b-2: `Setup` is sent at every start, with an empty mount list when there is no data disk, and the stage is named `setup`, as in `setup did not answer within 30s`. `hvm start` has not returned while `Setup` runs, so nobody can log in before the mount; the owner's authorized key lives under `/etc/ssh/authorized_keys.d`, so login never depends on the data disk. Amended in 4c: Start, Rebuild and Resize release or refuse a stuck workspace, one recorded `stopped` with last error `still active after kill`, right after the state check and before any other check, Start's host key check included. While its unit is active they fail with `start: hvm-vm-<id>.service: unit still active after kill`, with `rebuild: ` or `resize: ` in place of `start: `, and touch nothing; once the unit is gone they release its jail and tap, clear the last error and go on. Start and Resize of a workspace whose row has a data disk but whose `data.ext4` is missing fail with `wrong workspace state: data disk is missing; run hvm rebuild` (409) instead of a `place data disk in jail:` or raw `stat` error.

**Old agents.** An agent announcing protocol 2 is refused as protocol 1 is today: `agent: protocol 2 not supported; run hvm rebuild`. A protocol 2 workspace that was running when hvmd was upgraded keeps running and keeps taking exec and ssh, since those streams did not change, until it is stopped. Amended in 4b-1: it keeps running, but taking exec and ssh did not ship; hvmd's session handshake refuses any protocol other than 3, so such a workspace answers every exec and ssh with `guest unreachable: protocol 2 not supported; run hvm rebuild` until it is stopped, rebuilt and started, as the 4a precedent did for protocol 1.

**Rebuild.** `Manager.Rebuild(ctx, uid, name, cs, buildCtx, log)`, under the workspace's try-lock, requires `stopped` and returns `ErrState` otherwise:

1. Validate the spec as create does, then diff it against the row. A shrink of either disk is `ErrInvalid`: `data disk is 20 GiB; 10 GiB would shrink it`, or `root disk is 10 GiB; 8 GiB would shrink it`. A YAML without `data` for a workspace that has one is `ErrInvalid`: `hvm.yaml has no data disk but the workspace has one; remove the workspace instead`. Amended in 7b: the message is `hvm.yaml has no data disk but the workspace has one; run hvm rebuild --drop-data to lose /home, or hvm apply --dry-run to see the plan`, with the row's mount in place of `/home`, for rebuild and resize alike, and a rebuild given `--drop-data` drops the disk instead of refusing. Then the quota check with this workspace's current sizes excluded.
2. Run the existing `build` into `build/` with the new root size: `build/rootfs.ext4` and, when the workspace gains a data disk, `build/data.ext4` seeded from the rebuilt tree as create does. Create itself builds the same way and moves the disks into place at the end, so there is one build path. It bakes the current agent and reports the default user as create does; the host key is generated only if `<dir>/ssh_host_ed25519_key` is missing, so a workspace from before 4a-2 gains one and every other keeps its `known_hosts` line. A failure removes `build/`; the row, both disks and the old `:user` image are untouched. (The failed build may have retagged `:user`; the row's image tag is unchanged either way, and the next successful build replaces it.) Amended in 4c: when the workspace has a data disk, the build checks the new image's mount path as create does, failing with `data mount /home is not a directory in the image` (400) before any disk is made, and empties that directory in the new root disk whether or not it seeds, so a rebuilt root disk is the same as a created one. Before the build, a workspace that keeps its data disk has `data.ext4` stat'd and a `size_gib` below the file's size refused with `data.ext4 is 20 GiB on disk; refusing to shrink it to 15 GiB; set size_gib to at least 20` (400), so a row lagging the file can no longer commit a new root disk and then fail. After the build the quota is checked again, under the lock that serialises quota checks, held through `UpdateSpec`, so a reservation made during the build is not overrun.
3. Commit, in this order: rename `build/rootfs.ext4` over `rootfs.ext4` and `build/data.ext4` into place when there is one; `Grow` the data disk if `size_gib` grew; `UpdateSpec`. A failure in the commit leaves what was done and reports it; the next rebuild or resize completes it, since every step is idempotent for the state it finds. Amended in the 4c follow-up: the order is now rename, `UpdateSpec`, `ReplaceSecrets`, then `Grow` the data disk outside the quota lock when its filesystem is smaller than `size_gib`; a failed grow writes the old data size back.
4. `firecracker.log` and `console.log` stay; they belong to the workspace, not the disk.

Changing `mount` on rebuild is allowed and only changes what `Setup` sends at the next start; the disk's contents stay as they are.

**Resize.** `Manager.Resize(ctx, uid, name, cs)`, same lock, same state rule, same validation and diff, same errors. A spec that changes nothing returns the workspace. Otherwise it `Grow`s each disk that grew, the root disk included since its filesystem is an ordinary ext4, and writes `UpdateSpec`. It never builds and never touches the default user or the keys. Amended in 4b-1: `Resize` refuses a YAML that adds a data disk with `ErrInvalid`, `hvm.yaml adds a data disk; run hvm rebuild`, since seeding needs a build. Amended in 4b-1: `Resize` also applies a changed `mount`, as `Rebuild` does, since the mount only changes what `Setup` sends at the next start. Amended in 4c: Resize's quota check moves under the lock that serialises quota checks, before its first `Grow`, and the lock is held through both grows and `UpdateSpec`, so every create's quota check waits for the `e2fsck -f` and `resize2fs` of each disk grown, which can take minutes for a large disk. Amended in the 4c follow-up: Rebuild and Resize write the new sizes under that lock and grow outside it; a failed grow writes back what is on disk, and a disk grows when its filesystem, read from the superblock, is smaller than the request.

Neither command starts the workspace afterwards. No new state: during a rebuild `hvm ls` shows `stopped` and other actions get `busy`, as during a create today.

**Routes.** `POST /v1/workspaces/{name}/rebuild` takes create's multipart body and streams the same `CreateEvent`s; `POST /v1/workspaces/{name}/resize` takes a JSON `CreateSpec` whose `dockerfile` is ignored and returns the workspace. Status codes: 404 unknown name, 409 `busy` or `wrong workspace state: workspace is running`, 400 for `ErrInvalid`, 403 for `ErrQuota`, 500 otherwise. `api.PathWorkspaces` documents the two new actions.

## CLI (`cmd/hvm`, `client`)

```sh
hvm create  -f hvm.yaml   # unchanged, plus the data disk when the YAML has one
hvm rebuild -f hvm.yaml   # stopped workspace: fresh build, new root disk, data disk kept; applies every YAML change
hvm resize  -f hvm.yaml   # stopped workspace: applies vcpus, memory, dns and both disk sizes without a build; grow only
```

`rebuild` packs the context and streams the build log exactly as `create` does, then prints the workspace line; `resize` prints the line. Both take `-f` with the same default as create, and `--owner` as root. A 4xx prints `hvm: <message>` and exits 1. The YAML's `name` picks the workspace, so a rebuild from a YAML naming a workspace that does not exist is `hvm: workspace demo2 not found` and creates nothing. `hvm ls` shows DISK as `10+20 GiB` for a workspace with a data disk; `hvm inspect` shows `data_mount` and `data_gib`. Amended in 4b-1: the DISK column reads `10+20 GiB` rather than `10G+20G`, matching the `10 GiB` it shows without a data disk.

## Error handling

| Situation | Behaviour |
| --- | --- |
| `data.mount` under a system path, relative, or `/` | `hvm create` or `rebuild` fails before upload with the spec message |
| Mount path is a file or symlink in the image | create or rebuild fails `data mount /home is not a directory in the image`; nothing recorded by create, nothing changed by rebuild |
| Seed larger than `size_gib` | `MakeExt4`'s existing message, same handling |
| Rebuild or resize of a running workspace | 409 `wrong workspace state: workspace is running` |
| Shrink or dropped data disk | 400 with the messages above |
| Build fails during rebuild | row and disks untouched, build log shows why, exit 1 |
| `e2fsck` status above 2 | 500 `e2fsck data.ext4: exit status N: <output>`, row unchanged, file already grown; Amended in 4c: the message is `e2fsck -f -p <path>: exit status N: <output>` |
| Agent cannot mount at start | `agent: setup failed: <message>`, workspace `stopped` with that last error |
| Agent speaks protocol 2 | `agent: protocol 2 not supported; run hvm rebuild` |
| Data disk missing on the host at start | `PrepareJail` fails `place data disk in jail: <error>`, workspace stays `stopped`; Amended in 4c: Start and Resize check first and fail with `wrong workspace state: data disk is missing; run hvm rebuild` (409) |
| Start or `hvm ssh` of a workspace without a host key | Amended in 4b-1: `wrong workspace state: workspace has no host key; run hvm rebuild` (409) and `hvm: workspace NAME has no host key; run hvm rebuild`, where 4a said re-create it; `hvm rebuild` generates the key; Amended in 4c: `hvm forward` and `hvm ssh-config` give the same CLI message as `hvm ssh`, `ssh-config` skipping the workspace and exiting 1 after the others |

## Testing

Unit tests through the existing fakes, no root or VM:

- `spec`: `data` defaults, the 0 refusal, `data: {}`, a table of accepted and refused mount paths.
- `storage`: `SeedDir` with the directory present, absent, a file, a symlink out of the tree; `LookupUser` on a tree's passwd and group; the emptied mount point; `Grow` through `run.Fake` asserting the three commands and their order, and the `e2fsck` status rule; `MakeExt4` with a label and owner, checked with `e2fsck -fn` where present as today.
- `store`: migration 3 on a version 2 database keeps every row and reads back an empty mount and 0; `UpdateSpec`.
- `manager`: create with a data disk makes both files and attaches two drives through `fcapitest`; rebuild on a running workspace is `ErrState`; a failed rebuild leaves both disks, the row and the image tag intact; a successful one replaces the root disk, keeps the data disk's inode, and applies the YAML diff; the shrink and dropped-disk `ErrInvalid`s; quota excludes the workspace's own sizes; resize no-op and grow; start sends `Setup` through `guesttest` and fails with the agent's message; protocol 2 refused with the rebuild hint; a start without a data disk sends no `Setup`.
- `agent`, `wire`: `Setup` round trip against a fake mounter, idempotent second `Setup`, the error texts, protocol 3 in `Hello`.
- `daemon`, `client`, `cmd/hvm`: the two routes' status mapping; `rebuild` and `resize` parse `-f`, stream output, and exit 1 with `hvm: <message>` on each 4xx; the DISK column.

README smoke checks, added in the same change as the code: one rebuild check (write a file in `/home`, add a package to the Dockerfile, `hvm stop`, `hvm rebuild`, `hvm start`, the file is there and the package is installed) and one resize check (`size_gib` up, `hvm resize`, `df /home` shows the new size). The usage block gains the two commands, the YAML paragraph the `data` key, the host layout `data.ext4`. Known limitations: "a workspace keeps the agent it was built with until `hvm rebuild`"; the pre-4a-2 paragraph becomes "run `hvm rebuild`"; a line that disks only grow. `docs/INSTALL.md` names `e2fsck` and `resize2fs` beside `mke2fs`. `docs/ROADMAP.md` marks 4b-1 done and names 4b-2 as the next phase.

## Security notes

- The mount path is validated on the host and the agent still refuses to mount over its own binary or systemd's tree, since those live under `/usr` and `/etc`, which the spec rule excludes. The agent runs as root inside the owner's VM, so a hostile path is the owner harming themselves.
- `SeedDir` and `LookupUser` resolve every path through `os.Root`, as `Finalize` does: an image whose `/home` is a symlink to `/` can neither read nor write outside the extracted tree.
- The data disk is hard-linked into the jail and chowned to the VM's uid, exactly like the root disk, so the jailed Firecracker reaches nothing new.
- Growing runs host tools on a file hvmd owns; the sizes come from a validated spec and are bounded by the quota.

## Execution

One plan, `docs/superpowers/plans/2026-10-14-phase4b1-durable-disks.md`, in this order: spec and store; storage seeding and growing; protocol 3 and the agent's `Setup`; start with the second drive and the setup stage; rebuild; resize; routes, client and CLI; README, INSTALL and roadmap.
