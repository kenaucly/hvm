# HVM phase 2b: guest agent and `hvm exec`

2026-10-13. Completes step 2 of the "Suggested build order" in `2026-10-12-hvm-architecture.md`: the vsock guest agent and `exec`, on top of the hvmd core from `2026-10-12-phase2a-hvmd-core-design.md`.

## Goal

A small static agent, `hvm-agent`, baked into every workspace image and started early by systemd, talks to hvmd over vsock. hvmd uses it for two things: to know when a guest is up, and to run a command in the guest with stdin, stdout, stderr and the exit code streamed to the CLI. `running` comes to mean "the agent answered", and `hvm exec NAME -- CMD` is the first way to do work in a workspace.

Done when, on a KVM host with Docker: `hvm create` of the Ubuntu example bakes the agent in; `hvm start demo` returns once the agent has answered and fails, with the reason in `last_error` and the boot in `console.log`, if it never does; `hvm exec demo -- id` prints `uid=0(root)`; `hvm exec demo -- sh -c 'exit 3'` exits 3; `hvm exec demo -- cat < file | cmp - file` passes; `hvm exec --user nobody demo -- id` runs as nobody; killing the CLI during `hvm exec demo -- sleep 300` leaves no `sleep` in the guest; after `systemctl restart hvmd` the same exec works again; `hvm stop demo` during an exec ends it with `connection to guest lost`.

## Decisions carried in

From the architecture doc: a guest agent over vsock, hvmd the only thing that talks to VMs, Docker's upgrade-to-raw-stream pattern with explicit frames for stdin close and exit code. From phase 2a: owner from `SO_PEERCRED`, every host command through `run.Runner`, the jail root is the VM uid's and nothing read from it is trusted. Chosen for 2b during design:

- **Non-interactive exec only.** No PTY, no resize, no signal forwarding. The interactive shell is `hvm ssh` in phase 4.
- **Root by default, `--user NAME` for another guest user.** No guest user convention is decided here; the data disk and `hvm ssh` design in phase 4 decide that together.
- **Stdin is forwarded,** with end-of-file on the client closing the guest's stdin.
- **Start waits for the agent, bounded,** and a start whose agent never answers fails like any other failed boot stage.
- **The agent is baked into the image** by the provisioning layer, so a workspace keeps the agent it was created with until it is rebuilt (phase 4). A protocol number in the agent's hello keeps an old agent from failing oddly.
- **One frame protocol end to end.** The same framing runs between CLI and hvmd (after an HTTP upgrade) and between hvmd and the agent (over vsock), and hvmd copies frames without interpreting them.

Out of scope: PTY and `hvm ssh`, port forwarding, file copy, secrets, per-exec timeouts, limits on concurrent execs, agent upgrade in existing workspaces, remote contexts (phase 3).

## Components

- **`agent/wire`:** the frame codec shared by the client, hvmd and the agent.
- **`agent`:** the agent's session logic, testable without vsock or root; **`cmd/hvm-agent`:** the static binary that listens on vsock and runs sessions.
- **`guest`:** hvmd's side of vsock: dial through the jail's socket, read the hello, check the protocol.
- **`vmm`:** `Configure` adds the vsock device.
- **`image`:** the provisioning layer copies the agent and its unit into the image.
- **`manager`:** start's readiness stage and `Exec`.
- **`daemon`, `client`, `cmd/hvm`:** the upgraded exec endpoint and the `hvm exec` command.
- **`cmd/hvmd`, `scripts/install.sh`:** the `--agent` flag and the third binary.

## Wire protocol (`agent/wire`)

Every message is `type (1 byte) | length (4 bytes, big-endian) | payload`. A payload is at most 64 KiB (`MaxPayload = 64 << 10`); a decoder refuses a longer length with `ErrFrameTooLarge` and reports a stream that ends mid-frame as `io.ErrUnexpectedEOF`. `Encoder.Write(Frame) error` and `Decoder.Read() (Frame, error)` over an `io.Writer` and `io.Reader`; one `Frame{Type, Payload}` type. Frame types:

| Type | Direction | Payload |
| --- | --- | --- |
| `Hello` | agent → host | JSON `{"protocol": 1, "version": "<git describe>"}` |
| `Exec` | host → agent | JSON `{"argv": [...], "user": "", "dir": ""}` |
| `Stdin` | host → agent | bytes |
| `StdinEOF` | host → agent | none |
| `Stdout`, `Stderr` | agent → host | bytes |
| `Exit` | agent → host | JSON `{"code": N}` |
| `Error` | agent → host | JSON `{"message": "..."}` |

`Protocol = 1` is the compatibility contract. The JSON payload types (`Hello`, `ExecRequest`, `Exit`, `Error`) live in `agent/wire` too, so `api` stays HTTP-only. A frame of unknown type, or a JSON payload that does not parse, is a protocol error that ends the session.

## The agent (`agent`, `cmd/hvm-agent`)

`hvm-agent` listens on `AF_VSOCK` port 1024 (`wire.Port`) on any CID and serves each accepted connection in its own goroutine; connections are independent, and there is no limit on their number. It logs to stderr, which systemd puts in the guest journal.

A session (`agent.Serve(ctx, conn, runner)`) is:

1. Send `Hello` with the protocol number and the agent's version.
2. Read one frame within 10 seconds. Anything but `Exec` ends the session; a readiness probe is a connection hvmd closes after reading `Hello`.
3. Resolve the request. `user` empty means root; otherwise it is looked up in the guest's passwd, and an unknown name is an `Error`. The working directory is `dir` if set, else the user's home, else `/`; a directory that does not exist is an `Error`. `argv` runs directly with no shell, in its own process group, with uid, gid and supplementary groups of the user, and a fixed environment: `PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`, `HOME`, `USER`, `LANG=C.UTF-8` and `HVM_WORKSPACE=<hostname>`. A command that cannot be started (not found, not executable) is an `Error`.
4. Pump: `Stdin` frames go into the process's stdin pipe, which `StdinEOF` closes; the stdout and stderr pipes become `Stdout` and `Stderr` frames, as read, in whatever interleaving they arrive. Writes to the connection are serialised by one mutex.
5. When the process has exited and both output pipes have hit end-of-file, send `Exit` with the exit code, or 128 plus the signal number if a signal killed it, and close the connection.

If the connection ends before the process does, the agent sends `SIGTERM` to the process group and `SIGKILL` 5 seconds later, and the session ends without an `Exit`. The process runner is an interface (`agent.Runner`, start, wait, signal) so sessions are tested with a fake over `net.Pipe`; the real runner is `os/exec`, which is allowed here because the agent runs only in the guest.

## hvmd's side of vsock (`guest`)

`guest.Dial(ctx, socketPath string, uid int, port uint32) (net.Conn, error)` connects to the vsock Unix socket Firecracker created in the jail, writes `CONNECT <port>\n` and expects `OK <n>\n`, where `n` is the host-side port Firecracker assigned (any number is accepted; any other reply, or the connection closing, is a refused connection), each under a 5 second deadline. Because the jail root belongs to the VM's uid, the path is opened with `O_PATH|O_NOFOLLOW`, its `fstat` checked to be a socket owned by `uid`, and the connection made through `/proc/self/fd/N`, so a compromised Firecracker cannot point hvmd at another socket (for example hvmd's own API socket, where hvmd would arrive as root). `guest.Hello(ctx, conn) (wire.Hello, error)` reads the first frame with the bounded decoder under a 5 second deadline and fails with `ErrProtocol` when the protocol number is not `wire.Protocol`. `guest.Probe(ctx, socketPath, uid)` is dial, hello, close.

## VM configuration (`vmm`)

`MachineConfig` gains `VsockPath string`; `Configure` issues `PUT /vsock` with `guest_cid: 3` and `uds_path: VsockPath` after the network interface and before the start call. `fcapi` gains `PutVsock(ctx, Vsock{GuestCID, UDSPath})`. The CID is constant: each Firecracker has its own vsock device backed by its own Unix socket, so there is no host-wide CID space. Inside the jail the path is `/run/vsock.socket` (`vmm.VsockInJail`), and `Jail` gains `VsockPath` (`Root + VsockInJail`). The jailer's chroot preparation is unchanged: Firecracker creates the socket itself, as the VM uid, when the device is configured.

## Image provisioning (`image`)

`DockerBuildx` gains `Agent string`, the host path of the agent binary. `writeProvisionContext` copies it into the provisioning context as `hvm-agent` next to `autologin.conf`, plus a second embedded asset `assets/hvm-agent.service`. The provisioning Dockerfile ends with:

```dockerfile
COPY hvm-agent /usr/local/sbin/hvm-agent
COPY hvm-agent.service /etc/systemd/system/hvm-agent.service
RUN systemctl enable hvm-agent
```

The unit:

```ini
[Unit]
Description=HVM guest agent
DefaultDependencies=no
After=local-fs.target
Before=network-pre.target
Conflicts=shutdown.target
Before=shutdown.target
StartLimitIntervalSec=0

[Service]
ExecStart=/usr/local/sbin/hvm-agent
Restart=always
RestartSec=1
KillMode=mixed
TimeoutStopSec=10

[Install]
WantedBy=sysinit.target
```

The agent starts as soon as systemd has mounted local filesystems, so "ready" means userspace is up with the root disk, not that every service is. A command run right after `hvm start` may find the network still coming up; the README says so. The agent binary is a layer input, so an hvmd upgrade invalidates only the provisioning layer of later builds, never the user's image.

The guest's architecture is the host's, as it is for the kernel. The agent is built with `CGO_ENABLED=0` so it runs on any Debian or Ubuntu base without a libc dependency.

## Manager

**Start** gains a final stage, `agent`, after `configure`: poll `guest.Probe` every 200 milliseconds until it succeeds or 30 seconds (`agentReadyTimeout`) have passed, while the unit poller used by `waitForAPI` keeps watching for a VM that died. A probe that fails with `ErrProtocol` stops the polling at once. The failures are `agent: guest agent did not answer within 30s` and `agent: protocol N not supported`; both are handled like any failed stage: the VM is killed, the workspace recorded `stopped` with the reason in `last_error`, and `console.log` keeps the boot. A workspace is `running` only after this stage.

**Reconcile** adoption after an hvmd restart does not probe the agent: a VM that was running is still running, and an agent that died in the guest is restarted by systemd.

**Exec.** `Manager.Exec(ctx, ownerUID, name string, req wire.ExecRequest) (io.ReadWriteCloser, error)` returns the guest side of a started exec:

1. Take the workspace lock only to read the row and check it is `running`; any other state fails with `ErrState`. Release the lock before dialing, so a long exec never blocks start, stop or remove of the same workspace.
2. `guest.Dial`, `guest.Hello`, send `Exec`. Any failure is returned before the caller has written anything to its client, so the daemon can still answer with an error status.
3. Return the connection. From here the caller owns it: the daemon copies frames between it and the client.

Stop and remove keep working during an exec: they kill the VM, the vsock connection drops, and the stream ends.

## Daemon, client and CLI

**HTTP.** `POST /v1/workspaces/{name}/exec` with the JSON `wire.ExecRequest` as the body and the headers `Connection: Upgrade` and `Upgrade: hvm-exec/1`. hvmd authorises as for every request and calls `Manager.Exec`; once that has returned the guest stream the handler writes `101 Switching Protocols` with `Upgrade: hvm-exec/1`, hijacks the connection, and copies frames in both directions through the bounded decoder, client to guest and guest to client, until either side ends, then closes the other. hvmd checks the framing, never the payloads. When the client side ends the guest connection is closed, which makes the agent terminate the command. Errors before the upgrade are the usual JSON error responses: 404 for an unknown workspace, 409 `workspace is stopped` (or `starting`, `stopping`) for one that is not running, 400 for a bad body or a missing `Upgrade` header, 502 for a dial, hello or protocol failure with the message. Errors after the upgrade are only visible as the stream ending. The daemon's idle and read-header timeouts do not apply to a hijacked connection.

**Client.** `client.Exec(ctx, name string, req wire.ExecRequest, stdin io.Reader, stdout, stderr io.Writer) (int, error)` sends the request, and on a 101 uses the response body as the raw connection (Go's HTTP client returns an `io.ReadWriteCloser` for a protocol switch). It copies `stdin` into `Stdin` frames, sends `StdinEOF` when `stdin` ends, and writes `Stdout` and `Stderr` frames to the writers. It returns the exit code from `Exit`, an `*ExecError` with the agent's message for `Error`, and `ErrConnectionLost` when the stream ends with neither. A nil `stdin` means `StdinEOF` at once.

**CLI.**

```
hvm exec [--user NAME] [--workdir DIR] [--stdin] NAME -- CMD [ARGS...]
```

`--` is required so the guest command's flags are never parsed as `hvm`'s. Root may pass `--owner UID` as with every other command. When `hvm`'s stdin is a terminal it is not read and `StdinEOF` is sent at once, so a command typed at a prompt does not wait for Ctrl-D; `--stdin` forces reading it. Output goes to `hvm`'s stdout and stderr unchanged. `hvm` exits with the guest command's exit code; with 125 and the message on stderr for an `Error` frame or a lost connection (`connection to guest lost`); with 1 for any error before the upgrade, as other commands do. Ctrl-C ends `hvm`, which closes the connection, and the command in the guest is terminated.

## Error handling

| Case | Behaviour |
| --- | --- |
| Agent never answers during start | start fails: `agent: guest agent did not answer within 30s`, workspace `stopped`, boot in `console.log` |
| Agent protocol mismatch | start fails at once: `agent: protocol N not supported` |
| Exec on a workspace that is not running | 409 with the state, before the upgrade |
| Dial or hello fails on a running workspace | 502 with the message, before the upgrade |
| Unknown user, missing `dir`, command not executable | `Error` frame; `hvm` prints it, exits 125 |
| Command killed by a signal | `Exit` with 128 plus the signal number |
| VM stops or dies mid-exec | vsock drops, hvmd ends the stream, `hvm` prints `connection to guest lost`, exits 125 |
| hvmd restarts mid-exec | the CLI's connection drops, same message; VM and agent keep running |
| Client disconnects | hvmd closes the vsock side; agent sends `SIGTERM` to the process group, `SIGKILL` after 5s |
| Oversized or malformed frame from the guest | hvmd ends the exec; logged at warning with the workspace id |

## Security notes

- Everything read from the jail's vsock socket is attacker-controlled once a guest is compromised. The decoder caps payloads at 64 KiB, the `CONNECT` reply and the hello carry 5 second deadlines, and hvmd never interprets stdout or stderr. The socket is opened through an `O_PATH|O_NOFOLLOW` descriptor checked to be a socket owned by the VM's uid, which closes the symlink redirection that a path-based connect in a directory owned by another uid would allow.
- The vsock socket in the jail is reachable only by root and the VM uid, as the jail directory already is, so no other user on the host can reach an agent.
- Exec is owner or root only, by the same `SO_PEERCRED` check as every request. The agent itself does not authenticate: the only thing that can reach it over vsock is hvmd, and the agent runs as root in a VM its owner fully owns.
- hvmd's own `--agent` binary is a root-owned file under `/opt/hvm/bin`, read by hvmd and copied into images; users never supply it.
- A hijacked connection escapes the daemon's HTTP timeouts by design; the cost of an idle exec is one goroutine pair in hvmd and one process in the guest.

## Testing

Unit tests need no root or KVM:

- `agent/wire`: round trips for every type, oversized length refused, truncated stream reported, encoder and decoder are the same code on all three sides.
- `agent`: sessions driven over `net.Pipe` with a fake runner: stdin pumping and close on `StdinEOF`, interleaved stdout and stderr, exit codes, signal death as 128 plus the signal, `Error` for an unknown user and for a command that fails to start, disconnect leading to `SIGTERM` then `SIGKILL`, the 10 second request timeout, a non-`Exec` first frame.
- `guest`: `Dial` against a test Unix socket speaking `CONNECT`/`OK`, a refused port, a peer that never answers hitting the deadline; the socket-type and owner check against the test's own uid and a symlink in place of the socket.
- `vmm` and `fcapi`: `Configure` issues `PUT /vsock` between the network interface and the start call, through `fcapitest`.
- `image`: the provisioning context contains the agent and the unit, and the Dockerfile the three added lines.
- `manager`: the readiness stage with a fake agent socket that answers hello late, never, or with the wrong protocol, each ending in the right `last_error`; a VM that dies during the wait; `Exec` on a stopped workspace; `Exec` against a fake agent socket returning a usable stream; stop proceeding while an exec's stream is open.
- `daemon` and `client`: an exec round trip over `httptest` with a fake manager whose `Exec` returns one end of a `net.Pipe`: the 101 upgrade, stdin frames through to the fake, stdout, stderr, `Exit` and `Error` reaching the client, the guest side closed when the client disconnects, an oversized frame from the guest ending the exec, 409 and 502 before the upgrade, a missing `Upgrade` header.
- `cmd/hvm`: argument parsing with and without `--`, exit status mapping.

Integration on a root and KVM host is manual, like phase 2a, with the checklist in the "Goal" section added to the README's smoke checks. Not tested in 2b: throughput of the vsock path, hundreds of concurrent execs.

## Open questions resolved here

- **Why not sshd on vsock in the guest?** It would give PTY, sftp and port forwarding for free, but needs openssh-server in every image, systemd 256 or newer (Ubuntu 24.04 has 255), per-workspace keys and an SSH client stack in hvmd, and the architecture doc chose an agent.
- **Why not gRPC or yamux over vsock?** Each exec is its own vsock connection and vsock gives as many as needed; a multiplexer is a dependency and a protocol surface nothing in 2b uses.
- **Why a constant CID?** Firecracker's vsock device is per process with a Unix socket backend; CIDs are never compared across VMs on the host.
- **Why does start fail when the agent is silent, rather than leaving the VM running?** A workspace that cannot run commands is not usable, the failure is visible in `hvm ls` and `hvm logs`, and no third state is needed.
- **Why is the agent baked in rather than delivered on a drive?** It is what E2B and Kata do, changes nothing in the jail or drive layout, and rebuild in phase 4 covers agent upgrades.
