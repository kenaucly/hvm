# HVM phase 8a: memory reclaim through a balloon device

Date: 2026-11-16. Status: approved by Dmitry in conversation; the plan follows.

## Goal

A workspace costs the host what the guest has ever touched, not what it
uses. The report that started this phase: a 4 GiB workspace whose guest
shows 735 MiB used, 596 MiB free and 2897 MiB of file cache, on a host
that holds all 4 GiB for it. The host hands a page over the first time
the guest touches it and never learns that the guest stopped needing it,
so every long-lived workspace drifts up to its full `memory_mib` and
stays there until it is stopped or suspended.

This phase gives every VM a virtio balloon device and uses it in two
ways. Free page reporting returns memory the guest freed, on its own,
within seconds. A squeeze returns the guest's cold file cache: hvmd
inflates the balloon, the guest drops cache to make room, and hvmd lets
the balloon go again at once. hvmd squeezes guests by itself when the
host runs short of memory, and `hvm reclaim NAME` squeezes one by hand.

Success is the reported workspace costing its host about 1.2 GiB after a
squeeze instead of 4, with the guest still seeing 4 GiB and nothing in it
killed.

## Goals, non-goals, anti-goals

Goals:

- The host gets back memory a guest freed, with no command and no
  setting.
- The host gets back a guest's cold file cache when the host runs short,
  and when the owner asks.
- The owner can see what the host holds for a workspace.

Non-goals, each a later phase if it is wanted:

- Changing `memory_mib` of a running workspace. That is memory hotplug,
  a different Firecracker device.
- Refusing a start, or a create, because the host is short of memory.
- Any quota change: `--max-memory-mib` still counts every workspace at
  its full `memory_mib`.
- A smaller suspend snapshot. The spike measured a full 4097 MiB memory
  file for a squeezed 4 GiB guest that held 883 MiB.
- A per-workspace setting in `hvm.yaml`. On a shared host an opt-out
  defeats the point, and there is nothing else to tune per workspace.

Anti-goals, which would make the phase a failure even if memory came
back:

- A guest that sees less than its `memory_mib`, or a process in it killed
  or stalled for want of memory, because of a squeeze.
- A balloon left inflated: after a crash of hvmd, across a suspend, or
  because a squeeze was interrupted.
- An owner's command failing as `busy` because hvmd was squeezing the
  workspace on its own.

## Constraints

- Firecracker installs the balloon before the VM starts and never after,
  and a snapshot carries the machine it was taken from. A workspace gets
  the device at its next boot; one that is running or suspended when hvmd
  is upgraded has none until it is stopped and started.
- The guest is not trusted. The statistics come from its driver and the
  balloon works only with its cooperation, so reclaim is best effort and
  hvmd bounds what it asks for by the row's `memory_mib`, not by what the
  guest claims. A guest that lies keeps memory it was entitled to anyway,
  or gets itself squeezed; it cannot reach another guest's memory.
- The guest kernel needs `CONFIG_VIRTIO_BALLOON` and
  `CONFIG_PAGE_REPORTING`. The kernels `scripts/fetch-kernel.sh` installs,
  6.18 and later, have both. With a kernel that lacks the driver the VM
  boots as before, no statistics arrive and there is never anything to
  reclaim.
- The guest agent does not change: no protocol bump and no rebuild.
- The workspace lock is a try-lock and `hvm exec`, `hvm ssh` and every
  action fail with `busy` at once on a workspace an action holds. The
  squeeze therefore cannot be an action in that sense.

## What the spike showed

A scratch 4 GiB VM run by hand with Firecracker v1.17.0 and the host's
guest kernel 6.18.51, balloon installed with `amount_mib` 0,
`deflate_on_oom` true, `stats_polling_interval_s` 1 and
`free_page_reporting` true. Host figures are the Firecracker process's
resident memory.

| Step | Result |
| --- | --- |
| Boot | guest logs `Free page reporting enabled`; 214 MiB |
| 1000 MiB of tmpfs written, then deleted | 1218 MiB, back to 236 MiB within 8 s, no command |
| 2800 MiB file read into cache | 3112 MiB, unchanged after 10 s: reporting does not return cache |
| Squeeze: inflate to available less 512 MiB, then deflate to 0 | inflated 3115 MiB in about 1 s, 938 MiB; deflated in about 1 s, still 910 MiB; guest kept 669 MiB of cache and sees 3939 MiB total |
| Guest writes 1500 MiB of tmpfs while the balloon is held inflated | succeeds, the balloon giving way, nothing killed, but in 6.0 s instead of about 1 s |
| Over-ask: target 3900 MiB of 3939 | balloon stalls at 3819 MiB with `Out of puff` in the guest log, available 0, guest still answers, nothing killed |
| `echo 1 > /proc/sys/vm/drop_caches` in the guest instead | 3011 MiB to 258 MiB in 12 s, all cache gone |
| Full snapshot after a squeeze | 6.3 s, memory file 4097 MiB on disk |
| Load that snapshot in a new Firecracker | balloon present with the same settings; reporting works as before; with the cache warm again the process holds 2236 MiB anonymous and 673 MiB file-backed, and a squeeze takes the anonymous part to 102 MiB and leaves the file-backed part at 658 MiB |

## Approaches

Every approach boots each VM with the device and free page reporting.
They differ in when a squeeze happens.

- A, on demand only: `hvm reclaim NAME` and nothing else. Least code and
  fully predictable, but nothing happens unattended, so a host fills up
  until someone runs it.
- B, when the host runs short: hvmd watches the host's available memory
  and squeezes guests below a threshold. Guests keep warm caches while
  the host has room; a host with room still shows a guest at its full
  size.
- C, always tight: hvmd squeezes every guest on a timer whenever its
  cache passes a limit. Host figures stay low, and every guest pays for a
  cold cache, slower builds and slower git, even when the host has memory
  to spare.

Dmitry picked B with A's command included, the two sharing one squeeze.
On a shared host cache is only worth taking when something else needs
the memory.

Ways of doing the squeeze that were dropped:

- Dropping caches inside the guest, through the agent or an exec as
  root. Twelve seconds against one, and it throws away the warm cache
  with the cold; the balloon lets the guest's own reclaim choose.
- Holding the balloon inflated and sizing it to the guest's use. The
  spike's held balloon made an allocation six times slower, and a hvmd
  that is down or slow leaves the guest starved.
- Free page hinting. Firecracker marks it developer preview and
  documents a race that can corrupt guest memory.

## The balloon device (`vmm`, `vmm/fcapi`, `store`, `manager`)

`vmm.Configure` installs the device on every boot, after the machine
configuration and before the start: `PUT /balloon` with `amount_mib` 0,
`deflate_on_oom` true, `stats_polling_interval_s` 1 and
`free_page_reporting` true. There is no switch for it, in `hvm.yaml` or
on hvmd. Amended in 8a: `PUT /balloon` is the last configuration call,
after the drives, the network interface and the vsock device, directly
before the start. `fcapi` gains the calls this phase uses: the put, a
patch of `amount_mib`, and a read of `/balloon/statistics` giving the
target and actual sizes and the guest's total, free, available and cache
figures. `fcapitest` learns the same routes.

`workspaces` gains `balloon`, an integer defaulting to 0, in migration
13: whether the VM the row describes was booted with the device. A boot
sets it once `Configure` has succeeded. A resume leaves it alone, the
snapshot carrying the machine, so a workspace suspended before this
phase resumes without the device and says so. Nothing else writes it; a
stopped row's value is the last boot's and is not reported.

Free page reporting needs nothing more. It runs in the guest for the
life of the VM.

## The squeeze (`manager`)

One function serves the command and the loop. For a running workspace
whose row has `balloon` set:

1. Read the statistics and the host's figure for the VM: the anonymous
   resident memory, `RssAnon`, of the unit's main process, which is
   Firecracker. The file-backed part is left out because a resumed VM
   maps its snapshot's memory file, and the pages it has only read are
   the host's own cache of that file, which the host can drop by itself
   and a squeeze does not return. For a booted VM the two figures differ
   by a few MiB.
2. The reserve is an eighth of the row's `memory_mib`, at least 128 MiB.
   The target is the guest's available memory less the reserve, never
   more than `memory_mib` less the reserve whatever the guest reports.
   The expected gain is the host's figure less what the VM would hold
   with the balloon at the target, `memory_mib` less the target. It is
   measured against the row's `memory_mib`, not the guest's total, which
   leaves out the memory the guest kernel reserves for itself. On the
   spike's numbers it gives 2131 MiB before the squeeze, against 2174
   measured, and a negative figure after it, so a second squeeze finds
   nothing until the host's figure has grown again.
3. If the target or the expected gain is under 64 MiB, or the guest has
   reported no statistics, there is nothing to reclaim and the balloon
   is not touched.
4. Patch `amount_mib` to the target and poll the statistics until the
   actual size reaches it, for at most 10 s.
5. Patch `amount_mib` to 0, always: when the target was reached, when
   the 10 s ran out, when the caller went away and when hvmd is shutting
   down. This patch runs detached from the request's context under a
   short timeout of its own.
6. Read the host's figure again. The squeeze reports the difference,
   never less than 0, in MiB.

The balloon is never left inflated on purpose. The guest sees its full
memory again within about a second, and the pages the balloon gave back
stay off the host until the guest touches them. Amended in 8a: the reads
of step 1, those of an `hvm inspect`, and the patch of step 4 that
inflates the balloon each run under hvmd's Firecracker call timeout, the
reads of one measure under one bound, so a Firecracker that never answers
neither hangs `hvm inspect` nor parks the loop on one VM.

A squeeze does not take the workspace lock. It registers itself for the
workspace, one squeeze per workspace at a time, and then gives up
without touching the balloon if an action holds the workspace or the row
is not `running`. An action that takes the lock while a squeeze runs
proceeds: `hvm exec`, `hvm ssh`, `hvm secrets` and `hvm stop` are safe
beside one, a stop simply ending it. The two actions that pause the VM,
`Suspend` and `TakeSnapshot`, first cancel a registered squeeze and wait
until it has patched the balloon back to 0, before the freeze. The
registration and the lock are checked under the one mutex, so that a
squeeze either sees the action's lock or is seen by it.

Three backstops keep an interrupted squeeze from leaving a guest short.
`Reconcile` patches the balloon of every running workspace it adopts
that has `balloon` set to 0, since a hvmd that died mid-squeeze left a
target behind. A resume does the same after the snapshot load. Both are
best effort and log a failure. `deflate_on_oom` covers the seconds in
between. Amended in 8a: a fourth backstop covers a patch back to 0 that
fails: the squeeze records the workspace, and the loop, which runs whatever
the threshold, retries the patch at every tick until it succeeds or the row
is gone, not running or without the device, keeping it while a suspend or
a snapshot has the VM paused.

The figures above, an eighth and 128 MiB, 64 MiB, 10 s, and the 5 s and
60 s below, are constants, not flags. They, the expected-gain rule and
the choice of `RssAnon` are my calls from the spike's numbers, to be
confirmed by the smoke checks.

## `hvm reclaim NAME` (`cmd/hvm`, `client`, `api`, `daemon`, `manager`)

`POST /workspaces/{name}/reclaim` squeezes the caller's workspace and
answers with the MiB that came back; root may pass `?owner=` as
elsewhere. The command prints `reclaimed 2174 MiB from builder`, or
`nothing to reclaim from builder` when step 3 found nothing, and exits
0 in both cases. Amended in 8a: the route is
`POST /v1/workspaces/{name}/reclaim`, under the `/v1` prefix every route
has.

It fails as other commands on a running workspace do: a workspace that
is not running with `workspace is stopped` and the like, one an action
holds with `busy: NAME`. A running workspace without the device fails
with `no balloon device: stop and start NAME`, reported as a state
error. A squeeze already running on the workspace, hvmd's own, is
waited for and then the command runs its own. A failed Firecracker call
is returned as it is, after the patch back to 0. Amended in 8a: the state
errors print with their sentinel, as
`hvm: wrong workspace state: workspace is stopped` and
`hvm: wrong workspace state: no balloon device: stop and start NAME`,
and the busy one as `workspace busy: NAME`. Amended in 8a: a squeeze
that the owner's own `hvm suspend` or `hvm snapshot take` cancels fails as
busy too, `workspace busy: NAME`, after the patch back to 0.

## Reclaim when the host runs short (`cmd/hvmd`, `manager`)

hvmd gains `--reclaim-below-mib N`: squeeze guests while the host's
available memory, `MemAvailable` in `/proc/meminfo`, is below N MiB.
Unset, it is 15% of the host's total memory, read once at startup; 0
turns the automatic part off and leaves the device, reporting and
`hvm reclaim` as they are; a value below -1 is refused at startup, -1
being the unset default as with `--max-snapshot-gib`.

A loop beside `Watch`, started and joined the same way, wakes every 5 s.
When the host's available memory is below the threshold it takes the
running workspaces of every owner that have `balloon` set, are held by
no action and were not squeezed in the last 60 s, reads each one's
statistics and host figure, and squeezes them in order of expected gain,
largest first, reading the host's available memory after each and
stopping once it is back at or above the threshold. A workspace with
nothing to reclaim is skipped. Each squeeze that returned memory logs
one line with the workspace, the MiB and the host's available memory
after it; a failed one logs a warning and the loop goes on. Amended in
8a: a pass skips without a warning a workspace that stopped or that an
action took after the pass listed it, and only another failure logs one.
Amended in 8a: the loop measures each candidate once to rank it, and the
squeeze measures it again. Amended in 8a: the skip holds whenever the
stop, the removal or the action lands, during the measure or the squeeze
included: a failed one whose row is by then gone, not running or held is
skipped without a warning.

The loop limits itself: a squeezed guest has nothing to give until its
cache has grown by 64 MiB again, and the 60 s rest bounds what a guest
under real pressure pays.

Reading the host's memory and a process's resident memory goes through
seams in `manager.Config`, so tests name no real path.

## What the owner sees (`api`, `manager`, `cmd/hvm`)

`hvm inspect NAME` on a running workspace gains a `memory` object:
`host_mib`, the squeeze's host figure for the VM, `balloon`, whether it has
the device, and when it does the guest's `guest_total_mib`,
`guest_available_mib`, `guest_cache_mib` and `guest_free_mib` from the
balloon statistics. It is read for `inspect` only, not for `hvm ls`,
and left out for a workspace that is not running or when the figures
cannot be read, which is logged. Amended in 8a: the guest's four figures
are left out while the guest has reported no statistics, before its first
report and for good with a kernel that lacks the driver. Amended in 8a: the
object is read only
when asked for: `hvm inspect` sends `GET /v1/workspaces/{name}?memory=1`,
which `Manager.Inspect` serves, while the plain route that `hvm ssh`,
`hvm forward` and `hvm ssh-config` use reads no memory.

## Documentation

In the same change as the behaviour: a README section on memory with
the command, the flag, the `inspect` object and the known limitations
below; the flag in `docs/INSTALL.md`; `hvm reclaim` in the usage text
and in `skills/hvm/`; `CLAUDE.md`'s architecture; the roadmap's row and
section for 8a; and smoke checks appended from 105.

Known limitations to record:

- A workspace running or suspended since before the upgrade has no
  device until it is stopped and started.
- Reclaim is best effort: a guest that allocates faster than the loop
  runs can still exhaust the host, and nothing refuses a start on a
  host that is short.
- A squeezed guest reads its files from disk again.
- A suspend snapshot is as large as before.

The smoke checks cover, on the standard workspace after a stop and
start: the `memory` object with `balloon` true; memory freed in the
guest leaving `host_mib` within 15 s; a file read into cache, then
`hvm reclaim demo` printing `reclaimed N MiB from demo`, `host_mib`
down, the guest's total unchanged, and a second run printing
`nothing to reclaim from demo`; hvmd run with a `--reclaim-below-mib`
above the host's available memory logging a reclaim with no command
given; a suspend and start after which `hvm reclaim` still works; and
`hvm reclaim` on a stopped workspace failing with
`workspace is stopped`.

## Left to the builder

- The names of the new functions, types and seams, and where the squeeze
  registry lives.
- The poll interval inside a squeeze and the timeout of the detached
  patch back to 0.
- The exact wording of the log lines and of the README section.
- The split into plan tasks.
