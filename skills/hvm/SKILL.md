---
name: hvm
description: Use when running code, tests or services inside an HVM workspace, a Firecracker microVM built from a Dockerfile with the hvm CLI; when writing hvm.yaml, Dockerfile.hvm or hvm.secrets.yaml; or when an hvm command fails with "hvm:" on stderr.
---

# Driving HVM

## Overview

`hvm` builds a `Dockerfile.hvm` into a long-lived, jailed microVM on a Linux
host and runs commands in it. The CLI talks to the host daemon `hvmd`, locally
or through a context over ssh; everything below works the same either way.
Core rule: **describe the workspace in `hvm.yaml`, build once, then iterate
with `hvm exec`; rebuild only when the Dockerfile changes.**

## Workflow

1. Write `hvm.yaml`, `Dockerfile.hvm` and, for secrets, `hvm.secrets.yaml`
   next to each other (schemas below; `hvm.secrets.yaml` goes in
   `.gitignore`).
2. `hvm create -f hvm.yaml`: builds and registers a `stopped` workspace. The
   build log streams; success ends with `created NAME (ID)` and exit 0, a
   failure with a `hvm:` line on stderr and exit 1. `rebuild` and `resize`
   end with `rebuilt` and `resized` the same way.
3. `hvm start NAME`: boots within 30 s until the data disk is mounted,
   the secrets are written and the guest's sshd answers, then runs the
   hooks of `hvm.yaml`, their output streaming, and returns after them, so
   the first `exec` can rely on all of it; a failed boot leaves the reason
   in `last_error` of `hvm inspect NAME`. A hook command that exits other
   than 0 prints `hvm: on_create 1/2 failed: exit status 1; workspace is running`
   and exits 1 with the workspace `running` and `create_pending` kept:
   look with `hvm exec` or `hvm ssh`, fix, then `hvm stop` and
   `hvm start` reruns `on_create` from its first command.
4. `hvm exec [--user U] [--workdir D] NAME -- CMD ARGS...`: one command, no
   terminal, stdin forwarded, exit code is the command's. `--` is required.
5. Before a risky change, `hvm snapshot take NAME LABEL`; to roll back,
   `hvm stop NAME && hvm restore NAME LABEL && hvm start NAME`, which
   replaces the root disk and the data disk alike.
6. Done for now: `hvm suspend NAME` keeps processes and frees memory;
   `hvm stop NAME` shuts the guest down; `hvm rm NAME` deletes it, or
   `hvm rm --force NAME` while it runs; `hvm snapshot rm LABEL` deletes a
   snapshot, which otherwise outlives its workspace.

## Files

```yaml
# hvm.yaml: every key except name is optional; the values shown are defaults
name: demo                    # ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$, unique per user
build:
  context: .                  # relative to this file; honours .dockerignore; never holds hvm.secrets.yaml
  dockerfile: Dockerfile.hvm  # relative to the context
resources:
  vcpus: 2                    # 1 to 32
  memory_mib: 2048            # at least 256
  disk_gib: 10                # root disk, 1 to 1024; only grows
network:
  dns: [1.1.1.1]              # IP addresses only
data:                         # omit the key for no data disk; data: {} takes defaults
  mount: /home                # absolute, outside the image's own directories such as /etc /usr /lib /run /tmp /var/run
  size_gib: 10                # only grows; survives hvm rebuild
hooks:                        # each a list of sh -c commands, run as the default user in its home
  on_create: [git clone https://github.com/acme/app ~/app]  # once per root disk: first start after create or rebuild
  on_start: [~/app/scripts/warm-cache]                       # every boot, after on_create; not on a resume
  on_secrets: [~/app/scripts/reload]                         # after hvm secrets delivers to a running workspace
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
```

```yaml
# hvm.secrets.yaml: where each declared name comes from on this machine, one source each
PYPI_TOKEN:
  env: PYPI_TOKEN             # or file: ~/.pypirc, command: pass show pypi, value: literal (this file only)
```

A declared name with no source anywhere reads the variable of the same
name; a name here that `hvm.yaml` does not declare is an error.

`Dockerfile.hvm` is a plain Dockerfile `FROM` Debian, Ubuntu, AlmaLinux,
Rocky, RHEL or CentOS Stream 9+ (not Alpine, not release 8). HVM adds
systemd, its agent and a loopback sshd on top. `USER` names the default
user for `exec` and `ssh` and the owner of the secrets; `CMD`,
`ENTRYPOINT`, `ENV` and `WORKDIR` are ignored, a long-running process is a
systemd unit enabled in the image, by `RUN systemctl enable` only once the
Dockerfile installs systemd itself, else by the `multi-user.target.wants`
symlink `examples/ubuntu` shows. The agent mounts the data disk after units
have started, and hooks run after the mount and the secrets: put setup that
needs either, a clone with a secret key or a dependency install, in an
`on_create` or `on_start` hook, not in a unit with a wait loop.

## Quick reference

| Need | Command |
| --- | --- |
| State, address, last error | `hvm ls`; `hvm inspect NAME` (JSON: `state`, `last_error`, `address`, `default_user`, `hooks`, `create_pending`) |
| Did setup finish | `hvm start NAME` exits 0 only when every hook command exited 0; `create_pending: true` in `hvm inspect` means `on_create` has yet to succeed |
| Run tests non-interactively | `hvm exec --user dev --workdir /home/dev/app NAME -- pytest -q` |
| Secrets in a command | `hvm exec` as root or the default user puts exported secrets straight into the command's environment, so `sh -c 'echo $X'` sees them; files at `/run/hvm/secrets/NAME` (0400); a systemd unit, `hvm ssh NAME -- cmd` or another user gets nothing unless it sources `/run/hvm/env` (root and the default user only) |
| Process that outlives the exec | `hvm exec NAME -- sh -c 'setsid CMD >/var/log/cmd.log 2>&1 </dev/null &'` (the agent kills the session's process group) or a systemd unit |
| Reach a guest port | from the host, `curl http://ADDRESS:PORT/` with ADDRESS from `hvm ls` (owner or root only); from a laptop or for loopback-only servers, `hvm forward NAME LOCAL:REMOTE &` then `127.0.0.1:LOCAL` |
| Copy files in or out | `hvm ssh-config NAME > NAME.ssh` then `rsync -a -e "ssh -F NAME.ssh" ./src/ NAME.default.hvm:src` (trailing slash: contents into `~/src`; rsync in the guest too) or `scp -F NAME.ssh file NAME.default.hvm:/path`; the alias is `NAME.<context>.hvm`, `default` for the local socket, as `hvm ssh-config` prints it; without rsync, `tar c . \| hvm exec NAME -- tar x -C /dst` or `hvm exec NAME -- cat /path > file` |
| Check secrets resolve | `hvm secrets --check -f hvm.yaml`: NAME SOURCE STATUS, `ok`, `missing: <reason>` or `optional, missing: <reason>`; no values, nothing sent; exit 1 when a required one is missing |
| Rotate a secret | `hvm secrets -f hvm.yaml` (running workspaces get it at once and run `on_secrets`; open shells keep old values) |
| Secret a program reads at a fixed path | `path: ~/.ssh/id_ed25519` on the entry, with `owner` and `mode` if needed; the copy rests on disk, unlike `/run/hvm/secrets` |
| Optional secret | `optional: true` on the entry: an unresolved source prints `secret NAME: not set, skipped` and the secret is left out |
| Use the laptop's ssh keys in the guest | `hvm ssh NAME -- -A CMD` forwards the agent; hooks and `hvm exec` get none |
| Dockerfile changed | `hvm stop NAME && hvm rebuild -f hvm.yaml && hvm start NAME` (data disk kept) |
| More memory or disk | edit `resources` or `data.size_gib`, `hvm stop NAME && hvm resize -f hvm.yaml`, seconds, no build |
| Fresh copy of a workspace | `hvm snapshot take NAME LABEL && hvm clone LABEL NAME2 && hvm start NAME2` |
| List snapshots | `hvm snapshot ls`: LABEL SOURCE SIZE CREATED STATE, the caller's own; SOURCE is the workspace it came from |
| Tell a command failure from an hvm failure | the command's own output and exit code, versus a `hvm:` line on stderr with exit 1 or 125 |
| Console of a failed boot | `hvm logs NAME` |

## States and exit codes

`stopped`, `starting`, `running`, `stopping`, `suspending`, `suspended`,
`snapshotting`. `exec`, `ssh` and `forward` need `running`; `rebuild`,
`resize`, `restore` need `stopped`; `snapshot take` takes any of the three
settled states. Every command returns once its state change is complete:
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
- Expecting `CMD`, `ENTRYPOINT` or Docker `ENV` to run or apply in the
  guest: it boots systemd; use units and `/etc/profile.d` or
  `/etc/environment`.
- Expecting the secret in a service or in `sh -c 'echo $X'` run by a
  non-default user: only root and the default user read `/run/hvm/env`.
- Passing `-N` or a command to `hvm forward`: it already runs `ssh -N`;
  only SPECs and, after `--`, ssh options.
- Rebuilding to apply a resource change, or resizing to apply a Dockerfile
  change: `resize` is for sizes, DNS and hooks, `rebuild` for the image;
  only a rebuild makes `on_create` pending again.
- Writing a systemd unit with an `until mountpoint` loop or a polling
  script to run setup after the start: use `hooks`, whose failure is
  `hvm start`'s exit status.
- Running `hvm exec` or `hvm ssh` while `hvm start` is still in its hooks:
  it fails with `workspace busy: NAME`; wait for the start to return.
- Treating a suspended workspace as stopped: `rebuild`, `resize` and
  `restore` refuse it until `hvm stop`, which discards the suspended
  memory.
