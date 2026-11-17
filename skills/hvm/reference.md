# hvm reference: errors and behaviour

Every error prints as `hvm: <message>` on stderr. The table gives the
remedy; `hvm inspect NAME` shows `last_error` for a failed start.

## Errors

| Message | Cause and remedy |
| --- | --- |
| `no -f given and no hvm.yaml in the current directory` (exit 2) | run from the directory holding `hvm.yaml` or pass `-f PATH` |
| `--name: must match ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$, got "NAME"` (exit 2) | the `--name` value is not a workspace name: 1 to 31 lower-case letters, digits and `-`, starting with a letter and not ending with `-`; `got ""` means an empty value, as from an unset shell variable; nothing was read or sent |
| `hvm.yaml: name: must match ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$, got ""` (exit 1) | the YAML has no `name` and no `--name` was given; pass `--name NAME`, on every command that reads this YAML |
| `invalid request: unsupported base image: alpine; supported families: debian, rhel` | the Dockerfile's base is not Debian, Ubuntu or RHEL family; change `FROM` |
| `sshd_config lacks Include /etc/ssh/sshd_config.d` | a release 8 RHEL-family image; use 9 or later |
| `build provisioning layer: default user "1001" does not exist in the image` | `USER` names a uid or name the image lacks; add the `useradd` |
| `invalid request: data mount /home is not a directory in the image` | the data mount path is a file or symlink in the image |
| `invalid request: hvm.yaml adds a data disk; run hvm rebuild` | `resize` cannot add `data`; use `rebuild`, or `hvm apply`, which plans it |
| `invalid request: hvm.yaml has no data disk but the workspace has one; run hvm rebuild --drop-data to lose /home, or hvm apply --dry-run to see the plan` | `rebuild` or `resize` from a YAML without `data` for a workspace that has the disk; put `data` back, or `hvm rebuild --drop-data -f hvm.yaml` to remove the disk and everything on it, after `hvm snapshot take` if it matters |
| `data disk would be dropped; run with --drop-data to lose /home` (apply, exit 1) | printed after the plan; nothing ran; the YAML no longer declares `data`; put it back, or `hvm apply --drop-data -f hvm.yaml` to lose the disk, after `hvm snapshot take` if it matters |
| `apply stopped at STEP; run hvm apply again to continue` (exit 1, 125 when the connection to hvmd was lost) | the `hvm:` line above it is the failed step's own, as its command prints it; fix that, then `hvm apply` again plans from the workspace's state now and carries on |
| `secret NAME: variable VAR is not set` | the source did not resolve on this machine; set it or fix `hvm.secrets.yaml` |
| `hvm.secrets.yaml: secret NAME is not declared in hvm.yaml` | declare it under `secrets` or remove the entry |
| `secret NAME: not an openssh private key` | a secret flagged `ssh_key: true` holds something other than a private key, OpenSSH or PEM; point its source at the private key, not the `.pub`; `hvm secrets --check` shows it as `missing: not an openssh private key` |
| `secret NAME: key has a passphrase; give it as passphrase beside the source, or decrypt a copy with ssh-keygen -p` | a flagged key is encrypted and is never prompted for; give the entry a `passphrase:` source beside its own in `hvm.secrets.yaml`, as `passphrase: {env: KEY_PASS}`, which the CLI uses to decrypt the key on this machine and never sends, or run `ssh-keygen -p` on a copy and point `file:` at the copy |
| `secret NAME: wrong passphrase` | the `passphrase` source resolved but does not decrypt the key; fix the source; `hvm secrets --check` shows `missing: wrong passphrase` and exits 1, even for an optional entry |
| `secret NAME: passphrase: variable VAR is not set`, `secret NAME: passphrase: value is empty` | the passphrase's own source did not resolve, or a file held nothing but a newline; an optional secret is skipped instead, as for its own source |
| `hvm.yaml: secrets[0].passphrase: needs ssh_key`, `hvm.secrets.yaml: secret NAME: passphrase: needs ssh_key` | only a key flagged `ssh_key: true` takes a passphrase; flag it, or drop the passphrase; a `build_only` key cannot take one, so decrypt a copy |
| `secrets[0].passphrase: passphrase is not allowed here`, `secret NAME: passphrase: value is not allowed here; put it in hvm.secrets.yaml` | a passphrase has no passphrase of its own, and a `value:` passphrase belongs in `hvm.secrets.yaml` only |
| `invalid request: secrets and environment do not fit the setup frame of 2 MiB` | the secrets, the YAML's `env` and the image's `ENV` exceed the one 2 MiB frame a start sends; nothing was stored, though `create` and `rebuild` refuse only after the build; shrink the secrets or the environment |
| `secret NAME: not set, skipped` (stderr, no `hvm:`) | an `optional: true` secret did not resolve; the command went on without it |
| `hvm.yaml: hooks.on_create[1]: command is empty`, `... command is longer than 4096 bytes`, `hooks.on_start: 65 commands is over the limit of 64` | fix the hook list; an unknown hook name is the YAML decoder's `field on_stop not found in type api.Hooks` |
| `hvm.yaml: hooks.on_data_create: needs a data disk` | the hook runs once per data disk, so it needs a `data` key; add `data: {}` or move the commands to `on_create` |
| `hvm.yaml: env.NAME: name must match [A-Za-z_][A-Za-z0-9_]*` | an `env` name is letters, digits and `_`, not starting with a digit |
| `hvm.yaml: env.HOME: name is reserved` | `HOME`, `USER`, `HVM_WORKSPACE`, `HVM_HOOK`, `SSH_AUTH_SOCK` and `SSH_AUTH_SOCK_FORWARDED` are the agent's; `PATH`, `LANG` and `TERM` may be set |
| `hvm.yaml: env.X: value is longer than 4096 bytes`, `env: 65 entries is over the limit of 64` | shorten the value or the list; a long value belongs in a file the Dockerfile copies in, and a private one in `secrets` |
| `hvm.yaml: workdir: must be an absolute path or start with ~/` | give `/abs/dir`, `~/` for the home or `~/dir`, clean, no trailing `/` after a directory and no `..` |
| `hvm.yaml: hooks.env.HOME: name is reserved`, `hooks.env.NAME: name must match [A-Za-z_][A-Za-z0-9_]*`, `hooks.env.X: value is longer than 4096 bytes`, `hooks.env: 65 entries is over the limit of 64`, `hooks.workdir: must be an absolute path or start with ~/` | `hooks.env` and `hooks.workdir` follow the rules of `env` and `workdir` |
| `on_create 1/1: guest unreachable: dir /home/dev/app: stat /home/dev/app: no such file or directory` (start, exit 1) | `hooks.workdir` does not exist when the command starts; unlike `workdir` it never falls back to the home; make the directory in the Dockerfile or an earlier hook, or change the key, then `hvm apply`; the hook stays pending; `hvm exec --workdir` fails the same way with exit 125 |
| `bad env entry "X"` | the agent refused an exec request whose `env` entry has no `=` or a bad name; hvmd never sends one, so it means a mismatched client |
| `hvm.yaml: hooks.timeout: must be a positive duration such as 10m` | `timeout` takes a Go duration above zero, `30s`, `10m`, `1h30m`; leave it out for no limit |
| `hvm.yaml: secrets[0]: build_only takes no export, path, owner, mode or ssh_key` | a build-only secret never reaches the guest; drop the other keys, or drop `build_only` |
| `hvm.yaml: secrets[0].path: "etc/key" is not absolute; use /... or ~/...` | give `/abs/path` or `~/path` |
| `hvm.yaml: secrets[0].path: /var/lib/hvm/paths is inside /var/lib/hvm` | `/run/hvm`, `/var/lib/hvm`, `/proc`, `/sys` and `/dev` are refused; `secrets[0].path: must not contain a newline` likewise |
| `hvm.yaml: secrets[1].path: duplicate of secrets[0]` | two entries give the same `path` for the same owner; a `~/` path is compared with its `owner`, so `~/k` for two owners, or `~/k` and `/root/k`, do not collide; an absolute path collides whoever owns it |
| `hvm.yaml: secrets[0].owner: needs path`, `secrets[0].mode: "0200" is not three or four octal digits from 0400 to 0777` | `owner` and `mode` only go with `path`; the mode must leave the owner able to read |
| `on_create 2/2 failed: exit status 1; workspace is running` (start, exit 1) | a hook command failed; the workspace is `running` with `create_pending` kept; look with `hvm exec`, fix, `hvm stop` and `hvm start` reruns `on_create` |
| `on_data_create 1/1 failed: exit status 1; workspace is running` (start, exit 1) | a data-disk hook command failed; the workspace is `running` with `data_create_pending` kept; fix the command or what it needs, then `hvm apply`, which reruns the hook from its first command: a fix outside `hvm.yaml` plans `stop: on_data_create pending`, `secrets: N declared` when secrets are declared, and `start`; a fix in the hook plans `stop: workspace is running`, `resize: hooks`, the secrets step and `start` |
| `on_create 1/1: timed out after 10m; workspace is running` (start, exit 1) | a hook command ran past `hooks.timeout` and was terminated; as a failed command: the workspace is `running`, `create_pending` kept; raise the timeout or fix the command, then `hvm apply` |
| `on_secrets 1/1 failed: exit status 1; secrets delivered` (secrets, exit 1) | the new values are in place; the `on_secrets` command failed; fix what it needs, then the same `hvm secrets` again delivers and reruns the hook, since hvmd remembers the failure, instead of printing `unchanged`; the next start reruns it too, after its other hooks, and a fix in the hook itself goes through `hvm apply`, whose `resize: hooks` and `start` rerun it |
| `on_secrets 1/1 failed: exit status 1; workspace is running` (start, exit 1) | a start ran the `on_secrets` an earlier delivery left pending, after its other hooks, and it failed; the record stays, so fix it and the next start or `hvm secrets` reruns it |
| `on_start 1/1: guest unreachable: <message>` | the hook could not reach the agent; the workspace is running, check `hvm logs NAME` |
| `on_create 2/2 interrupted` (hvmd's log; the client exited 130 on Ctrl-C) | the hook was terminated in the guest; `create_pending` is kept, so the next start reruns it |
| `agent: setup failed: secret NAME: owner alice: unknown user` | the `owner` of a secret's `path` does not exist in the guest; add the user or fix `owner` |
| `quota exceeded: ...` | the user's per-host quota (workspaces, vcpus, memory, disk, snapshots or 32 open sessions); free something or ask the admin |
| `workspace already exists` (create), `workspace NAME already exists` (clone) | pick another name or `hvm rm` the old one |
| `wrong workspace state: workspace is starting` | wait for the start to return, then retry |
| `wrong workspace state: workspace is suspended; run hvm stop first` | `hvm stop NAME` discards the suspended memory, then rebuild or resize |
| `wrong workspace state: workspace is running; run hvm stop first` | `restore` needs a stopped workspace |
| `wrong workspace state: workspace is snapshotting` | a `snapshot take` is copying; retry in a moment |
| `wrong workspace state: data disk is missing; run hvm rebuild` | the host lost `data.ext4`; rebuild seeds a new one |
| `wrong workspace state: snapshot was taken with firecracker X on kernel Y; run hvm stop, then hvm start` | the host was upgraded; the suspended memory cannot resume, a cold boot keeps the disks |
| `wrong workspace state: no balloon device: stop and start NAME` | `hvm reclaim` on a workspace booted, or suspended, before the host's upgrade to a release with memory reclaim; `hvm stop NAME && hvm start NAME` gives it the device |
| `wrong workspace state: workspace is stopped` | `exec` and `reclaim` need a running workspace; `hvm start NAME` first; a stopped or suspended one holds no memory to reclaim |
| `workspace busy: NAME` | another command on it is running, `hvm start` included while its hooks run; wait for it to return |
| `workspace is stopped` (ssh, forward) | `hvm start NAME` first |
| `agent: sshd did not answer within 30s` | the image's sshd never came up; `hvm logs NAME` shows the boot; do not mask `ssh.service` |
| `agent: setup failed: ...` | the data disk mount or a secret write failed in the guest; the message says which |
| `agent: setup did not answer within 30s` | the agent answered but its setup hung; `hvm logs NAME` shows the boot |
| `read os-release: ...` | the image has no `/etc/os-release`, as one `FROM scratch`; use a supported base |
| `data.ext4 is 25 GiB on disk; refusing to shrink it to 22 GiB; set size_gib to at least 25` | a cut-off grow left the file larger than the YAML; raise the size as told |
| `agent: protocol N not supported; run hvm rebuild` | the workspace was built by an older agent, as `agent: protocol 10 not supported; run hvm rebuild` for one built before `hooks.env` and `hooks.workdir`, protocol 9 before `env` and `workdir`, or protocol 8 before the in-guest ssh agent; `hvm apply` plans the rebuild as `rebuild: agent outdated`, or `hvm stop`, `hvm rebuild -f hvm.yaml`, `hvm start` |
| `guest unreachable: protocol N not supported; run hvm rebuild` | same, on a workspace that was running during the upgrade |
| `connection to guest lost` (exit 125) | the workspace stopped, suspended or hvmd restarted during the session; the command in the guest is terminated |
| `secrets stored; delivery failed: ...; they apply at the next start` | values saved; the running guest did not take them; the same `hvm secrets` again redelivers them and runs `on_secrets`, or `hvm stop && hvm start` delivers them and runs `on_secrets` after the other hooks |
| `build user image: remove build secrets: <error>` | the build passed but hvmd could not remove the build's secret files, so it failed the build; tell the host's admin |
| `failed to parse NAME: ssh: no key found` (build output) | a `--mount=type=ssh,id=NAME` is fed a secret that is not a private key; point its source at the private key |
| `unset ssh forward key NAME` (build output) | a `--mount=type=ssh,id=NAME,required=true` has no secret `NAME`, as an optional one that was skipped; declare it or make it resolve |
| `remove orphan data disk: <error>` (rebuild) | a `data.ext4` the workspace no longer names could not be removed before the build; tell the host's admin |
| `snapshot LABEL not found` | no ready snapshot of that label for this user; `hvm snapshot ls` |
| `snapshot LABEL already exists` | labels are unique per user; pick another or `hvm snapshot rm` |
| `invalid request: label: must match ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$` | labels follow workspace name rules |
| `stop: hvm-vm-ID: unit still active after kill` | the VM would not die; wait for the unit to go, later commands then clean up |
| `connect to HOST: ssh exited with status 255` | the context's ssh login fails; fix `ssh HOST` first |
| `hvm is not installed on HOST` | `hvm` is not on sshd's PATH on the remote host |
| `start: stream ended without a result`, `secrets: ...` likewise | the laptop's `hvm` is newer than the host's hvmd; use the CLI of the host's release |

## Behaviour worth knowing

- `hvm create` resolves secrets on the machine running `hvm`, sends values
  to hvmd, which stores them and delivers them at every start. The
  Dockerfile build gets every one as a BuildKit secret, read only by a
  step that mounts it, `RUN --mount=type=secret,id=NAME,required=true CMD`,
  at `/run/secrets/NAME`, and a `file:` secret holding a private key is
  offered to `RUN --mount=type=ssh,id=NAME` as an ssh agent. The stages
  that mount a secret or an ssh key and every stage that depends on one,
  through `FROM`, `COPY --from` or a `from=` mount option, run again on
  every build with `--no-cache-filter`; unrelated stages stay cached. An
  unnamed stage among them, or a `$VAR` reference in another stage, runs
  the whole build with `--no-cache`. Keep the step in a named stage, left
  behind, name the final stage, and copy the result out. `build_only: true`
  keeps a secret to the build: never stored, never in the guest, resolved
  on every `create`, `rebuild` and `apply`.
- In the guest: `/run/hvm/secrets/NAME` (0400, default user), `/run/hvm/env`
  with `export NAME='value'` lines (0440, root and the default user's
  group), sourced by login shells through `/etc/profile.d/hvm-secrets.sh`
  and injected into `hvm exec` for root and the default user. `/run/hvm` is
  a tmpfs; nothing reaches a disk, except a copy at a secret's `path`,
  written at every start and delivery and removed at the first start or
  delivery after the secret or its `path` leaves the set (the agent lists
  the copies in `/var/lib/hvm/paths`; a rebuild loses the list, so a copy on
  the data disk dropped with a rebuild stays until removed by hand). A
  secret flagged `ssh_key: true`, a private key, OpenSSH or PEM, decrypted
  on the laptop when it has a `passphrase`, is also loaded into an ssh agent
  in the guest on `/run/hvm/ssh/agent.sock`, which exists only while a key
  is loaded; `/run/hvm/env` then exports `SSH_AUTH_SOCK` as that socket, so
  login shells, `hvm exec` and hooks use it, and a login with a forwarded
  agent keeps that one as `SSH_AUTH_SOCK_FORWARDED`. A non-login shell,
  `hvm ssh NAME -- cmd` among them, keeps the forwarded socket.
- Hooks run in the guest through hvmd, not through the CLI: after the boot,
  the data disk mount and the secrets, as `/bin/sh -c CMD`, default user, in
  `hooks.workdir`, else the directory `hvm exec` would pick, no terminal,
  stdin closed, the environment `hvm exec` gets and `HVM_HOOK`, a timeout
  only when `hooks.timeout` is set, each command ending as failed past it,
  the in-guest ssh agent when a key is flagged, never the laptop's. Output
  streams through `hvm start` after `hvm: on_create 1/2: CMD` marker lines.
  The order is `on_create`, `on_data_create`, `on_start`. `on_create` runs
  at the first start after `create` or `rebuild` and until it succeeds;
  `on_data_create` at the first start after hvmd makes a data disk, at a
  create with `data`, a rebuild that adds it or one that recreates a missing
  `data.ext4`, and until it succeeds, never for a disk that already existed;
  both run on a resume when pending; `on_start` at every boot, never on a
  resume; `on_secrets` after `hvm secrets` delivers to a running workspace,
  and at a start, boot or resume, after the others when an earlier delivery
  or `on_secrets` failed, clearing that record once it succeeds.
  `hooks.workdir` is every hook command's directory, which must exist, and
  `hooks.env` adds variables to every hook command after the exported
  secrets, each value expanded against the environment so far, so
  `hooks.env: {PATH: $HOME/.local/bin:$PATH}` finds a tool an earlier hook
  installed; neither reaches `hvm exec` or login shells, and `hvm inspect`
  shows both under `hooks`. If hvmd restarts mid-hook the command is
  terminated and the workspace stays `running`; a cut-off `on_create` or
  `on_data_create` stays pending for the next start.
- Every exec, hooks included, builds its environment in this order, a later
  entry replacing an earlier one of its name: the agent's `PATH`, `HOME`,
  `USER`, `LANG` and `HVM_WORKSPACE` for the user; the image's `ENV` then
  the YAML's `env` in name order, from `/etc/hvm/env`, which the agent
  writes at every start with the YAML's values expanded for the default
  user; the exported secrets for root and the default user; `hooks.env` and
  `HVM_HOOK` for a hook and `TERM` under `-t`. A bare command is looked up
  along that `PATH`. Login shells source `/etc/hvm/env` through
  `/etc/profile.d/hvm-env.sh`, so their `PATH` becomes the image's; a
  non-login `hvm ssh NAME -- cmd` gets it through `bash -l`.
- `hvm exec` without `--user` runs as the image's `USER`, else root; the
  working directory is `--workdir`, which must exist, `'~/x'` quoted
  meaning `x` under the user's home in the guest, else the YAML's
  `workdir`, else the image's `WORKDIR`, `~/` taken from the user's home,
  when it is a directory, else the user's home, else `/`. A configured
  directory that does not exist yet falls back to the home without an
  error, the agent logging a warning in the guest's journal,
  `journalctl -u hvm-agent` there. `hvm ssh` always lands in the home. Stdin is
  forwarded when it is not a terminal; `--stdin` forces it. Ctrl-C or
  killing `hvm` terminates the command in the guest; a process that leaves
  the session's process group (`setsid`) survives.
- A YAML without `network.dns` gets the host's default, hvmd's
  `--default-dns`, `1.1.1.1` unless the admin set another list. hvmd fills
  it in, so after the admin changes it, `hvm apply` plans `resize: dns`
  for every such workspace; one whose YAML names its resolvers keeps
  them.
- The guest's address (`hvm ls`) is reachable from the host by the
  workspace's owner and root only, on any port the guest listens on for
  all interfaces; from a laptop through a context only `hvm forward`
  works. Guests cannot reach the host (except `hvm forward -R`) or each
  other; they reach the internet through NAT.
- The data disk is seeded once from the image's content at the mount, at
  create or at the rebuild that adds `data`, and is mounted by the agent
  during the start after the image's units have begun. A user added to the
  Dockerfile later has no home on it; create it in the guest.
- `hvm apply` plans, then runs, in this order and only as needed:
  `create: no such workspace`; `stop: workspace is running`,
  `stop: workspace is suspended`, `stop: on_create pending` or
  `stop: on_data_create pending`; `rebuild`
  with the first of `image unknown` (built before apply existed),
  `agent outdated` (built with an agent of another protocol than hvmd's,
  `agent_protocol` in `hvm inspect`), `build context changed`,
  `build secret changed` (a secret the Dockerfile mounts has a new value),
  `hvm.yaml adds a data disk`,
  `data disk dropped; /home will be lost`, `data disk is missing`;
  `resize: memory_mib 2048 to 4096, disk_gib 10 to 20` (also `vcpus`,
  `data.size_gib`, `data.mount /home to /srv`, `dns`, `hooks`, `env`,
  `workdir`);
  `secrets: N declared` whenever secrets other than `build_only` ones are
  declared and nothing is created or rebuilt, a no-op when the values are
  unchanged and no earlier delivery or hook failed;
  `secrets: none declared, N stored` when none are declared and the
  workspace stores N, the step clearing them, or
  `secrets: none declared, delivery pending` when such a clear failed at
  its delivery or `on_secrets`; `start` unless
  `--no-start`. Nothing to do but start prints
  `no changes for NAME`, so a second run with nothing edited prints it
  only for a YAML without runtime secrets; with secrets other than
  `build_only` ones declared it plans
  `secrets: N declared` alone, which prints `secrets of NAME unchanged`.
  Each step prints `apply: STEP`, then its output and line: `created`,
  `stopped`, `rebuilt`, `resized`,
  `secrets of NAME updated` or `unchanged`, `started`; the run ends with
  `applied NAME`. A suspended workspace with nothing to change is left
  suspended. The build context digest, `context_digest` in `hvm inspect`,
  covers file names, modes, link targets, sizes and contents, not times,
  so `touch` changes nothing.
- `hvm rebuild` needs the stopped workspace that `hvm.yaml` names and
  applies every change in the YAML, a new `ENV` or `WORKDIR` in the
  Dockerfile included; `hvm resize` applies resources, DNS, disk sizes,
  hooks, `env` and `workdir` in seconds, disks only grow. Neither starts the workspace.
  Removing `data` takes `hvm rebuild --drop-data`, which removes the data
  disk after the new root disk is in place; its contents are gone, and
  only a `hvm restore` of an earlier snapshot brings them back.
- `hvm secrets` with the names, values, export and `ssh_key` flags, paths,
  owners and modes hvmd already holds prints `secrets of NAME unchanged`:
  nothing is stored or delivered and `on_secrets` does not run. After a
  failed or cut-off delivery or `on_secrets` hook, hvmd remembers it, and
  the same `hvm secrets` delivers and runs the hook again until both
  succeed, as the next start does. A YAML that declares no runtime secret
  makes `hvm secrets` clear the stored ones, `updated`, or print `unchanged`
  when none are stored. A key under a passphrase takes a `passphrase` source
  beside its own; the CLI decrypts the key and never sends the passphrase,
  and the decrypted key is the same bytes every run, so a rerun prints
  `unchanged`. `hvm secrets --check` needs no hvmd, so an unknown
  `--context` does not stop it.
- `hvm snapshot take` on a running workspace pauses it for the copy
  (processes and sessions stall and continue; new sessions refused). It
  holds disks, spec, default user, secrets and host key, no memory. A
  clone is a new stopped workspace with its own address; a restore
  replaces a stopped workspace's disks and keeps its vcpus, memory, DNS and
  secrets. Snapshots survive `hvm rm` of their source.
- `hvm suspend` keeps processes, and the agent steps the guest clock
  forward to the host's at every resume; it costs a memory-sized file
  under the snapshot quota.
  `hvm stop` on a suspended workspace discards that memory; disks keep what
  was written before the suspend.
- Every VM boots with a balloon device with free page reporting, so memory
  the guest frees goes back to the host within seconds. `hvm reclaim NAME`
  squeezes a running workspace: the balloon inflates, the guest drops its
  coldest file cache, and the balloon is let go at once, the guest keeping
  all its memory and a reserve of an eighth of it, at least 128 MiB. It
  prints `reclaimed N MiB from NAME`, or `nothing to reclaim from NAME`
  under 64 MiB, exit 0 both ways. hvmd does the same by itself while the
  host's available memory is below its `--reclaim-below-mib`, and never
  makes another command fail as busy for it. `hvm inspect NAME` on a
  running workspace shows `memory`: `host_mib`, the anonymous resident
  memory of the VM's Firecracker process, `balloon`, and with the device
  `guest_total_mib`, `guest_available_mib`, `guest_cache_mib` and
  `guest_free_mib` as the guest's balloon last reported them, left out
  until its first report.
- Restarting hvmd leaves running workspaces running; a session open during
  the restart ends with `connection to guest lost`. A host reboot leaves
  workspaces `stopped` or `suspended`; start them again.
- A guest `reboot` stops the workspace; `hvm start` boots it again.
- `hvm ls` columns: NAME STATE ADDRESS VCPUS MEMORY DISK (`10+20 GiB` with a
  data disk), plus OWNER for root or through a context.
