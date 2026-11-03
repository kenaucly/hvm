# HVM phase 7g: data-disk hook, image environment, host DNS default

Date: 2026-11-03. Status: approved by Dmitry in conversation; the plan follows.

## Goal

Remove the boilerplate that a team driving HVM through an agent carries in
its `hvm.yaml` files, taking only the asks that close a gap in what shipped.
Three features: a hook that runs once per data disk, so the setup of what
lives on `/home` stops hiding behind `[ -x ~/.local/bin/poetry ] ||` guards
and rerunning at every rebuild; the Dockerfile's `ENV` and `WORKDIR`
honoured by hooks, `hvm exec` and login shells, with `env` and `workdir`
keys in `hvm.yaml` layered over them as no-build settings, so a hook can
say `poetry` and an exec can drop `--workdir`; and a DNS default set on
hvmd by the host's administrator, so a host behind corporate resolvers
needs no `dns` line in every YAML. The second rides on a bump to protocol
10, which carries the environment to the guest at every start.

## Decisions carried in

- The data-disk hook is tied to the disk's creation, not to its presence.
  hvmd sets the pending flag where it seeds a data disk and nowhere else,
  so a disk that exists before this phase never runs the hook, and adding
  the hook to the YAML of a workspace with a disk plans a hooks change and
  nothing more. `hvm rebuild --drop-data` with a `data` key put back is the
  way to run it again.
- The environment goes over the wire rather than being baked into the
  image, at the price of protocol 10 and one rebuild of every workspace.
  hvmd then knows the values, `hvm inspect` shows them, `hvm apply` plans
  the YAML's as `env` and `workdir` without a build, and a snapshot or
  restore cannot carry a stale baked file.
- `WORKDIR` reaches hooks and `hvm exec` only. `hvm ssh` lands in the home
  directory as any ssh login does; a profile.d `cd` would surprise editors
  and tools that run commands over ssh in the home directory.
- `$NAME` in a YAML `env` value expands in the agent when the file is
  written, against the default user's base environment and the image's
  entries, so a single literal file serves exec sessions and login shells
  alike. Image entries are never expanded again: Docker expanded them at
  build time and a literal `$` in one must survive.
- The DNS default is filled by hvmd, not by the CLI, so the daemon can
  tell an absent list from an explicit `1.1.1.1`. A row always stores
  concrete resolvers; a changed flag shows as a planned `dns` change at
  the next `hvm apply` of every workspace whose YAML names none.
- Three asks are answered without a feature: the duplicated git identity
  and `glab auth login` commands belong in a script in the build context
  that both hooks call; verified `known_hosts` lines reach the guest
  through a secret with a `file` source and a `path`, which 7a shipped; a
  checkout that matches the laptop is the README's rsync recipe through
  `hvm ssh-config`.

## Data-disk hook (`spec`, `api`, `store`, `manager`)

`hooks` gains `on_data_create`, a list of shell commands under the same
limits as the other three, 64 commands of at most 4096 bytes, non-empty,
and under the shared `timeout`. `api.Hooks` gains `OnDataCreate` with the
YAML and JSON name `on_data_create`, counted by `IsZero`, and `spec`
validates the lists in the order `on_create`, `on_data_create`, `on_start`,
`on_secrets`. A YAML that names the hook without a `data` key fails with
`hooks.on_data_create: needs a data disk`.

`workspaces` and `snapshots` gain `data_create_pending`, an integer
defaulting to 0, in migration 12. `store.Workspace` and `store.Snapshot`
carry it as `DataCreatePending`, `SpecUpdate` as `DataCreatePending *bool`
with nil leaving the column alone, as `CreatePending` is handled, and
`SetDataCreatePending` sets it alone.

hvmd sets the flag at every place it seeds a data disk, which is where
`makeDataDisk` runs: `Create` when the spec has a `data` key, beside the
`CreatePending: true` it records today; `Rebuild` when `planUpdate`
reports `seed`, which is a spec that gains a disk, and when the row has a
disk whose `data.ext4` is missing and the rebuild recreates it. A rebuild
that keeps the disk, a resize, an apply that changes hooks, a snapshot
take and a `--drop-data` rebuild leave it as it is; the last has no `data`
key and so no such hook. A failed build keeps the flag as it was. A
snapshot copies the row's flag at take, `Clone` copies the snapshot's to
the new row, and `Restore` takes the snapshot's with the disks, as it does
`create_pending`. Amended in 7h: a `--drop-data` rebuild writes the flag
false in the spec update that removes the disk, so a drop while the hook
is pending leaves no pending data hook on a workspace without a data
disk.

`runHooks` runs a pending `on_create`, clears `create_pending`, runs a
pending `on_data_create`, clears `data_create_pending`, and then, unless
the start resumed, `on_start`; the data hook runs on a resume as
`on_create` does, since a pending hook is unfinished work. It runs through
`runHook` as the others: as the default user, in the working directory the
next section defines, with `HVM_HOOK=on_data_create`, marker lines
`hvm: on_data_create <i>/<n>: <cmd>`, and the same failure, timeout and
interrupt wording, `on_data_create 2/3 failed: exit status 1; workspace is
running`. A failure leaves the flag set for the next start. A pending flag
whose list has since been emptied clears at the next start without
running anything, as `on_create` does. The agent needs no change for the
hook: it sees one more hook name. Amended in 7g: the agent refuses a hook
name it does not know, `hook "NAME": unknown name`, so its check gains
`on_data_create` and the agent does change for the hook; an agent of
protocol 9 would refuse it, which protocol 10's rebuild covers.

`api.Workspace` gains `data_create_pending`. `Plan` treats the flag as it
treats `create_pending`: a running workspace with either set plans
`stop` with the reason `on_create pending` or `on_data_create pending`,
`on_create` named when both are set, and a `start`; a suspended workspace
with either set plans the stop and start as it does today for
`create_pending`. The CLI prints the reason as it prints the others.

## Image environment and working directory (`image`, `manager`, `store`, `agent/wire`, `agent`)

### Reading the image

After the user's Dockerfile builds, `image.Build` reads the image's
configuration with one `docker image inspect --format '{{json .Config}}'`
in place of the `{{.Config.User}}` inspect, and decodes `User`, `Env` and
`WorkingDir`. `Env` is the list of `NAME=value` strings as Docker stores
them, already expanded at build time, in the image's order; `WorkingDir`
is the absolute path Docker resolved, "" when the Dockerfile set none. A
list over 64 KiB in all fails the build with `image env is over 64 KiB`.
`Build` returns both beside the default user and the family, and `Create`
and `Rebuild` store them on the row as `image_env`, a JSON list, and
`image_workdir`, both replaced at every build and kept by a failed one.

### The YAML keys

`hvm.yaml` gains two top-level keys. `env` is a map from name to string:
at most 64 entries, a name matching `[A-Za-z_][A-Za-z0-9_]*`, a value of at
most 4096 bytes; `HOME`, `USER`, `HVM_WORKSPACE`, `HVM_HOOK`,
`SSH_AUTH_SOCK` and `SSH_AUTH_SOCK_FORWARDED` are reserved, since the agent
owns them, while `PATH`, `LANG` and `TERM` are allowed. `workdir` is an
absolute path or one starting with `~/`, cleaned, at most 4096 bytes, with
no NUL. The errors: `env.NAME: name must match [A-Za-z_][A-Za-z0-9_]*`,
`env.HOME: name is reserved`, `env.X: value is longer than 4096 bytes`,
`env: 65 entries is over the limit of 64`, `workdir: must be an absolute
path or start with ~/`. `api.CreateSpec` carries them as `env`, a map, and
`workdir`; hvmd validates them through `spec` as it does the rest.
Amended in 7g: a `workdir` is never cleaned but accepted only when it is
already clean, an absolute path as `filepath.Clean` leaves it, `~/` alone
naming the home, or `~/` and a clean relative path, so `~/..`, `~//a` and
`~/.` are refused with the `workdir` error above.

Both are no-build settings. The row stores them as `env`, a JSON object,
and `workdir`; `SpecUpdate` carries them; `Resize`, which `hvm resize` and the apply step call,
write them with `dns` and `hooks`; `Plan`'s no-build change list gains
`env` and `workdir` after `hooks`, and `hvm apply` prints them as it prints
the others. A snapshot copies them at take, `Clone` copies them to the new
row and `Restore` takes the snapshot's, following `hooks`, since the
snapshot recorded the spec the workspace had. `api.Workspace` reports
`env`, `workdir`, `image_env` and `image_workdir`.

### Protocol 10

`wire.Protocol` becomes 10. `Setup` gains `ImageEnv []string`, the image's
list; `Env []string`, the YAML's entries as `NAME=value` in name order; and
`Workdir string`, the YAML's when set, else the image's, else "". hvmd
sends them at every start, boot and resume alike, in the `Setup` that
carries the mounts, the secrets and the identity. Every pre-existing
workspace plans `agent outdated` at its next `hvm apply` and is refused at
start until rebuilt, as 7d defined; the smoke checks' `agent_protocol`
becomes 10. Amended in 7h: hvmd measures this `Setup` as the wire encodes
it before `hvm secrets`, `hvm create`, `hvm rebuild` or `hvm resize`
stores secrets or environment and refuses one over the 2 MiB payload with
`secrets and environment do not fit the setup frame of 2 MiB`, create and
rebuild after the build, so the README's frame limitation is gone.

### What the agent does at Setup

The agent writes `/etc/hvm/env` and `/etc/hvm/workdir` at every `Setup`,
root-owned, directory 0755 and files 0644, since the values are image
configuration and not secrets, through `storage.WriteFile` as it writes the
identity files. `/etc/hvm/env` holds one `EnvLine` per entry of the merged
list: the image's entries in order, then the YAML's entries in name order,
a YAML name already present replacing the image's entry in place and a
new one appended. Before a YAML value is written, `$NAME` and `${NAME}` in
it expand, as `os.Expand` does, against the environment built so far: the
agent's base for the default user, `PATH` as the agent's constant, `HOME`,
`USER`, `LANG` and `HVM_WORKSPACE`, then the image's entries, then the
YAML entries written before it in name order; an unknown name expands to
"". A `~` in a value is kept as it is, `$HOME` being the way to name the
home. Image entries are written as they are. Amended in 7g: the agent
skips, logging one `image env entry skipped` warning each, an image entry
without `=`, one whose name does not match `[A-Za-z_][A-Za-z0-9_]*`, which
Docker's `ENV` accepts as in `ENV foo.bar=1`, and one naming `HOME`,
`USER`, `HVM_WORKSPACE`, `HVM_HOOK`, `SSH_AUTH_SOCK` or
`SSH_AUTH_SOCK_FORWARDED`; `PATH`, `LANG` and `TERM` stay allowed, as for
the YAML. `/etc/hvm/workdir` holds the
`Workdir` and a newline. An empty merged list removes `/etc/hvm/env`, an
empty `Workdir` removes `/etc/hvm/workdir`, and a write failure fails the
`Setup` with `env file: <error>` or `workdir file: <error>`, so a start
reports it as it reports a failed identity write.

The provisioning layer gains `hvm-env.sh` in `/etc/profile.d`, sorted
before `hvm-secrets.sh`, which sources `/etc/hvm/env` when it is readable,
so a login shell gets the image's and the YAML's variables and an exported
secret still wins. A login shell's `PATH` therefore becomes the image's
when the image sets one.

### What the agent does at exec

Every exec, hooks included, builds its environment in this order, a later
entry replacing an earlier one of the same name: the agent's base for the
request's user, `PATH` as the agent's constant, `HOME`, `USER`, `LANG` and
`HVM_WORKSPACE`; the entries of `/etc/hvm/env`, read with `ParseEnvFile`
at every exec as `/run/hvm/env` is, a missing file meaning none; the
exported secrets; then `HVM_HOOK` for a hook and `TERM` for a pty. A bare
argv0 is looked up along the resulting `PATH`, not the agent's constant,
so `poetry` resolves through `~/.local/bin` when the YAML adds it; the
first executable regular file wins as today.

The working directory is `--workdir` when the request gives one, which
must exist as today; else the content of `/etc/hvm/workdir`, `~/` resolved
against the request's user's home, when it exists and is a directory; else
the user's home when that is a directory; else `/`. A configured directory
that does not exist falls back to the home silently except for a warning
in the agent's log, so a `WORKDIR` that an `on_data_create` clone creates
does not fail the hooks that run before it. `hvm exec --workdir` keeps its
meaning; its help says `default the configured workdir, else the user's
home`.

## DNS default (`cmd/hvmd`, `manager`, `spec`, `cmd/hvm`)

hvmd gains `--default-dns IPS`, a comma-separated list of IP addresses with
the default `1.1.1.1`, parsed and validated at startup with the other
flags, `--default-dns: must be a comma-separated list of IP addresses, got
"x"` refusing an empty item or a non-address. `manager.Config` carries it
as `DefaultDNS`.

`spec.ApplyDefaults` no longer fills `network.dns`, and `Validate` accepts
an empty list, still checking every item is an address. The CLI sends the
YAML's list as written, empty when absent. hvmd fills its default after
`ApplyDefaults` wherever a spec enters it: `specFromCreate` for a create,
`planUpdate` for a rebuild, `Resize` and `Plan`. A row therefore always
stores concrete resolvers, `storage.Finalize` and the agent's identity
files never see an empty list, and `Plan` compares the spec's resolved list
with the row's, so a changed flag plans `dns` on every workspace whose YAML
names none and leaves a YAML with an explicit list alone. An older CLI
that still sends `1.1.1.1` works against the new hvmd; a new CLI against an
older hvmd works too, since that hvmd's `ApplyDefaults` fills `1.1.1.1`
for an empty list. `examples/ubuntu/hvm.yaml` keeps no `dns` line, and
`scripts/install-release.sh` and `install.sh` leave the flag unset.

## Error handling

- `spec` errors are listed with the others, lower-case, no parentheses:
  the hook without a data disk, the `env` and `workdir` refusals above.
- `image`: `read image config: <error>` when the inspect or its decoding
  fails, `image env is over 64 KiB`.
- `agent`: `Setup` fails on `env file: <error>` and `workdir file: <error>`;
  an exec never fails on the configured workdir, only on `--workdir`.
- hvmd: a bad `--default-dns` fails startup as other flags do.
- Nothing changes in how a hook failure, timeout or interrupt is reported;
  `on_data_create` takes the wording of `on_create` with its own name.

## Security notes

- `/etc/hvm/env` is world-readable inside the guest and `hvm inspect`
  prints `env` and `image_env` to the owner: a value that must stay
  private belongs in `secrets`, never in `env`. The README says so.
- Expansion reads the base environment and the image's entries only; a
  secret's value never enters a YAML `env` value.
- `env` cannot set the names the agent owns, so a YAML cannot redirect
  `HOME` or `SSH_AUTH_SOCK` of a hook. `PATH` is allowed on purpose and
  bounds nothing new: the YAML already runs arbitrary commands as the user.
- The image's `Env` is trusted as the Dockerfile is: the owner wrote it.
- The DNS default is the host administrator's setting; a user cannot read
  it other than through the resolvers a workspace gets.

## Testing

Unit tests, no root, KVM or Docker, all paths under `t.TempDir()`:

- `spec`: `on_data_create` with and without `data`, its limits, `env` and
  `workdir` acceptance and every refusal above, `ApplyDefaults` leaving DNS
  empty and `Validate` accepting it.
- `image`: the `{{json .Config}}` output decoded for user, env and workdir
  through `run.Fake`, an empty `Env`, the 64 KiB refusal, the user still
  resolved from a numeric uid.
- `store`: migration 12 on a schema-11 file, round trips of the five new
  columns on both tables, `DataCreatePending` nil and set in `UpdateSpec`.
- `manager`, with `guesttest`: the flag set at create with data, at a
  rebuild that gains a disk and at one that recreates a missing
  `data.ext4`, left alone by a rebuild that keeps the disk, a resize and a
  failed build; the hook order on a boot and on a resume; the flag kept by
  a failed `on_data_create` and cleared by an emptied list; snapshot, clone
  and restore carrying it; `Plan`'s stop reasons with one and both flags;
  `image_env` and `image_workdir` stored at create and rebuild; `env` and
  `workdir` planned, applied by `Resize`, carried by snapshots; the `Setup`
  the fake agent receives, with the YAML's entries in name order and the
  workdir precedence; the DNS default filled at create, rebuild, resize and
  plan, and `dns` planned after a changed `DefaultDNS`.
- `agent`: the merged file with replacement in place and appending, the
  expansion cases, `$HOME`, `${PATH}`, an unknown name, a literal `$` in
  an image entry kept, the files removed when empty, the write failure;
  an exec's environment order with a file entry, a secret and `HVM_HOOK`
  of the same name, argv0 looked up along the file's `PATH`, the workdir
  rule with `~/`, a missing configured directory falling back with the
  warning, `--workdir` missing still an error.
- `cmd/hvmd`: `--default-dns` parsing and refusals.
- `cmd/hvm`: the plan output with `env`, `workdir` and the new stop
  reason; `hvm exec` help; `inspect` printing the new fields.
- `scripts`: unchanged unless the unit changes.

## Documentation

README: the Workspace files section lists `env`, `workdir` and
`hooks.on_data_create`; the Data disk section says when the hook runs and
that an existing disk never runs it; the Hooks section gets the hook, the
hook order and the pending rule, with the example YAML and a transcript;
the Start, exec and ssh section explains the environment order, the
working directory rule, the `~/.local/bin` pattern, that a login shell's
PATH is the image's, and that `hvm ssh` lands in the home directory; the
Apply section's no-build list gains `env` and `workdir` and its reason
list `on_data_create pending`; the Secrets section gets a one-line
`known_hosts` example, a `file` source with a `path`; the install and
Requirements text names `--default-dns` and says the default is the
host's; the known limitations gain `hvm ssh` and the working directory,
a literal `$` in a YAML `env` value, and that `ENV` and `WORKDIR` changes
need a rebuild; the security paragraph says `env` is not for secrets.
CLAUDE.md's start and guest-session paragraphs name the environment files
and protocol 10. `docs/INSTALL.md` documents the flag. `skills/hvm/SKILL.md`
and `reference.md` follow: the keys, the hook, the reasons, the errors and
the "a secret never goes in env" rule. The 7a spec gets `Amended in 7g:`
sentences on the hook order and the new hook; the 7b spec on `env` and
`workdir` as no-build settings and on the DNS default no longer filled by
the CLI; the 6a spec, which defines the identity files, on the
two new files the agent writes. The roadmap gets the 7g row before 7f and
a section with the scope, the asks answered without a feature and what is
deferred. Smoke checks are appended from 89: the data hook running at the
first start and silent after a rebuild, `data_create_pending` kept by a
failure and `hvm apply` planning the stop, the image's `ENV PATH` and
`WORKDIR` seen by a hook and by `hvm exec`, a YAML `env` and `workdir`
applied by `hvm apply` without a build and seen by `hvm exec` and a login
shell, `hvm ssh` landing in the home directory, the host default DNS in
the guest's `resolv.conf` with a restarted hvmd, and `hvm inspect` showing
`"agent_protocol": 10`.

## Execution

Branch `phase7g-data-hook-env-dns` off `main` in the main checkout, one
plan, subagent-driven as 7a to 7e were; no tag until Dmitry asks.

## Out of scope

- A per-command trigger list or `on_secrets` at the first boot: a script
  in the build context called from both hooks covers it.
- A `known_hosts` key: a `file` secret with a `path` covers it.
- A `source` key or `hvm sync`: the rsync recipe covers it; `hvm cp` stays
  deferred.
- A per-user secrets file under `~/.config/hvm/secrets/`, a candidate for
  7f's CLI work.
- `WORKDIR` for `hvm ssh`, and `env` or `workdir` per hook.
- `dns: host`: the host's resolver is often a loopback stub the guest
  cannot reach; the daemon's default covers the corporate case.
- 7f: `hvm validate`, `hvm init`, presets, a Dockerfile lint, the laptop's
  agent relayed into `hvm exec` and hooks, one lock across every `hvm
  apply` step, and the 7d review minors.
