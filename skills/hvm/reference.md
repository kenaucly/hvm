# hvm reference: errors and behaviour

Every error prints as `hvm: <message>` on stderr. The table gives the
remedy; `hvm inspect NAME` shows `last_error` for a failed start.

## Errors

| Message | Cause and remedy |
| --- | --- |
| `no -f given and no hvm.yaml in the current directory` (exit 2) | run from the directory holding `hvm.yaml` or pass `-f PATH` |
| `invalid request: unsupported base image: alpine; supported families: debian, rhel` | the Dockerfile's base is not Debian, Ubuntu or RHEL family; change `FROM` |
| `sshd_config lacks Include /etc/ssh/sshd_config.d` | a release 8 RHEL-family image; use 9 or later |
| `build provisioning layer: default user "1001" does not exist in the image` | `USER` names a uid or name the image lacks; add the `useradd` |
| `invalid request: data mount /home is not a directory in the image` | the data mount path is a file or symlink in the image |
| `invalid request: hvm.yaml adds a data disk; run hvm rebuild` | `resize` cannot add `data`; use `rebuild` |
| `secret NAME: variable VAR is not set` | the source did not resolve on this machine; set it or fix `hvm.secrets.yaml` |
| `hvm.secrets.yaml: secret NAME is not declared in hvm.yaml` | declare it under `secrets` or remove the entry |
| `quota exceeded: ...` | the user's per-host quota (workspaces, vcpus, memory, disk, snapshots or 32 open sessions); free something or ask the admin |
| `workspace already exists` (create), `workspace NAME already exists` (clone) | pick another name or `hvm rm` the old one |
| `wrong workspace state: workspace is starting` | wait for the start to return, then retry |
| `wrong workspace state: workspace is suspended; run hvm stop first` | `hvm stop NAME` discards the suspended memory, then rebuild or resize |
| `wrong workspace state: workspace is running; run hvm stop first` | `restore` needs a stopped workspace |
| `wrong workspace state: workspace is snapshotting` | a `snapshot take` is copying; retry in a moment |
| `wrong workspace state: data disk is missing; run hvm rebuild` | the host lost `data.ext4`; rebuild seeds a new one |
| `wrong workspace state: snapshot was taken with firecracker X on kernel Y; run hvm stop, then hvm start` | the host was upgraded; the suspended memory cannot resume, a cold boot keeps the disks |
| `workspace busy: NAME` | another command on it is running; wait |
| `workspace is stopped` (ssh, forward) | `hvm start NAME` first |
| `agent: sshd did not answer within 30s` | the image's sshd never came up; `hvm logs NAME` shows the boot; do not mask `ssh.service` |
| `agent: setup failed: ...` | the data disk mount or a secret write failed in the guest; the message says which |
| `agent: setup did not answer within 30s` | the agent answered but its setup hung; `hvm logs NAME` shows the boot |
| `read os-release: ...` | the image has no `/etc/os-release`, as one `FROM scratch`; use a supported base |
| `data.ext4 is 25 GiB on disk; refusing to shrink it to 22 GiB; set size_gib to at least 25` | a cut-off grow left the file larger than the YAML; raise the size as told |
| `agent: protocol N not supported; run hvm rebuild` | the workspace was built by an older agent; `hvm stop`, `hvm rebuild -f hvm.yaml`, `hvm start` |
| `guest unreachable: protocol N not supported; run hvm rebuild` | same, on a workspace that was running during the upgrade |
| `connection to guest lost` (exit 125) | the workspace stopped, suspended or hvmd restarted during the session; the command in the guest is terminated |
| `secrets stored; delivery failed: ...; they apply at the next start` | values saved; the running guest did not take them; `hvm stop && hvm start` delivers them |
| `snapshot LABEL not found` | no ready snapshot of that label for this user; `hvm snapshot ls` |
| `snapshot LABEL already exists` | labels are unique per user; pick another or `hvm snapshot rm` |
| `invalid request: label: must match ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$` | labels follow workspace name rules |
| `stop: hvm-vm-ID: unit still active after kill` | the VM would not die; wait for the unit to go, later commands then clean up |
| `connect to HOST: ssh exited with status 255` | the context's ssh login fails; fix `ssh HOST` first |
| `hvm is not installed on HOST` | `hvm` is not on sshd's PATH on the remote host |

## Behaviour worth knowing

- `hvm create` resolves secrets on the machine running `hvm`, sends values
  to hvmd, which stores them and delivers them at every start. The build
  never sees them: install private dependencies after `hvm start`, inside
  the guest, not in the Dockerfile.
- In the guest: `/run/hvm/secrets/NAME` (0400, default user), `/run/hvm/env`
  with `export NAME='value'` lines (0440, root and the default user's
  group), sourced by login shells through `/etc/profile.d/hvm-secrets.sh`
  and injected into `hvm exec` for root and the default user. `/run/hvm` is
  a tmpfs; nothing reaches a disk.
- `hvm exec` without `--user` runs as the image's `USER`, else root; the
  working directory is the user's home unless `--workdir`. Stdin is
  forwarded when it is not a terminal; `--stdin` forces it. Ctrl-C or
  killing `hvm` terminates the command in the guest; a process that leaves
  the session's process group (`setsid`) survives.
- The guest's address (`hvm ls`) is reachable from the host by the
  workspace's owner and root only, on any port the guest listens on for
  all interfaces; from a laptop through a context only `hvm forward`
  works. Guests cannot reach the host (except `hvm forward -R`) or each
  other; they reach the internet through NAT.
- The data disk is seeded once from the image's content at the mount, at
  create or at the rebuild that adds `data`, and is mounted by the agent
  during the start after the image's units have begun. A user added to the
  Dockerfile later has no home on it; create it in the guest.
- `hvm rebuild` needs the stopped workspace that `hvm.yaml` names and
  applies every change in the YAML; `hvm resize` applies resources, DNS and
  disk sizes in seconds, disks only grow. Neither starts the workspace.
- `hvm snapshot take` on a running workspace pauses it for the copy
  (processes and sessions stall and continue; new sessions refused). It
  holds disks, spec, default user, secrets and host key, no memory. A
  clone is a new stopped workspace with its own address; a restore
  replaces a stopped workspace's disks and keeps its vcpus, memory, DNS and
  secrets. Snapshots survive `hvm rm` of their source.
- `hvm suspend` keeps processes and clocks jump forward on resume (x86_64
  `tsc` hosts); it costs a memory-sized file under the snapshot quota.
  `hvm stop` on a suspended workspace discards that memory; disks keep what
  was written before the suspend.
- Restarting hvmd leaves running workspaces running; a session open during
  the restart ends with `connection to guest lost`. A host reboot leaves
  workspaces `stopped` or `suspended`; start them again.
- A guest `reboot` stops the workspace; `hvm start` boots it again.
- `hvm ls` columns: NAME STATE ADDRESS VCPUS MEMORY DISK (`10+20 GiB` with a
  data disk), plus OWNER for root or through a context.
