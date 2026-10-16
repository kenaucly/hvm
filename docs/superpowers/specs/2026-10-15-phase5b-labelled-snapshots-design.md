# HVM phase 5b: labelled snapshots

2026-10-15. The second snapshot item of phase 5 of `docs/ROADMAP.md`: snapshots a user names, keeps on the host, clones new workspaces from and rolls a workspace back to. Builds on `2026-10-15-phase5a-snapshots-design.md` (`Freeze` and `Thaw`, pausing through `fcapi`, the snapshot quota, `Reconcile`'s handling of transient states), `2026-10-14-phase4b2-runtime-design.md` (`Setup` at every start carrying mounts and secrets, secrets in the store), `2026-10-14-phase4b1-durable-disks-design.md` (the data disk, `hvm rebuild`) and `2026-10-12-phase2a-hvmd-core-design.md` (`Finalize` baking the guest identity into the root disk). It amends the architecture spec's reading of snapshots as suspend and resume only.

## Goal

A user keeps points in time of a workspace on the host under labels of their choosing, makes new workspaces from them and rolls a workspace back to one. Done when, on a KVM host with Docker: `hvm snapshot take demo clean` returns on a running `demo` with a `sleep` started before it still running afterwards; `hvm clone clean demo2` then `hvm start demo2` boots a workspace that answers `hvm ssh demo2` under its own name and address with the files `demo` had; `hvm restore demo clean` on a stopped `demo` brings back a file deleted after the snapshot; `hvm rm demo` leaves `clean` in `hvm snapshot ls`; and a workspace built under 5a starts again after one `hvm rebuild`.

## Decisions carried in

Decided during design on 2026-10-15:

- **Disks only.** A labelled snapshot holds copies of the root disk and the data disk, not the guest's memory. Restore and clone cold-boot from the copies, so the guest comes back in seconds with its processes gone, nothing depends on the Firecracker version or the host kernel, and a clone takes its own address through the normal boot path. Memory on top was considered and left for later: the lasting value is the disk state, and a warm restore of the source could be added on the same files.
- **A snapshot records the spec and the secrets.** Taking one stores the workspace's vCPUs, memory, DNS, disk sizes, data mount, default user and the secrets as they are at that moment, beside the disks. A clone needs nothing but a name and comes up as the source was, secrets included, after the source is gone. The alternatives, no secrets with `hvm secrets` afterwards, or an `hvm.yaml` at clone, were rejected as more typing for a state that should just come back.
- **Restore requires a stopped workspace**, as rebuild and resize do. Stopping first and starting afterwards is the user's, so a rollback never kills sessions behind their back. Restoring a running workspace in one command was considered and rejected.
- **The agent applies the identity at every start.** `Setup` carries the hostname, address, gateway and DNS, and the agent writes them into `/etc` and applies them. That is how a cloned disk takes its workspace's name and address. Rewriting the files in the image with `debugfs` before the first boot, and loop-mounting the image on the host, were rejected: the first in favour of one mechanism at start, the second for exposing the host kernel to a guest-written filesystem. The protocol goes to 6.
- **Snapshots count under `--max-snapshot-gib`** at their nominal size, root plus data GiB, beside the memory of suspended workspaces, so one flag bounds everything a user keeps on the host outside their workspaces. A separate flag was rejected as a second near-identical name.

Out of scope: memory in a labelled snapshot and a warm restore, restoring a running workspace, a new host key or machine-id for a clone, snapshots on another host, exporting a snapshot, automatic snapshots, egress policies and the other phase 5 items.

## What the user sees

A snapshot is owned like a workspace and named by a label that follows the workspace name rules, `spec.namePattern`, and is unique per owner. It lives under `/var/lib/hvm/snapshots/<id>/` as copies of the root disk, the data disk when the source had one, and the source's ssh host key pair, with a database row holding the spec, the default user and the secrets as they were. A snapshot outlives its source: `hvm rm` of the workspace leaves it, and `hvm snapshot ls` keeps printing the source's name.

- **`hvm snapshot take NAME LABEL`** works on a `running`, `stopped` or `suspended` workspace and returns once the copies are on disk. Running: the agent syncs and freezes the data mount as for a suspend, the VM is paused, the disks are copied, the VM is resumed and the mount thawed. Sessions open at the time stall for the copy and carry on. Stopped or suspended: copied with nothing to pause. The root copy is crash-consistent as of the pause and the data copy clean, which is what a `hvm stop` on a suspended workspace leaves today. Any other state fails with `wrong workspace state: workspace is <state>`, an action in flight with `busy: NAME`, a label in use with `snapshot LABEL already exists`, and a snapshot past the quota with `quota exceeded: snapshot_gib: <n> in use, <m> requested, limit <l>` before anything is copied.
- **`hvm snapshot ls`** prints LABEL, SOURCE, SIZE, CREATED and STATE, the size in GiB as root plus data, the state `creating` or `ready`. **`hvm snapshot rm LABEL`** deletes one; a `creating` one is refused with `busy: LABEL`.
- **`hvm clone LABEL NAME`** makes a new `stopped` workspace: a fresh index, address and name, the snapshot's spec and secrets, its own copies of the disks and the snapshot's host key. `hvm start NAME` boots it. It has no image until a later `hvm rebuild -f hvm.yaml`, which turns it into a Dockerfile-backed workspace like any other and keeps its data disk. The workspace quotas apply as at `hvm create`.
- **`hvm restore NAME LABEL`** requires a `stopped` workspace, else `wrong workspace state: workspace is <state>; run hvm stop first`. It replaces both disks with copies of the snapshot's and takes over the snapshot's disk sizes, data mount and default user; vCPUs, memory, DNS and secrets stay the workspace's own, and the ssh host key pair is replaced with the snapshot's like the disks. Any of the owner's snapshots may be restored into any of their stopped workspaces.
- **`hvm rm NAME`** removes a workspace and leaves its snapshots. **`hvm rebuild`**, **`resize`**, **`start`**, **`stop`**, **`suspend`** and the rest are unchanged, except that every start now sends the identity (below).

Every command works through a remote context as one request.

**Identity at every start.** `Setup` carries the workspace's hostname, address with prefix, gateway and DNS, the same values `storage.Finalize` bakes into the root disk at build, and the agent writes them into `/etc` and applies them. A hand edit of `/etc/hostname`, `/etc/hosts`, `/etc/resolv.conf` or the networkd file inside a guest is undone at the next start, documented as such. The protocol is 6, so a workspace built before this phase needs one `hvm rebuild`, as at 5a. Amended in 6a: the networkd file is no longer among them; the kernel configures `eth0` from `ip=`. Amended in 6b: the address and gateway left the wire with protocol 7.

**Limitations, documented.** A clone shares its source's ssh host key and machine-id, and so does a workspace restored from another workspace's snapshot. A snapshot carries the agent it was taken with: one from before a later protocol bump starts with `agent: protocol <n> not supported; run hvm rebuild` after a restore or a clone, and the rebuild keeps the data disk. The pause of a running workspace lasts as long as copying the used extents takes, except on xfs and btrfs where the copy is a reflink and the pause is well under a second. Between a clone's first boot and its `Setup`, under a second, the guest holds the source's address on its own tap: the owner's VM briefly impersonating the owner's other VM, and nothing else. Amended in 6a: a workspace built since boots with its own address on the kernel command line, so the window remains only for a clone of one built before 6a.

## API (`api`), CLI (`cmd/hvm`, `client`), hvmd flag (`cmd/hvmd`)

| Route | Body | Returns |
| --- | --- | --- |
| `POST /v1/snapshots` | `{"workspace": NAME, "label": LABEL}` | `api.Snapshot` |
| `GET /v1/snapshots` | | `[]api.Snapshot` |
| `DELETE /v1/snapshots/{label}` | | 204 |
| `POST /v1/snapshots/{label}/clone` | `{"name": NAME}` | `api.Workspace` |
| `POST /v1/workspaces/{name}/restore` | `{"label": LABEL}` | `api.Workspace` |

```go
// Snapshot is one labelled snapshot as the API returns it.
type Snapshot struct {
	Label       string    `json:"label"`
	Source      string    `json:"source"` // the workspace's name when it was taken
	State       string    `json:"state"`  // "creating" or "ready"
	SizeGiB     int       `json:"size_gib"`
	CreatedAt   time.Time `json:"created_at"`
	VCPUs       int       `json:"vcpus"`
	MemoryMiB   int       `json:"memory_mib"`
	DiskGiB     int       `json:"disk_gib"`
	DNS         []string  `json:"dns"`
	DataMount   string    `json:"data_mount,omitempty"`
	DataGiB     int       `json:"data_gib,omitempty"`
	DefaultUser string    `json:"default_user,omitempty"`
}
```

Root may pass `?owner=` on every route as elsewhere; `GET /v1/snapshots?all=1` lists everyone's for root, as `hvm ls` does. The daemon maps errors as the existing routes do: 409 for `ErrState`, `ErrBusy`, `store.ErrExists` and `store.ErrSnapshotExists`, 403 for `ErrQuota`, 404 for `store.ErrNotFound` and `store.ErrSnapshotNotFound`. `client` gains `TakeSnapshot`, `ListSnapshots`, `RemoveSnapshot`, `Clone` and `Restore`. `cmd/hvm` gains, in the usage list after `suspend`:

```
  snapshot take NAME LABEL  copy a workspace's disks to a labelled snapshot on the host; a running one pauses for the copy
  snapshot ls             list snapshots as LABEL SOURCE SIZE CREATED STATE
  snapshot rm LABEL       delete a snapshot
  clone LABEL NAME        make a stopped workspace from a snapshot, with its spec and secrets
  restore NAME LABEL      replace a stopped workspace's disks with a snapshot's
```

`--max-snapshot-gib`'s help text becomes "GiB of snapshots one user may hold, labelled ones at their disk sizes and suspended workspaces at their memory (unset: the value of --max-disk-gib; 0: unlimited)". Its default and validation are unchanged.

## Store (`store`), migration 6

```sql
CREATE TABLE snapshots (
    id TEXT PRIMARY KEY, owner_uid INTEGER NOT NULL, label TEXT NOT NULL,
    source TEXT NOT NULL, state TEXT NOT NULL,
    vcpus INTEGER NOT NULL, memory_mib INTEGER NOT NULL, disk_gib INTEGER NOT NULL,
    dns TEXT NOT NULL, data_mount TEXT NOT NULL, data_gib INTEGER NOT NULL,
    default_user TEXT NOT NULL, created_at TEXT NOT NULL,
    UNIQUE (owner_uid, label));
CREATE TABLE snapshot_secrets (
    snapshot_id TEXT NOT NULL REFERENCES snapshots(id) ON DELETE CASCADE,
    name TEXT NOT NULL, export INTEGER NOT NULL, value BLOB NOT NULL,
    PRIMARY KEY (snapshot_id, name));
```

`source` is the workspace's name at the time, text only, so the workspace can go. `state` is `creating` while the copy runs and `ready` after; the `creating` row is the label's reservation and the quota's. `dns` is a JSON array as on `workspaces`. `store.Snapshot` mirrors the row with `ID`, `OwnerUID`, `Label`, `Source`, `State`, the spec fields, `DefaultUser` and `CreatedAt`. The methods:

```go
// CreateSnapshot inserts s in state "creating" with a fresh id and its
// secrets, or returns ErrSnapshotExists when the owner has the label.
func (s *Store) CreateSnapshot(ctx context.Context, sn Snapshot, secrets []Secret) (Snapshot, error)
// SetSnapshotState moves a snapshot between "creating" and "ready".
func (s *Store) SetSnapshotState(ctx context.Context, id, state string) error
// GetSnapshot returns ownerUID's snapshot labelled label, or ErrSnapshotNotFound.
func (s *Store) GetSnapshot(ctx context.Context, ownerUID int, label string) (Snapshot, error)
// ListSnapshots returns ownerUID's snapshots by label, or everyone's with all.
func (s *Store) ListSnapshots(ctx context.Context, ownerUID int, all bool) ([]Snapshot, error)
// SnapshotSecrets returns a snapshot's secrets by name.
func (s *Store) SnapshotSecrets(ctx context.Context, id string) ([]Secret, error)
// DeleteSnapshot removes the row and, by cascade, its secrets.
func (s *Store) DeleteSnapshot(ctx context.Context, id string) error
```

`ErrSnapshotNotFound` reads `snapshot not found` and `ErrSnapshotExists` reads `snapshot already exists`; the manager wraps both with the label, `snapshot clean not found`. `SnapshotStateCreating` and `SnapshotStateReady` are the constants. The `workspaces` table gains no column; `StateSnapshotting` joins the workspace states, transient, beside `StateSuspending`. The workspace side of clone and restore uses `Create`, `UpdateSpec` and `SetDefaultUser` as they are.

## Files (`internal/fscopy`, `manager`)

`snapshots/<id>/` under the data directory, 0700 root with 0600 files, holds `rootfs.ext4`, `data.ext4` when `data_mount` is set, and `ssh_host_ed25519_key` with its `.pub`. `manager` gets `snapshotDir(id)` beside `dir(id)`.

A new package `internal/fscopy` takes `copySparse` out of `vmm/sparse.go` as `CopySparse(dst, src *os.File) error`, with its `seekData` seam and tests, and adds:

```go
// Clone copies src to dst, which must not exist, as a reflink when the
// filesystem supports it (FICLONE) and otherwise as a sparse copy, so that
// holes stay holes. dst is written under a ".tmp" suffix, fsynced and
// renamed into place, and its directory fsynced, so a crash never leaves a
// partial file under the final name. dst gets 0600.
func Clone(dst, src string) error
```

`FICLONE` failing with `EOPNOTSUPP`, `EXDEV`, `EINVAL` or `ENOTTY` takes the sparse path; any other error is returned. `vmm` keeps its `copyFile` and `copyRegular` callers on `fscopy.CopySparse`. The root and data disks are read from `vms/<id>/`; in the jail they are hard links of the same inodes, so a paused VM's copy is of what Firecracker last wrote.

## Wire protocol (`agent/wire`), `Protocol = 6`

`Setup` gains one field; no frame type is added and no limit changes.

```go
type Setup struct {
	Mounts   []Mount  `json:"mounts"`
	Secrets  []Secret `json:"secrets"`
	User     string   `json:"user"`
	Identity Identity `json:"identity"`
}

// Identity is what Finalize bakes into /etc at build time, re-asserted at
// every start so that a cloned disk takes its workspace's name and address.
type Identity struct {
	Hostname string   `json:"hostname"`
	Address  string   `json:"address"` // guest address with prefix, 172.16.0.2/30
	Gateway  string   `json:"gateway"`
	DNS      []string `json:"dns"`
}
```

The compatibility story is 5a's: hvmd refuses an agent announcing another protocol at `hvm start` with `agent: protocol 5 not supported; run hvm rebuild`, and at `exec` and `ssh` with `guest unreachable: protocol 5 not supported; run hvm rebuild`, and `hvm rebuild` bakes the new agent.

## The agent (`agent`, `cmd/hvm-agent`)

`Serve` gains an `Identifier` beside the `Mounter`, the `SecretWriter` and the `Freezer`:

```go
// Identifier applies a workspace's identity to the guest.
type Identifier interface {
	// Apply writes the identity files under /etc that differ from what
	// id renders, sets the kernel hostname when it changed, and reloads
	// networkd when the network file changed. Errors read
	// "identity: write /etc/hostname: <error>" or
	// "identity: networkctl reload: <error>".
	Apply(id wire.Identity) error
	// Hostname returns the hostname last applied, or the one the guest
	// booted with.
	Hostname() string
}
```

The files are the five `storage.Finalize` writes, rendered by one function the two share, `storage.IdentityFiles(GuestIdentity) []IdentityFile`, so the build and the agent cannot drift: `/etc/hostname`, `/etc/hosts`, `/etc/resolv.conf`, `/etc/systemd/network/10-eth0.network` and `/etc/machine-id`, the last of which the agent skips, since systemd owns it after the first boot. Each file is compared and written only when its content differs, so an unchanged workspace's disk is not dirtied at every start and a file the image symlinks elsewhere is replaced as `Finalize` replaces it. When the hostname changed the agent calls `sethostname(2)`; when the network file changed it runs `networkctl reload`, which has networkd reconfigure `eth0` with the new address and gateway and drop the old ones. The agent starts before `dbus.socket`, so the `Setup` of a clone's first boot can arrive before the system bus is up; the reload first waits up to 10 s for `/run/dbus/system_bus_socket`, longer than hvmd's 5 s wait for the answer, so a bus that is late makes hvmd send `Setup` again, the new session waits on the mutex for the first, and the start goes on under its 30 s budget instead of failing; a reload whose bus never comes fails as `identity: networkctl reload: system bus not up after 10s`. Nothing in `hvm start` waits for the address to appear, since its sshd probe reaches sshd over vsock on loopback, so a clone's address may answer on its tap a moment after `hvm start` returns. `Apply` runs under the mutex that serialises `Setup`, `Freeze` and `Thaw`, before the mounts and the secrets, so an error here ends the `Setup` as `agent: setup failed: identity: ...` with nothing mounted. `ExecRunner` takes `HVM_WORKSPACE` from the `Identifier`'s `Hostname` instead of the value read at startup, so an exec after a rename sees the new name. `cmd/hvm-agent` supplies the real `Identifier` over `os.Root` on `/`, `unix.Sethostname` and `exec.Command("networkctl", "reload")`; the other-OS build has the stub the `Mounter` has. `networkctl` is in the `systemd` package the provisioning layer installs and `systemd-networkd` is enabled there, so every image this phase can boot has both. Amended in 6a: the agent no longer reloads networkd and the bus wait is gone; the identity is the four other files.

## hvmd: `Manager.TakeSnapshot` (`manager`, `guest`, `vmm/fcapi`)

`TakeSnapshot(ctx, ownerUID, name, label) (api.Snapshot, error)`, under the workspace lock:

1. The label must match `spec.namePattern`, else `label: must match <pattern>, got "<label>"` wrapping `manager.ErrInvalid`, which the daemon maps to 400. The row must be `running`, `stopped` or `suspended`, else `ErrState`; `releaseStuck` as `Restore` runs it, so a stopped row whose unit is still active fails with `snapshot: ` and `ErrStuck`. Under `createMu`: `checkSnapshotQuota`, extended (below), then `CreateSnapshot` in state `creating` with the row's spec, default user and `Secrets`, which claims the label or fails with `snapshot LABEL already exists`; the row is the reservation for the quota and the label.
2. Running only: state `snapshotting`, `context.WithoutCancel` from here. `guest.Freeze` as `Suspend` sends it, under its 60 s, then `fcapi.PatchVMState("Paused")` under `configureTimeout`. A freeze failure ends the take: one best-effort `Thaw`, the row back to `running`, the snapshot row deleted, and `freeze: <message>` returned. A pause failure the same way, as `pause: <error>`.
3. `fscopy.Clone` of `rootfs.ext4`, of `data.ext4` when the row has a data mount, and of the host key pair, into `snapshots/<id>/`, made 0700 first.
4. Running only: `PatchVMState("Resumed")`, then `Thaw`, then state `running` with an empty last error. If the resume in place or the thaw fails, the VM is killed, cleaned up and recorded `stopped` with the errors on one line joined by `; `, as 5a ends a failed resume in place; the copies are complete by then and the snapshot is kept, so the user lost a running VM but not the snapshot they asked for.
5. `SetSnapshotState(id, "ready")`; the result is the snapshot.

A failure at step 3 removes `snapshots/<id>/` and the row, then on a running workspace resumes and thaws as step 4 does, and returns `copy: <error>`; the realistic cause is a full data directory. A failure writing `ready` at step 5 leaves a `creating` row with complete files, which `Reconcile` drops at the next restart and `hvm snapshot ls` shows `creating` until then; the error is returned as `keep snapshot: <error>`.

`Watch` skips `snapshotting` rows as it skips `suspending` ones, so a paused VM is not reaped behind the take's back; the unit stays active throughout. Sessions open across the pause stall and resume; the sessions hvmd opens for `Freeze` and `Thaw` do not count against the owner's cap, as before.

## hvmd: `Manager.Clone`

`Clone(ctx, ownerUID, label, name) (api.Workspace, error)`: the snapshot must exist and be `ready`, else `snapshot LABEL not found`. Under the new name's workspace lock, a row is built as `Create` builds one, from the snapshot's spec instead of an `hvm.yaml`: `ImageTag` `hvm/<uid>/<name>`, `KernelPath` and `FirecrackerVersion` from the current config, the snapshot's secrets as the row's. `insert` runs `checkQuota` and `Create` under `createMu` as today, so the clone is refused by the workspace, vCPU, memory and disk quotas with the usual messages and by a taken name with `workspace NAME already exists`. Then `vms/<id>/` is made and the disks and the host key pair are cloned into it, `SetDefaultUser` writes the snapshot's, and the row, `stopped` from `Create`, is returned. A failure after the row exists removes the directory and the row, as a failed create does; there is no image to remove. `Remove` of a clone that was never rebuilt runs `docker rmi` on an image that does not exist, which it logs at warn and tolerates already.

## hvmd: `Manager.Restore`

`Restore(ctx, ownerUID, name, label) (api.Workspace, error)`, under the workspace lock:

1. The row must be `stopped`, else `wrong workspace state: workspace is <state>; run hvm stop first`; `releaseStuck` as `Rebuild` runs it; the snapshot must be `ready`, else `snapshot LABEL not found`.
2. Under `createMu`: `checkQuota` with the snapshot's `DiskGiB` and `DataGiB` on the row, excluding the row itself, then `UpdateSpec` reserving them with the row's own vCPUs, memory and DNS and the snapshot's default user, as `Rebuild` reserves through `reserve`. A failed restore writes back what is on disk through `restore` as `Rebuild` does.
3. `fscopy.Clone` of the snapshot's `rootfs.ext4` to `vms/<id>/rootfs.ext4.new`, when the snapshot has a data disk of `data.ext4` to `data.ext4.new`, and of the host key pair to `ssh_host_ed25519_key.new` and `ssh_host_ed25519_key.pub.new`; then the renames over the old files, the key pair and data first, root last; then a `data.ext4` the workspace had and the snapshot lacks is removed. The key pair is replaced with the snapshot's like the disks, so `hvm ssh` sees the key the restored root disk carries; after a restore from another workspace's snapshot two of the owner's guests share a key, as after a clone.
4. The row is returned, `stopped`.

A crash between the renames leaves a stopped workspace whose files come from different points in time; the disks are valid filesystems and a repeated `hvm restore` completes it. A `.new` file left behind is removed at the start of the next restore and by `Reconcile`.

## hvmd: `RemoveSnapshot`, `ListSnapshots`, `Remove`, `Start`

- `RemoveSnapshot(ctx, ownerUID, label)`: a `creating` row is refused with `busy: LABEL` wrapping `ErrBusy`; otherwise the row is deleted, then `snapshots/<id>/` removed. A removal that fails after the row is gone leaves a directory `Reconcile` sweeps. It takes no workspace lock: a clone or restore of the label in flight fails cleanly with `copy: <error>` and leaves nothing.
- `ListSnapshots(ctx, ownerUID, all)` returns the owner's by label.
- `Remove` of a workspace does not touch its snapshots.
- `Start` builds `wire.Identity` from the row's name, `network.PlanFor(idx)` and the row's DNS and puts it into the `Setup` of a boot and of a resume alike; the agent of a plain workspace finds nothing to change.

## Reconcile

Two rules join 5a's:

- A `snapshotting` row: with an active unit, Firecracker is asked for its state under `Reconcile`'s own timeout; `Paused` gets `PatchVMState("Resumed")` and a best-effort `Thaw`, and the row ends `running` with an empty last error; `Running` ends `running` too, the pause never having happened; any other answer, or none, is handled as a dead running row is today, killed if needed, cleaned up and `stopped` with `interrupted during snapshot`. Amended in 5b: a row found Running is thawed best effort as well before it is adopted, since hvmd may have died between the freeze and the pause or between the resume and the thaw; the agent's thaw of a mount that is not frozen is a no-op. A dead or missing unit: `stopped` with `interrupted during snapshot` or `unit not found after restart`.
- Every `creating` snapshot row is deleted with its directory, logged at info as `dropping interrupted snapshot`, and every `snapshots/<id>/` without a row is removed, logged the same way; every `*.new` under `vms/<id>/` of a stopped row is removed.

## Quota

`checkSnapshotQuota` counts, over the owner's other snapshots in either state, `disk_gib + data_gib` each, plus, as today, `snapshotGiB(memory_mib)` of their rows whose snapshot columns are set or that are `suspending`; the request is `disk_gib + data_gib` of the workspace being snapshotted at `TakeSnapshot`, or `snapshotGiB(memory_mib)` at `Suspend`. The check and the reservation, the `creating` row or the `suspending` state, run together under `createMu` as before. A clone's disks count under the disk quota as any workspace's; a restore's under it too, through `checkQuota`.

## Error handling

| Case | Result |
| --- | --- |
| `hvm snapshot take` on a workspace mid-action | `busy: NAME` (409) |
| label malformed | `label: must match ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$, got "..."` (400) |
| label in use, or clone name in use | `snapshot LABEL already exists`, `workspace NAME already exists` (409) |
| take past the snapshot quota | `quota exceeded: snapshot_gib: <n> in use, <m> requested, limit <l>` (403), nothing copied |
| take, freeze or pause refused | `freeze: <message>` or `pause: <error>`, workspace `running`, no snapshot |
| take, copy fails | `copy: <error>`, VM resumed and thawed, no snapshot |
| take, resume in place or thaw fails after the copy | `stopped` with both errors as last error, snapshot kept |
| take, `ready` not written | `keep snapshot: <error>`, row `creating` until the next restart drops it |
| clone or restore of a `creating` or unknown snapshot | `snapshot LABEL not found` (404) |
| clone past the workspace quotas | `quota exceeded: <resource>: ...` (403) |
| clone, copy fails | `copy: <error>`, row and directory removed |
| restore on a running or suspended workspace | `wrong workspace state: workspace is <state>; run hvm stop first` (409) |
| restore past the disk quota | `quota exceeded: disk_gib: ...` (403), disks untouched |
| restore, copy fails | `copy: <error>`, old disks in place, spec written back |
| `hvm snapshot rm` of a `creating` snapshot | `busy: LABEL` (409) |
| hvmd restarts during a take | source `running` again if its VM was paused, snapshot dropped |
| hvmd restarts during a restore | workspace `stopped`, rerun `hvm restore` |
| start after restore or clone from an older agent | `agent: protocol 5 not supported; run hvm rebuild`, the rebuild keeps the data disk |
| start of a workspace built before 5b | `agent: protocol 5 not supported; run hvm rebuild` |

## Security notes

- A snapshot's disks are as sensitive as the workspace's and are kept under root's 0700 directory, 0600, never handed to the owner through the API; the secrets go into the same root-only database the workspace's are in.
- A snapshot is only ever read by hvmd and only cloned or restored for its owner, or by root naming the owner; the label namespace is per owner, so one user cannot name or reach another's.
- The identity in `Setup` is hvmd's own values from the row and the network plan, so the agent never takes a name or address from the guest.
- The copies are plain reads of files hvmd owns; nothing guest-written is parsed on the host, and no guest filesystem is mounted on the host kernel.
- Between a clone's first boot and its `Setup` the guest holds the source's address on its own tap; the host's `ip hvm` table keys on the tap, and the window is the owner's own VM wearing the owner's other VM's address for under a second.
- The snapshot quota bounds what one user keeps on the host outside their workspaces, labelled snapshots and suspended memory together, checked under the same lock as the other reservations.

## Testing

- `internal/fscopy`: `Clone` through the reflink and the sparse path on a temp dir, holes kept, the `.tmp` name gone after, `dst` existing refused, the moved `copySparse` tests unchanged.
- `store`: migration 6 on a version 5 database; the snapshot methods; `ErrSnapshotExists` per owner and the same label under two owners; the secrets cascade; `ListSnapshots` with and without `all`.
- `agent/wire`: `Setup` with `Identity` round-trips; `Protocol` is 6.
- `storage`: `IdentityFiles` renders what `Finalize` wrote before, asserted against the existing `Finalize` test fixtures.
- `agent`: `Serve` applies the identity through a fake `Identifier` before mounting; the real one, on a temp root through `os.Root`, writes only the files that differ, skips `machine-id`, runs `networkctl reload` through a seam only when the network file changed and `sethostname` only when the hostname did; `ExecRunner` exports the hostname the `Identifier` reports.
- `manager`: `TakeSnapshot` from `running` with the order freeze, pause, copy, resume, thaw, ready asserted through `guesttest`, `fcapitest` and the files; from `stopped` and `suspended` with no guest or API call; freeze refused; copy failing with the VM resumed and thawed and no row left; thaw failing after the copy, ending `stopped` with the snapshot kept; the label rules and a taken label; the quota, labelled snapshots and suspended memory counted together. `Clone` making a stopped row with the snapshot's spec, secrets, disks and host key, refused by each workspace quota and a taken name, a copy failure leaving nothing. `Start` of a clone sending its own identity in `Setup`. `Restore` replacing the disks, the host key pair and the spec on a stopped row, dropping a data disk the snapshot lacks and gaining one it has, refusing a running and a suspended one, writing the spec back on a failed copy. `Remove` of the source leaving the snapshot. `RemoveSnapshot` of a `creating` row refused. `Reconcile`'s `snapshotting` row paused, running and dead, the `creating` sweep, the orphan directory and the `.new` leftovers.
- `daemon`, `client`, `cmd/hvm`: the five routes with their error mapping, the calls and the commands with their usage; `cmd/hvmd`: the help text.

## Documentation

In the same change as the behaviour: the README's "Use the CLI" gains a "Snapshots" subsection after "Suspend and resume" and the usage list gains the five commands; "What lives on the host" lists `snapshots/<id>/`; "Restarts and reboots" gets the two reconcile rules; the known limitations gain the shared host key and machine-id of a clone and of a restore from another workspace's snapshot, the identity re-asserted at every start, a snapshot being as old as its agent, the pause for the copy on an ext4 host filesystem, and protocol 6 requiring a rebuild of older workspaces; the smoke checks gain, from 36 on: a `sleep` surviving `hvm snapshot take` on a running workspace, `hvm clone` and `hvm ssh` into the clone by its own name with the source's files present, `hvm restore` bringing back a deleted file and refusing a running workspace, a snapshot surviving `hvm rm` of its source, `hvm snapshot rm`, the quota message with `--max-snapshot-gib` below the disk size, and a 5a workspace refused at start until `hvm rebuild`. `docs/INSTALL.md` updates the flag's description. `CLAUDE.md`'s guest-sessions paragraph says protocol 6 and that `Setup` carries the identity, and the create paragraph says `Finalize` and the agent share `IdentityFiles`. `docs/ROADMAP.md` gets a 5b row and section. The 5a spec's quota section, the 4b-2 spec's `Setup` section and the 2a spec's `Finalize` step get an `Amended in 5b:` sentence pointing here, and the architecture spec's snapshot sentence gets one too.

## Execution

One plan. Task order: `internal/fscopy` with the move of `copySparse`; store migration 6 and the snapshot methods; `storage.IdentityFiles` shared with `Finalize`; protocol 6, the agent's `Identifier` and `Start` sending the identity, in one task so no commit has hvmd and the agent disagreeing; the quota extension; `TakeSnapshot`; `Clone`; `Restore`; `RemoveSnapshot`, `ListSnapshots` and `Reconcile`'s rules; the API routes, client calls and the CLI commands; docs and the roadmap. Plain branch `phase5b-labelled-snapshots` off `main`, fast-forward merge back, as 5a.
