# HVM phase 7a: hooks and runtime extras

2026-10-21. The first of three phases cut from the feedback of AI agents that drove `hvm` to set up development workspaces (7b: `hvm apply`, 7c: build-time secrets). Builds on `2026-10-14-phase4b2-runtime-design.md` (secrets through `Setup`, `hvm secrets`), `2026-10-15-phase5a-snapshots-design.md` (resume, `Thaw`, the clock limitation), `2026-10-15-phase5b-labelled-snapshots-design.md` (a snapshot carries its source's spec and secrets) and `2026-10-16-phase6b-consolidation-design.md` (protocol 7). It records where it departs from the 4b-2 spec's out-of-scope list.

## Goal

Setup work that needs the data disk or the secrets has a home in `hvm.yaml`, so nobody writes systemd units with wait loops, and the questions "is setup finished?" and "did it fail?" are answered by `hvm start`'s exit status. Done when, on a KVM host with Docker: a workspace whose `hvm.yaml` declares an `on_create` hook that clones a repository with a secret written at `~/.ssh/id_ed25519` and installs its dependencies comes up with the clone in place after `hvm create` and `hvm start`, the hook's output having streamed through `hvm start`; a hook that exits 1 leaves the workspace running, `hvm start` exiting 1 with the failure named, and the next `hvm start` runs the hook again; `hvm secrets` on a running workspace runs the `on_secrets` hook after delivery; `hvm secrets --check` reports a missing source without a value on screen and without a request to hvmd; `date` in the guest is right after `hvm suspend` and `hvm start` on an arm64 host or an x86_64 host whose clocksource is not `tsc`; `hvm ssh demo -- -A` forwards the laptop's ssh agent; and a workspace built under 6b starts again after one `hvm rebuild`.

## Decisions carried in

Decided during design on 2026-10-21:

- **Hooks run in hvmd, not in the CLI.** `Start` runs them after the sshd probe, through the agent's existing exec path, and streams their output on the start route. The alternative, the CLI running them through `hvm exec` once start returns, would make hooks a client feature that an API caller never gets and cost one ssh session per command on a remote context.
- **A hook is a list of shell commands, not a script file.** Each entry runs as `/bin/sh -c COMMAND` in the guest; a longer setup belongs in a script the Dockerfile copies in, named by one entry.
- **A failed hook leaves the workspace running.** The user can ssh in and look, and a pending `on_create` is retried by the next start. Stopping the VM on failure would be cleaner and leave nothing to debug.
- **`on_create` is once per root disk.** It runs at the first start after `hvm create` and again after each `hvm rebuild`, since the root disk is fresh; a clone or a restore inherits whether its snapshot's source had run it.
- **Hooks are spec, not image.** They live in the workspace row beside DNS and change through `hvm resize` and `hvm rebuild`, with no build.
- **The protocol goes to 8.** The agent writes secrets to a chosen path and steps the clock on thaw, both of which an older agent would silently not do, so every workspace built under 7 or earlier needs one `hvm rebuild`, as 6b required.
- **The clock is stepped by the agent from a timestamp hvmd sends.** `ptp_kvm` and chrony in the guest would also do it, but need a module, a package and a unit in every image; one field in `Thaw` and one `clock_settime` do not.
- **A secret's `path` is a copy, not a move.** The canonical file under `/run/hvm/secrets` stays, so a Dockerfile symlink into it and the export to shells keep working; the copy is for programs that read a fixed path with a fixed owner, such as ssh.
- **`optional` means skipped, not empty.** A secret whose source does not resolve is left out of the set sent to hvmd, so the guest has no file and no variable for it; an empty value is still a value.
- **Three items from the feedback are documentation only.** Agent forwarding already works through `hvm ssh NAME -- -A`, since `hvm ssh` hands over to the system ssh and the `ProxyCommand` carries bytes; `systemctl enable` in a Dockerfile works once systemd is installed in that Dockerfile, or by the symlink the example shows; `rsync` and `scp` already reach the guest through `hvm ssh-config`. Each gets its sentence and smoke check. Amended in 7c: the agent is forwarded by default, by `hvm ssh`, `hvm forward` and the `hvm ssh-config` stanza, and `hvm ssh NAME -- -a` turns it off; hooks and `hvm exec` still get none; see 2026-10-22-phase7c-build-secrets-design.md. Amended in 7e: hooks and hvm exec get the in-guest agent for the keys the workspace holds under ssh_key, never the laptop's; see `2026-11-02-phase7e-in-guest-ssh-agent-design.md`.

Out of scope, discarded or deferred from the feedback: `hvm apply`, a dry run, a build-context digest, `hvm rebuild --drop-data` and the dropped-disk message (7b); build-time secrets (7c); persisted paths instead of a whole data mount, and a rebuild warning when the image changes files under the mount (a later phase); agent forwarding into `hvm exec` and hooks (relaying the agent socket over vsock); a hook timeout; hooks on a resume other than a pending `on_create`; hooks running as another user, in another directory or with a pty; a `services:` key or systemd before the user's Dockerfile; `hvm cp`; `hvm init` and presets; a Dockerfile lint. Amended in 7e: `hvm exec` and hooks get the workspace's own ssh agent, an in-memory keyring in `hvm-agent` for the secrets flagged `ssh_key`, while relaying the laptop's agent into them stays deferred; see 2026-11-02-phase7e-in-guest-ssh-agent-design.md.

## `hvm.yaml` (`spec`)

A `hooks` mapping with the optional keys `on_create`, `on_start` and `on_secrets`, each a list of strings; an unknown key is refused as everywhere. The type is `api.Hooks`, carrying both JSON and YAML tags, so `spec`, `store` and `manager` share it. A command is a non-empty string of at most 4096 bytes; a hook holds at most 64 of them; an empty list is the same as the key left out. The whole mapping may be left out. `ApplyDefaults` leaves hooks alone and `Validate` enforces the limits with the messages in the error table. Amended in 7g: the mapping gains `on_data_create`, a list under the same limits that runs once per data disk and is refused without a `data` key as `hooks.on_data_create: needs a data disk`; see 2026-11-03-phase7g-data-hook-env-dns-design.md.

```yaml
hooks:
  on_create:                    # once per root disk: after create and after each rebuild
    - git clone git@github.com:acme/app ~/app
    - cd ~/app && poetry install
  on_start:                     # after every boot, after on_create
    - ~/app/scripts/warm-cache
  on_secrets:                   # after hvm secrets delivers to a running workspace
    - git config --global user.name "$(cat /run/hvm/secrets/git_user_name)"
```

A `secrets` entry gains four keys beside `name`, `export` and its source:

- `optional: true`: a source that does not resolve skips the secret instead of failing the command. Default false.
- `path`: an absolute path in the guest, or one starting with `~/`, resolved against the owner's home by the agent, where a copy of the value is written at every `Setup`. The path must be clean, must not be `~` or `/` alone, and must not lie under `/run/hvm`, `/proc`, `/sys` or `/dev`. Without `path`, `owner` and `mode` are refused. Amended in 7a: `/var/lib/hvm`, where the agent keeps its record of the copies, is refused too, as `secrets[0].path: /var/lib/hvm/paths is inside /var/lib/hvm`, and so is a path holding a newline, as `secrets[0].path: must not contain a newline`, since the record lists one path per line. Amended in 7a: two entries may not give the same `path` for the same owner, refused as `secrets[1].path: duplicate of secrets[0]` by the CLI and by hvmd; the paths are compared as written, the part after `~` cleaned, a `~/` path together with its `owner` as written, an empty one being the default user, so `~/a` for two owners, or `~/a` and `/root/a`, do not collide, as the CLI cannot know the guest's homes, while an absolute path is one file whoever owns it.
- `owner`: the guest user that owns the copy. Default the workspace's default user. Validated in the guest, not by the CLI.
- `mode`: the copy's permissions as three or four octal digits, `0600` by default; `0400` to `0777` inclusive, as the file must be readable by its owner.

```yaml
secrets:
  - name: git_ssh_key
    file: ~/.ssh/id_ed25519_work
    path: ~/.ssh/id_ed25519     # a copy for ssh, owned by the default user, 0600
  - name: CLAUDE_CODE_OAUTH_TOKEN
    export: true
    optional: true              # skipped when $CLAUDE_CODE_OAUTH_TOKEN is unset
```

`hvm.secrets.yaml` is unchanged: it supplies sources, never `optional`, `path`, `owner` or `mode`, which describe the guest side and belong to the shared file.

## Secret resolution (`secrets`, `cmd/hvm`)

`Resolve` takes the declarations as before. For a secret with `optional: true`, any failure of its source, an unset variable, an unreadable file, a failing or silent command, or no source at all with the variable named after the secret unset, drops the secret from the result and prints `secret NAME: not set, skipped` on stderr; a required secret fails as today. The result carries `Path`, `Owner` and `Mode` through to `api.Secret`.

`hvm secrets --check [-f hvm.yaml] [--secrets FILE]` resolves every declared secret on this machine exactly as `hvm create` would and prints one row per declaration, `NAME`, `SOURCE` and `STATUS`, through the existing table writer: the source as `env GITHUB_TOKEN`, `file /home/me/.npmrc` with the path as `Load` resolved it, `command` or `value`, and the status `ok`, `missing: <reason>` or `optional, missing: <reason>`, where the reason is the resolve error without the `secret NAME:` prefix. No value is printed and no request reaches hvmd; `--check` with a context set still runs locally. The exit status is 1 when a required secret is missing, else 0. `--check` is exclusive with the update it otherwise performs. Amended in 7a: `ok` says the source resolves, not that the value passes the size rules `hvm create` also applies. Amended in 7a: the usage line reads `secrets [-f hvm.yaml] [--secrets FILE] [--check]`.

## API (`api`), client (`client`) and store (`store`)

`api.CreateSpec` gains `Hooks Hooks` with `OnCreate`, `OnStart` and `OnSecrets []string`, marshalled as `hooks.on_create` and so on, omitted when empty. `api.Secret` and `api.SecretInfo` gain `Path`, `Owner` and `Mode string`, omitted when empty; `Mode` is the octal string as declared. `api.Workspace` gains `Hooks Hooks` and `CreatePending bool`.

`api.CreateEvent` is reused as the event type of every streamed route: the start route and the secrets route now stream it too, and its comment says so. `client.Start` and `client.SetSecrets` take a `log io.Writer` as `Create` does and return the final workspace or the error event's error; the CLI passes stdout.

Migration 7 adds to `workspaces` and to `snapshots` the columns `hooks TEXT NOT NULL DEFAULT ''`, the JSON of `api.Hooks` or empty for none, and `create_pending INTEGER NOT NULL DEFAULT 0`; and to `secrets` and `snapshot_secrets` the columns `path TEXT NOT NULL DEFAULT ''`, `owner TEXT NOT NULL DEFAULT ''` and `mode TEXT NOT NULL DEFAULT ''`. `store.SpecUpdate` gains `Hooks`; `store.Workspace` and `store.Snapshot` gain `Hooks` and `CreatePending`; `store.Secret` gains the three fields. `Create` inserts `create_pending` 1; `UpdateSpec` leaves it alone; a new `SetCreatePending(ctx, id, bool)` writes it. `TakeSnapshot` copies both new workspace columns and the secret columns into the snapshot rows; `Clone` and `Restore` copy them back.

## Wire protocol (`agent/wire`), `Protocol = 8`

`wire.Secret` gains `Path`, `Owner string` and `Mode uint32`, the mode parsed by hvmd from the stored octal string, 0 meaning the defaults. `wire.Thaw` gains `Now int64`, the host's `CLOCK_REALTIME` in Unix nanoseconds at the moment the request is built, 0 meaning no step. No new frame type: hooks ride `ExecRequest` as every exec does. The protocol constant goes to 8 and the agent refuses 7 and below with the existing message.

## The agent (`agent`, `cmd/hvm-agent`)

`WriteSecrets` gains the path copies, after the canonical files and the env file are in place, so a refused path leaves the tmpfs set complete and reports the error. For each secret with a `Path`: `~/` is replaced by the home directory of `Owner`, or of the default user when `Owner` is empty, from the guest's passwd file; the owner is resolved to uid and gid the way the default user is, an unknown one failing as `secret git_ssh_key: owner alice: unknown user`; missing parent directories are created with mode 0700 owned by that uid and gid; the file is written beside its target as a temporary file with the mode, chowned, fsynced and renamed into place, as the canonical files are. A `Path` that resolves under `/run/hvm` is refused as `secret NAME: path /run/hvm/secrets/x is inside /run/hvm`. The agent records every path it wrote, one per line, in `/run/hvm/paths`, mode 0600 root, and at the next `WriteSecrets` removes each recorded path that the new set no longer names, if it is still a regular file, before writing the new ones, so a rotated or dropped secret never lingers; a path it cannot remove is logged and skipped. `/run/hvm/paths` is on the tmpfs and so empty after a boot, which is right: the root disk may hold a copy from a previous boot, and the next `Setup` overwrites it. Amended in 7a: the record is `/var/lib/hvm/paths` on the root disk, its directory made 0700 root, and lists only the copies written or still wanted, rewritten after the copies; an empty record after a boot was not right, since a `path` dropped or changed while the workspace is stopped, or in the snapshot it was cloned from, would never be removed, and with the record on the root disk the next start removes it. `hvm rebuild` replaces the root disk and the record with it, so a copy under the data mount whose secret was dropped in the same change as the rebuild stays on the data disk, a known limitation. Amended in 7a: every path and owner is resolved before anything is written, so an unknown owner or a refused path leaves the tmpfs set as it was, not complete with the new one, and reports the error; and a recorded copy whose unlink fails stays in the record, so the next `WriteSecrets` tries it again, while one that is gone, or no longer a regular file, or unreachable, its `Lstat` failing with `ENOENT`, `ENOTDIR` or `ELOOP`, is dropped from it.

`Thaw` with a non-zero `Now`: after the mounts are thawed, the agent reads `CLOCK_REALTIME` and, when it is behind `Now` by more than one second, calls `clock_settime(CLOCK_REALTIME, Now)` and logs `clock stepped forward by <duration>`; a guest ahead of `Now`, or within a second, is left alone, so the clock never goes backward. A failed `clock_settime` is logged and does not fail the thaw. The `Freeze` and `Thaw` paths are already Linux-only files; the clock step joins `freeze_linux.go` with a seam for the clock in tests.

Otherwise a hook is an `ExecRequest` and its environment is as 4b-2 left it, plus `HVM_HOOK`. `ExecRequest` gains `Hook string`, `json:"hook,omitempty"`, the hook's name, which the agent exports as `HVM_HOOK` when it is set, after its own variables and the secrets, so it can shadow nothing; `hvm exec` never sets it. A name that is not `on_create`, `on_start` or `on_secrets` is refused with `hook "on_stop": unknown name`. Amended in 7a: `HVM_HOOK` joins the reserved secret names, since a secret exported under it would be shadowed in hooks. Amended in 7g: `on_data_create` joins the names the agent accepts.

## hvmd (`manager`, `daemon`, `guest`)

`guest.Exec(ctx, socketPath, uid, req wire.ExecRequest, stdout, stderr io.Writer) (exit int, err error)` is the in-process exec client: it dials the agent, sends the request with stdin closed at once, relays stdout and stderr frames to the writers, answers credits as `daemon/exec.go`'s relay does, and returns the exit status; on `ctx` done it sends the terminate the relay sends when a client leaves and returns `ctx.Err()`. The relay in `daemon/exec.go` keeps its own code; the plan may move shared frame handling into `guest` if the two would otherwise duplicate it.

`Start` gains a hook stage after the sshd probe, with the row already `running` and the per-workspace lock still held, so `hvm stop`, `hvm suspend`, `hvm exec` and `hvm ssh` during a hook answer `busy: NAME` as during a boot. After a boot: a pending `on_create`, then `on_start`. After a resume: a pending `on_create` only. For each hook, each command in order: a marker line `hvm: on_create 1/2: git clone ...` on the stream, the command's stdout and stderr relayed to the stream as they arrive, and on a non-zero exit the hook ends with `on_create 1/2 failed: exit status 1; workspace is running`. The command runs as `ExecRequest{Argv: ["/bin/sh", "-c", COMMAND], User: DefaultUser, Dir: "", Hook: "on_create"}`, the empty `Dir` being the user's home. When `on_create` ends with every command at 0, `SetCreatePending(false)` is written before `on_start` begins; a failure or an interruption leaves it set. `Start` returns the workspace after the hooks, or the hook error with the workspace `running` and `last_error` empty, since the boot itself succeeded; the error is the start route's error event, after the log events. A `Start` whose `ctx` ends during a hook, the client having gone away, terminates the command through `guest.Exec` and returns `on_create 1/2 interrupted`, the same outcome as a failure. Amended in 7a: a marker line is preceded by a newline when the output before it did not end in one, so every marker starts its own line. Amended in 7g: after a boot the order is a pending `on_create`, then a pending `on_data_create`, then `on_start`, and after a resume a pending `on_create`, then a pending `on_data_create`, `data_create_pending` being cleared as `create_pending` is; the empty `Dir` now means the configured working directory, the YAML's `workdir` else the image's `WORKDIR`, when it is a directory, else the user's home.

`Create` and `Rebuild` record the hooks from the spec and set `create_pending`; `Resize` records the hooks. `Clone` and `Restore` take `hooks` and `create_pending` from the snapshot with the spec. `Reconcile` ignores `create_pending`: a row found `running` after an hvmd restart stays so, and a hook cut off mid-way is rerun by the next boot if it was `on_create`, or not at all if it was `on_start`, which the README states.

`SetSecrets` runs `on_secrets` after a successful delivery to a running workspace, through the same hook runner, with the stored secrets already replaced; a stopped workspace stores and runs nothing. Its route streams: the `secrets stored` outcome becomes the final workspace event, a delivery failure the error event as today, and a hook failure `on_secrets 1/1 failed: exit status 1; secrets delivered`.

The daemon's start and secrets routes stream NDJSON through `lineWriter` as create does, with the 200 status sent at the first event, so an error before any output is still a plain error status. hvmd builds `wire.Thaw` with `Now` from `time.Now()` at the resume's thaw stage, and `wire.Secret` with the path fields, the mode parsed as octal; a stored mode that does not parse is a programming error logged and sent as 0. Amended in 7a: the resume's thaw stage sets `Now` again before each attempt, so a thaw retried within the start's budget carries the time it is sent, not the first attempt's.

## CLI (`cmd/hvm`)

`hvm start NAME` prints the stream's log lines to stdout as they arrive, hook output and markers alike, and ends silently on success as today; a hook failure prints `hvm: on_create 2/2 failed: exit status 1; workspace is running` on stderr and exits 1. Ctrl-C ends the stream, the daemon terminates the command, and `hvm` exits 130 silently as an interrupted exec does. `hvm secrets` prints the stream the same way, then `secrets of NAME updated` and `delivered` as today. Amended in 7a: `hvm secrets` also exits 130 silently when interrupted while streaming, and a CLI of this release against an older hvmd fails a successful `start` or `secrets` with `start: stream ended without a result`, or `secrets:`, so the CLI and hvmd must come from the same release. `hvm inspect NAME` shows `hooks` and `create_pending`; `hvm ls` is unchanged. `hvm secrets --check` is described above.

## Error handling

| Where | Condition | Message |
| --- | --- | --- |
| CLI | unknown hook | `<path>: line 12: field on_stop not found in type api.Hooks`, the YAML decoder's own message, as for every other mapping |
| CLI | empty command | `<path>: hooks.on_create[1]: command is empty` |
| CLI | command too long | `<path>: hooks.on_create[0]: command is longer than 4096 bytes` |
| CLI | too many commands | `<path>: hooks.on_start: 65 commands is over the limit of 64` |
| CLI | relative path | `<path>: secrets[0].path: "etc/key" is not absolute; use /... or ~/...` |
| CLI | path refused | `<path>: secrets[0].path: /run/hvm/secrets/x is inside /run/hvm`, the same with `/proc`, `/sys`, `/dev`, `~` and `/`. Amended in 7a: and with `/var/lib/hvm`; `~` reads `"~" is not absolute; use /... or ~/...` and `/` or `~/` read `must not be /`; a newline reads `secrets[0].path: must not contain a newline` |
| CLI | owner or mode without path | `<path>: secrets[0].owner: needs path` |
| CLI | bad mode | `<path>: secrets[0].mode: "0200" is not three or four octal digits from 0400 to 0777` |
| CLI | optional secret missing | stderr `secret CLAUDE_CODE_OAUTH_TOKEN: not set, skipped`; the command continues |
| CLI | `--check` with a required secret missing | the table, then exit 1 with no `hvm:` line |
| CLI | `--check` with `--socket` or `--context` | accepted and ignored; the check is local |
| hvmd | hook command failed | `on_create 2/2 failed: exit status 1; workspace is running` (start), `on_secrets 1/1 failed: exit status 1; secrets delivered` (secrets); the exit status text is `exit status N`, the agent's `Exit` frame carrying a code only |
| hvmd | client left during a hook | `on_create 2/2 interrupted` in the log; the client sees nothing |
| hvmd | hook could not start | `on_start 1/1: guest unreachable: <message>` |
| hvmd | old agent | `agent: protocol 7 not supported; run hvm rebuild` (start), the existing messages elsewhere |
| hvmd | agent refused a path | `agent: setup failed: secret git_ssh_key: owner alice: unknown user`, `... : path /run/hvm/x is inside /run/hvm`, `... : write: permission denied` |
| hvmd | hooks over the limits in the request | the CLI's messages without the path prefix, as 400 |
| agent | clock step failed | logged `clock: settime: operation not permitted`; the thaw succeeds |

## Security notes

- A secret copied to a `path` leaves the tmpfs: it rests on the root disk, or on the data disk under a `/home` mount, in plaintext until the next `Setup` replaces it or the secret leaves the set. That is the point of the key, and the README says so beside the key: a path under `/run` keeps the 4b-2 guarantee, any other path trades it for a program that reads a fixed file. The agent writes with the owner's uid, gid and the mode and never follows a symlink at the final component, since it renames a fresh file over it; a symlinked parent directory is followed, as the owner could already place a link there.
- `owner` lets the default user's secret be given to another guest user, root included; this is the owner of the workspace handing a value to a user inside their own VM, which `hvm exec --user` already allows.
- Hooks run arbitrary commands in the guest as the default user, from a YAML the user wrote or cloned, as the `command` source already runs commands on the laptop; the README's advice to read a cloned `hvm.yaml` first covers them. A hook's output passes through hvmd's log stream only, never hvmd's own log, so a secret a hook echoes reaches the client that asked and nothing on the host.
- `HVM_HOOK` is the only variable hvmd adds and it cannot shadow the agent's own.
- The clock step only moves time forward and only on a thaw hvmd requested; a guest cannot ask for it.
- `hvm secrets --check` prints sources and reasons, never values; a `command` source still runs the command, as the check is whether it resolves.

## Testing

- `spec`: the `hooks` keys, limits and messages; `optional`, `path`, `owner`, `mode` with every refusal above; the example file still loading.
- `secrets`: an optional secret skipped on each failure kind with the stderr line, a required one still failing; the path fields carried through; `Check` accepting them.
- `cmd/hvm`: `secrets --check` table and exit status with a fake environment, no request made; `start` printing log events and the failure line and exit 1; `secrets` printing the stream then its two lines.
- `store`: migration 7 on a version 6 database, `create_pending` set by `Create`, untouched by `UpdateSpec`, cleared by `SetCreatePending`; the columns through `TakeSnapshot`, `Clone` and `Restore`.
- `agent`: against the temporary `/run/hvm` stand-in: a path copy's owner, mode and rename, `~/` against the owner's home, parents made 0700, the `/run/hvm` refusal, the unknown owner, removal of a path that left the set and of nothing else, `/run/hvm/paths` rewritten; the clock stepped forward by an injected clock, left alone when ahead or within a second, a failing settime only logged. The protocol test moves to 8. Amended in 7a: the record is `/var/lib/hvm/paths`, replaced in tests through a `Record` seam.
- `guest`: `Exec` against `guesttest`: output relayed, exit status, credits answered, terminate on `ctx` done.
- `manager`: through `guesttest`, a boot running a pending `on_create` then `on_start` with marker lines in order and `create_pending` cleared; a failing command ending the hook with the message, the row `running`, `create_pending` kept, `last_error` empty; the next start retrying; a resume running only a pending `on_create`; `Rebuild` setting `create_pending`, `Resize` keeping it and updating hooks; a cancelled context terminating the command; `SetSecrets` running `on_secrets` after delivery and not on a stopped workspace; `Thaw` carrying `Now`.
- `daemon`: both routes streaming, the error before output as a plain status, no value in any event.
- Smoke checks, appended from 51: a `demo` with an `on_create` that writes a file and an `on_start` that appends to it, with the marker lines in `hvm start`'s output and the file's line count after a second start; an `on_create` of `exit 3` leaving `demo` `running` with `hvm start` exiting 1 and `create_pending true` in `hvm inspect`, then the fixed hook running at the next start; `hvm secrets` running `on_secrets`; a secret at `~/.ssh/id_ed25519` with mode 0600 and the default user as owner, then removed by an `hvm secrets` run without it; `hvm secrets --check` with an unset variable; `date` in the guest within a few seconds of the host's after `hvm suspend`, a minute's wait and `hvm start`, on a host whose clocksource is not `tsc` or with `clock_realtime` forced off for the check; `hvm ssh demo -- -A ssh-add -l` listing the laptop's keys; `rsync -e "ssh -F ssh_config"` through `hvm ssh-config` copying a directory; a 6b workspace refused with `protocol 7 not supported`, starting after `hvm rebuild`.

## Documentation

In the same change as the behaviour: the README's `hvm.yaml` reference gains the `hooks` mapping and the four secret keys; "Use the CLI" gains a "Hooks" subsection with the failure rule, the `busy` rule during a hook, the hvmd-restart rule and that `hvm start`'s output is the hooks'; the secrets section gains `--check`, `optional` and the `path` trade-off; a "Copying files" subsection names `rsync` and `scp` through `hvm ssh-config`, and the ssh section says `-- -A` forwards the agent; the known limitations drop the guest clock after a resume and gain protocol 8 requiring a rebuild, with the agent-forwarding and hook limits above; `examples/ubuntu/hvm.yaml` shows `hooks` commented out and the new secret keys; `examples/ubuntu/Dockerfile.hvm`'s comment says that `systemctl enable` needs systemd installed in the Dockerfile first, or the symlink it shows; `docs/SMOKE-CHECKS.md` gains the checks above; `skills/hvm/SKILL.md` and `reference.md` gain hooks, `--check` and the new keys, and say that `hvm start` now returns after the hooks; `CLAUDE.md`'s guest-sessions paragraph says protocol 8, that `Thaw` steps the clock, that `Setup` writes secret copies at paths, and that `Start` runs hooks through `guest.Exec`; `docs/ROADMAP.md` gets a 7a row and section, and a "7: agent feedback" note listing 7b and 7c; the 4b-2 spec's out-of-scope list gets an `Amended in 7a:` sentence for the target path and per-secret ownership, and its `Protocol = 4` section one for 8; the 5a spec's clock limitation gets one pointing here; the 6b spec's `Protocol = 7` section gets one for 8.

## Execution

One plan. Task order: `spec` with the hooks and secret keys; `secrets` with `optional` and the fields, and `hvm secrets --check`; the API types, `api.CreateEvent`'s wider use and the client's streaming `Start` and `SetSecrets`; store migration 7; protocol 8 in `agent/wire`, the agent's path copies and `/run/hvm/paths`, the clock step and `guest`'s `Thaw`, in one task so no commit has hvmd and the agent disagreeing; `guest.Exec`; the hook runner in `manager` with `Start`, `SetSecrets`, `Create`, `Rebuild`, `Resize`, `Clone` and `Restore`, and the two streaming routes; the CLI's `start` and `secrets` output; docs, examples, skill and roadmap. Plain branch `phase7a-hooks` off `main`, fast-forward merge back, as every phase before. Amended in 7a: the agent's record of the copies moved to `/var/lib/hvm/paths` on the root disk, as the agent section's amendment says.
