# HVM phase 3: remote contexts

2026-10-13. The `hvm` CLI on a laptop drives a remote host over the host's existing sshd. Implements section 3 of `docs/ROADMAP.md` and the transport part of `2026-10-12-hvm-architecture.md`; builds on the 2b exec stream (`2026-10-13-phase2b-guest-agent-exec-design.md`). No change to hvmd, the agent or the wire protocol.

## Goal

A context names a host; every `hvm` command then runs against that host's hvmd through one ssh session, with the user's own ssh config, keys and agent, and hvmd authorizes the ssh login user exactly as it authorizes a local one. Done when, from a Linux or macOS machine with OpenSSH, `hvm context add box ssh://me@box && hvm context use box` is the whole setup, after which every README command, `exec` with piped stdin and Ctrl-C included, behaves as it does on the host; and when a `hvm ls` through a context that logs in as an ordinary user shows that user's workspaces only.

## Decisions carried in

Decided during design on 2026-10-13:

- **Phase 3 before 4a.** The roadmap's open ordering question closes this way; the roadmap says so.
- **System OpenSSH only, Linux and macOS.** Windows and the embedded Go ssh client of the architecture spec move to "later". The system binary gives `~/.ssh/config`, jump hosts, agents and `known_hosts` for free, and the embedded client would need its own versions of all of those.
- **One ssh process per HTTP connection, no multiplexer.** Every command makes exactly one request today, so one session per command falls out of a connection cap of one. 4b's port forwarding needs parallel streams and adds yamux inside the same helper then.
- **The helper is `hvm dial-stdio`, not `hvmd dial-stdio`.** sshd's default PATH holds `/usr/local/bin`, where `install.sh` links `hvm`, and not `/opt/hvm/bin`, where `hvmd` lives.
- **A context is a name, an ssh URL and the remote socket path.** Anything else (ports, identities, proxies) belongs in `~/.ssh/config` under a host alias.
- **The OpenAPI document is deferred** to "later" in the roadmap.

Out of scope: hvmd changes, `hvm ssh` and PTYs (4a), port forwarding (4b), version-skew checks between a laptop `hvm` and a host `hvmd` beyond what `hvm version` already prints.

## Contexts

### Store

Package `contexts` reads and writes one file, `$XDG_CONFIG_HOME/hvm/contexts.yaml`, or `$HOME/.config/hvm/contexts.yaml` when `XDG_CONFIG_HOME` is empty:

```yaml
current: box
contexts:
  box:
    ssh: ssh://dmitry@box.example:22
    socket: /run/hvm/hvmd.sock
```

A missing file is an empty store whose current context is `default`. The file is written atomically (temp file in the same directory, then rename), mode 0600, directory created mode 0700. The `default` context is implicit: it means the local socket, is never stored, and `add`, `use` and `rm` refuse it as a name to add or remove (`use default` is allowed).

Validation, applied by `add` and again when the file is read: a name matches the workspace name rule (`^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$`); the URL has scheme `ssh`, a host, optionally a user and a port, and no path, query or fragment; the socket is an absolute path, `/run/hvm/hvmd.sock` when omitted. `current` names `default` or a stored context.

API: `Load(path) (*Store, error)`, `(*Store).Save() error`, `(*Store).Add(name string, c Context) error`, `(*Store).Remove(name) error` (removing the current context makes `default` current), `(*Store).Use(name) error`, `(*Store).Get(name) (Context, error)`, `(*Store).Current() string`, `(*Store).Names() []string` (sorted, `default` first). `Context{SSH *url.URL; Socket string}`. Errors: `ErrNotFound` (`unknown context "x"`), `ErrExists`, and validation errors naming the field.

### Commands

`hvm context` takes a verb as its first argument:

| Command | Effect |
| --- | --- |
| `hvm context add NAME URL [--socket PATH]` | stores a context; refuses an existing name |
| `hvm context use NAME` | makes NAME current |
| `hvm context rm NAME` | removes NAME; the current context falls back to `default` |
| `hvm context ls` | table: NAME, SSH, SOCKET; `*` after the current name; `default` first with `-` under SSH |

`hvm context` with no verb or an unknown one is a usage error.

### Selection

For every command that talks to hvmd, `run` picks the endpoint in this order: `--socket`, then `$HVM_SOCKET`, each meaning the local socket at that path and never reading the contexts file; otherwise `--context`, then `$HVM_CONTEXT`, then the file's `current`, then `default`. A socket and a context given together, by flag or environment in any combination, is a usage error (exit 2), so a script that exports `HVM_SOCKET` never goes remote by accident. Amended in 4a-2: a flag beats the other's variable, so `--context NAME` ignores `$HVM_SOCKET` and `--socket` ignores `$HVM_CONTEXT`, and only both flags, or both variables without a flag, are the usage error; a script that exports `HVM_SOCKET` still never goes remote without an explicit `--context`. `default` resolves to the local socket `/run/hvm/hvmd.sock`. `--owner` is unchanged; over ssh it works when the login user is root.

## The tunnel

### Package `tunnel`

```go
type Dialer struct {
    SSH    string   // the ssh binary; "" means "ssh" found on PATH
    Dest   *url.URL // the context's ssh URL
    Socket string   // the remote hvmd socket
    Stderr io.Writer
}
func (d Dialer) Dial(ctx context.Context) (net.Conn, error)

type ExitError struct { Host string; Code int } // "ssh exited with status 255"
```

`Dial` starts

```
ssh -T [-p PORT] [-l USER] -- HOST hvm dial-stdio --socket 'SOCKET'
```

with its stderr set to `Stderr` and returns a `net.Conn` that writes to the process's stdin and reads its stdout. The socket path is single-quoted (an embedded `'` becomes `'\''`) because the login shell on the host re-splits the command line; POSIX shells and fish accept the form. No `BatchMode`, so password, passphrase and host-key prompts work: ssh uses `/dev/tty` for them. ssh's own messages reach the user's terminal through `Stderr`. The `--` keeps a host beginning with `-` from being an option. `ctx` bounds the start of the process only; the connection's life is the caller's, through `Close`.

`Close` closes stdin, waits up to one second for the process to exit, then sends SIGKILL and waits, then closes stdout. It is safe to call twice. A `Read` that reaches EOF, or a `Write` that fails, waits up to one second for the process to be reaped and then returns `*ExitError` when the status is not zero; after an exit with status 0 a `Read` returns `io.EOF`. `Host` is the URL's hostname without the port.

### Client

`client.New(socketPath)` is unchanged. New:

```go
func NewDialer(dial func(ctx context.Context) (net.Conn, error)) *Client
```

builds the same `http.Client` with `DialContext` calling `dial` and `MaxConnsPerHost: 1`. The exec upgrade and the create event stream are byte streams over the same connection and are untouched.

### CLI messages

The transport returns dial and stream failures inside `*url.Error`; `run` unwraps a `*tunnel.ExitError` with `errors.As` and prints `hvm: connect to HOST: ssh exited with status N`, or for status 127, which the remote shell returns when the helper is not on its PATH, `hvm: hvm is not installed on HOST`. Both exit 1, as every pre-stream failure does. During an exec, an ssh that dies after the 101 ends the stream and the CLI reports `connection to guest lost` with 125, as today. Ctrl-C reaches ssh too (same process group), so the stream ends and the CLI exits 130 silently; since ssh can exit before hvm's own signal handling has run, `exec` waits up to 250 ms after a lost stream for that interrupt before reporting the loss.

## The helper: `hvm dial-stdio`

`hvm dial-stdio [--socket PATH]` connects to the local socket (`--socket`, after the verb as the tunnel passes it or before it, then `$HVM_SOCKET`, then the default; `--context` and `$HVM_CONTEXT` are ignored, so a context exported in a host user's shell profile cannot break their own tunnel, and the contexts file is never read) and relays: stdin to the socket, calling `CloseWrite` on the socket when stdin reaches EOF; the socket to stdout. It exits 0 as soon as the socket-to-stdout copy ends, whether hvmd closed or reset, so an open stdin never keeps the process alive after hvmd is done, and a failed write to stdout (ssh gone) ends it the same way. A failed connect prints Go's dial error as is, `hvm: dial unix /run/hvm/hvmd.sock: connect: no such file or directory` when hvmd is not running, to stderr and exits 1; ssh carries that line to the laptop.

The relay is `relay(conn *net.UnixConn, in io.Reader, out io.Writer) error` in `cmd/hvm`, testable against a socket in a temp dir. Usage lists it as `dial-stdio  relay stdio to the daemon socket; used by remote contexts, not meant to be run by hand`.

### Identity

Nothing in hvmd changes. sshd runs the helper as the login user, the helper connects to the socket, and hvmd reads that uid from `SO_PEERCRED` as for a local `hvm`. A laptop user sees and manages the workspaces of the account their URL logs in as; the README says so.

## Error handling

| Case | Result |
| --- | --- |
| `context add`: existing name, bad name, non-ssh URL, relative socket | one-line reason, exit 2 |
| `context use`/`rm`, `--context`, `$HVM_CONTEXT` or the file's `current` naming an unknown context | `hvm: unknown context "x"`, exit 1 |
| `--socket`/`$HVM_SOCKET` together with `--context`/`$HVM_CONTEXT` | usage error, exit 2; amended in 4a-2: only for two flags or two variables, a flag otherwise beating the other's variable |
| contexts file unreadable or malformed | `hvm: contexts file PATH: ...`, exit 1 (not for a `--socket` run or `dial-stdio`) |
| ssh cannot connect or authenticate | ssh's stderr, then `hvm: connect to HOST: ssh exited with status 255`, exit 1 |
| `hvm` not installed on the host | `hvm: hvm is not installed on HOST`, exit 1 |
| hvmd not running on the host | the helper's `hvm: dial unix /run/hvm/hvmd.sock: connect: no such file or directory` via ssh, then the connect line, exit 1 |
| ssh dies during an exec | `connection to guest lost`, exit 125 |
| `hvm context` without a verb or with an unknown one | usage, exit 2 |

## Testing

All without ssh, root or KVM, with `-race`:

- `contexts`: round trip through a temp file; a missing file is empty with `default` current; `Add` of an existing name is `ErrExists`; `Remove` of the current context makes `default` current; `Use`, `Get`, `Remove` of an unknown name are `ErrNotFound`; `default` cannot be added or removed; name, URL (scheme, host, path, query) and socket validation; `Save` leaves no temp file and sets mode 0600; a malformed file fails `Load` with the path in the error.
- `tunnel`: a fake ssh (a shell script in a temp dir that re-executes the test binary in helper mode) records its argv and relays to a unix socket served by `httptest`; through `client.NewDialer` a `Version` call returns the server's answer, the argv is `-T -p 2222 -l me -- box hvm dial-stdio --socket '/tmp/x.sock'`, and an exec upgrade streams both ways; a fake that exits 255 writing nothing yields `*ExitError{Host: "box", Code: 255}`; a fake that ignores stdin EOF is killed and `Close` returns within two seconds; `Close` twice is fine.
- `cmd/hvm`: `relay` half-closes on stdin EOF (the server reads to EOF, then answers, and the answer arrives); `relay` returns when the server closes with stdin still open; a failed connect reports `dial unix PATH`; selection precedence (flag over env over file, socket beats nothing, socket plus context is a usage error); the `context` verbs against a temp `XDG_CONFIG_HOME`, including the `ls` table; the two connect messages for statuses 255 and 127.
- `GOOS=darwin go build ./cmd/hvm` succeeds.

Manual, on the development host: a user `hvmtest` with an authorized key for root, `hvm context add here ssh://hvmtest@localhost`, `hvm context use here`, then the README smoke checks through the tunnel, `exec` with piped stdin and Ctrl-C included, and `hvm ls` showing only `hvmtest`'s workspaces.

## Documentation

README: a "Use from a laptop" section (build `hvm` for the laptop with `GOOS`/`GOARCH`, the two context commands, the identity sentence, `ControlMaster auto` plus `ControlPersist` in `~/.ssh/config` to pay one handshake per host instead of per command), `--context` and `$HVM_CONTEXT` next to `--socket`, `dial-stdio` in the command list. Roadmap: section 3 marked `Done`, the ordering paragraph closed, the embedded ssh client, Windows and the OpenAPI document moved to "later", and a line in 4b that yamux goes inside `dial-stdio` when port forwarding needs parallel streams.
