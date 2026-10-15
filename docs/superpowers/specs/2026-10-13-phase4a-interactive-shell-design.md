# HVM phase 4a: interactive shell

2026-10-13. Phase 4a of `docs/ROADMAP.md`: PTY exec in the agent, `hvm ssh` through a `ProxyCommand` stream to an sshd in the guest, the guest user convention phase 2b deferred, and the agent's shutdown ordering behind README smoke check 9. Builds on `2026-10-13-phase2b-guest-agent-exec-design.md` (the frame protocol), `2026-10-13-phase2c-consolidation-design.md` (session cap, flow control deferred here) and `2026-10-13-phase3-remote-contexts-design.md` (contexts, the ssh tunnel). This spec is executed as two plans; see "Execution" at the end.

## Goal

A daily-usable interactive shell with correct terminal behaviour, locally and through a phase 3 context, plus a real sshd in the guest so editors connect over remote-SSH. Done when, on a KVM host with Docker: `hvm exec -t demo -- bash` gives a prompt, `stty size` follows the window, Ctrl-C interrupts a `sleep` at that prompt, and `exit 3` exits 3; `hvm ssh demo` logs in as the image's `USER` (root when it has none) with no setup; `hvm ssh-config demo >> ~/.ssh/config` makes `ssh demo.default.hvm` and an editor's remote-SSH work; both work through a context from a laptop; and `hvm stop demo` during an exec always ends it with `connection to guest lost` (smoke check 9 loses its caveat).

## Decisions carried in

Decided during design on 2026-10-13:

- **Scope is PTY exec and a guest sshd**, in one spec and one protocol bump, executed as two plans. Each bump forces users to re-create workspaces until 4b's rebuild exists, so the two halves share `Protocol = 2`.
- **Default user is the image's `USER`, else root**, and a context entry may name a `user` that overrides it for every workspace reached through that context. Precedence: `--user`, the context's `user`, the image's `USER`, root. The data disk (4b) is owned by the default user.
- **hvmd-managed keys, baked at create.** One ed25519 client keypair per owner uid on the host, one host keypair per workspace, both written into the provisioning layer. The CLI fetches the client private key and the host public key over the already-authenticated hvmd connection. No agent file operation, no first-boot key generation; rotation is a rebuild (4b).
- **sshd is reached through the agent over vsock**, not over the tap network: a `Connect` session that dials a guest port and relays bytes. sshd listens on loopback only. 4b's port forwarding uses the same session kind. Amended in 4b-2: port forwarding rides ssh through `hvm forward` instead; the connect session kind still serves only port 22.
- **No `Signal` frame.** With a pty, Ctrl-C is a byte the pty's line discipline turns into SIGINT. Without one, today's behaviour stays: Ctrl-C ends `hvm` with 130 and the disconnect terminates the command. Through a context Ctrl-C also kills the tunnel, so a forwarded signal could never be reliable there.
- **Stdin flow control ships here**, as 2c promised: a credit window granted by the agent.
- **Linux and macOS with the system OpenSSH client**, as in phase 3.

Out of scope: port forwarding beyond port 22, the data disk, rebuild, secrets (all 4b); the embedded ssh client and Windows (later); `hvm ssh` to a workspace created before this phase (its agent speaks protocol 1 and `hvm start` refuses it; re-create until 4b). Amended in 4a-2: no workspace created before 4a-2, under 4a-1 included, has a host key, so `hvm start` refuses it at once with `wrong workspace state: workspace has no host key; re-create it` (409) and boots nothing; re-create it as well.

## Wire protocol (`agent/wire`), `Protocol = 2`

Same framing: type byte, 4-byte big-endian length, payload of at most 64 KiB. An agent announcing protocol 1 fails `hvm start` with the existing `agent: protocol 1 not supported`.

The first frame after `Hello` selects the session kind:

| Frame | Direction | Payload |
| --- | --- | --- |
| `Exec` (2) | host → agent | JSON `ExecRequest`, now `{"argv", "user", "dir", "pty": bool, "term": "xterm-256color", "rows": R, "cols": C}`; `term`, `rows`, `cols` only matter with `pty` |
| `Connect` (9) | host → agent | JSON `{"port": 22}` |
| `Connected` (10) | agent → host | none; after it the connection is a raw byte pipe both ways, no framing, backpressure is TCP's |
| `Resize` (11) | host → agent | JSON `{"rows": R, "cols": C}`; ignored without a pty |
| `Credit` (12) | agent → host | JSON `{"bytes": N}`: the host may send N more bytes of `Stdin` |

`Hello`, `Stdin`, `StdinEOF`, `Stdout`, `Stderr`, `Exit`, `Error` are unchanged. With `pty` the command's three descriptors are the pty, output arrives as `Stdout` frames only and `Stderr` is never sent. The protocol accepts any `port`; hvmd decides which ports a client may ask for. The JSON types `Connect`, `Size` (shared by `Resize` and the request's size) and `Credit` live in `agent/wire` beside the existing ones.

Flow control: the agent sends `Credit{262144}` right after accepting an `Exec`, and another `Credit{65536}` each time 64 KiB more have been written into the command. The host never has more unacknowledged `Stdin` bytes in flight than granted; a host that exceeds the window gets `Error` `stdin window exceeded` and the session ends. hvmd copies frames without reading `Credit` or `Resize`.

## The agent (`agent`, `cmd/hvm-agent`)

**PTY sessions.** `ExecRunner.Start` with `Pty` opens a pty pair with `golang.org/x/sys/unix` (`posix_openpt`, grant, unlock, `TIOCSWINSZ` with the request's size), starts the command with the slave as stdin, stdout and stderr, `Setsid` and `Setctty`, and `TERM` from the request (`xterm` when empty). `Process` gains `Resize(rows, cols uint16) error`, a no-op without a pty. Output is read from the master; `EIO` on the master after the child exits is the normal end. The disconnect path sends SIGHUP instead of SIGTERM to a pty session, as a terminal hangup would, then SIGKILL after 5 s as for pipes; `Wait` closes the master so an escaped child's next write fails. `Signal` with a pty sends to the session leader's process group, as it does for pipes; the disconnect path must end the whole session, including a job-control shell whose foreground job has died. The agent's user lookup accepts a numeric uid as well as a name.

**Connect sessions.** After `Hello`, a `Connect` frame makes `Serve` dial `127.0.0.1:port` with a 5 s timeout and answer `Connected`, or `Error` with `connect 127.0.0.1:22: connection refused` (the dial error's text) and end the session. After `Connected` it copies bytes both ways until either side closes, then closes the other. The relay closes both ends when either direction ends, so a host must not rely on a half-close to collect the guest's reply (a note for the 4a-2 `dial-guest` design). Nothing is interpreted. The accept loop, EMFILE handling and session accounting are shared with exec.

**Flow control.** The stdin queue keeps the window described above and is thereby bounded.

**Shutdown ordering.** `hvm-agent.service` gains `KillMode=mixed` and `TimeoutStopSec=10`, so on guest shutdown systemd signals only the agent. The unit also declares `Conflicts=shutdown.target` and `Before=shutdown.target`, because `DefaultDependencies=no` drops the implicit ones and without them systemd never stops the agent as a unit on poweroff. On SIGTERM the agent first closes every session's connection without writing `Exit` (with `KillMode=mixed` only the agent is signalled, so an `Exit` that races the cancel can only come from a command that finished on its own, and its real code is the right answer), then terminates the commands as the disconnect path does, and exits. The client therefore always sees `connection to guest lost`.

## hvmd (`manager`, `daemon`, `guest`, `api`, `store`)

**Keys.** `Create` ensures the owner's keypair at `/var/lib/hvm/keys/<uid>/id_ed25519` and `.pub` (0700 directory, 0600 files, root-owned) and generates the workspace's host keypair at `/var/lib/hvm/vms/<id>/ssh_host_ed25519_key` and `.pub`. `crypto/ed25519` generates, `golang.org/x/crypto/ssh` encodes (OpenSSH private key PEM, authorized-keys line); this is the one new dependency. `Remove` deletes the host key with the VM directory; the owner's keypair outlives workspaces.

**Default user.** After the user image is built, `docker image inspect --format {{.Config.User}}` gives the default user: `user:group` cut at the colon, empty is root, a name or a numeric uid as the Dockerfile wrote it. Amended in 4a-2: a numeric uid is resolved to its name with `docker run --rm --network none --entrypoint getent <tag>:user passwd <uid>` before it is stored, because sshd looks users up by name, and stays digits when the lookup fails or prints nothing. It is stored in a new `default_user` column (migration adds it, empty for existing rows) and shown as `api.Workspace.DefaultUser` (`"root"` when empty). `Manager.Exec` fills an empty `User` in the request with it before sending to the agent, so the agent keeps "empty means root" and the CLI sends what the user asked.

**API.** `api.Workspace` gains `DefaultUser` and `HostKey` (the `ssh-ed25519 AAAA...` public line, read from the VM directory). `GET /v1/ssh-key` returns `api.SSHKey{"private": PEM, "public": LINE}` for the caller's uid; root may pass `?owner=UID` as with every other request. `POST /v1/workspaces/{name}/connect` with body `{"port": 22}` and `Upgrade: hvm-connect/1`: `Manager.Connect(ctx, uid, name, port) (io.ReadWriteCloser, error)` claims a session slot, dials the agent, sends `Connect`, waits for `Connected` or `Error`; every failure is a JSON error before the upgrade (400 `port 22 only`, 404, 409 state as for exec, 502 with the agent's message), then the handler writes `101` and copies bytes both ways until either side ends. Amended in 4a-2: the 502's message is wrapped as `guest unreachable: <agent message>`, like every guest failure. A connect session takes a slot in the same per-owner cap as execs: `--max-execs` is renamed `--max-sessions` (default 32, 0 unlimited), `Quota.Sessions`, and the message is `quota exceeded: sessions: 32 open`.

**Start.** The `agent` stage continues after the first hello: it sends `Connect 22` on a fresh connection every 200 ms until `Connected` or until the stage's 30 s budget ends, then fails with `agent: sshd did not answer within 30s`, handled like every failed stage. `running` means `hvm ssh` works. Amended in 4a-2: before booting, `Start` refuses a workspace without `<dir>/ssh_host_ed25519_key.pub` with `ErrState`, `workspace has no host key; re-create it`, leaving it `stopped` with its `last_error` unchanged, so the 30 s wait is left for an image with a host key but no working sshd.

**Exec relay.** Unchanged.

## Image provisioning (`image`)

The provisioning Dockerfile gains, in the HVM-owned layer:

Amended in 4a-2: the layer starts with `USER root` right after `FROM`, so a user Dockerfile ending in `USER dev` cannot make the `apt-get` step run as `dev`; the stored default user is unaffected, since `docker image inspect` reads it from `<tag>:user` before provisioning.

- `openssh-server` installed; `systemctl disable ssh.socket` (Ubuntu socket-activates sshd on all addresses, which would ignore the drop-in) and `systemctl enable ssh`. Amended in 4a-2: an `/etc/ssh/sshd_config` without `Include /etc/ssh/sshd_config.d/...`, as on older Debian bases, would ignore the drop-in too, so the build fails with `hvm: sshd_config lacks Include /etc/ssh/sshd_config.d`.
- `/etc/ssh/sshd_config.d/hvm.conf`:

  ```
  ListenAddress 127.0.0.1
  HostKey /etc/ssh/ssh_host_ed25519_key
  PasswordAuthentication no
  KbdInteractiveAuthentication no
  PermitRootLogin prohibit-password
  AuthorizedKeysFile /etc/ssh/authorized_keys.d/%u
  ```

- The generated host keypair copied to `/etc/ssh/ssh_host_ed25519_key` (0600) and `.pub` (0644); the other host keys the package generated are removed, so what hvmd recorded is what sshd offers.
- The owner's public key installed as `/etc/ssh/authorized_keys.d/root` and, when the default user is not root, as `/etc/ssh/authorized_keys.d/<name>`; files 0644 in a 0755 root-owned directory. A numeric default user is resolved with `getent passwd` at build time; a `USER` with no passwd entry fails the create with `default user "1001" does not exist in the image`. Amended in 4a-2: the `getent` line installs the file only when the resolved name is not root, `n=${u%%:*}; [ "$n" = root ] || install ...`, so an image with `USER 0` or `USER 0:0` builds.
- `hvm-agent.service` with `KillMode=mixed`, `TimeoutStopSec=10`, `Conflicts=shutdown.target` and `Before=shutdown.target`; the byte-for-byte unit test and the 2b spec's unit text change together.

The build context carries, beside the agent binary and the existing assets, the two public keys, the host private key and the drop-in. The context is private to the build and removed afterwards; the rootfs is per-VM and 0600 under `/var/lib/hvm/vms/<id>`, so the host private key inside it is as exposed as the disk itself, no more. `image.BuildRequest` gains `DefaultUser`, `HostKey`, `HostKeyPub` and `AuthorizedKey` (byte slices and the user string); `ProvisionDockerfile` takes the default user to write the right `authorized_keys.d` file. Amended in 4a-2: `image.BuildRequest` carries only the keys, `HostKey`, `HostKeyPub` and `AuthorizedKey`, and `Build` returns the default user, which it reads from the user image before building the provisioning layer for it.

## CLI, client and contexts (`cmd/hvm`, `client`, `contexts`)

**`hvm exec -t`** (`--tty`): requires `hvm`'s stdin and stdout to be terminals (`hvm: --tty needs a terminal`, exit 2), puts the terminal in raw mode (`golang.org/x/term`), sends `pty`, `term` from `$TERM` and the current size, turns SIGWINCH into `Resize`, and restores the terminal on exit however it ends. `--stdin` is implied. Exit code is the command's; 125 and 130 as today. Through a context this needs nothing more: `ssh -T` has no tty of its own and passes bytes.

**Client.** `Exec` keeps its signature and honours `Credit` (it stops reading stdin while the window is empty). New: `ExecTTY(ctx, name string, req wire.ExecRequest, tty io.ReadWriter, resize <-chan wire.Size) (int, error)`; `Connect(ctx, name string, port int) (io.ReadWriteCloser, error)`, which returns the hvmd error before the upgrade as a `*client.Error`; `SSHKey(ctx) (api.SSHKey, error)`.

**`hvm dial-guest NAME`**: the `ProxyCommand`. It resolves the endpoint like every other command (so `--context` and `$HVM_CONTEXT` apply, unlike `dial-stdio`), opens `Connect 22`, relays its stdin to the stream and the stream to its stdout, closes the stream's write side on stdin EOF, exits 1 with hvmd's message on an error before the upgrade and 0 when the stream ends. Amended in 4a-2: the upgraded stream has no half-close and the agent closes both ends when either side ends, so `dial-guest` does not close a write side on stdin EOF and keeps reading until the guest closes. Root may pass `--owner`.

**`hvm ssh [--user NAME] NAME [-- SSH-ARGS...]`**: fetches the workspace (for `DefaultUser` and `HostKey`); ensures `~/.config/hvm/ssh/<endpoint>/id_ed25519` (0600 in a 0700 directory; fetched with `SSHKey` when missing and never refreshed, delete it to refetch); rewrites the line for the alias `NAME.<endpoint>.hvm` in `~/.config/hvm/ssh/known_hosts` (0600) with the workspace's `HostKey`, replacing any existing line for that alias; then replaces itself (`syscall.Exec`) with the system `ssh`:

```
ssh -o ProxyCommand=hvm [--context X] dial-guest NAME
    -o HostKeyAlias=NAME.<endpoint>.hvm
    -o UserKnownHostsFile=~/.config/hvm/ssh/known_hosts
    -o StrictHostKeyChecking=yes -o IdentitiesOnly=yes
    -i ~/.config/hvm/ssh/<endpoint>/id_ed25519
    -l USER NAME.<endpoint>.hvm [SSH-ARGS...]
```

`<endpoint>` is the context name or `default`; `--context X` appears in the `ProxyCommand` only for a context. Amended in 4a-2: under `--owner UID` the identity directory and the alias are keyed by `<endpoint>_<uid>`, as in `~/.config/hvm/ssh/default_1000/id_ed25519` and `demo.default_1000.hvm`, so another owner's files never mix with the caller's own; context names cannot contain `_`, so no context's label matches another's under `--owner`. Amended in 4a-2: the `ProxyCommand` runs hvm by its absolute path and always pins the endpoint, with `--context NAME` (`default` included) or `--socket PATH`, then `--owner UID` when given, so it works whatever environment ssh or an editor runs it in. Amended in 4a-2: for that pin to hold, a `--socket` or `--context` flag beats the other's variable (`--context default` ignores `$HVM_SOCKET`, `--socket` ignores `$HVM_CONTEXT`), and only both flags, or both variables without a flag, are the usage error `--socket and --context are exclusive`. Terminal handling and the exit code are `ssh`'s (255 and its own message for a connection failure). Errors before the exec (unknown workspace, not running, key fetch) are `hvm`'s usual exit 1. Amended in 4a-2: `hvm ssh` and `hvm ssh-config` refuse a login user containing whitespace or a control character (`hvm: workspace NAME has an invalid default user "..."`, or `hvm: invalid user "..."` for one given by `--user` or the context; `hvm context add --user` refuses such a user up front with the same message and exit 2) and a host key containing a line break (`hvm: workspace NAME has an invalid host key`) before touching any file, and `ssh-config` skips such a workspace, as it does one without a host key, and exits 1 after printing the others. User precedence: `--user`, the context's `user`, `DefaultUser`. `--socket` and `$HVM_SOCKET` are honoured by passing `--socket PATH` to `dial-guest` in the `ProxyCommand`. Amended in 4c: the key is passed as `-o IdentityFile=PATH` rather than `-i PATH`, since OpenSSH checks a `-i` value verbatim yet still expands `%` tokens in it, so no escape fits it. Every path written into an option, in `ProxyCommand`, `UserKnownHostsFile` and `IdentityFile`, has `%` doubled, and the two files are double-quoted when they contain a space, here and in the `hvm ssh-config` stanza. The `known_hosts` rewrite holds an exclusive `flock` on `known_hosts.lock` beside it, left in place, so two `hvm ssh` started together keep both lines. A relative `--socket` or `$HVM_SOCKET` is made absolute before it is pinned in the `ProxyCommand`.

**`hvm ssh-config [NAME...]`**: prints, for each named workspace (every workspace at the endpoint when none is named), a stanza with the same options for `~/.ssh/config`, after writing the key and `known_hosts` files as `hvm ssh` does:

```
Host demo.default.hvm
    User root
    ProxyCommand /usr/local/bin/hvm --context default dial-guest demo
    HostKeyAlias demo.default.hvm
    UserKnownHostsFile /home/me/.config/hvm/ssh/known_hosts
    StrictHostKeyChecking yes
    IdentitiesOnly yes
    IdentityFile /home/me/.config/hvm/ssh/default/id_ed25519
```

Paths are absolute. A re-created workspace changes its host key; `hvm ssh` and `hvm ssh-config` rewrite the `known_hosts` line, so a stanza written once keeps working after a `hvm ssh-config` or `hvm ssh` refresh.

**Contexts.** `user:` is an optional field of a context entry; an entry named `default` may exist with only `user` set and applies to the local host; `hvm context add NAME URL [--socket PATH] [--user NAME]`; `hvm context ls` gains a USER column (empty when unset). Amended in 4a-2: the `default` entry is file-only, set by editing `contexts.yaml`, since `hvm context add` and `hvm context rm` refuse the name `default`. `contexts.Context` gains `User string`.

**README.** `hvm exec -t`, `hvm ssh`, `hvm ssh-config` and editor use in "Use the CLI" and "Use from a laptop"; `~/.config/hvm/ssh/` and `/var/lib/hvm/keys/` in "What lives on the host"; `--max-sessions`; smoke checks below; the "no interactive shell" and "stdin is buffered" limitations removed; the pre-4a workspace limitation reworded for protocol 2.

## Error handling

| Case | Result |
| --- | --- |
| Agent announces protocol 1 (pre-4a workspace) | `hvm start` fails `agent: protocol 1 not supported`; re-create until 4b's rebuild |
| Workspace without a host key (created before 4a-2) | Amended in 4a-2: `hvm start` fails at once, 409 `wrong workspace state: workspace has no host key; re-create it`, nothing booted, `last_error` unchanged |
| sshd not answering after the agent did | `hvm start` fails `agent: sshd did not answer within 30s`, VM killed, `last_error` set |
| `Connect` for a port other than 22 | 400 `port 22 only` |
| Guest refuses the connect | 502 `connect 127.0.0.1:22: connection refused`; `dial-guest` prints it, `ssh` exits 255 |
| `hvm exec -t` off a terminal | `hvm: --tty needs a terminal`, exit 2 |
| Host closes a pty exec | SIGHUP, SIGKILL after 5 s |
| Stdin beyond the credit window | `Error` `stdin window exceeded`, session ends, `hvm` exits 125 |
| 33rd open session (exec or connect) for one owner | 403 `quota exceeded: sessions: 32 open` |
| `hvm stop` during an exec | `hvm: connection to guest lost`, exit 125, every time |
| `hvm stop` during `hvm ssh` | `ssh`'s `Connection to demo.default.hvm closed`, exit 255 |
| `USER` with no passwd entry | create fails `default user "1001" does not exist in the image` |
| Workspace re-created, stale `~/.ssh/config` stanza | works after the next `hvm ssh` or `hvm ssh-config` rewrote `known_hosts`; before that `ssh` reports a changed host key, as it should |
| Private key missing on a second laptop | fetched on the first `hvm ssh` or `hvm ssh-config` there |
| `hvm ssh` with no `ssh` on PATH | `hvm: ssh not found in PATH`, exit 1 |

## Security notes

- The owner's private key is readable by root on the host and by the owner through the API; it is the same trust as the hvmd socket itself. On a laptop it sits under `~/.config/hvm/ssh/` with the modes `ssh` demands.
- sshd listens on loopback only; the tap network carries no ssh. A guest process can connect to its own sshd, which gains it nothing it does not have.
- `StrictHostKeyChecking yes` with a `known_hosts` hvmd populated: no trust-on-first-use prompt, ever.
- The build context holds the host private key for the duration of the build only, in a directory private to hvmd.

## Testing

All without root, KVM or vsock, with `-race`:

- `wire`: `Protocol == 2`, the new frames round-trip, `Type.String` names them.
- `agent`: pty sessions over `net.Pipe` with the real `ExecRunner`: `stty size` prints the request's size and the size after a `Resize`; input typed is echoed back; `exit 3` gives `Exit{3}`; `EIO` on the master is a clean end. Connect sessions against a `net.Listener` on loopback: bytes both ways, close in either direction propagates, a refused port answers `Error`. Credits: the first frame after accepting is `Credit{262144}`, a further `Credit{65536}` after 64 KiB were consumed, 256 KiB + 1 unacknowledged bytes end the session with `Error`. SIGTERM to the agent (its context cancelled) closes an open session without an `Exit` frame.
- `agent/exec.go`: a numeric user resolves.
- `image`: the Dockerfile text with the sshd lines and the right `authorized_keys.d` file for root and for a named user; the unit text; the four new files in the context with their modes.
- `manager`: the owner keypair is created once and reused across creates; the host keypair is per workspace and gone after `Remove`; the default user parsed from `root`, `""`, `vscode`, `vscode:vscode`, `1001`; `Exec` fills an empty user and leaves a given one; `Connect` refuses port 23 with `ErrPort` (400) and succeeds on 22 against a fake agent answering `Connected`; the start stage fails when the fake agent answers hello but never `Connected`; the cap counts an open connect and an open exec together.
- `daemon` and `client`: a connect round trip over `httptest` (101, bytes both ways, 400/409/502 before the upgrade); `GET /v1/ssh-key` returns the caller's key and root's `?owner`; `ExecTTY` sends `pty`, the size, a `Resize` from the channel, and stops sending stdin when the window is empty until a `Credit` arrives.
- `cmd/hvm`: under a fake `ssh` on PATH that records its argv, `hvm ssh` composes the option set above, writes the key (0600) and `known_hosts` line, and applies the user precedence (flag, context `user`, `DefaultUser`); `hvm ssh-config` prints the stanza; `--tty` is refused off a terminal; `dial-guest` relays and honours `--context`; `contexts` loads and saves `user`, accepts a `default` entry with only `user`.
- `store`: the migration adds `default_user` to an existing database.

Manual, on the development host after `scripts/install.sh`: the README smoke checks, with check 9 now deterministic, and new ones:

14. `hvm exec -t demo -- bash` gives a prompt; `stty size` matches the window and follows a resize; Ctrl-C at `sleep 100` returns to the prompt; `exit 3` exits `hvm` with 3.
15. `hvm ssh demo` logs in as the image's `USER` (root for the example) without prompts; `exit` ends it with 0; `hvm ssh demo -- id` prints the id.
16. `hvm ssh-config demo >> ~/.ssh/config`, then `ssh demo.default.hvm id` works, and an editor's remote-SSH to `demo.default.hvm` opens.
17. Through a context from another user or host, checks 14 and 15 again.
18. `hvm stop demo` during `hvm exec demo -- sleep 300` prints `connection to guest lost`, exit 125, in 10 of 10 runs.

## Execution

Two plans, each on its own branch, subagent-driven, with its own final review, e2e and merge:

1. **4a-1, PTY exec:** `agent/wire` protocol 2 with every frame of this spec, the agent's pty and connect sessions, credits, shutdown ordering and the unit changes, `--max-sessions`, `client.Exec` credits, `ExecTTY`, `hvm exec -t`. Done when smoke checks 14 and 18 pass, 18 numbered 15 in the README until 4a-2 adds 15 to 17. After this plan `hvm start` of a pre-4a workspace fails with `protocol 1 not supported`, so the README limitation changes here.
2. **4a-2, `hvm ssh`:** keys, default user and the store migration, image provisioning, `Manager.Connect` and the endpoint, start waiting for sshd, `client.Connect` and `SSHKey`, `dial-guest`, `hvm ssh`, `hvm ssh-config`, contexts `user`. Done when smoke checks 15 to 17 pass.
