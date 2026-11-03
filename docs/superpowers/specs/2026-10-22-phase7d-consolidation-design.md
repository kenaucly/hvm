# HVM phase 7d: consolidation after 7c, ssh mounts, build-only secrets, hook timeout

Date: 2026-10-22. Status: approved by Dmitry in conversation; the plan follows.

## Goal

Close the items the 7a, 7b and 7c reviews deferred, with one design change
at the centre: a Dockerfile that mounts a secret no longer rebuilds every
stage, only the stages that mount one and the stages that depend on them.
Around it: a retry of `hvm secrets` after a failed delivery redelivers; a
rebuild removes an orphan data disk; the Dockerfile scan reads quoted mount
values the way BuildKit does; a value left on disk after a build fails the
build; `hvm secrets --check` never needs hvmd; a remote Ctrl-C exits 130;
rebuild and restore write their row in one statement; hvmd records the
agent protocol a workspace was built with and `hvm apply` plans a rebuild
when it is outdated. Three small features ride on the same code: ssh mounts
in the build fed from a secret holding a key, build-only secrets that never
reach the store or the guest, and a timeout for hook commands.

## Decisions carried in

- The cache rule is a closure. 7c shipped `--no-cache` for the whole user
  build after a host check showed that `--no-cache-filter` on the mounting
  stage alone serves the final stage's `COPY --from` of it from the cache
  once a second value exists. Probes on 2026-10-22 with a 12, 12, 20, 12,
  20, 12 sequence of values: the filter on the mounting stage alone returns
  20 from the fourth build on; the filter on the mounting stage and on the
  stage that copies from it returns the right value every time, as does
  `--no-cache`. A `FROM` child of the mounting stage, a `--mount=type=bind,
  from=` of it and a `COPY --from=0` by index all returned the right value
  after one prior build; they join the closure anyway, since a filtered
  stage never consults the cache and the cost is a rerun of stages that
  depend on a secret in any case.
- Every reference the scan cannot resolve fails closed to `--no-cache`,
  as 7c's backstop does for an unreadable secret mount.
- A failed delivery or `on_secrets` hook is recorded on the row, not
  inferred from the values, so a retry with the same values redelivers.
- The agent protocol is recorded per row at create and rebuild, and a start
  that refuses an old agent records the protocol the agent announced, so a
  pre-7d row, which has none, plans nothing until it is seen.
- The double pack of the build context in `hvm apply` stays: Dmitry chose
  the two streamed passes over a temp file.
- Ssh mounts are fed from a secret's value, not from a relayed agent: the
  laptop's agent would need a channel into hvmd's build, which 7e's agent
  relay may provide later. BuildKit's `--ssh ID=PATH` takes a private key
  file, probed on this host; a file that is not a key fails the build at
  parse time even when nothing mounts it, so hvmd offers only the ids the
  Dockerfile mounts as ssh.
- A build-only secret leaves no value in hvmd: its share of the
  build-secrets digest is all hvmd keeps, and the CLI provides the value on
  every command that builds.
- A hook timeout applies per command, and absent means no limit, which is
  today's behaviour.

## Dockerfile scan (`image`)

`SecretMounts(dockerfile []byte) Mounts` returns
`Mounts{IDs, SSH, Stages []string; Unnamed bool}`.

- `IDs` are the secret mount ids as in 7c; `SSH` are the ids of
  `--mount=type=ssh` mounts, `default` for a mount with no `id=`, sorted and
  unique. Both kinds follow the same unquoting and alias rules.
- Unquoting follows BuildKit's flag extraction: every unescaped `"` and `'`
  in a `--mount=` flag word is removed, a backslash escaping the next byte;
  the 7c rule of one outer pair goes. Fields split on every Unicode space.
- `Stages` is the closure: the named stages that mount a secret or an ssh
  key, plus every stage that depends on one of those, transitively, through
  `FROM stage`, `COPY --from=stage` and a `from=stage` option on any
  `--mount=` of a `RUN`. A stage is referenced by its name, compared without
  case, or by its zero-based index. A reference that matches no stage is an
  image and is ignored. A reference the scan cannot resolve, one containing
  `$`, sets `Unnamed`. Amended in 7d: the `$` rule is relative to the
  closure: a reference containing `$` sets `Unnamed` only when some stage
  mounts a secret or an ssh key and the stage holding the reference is
  outside the closure once every resolvable reference has been followed,
  since only then could it hide a dependency on a filtered stage; a `$`
  inside the closure is harmless, and a Dockerfile without a mount returns
  the zero `Mounts`.
- `Unnamed` is set when the closure holds a stage without a name, an
  unresolvable reference, or a secret or ssh mount whose id cannot be read.
- Heredoc bodies and comment lines are skipped as in 7c; continuations are
  joined first.

`SecretsDigest(mounted []string, values map[string][]byte) string` is
unchanged; the mounted list hvmd and the CLI pass is `IDs` and `SSH`
together, sorted and unique, so a rotated deploy key plans a rebuild.

## Build (`image`, `manager`)

`BuildRequest` gets `NoCacheStages []string` back beside `NoCache bool`, and
gains `SSH []string`, the names among `Secrets` to offer as ssh keys. `Build`
appends, after the `--secret` flags and before the context dir: `--ssh
NAME=FILE` for each name in `SSH` that has a secret, in `SSH` order, `FILE`
being the same 0600 file written for `--secret`; then `--no-cache` when
`NoCache` is set, else `--no-cache-filter=STAGE` for each stage in
`NoCacheStages` in order. The provisioning build is unchanged.

The deferred removal of the secrets directory reports its error: when the
build succeeded and the removal failed, `Build` returns `remove build
secrets: <error>` and the caller treats the build as failed, since a value
left on disk is worse than a lost image; when the build failed, the
removal's error is joined to the build's.

`manager.build` sets `NoCache: mounts.Unnamed`, `NoCacheStages:
mounts.Stages`, `SSH: mounts.SSH`, and computes the digest over `IDs` and
`SSH`. Build-only secrets are in `Secrets` like the others.

## Secrets (`spec`, `api`, `manager`, `store`)

- `spec.Secret` gains `BuildOnly bool` under the key `build_only`;
  `api.Secret` gains `BuildOnly bool` with the tag `build_only,omitempty`.
  `build_only: true` together with `export: true`, `path`, `owner` or
  `mode` is a spec error: `secrets[i]: build_only takes no export, path,
  owner or mode`. Amended in 7d: `ssh_key` joined the refused keys, since a
  build-only value never reaches the guest whose keyring the flag feeds,
  and the message reads `secrets[i]: build_only takes no export, path,
  owner, mode or ssh_key`.
- hvmd never stores a build-only secret: `secretRows` leaves it out of the
  rows written to `secrets`, so it is not delivered, not snapshotted and not
  reported by `GET`. `Create`, `Rebuild` and `build` receive the full list
  and pass it to the build.
- `SetSecrets` and `hvm secrets` ignore build-only entries: the CLI leaves
  them out of the list it sends, and the plan's `secrets: N declared` counts
  the others. `hvm secrets --check` reports every entry, build-only ones
  included.
- A build-only secret that does not resolve fails the command like any
  other, or is skipped when optional; `hvm apply` with a mounted optional
  build-only secret skipped sends the digest of the others, as 7c does.
- Migration 10 adds `secrets_pending INTEGER NOT NULL DEFAULT 0` to
  `workspaces`; `store.Workspace.SecretsPending bool` and
  `Store.SetSecretsPending(ctx, id, pending)`. Amended in 7d: the migration
  shipped as 11, since 7e took 10, as the `Amended in 7e:` sentence of
  "Documentation" says; every "Migration 10" and "migration 10" of this
  spec's 7d sections means 11. `SetSecrets` on a running
  workspace sets it after `ReplaceSecrets` and before `deliver`, and clears
  it after both the delivery and the `on_secrets` hook succeeded. Amended
  in 7d: `SetSecrets` sets the flag before `ReplaceSecrets`, not after, so
  a failed write of the rows leaves the flag set over the old rows and the
  next call redelivers them, while a flag set after a successful replace
  could be lost if its own write failed. While it
  is set, equal values no longer return unchanged: the delivery and the
  hook run again and the CLI prints the lines of a change. A start does not
  clear it, since `Setup` writes the secrets but runs no `on_secrets`. The
  flag is not copied to snapshots. `api.Workspace` does not carry it.
  Amended in 7h: the flag means a delivery whose `on_secrets` has still to
  succeed, and a start whose other hooks succeeded runs `on_secrets` for a
  set flag, on a boot or a resume, and clears it, so a rebuild, which
  leaves the flag, is followed by one run of the hook at its start, a
  fixed `on_secrets` runs at the first apply's start and `updated` for an
  equal set on a stopped workspace means the next start runs it.

## Hooks (`spec`, `api`, `manager`)

`api.Hooks` gains `Timeout string` with the tags `timeout,omitempty` and
`timeout`, a Go duration string; `spec` parses it with `time.ParseDuration`
and refuses zero or negative: `hooks.timeout: must be a positive duration
such as 10m`. It travels in the hooks JSON on the row and in snapshots, so
no column is added, and `hvm inspect` shows it with the hooks. `runHook`
runs each command under a context with that timeout when set; when it
expires, the exec connection is closed, which terminates the command in the
guest, and the hook fails with `<hook> <i>/<n>: timed out after <timeout>`
wrapping a `*HookError` with `Code` 0 and `TimedOut` true, so the start or
secrets command fails as a failed hook does today: the workspace stays
running and `on_create` stays pending. A change of the timeout is a hooks
change for `hvm resize`, `hvm rebuild` and `hvm apply`.

## Rebuild and restore (`manager`, `store`)

- `Rebuild` on a row without a data disk removes a `data.ext4` found in
  the workspace directory before the build, logging `removed orphan data
  disk` with the workspace id; a removal error fails the rebuild as
  `remove orphan data disk: <error>`. `Plan` is unchanged: an orphan is
  invisible to the row.
- `store.SpecUpdate` gains `CreatePending *bool`; `UpdateSpec` writes it
  when non-nil in the same statement. `Rebuild` sets it to true and
  `Restore` to the snapshot's value in their single `UpdateSpec`, and the
  separate `SetCreatePending` calls there go; `runHooks` keeps its own
  `SetCreatePending(false)`. Amended in 7d: `Restore`'s single
  `UpdateSpec` is the reserving write before the disk copy, so a failed
  copy's write-back also restores the row's own `create_pending`, which the
  separate `SetCreatePending` after the copy used to leave untouched.

## Agent protocol (`store`, `manager`, `api`)

Migration 10 also adds `agent_protocol INTEGER NOT NULL DEFAULT 0` to
`workspaces` and `snapshots`. `store.Workspace`, `store.Snapshot` and
`store.SpecUpdate` gain `AgentProtocol int`, written and read beside the
digests. `Create` and `Rebuild` store `wire.Protocol` after a successful
build; a failed build leaves the old value. `TakeSnapshot`, `Clone` and
`Restore` carry it. `Start` records the protocol a refused agent announced:
when the probe returns a `*guest.ProtocolError`, the row's `AgentProtocol`
is set to its `Protocol` before the error is returned. `api.Workspace` gains
`AgentProtocol int` with the tag `agent_protocol`, so `hvm inspect` shows
it; `api.Snapshot` does not. Amended in 7h: `store.SpecUpdate.AgentProtocol`
is a `*int`, nil leaving the column and a pointer writing it, zero
included, and `SetSecrets` records the protocol of an agent that refuses a
delivery as `Start` does, so the next plan gives `rebuild: agent outdated`
without a stop and a refused start.

`Plan` gains the reason `agent outdated` after `image unknown` and before
`build context changed`: `case w.AgentProtocol != 0 && w.AgentProtocol !=
wire.Protocol`. A row at 0 plans nothing on that account; such a row is
either pre-7b, which `image unknown` already rebuilds, or a 7b or 7c row
that a start has not refused yet.

## CLI (`cmd/hvm`)

- `hvm secrets --check` runs before the endpoint is resolved, as `context`
  and `dial-stdio` do in `main`, so an unknown `--context` or a bad
  `$HVM_CONTEXT` does not stop it; it still reads `hvm.yaml` and the secrets
  file relative to the YAML and still exits 1 when a required secret does
  not resolve.
- `hvm apply` and `hvm secrets` decide between 130 and the stream's error
  with the `interrupted` helper `hvm exec` uses, so a Ctrl-C that tears the
  tunnel down before the context is cancelled exits 130.
- `hvm apply` computes the digest over `IDs` and `SSH` and leaves build-only
  secrets out of the `secrets` step's list. The `build.dockerfile` read of
  7c stays; the pack's own read is the double pack Dmitry kept.

## Error handling

| Condition | Where | Message |
| --- | --- | --- |
| secrets dir not removed after a successful build | hvmd, create or rebuild | `build user image: remove build secrets: <error>` |
| ssh mount whose secret is not a private key | BuildKit, in the build output | `failed to parse NAME: ssh: no key found`, the build fails as `build user image: ...` |
| ssh mount `required=true` with no secret of that id | BuildKit, in the build output | `unset ssh forward key NAME` |
| `build_only` with export, path, owner or mode | CLI, spec load | `secrets[i]: build_only takes no export, path, owner or mode`. Amended in 7d: with `ssh_key` too, `secrets[i]: build_only takes no export, path, owner, mode or ssh_key` |
| `hooks.timeout` zero, negative or unparsable | CLI, spec load | `hooks.timeout: must be a positive duration such as 10m` |
| hook command past the timeout | hvmd, start or secrets stream | `hvm: on_create 1/1: timed out after 10m`, exit 1, workspace running |
| orphan data disk not removable | hvmd, rebuild | `remove orphan data disk: <error>` |
| `hvm secrets --check` with an unknown context | CLI | no error; the table prints |

## Security notes

- The closure rule is sound by construction: a filtered stage never
  consults the cache, and every stage that could receive a filtered stage's
  output is filtered. Stages outside the closure share the cache as before,
  which is the point. The probes above are the evidence; the 7c spec's
  per-stage sentences carry an amendment pointing here.
- An ssh key offered to the build is a secret value like any other: on disk
  as a 0600 root-only file for the build's duration, in BuildKit's agent for
  the mounting step, never in a layer unless the Dockerfile copies it. A
  build-only key never rests in hvmd's store or the guest.
- A build-only secret still crosses the wire on create and rebuild and sits
  in hvmd's memory for the build; the plan route carries only the digest.
- Recording the agent protocol tells a workspace's owner what hvmd knows
  already from the first start; it leaks nothing new.

## Testing

Unit tests, no root, KVM or Docker, all paths under `t.TempDir()`:

- `image`: closure through `FROM`, `COPY --from` by name and by index, a
  `from=` mount option, transitive chains, an image reference ignored, a
  `$ARG` reference setting `Unnamed`, an unnamed stage in the closure;
  BuildKit-style unquoting including quotes spanning pairs and an escaped
  quote; Unicode space separators; ssh mount ids with and without `id=`;
  `Build`'s `--ssh` flags only for mounted names and the removal error.
- `spec`: `build_only` conflicts, `hooks.timeout` parse and refusals.
- `store`: migration 10 on a schema-9 file, round trips of
  `secrets_pending`, `agent_protocol` on both tables, `CreatePending` in
  `UpdateSpec`.
- `manager`: build-only secrets reach the build and never the rows or the
  guest `Setup`; `SetSecrets` with the flag set redelivers equal values and
  clears the flag only after the hook; a failed hook leaves it set; the
  orphan disk removed on rebuild and left alone when the row has a disk;
  `Rebuild` and `Restore` writing one statement; the protocol stored at
  create and rebuild, kept on a failed build, carried through snapshot,
  clone and restore, recorded by a refused start; `Plan`'s `agent outdated`
  case and the 0 rule; the hook timeout through the fake guest.
- `cmd/hvm`: `--check` with an unknown context; the 130 decision when the
  tunnel error arrives before the cancellation; the digest over ssh ids;
  build-only entries left out of the secrets step.

Smoke checks, appended, run on `demo` only:

- A Dockerfile with a named final stage and a builder stage that neither
  mounts a secret nor copies from one: the builder stage prints `CACHED` on
  a rebuild while the mounting stage and the final stage run, and the
  12, 20, 12 rotation through `hvm apply` reads the right length each time.
- A `file:` secret holding a throwaway ed25519 key mounted as
  `--mount=type=ssh,id=DEPLOY_KEY`, with `ssh-add -l` in the step listing
  the key's fingerprint and the key absent from the image.
- A `build_only: true` secret mounted by the Dockerfile: absent from
  `/run/hvm/secrets` and from `hvm inspect`, a change planning `rebuild:
  build secret changed`, `hvm secrets` leaving it out of the count.
- `hooks: {timeout: 2s, on_start: [sleep 30]}`: `hvm start` fails with the
  timed-out line, exit 1, the workspace running.
- An `on_secrets` hook of `test -f /tmp/ok`: the first `hvm secrets` fails,
  `hvm exec demo -- touch /tmp/ok`, the same `hvm secrets` again delivers
  and runs the hook instead of printing unchanged.
- An orphan `data.ext4` placed in the workspace directory as root before a
  rebuild without `data`: the rebuild logs its removal and the file is gone.
- `hvm --context nosuch secrets --check -f hvm.yaml` prints the table and
  exits 0.
- `hvm inspect demo` shows `agent_protocol` 8, and a Dockerfile mounting
  `--mount="type=secret,id=GITHUB_TOKEN"` with quotes behaves as the
  unquoted form in check 69.

## Documentation

README: the build-secrets subsection states the closure rule in the user's
terms, with the named-stage pattern now keeping unrelated stages cached
again, the ssh mount example with a `file:` key secret, `build_only`, and
the hook `timeout`; the secrets section documents `build_only`; the hooks
section documents `timeout`; the apply reason list gains `agent outdated`;
the known limitations drop the whole-build sentence and gain one on
build-only secrets resolving on every build. CLAUDE.md's create paragraph
states the closure rule and the ssh flag. `skills/hvm/SKILL.md` and
`reference.md` follow: the Dockerfile-secret row, a deploy-key row, a
build-only row, the timeout, the new reason, and the "plan never carries
values" wording. Both example Dockerfiles' commented block says unrelated
stages stay cached. `examples/ubuntu/hvm.yaml` shows `build_only` and
`timeout` commented out. The 7c spec gets `Amended in 7d:` sentences on the
whole-build rule and on the one-pair unquoting; the 7b spec on the
`unchanged` rule. The roadmap gets the 7d row and section, and rows and
sections for 7e, agent forwarding into exec and hooks with protocol 9 and
one lock across every apply step, and 7f, `hvm validate`, `hvm init`,
presets and a Dockerfile lint, each with its scope and why it waits.
Amended in 7e: 7e shipped before 7d as the in-guest ssh agent,
`2026-11-02-phase7e-in-guest-ssh-agent-design.md`, with protocol 9, and
has its roadmap row and section; the agent relay into `hvm exec` and hooks
and the one lock across every `hvm apply` step move to a later phase,
which gets their row when it is designed. 7d's migration becomes 11 and
its smoke checks 81 to 88, since 7e took migration 10 and checks 75 to
80, and the `agent_protocol` its last check shows is 9. 7d also closes
the items the 7e reviews set aside, listed in the roadmap's 7e section
under "Deferred to 7d from the 7e reviews"; its plan gains a task for them
when it is picked up.

## Execution

Branch `phase7d-consolidation` off `main` in the main checkout, one plan,
subagent-driven as 7a to 7c were; no tag until Dmitry asks.

## Out of scope

- 7e: agent forwarding into `hvm exec` and hooks, which needs an agent
  relay session in the wire protocol and a bump to protocol 9, and one lock
  held across every `hvm apply` step, which needs a lease or an apply route
  in hvmd. Amended in 7e: 7e shipped as the in-guest ssh agent, which
  gives `hvm exec` and hooks the keys the workspace holds; the relay and
  the apply lock move to a later phase, and 7d's migration becomes 11 and
  its smoke checks 81 to 88, since 7e took migration 10 and checks 75 to
  80.
- 7f: `hvm validate`, `hvm init`, presets and a Dockerfile lint, new CLI
  surface with its own design.
- The double pack of the build context in `hvm apply`.
- Hooks as another user or with a pty, `hvm cp`, persisted paths instead
  of a whole data mount, the Windows context client, the OpenAPI document.
