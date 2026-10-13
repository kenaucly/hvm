# HVM Phase 3: remote contexts — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `hvm context add box ssh://me@box && hvm context use box` makes every `hvm` command run against the host `box` through the system ssh, with hvmd authorizing the ssh login user as it authorizes a local one.

**Architecture:** Two new packages and a CLI change, no hvmd change. `contexts` is the YAML store behind `hvm context add/use/rm/ls`. `tunnel` turns `ssh -T HOST hvm dial-stdio` into a `net.Conn`; `client.NewDialer` plugs it into the existing HTTP client with a connection cap of one. `hvm dial-stdio` is the remote end: a relay between stdio and the local socket. `run` picks the endpoint from `--socket`/`$HVM_SOCKET` (local, as today) or `--context`/`$HVM_CONTEXT`/the file's current context, and translates ssh exit statuses into two messages.

**Tech Stack:** Go 1.24, stdlib plus `gopkg.in/yaml.v3` (already a dependency), the system OpenSSH at run time, testify in tests.

**Spec:** `docs/superpowers/specs/2026-10-13-phase3-remote-contexts-design.md`, on top of `docs/superpowers/specs/2026-10-13-phase2b-guest-agent-exec-design.md`.

## Global Constraints

- Module `github.com/kenaucly/hvm`; Go 1.24. Runtime dependencies stay `gopkg.in/yaml.v3`, `golang.org/x/sys`, `modernc.org/sqlite`; `github.com/stretchr/testify` in `_test.go` files only. No new modules.
- hvmd, the agent, `api` and `wire` do not change. `os/exec` is allowed in `internal/run`, `agent` and now `tunnel` only.
- `GOOS=darwin GOARCH=arm64 go build ./cmd/hvm` must succeed: nothing linux-only in `contexts`, `tunnel`, `client` or `cmd/hvm`.
- Contexts file: `$XDG_CONFIG_HOME/hvm/contexts.yaml`, else `$HOME/.config/hvm/contexts.yaml`; mode 0600, directory 0700, written with a temp file in the same directory and `os.Rename`. Default remote socket `/run/hvm/hvmd.sock`. Context names match `^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$`. `default` is implicit, never stored.
- ssh command line, exactly: `ssh -T [-p PORT] [-l USER] -- HOST hvm dial-stdio --socket SOCKET`. No `BatchMode`. ssh's stderr is the CLI's stderr.
- Error texts: `unknown context "x"`; `context already exists: "x"`; `ssh exited with status N`; `connect to HOST: ssh exited with status N`; `hvm is not installed on HOST` (status 127); `contexts file PATH: ...`; `--socket and --context are exclusive` (also when either comes from the environment). The CLI prints errors after `hvm: `; exit 1 for failures, 2 for usage and context validation, 125 for a lost exec stream, 130 silently when interrupted.
- Timings: `Close` and a post-EOF status wait give the ssh process one second before `SIGKILL`.
- Tests pass without ssh, root or KVM (`go vet ./... && go test -count=1 -race ./...`). Unix socket paths under 108 bytes. Never `t.Parallel()` in `cmd/hvm` or `tunnel` tests (they set `PATH` and re-execute the test binary).
- Commit messages: `feat(pkg): ...`, `fix(pkg): ...`, `docs: ...`, each ending with the session's attribution trailers.
- Out of scope: hvmd changes, `hvm ssh`, PTYs, port forwarding, yamux, the embedded ssh client, Windows, OpenAPI, version-skew checks.

## Review Focus

1. **A password in the URL** (`ssh://me:secret@box`): ssh would ignore it and the user would think it is used. `add` refuses it. Test: Task 1 `TestParseURLRejectsPassword`.
2. **The file's `current` names a context that was hand-deleted.** Daemon commands fail with `unknown context`, but `hvm context use default` and `hvm context ls` must still work so the user can recover. Tests: Task 4 `TestContextLsWithDanglingCurrent`, Task 5 `TestDanglingCurrentContextFails`.
3. **The remote helper exits non-zero without ssh failing** (hvmd down on the host: the helper prints its dial error and exits 1, ssh exits 1). The user sees the helper's line and then `connect to HOST: ssh exited with status 1`. Test: Task 5 `TestConnectMessages` includes status 1.
4. **`HVM_CONTEXT=default`** is a legal way to force the local socket from the environment. Test: Task 5 `TestSelectionPrecedence`.
5. **A hijacked exec stream over the tunnel ends when ssh dies.** The CLI must print `connection to guest lost` and exit 125, not hang on a dead pipe. Test: Task 2 `TestConnReadAfterExit` (the conn's `Read` returns, not blocks), and Task 5 `TestExecThroughTunnelLostConnection`.

---

### Task 1: The `contexts` store

**Files:**
- Create: `contexts/contexts.go`
- Test: `contexts/contexts_test.go`

**Interfaces:**
- Produces:
  ```go
  package contexts

  const DefaultSocket = "/run/hvm/hvmd.sock"
  const Default = "default" // the implicit local context

  var ErrNotFound = errors.New("unknown context")      // wrapped as `unknown context "x"`
  var ErrExists = errors.New("context already exists") // wrapped as `context already exists: "x"`

  type Context struct {
      SSH    *url.URL // ssh://[user@]host[:port]
      Socket string   // absolute path of hvmd's socket on that host
  }

  // Path is the contexts file for this environment: $XDG_CONFIG_HOME/hvm/contexts.yaml,
  // else $HOME/.config/hvm/contexts.yaml; an error when neither variable is set.
  func Path(getenv func(string) string) (string, error)

  // ParseURL validates an ssh URL: scheme ssh, a host, optional user and port,
  // no password, path, query or fragment.
  func ParseURL(s string) (*url.URL, error)

  // ValidName reports whether name may name a context (the workspace name rule).
  func ValidName(name string) bool

  // Load reads path; a missing file is an empty store. Every error reads
  // "contexts file PATH: ...". Entries are validated as by Add.
  func Load(path string) (*Store, error)

  type Store struct { /* path, current, contexts map[string]Context */ }
  func (s *Store) Save() error                         // atomic, 0600, dir 0700
  func (s *Store) Add(name string, c Context) error    // ErrExists; validation errors; refuses "default"
  func (s *Store) Remove(name string) error            // ErrNotFound; refuses "default"; current falls back to default
  func (s *Store) Use(name string) error               // ErrNotFound; "default" allowed
  func (s *Store) Get(name string) (Context, error)    // ErrNotFound; "default" is ErrNotFound too (callers special-case it)
  func (s *Store) Current() string                     // "default" when unset
  func (s *Store) Names() []string                     // "default" first, then sorted
  ```
- YAML shape (unexported types): `current: NAME` (omitempty) and `contexts: {NAME: {ssh: URL, socket: PATH}}`. A socket omitted in the file reads as `DefaultSocket`; `Save` always writes it.
- Validation errors read: `invalid context name "x"`, `ssh url "u": scheme must be ssh`, `ssh url "u": missing host`, `ssh url "u": password not supported`, `ssh url "u": path, query and fragment are not allowed`, `socket "p": not an absolute path`.

- [ ] **Step 1: Write the failing tests** in `contexts/contexts_test.go`:
  - `TestPath`: `XDG_CONFIG_HOME=/x` gives `/x/hvm/contexts.yaml`; only `HOME=/h` gives `/h/.config/hvm/contexts.yaml`; neither gives an error.
  - `TestParseURL`: `ssh://me@box:2222` round-trips (`Hostname()=="box"`, `Port()=="2222"`, `User.Username()=="me"`); `ssh://box` has no user and no port; `http://box`, `ssh://`, `ssh://box/path`, `ssh://box?x=1` fail with the texts above.
  - `TestParseURLRejectsPassword`: `ssh://me:secret@box` fails with `password not supported`.
  - `TestLoadMissingIsEmpty`: a path in an empty temp dir loads with `Current()=="default"` and `Names()==[]string{"default"}`.
  - `TestAddSaveLoad`: `Add("box", Context{SSH: <ParseURL of "ssh://me@box">, Socket: ""})` stores `DefaultSocket`; `Use("box")`; `Save`; a fresh `Load` returns the same context and current; the file is mode 0600, its directory (created by `Save` two levels deep, `dir/hvm/contexts.yaml`) 0700, and the directory holds exactly one file.
  - `TestAddRejects`: existing name is `ErrExists` with the text `context already exists: "box"`; `Add("default", ...)`, `Add("Bad_Name", ...)`, and a relative socket fail with the texts above.
  - `TestRemoveCurrentFallsBack`: after `Use("box")`, `Remove("box")` makes `Current()=="default"`; `Remove("default")` and `Remove("nope")` fail (`ErrNotFound` reads `unknown context "nope"`).
  - `TestUseGetUnknown`: `Use("nope")` and `Get("nope")` are `ErrNotFound`; `Use("default")` succeeds; `Get("default")` is `ErrNotFound`.
  - `TestLoadMalformed`: a file holding `current: [` fails with an error containing `contexts file ` and the path; a file whose entry has `ssh: http://box` fails the same way; a file whose `current` names a missing context loads fine (`Current()` returns the name; resolution is the CLI's job).
- [ ] **Step 2: Run** `go test ./contexts/` — fails to compile.
- [ ] **Step 3: Implement** `contexts/contexts.go` to the interface above. `Save` writes `os.CreateTemp(dir, ".contexts-*")`, chmods 0600, renames; `os.MkdirAll(dir, 0o700)` first. Reuse the regexp text verbatim; do not import `spec`.
- [ ] **Step 4: Run** `go test -race ./contexts/` and `go vet ./contexts/` — pass.
- [ ] **Step 5: Commit** `feat(contexts): the contexts file behind hvm context`.

### Task 2: Package `tunnel` and `client.NewDialer`

**Files:**
- Create: `tunnel/tunnel.go`, `tunnel/conn.go`
- Modify: `client/client.go` (`New`, add `NewDialer` and `Close`)
- Test: `tunnel/tunnel_test.go`, `client/client_test.go`

**Interfaces:**
- Consumes: nothing from Task 1 (the CLI joins them in Task 5).
- Produces:
  ```go
  package tunnel

  // Dialer runs the system ssh to reach hvmd on a remote host.
  type Dialer struct {
      SSH    string   // the ssh binary; "" means "ssh" on PATH
      Dest   *url.URL // ssh://[user@]host[:port]
      Socket string   // the remote hvmd socket
      Stderr io.Writer
  }

  // Dial starts `ssh -T [-p PORT] [-l USER] -- HOST hvm dial-stdio --socket SOCKET`
  // and returns a net.Conn over its stdio. ctx bounds the start only.
  func (d Dialer) Dial(ctx context.Context) (net.Conn, error)

  // ExitError reports an ssh process that exited with a non-zero status.
  type ExitError struct {
      Host string // Dest.Hostname()
      Code int
  }
  func (e *ExitError) Error() string // "ssh exited with status N"
  ```
  ```go
  package client

  // NewDialer returns a Client whose connections come from dial; at most one is open at a time.
  func NewDialer(dial func(ctx context.Context) (net.Conn, error)) *Client

  // Close drops idle connections, which ends a tunnel's ssh process before the CLI exits.
  func (c *Client) Close()
  ```
- The conn: both pipes come from `os.Pipe` (not `cmd.StdinPipe`/`StdoutPipe`, whose readers `Wait` closes); the parent closes its copies of the child ends after `Start`. A goroutine runs `cmd.Wait` and closes a `done` channel with the status (`ExitCode()`, or `-1` for a signal). `Read` on `io.EOF`, and `Write` on any error, wait up to one second for `done`, then return `*ExitError` when the status is not zero, else the original result. `Close` is idempotent: close the write pipe, wait one second for `done`, `Process.Kill`, wait, close the read pipe, return nil. `SetDeadline` and friends delegate to the pipe files. `LocalAddr`/`RemoteAddr` return a `net.Addr` whose `Network()` is `"ssh"` and `String()` is `Dest.Host`.
- `New(socketPath)` becomes a call to `NewDialer` with a unix dialer. With `MaxConnsPerHost: 1` a hijacked stream holds the only slot; the CLI makes one request per process, so no caller waits on it (comment this in `NewDialer`).

- [ ] **Step 1: Write the fake ssh** in `tunnel/tunnel_test.go`: `TestMain` checks `HVM_FAKE_SSH`; when set it runs as the fake (`os.Args` after the first `--` is the ssh argv) and exits: it writes its argv, one per line, to the file named by `HVM_FAKE_ARGV`, then acts on `HVM_FAKE_MODE`: `relay` dials the unix socket `HVM_FAKE_SOCKET` and copies stdin to it (then `CloseWrite`) and it to stdout, exiting 0 when the socket ends; `exit255` exits 255 at once; `hang` sleeps 30 s ignoring stdin. A helper `fakeSSH(t, mode, socket string) (ssh string, argvFile string)` writes `#!/bin/sh\nexec "$HVM_TEST_BIN" -- "$@"` under `t.TempDir()`, mode 0700, and sets `HVM_TEST_BIN` (from `os.Executable()`), `HVM_FAKE_SSH=1`, the mode, socket and argv file with `t.Setenv`.
- [ ] **Step 2: Write the failing tests**:
  - `TestDialRelaysHTTP`: an `http.Server` on a unix socket under `t.TempDir()` answers `GET /v1/version` with `{"hvm":"dev"}`; with `fakeSSH(t, "relay", sock)` and `Dialer{SSH: ssh, Dest: url.Parse("ssh://me@box:2222"), Socket: "/tmp/x.sock", Stderr: &errb}`, `client.NewDialer(d.Dial).Version(ctx)` returns it; the argv file reads `-T\n-p\n2222\n-l\nme\n--\nbox\nhvm\ndial-stdio\n--socket\n/tmp/x.sock\n`. Then with `ssh://box` the argv has neither `-p` nor `-l`.
  - `TestDialStreamsUpgrade`: the server hijacks on `Upgrade: hvm-exec/1`, echoes one line and closes; through the conn from `d.Dial` directly (write a raw request, read the 101, write a line, read the echo) both directions work and the final `Read` returns `io.EOF`.
  - `TestDialExit255`: `fakeSSH(t, "exit255", "")`; `Dial` succeeds (the process started); the first `Read` returns `*ExitError{Host: "box", Code: 255}` within two seconds; `Stderr` received whatever the fake wrote.
  - `TestConnReadAfterExit`: in `relay` mode, close the server's end mid-stream; `Read` returns `io.EOF` (status 0) and does not block.
  - `TestCloseKillsHung`: `fakeSSH(t, "hang", "")`; `Close` returns within two seconds; a second `Close` returns nil.
  - `client`: `TestNewDialerCountsDials`: a dial function that counts its calls and dials the `stub` server's unix socket; two sequential `Version` calls use one dial (keep-alive); `Close` then a third call dials again.
- [ ] **Step 3: Run** `go test ./tunnel/ ./client/` — compile failure.
- [ ] **Step 4: Implement** `tunnel/tunnel.go` (`Dialer`, `ExitError`, argv building with `exec.LookPath` when `SSH` is empty) and `tunnel/conn.go` (the conn described above); `client.NewDialer`, `Close`, and `New` on top of `NewDialer`.
- [ ] **Step 5: Run** `go test -count=1 -race ./tunnel/ ./client/` and `go vet ./tunnel/ ./client/` — pass. Run `GOOS=darwin GOARCH=arm64 go build ./tunnel/ ./client/` — pass.
- [ ] **Step 6: Commit** `feat(tunnel): hvmd over the system ssh as a net.Conn; client.NewDialer`.

### Task 3: `hvm dial-stdio`

**Files:**
- Create: `cmd/hvm/dialstdio.go`
- Modify: `cmd/hvm/main.go` (usage, dispatch)
- Test: `cmd/hvm/dialstdio_test.go`

**Interfaces:**
- Produces:
  ```go
  // relay copies in to conn, half-closing conn when in ends, and conn to out;
  // it returns when conn's read side ends (nil) or a write to out fails.
  func relay(conn *net.UnixConn, in io.Reader, out io.Writer) error

  // dialStdio connects to socket and relays stdio; errors read "dial unix PATH: ...".
  func dialStdio(socket string, in io.Reader, out io.Writer) error
  ```
- `run` dispatches `dial-stdio` before resolving any context: the socket is `--socket`, then `$HVM_SOCKET`, then `defaultSocket`; `--context` and `$HVM_CONTEXT` are ignored; extra arguments are a usage error. Its stdin is `os.Stdin`. Usage line: `  dial-stdio              relay stdio to the daemon socket; used by remote contexts, not meant to be run by hand`.

- [ ] **Step 1: Write the failing tests**:
  - `TestRelayHalfCloses`: a unix listener in `t.TempDir()` whose handler reads to EOF, writes the bytes back upper-cased and closes; `relay(conn, strings.NewReader("hello"), &out)` returns nil and `out` is `HELLO`.
  - `TestRelayEndsWhenServerCloses`: the handler writes `bye` and closes without reading; `in` is an `io.Pipe` reader never closed; `relay` returns nil within two seconds with `out == "bye"`.
  - `TestRelayWriteFailure`: the handler writes forever; `out` is a writer that fails on its second write with `io.ErrClosedPipe`; `relay` returns that error.
  - `TestDialStdioUnreachable`: `dialStdio(filepath.Join(t.TempDir(), "absent.sock"), ...)` returns an error starting `dial unix ` and containing `absent.sock`; `run(ctx, []string{"--socket", absent, "dial-stdio"}, ...)` exits 1 with `hvm: dial unix ` on stderr.
  - `TestDialStdioIgnoresContext`: `run(ctx, []string{"--context", "nope", "--socket", absent, "dial-stdio"}, ...)` exits 1 with the dial error, not an exclusivity or unknown-context message (the env `HVM_CONTEXT=nope` likewise).
- [ ] **Step 2: Run** `go test ./cmd/hvm/ -run 'Relay|DialStdio'` — fails.
- [ ] **Step 3: Implement** `cmd/hvm/dialstdio.go` and the dispatch in `run` (the `--context` flag is declared in `run` now, read by Task 5; `dial-stdio` ignores it).
- [ ] **Step 4: Run** `go test -count=1 -race ./cmd/hvm/` — pass.
- [ ] **Step 5: Commit** `feat(hvm): dial-stdio relays stdio to the daemon socket`.

### Task 4: `hvm context add/use/rm/ls`

**Files:**
- Create: `cmd/hvm/context.go`
- Modify: `cmd/hvm/main.go` (usage, dispatch)
- Test: `cmd/hvm/context_test.go`

**Interfaces:**
- Consumes: Task 1's `contexts` package.
- Produces: `func contextCmd(args []string, path string, stdout, stderr io.Writer) error` dispatched by `run` for `context` before any endpoint resolution, with `path` from `contexts.Path(getenv)`. Validation and `ErrExists` errors return `&exitError{Code: 2, Err: err}`; `ErrNotFound` and file errors return as is (exit 1). `ls` writes a `text/tabwriter` table with header `NAME\tSSH\tSOCKET`, `default` first, the current row's name followed by `*`, `-` under SSH for `default`, `DefaultSocket` under SOCKET for it. Usage lines:
  ```
    context add NAME URL [--socket PATH]  store a remote host, URL is ssh://[user@]host[:port]
    context use NAME        make NAME the current context
    context rm NAME         forget NAME
    context ls              list contexts; * marks the current one
  ```

- [ ] **Step 1: Write the failing tests** (each with `XDG_CONFIG_HOME` set to a fresh `t.TempDir()` through the `getenv` passed to `run`):
  - `TestContextAddUseLs`: `context add box ssh://me@box --socket /run/hvm/hvmd.sock` exits 0 silently; `context use box` exits 0; `context ls` prints exactly
    ```
    NAME  SSH                SOCKET
    default  -                  /run/hvm/hvmd.sock
    box*     ssh://me@box       /run/hvm/hvmd.sock
    ```
    (assert after collapsing runs of spaces to one, so tabwriter padding is not pinned).
  - `TestContextAddErrors`: a second `add box` exits 2 with `hvm: context already exists: "box"`; `add Bad ssh://x` exits 2 with `invalid context name`; `add d http://x` exits 2 with `scheme must be ssh`; `add default ssh://x` exits 2; `add box` (missing URL) exits 2 with the usage.
  - `TestContextRmAndUnknown`: `rm box` after `use box` leaves `ls` showing `default*`; `rm nope` and `use nope` exit 1 with `hvm: unknown context "nope"`; `rm default` exits 2.
  - `TestContextLsWithDanglingCurrent`: write a file whose `current: gone` and no contexts; `context ls` exits 0 and shows `default` without a star (and no `gone` row); `context use default` exits 0 and rewrites the file.
  - `TestContextUsage`: `context` alone and `context frob` exit 2 with the usage.
  - `TestContextFileError`: a `contexts.yaml` holding `current: [` makes `context ls` exit 1 with `hvm: contexts file ` and the path.
- [ ] **Step 2: Run** `go test ./cmd/hvm/ -run Context` — fails.
- [ ] **Step 3: Implement** `cmd/hvm/context.go` and the dispatch.
- [ ] **Step 4: Run** `go test -count=1 -race ./cmd/hvm/` — pass.
- [ ] **Step 5: Commit** `feat(hvm): context add, use, rm and ls`.

### Task 5: Endpoint selection and the tunnel in `run`

**Files:**
- Create: `cmd/hvm/endpoint.go`
- Modify: `cmd/hvm/main.go` (`run`, usage header)
- Test: `cmd/hvm/endpoint_test.go`

**Interfaces:**
- Consumes: `contexts.Load`, `contexts.Path`, `tunnel.Dialer`, `tunnel.ExitError`, `client.New`, `client.NewDialer`, `client.Close`.
- Produces:
  ```go
  // endpoint picks the daemon from the flags and the environment: a socket
  // (--socket, then $HVM_SOCKET) means the local daemon and never reads the
  // contexts file; otherwise --context, then $HVM_CONTEXT, then the file's
  // current context, then "default". A socket and a context together is errUsage
  // after printing "hvm: --socket and --context are exclusive".
  func endpoint(socket, ctxName string, getenv func(string) string, stderr io.Writer) (*client.Client, error)
  ```
  `run` defers `c.Close()`. After a command returns, `run` checks `errors.As(err, &*tunnel.ExitError)`: status 127 prints `hvm: hvm is not installed on HOST`, any other prints `hvm: connect to HOST: ssh exited with status N`; both exit 1 (an `*exitError` from the command, such as exec's 125, wins over this mapping). Usage header becomes `usage: hvm [--socket PATH | --context NAME] [--owner UID] <command> [args]`.

- [ ] **Step 1: Write the fake ssh for the CLI**: in `cmd/hvm/endpoint_test.go`, `TestMain` runs as the helper when `HVM_FAKE_SSH` is set: mode `relay` calls `run(ctx, []string{"--socket", os.Getenv("HVM_FAKE_SOCKET"), "dial-stdio"}, os.Stdout, os.Stderr, os.Getenv)` and exits with its code, so the fake ssh is literally `hvm dial-stdio`; mode `exitN` exits with the number after `exit`. `fakeSSH(t, mode, socket)` writes the `#!/bin/sh` wrapper to a temp dir and prepends that dir to `PATH` with `t.Setenv`, so `endpoint`'s `tunnel.Dialer{}` (empty `SSH`) finds it.
- [ ] **Step 2: Write the failing tests** (all with `XDG_CONFIG_HOME` in a temp dir, and a `getenv` that also passes `HOME` and `PATH` through to `os.Getenv` so the fake is found):
  - `TestLsThroughContext`: store `box` = `ssh://me@localhost` current; `fakeSSH(t, "relay", stubServer(t, mux))` where the mux answers `GET /v1/workspaces` with `[]`; `run(ctx, []string{"ls"}, ...)` exits 0 and prints the empty table. The same with `--context box` and with `HVM_CONTEXT=box` when the file's current is `default`.
  - `TestSelectionPrecedence`: `--socket stub` with `box` current in the file runs against the stub locally without a fake ssh on PATH and without reading the file; `--socket stub --context box` exits 2 with `hvm: --socket and --context are exclusive`, and so do `HVM_CONTEXT=box` plus `--socket stub` and `HVM_SOCKET=stub` plus `HVM_CONTEXT=box`; `HVM_CONTEXT=default` with `box` current runs locally (`defaultSocket` becomes a package `var` the test points at the stub and restores).
  - `TestDanglingCurrentContextFails`: file with `current: gone`; `ls` exits 1 with `hvm: unknown context "gone"`; `--context nope` likewise.
  - `TestConnectMessages`: `fakeSSH(t, "exit255", "")` and `ls` exits 1 with `hvm: connect to localhost: ssh exited with status 255`; `exit127` gives `hvm: hvm is not installed on localhost`; `exit1` gives `... status 1`.
  - `TestExecThroughTunnelLostConnection`: `fakeSSH(t, "relay", execStub(...))` where the stub hijacks, sends one `Stdout` frame and closes without `Exit`; `exec demo -- id` exits 125 with `hvm: connection to guest lost`.
  - `TestContextsFileErrorOnlyWithoutSocket`: a malformed file makes `ls` exit 1 with `hvm: contexts file `, but `--socket stub ls` exits 0.
- [ ] **Step 3: Run** `go test ./cmd/hvm/ -run 'Through|Selection|Dangling|ConnectMessages|FileErrorOnly'` — fails.
- [ ] **Step 4: Implement** `cmd/hvm/endpoint.go` and wire `run`: parse `--socket` and `--context`, dispatch `context` and `dial-stdio` first, otherwise `endpoint`, run the command, map `*tunnel.ExitError`.
- [ ] **Step 5: Run** `go vet ./... && go test -count=1 -race ./...` and `GOOS=darwin GOARCH=arm64 go build ./cmd/hvm` — pass.
- [ ] **Step 6: Commit** `feat(hvm): --context and $HVM_CONTEXT drive a remote host over ssh`.

### Task 6: Docs, roadmap and the end-to-end check on the host

**Files:**
- Modify: `README.md`, `docs/ROADMAP.md`, `docs/superpowers/specs/2026-10-13-phase3-remote-contexts-design.md` (one text fix)

- [ ] **Step 1: README.** After "Use the CLI", a section `## Use from a laptop`: build with `GOOS=darwin GOARCH=arm64 go build -o hvm ./cmd/hvm` (or the laptop's Linux arch); `hvm context add box ssh://me@box` and `hvm context use box`; the sentence "You see and manage the workspaces of the account the URL logs in as; hvmd checks that user exactly as it checks a local one."; contexts live in `~/.config/hvm/contexts.yaml`; each command opens one ssh session, and `ControlMaster auto` with `ControlPersist 10m` for the host in `~/.ssh/config` makes later commands reuse it; `--context NAME` and `$HVM_CONTEXT` beside `--socket` in the existing paragraph, noting the two are exclusive; `dial-stdio` and the `context` verbs in the command list. Smoke checks gain `13.` as below.
- [ ] **Step 2: Roadmap.** Status row 3 `Done 2026-10-13`; section 3 rewritten to what shipped (contexts, `hvm dial-stdio`, one ssh per command, no multiplexer) with a "Deferred to later" list: embedded ssh client, Windows, OpenAPI document; section 4b gains "yamux inside `dial-stdio` when port forwarding needs parallel streams"; section 5 gains the three deferred items; the "Open ordering decision" paragraph becomes one line: decided 2026-10-13, 3 before 4a.
- [ ] **Step 3: Spec text fix.** In the spec's helper section and error table, the dial error reads `hvm: dial unix /run/hvm/hvmd.sock: connect: no such file or directory` (Go's text, which the code prints as is).
- [ ] **Step 4: Install and run the end-to-end check** as root on this host (`sudo sh scripts/install.sh`), then smoke check 13:

    13. From any machine with ssh access, `hvm context add here ssh://USER@HOST && hvm context use here`, then checks 1 to 6 run unchanged through the tunnel, and `hvm ls` lists USER's workspaces only. On the host itself: `useradd -m hvmtest`, append `/root/.ssh/id_ed25519.pub` to `/home/hvmtest/.ssh/authorized_keys` (dir 0700, file 0600, owned by hvmtest), `ssh-keyscan localhost >> /root/.ssh/known_hosts` once, `hvm context add here ssh://hvmtest@localhost && hvm context use here`; `hvm create -f examples/ubuntu/hvm.yaml`, `hvm start demo`, checks 3 to 6, `hvm exec demo -- sleep 300 &` then `kill -INT %1` (job control, as in check 12) exits 130 and `hvm exec demo -- pgrep sleep` exits 1 within 6 s; `hvm ls` as root with `--socket /run/hvm/hvmd.sock` shows the workspace owned by hvmtest's uid; `hvm rm --force demo`; `hvm context rm here`; `userdel -r hvmtest`.

    Record the transcript of check 13 in the task report. If a check fails, fix the code in this task with a test where one is possible.
- [ ] **Step 5: Run** `go vet ./... && go test -count=1 -race ./...` — pass.
- [ ] **Step 6: Commit** `docs: remote contexts in the README and roadmap; phase 3 done`.
