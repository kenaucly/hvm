# HVM phase 7b: `hvm apply`

2026-10-22. The second of three phases cut from the feedback of AI agents that drove `hvm` (7a: hooks and runtime extras, shipped in v0.4.0; 7c: build-time secrets). Builds on `2026-10-14-phase4b1-durable-disks-design.md` (rebuild, resize, the data disk and its refusals), `2026-10-14-phase4b2-runtime-design.md` (`hvm secrets`), `2026-10-15-phase5b-labelled-snapshots-design.md` (a snapshot carries its source's spec) and `2026-10-21-phase7a-hooks-and-runtime-extras-design.md` (the streaming start route, hooks, `create_pending`). It records where it departs from the 4b-1 spec.

## Goal

An agent that edits `hvm.yaml` runs one command, `hvm apply`, and gets the workspace running with the YAML applied, without knowing which of `create`, `rebuild`, `resize`, `secrets`, `stop` and `start` the change needs, and without discovering by refusal that dropping `data` is destructive. Done when, on a KVM host with Docker: `hvm apply -f hvm.yaml` in a fresh checkout creates and starts the workspace; a second run plans `no changes`; a memory change restarts it through a resize; a Dockerfile edit rebuilds it and a `touch` does not; removing `data` is refused with the plan printed and done with `--drop-data`; `hvm rebuild --drop-data` does the same without apply; and `hvm secrets` with unchanged values prints `secrets of demo unchanged` and runs no `on_secrets`. Amended in 7b: a second run plans `no changes` for a YAML without secrets, while one that declares secrets plans `secrets: N declared` on the running workspace, since the plan route carries no values, and that step prints `secrets of demo unchanged`.

## Decisions carried in

Decided during design on 2026-10-22:

- Apply stops a running or suspended workspace when the plan needs it, applies, and starts it again; a suspended one loses its memory state as `hvm stop` loses it today. `--no-start` leaves it stopped.
- Apply creates a workspace the YAML names that does not exist, and starts it; `create` stays for a stopped one.
- Apply always ends with the workspace running unless `--no-start`, whether it was running or stopped before, so a plan on a stopped workspace with nothing to change is `start` alone.
- The plan is computed by hvmd, where the truth is, over a new route; the steps are run by the CLI through the routes that exist, so each step's failure, exit code and resulting state are those of the command it is today, and a rerun of apply recomputes the plan from the live row and resumes. The per-workspace lock is released between steps, as between any two commands.
- hvmd records a digest of the build context at create and rebuild, so apply tells a Dockerfile change from none. The digest covers the entries of the packed context, not the tar bytes, so modification times do not count.
- The CLI packs the context twice when the plan has a build step: once for the digest in the plan request, once for the upload. hvmd stores the digest of what it received.
- `SetSecrets` compares the incoming secrets with the stored ones and does nothing when they are the same, reporting `unchanged`. Amended in 7d: `unchanged` holds only while no delivery or `on_secrets` hook is pending on the row; a failed or cut-off one leaves the row's `secrets_pending` set, and the same set is then stored, delivered and its hook run again.
- Dropping the data disk is `hvm rebuild --drop-data`, which keeps the name, address, jail, host key and snapshots that `rm` and `create` lose; apply plans it and refuses to run it without the same flag. The refusal without the flag names both ways forward.
- `--dry-run` prints the plan and exits 0 whatever it holds.

Out of scope, deferred or discarded: a Dockerfile lint and `hvm validate`; `hvm init` and presets; recording the agent version per row so apply plans the rebuild an hvmd upgrade needs, a later addition; an atomic recreate, since rebuild already builds before it swaps and `--drop-data` makes a recreate unnecessary; build-time secrets (7c); one `apply` route holding the lock across every step.

## CLI (`cmd/hvm`)

`hvm apply [-f hvm.yaml] [--secrets FILE] [--dry-run] [--drop-data] [--no-start]`. Without `-f` it reads `./hvm.yaml`, as `create` does, and resolves secrets exactly as `create` does, `--secrets` and `hvm.secrets.yaml` included, so a required secret that does not resolve fails before any request, and an optional one prints `secret NAME: not set, skipped`. It packs the build context, computes the digest with `buildctx.Digest`, posts the plan request with the secrets stripped to names, export, path, owner and mode, prints the plan, and runs it.

The plan is printed as `plan for NAME:` followed by one indented line per step, in execution order, `step: reason` or the bare step when it has no reason:

```
plan for demo:
  stop: workspace is running
  rebuild: build context changed
  secrets: 2 declared
  start
```

With nothing to change the plan is `no changes for demo`, followed by an indented `start` line when the workspace is stopped and `--no-start` is absent. `--dry-run` prints the plan and exits 0.

Without `--dry-run`, after the plan the CLI runs each step through the client method the command of that name uses, printing `apply: STEP` on its own line before the step's output, which is what the command prints today: the build log and `rebuilt demo (ID)` for a rebuild, the hooks' output and `started demo` for a start, `secrets of demo updated` or `unchanged` for secrets. Amended in 7b: apply prints its own `stopped NAME` and `started NAME` lines after those steps, since `hvm stop` and `hvm start` print nothing. A create step carries the secrets and the build context as `create` does; a rebuild step likewise; a resize step sends the spec as `resize` does; a secrets step sends the resolved list; a stop step uses hvmd's default grace. The run ends with `applied demo` and exit 0.

A plan holding a drop step, the rebuild line whose reason starts with `data disk dropped`, is printed and then refused without `--drop-data`: `hvm: data disk would be dropped; run with --drop-data to lose /home` with the row's mount path, exit 1, nothing run. Amended in 7b: the plan carries `DropsData`, the row's mount, whenever the spec drops the row's data disk, whatever reason the rebuild line gives, so a drop that comes with `build context changed` or `image unknown` is refused before anything is stopped, and the CLI refuses on `DropsData` rather than on the reason's text. With the flag the rebuild step sends `drop_data=true`. `--dry-run` needs no flag to print such a plan.

A step that fails ends apply with that step's own error, printed as the command prints it, then `hvm: apply stopped at STEP; run hvm apply again to continue`, exit 1, or 130 after an interrupt, which the step under way handles as its command does, or 125 when the step's connection was lost. The workspace is in the state that command leaves it in today.

`hvm rebuild` gains `--drop-data`, sent as the query `drop_data=true`; its completion line is unchanged. `hvm secrets` prints `secrets of demo unchanged` when hvmd reports so.

`hvm inspect` shows `context_digest` on workspaces and `hvm snapshot ls` leaves its table alone; the digest is in the snapshot JSON only.

## Build context digest (`buildctx`)

`Digest(r io.Reader, dockerfile string) (string, error)` reads a tar stream written by `Pack` and returns `sha256:` and 64 hex digits over, in order: the bytes `dockerfile\x00<name>\n`, then for each entry `<type>\x00<name>\x00<mode>\x00<linkname>\x00<size>\n` followed by the content of a regular file, with `<type>` one of `f`, `d`, `l`, `<mode>` the permission bits in octal and `<size>` in decimal, `<linkname>` empty except for a symlink. Amended in 7b: the hvm.yaml named by -f is left out of the packed context, like the secrets files, so an edit of it never changes the digest. `Pack` walks in sorted order, so two packs of the same tree give the same bytes. Modification times, owners, the tar format and padding are not read. `Extract` gains a sibling, `ExtractDigest(r io.Reader, dir string, maxBytes int64, dockerfile string) (string, error)`, which tees the stream through `Digest` while extracting, so hvmd pays one read. A stream that is not a tar fails with `Digest`'s error as `Extract` fails today.

## API (`api`), client (`client`) and store (`store`)

- `api.Workspace` and `api.Snapshot` gain `ContextDigest string` with the JSON tag `context_digest`, empty for a row built before 7b or cloned from such a snapshot.
- `api.PlanRequest{Spec CreateSpec; ContextDigest string; DropData, NoStart bool}` and `api.Plan{Steps []PlanStep}`, `api.PlanStep{Op, Reason string}`, with `Op` one of `create`, `stop`, `rebuild`, `resize`, `secrets`, `start`. The request's secrets carry no values; a value present is ignored.
- The route `POST /v1/workspaces/{name}/plan`, authorised by uid like every per-workspace route, answers 200 with the plan, never 404, since an unknown name plans `create`, 409 for a workspace in a transient state, and 400 for a malformed body or a spec the rebuild or resize route would refuse, with that route's message.
- The rebuild route reads the query `drop_data`, `true` or absent.
- The secrets route's final event carries `Unchanged bool` beside the workspace, and `client.SetSecrets` returns it: `(api.Workspace, bool, error)`.
- `client.Plan(ctx, name, req) (api.Plan, error)` and `client.Rebuild` gains a `dropData bool`.
- `store`: migration 8 adds `context_digest TEXT NOT NULL DEFAULT ''` to `workspaces` and `snapshots`. `Create` and the rebuild write-back set it; `TakeSnapshot` copies the source's; `Clone` and `Restore` copy the snapshot's into the workspace row. `SpecUpdate` gains `ContextDigest` so the rebuild write-back carries it with the rest.

## hvmd (`manager`, `daemon`)

**Plan.** `Manager.Plan(ctx, ownerUID, name, req) (api.Plan, error)` takes the workspace lock, reads the row and releases the lock; it writes nothing. The steps, in this fixed order, each present when its condition holds:

1. `create: no such workspace` when the row is missing; then the plan is `create` and `start`, nothing else, since create carries everything.
2. `stop: workspace is running` or `stop: workspace is suspended` when the state is one of those and a rebuild, a resize or a pending `on_create` follows; `stop: on_create pending` when the workspace is running with `create_pending` set and nothing else needs a stop. A secrets-only change on a running workspace has no stop. Amended in 7g: `stop: on_data_create pending` likewise when the workspace is running with `data_create_pending` set and nothing else needs a stop, the reason naming `on_create` when both flags are set, and a suspended workspace with either flag set plans its stop and start.
3. `rebuild` with the first reason that applies: `build context changed` when the digests differ, `image unknown` when the row's is empty, `hvm.yaml adds a data disk`, `data disk dropped; /home will be lost` with the row's mount. Amended in 7b: `image unknown` is checked before `build context changed`, since an empty row digest always differs from the one the CLI sends and would otherwise never be reported, so the order is `image unknown`, `build context changed`, `hvm.yaml adds a data disk`, `data disk dropped; /home will be lost`, `data disk is missing`. The spec is validated and diffed with `planUpdate`, the rebuild route's own function, so a shrink fails the plan with its message.
4. `resize: ` followed by every changed field as `memory_mib 2048 to 4096`, `vcpus 2 to 4`, `disk_gib 10 to 20`, `data.size_gib 10 to 20`, `data.mount /home to /srv`, `dns`, `hooks`, joined by `, `, when no rebuild is planned and at least one differs; the diff is the resize route's, so a mount change on a workspace without a disk is reported as the resize route reports it. Amended in 7g: `env` and `workdir` follow `hooks` in the list as no-build settings, which `Resize` writes; and the DNS default is filled by hvmd from its `--default-dns`, `1.1.1.1` unless set, when the spec names no resolvers, the CLI sending the list as written rather than filling `1.1.1.1` itself, so `dns` compares concrete resolvers and a changed flag plans `dns` on every workspace whose YAML names none; see 2026-11-03-phase7g-data-hook-env-dns-design.md.
5. `secrets: N declared` when the spec declares any and neither create nor rebuild is planned, N counting the declared entries sent, optional ones that did not resolve excluded by the CLI before the request. Amended in 7h: with none declared and no rebuild, the step is planned as `secrets: none declared, N stored` when the workspace stores N rows, else as `secrets: none declared, delivery pending` when its `secrets_pending` flag is set, and the CLI sends the empty list, which clears the stored rows and the guest's secrets.
6. `start` unless `NoStart`, when the workspace is or will be stopped after the steps above, that is when it is stopped now or a stop is planned. Amended in 7b: a suspended workspace with nothing to change therefore plans nothing and stays suspended, and with secrets declared plans the secrets step alone, which the next start delivers.

A workspace in `starting`, `stopping`, `suspending` or `snapshotting` is `ErrState` with the usual message. A row with a data disk whose `data.ext4` is missing plans `rebuild: data disk is missing`, since the rebuild route recreates it today. The reasons are fixed strings the CLI prints as they come.

**Rebuild with `dropData`.** `planUpdate(w, sp, dropData)`: with a spec that has no `data` and a row that has one, without the flag it is `ErrInvalid` as today with the new message; with the flag the update's `DataMount` is empty and `DataGiB` zero and the function reports `drop`. The rebuild builds the image and the new root disk into the work directory and swaps as today; after the swap and the row write-back it removes `data.ext4`. A failed build leaves the disk and the row untouched. A removal that fails after the write-back is logged as `rebuild: remove data disk: <error>` and the rebuild succeeds; the stray file is removed by `rm`, and by the next rebuild or create that seeds a data disk into the directory, which overwrite it. The flag is ignored when the spec declares `data` or the row has no disk. A dropped disk leaves `on_create` pending as any rebuild does.

**Digest on create and rebuild.** `m.build` extracts through `ExtractDigest` with the spec's Dockerfile name and returns the digest, which the create row and the rebuild write-back store. Amended in 7b: `Create` writes the digest after the commit, together with the default user in one spec update, since its row exists before the upload is read; the rebuild write-back carries it in its `SpecUpdate` as planned. A build that fails stores nothing.

**SetSecrets.** After validation and before storing, the incoming list is compared with the stored rows: the same names in any order, and for each the same value, export, path, owner and mode. When equal, nothing is stored, nothing is delivered, no hook runs, and the stream ends with the workspace event marked `unchanged`; the response is otherwise as today. Amended in 7d: the comparison returns `unchanged` only while no delivery or `on_secrets` hook is pending on the row, recorded as `secrets_pending`; with it set, equal values are stored, delivered and the hook run as a change would be.

## Error handling

| Where | Condition | Message |
| --- | --- | --- |
| CLI | drop step without `--drop-data` | the plan, then `hvm: data disk would be dropped; run with --drop-data to lose /home`, exit 1 |
| CLI | a step failed | the step's own `hvm:` line as today, then `hvm: apply stopped at rebuild; run hvm apply again to continue`, exit 1; `apply stopped at start` after a failed hook, with the workspace running and `create_pending` kept |
| CLI | interrupted during a step | the step's own handling, exit 130 silently |
| CLI | the plan was refused | the route's message as `hvm: <message>`, nothing run |
| CLI | `--drop-data` on `rebuild` with `data` still declared | ignored |
| hvmd | plan on a transient state | `wrong workspace state: workspace is starting`, 409 |
| hvmd | rebuild drops the disk without the flag | `hvm.yaml has no data disk but the workspace has one; run hvm rebuild --drop-data to lose /home, or hvm apply --dry-run to see the plan`, 400, with the row's mount in place of `/home` |
| hvmd | shrink in a plan or a rebuild | `data disk is 20 GiB; 10 GiB would shrink it` and the root disk message, 400, as today |
| hvmd | removal of the dropped disk failed | logged `rebuild: remove data disk: <error>`; the rebuild succeeds |
| hvmd | context not a tar | the extract route's message as today |

The 4b-1 spec's "neither drops a data disk" and its `remove the workspace instead` message get an `Amended in 7b:` sentence each.

## Security notes

- The plan route carries no secret values; the CLI strips them, and hvmd ignores any present. The plan reveals only what `hvm inspect` already shows the owner.
- The digest is over the context the owner uploads and is shown to the owner only; it is not a content address anyone else can query.
- `--drop-data` is the only destructive flag; apply never passes it on its own, and a plan printed by `--dry-run` cannot run anything.
- The stored digest is hvmd's own computation, so a client cannot mark a row as built from a context it did not send.

## Testing

- `buildctx`: the digest is the same across modification times, owners and a tar rewritten with another writer; it changes with a file's content, mode, name, a symlink's target and the Dockerfile name; `ExtractDigest` extracts the same tree `Extract` does and returns the same digest `Digest` does.
- `store`: migration 8 on a schema 7 file; the digest round-trips through create, update, snapshot, clone and restore.
- `manager`: a table of `Plan` cases, one per step and reason, including `no changes`, the stopped workspace planning `start` alone, `NoStart`, the transient state, the shrink refusal, the empty digest, `create_pending` on a running workspace, and the missing `data.ext4`; `Rebuild` with `dropData` removes the disk after the swap, keeps it and the row after a failed build, ignores the flag when `data` is declared, and refuses without it with the new message; `SetSecrets` reports unchanged, stores nothing and runs no hook, and a changed mode or path alone counts as a change; create and rebuild store the digest and a failed build leaves the old one.
- `daemon` and `client`: the plan route and its status codes; `drop_data` on rebuild; the unchanged flag on the secrets stream.
- `cmd/hvm`: apply against a fake client: the printed plan in each shape, `--dry-run` exiting 0 with and without changes, the refusal without `--drop-data` running nothing, the steps in order with `apply: STEP` lines, the stopped-at line and exit 1 after a failing step, `--no-start`, and the secrets stripped of values in the plan request; `rebuild --drop-data`; `secrets` printing `unchanged`.
- Smoke checks 60 onwards, as the Goal lists them.

## Documentation

README: an apply section after create, with the plan's shape, the flags and the three limitations, the lock gap between steps, the double pack, and apply not noticing an hvmd upgrade, which still takes `hvm rebuild`; the `--drop-data` paragraph in the rebuild section, naming `restore` from an earlier snapshot as the way back; `context_digest` in the inspect fields. `docs/SMOKE-CHECKS.md` appended. `skills/hvm/`: `hvm apply` becomes the workflow's first command after the files, with `create`, `rebuild`, `resize` and `secrets` kept in the quick reference, and the plan's lines and the `apply stopped at` line in the reference. `docs/ROADMAP.md`: 7b done, 7c next.

## Execution

One plan, one branch `phase7b-apply` off `main`, fast-forward merged. No tag until asked.
