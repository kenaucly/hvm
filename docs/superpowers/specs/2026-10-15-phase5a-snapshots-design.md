# HVM phase 5a: snapshots

2026-10-15. The first item of phase 5 of `docs/ROADMAP.md`: suspend and resume through same-host Firecracker snapshots. Builds on `2026-10-14-phase4b2-runtime-design.md` (`Setup` at every start carrying mounts and secrets, protocol 4), `2026-10-14-phase4b1-durable-disks-design.md` (the data disk, `hvm rebuild` as the way a new agent reaches an existing workspace) and `2026-10-15-phase4c-consolidation-design.md` (stuck units, `createMu` as a reservation lock). It follows `2026-10-12-hvm-architecture.md`, which rules snapshots in as same-host suspend and resume only. Firecracker facts were checked against the v1.17.0 snapshot docs and Swagger on 2026-10-15.

## Goal

An idle workspace gives its RAM and CPU back to the host without losing what runs inside it. Done when, on a KVM host with Docker: `hvm suspend demo` returns with the VM gone from the host and a snapshot on disk; `hvm start demo` brings it back in well under the boot time with a `sleep` or a tmux session started before the suspend still running and the guest clock right; `hvm stop demo` on a suspended workspace discards the snapshot and leaves disks a cold boot recovers with nothing committed lost; `hvm rebuild` and `hvm resize` refuse a suspended workspace and say what to do; and a workspace built under 4b-2 starts again after one `hvm rebuild`.

## Decisions carried in

Decided during design on 2026-10-15:

- **Manual suspend only.** `hvm suspend` is the one way in. No automatic suspend of idle workspaces, no boot-once-then-always-resume, and host reboots are not a goal: the snapshot files survive one, and whether they are usable afterwards depends on the kernel coming back the same.
- **`hvm start` resumes.** There is no `hvm resume` verb. `start` already means "make it running and return when the agent and sshd answer"; a resume runs the same readiness probes and the same `Setup`, so scripts that `hvm start` before `hvm ssh` keep working and secrets rotated while suspended are delivered on the way back.
- **`hvm stop` discards.** On a suspended workspace, stop throws the snapshot away and leaves the workspace stopped. It is the only way to discard, and the step before `hvm rebuild`, `hvm resize` or a Firecracker upgrade.
- **The guest freezes its filesystems before the pause.** A new `Freeze` request makes the agent `sync` and `fsfreeze` the data mount, so a discarded snapshot leaves disks with nothing committed lost. It bumps the wire protocol to 5. A `Thaw` undoes it on resume. The alternative, running `sync` through the exec path with no protocol change, was considered and rejected as weaker.
- **Snapshots have their own quota.** `--max-snapshot-gib` limits, per owner, the memory of their suspended workspaces, and defaults to the value of `--max-disk-gib`: a user with 8 GiB of disk also gets 8 GiB of snapshots unless the operator says otherwise. The alternatives, counting the memory file as disk or not counting it, were rejected.
- **Same host, same software.** The row records the Firecracker version and host kernel release at suspend; `hvm start` refuses to restore under different ones and names the remedy rather than cold-booting silently. Restoring one snapshot twice is never offered: a successful load spends it.

Out of scope: automatic suspend, diff snapshots and the UFFD memory backend, restoring on another host or twice, an `hvm resume` verb, correcting the guest clock on arm64, discarding a snapshot by anything but `hvm stop`, egress policies and the other phase 5 items.

## States and commands

Two row states are added to `stopped`, `starting`, `running` and `stopping`: `suspended`, a resting state, and `suspending`, a transient one. `hvm ls` prints them in the state column; `hvm inspect` adds no field. A suspended workspace has no unit, jail or tap, so its RAM and CPU are free; what it holds is `snapshot/` under `/var/lib/hvm/vms/<id>/`, and its place under every quota, as a stopped workspace does.

- **`hvm suspend NAME`** takes a `running` workspace to `suspended` and returns once the snapshot is on disk. Any other state fails with `wrong workspace state: workspace is <state>`; an action in flight with `busy: NAME`; a snapshot that would take the owner past the snapshot quota with `quota exceeded: snapshot_gib: <n> in use, <m> requested, limit <l>`, before anything is touched. Exec, ssh and forward sessions open at the time end with `connection to guest lost`, as at `hvm stop`.
- **`hvm start NAME`** on a `suspended` workspace restores it instead of booting and returns under the same 30 s budget once the agent, the thaw, the `Setup` and sshd have answered. A snapshot the host can no longer restore fails before anything is launched with `wrong workspace state: snapshot was taken with firecracker v1.17.0 on kernel 6.12.100; run hvm stop, then hvm start`, the workspace staying `suspended`. On a `stopped` workspace, start is unchanged; a workspace built with protocol 4 or older is refused as today, `agent: protocol 4 not supported; run hvm rebuild`.
- **`hvm stop NAME`** on a `suspended` workspace discards the snapshot and records the workspace `stopped`; there is no unit and no grace period. The disks are as the freeze left them: a cold boot recovers the ext4 journal and nothing committed is lost. On a `running` workspace, unchanged.
- **`hvm rm`** removes a suspended workspace as it removes a stopped one.
- **`hvm rebuild`** and **`hvm resize`** refuse a suspended workspace with `wrong workspace state: workspace is suspended; run hvm stop first`, before any build or grow.
- **`hvm secrets`** on a suspended workspace stores the values and reports, as for a stopped one, that they apply at the next start.
- **`hvm exec`**, **`ssh`** and **`forward`** fail on a suspended workspace as they do on a stopped one, `workspace is suspended`. **`hvm logs -f`** ends on a suspended workspace, as it ends on a stopped one.

`hvm suspend` works through a remote context like every other one-request command.

## API (`api`), CLI (`cmd/hvm`, `client`) and hvmd flags (`cmd/hvmd`)

`POST /v1/workspaces/{name}/suspend` returns the workspace; the daemon maps the manager's errors as the start and stop routes do (409 for `ErrState` and `ErrBusy`, 403 for `ErrQuota`). `api.Workspace.State` carries the two new strings. `client` gains `Suspend(ctx, name)`; `cmd/hvm` gains `suspend NAME`, in the usage list between `start` and `stop`.

hvmd gains `--max-snapshot-gib`, "GiB of snapshots one user's suspended workspaces may add up to; unset: the value of --max-disk-gib; 0: unlimited". The flag's default is -1, meaning unset; `cmd/hvmd` resolves it to `--max-disk-gib`'s value before building the `manager.Config`, and rejects any value below -1 with the other negative limits, so the Manager sees `Quota.SnapshotGiB` as a plain limit where 0 is no limit, like the others.

## Store (`store`)

Migration 5:

```sql
ALTER TABLE workspaces ADD COLUMN snapshot_firecracker TEXT NOT NULL DEFAULT '';
ALTER TABLE workspaces ADD COLUMN snapshot_kernel TEXT NOT NULL DEFAULT '';
```

Both are set when a snapshot exists, as `Workspace.SnapshotFirecracker` and `Workspace.SnapshotKernel`, and empty otherwise. `SetSnapshot(ctx, id, firecracker, kernel string)` sets them, with two empty strings to clear. They are set in the same action that moves the files into place, and cleared in the one that removes them, so a row with the columns set has the files unless a crash fell between the two; `Start`'s preflight covers that case. `StateSuspended` and `StateSuspending` join the state constants. `NotStopped` keeps listing suspended rows; `Reconcile` skips them (below).

## Wire protocol (`agent/wire`), `Protocol = 5`

Two frame types are added, both host to agent, both JSON:

```go
TypeFreeze Type = 15 // host -> agent, JSON Freeze
TypeThaw   Type = 16 // host -> agent, JSON Thaw

// Freeze asks the agent to flush every filesystem and freeze the ones at
// Paths, the data mounts, so that a snapshot taken after the reply leaves
// disks a cold boot recovers with nothing committed lost.
type Freeze struct {
	Paths []string `json:"paths"`
}

// Thaw undoes a Freeze of the mounts at Paths.
type Thaw struct {
	Paths []string `json:"paths"`
}
```

Each is a one-request session like `Setup`: `Hello`, the request, then `Done` or `Error`. Both carry the paths so the agent stays stateless across its sessions and across a restart by systemd; hvmd fills them from the row's `data_mount`, so today the list has at most one entry. Both are idempotent: freezing a frozen mount (`EBUSY`) and thawing one that is not frozen (`EINVAL`) count as done, so a `Thaw` can be sent whenever there is doubt. `wire.Protocol` is 5; the compatibility story is 4b-1's unchanged: hvmd refuses an agent announcing another protocol at `hvm start` (`agent: protocol 4 not supported; run hvm rebuild`), `exec` and `ssh` (`guest unreachable: protocol 4 not supported; run hvm rebuild`), and `hvm rebuild` bakes the new agent. No frame changes shape; the limits of protocol 4 stand.

## The agent (`agent`, `cmd/hvm-agent`)

`Serve` gains a `Freezer` beside the `Mounter` and the `Secrets` writer:

```go
// Freezer flushes and freezes filesystems for a Freeze request and thaws
// them for a Thaw.
type Freezer interface {
	// Freeze calls sync(2), then FIFREEZE on each path in order. A path
	// already frozen is fine. Errors read "freeze /home: <errno text>".
	Freeze(paths []string) error
	// Thaw calls FITHAW on each path in order. A path not frozen is fine.
	// Errors read "thaw /home: <errno text>".
	Thaw(paths []string) error
}
```

Both run under the mutex that already serialises `Setup`, so a freeze never interleaves with a mount. The `sync` happens whether or not there are paths, so a workspace without a data disk still gets its root filesystem flushed; the root filesystem itself is never frozen, since the agent and sshd live on it. A `Freeze` with a path that is not a mount point fails as `freeze /home: <errno text>` with whatever `FIFREEZE` says, after the `sync`; hvmd then abandons the suspend with the VM running (below), so a wrong path costs nothing. `cmd/hvm-agent` supplies the real `Freezer` over `unix.IoctlSetInt` for Linux; the other-OS build has the stub the `Mounter` has.

A frozen data mount blocks every write to it in the guest, in `D` state, until the thaw; the window is the suspend itself, since the mount is thawed on resume before `Setup` and sshd are probed.

## hvmd: `Manager.Suspend` (`manager`, `guest`, `vmm`, `vmm/fcapi`)

`Suspend(ctx, ownerUID, name) (api.Workspace, error)`, under the workspace lock:

1. The row must be `running`, else `ErrState`. The quota check runs under `createMu`: the owner's snapshot usage plus this workspace's memory within `Quota.SnapshotGiB`, else `ErrQuota`.
2. State `suspending`. From here the action runs to the end even if the client goes away, as a start does: `context.WithoutCancel`.
3. `guest.Freeze(ctx, path, owner, wire.Freeze{Paths})`, whose reply is awaited for up to 60 s, `guest`'s `freezeTimeout`, rather than the 5 s of a `Setup`: the agent's `sync` flushes every dirty page in the guest, and on a host whose disks are busy with other users' snapshots that can take well over 5 s. An error ends the suspend: one best-effort `Thaw` is sent and its error only logged, since the reply timeout can expire after the agent has frozen the mount; the row goes back to `running` with an empty last error, the error is returned as `freeze: <message>`, and nothing else was touched. A protocol 4 workspace that was running across the hvmd upgrade fails here with `freeze: protocol 4 not supported; run hvm rebuild`, and stays running.
4. `fcapi.PatchVMState(ctx, "Paused")`, then `fcapi.CreateSnapshot(ctx, fcapi.SnapshotCreate{SnapshotType: "Full", SnapshotPath: vmm.SnapshotStateInJail, MemFilePath: vmm.SnapshotMemoryInJail})`, the paths being `/snapshot/vmstate` and `/snapshot/memory` inside the jail. Before the create, `vmm.PrepareSnapshotDir(j, uid, gid)` makes `root/snapshot/`, 0700, owned by the VM's uid, since Firecracker writes there from inside the chroot; `PrepareJail` does not make it, so a boot's jail is unchanged. The create is bounded by `snapshotTimeout(memoryMiB)`, 60 s plus 10 s per GiB of memory: the memory file is written and fsynced at disk speed (`sync_snapshot_files` is left at its default, true). The pause is bounded by `configureTimeout`.
5. On success, while the VM is still paused: `vmm.TakeSnapshot(j, dir)` moves `vmstate` and `memory` from the jail into `<dir>/snapshot/`, 0700, by rename, or by copy when the jail is on another filesystem, and leaves them 0600 root; then `SetSnapshot(id, m.cfg.FirecrackerVersion, kernelRelease())`, the kernel release from `uname(2)`. Once the create has returned, Firecracker has written, synced and closed both files and touches them no more, so moving them out of a paused VM's jail is safe. Then `killAndWait` on the unit (Firecracker has no cleaner exit), `cleanup` (jail, tap, owner entry, unit reset), then state `suspended` with an empty last error. A unit still active after the kill, or whose status cannot be read by then, ends the suspend as a stuck `Stop` ends: the error, `suspend: hvm-vm-<id>: unit still active after kill`, wraps `ErrStuck`; `dropSnapshot` removes `<dir>/snapshot/` and clears the columns, since a stopped row keeps no snapshot; `cleanup` is skipped and `keepStuck` records `stopped` with `still active after kill`, the jail and tap left for `releaseStuck` at the next start. The order matters: the files leave the jail before the kill, so a failed move still finds the VM paused and resumable, and before `cleanup` removes the jail; and the row says `suspended` only once everything it implies is true. A crash after `SetSnapshot` and before the `suspended` state is written leaves a `suspending` row with its columns set and both files in place, the VM paused or already killed and its guest not run since the snapshot, which `Reconcile` ends `suspended` with the snapshot kept, since the files are complete.
6. On a failure at step 4, or in the move or the `SetSnapshot` of step 5: whatever is in the jail's `snapshot/` and in `<dir>/snapshot/` is removed; the columns are still empty, `SetSnapshot` being the last write before the kill; if the VM was paused it is resumed in place with `PatchVMState("Resumed")`; `Thaw` is sent; the row goes back to `running` and the stage-prefixed error is returned (`pause: ...`, `snapshot: ...`, `keep snapshot: ...`). If the resume in place or the thaw fails, the VM is killed, cleaned up and recorded `stopped` with the two errors as its last error, on one line joined by `; `, as a failed boot ends. The realistic `keep snapshot` failure is a full `/var/lib/hvm` during the copy of the memory file from a jail on another filesystem, and it costs the user nothing that runs in the workspace. Amended in 5a: the root and data disks are only ever hard-linked into the jail, and a jail on another filesystem than the data directory is refused at start, so the snapshot's copy fallbacks remain only for a layout that can no longer boot.

While the VM is paused and until the kill, open sessions stall, then end with `connection to guest lost`. The sessions hvmd opens for `Freeze` and `Thaw` are its own and do not count against the owner's session cap, as the `Setup` session does not. A `suspending` row is skipped by `Watch`, which looks at running rows only, so the unit's death at the kill of step 5 is not reaped behind the suspend's back.

`guest` gains `Freeze` and `Thaw` beside `Setup`, same shape, with `Thaw` under the same reply timeout and `Freeze` under its 60 s; `guesttest` answers both with `Done` unless told to fail and records the order of every request it saw.

## hvmd: `Manager.Start` on a suspended workspace

`Start` branches on the row's state after the lock. `stopped` is today's path. `suspended`:

1. Preflight, touching nothing: `<dir>/snapshot/vmstate` and `<dir>/snapshot/memory` exist, else `wrong workspace state: snapshot is missing; run hvm stop, then hvm start`; the row's `SnapshotFirecracker` equals `m.cfg.FirecrackerVersion` and `SnapshotKernel` equals the host's release, else `wrong workspace state: snapshot was taken with firecracker <v> on kernel <k>; run hvm stop, then hvm start` (`ErrState`). The host key and data disk checks of a boot apply too. A suspended row is never stuck, since stuck is recorded as stopped, so `releaseStuck` is not consulted.
2. State `starting`. `PrepareJail` as for a boot, then, on a resume only, `vmm.PlaceSnapshot(j, dir, uid, gid)` links or copies the two files into `root/snapshot/` and hands them to the VM's uid, exactly as the disks are placed; network setup as for a boot, the tap keeping its name `hvm<idx>` since the index is the row's and the snapshot names the tap, and its MAC, since `network.Setup` gives every tap a fixed one, `06:01:` and the host address's four bytes beside the guest's `06:00:` and its own: the resumed guest keeps the gateway's MAC in its neighbour table, and a tap with a new random one would drop the guest's frames until that entry expired, up to about 50 s; console log rotation, launch and `waitForAPI` as today.
3. `fcapi.LoadSnapshot(ctx, fcapi.SnapshotLoad{SnapshotPath, MemBackend{BackendType: "File", BackendPath}, ResumeVM: true, ClockRealtime: clockRealtimeSupported()})` under `configureTimeout`. No machine config, boot source, drive, network or vsock call: the snapshot carries them, and Firecracker refuses a load after any of them. `clock_realtime` makes kvmclock jump by the time elapsed since the snapshot, so the guest's wall clock is right on resume; it is requested on x86_64 only, and there only when the host clocksource, `/sys/devices/system/clocksource/clocksource0/current_clocksource`, is `tsc`, since Firecracker records a realtime clock in the snapshot only then and refuses the load otherwise. On arm64, or on an x86_64 host on another clocksource, the guest clock stays behind by the suspended time until something in the guest corrects it, a known limitation. Amended in 7a: the limitation is gone: hvmd puts the host's time in `Thaw` and the agent steps the guest clock forward when it is more than a second behind, on every resume whatever the host's clocksource, while `clock_realtime` is still requested where it applies; see 2026-10-21-phase7a-hooks-and-runtime-extras-design.md.
4. A successful load spends the snapshot: `<dir>/snapshot/` is removed at once and `SetSnapshot(id, "", "")` clears the columns, which frees the owner's snapshot quota. Firecracker keeps a `MAP_PRIVATE` mapping of the memory file and must keep it for the VM's life, which the jail's link provides until `cleanup` removes the jail at the next stop; until then the running VM holds up to its memory size of disk in the jail, documented as a limitation.
5. Readiness under the one 30 s budget, `waitForAgent` with one stage inserted: probe, then `Thaw`, then `Setup`, then the sshd connect. The `Thaw` stage is named `thaw` in the deadline message, as in `thaw did not answer within 30s`, and an agent error is `agent: thaw failed: <message>`. `Setup` delivers whatever secrets were stored while suspended, and finds the data disk mounted.

Failures: before the load answered success, the guest never ran, so the unit is killed if launched, `cleanup` runs, and the row goes back to `suspended` with the stage-prefixed error as its last error; the files in `<dir>/snapshot/` are untouched and the jail's links went with the jail. A Firecracker that refuses the file, as after a format change the version check did not catch, lands here with its fault message, and `hvm stop` then `hvm start` is the way on. A load that fails without a fault reply, a `configureTimeout` deadline or a lost connection, is indeterminate: with `resume_vm` Firecracker may have loaded the snapshot and run the guest, whose root filesystem then no longer matches the memory image. Firecracker is asked for its instance state under `Reconcile`'s own timeout, and only `Not started` keeps the snapshot as above; any other answer, or none, spends it and ends as after a successful load, the decision logged at warn with the state, the rule `Reconcile` applies to an interrupted resume. After a successful load the ending is a failed boot's: killed, cleaned up, `stopped` with the error, the snapshot gone.

The boot of a `stopped` row never places a snapshot. A stopped row that still records one, or has a `<dir>/snapshot/`, as a removal or a column write that failed after a resume or a reconcile leaves, has it dropped after the preflight and before the state goes `starting`, logged at info as `clearing stale snapshot`; it would otherwise count against the owner's snapshot quota for good.

## hvmd: `Stop`, `Remove`, `Rebuild`, `Resize`, `SetSecrets`, `Exec`, `Connect`, `Logs`

- `Stop` on a `suspended` row removes `<dir>/snapshot/`, clears the columns and records `stopped` with an empty last error; there is no unit to signal and the grace period is unused. It is the discard. On a `suspending` row it fails with `ErrBusy` by the lock, as on a `starting` one.
- `Remove` accepts `suspended` as it accepts `stopped`; the directory removal takes the snapshot with it.
- `Rebuild` and `Resize` fail a `suspended` row with `ErrState` as `wrong workspace state: workspace is suspended; run hvm stop first`, before `releaseStuck`, the preflights and any build or grow.
- `SetSecrets` on a `suspended` row stores and returns, the running-only delivery being unchanged.
- `Exec` and `Connect` report `workspace is suspended` through the existing `stateError`. `Logs -f` ends once the row is `suspended` and no bytes remain, as it ends on `stopped`, rather than reporting `workspace is suspended`.

## Reconcile and Watch

`Reconcile` at hvmd startup, per row that is not stopped:

- `suspended`: left alone, without a unit status check; this includes the rows found after a host reboot.
- `suspending` whose two snapshot columns are set and whose `<dir>/snapshot/vmstate` and `<dir>/snapshot/memory` both exist (`snapshotComplete`): the suspend completed everything up to and including `SetSnapshot`, since `keepSnapshot` sets the columns only after `TakeSnapshot` moved both files, `abandonSuspend` never runs with the columns set, and the VM was paused before the create and never resumed. The files are complete and the guest has not run since, whether the crash fell before the kill or after it, so the unit is killed and waited for if active, `cleanup` runs, and the row ends `suspended` with an empty last error, the files and columns kept.
- Any other `suspending` row with an active unit: killed and waited for, `cleanup`, `stopped` with `interrupted during suspend`, whatever Firecracker reports, since the files may be partial; the jail's `snapshot/` goes with the jail and `<dir>/snapshot/` is removed and the columns cleared if present. With a unit loaded but no longer active, `interrupted during suspend` too; without a unit, `unit not found after restart`; same ending.
- `starting` whose snapshot columns are set, a resume: with an active unit whose Firecracker reports `Not started`, the guest never ran, so it is killed, cleaned up and the row returns to `suspended` with `interrupted before restore`, the files kept. Any other answer, `Running`, `Paused` or an unreachable API, or no unit at all, means the guest may have written to its disks: killed if needed, cleaned up, `<dir>/snapshot/` removed, columns cleared, `stopped` with `interrupted during restore`.
- A unit that outlives the kill ends as today, `keepStuck`, which records `stopped` with `still active after kill`; the snapshot is discarded with it.

`Watch` is unchanged: it looks at running rows, and a resumed workspace is one.

## Quota (`manager`)

`Quota.SnapshotGiB` joins the struct. The check is its own, `checkSnapshotQuota`, rather than a row in `checkQuota`'s table, so `Create`, `Rebuild` and `Resize` never see it and a create is never refused for snapshots. Its usage is, over the owner's other rows whose snapshot columns are set, which are the `suspended` ones plus one mid-resume, and over their other `suspending` rows, `memory_mib` rounded up to GiB each; its request is the suspending workspace's memory rounded up the same way. `Suspend` runs only this check: workspaces, vCPUs, memory and disk are already counted for a running workspace. The check and the write of the `suspending` state run together under `createMu`, so two suspends by one owner cannot both pass with one GiB left: the `suspending` row is the reservation, and the row's `suspended` state and columns hold it until a resume or a stop clears them. Amended in 5b: the usage also counts the owner's labelled snapshots, `creating` or `ready`, at their root plus data GiB, and a labelled snapshot's request is its workspace's root plus data GiB, checked by `TakeSnapshot` with the `creating` row as the reservation and with the workspace's own suspended memory counted; see 2026-10-15-phase5b-labelled-snapshots-design.md.

## Files and trust (`vmm`, `manager`)

`<dir>/snapshot/` is 0700 root with 0600 files, like the rest of `vms/<id>/`; the memory file holds the guest's RAM, secrets included, which the root disk already does for everything the guest wrote. Firecracker writes the two files from inside the chroot into a directory the VM's uid owns, so the move out treats them as `copyLog` treats `firecracker.log`: the rename moves whatever is at the path without following it, and the copy fallback opens with `O_NOFOLLOW` and `O_NONBLOCK` and refuses anything but a regular file with `keep snapshot: memory: not a regular file`; on either path a file with more than one link is refused with `<name>: hard linked`, so a move never takes one name of a file still reachable at another. The two files and `<dir>/snapshot/` are fsynced before the columns are written, so a host power loss after `hvm suspend` returned never leaves a truncated snapshot. On the way back in they are linked or copied and chowned like the disks, through `linkOrCopy`; a hard link means the chown changes the owner of the file under `vms/<id>/` itself, as it does for the disks, and the 0700 directory keeps other users out all the same. Amended in 5a: the root and data disks are only ever hard-linked into the jail, and a jail on another filesystem than the data directory is refused at start, so the snapshot's copy fallbacks remain only for a layout that can no longer boot.

The snapshot is only ever loaded by a Firecracker of the same workspace, under the same jail uid, so its trust domain is the VM's own: Firecracker trusts snapshot files, and HVM trusts the guest with its own state and nothing else's. The version and kernel columns are HVM's own record and are compared before the load; Firecracker's own format check is the second line.

## `vmm` and `vmm/fcapi`

`vmm` adds `SnapshotStateInJail = "/snapshot/vmstate"`, `SnapshotMemoryInJail = "/snapshot/memory"`, `PrepareSnapshotDir`, `TakeSnapshot` and `PlaceSnapshot` as named above, each validating the jail as `RemoveJail` does. `fcapi` adds:

```go
// PatchVMState pauses ("Paused") or resumes ("Resumed") the VM: PATCH /vm.
func (c *Client) PatchVMState(ctx context.Context, state string) error
// CreateSnapshot writes the paused VM's state and memory: PUT /snapshot/create.
func (c *Client) CreateSnapshot(ctx context.Context, p SnapshotCreate) error
// LoadSnapshot restores a VM from a snapshot, before any configuration:
// PUT /snapshot/load.
func (c *Client) LoadSnapshot(ctx context.Context, p SnapshotLoad) error
```

with `SnapshotCreate{SnapshotType, SnapshotPath, MemFilePath}` and `SnapshotLoad{SnapshotPath, MemBackend{BackendType, BackendPath}, ResumeVM, ClockRealtime}` matching the Swagger field names. `fcapitest` keeps an instance state, `Not started`, `Running` or `Paused`, moved by `InstanceStart`, `PatchVMState` and `LoadSnapshot`, and refuses a create unless paused and a load unless nothing was configured, with Firecracker's status codes, so a manager test that gets the order wrong fails as the real thing would.

## Error handling

| Case | Result |
| --- | --- |
| `--max-snapshot-gib` below -1 | hvmd refuses to start, as for the other limits |
| `hvm suspend` on a workspace that is not running | `wrong workspace state: workspace is <state>` (409) |
| `hvm suspend` past the snapshot quota | `quota exceeded: snapshot_gib: <n> in use, <m> requested, limit <l>` (403), nothing touched |
| Agent fails the freeze | `freeze: <message>`, workspace back to `running`, nothing else touched |
| Pause, create, move or column write fails | `<stage>: <error>`, partial files removed, VM resumed in place and thawed, workspace `running` |
| Resume in place or thaw fails after that | VM killed, `stopped` with both errors, joined by `; `, as last error |
| Unit outlives the kill after the snapshot was kept | `suspend: hvm-vm-<id>: unit still active after kill`, `stopped` with `still active after kill`, snapshot dropped, jail and tap left as after `hvm stop` |
| `hvm start` on a suspended workspace, Firecracker or kernel changed | `wrong workspace state: snapshot was taken with firecracker <v> on kernel <k>; run hvm stop, then hvm start` (409), nothing touched |
| `hvm start`, snapshot files missing | `wrong workspace state: snapshot is missing; run hvm stop, then hvm start` (409) |
| `hvm start`, failure before the load succeeded | stage-prefixed error, back to `suspended` with it as last error, snapshot kept |
| `hvm start`, load times out or loses its connection | `restore: <error>`; Firecracker reports `Not started`: as the row above; anything else: as the row below |
| `hvm start`, failure after the load succeeded | stage-prefixed error, `stopped` with it as last error, snapshot gone |
| `hvm start`, thaw refused by the agent | `agent: thaw failed: <message>`, as the row above |
| `hvm rebuild`, `hvm resize` on a suspended workspace | `wrong workspace state: workspace is suspended; run hvm stop first` (409) |
| `hvm exec`, `ssh`, `forward` on a suspended workspace | `workspace is suspended` (409) |
| hvmd restarts during a suspend, after its snapshot was recorded | `suspended`, empty last error, snapshot kept |
| hvmd restarts during a suspend, before that | `stopped`, `interrupted during suspend`, or `unit not found after restart` without a unit |
| hvmd restarts during a resume, guest never ran | `suspended`, `interrupted before restore` |
| hvmd restarts during a resume, guest may have run | `stopped`, `interrupted during restore` |
| Host reboot with suspended workspaces | they stay `suspended`; a changed kernel is caught at `hvm start` |

## Testing

- `agent/wire`: the two frames round-trip; `Type.String` names them.
- `agent`: `Serve` answers `Freeze` and `Thaw` through a fake `Freezer`, maps its errors to `Error` frames, runs the `sync` before the paths, and serialises with `Setup`. The real `Freezer` needs `CAP_SYS_ADMIN` and a mounted filesystem, so its test makes a loop-mounted ext4 under a temp dir and skips without root, as the mount tests do, asserting that a frozen mount refuses a write until the thaw and that `EBUSY` and `EINVAL` count as done.
- `guest`: `Freeze` and `Thaw` against `guesttest`, success, `Error` reply and protocol mismatch.
- `vmm`: `PrepareSnapshotDir`, `TakeSnapshot` and `PlaceSnapshot` on a temp jail, including the copy fallback through the `linkFile` seam, the symlink and FIFO refusals of the move, and the invalid-jail refusals.
- `vmm/fcapi`: the three calls encode the Swagger bodies; `fcapitest` enforces its state model.
- `store`: migration 5 on a version 4 database, `SetSnapshot` set and clear, the new states.
- `manager`: `Suspend` success with the order freeze, pause, create, move, set, kill, cleanup, state asserted through `guesttest`, `fcapitest` and `run.Fake`; freeze refused; create refused, and the move refused, each resumed in place and thawed; thaw failing after that, ending stopped; a unit outliving the kill, ending stopped as stuck with the snapshot dropped; the quota, including the default following disk and the mid-resume row counting; `Start` resume success with the order load, spend, probe, thaw, setup, connect; each preflight refusal; load refused, back to suspended with the files kept; a load timing out, spent unless Firecracker reports `Not started`; a failure after the load, ending stopped; a boot clearing stale snapshot columns; `Stop` discarding; `Rebuild`, `Resize`, `Exec`, `Connect` refusing; `Reconcile`'s cases, including a `suspending` row whose snapshot was recorded, kept `suspended` with or without its unit, and one whose memory file is missing, ending `stopped`; `SetSecrets` storing only.
- `daemon`, `client`, `cmd/hvm`: the route, the call and the command with its usage; `cmd/hvmd`: the flag's default, 0 and -1 handling.

## Security notes

- The memory file is as sensitive as the root disk and kept with it under root's 0700 directory, 0600; it is never handed to the owner, not even through the API.
- The jailed Firecracker writes the snapshot into its own chroot, so the move out follows no symlink and copies no FIFO; the jailed uid never sees `<dir>`.
- A load is only ever attempted by the same workspace's Firecracker, with the version and kernel compared first, so a snapshot cannot be moved between workspaces or users through HVM.
- The snapshot quota keeps one user from filling the host's disk with suspended memory; it is checked under the same lock as the other reservations.
- A frozen data mount is a write stall inside the owner's own VM for the length of the suspend, and nothing else.

## Documentation

In the same change as the behaviour: the README's "Use the CLI" gains a "Suspend and resume" subsection and the usage list gains `suspend`; "What lives on the host" lists `snapshot/`; "Restarts and reboots" gets the reconcile rules above and the host-reboot sentence; the known limitations gain same host only, the guest clock on arm64 or on a host whose clocksource is not `tsc`, the memory file the jail holds until the next stop, and protocol 5 requiring a rebuild of older workspaces; the smoke checks gain, from 30 on: a `sleep` surviving `hvm suspend` and `hvm start` with the guest `date` right afterwards, `hvm stop` discarding and a cold start finding a file written before the suspend, `hvm rebuild` and `hvm resize` refusing, the quota message with `--max-snapshot-gib 1`, and a protocol 4 workspace refused at start. `docs/INSTALL.md` gets the flag in its table. `CLAUDE.md`'s guest-sessions paragraph says protocol 5, `Freeze` and `Thaw`. `docs/ROADMAP.md` gets a 5a row and section. The 4b-1 spec's protocol story and the 4b-2 spec's `Protocol = 4` section get an `Amended in 5a:` sentence pointing here; the 2a spec's "after a reboot every workspace is stopped" gets one too.

## Execution

One plan. Task order: `fcapi` and `fcapitest`; `vmm`'s snapshot directory, move and place; store migration 5 and the states; protocol 5 in `agent/wire`, the agent's `Freezer` and `guest.Freeze` and `Thaw`, in one task so no commit has hvmd and the agent disagreeing; the snapshot quota check and the hvmd flag; `Suspend`; the resume branch of `Start` and the stage in `waitForAgent`; `Stop`, `Remove`, `Rebuild`, `Resize`, `SetSecrets`, `Exec`, `Connect`, `Logs` on a suspended row; `Reconcile`; the API route, client call and `hvm suspend`; docs and the roadmap. Plain branch `phase5a-snapshots` off `main`, fast-forward merge back, as 4c.
