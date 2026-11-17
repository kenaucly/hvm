---
name: hvm
description: Use when running code, tests or services inside an HVM workspace, a Firecracker microVM built from a Dockerfile with the hvm CLI; when writing hvm.yaml, Dockerfile.hvm or hvm.secrets.yaml; or when an hvm command fails with "hvm:" on stderr.
---

# Driving HVM

## Overview

`hvm` builds a `Dockerfile.hvm` into a long-lived, jailed microVM on a Linux
host and runs commands in it. The CLI talks to the host daemon `hvmd`, locally
or through a context over ssh; everything below works the same either way.
Core rule: **describe the workspace in `hvm.yaml`, `hvm apply` it, then
iterate with `hvm exec`; after editing `hvm.yaml` or the Dockerfile, run
`hvm apply` again and let its plan pick the rebuild or resize.**

## Workflow

1. Write `hvm.yaml`, `Dockerfile.hvm` and, for secrets, `hvm.secrets.yaml`
   next to each other (schemas below; `hvm.secrets.yaml` goes in
   `.gitignore`).
2. `hvm apply -f hvm.yaml`: creates the workspace when it does not exist
   and starts it, and on a later run applies whatever the files changed.
   It prints the plan first, `plan for NAME:` then one indented line per
   step, `  create: no such workspace` and `  start` the first time, then
   runs it, `apply: STEP` before each step's own output (the build log,
   `created NAME (ID)`, the hooks), and ends with `applied NAME` and exit 0,
   the workspace `running`. `hvm apply --dry-run -f hvm.yaml` prints the
   plan and runs nothing. A failed step prints its `hvm:` line, then
   `hvm: apply stopped at STEP; run hvm apply again to continue`, exit 1;
   fix the cause and run `hvm apply` again, which plans from where the
   workspace is. A second run with nothing edited plans
   `no changes for NAME` for a YAML without runtime secrets, and
   `  secrets: N declared` alone for one that declares secrets other than
   `build_only` ones, whose step
   prints `secrets of NAME unchanged`. A YAML that stops declaring runtime
   secrets plans `secrets: none declared, N stored` while the workspace
   stores N, and that step clears them. On a workspace created before this
   release, or restored from a snapshot taken before it, the first
   `hvm apply` plans `rebuild: image unknown` and rebuilds, so run
   `--dry-run` first on such a workspace. `hvm create` and `hvm start` do
   the two halves by hand.
3. The start, apply's `start` step or `hvm start NAME`, boots within 30 s
   until the data disk is mounted, the secrets are written and the guest's
   sshd answers, then runs the hooks of `hvm.yaml`, their output
   streaming, and returns after them, so the first `exec` can rely on all
   of it; a failed boot leaves the reason in `last_error` of
   `hvm inspect NAME`. A hook command that exits other than 0 prints
   `hvm: on_create 1/2 failed: exit status 1; workspace is running`,
   followed under apply by
   `hvm: apply stopped at start; run hvm apply again to continue`, and
   exits 1 with the workspace `running` and `create_pending` kept: look
   with `hvm exec` or `hvm ssh`, fix, then `hvm apply`, which plans
   `stop: on_create pending` and `start`, or `hvm stop` and `hvm start`,
   reruns `on_create` from its first command. The hooks run in the order
   `on_create`, `on_data_create`, `on_start`; a failed `on_data_create`
   prints `hvm: on_data_create 1/2 failed: ...` and keeps
   `data_create_pending`. With the fix outside `hvm.yaml`, the next
   `hvm apply` plans `stop: on_data_create pending`, or `on_create pending`
   when both are pending, then `secrets: N declared` when the YAML declares
   secrets, and `start`; with the fix in the hook itself it plans
   `stop: workspace is running`, `resize: hooks`, the secrets step and
   `start`. Either start reruns the hook from its first command. After
   them a start runs `on_secrets` when an earlier delivery's `on_secrets`
   failed, `hvm: on_secrets 1/1: CMD` following the other markers, and a
   failure there prints
   `hvm: on_secrets 1/1 failed: exit status 1; workspace is running`.
4. `hvm exec [--user U] [--workdir D] NAME -- CMD ARGS...`: one command, no
   terminal, stdin forwarded, exit code is the command's. `--` is required.
   Without `--workdir` it starts in the `workdir` of `hvm.yaml`, else the
   image's `WORKDIR`, else the user's home, with the image's `ENV` and the
   YAML's `env` in its environment; `--workdir '~/app'`, quoted, names a
   directory under the guest user's home.
5. Before a risky change, `hvm snapshot take NAME LABEL`; to roll back,
   `hvm stop NAME && hvm restore NAME LABEL && hvm start NAME`, which
   replaces the root disk and the data disk alike.
6. Done for now: `hvm suspend NAME` keeps processes and frees memory;
   `hvm stop NAME` shuts the guest down; `hvm rm NAME` deletes it, or
   `hvm rm --force NAME` while it runs; `hvm snapshot rm LABEL` deletes a
   snapshot, which otherwise outlives its workspace.

## Files

```yaml
# hvm.yaml: every key except name is optional, and name too when --name gives it; the values shown are defaults
name: demo                    # ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$, unique per user
build:
  context: .                  # relative to this file; honours .dockerignore; never holds hvm.secrets.yaml
  dockerfile: Dockerfile.hvm  # relative to the context
resources:
  vcpus: 2                    # 1 to 32
  memory_mib: 2048            # at least 256
  disk_gib: 10                # root disk, 1 to 1024; only grows
network:
  dns: [1.1.1.1]              # IP addresses only; absent means the host's default, hvmd's --default-dns, 1.1.1.1 unless set
data:                         # omit the key for no data disk; data: {} takes defaults
  mount: /home                # absolute, outside the image's own directories such as /etc /usr /lib /run /tmp /var/run
  size_gib: 10                # only grows; survives hvm rebuild
env:                          # over the image's ENV, for hooks, hvm exec and login shells; at most 64; never secrets
  PATH: $HOME/.local/bin:$PATH  # $NAME expands against the default user's PATH HOME USER LANG HVM_WORKSPACE, the image's ENV, earlier entries by name; ~ is kept
                              # reserved: HOME USER HVM_WORKSPACE HVM_HOOK SSH_AUTH_SOCK SSH_AUTH_SOCK_FORWARDED; a value at most 4096 bytes
workdir: ~/app                # where hooks and hvm exec start, over the image's WORKDIR; absolute, ~/ or ~/DIR; missing: falls back to the home
hooks:                        # each a list of sh -c commands, run as the default user in hooks.workdir, else the workdir, else its home
  timeout: 10m                # each command's limit, a Go duration; absent means no limit
  workdir: /srv               # every hook command runs here; the rules of workdir, but it must exist, a missing one fails the command
  env:                        # added to every hook command's environment after the exported secrets; the rules of env; hooks only, never hvm exec
    PATH: $HOME/.local/bin:$PATH  # expands against the hook's environment so far, so a tool an earlier hook installed runs by name
  on_create: [curl -fsSL https://example.com/install-tools | sh]  # once per root disk: first start after create or rebuild
  on_data_create: [git clone https://github.com/acme/app ~/app]   # once per data disk: first start after hvmd makes it; needs data
  on_start: [~/app/scripts/warm-cache]                       # every boot, after the two above; not on a resume
  on_secrets: [~/app/scripts/reload]                         # after hvm secrets delivers to a running workspace; at the next start after a failed one
                              # at most 64 commands a hook, 4096 bytes a command
secrets:                      # names only, never values
  - name: PYPI_TOKEN
    export: true              # also an environment variable; without it, a file only
  - name: npmrc               # optional default source for everyone: env: VAR | file: PATH | command: CMD
    file: ~/.npmrc
  - name: CLAUDE_CODE_OAUTH_TOKEN
    optional: true            # left out, not failed, when its source does not resolve
  - name: deploy_key
    path: ~/.ssh/id_ed25519   # also a copy here; absolute or ~/, not under /run/hvm /var/lib/hvm /proc /sys /dev, one secret per path, ~/ per owner
    owner: dev                # default the default user; needs path
    mode: "0600"              # default 0600, 0400 to 0777; needs path
  - name: git_ssh_key
    ssh_key: true             # loaded into an in-guest ssh agent on /run/hvm/ssh/agent.sock; a private key, OpenSSH or PEM; encrypted needs passphrase
  - name: DEPLOY_KEY
    build_only: true          # the Dockerfile build alone sees it; never stored, never in the guest; no export, path, owner, mode or ssh_key
```

```yaml
# hvm.secrets.yaml: where each declared name comes from on this machine, one source each
PYPI_TOKEN:
  env: PYPI_TOKEN             # or file: ~/.pypirc, command: pass show pypi, value: literal (this file only)
git_ssh_key:
  file: ~/.ssh/id_ed25519     # an encrypted key, decrypted here on the laptop; the passphrase is never sent
  passphrase:                 # ssh_key entries only; any one source, a file losing one trailing newline
    env: ID_ED25519_PASS
```

A declared name with no source anywhere reads the variable of the same
name; a name here that `hvm.yaml` does not declare is an error. An entry
here replaces the declaration's source and passphrase together.
`hvm secrets --check` shows such an entry's SOURCE as
`file /home/me/.ssh/id_ed25519 + passphrase env ID_ED25519_PASS` and a
mismatch as `missing: wrong passphrase`.

`Dockerfile.hvm` is a plain Dockerfile `FROM` Debian, Ubuntu, AlmaLinux,
Rocky, RHEL or CentOS Stream 9+ (not Alpine, not release 8). HVM adds
systemd, its agent and a loopback sshd on top. `USER` names the default
user for `exec` and `ssh` and the owner of the secrets; `ENV` reaches
hooks, `hvm exec` and login shells, `WORKDIR` hooks and `hvm exec`, while
`CMD` and `ENTRYPOINT` are ignored: a long-running process is a
systemd unit enabled in the image, by `RUN systemctl enable` only once the
Dockerfile installs systemd itself, else by the `multi-user.target.wants`
symlink `examples/ubuntu` shows. The agent mounts the data disk after units
have started, and hooks run after the mount and the secrets: put setup that
needs either in a hook, not in a unit with a wait loop, a clone or a
dependency install under the data mount in `on_data_create`, which runs
once per disk, and setup of the root disk in `on_create`, which runs again
after every rebuild.

## Quick reference

| Need | Command |
| --- | --- |
| State, address, last error | `hvm ls`; `hvm inspect NAME` (JSON: `state`, `last_error`, `address`, `default_user`, `hooks`, `create_pending`, `data_create_pending`, `env`, `workdir`, `image_env`, `image_workdir`, `context_digest`, `agent_protocol`, and `memory` while it runs) |
| Changed hvm.yaml, any key | `hvm apply -f hvm.yaml`, or `--dry-run` to see the plan; a dropped `data` needs `--drop-data` |
| Several workspaces from one hvm.yaml | `hvm apply --name NAME -f hvm.yaml`: NAME replaces the YAML's `name`, on `create`, `apply`, `rebuild`, `resize` and `secrets`; repeat the flag on every later command that reads the YAML, since without it the command acts on the workspace the YAML names; leave `name` out of such a manifest so a forgotten flag fails instead; the workspaces share the secrets file unless `--secrets` names another |
| Create or start by hand | `hvm create -f hvm.yaml` builds a `stopped` workspace and prints `created NAME (ID)`; `hvm start NAME` boots it and runs the hooks |
| Did setup finish | `hvm start NAME` exits 0 only when every hook command exited 0; `create_pending: true` in `hvm inspect` means `on_create` has yet to succeed, `data_create_pending: true` that `on_data_create` has; a command still running past `hooks.timeout` fails as `on_create 1/1: timed out after 10m; workspace is running` |
| Run tests non-interactively | `hvm exec --user dev --workdir /home/dev/app NAME -- pytest -q`, or `hvm exec NAME -- pytest -q` with `workdir: ~/app` in `hvm.yaml` |
| Tool under `~/.local/bin` by name | `env: {PATH: $HOME/.local/bin:$PATH}` in `hvm.yaml`, then `hvm apply`: a resize, no build; hooks and `hvm exec` find it, login shells too |
| Tool a hook installed, for the later hooks only | `hooks.env: {PATH: $HOME/.local/bin:$PATH}` in `hvm.yaml`, `hooks:` holding `env:`; the next hook command finds it by name, while `hvm exec` and login shells keep the plain `PATH`; `hooks.workdir: ~/app` runs every hook there, failing a command when it does not exist |
| Rerun `on_data_create` | it runs once per data disk hvmd makes; drop the disk with `hvm apply --drop-data -f nodata.yaml`, a copy without `data` and without the hook, which needs `data`, then `hvm apply -f hvm.yaml`: a fresh disk seeded from the image, the old one's contents lost |
| Secrets in a command | `hvm exec` as root or the default user puts exported secrets straight into the command's environment, so `sh -c 'echo $X'` sees them; files at `/run/hvm/secrets/NAME` (0400); a systemd unit, `hvm ssh NAME -- cmd` or another user gets nothing unless it sources `/run/hvm/env` (root and the default user only) |
| Process that outlives the exec | `hvm exec NAME -- sh -c 'setsid CMD >/var/log/cmd.log 2>&1 </dev/null &'` (the agent kills the session's process group) or a systemd unit |
| Reach a guest port | from the host, `curl http://ADDRESS:PORT/` with ADDRESS from `hvm ls` (owner or root only); from a laptop or for loopback-only servers, `hvm forward NAME LOCAL:REMOTE &` then `127.0.0.1:LOCAL` |
| Copy files in or out | `hvm ssh-config NAME > NAME.ssh` then `rsync -a -e "ssh -F NAME.ssh" ./src/ NAME.default.hvm:src` (trailing slash: contents into `~/src`; rsync in the guest too) or `scp -F NAME.ssh file NAME.default.hvm:/path`; the alias is `NAME.<context>.hvm`, `default` for the local socket, as `hvm ssh-config` prints it; without rsync, `tar c . \| hvm exec NAME -- tar x -C /dst` or `hvm exec NAME -- cat /path > file` |
| Check secrets resolve | `hvm secrets --check -f hvm.yaml`: NAME SOURCE STATUS, `ok`, `missing: <reason>` or `optional, missing: <reason>`; no values, nothing sent; exit 1 when a required one is missing; a flagged `ssh_key` value that is not a key, or whose `passphrase` is wrong, is `missing: <reason>` and exits 1 even when optional; a `passphrase` entry's SOURCE reads `file PATH + passphrase env VAR` |
| Rotate a secret | `hvm secrets -f hvm.yaml` (running workspaces get it at once and run `on_secrets`; open shells keep old values); the same values print `secrets of NAME unchanged` and deliver and run nothing, unless the last delivery or `on_secrets` hook failed: then the identical `hvm secrets` delivers and runs the hook again, while on a stopped workspace it prints `updated` and the next start runs `on_secrets` after its other hooks |
| Secret a program reads at a fixed path | `path: ~/.ssh/id_ed25519` on the entry, with `owner` and `mode` if needed; the copy rests on disk, unlike `/run/hvm/secrets` |
| Optional secret | `optional: true` on the entry: an unresolved source prints `secret NAME: not set, skipped` and the secret is left out |
| Use the laptop's ssh keys in the guest | `hvm ssh NAME -- CMD` forwards the agent by default, as does the `hvm ssh-config` stanza, while `hvm forward` passes the option to an `ssh -N` that opens no session for it; `hvm ssh NAME -- -a CMD` turns it off; hooks and `hvm exec` get the in-guest agent when the workspace holds a flagged key, never the laptop's |
| Keys that survive a laptop sleep | `ssh_key: true` on the secret's entry, then `hvm secrets -f hvm.yaml` or `hvm apply`: the key is loaded into an agent in the guest, and `ssh-add -l` there names it after the secret; login shells, `hvm exec` and hooks use it, so a process started from an `hvm ssh` login keeps its keys when the laptop sleeps; such a login keeps the forwarded agent as `SSH_AUTH_SOCK_FORWARDED`, and non-login shells, `hvm ssh NAME -- cmd` among them, keep the forwarded one |
| Secret the Dockerfile needs | declare it in `hvm.yaml` as any secret, then `RUN --mount=type=secret,id=NAME,required=true CMD` reads it at `/run/secrets/NAME` during that step only; without `required=true` a skipped optional secret leaves the step without the file. The stages that mount a secret and every stage that copies from one, directly or through another stage, by `FROM`, `COPY --from` or `from=`, run again on every build; unrelated stages stay cached. So put the step in a named stage, `FROM IMAGE AS private`, that is left behind, name the final stage too, `FROM IMAGE AS final`, and `COPY --from=private` its result, never the secret; an unnamed stage among them, or a `$VAR` reference outside them, runs the whole build without the cache. A changed value makes `hvm apply` plan `rebuild: build secret changed`, while `hvm secrets` alone leaves the image as built |
| Private key the Dockerfile build needs | a `file:` secret holding the private key, as `DEPLOY_KEY` with `file: ~/.ssh/id_ed25519_deploy`, then `RUN --mount=type=ssh,id=DEPLOY_KEY git clone git@github.com:org/repo /repo`, after an `ssh-keyscan github.com >> ~/.ssh/known_hosts`; the step signs through an agent BuildKit serves, no key file in the image; a value that is not a key fails the build with `failed to parse DEPLOY_KEY: ssh: no key found`, `required=true` without the secret with `unset ssh forward key DEPLOY_KEY`; a key under a passphrase fails the build too, buildx's ssh provider having no terminal to ask on, and a `build_only` entry takes no `passphrase`, which needs `ssh_key`, so decrypt a copy with `ssh-keygen -p -f COPY` and point `file:` at it; a rotated key plans `rebuild: build secret changed` |
| Secret only the build needs | `build_only: true` on the entry: the build gets it as a secret or ssh mount, hvmd never stores it, the guest and `hvm inspect` never see it, `hvm secrets` and the plan's count leave it out, `--check` reports it; it must resolve on every `hvm apply`, `create` and `rebuild` |
| Dockerfile changed | `hvm apply -f hvm.yaml` plans `rebuild: build context changed`, or `rebuild: build secret changed` when a secret the Dockerfile mounts has a new value, between a stop and a start (data disk kept); by hand `hvm stop NAME && hvm rebuild -f hvm.yaml && hvm start NAME`; a `touch` alone changes nothing; after an hvmd upgrade whose agent needs it, `rebuild: agent outdated` likewise |
| What the host holds for a workspace | `hvm inspect NAME`, `memory`: `host_mib` is what the VM holds on the host, `balloon` whether it has the device, and `guest_total_mib`, `guest_available_mib`, `guest_cache_mib`, `guest_free_mib` the guest's own view; left out unless it is running |
| Give a workspace's file cache back to the host | `hvm reclaim NAME` on a running one prints `reclaimed N MiB from NAME`, or `nothing to reclaim from NAME`, exit 0 either way; the guest keeps all its memory, processes and warmest cache and rereads the rest from disk; memory freed in the guest goes back by itself, and hvmd squeezes guests on its own when the host runs short, so there is no need to run it on a schedule |
| More memory or disk | edit `resources` or `data.size_gib`, `hvm apply -f hvm.yaml`: stop, `resize: memory_mib 2048 to 4096`, start, seconds, no build; by hand `hvm stop NAME && hvm resize -f hvm.yaml` |
| Remove the data disk | `hvm snapshot take NAME LABEL` first if its contents matter, delete `data` from `hvm.yaml`, `hvm apply --drop-data -f hvm.yaml`; by hand `hvm stop NAME && hvm rebuild --drop-data -f hvm.yaml`; everything under the mount is lost |
| Fresh copy of a workspace | `hvm snapshot take NAME LABEL && hvm clone LABEL NAME2 && hvm start NAME2` |
| List snapshots | `hvm snapshot ls`: LABEL SOURCE SIZE CREATED STATE, the caller's own; SOURCE is the workspace it came from |
| Tell a command failure from an hvm failure | the command's own output and exit code, versus a `hvm:` line on stderr with exit 1 or 125 |
| Console of a failed boot | `hvm logs NAME` |

## States and exit codes

`stopped`, `starting`, `running`, `stopping`, `suspending`, `suspended`,
`snapshotting`. `exec`, `ssh` and `forward` need `running`; `rebuild`,
`resize`, `restore` need `stopped`; `snapshot take` takes any of the three
settled states; `apply` takes them too and stops the workspace itself when
its plan needs it. Every command returns once its state change is complete:
`start` returns `running`, `snapshot take` returns with the workspace back
in the state it had, so the next command needs no wait. A command on a
workspace in the wrong state fails fast with
`hvm: wrong workspace state: workspace is <state>`, so check `hvm ls` rather
than retrying.

| Exit | Meaning |
| --- | --- |
| 0 | ok; for `exec`, the command exited 0 |
| N | `exec`: the command's own code; `ssh` and `forward`: ssh's (255 = connection) |
| 1 | hvm error, message on stderr as `hvm: ...` |
| 2 | usage, including a missing `hvm.yaml` |
| 125 | the guest refused the session or the connection to it was lost mid-way |
| 130 | interrupted |

Error messages and remedies are in [reference.md](reference.md).

## Common mistakes

- Guessing `hvm.yaml` keys (`cpus`, `memory: 4G`, `secrets: [NAME]`): an
  unknown key or a bare string is refused; use the schema above.
- Values in `hvm.secrets.yaml` as `NAME: value`: each entry is a mapping
  with one source; a literal is `value:`.
- `hvm exec -t` from a script: `-t` needs a real terminal on both ends;
  leave it out for automation.
- Forgetting `--` before the command: everything after `--` is the guest
  command, nothing before it is.
- Expecting `CMD` or `ENTRYPOINT` to run in the guest: it boots systemd;
  use units. `ENV` and `WORKDIR` do apply to hooks and `hvm exec`, and
  `ENV` to login shells, but not to services or to `hvm ssh NAME -- cmd`,
  a non-login shell, and `hvm ssh` always lands in the home directory.
- Putting a token or a password in `env`: `/etc/hvm/env` is readable by
  every user in the guest and `hvm inspect` prints it. A secret never goes
  in `env`; declare it under `secrets` with `export: true`.
- Writing `~` in an `env` value: it is kept literally; use `$HOME`. A
  `$` before a letter, `_`, `{`, a digit or one of `$*#@!?-` expands, the
  special ones to nothing, so `$$` is not an escape; any other `$` is
  kept. Set a variable that needs a `$` before a name with `ENV` in the
  Dockerfile.
- Adding `on_data_create` to a workspace that already has its data disk
  and expecting it to run: it runs only for a disk hvmd makes.
- Expecting the secret in a service or in `sh -c 'echo $X'` run by a
  non-default user: only root and the default user read `/run/hvm/env`.
- Passing `-N` or a command to `hvm forward`: it already runs `ssh -N`;
  only SPECs and, after `--`, ssh options.
- Rebuilding to apply a resource change, or resizing to apply a Dockerfile
  change: `resize` is for sizes, DNS, hooks, `env` and `workdir`,
  `rebuild` for the image, its `ENV` and `WORKDIR` included;
  only a rebuild makes `on_create` pending again. `hvm apply` picks the
  right one.
- Running `hvm rm` and `hvm create` to drop `data`: that throws the
  workspace away, its address and host key with it; use
  `hvm apply --drop-data` or `hvm rebuild --drop-data`, which keep the
  workspace and lose the data disk only.
- Reading `secrets: 1 declared` in every plan as a pending change: the
  plan never carries values, so it always lists the declared secrets, and
  values hvmd already holds change nothing. `secrets: none declared, 2 stored`
  is a real change: the YAML declares no runtime secret any more and the
  step removes the two stored ones from hvmd and the guest.
- Expecting `hooks.workdir` to fall back to the home as `workdir` does: a
  missing one fails the hook command with
  `on_create 1/1: guest unreachable: dir /home/dev/app: stat /home/dev/app: no such file or directory`,
  the hook still pending; make the directory in the Dockerfile or an
  earlier hook.
- Putting a token in `hooks.env`: `hvm inspect` prints it and a snapshot
  copies it, as for `env`; exported secrets reach hooks anyway.
- Writing a systemd unit with an `until mountpoint` loop or a polling
  script to run setup after the start: use `hooks`, whose failure is
  `hvm start`'s exit status.
- Running `hvm exec` or `hvm ssh` while `hvm start` is still in its hooks:
  it fails with `workspace busy: NAME`; wait for the start to return.
- Treating a suspended workspace as stopped: `rebuild`, `resize` and
  `restore` refuse it until `hvm stop`, which discards the suspended
  memory.
