# HVM Phase 2b: guest agent and `hvm exec` — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A static `hvm-agent` baked into every workspace image answers hvmd over vsock, so `hvm start` returns only once the guest is up and `hvm exec NAME -- CMD` runs a command in the guest with stdin, stdout, stderr and the exit code streamed to the CLI.

**Architecture:** One frame protocol (`agent/wire`) runs end to end: CLI to hvmd after an HTTP upgrade, hvmd to the agent over Firecracker's vsock Unix socket; hvmd checks framing and copies frames without reading payloads. The agent's session logic (`agent`) sits behind a process-runner interface so it is tested over `net.Pipe`; `cmd/hvm-agent` adds the vsock listener and the `os/exec` runner. hvmd's side (`guest`) dials the jail's vsock socket through an owner-checked `O_PATH` descriptor. `vmm` adds the vsock device, `image` bakes the agent and its unit into the provisioning layer, `manager` gains the `agent` boot stage and `Exec`, and `daemon`, `client` and `cmd/hvm` carry the upgraded exec route.

**Tech Stack:** Go 1.24, stdlib plus `golang.org/x/sys/unix` (AF_VSOCK, `O_PATH`, `Fstat`), testify in tests. Firecracker v1.17.0 with its vsock device (Unix socket backend), systemd in the guest.

**Spec:** `docs/superpowers/specs/2026-10-13-phase2b-guest-agent-exec-design.md`, on top of `docs/superpowers/specs/2026-10-12-phase2a-hvmd-core-design.md` (its plan: `docs/superpowers/plans/2026-10-12-phase2a-hvmd-core.md`). One correction to the spec, applied with this plan: Firecracker answers `CONNECT <port>\n` with `OK <host-side port>\n`, where the number is the port Firecracker assigned to the host end, so `guest.Dial` accepts any `OK <n>\n` line and treats anything else, or the connection closing, as refused.

## Global Constraints

- Module `github.com/kenaucly/hvm`; Go 1.24. Runtime dependencies stay `gopkg.in/yaml.v3`, `golang.org/x/sys`, `modernc.org/sqlite`; `github.com/stretchr/testify` in `_test.go` files only. No new modules.
- Every host command goes through `internal/run.Runner`. `os/exec` is allowed in exactly two places: `internal/run` and package `agent` (the real process runner, which runs only in the guest).
- Wire protocol: frame `type (1 byte) | length (4 bytes big-endian) | payload`; `wire.MaxPayload = 64 << 10`; `wire.Protocol = 1`; `wire.Port = 1024`. Frame types and JSON payloads exactly as the spec's table. hvmd never interprets `Stdout`/`Stderr` payloads.
- vsock: guest CID `3`, socket `/run/vsock.socket` inside the jail (`vmm.VsockInJail`), `PUT /vsock` after the network interface and before `InstanceStart`.
- Agent: listens on AF_VSOCK port 1024, any CID; `CGO_ENABLED=0` static build; installed in the image at `/usr/local/sbin/hvm-agent`, unit `/etc/systemd/system/hvm-agent.service` with the exact contents in the spec; host copy `/opt/hvm/bin/hvm-agent` (`hvmd --agent`).
- Agent session timings: 10 s to receive the request after `Hello`; on disconnect `SIGTERM` to the process group, `SIGKILL` 5 s later. Environment of the command: `PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`, `HOME`, `USER`, `LANG=C.UTF-8`, `HVM_WORKSPACE=<hostname>`, nothing else.
- hvmd timings: 5 s deadline on the `CONNECT` reply and on `Hello`; readiness polled every 200 ms (`statusPoll`) for 30 s (`agentReadyTimeout`).
- Error texts: `agent: guest agent did not answer within 30s`, `agent: protocol N not supported`, `connection to guest lost`; `hvm exec` exits with the guest's code, 125 for an `Error` frame or a lost connection, 1 for errors before the upgrade, 2 for usage.
- HTTP: `POST /v1/workspaces/{name}/exec`, headers `Connection: Upgrade` and `Upgrade: hvm-exec/1`, response `101 Switching Protocols` with `Upgrade: hvm-exec/1`. Pre-upgrade statuses: 400 bad body or missing upgrade, 404 unknown workspace, 409 `workspace is <state>`, 502 dial/hello/protocol failure.
- Tests pass without root, KVM or vsock on the host (`go vet ./... && go test -count=1 ./...`); anything needing them is skipped or guarded. Unix socket paths under 108 bytes (`t.TempDir()` directly, no deep nesting). Never `t.Parallel()` in `cmd/hvm` tests (they swap package variables).
- Commit messages: `feat(pkg): ...`, `fix(pkg): ...`, `refactor(pkg): ...`, `docs: ...`, each ending with the session's attribution trailers.
- Out of scope: PTY, `hvm ssh`, port forwarding, file copy, secrets, per-exec timeouts, limits on concurrent execs, agent upgrade in existing workspaces, remote contexts.

## Review Focus

1. **An exec request with an empty `argv`.** Expected: `hvm exec demo --` is a usage error (2); a request that reaches the agent with no argv gets an `Error` frame, never a panic. Tests: Task 2 `TestServeEmptyArgvIsError`, Task 8 `TestExecRejectsEmptyArgv`, Task 11 `TestExecUsage`.
2. **A relative `--workdir`** (`hvm exec --workdir src demo -- ls`). Expected: an `Error` frame `dir must be absolute: "src"`, not a silent run under `/`. Test: Task 2 `TestServeRelativeDirIsError`.
3. **A `Stdin` frame after `StdinEOF` or after the process has exited.** Expected: ignored; the session still ends with `Exit`. Test: Task 2 `TestServeIgnoresStdinAfterEOF`.
4. **A client that sends an oversized frame to hvmd** (length over 64 KiB). Expected: hvmd ends the exec, closing the guest side, instead of buffering or hanging. Test: Task 9 `TestExecOversizedClientFrameEndsStream`.
5. **An `Exit` or `Error` frame whose JSON does not parse** (a broken agent). Expected: the client returns an error naming the frame, exit 125 in the CLI, not a hang or a zero exit. Test: Task 10 `TestExecMalformedExitIsError`.

---

### Task 1: Frame codec (`agent/wire`)

**Files:**
- Create: `agent/wire/wire.go`
- Test: `agent/wire/wire_test.go`

**Interfaces:**
- Produces:
  ```go
  package wire

  const (
      Protocol   = 1          // compatibility contract carried in Hello
      Port       uint32 = 1024 // the agent's vsock port
      MaxPayload = 64 << 10   // longest payload a Decoder accepts or an Encoder sends
  )
  var ErrFrameTooLarge = errors.New("frame payload over 64 KiB")

  type Type byte
  const (
      TypeHello    Type = 1 // agent -> host, JSON Hello
      TypeExec     Type = 2 // host -> agent, JSON ExecRequest
      TypeStdin    Type = 3 // host -> agent, bytes
      TypeStdinEOF Type = 4 // host -> agent, no payload
      TypeStdout   Type = 5 // agent -> host, bytes
      TypeStderr   Type = 6 // agent -> host, bytes
      TypeExit     Type = 7 // agent -> host, JSON Exit
      TypeError    Type = 8 // agent -> host, JSON Error
  )
  func (t Type) String() string // "hello", "exec", "stdin", "stdin-eof", "stdout", "stderr", "exit", "error", else "type N"

  type Frame struct { Type Type; Payload []byte }
  func (f Frame) Unmarshal(v any) error // json.Unmarshal of Payload

  type Hello struct { Protocol int `json:"protocol"`; Version string `json:"version"` }
  type ExecRequest struct { Argv []string `json:"argv"`; User string `json:"user"`; Dir string `json:"dir"` }
  type Exit struct { Code int `json:"code"` }
  type Error struct { Message string `json:"message"` }

  type Encoder struct{ /* w io.Writer; mu sync.Mutex */ }
  func NewEncoder(w io.Writer) *Encoder
  func (e *Encoder) Write(f Frame) error          // ErrFrameTooLarge when len(Payload) > MaxPayload; header and payload in ONE w.Write; safe for concurrent use
  func (e *Encoder) WriteJSON(t Type, v any) error // json.Marshal then Write

  type Decoder struct{ /* r io.Reader */ }
  func NewDecoder(r io.Reader) *Decoder
  func (d *Decoder) Read() (Frame, error) // io.EOF only at a frame boundary; io.ErrUnexpectedEOF mid-frame; ErrFrameTooLarge for a length > MaxPayload, read before any payload byte; Payload is nil for length 0
  ```
  The decoder does not check `Type`: unknown types are the consumer's business.

- [ ] **Step 1: Write the failing tests**

```go
package wire

func TestRoundTripEveryType(t *testing.T) {
    var buf bytes.Buffer
    enc, dec := NewEncoder(&buf), NewDecoder(&buf)
    frames := []Frame{
        {Type: TypeHello, Payload: []byte(`{"protocol":1,"version":"v0.3.0"}`)},
        {Type: TypeExec, Payload: []byte(`{"argv":["id"],"user":"","dir":""}`)},
        {Type: TypeStdin, Payload: []byte("abc")},
        {Type: TypeStdinEOF},
        {Type: TypeStdout, Payload: bytes.Repeat([]byte("x"), MaxPayload)},
        {Type: TypeStderr, Payload: []byte("e")},
        {Type: TypeExit, Payload: []byte(`{"code":3}`)},
        {Type: TypeError, Payload: []byte(`{"message":"no"}`)},
    }
    for _, f := range frames {
        require.NoError(t, enc.Write(f))
    }
    for _, want := range frames {
        got, err := dec.Read()
        require.NoError(t, err)
        assert.Equal(t, want.Type, got.Type)
        assert.Equal(t, want.Payload, got.Payload)
    }
    _, err := dec.Read()
    assert.ErrorIs(t, err, io.EOF)
}

func TestWireFormat(t *testing.T) {
    var buf bytes.Buffer
    require.NoError(t, NewEncoder(&buf).Write(Frame{Type: TypeStdin, Payload: []byte("hi")}))
    assert.Equal(t, []byte{3, 0, 0, 0, 2, 'h', 'i'}, buf.Bytes())
}

func TestEncoderWritesFrameInOneCall(t *testing.T) {
    w := &countingWriter{} // records the number of Write calls and the bytes
    require.NoError(t, NewEncoder(w).Write(Frame{Type: TypeStdout, Payload: []byte("abc")}))
    assert.Equal(t, 1, w.calls)
}

func TestEncoderRefusesOversizedPayload(t *testing.T) {
    var buf bytes.Buffer
    err := NewEncoder(&buf).Write(Frame{Type: TypeStdin, Payload: make([]byte, MaxPayload+1)})
    assert.ErrorIs(t, err, ErrFrameTooLarge)
    assert.Zero(t, buf.Len(), "nothing written")
}

func TestDecoderRefusesOversizedLength(t *testing.T) {
    hdr := []byte{5, 0, 1, 0, 1} // length 65537
    _, err := NewDecoder(bytes.NewReader(hdr)).Read()
    assert.ErrorIs(t, err, ErrFrameTooLarge)
}

func TestDecoderReportsTruncation(t *testing.T) {
    for _, in := range [][]byte{{5, 0, 0}, {5, 0, 0, 0, 4, 'a', 'b'}} {
        _, err := NewDecoder(bytes.NewReader(in)).Read()
        assert.ErrorIs(t, err, io.ErrUnexpectedEOF, "%v", in)
    }
}

func TestJSONHelpers(t *testing.T) {
    var buf bytes.Buffer
    require.NoError(t, NewEncoder(&buf).WriteJSON(TypeExit, Exit{Code: 7}))
    f, err := NewDecoder(&buf).Read()
    require.NoError(t, err)
    assert.Equal(t, TypeExit, f.Type)
    var e Exit
    require.NoError(t, f.Unmarshal(&e))
    assert.Equal(t, 7, e.Code)
    assert.Error(t, Frame{Type: TypeExit, Payload: []byte("{")}.Unmarshal(&e))
}

func TestTypeString(t *testing.T) {
    assert.Equal(t, "stdin-eof", TypeStdinEOF.String())
    assert.Equal(t, "type 42", Type(42).String())
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./agent/wire/`
Expected: FAIL to compile, `undefined: NewEncoder`

- [ ] **Step 3: Implement `agent/wire/wire.go`**

Package doc: the frame protocol shared by the CLI, hvmd and the agent. The Encoder builds `5+len(Payload)` bytes and writes them in one call under its mutex; the Decoder uses `io.ReadFull` for the 5-byte header, checks the length, then `io.ReadFull` for the payload.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./agent/wire/ && go test ./agent/wire/`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add agent/wire
git commit -m "feat(wire): frame codec and payload types of the exec protocol"
```

---

### Task 2: Agent session logic (`agent`)

**Files:**
- Create: `agent/agent.go`, `agent/export_test.go`
- Test: `agent/agent_test.go`

**Interfaces:**
- Consumes: `agent/wire` from Task 1.
- Produces:
  ```go
  package agent

  // Process is a started command: its three pipes, its end, and a way to signal its process group.
  type Process interface {
      Stdin() io.WriteCloser
      Stdout() io.Reader
      Stderr() io.Reader
      Wait() (code int, err error)   // exit code, or 128+signal when a signal killed it; err only when waiting itself failed
      Signal(sig syscall.Signal) error // delivered to the process group
  }
  // Runner starts the command of an ExecRequest whose shape Serve has already checked (argv non-empty, Dir absolute or empty).
  // An error means the command did not start (unknown user, missing dir, not executable) and becomes an Error frame.
  type Runner interface {
      Start(ctx context.Context, req wire.ExecRequest) (Process, error)
  }
  // Serve runs one session on conn: Hello (with version), one request within 10 s, the pump, Exit.
  // (The spec writes agent.Serve(ctx, conn, runner); version is added so Hello can carry the build's git describe, and conn is an io.ReadWriteCloser so net.Pipe and *os.File both serve.)
  // It returns nil after a normal Exit or a probe (peer closed without a request), else why the session ended early.
  func Serve(ctx context.Context, conn io.ReadWriteCloser, r Runner, version string) error
  ```
  Session rules, in order:
  1. Write `Hello{Protocol: wire.Protocol, Version: version}`.
  2. Read one frame; a `time.AfterFunc(requestTimeout, conn.Close)` is armed first and stopped once a frame arrives. `io.EOF` before any frame: return nil (a probe). Any other type than `TypeExec`: write `Error{"expected exec, got <type>"}`, close, return an error. An `Exec` payload that does not parse: `Error{"bad exec request: <err>"}`, close, return an error.
  3. Shape checks before `Start`: empty `Argv` → `Error{"argv must not be empty"}`; `Dir` set but not `filepath.IsAbs` → `Error{"dir must be absolute: \"<dir>\""}`. Each ends the session with a close and a nil return (the peer got its answer).
  4. `r.Start(ctx, req)` error → `Error{<err.Error()>}`, close, return nil.
  5. Pump: goroutine A reads frames from conn: `TypeStdin` → write to `p.Stdin()` (errors ignored, including after it is closed); `TypeStdinEOF` → close `p.Stdin()` once; any other type, or a read error before the process has exited, counts as a disconnect. Goroutines B and C copy `p.Stdout()` and `p.Stderr()` into `TypeStdout`/`TypeStderr` frames through ONE `wire.Encoder` (its mutex serialises them), reading with a `MaxPayload` buffer so no frame is too large. The Exit frame is written only after `Wait` returned and B and C are done.
  6. Disconnect (A ends before Wait has returned): `p.Signal(syscall.SIGTERM)`, and `killDelay` later, if the process is still running, `p.Signal(syscall.SIGKILL)`; no Exit is written; Serve returns an error `"peer closed before the command exited"`. Make sure B, C and the waiter are all collected before Serve returns, and that the kill timer is stopped if the process exits first.
  7. Normal end: `WriteJSON(TypeExit, Exit{Code: code})`, close conn, return nil. A `Wait` error is reported as `Error{<err>}` instead of Exit.
  8. `ctx` done at any point closes conn, which goroutine A sees as a disconnect.
- `agent/export_test.go`: `func SetTimings(t testing.TB, request, kill time.Duration)` swapping the package vars `requestTimeout` (10 s) and `killDelay` (5 s) until `t` ends.

- [ ] **Step 1: Write the failing tests**

Build a `fakeRunner`/`fakeProcess` in `agent_test.go` (package `agent_test`):

```go
// fakeProcess is a Process the test drives: what Serve writes to Stdin() lands in stdin;
// out and errOut are the write ends Serve reads from; exit releases Wait with its code;
// signals records Signal calls in order.
type fakeProcess struct {
    stdinR, stdinW *io.PipeReader/*Writer*/ ; out, errOut *io.PipeWriter
    exit chan int; signals []syscall.Signal; mu sync.Mutex
}
// fakeRunner records the request and returns proc, or startErr when set.
type fakeRunner struct { req wire.ExecRequest; proc *fakeProcess; startErr error; started chan struct{} }

// session starts Serve on one end of a net.Pipe and returns the host end wrapped in an encoder/decoder plus the Serve result channel.
func session(t *testing.T, r *fakeRunner) (host net.Conn, enc *wire.Encoder, dec *wire.Decoder, done <-chan error)
```

Tests (each reads the `Hello` first and asserts `Protocol == 1` and `Version == "test"`):

```go
func TestServeHelloThenExitCode(t *testing.T) {
    // send Exec{Argv: ["sh","-c","exit 3"]}; fake process: write "out" to out, "err" to errOut, close both, exit <- 3
    // expect frames in any order between outputs: Stdout "out", Stderr "err", then Exit{Code: 3}, then io.EOF from dec
    // assert r.req.Argv == ["sh","-c","exit 3"]; done receives nil
}

func TestServeStdinPumpedAndClosedOnEOF(t *testing.T) {
    // send Exec, then Stdin "ab", Stdin "c", StdinEOF
    // the fake's stdinR reads "abc" then io.EOF
    // then exit <- 0 -> Exit{0}
}

func TestServeInterleavesStdoutAndStderr(t *testing.T) {
    // alternately write "1" to out, "2" to errOut, "3" to out with a short sleep between; expect the three frames in that order with the right types
}

func TestServeSignalDeathIs128PlusSignal(t *testing.T) {
    // exit <- 137 (the runner reports 128+9 itself) -> Exit{137}; this test pins that Serve passes the code through untouched
}

func TestServeStartErrorIsErrorFrame(t *testing.T) {
    // startErr = errors.New(`unknown user "bob"`) -> Error{Message: `unknown user "bob"`}, then io.EOF; done receives nil
}

func TestServeEmptyArgvIsError(t *testing.T) {
    // Exec{Argv: nil} -> Error{"argv must not be empty"}; the runner's Start is never called
}

func TestServeRelativeDirIsError(t *testing.T) {
    // Exec{Argv: ["ls"], Dir: "src"} -> Error{`dir must be absolute: "src"`}; Start never called
}

func TestServeDisconnectTerminatesThenKills(t *testing.T) {
    agent.SetTimings(t, time.Second, 50*time.Millisecond)
    // send Exec; once r.started is closed, host.Close()
    // within 1 s the fake has signals [SIGTERM, SIGKILL] (it never exits on its own); then exit <- 143 to let Serve finish
    // done receives a non-nil error; no Exit frame was ever written (host is closed, so assert via the fake: Serve returned error)
}

func TestServeDisconnectKillTimerStopsWhenProcessExits(t *testing.T) {
    agent.SetTimings(t, time.Second, 200*time.Millisecond)
    // host.Close() after start; on SIGTERM the fake exits with 143 at once; wait 400 ms; signals == [SIGTERM] only
}

func TestServeRequestTimeout(t *testing.T) {
    agent.SetTimings(t, 100*time.Millisecond, time.Second)
    // read Hello, send nothing; dec.Read returns an error (EOF) within 1 s; done receives a non-nil error mentioning "request"
}

func TestServeProbeIsNotAnError(t *testing.T) {
    // read Hello, host.Close(); done receives nil
}

func TestServeNonExecFirstFrameIsError(t *testing.T) {
    // send Stdin "x" first -> Error{"expected exec, got stdin"}, EOF, done non-nil
}

func TestServeIgnoresStdinAfterEOF(t *testing.T) {
    // Exec, StdinEOF, Stdin "late", then exit <- 0 -> Exit{0}; the fake's stdinR saw EOF and nothing else; no panic
}

func TestServeOutputChunksFitMaxPayload(t *testing.T) {
    // the fake writes 3*MaxPayload bytes to out in one Write; every Stdout frame has len(Payload) <= MaxPayload and they concatenate to the input
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./agent/`
Expected: FAIL to compile, `undefined: agent.Serve`

- [ ] **Step 3: Implement `agent/agent.go` and `agent/export_test.go`**

Package doc: the guest agent's session logic; `cmd/hvm-agent` supplies the listener and the real Runner. Keep the three pump goroutines and the waiter joined through a `sync.WaitGroup`; guard "process exited" with a channel closed after `Wait` returns so goroutine A can tell a disconnect from the host closing after Exit.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./agent/ && go test -count=1 -race ./agent/`
Expected: PASS, no races

- [ ] **Step 5: Commit**

```bash
git add agent
git commit -m "feat(agent): exec session over the wire protocol behind a Runner interface"
```

---

### Task 3: The `hvm-agent` binary: real runner and vsock listener

**Files:**
- Create: `agent/exec.go`, `cmd/hvm-agent/main.go`, `cmd/hvm-agent/vsock.go`
- Test: `agent/exec_test.go`, `cmd/hvm-agent/vsock_test.go`

**Interfaces:**
- Consumes: `agent.Runner`, `agent.Process`, `agent.Serve` (Task 2); `wire.Port` (Task 1).
- Produces:
  ```go
  package agent
  // ExecRunner runs commands with os/exec as the user of the request. Hostname is what HVM_WORKSPACE carries.
  type ExecRunner struct { Hostname string }
  func (ExecRunner) Start(ctx context.Context, req wire.ExecRequest) (Process, error)
  ```
  Rules of `Start`:
  - `req.User == ""` → `user.LookupId("0")`; else `user.Lookup(req.User)`, failure → `fmt.Errorf("unknown user %q", req.User)`. uid and gid from the record; supplementary groups from `u.GroupIds()` (ignore a lookup error: empty list).
  - Dir: `req.Dir` if set; else the user's home if `os.Stat` says it is a directory; else `/`. A `req.Dir` that is not a directory → `fmt.Errorf("dir %s: %w", dir, err)` from `os.Stat` (`not a directory` when it is a file).
  - `exec.CommandContext` is NOT used (ctx would kill the process on cancel without the TERM/KILL sequence); `exec.Command(req.Argv[0], req.Argv[1:]...)` with `Dir`, `Env` exactly `PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`, `HOME=<home>`, `USER=<name>`, `LANG=C.UTF-8`, `HVM_WORKSPACE=<Hostname>`; `SysProcAttr{Setpgid: true}` and `Credential{Uid, Gid, Groups}` only when uid or gid differs from `os.Getuid()`/`os.Getgid()` (so root stays root without a credential switch and tests run as themselves). `Argv[0]` without a slash is looked up by hand in the fixed PATH above, not with `exec.LookPath`, which reads the agent's own environment; a miss → `fmt.Errorf("%s: not found in PATH", argv0)`. Set `cmd.Path` to the hit.
  - `StdinPipe`, `StdoutPipe`, `StderrPipe`, then `cmd.Start()`; a start error is returned as is (`exec: "x": executable file not found` style messages are fine).
  - `Wait`: `cmd.Wait()`; `*exec.ExitError` with `ws.Signaled()` → `128 + int(ws.Signal())`, else `ws.ExitStatus()`; nil → 0; any other error → `(−1, err)`.
  - `Signal(sig)`: `syscall.Kill(-pid, sig)` (the process group); `ESRCH` is not an error.

  `cmd/hvm-agent/vsock.go`:
  ```go
  // listenVsock binds an AF_VSOCK stream socket to port on any CID and returns its descriptor.
  func listenVsock(port uint32) (int, error)
  // accept takes the next connection of fd, non-blocking so that Close unblocks a pending Read, as an *os.File.
  func accept(fd int) (*os.File, error) // retries EINTR; ECONNABORTED is returned to the caller to continue on
  ```
  `cmd/hvm-agent/main.go`: `var version = "dev"` (link-time), `slog` text handler on stderr, `listenVsock(wire.Port)` (fatal on error, exit 1 so systemd restarts it), `ExecRunner{Hostname: os.Hostname()}`, accept loop: each connection served by `go func() { if err := agent.Serve(ctx, f, runner, version); err != nil { slog.Warn("session", "err", err) } }()`. `SIGTERM` cancels ctx and closes the listener; the loop exits on the listener error.

- [ ] **Step 1: Write the failing tests**

```go
// agent/exec_test.go (package agent_test). Commands run as the test's own user:
// self is user.Current().Username unless the test runs as root, when "" (root) is used.
func TestExecRunnerExitCodeAndOutput(t *testing.T) {
    p, err := agent.ExecRunner{Hostname: "ws"}.Start(ctx, wire.ExecRequest{Argv: []string{"sh", "-c", "echo out; echo err >&2; exit 3"}, User: self(t)})
    require.NoError(t, err)
    // read Stdout() -> "out\n", Stderr() -> "err\n"; code, err := p.Wait(); 3, nil
}

func TestExecRunnerStdinAndEnv(t *testing.T) {
    // Argv: sh -c 'cat; echo "$PATH|$HOME|$USER|$LANG|$HVM_WORKSPACE|$PWD"; env', User: self, Dir: "/"
    // write "in\n" to Stdin(), close; stdout starts with "in\n/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin|<home>|<name>|C.UTF-8|ws|/\n";
    // the env lines that follow, with the keys a shell adds itself (PWD, OLDPWD, SHLVL, _) removed, are exactly the keys PATH, HOME, USER, LANG, HVM_WORKSPACE
}

func TestExecRunnerSignalIs128Plus(t *testing.T) {
    // Argv: sleep 30; Signal(SIGTERM); Wait -> 143
}

func TestExecRunnerSignalsTheGroup(t *testing.T) {
    // Argv: sh -c 'sleep 30 & wait'; Signal(SIGKILL) then Wait returns 137 within 2 s (a group kill reaches the child sleep, so sh's wait ends)
}

func TestExecRunnerUnknownUser(t *testing.T) {
    _, err := agent.ExecRunner{}.Start(ctx, wire.ExecRequest{Argv: []string{"id"}, User: "no-such-user-hvm"})
    assert.EqualError(t, err, `unknown user "no-such-user-hvm"`)
}

func TestExecRunnerMissingDir(t *testing.T) {
    // Dir: filepath.Join(t.TempDir(), "nope") -> error containing "no such file"
}

func TestExecRunnerNotFound(t *testing.T) {
    // Argv: ["definitely-not-a-command"] -> error "definitely-not-a-command: not found in PATH"
}

func TestExecRunnerDefaultDirIsHomeThenRoot(t *testing.T) {
    // Argv: pwd, User: self, Dir: "" -> the user's home when it exists (compare with user.Current().HomeDir), which it does for the test user
}

// cmd/hvm-agent/vsock_test.go
func TestListenVsock(t *testing.T) {
    fd, err := listenVsock(wire.Port)
    if errors.Is(err, unix.EAFNOSUPPORT) || errors.Is(err, unix.EADDRINUSE) || errors.Is(err, unix.ENODEV) {
        t.Skip("no vsock on this host:", err)
    }
    require.NoError(t, err)
    unix.Close(fd)
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./agent/ ./cmd/hvm-agent/`
Expected: FAIL to compile, `undefined: agent.ExecRunner`, `undefined: listenVsock`

- [ ] **Step 3: Implement `agent/exec.go`, `cmd/hvm-agent/vsock.go`, `cmd/hvm-agent/main.go`**

For the accepted descriptor: `unix.Accept4(fd, unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)` then `os.NewFile(uintptr(nfd), "vsock")`; a non-blocking descriptor gives a pollable `*os.File`, so `Close` unblocks the session's pending `Read`. `*os.File` satisfies `io.ReadWriteCloser`, which is all `Serve` needs.

- [ ] **Step 4: Run tests and a static build**

Run: `go vet ./agent/ ./cmd/hvm-agent/ && go test -count=1 -race ./agent/ ./cmd/hvm-agent/ && CGO_ENABLED=0 go build -o /dev/null ./cmd/hvm-agent`
Expected: PASS; the vsock test may be skipped on a host without vsock; the build succeeds.

- [ ] **Step 5: Commit**

```bash
git add agent cmd/hvm-agent
git commit -m "feat(agent): os/exec runner and the hvm-agent vsock binary"
```

---

### Task 4: hvmd's side of vsock (`guest`) and the fake agent socket (`guest/guesttest`)

**Files:**
- Create: `guest/guest.go`, `guest/guesttest/server.go`
- Test: `guest/guest_test.go`

**Interfaces:**
- Consumes: `wire` (Task 1).
- Produces:
  ```go
  package guest

  // ErrProtocol is matched (errors.Is) by a Hello whose protocol is not wire.Protocol.
  var ErrProtocol = errors.New("protocol not supported")
  // ProtocolError is the error Hello returns for protocol p: "protocol <p> not supported"; Is(ErrProtocol) is true.
  type ProtocolError struct{ Protocol int }
  func (e *ProtocolError) Error() string
  func (e *ProtocolError) Is(target error) bool

  // ErrRefused reports a CONNECT that Firecracker did not answer with OK (no listener in the guest, or the VM is gone).
  var ErrRefused = errors.New("vsock connection refused")

  // Dial connects to guest port port through Firecracker's vsock Unix socket at socketPath, which must be a socket owned by uid.
  func Dial(ctx context.Context, socketPath string, uid int, port uint32) (net.Conn, error)
  // Hello reads the agent's Hello frame from conn, under a 5 s deadline, and checks its protocol.
  func Hello(ctx context.Context, conn net.Conn) (wire.Hello, error)
  // Probe is Dial, Hello, Close on wire.Port.
  func Probe(ctx context.Context, socketPath string, uid int) error
  ```
  `Dial`: `unix.Open(socketPath, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)` (an `ELOOP` from a symlink is returned as `vsock <path>: is a symlink`); `unix.Fstat`; `Mode&S_IFMT != S_IFSOCK` → `vsock <path>: not a socket`; `Uid != uid` → `vsock <path>: owned by uid <got>, want <uid>`; then `net.Dialer{}.DialContext(ctx, "unix", "/proc/self/fd/<fd>")`; the descriptor is closed after the connect whatever happened. Then write `CONNECT <port>\n`, read one line with `bufio.Reader` under the deadline, accept exactly `OK <digits>\n` (any number), else (another line, EOF, or an error) close and return `fmt.Errorf("vsock connect port %d: %w", port, ErrRefused)` (wrapping a non-EOF read error too: `"%w: %v"`). Return the conn with the bufio reader's buffered bytes preserved: wrap it in a small `net.Conn` whose `Read` drains the `bufio.Reader` (the agent's Hello may already be in the buffer).
  Deadlines: `deadline(ctx, 5*time.Second)` = now + 5 s, or ctx's deadline if earlier; set with `SetDeadline` for the CONNECT exchange and `SetReadDeadline` for `Hello`; cleared (zero time) before returning a usable conn. A deadline hit is returned as `fmt.Errorf("vsock: no reply within 5s: %w", err)` for CONNECT and `fmt.Errorf("hello: %w", err)` for Hello.
  `Hello`: `wire.NewDecoder(conn).Read()`; type not `TypeHello` → `hello: expected hello, got <type>`; bad JSON → `hello: <err>`; `Protocol != wire.Protocol` → `&ProtocolError{Protocol: h.Protocol}`.

  ```go
  package guesttest

  // Server is a fake of Firecracker's vsock Unix socket for tests: it answers "CONNECT <port>\n" with "OK 4000\n" and hands the connection to its handler.
  type Server struct {
      Socket string // path of the Unix socket, under t.TempDir()
  }
  // Listen starts a Server that serves each connection with h after the handshake, closing the connection when h returns. nil h closes at once (a port nobody listens on: no OK is sent, the connection is just closed).
  func Listen(t testing.TB, h func(port uint32, conn net.Conn)) *Server
  // Refusing returns a Server that closes every connection without answering, like Firecracker with no guest listener.
  func Refusing(t testing.TB) *Server
  // Agent returns a handler that writes hello then runs serve (which may be nil: wait for the peer to close), for a Server standing in for hvm-agent.
  func Agent(hello wire.Hello, serve func(conn net.Conn)) func(port uint32, conn net.Conn)
  // Connections returns how many connections the Server has accepted so far.
  func (s *Server) Connections() int
  ```
  The server is closed by `t.Cleanup`; handlers run in their own goroutines.

- [ ] **Step 1: Write the failing tests**

```go
package guest_test

func TestDialHandshakeAndHello(t *testing.T) {
    var gotPort uint32
    srv := guesttest.Listen(t, func(port uint32, c net.Conn) {
        gotPort = port
        guesttest.Agent(wire.Hello{Protocol: 1, Version: "v1"}, func(c net.Conn) {
            f, _ := wire.NewDecoder(c).Read() // the Exec we send below
            assert.Equal(t, wire.TypeExec, f.Type)
        })(port, c)
    })
    conn, err := guest.Dial(ctx, srv.Socket, os.Getuid(), 1024)
    require.NoError(t, err)
    defer conn.Close()
    h, err := guest.Hello(ctx, conn)
    require.NoError(t, err)
    assert.Equal(t, wire.Hello{Protocol: 1, Version: "v1"}, h)
    assert.Equal(t, uint32(1024), gotPort)
    require.NoError(t, wire.NewEncoder(conn).WriteJSON(wire.TypeExec, wire.ExecRequest{Argv: []string{"id"}}))
}

func TestDialHelloAlreadyBuffered(t *testing.T) {
    // rawListen(t, func(c net.Conn)) is a test-local net.Listen("unix") fake whose handler gets the accepted conn with no handshake done.
    srv := rawListen(t, func(c net.Conn) {
        br := bufio.NewReader(c)
        line, _ := br.ReadString('\n')
        assert.Equal(t, "CONNECT 1024\n", line)
        var buf bytes.Buffer
        buf.WriteString("OK 4000\n")
        _ = wire.NewEncoder(&buf).WriteJSON(wire.TypeHello, wire.Hello{Protocol: 1, Version: "x"})
        _, _ = c.Write(buf.Bytes()) // reply and Hello in ONE write
        <-peerClosed(c)
    })
    conn, err := guest.Dial(ctx, srv, os.Getuid(), 1024)
    require.NoError(t, err)
    defer conn.Close()
    h, err := guest.Hello(ctx, conn)
    require.NoError(t, err)
    assert.Equal(t, "x", h.Version, "bytes buffered during the handshake are not lost")
}

func TestDialRefused(t *testing.T) {
    srv := guesttest.Refusing(t)
    _, err := guest.Dial(ctx, srv.Socket, os.Getuid(), 1024)
    assert.ErrorIs(t, err, guest.ErrRefused)
}

func TestDialTimesOutWithoutReply(t *testing.T) {
    srv := rawListen(t, func(c net.Conn) { <-peerClosed(c) }) // never answers CONNECT
    dctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
    defer cancel()
    start := time.Now()
    _, err := guest.Dial(dctx, srv, os.Getuid(), 1024)
    assert.ErrorContains(t, err, "no reply")
    assert.Less(t, time.Since(start), time.Second)
}

func TestDialRejectsWrongOwner(t *testing.T) {
    srv := guesttest.Refusing(t)
    _, err := guest.Dial(ctx, srv.Socket, os.Getuid()+1, 1024)
    assert.ErrorContains(t, err, "owned by uid")
}

func TestDialRejectsNonSocket(t *testing.T) {
    p := filepath.Join(t.TempDir(), "f")
    require.NoError(t, os.WriteFile(p, nil, 0o600))
    _, err := guest.Dial(ctx, p, os.Getuid(), 1024)
    assert.ErrorContains(t, err, "not a socket")
}

func TestDialRejectsSymlink(t *testing.T) {
    srv := guesttest.Refusing(t)
    link := filepath.Join(t.TempDir(), "l.sock")
    require.NoError(t, os.Symlink(srv.Socket, link))
    _, err := guest.Dial(ctx, link, os.Getuid(), 1024)
    assert.ErrorContains(t, err, "symlink")
}

func TestHelloProtocolMismatch(t *testing.T) {
    srv := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: 2, Version: "v2"}, nil))
    err := guest.Probe(ctx, srv.Socket, os.Getuid())
    assert.ErrorIs(t, err, guest.ErrProtocol)
    assert.EqualError(t, err, "protocol 2 not supported")
}

func TestHelloTimesOut(t *testing.T) {
    srv := guesttest.Listen(t, func(_ uint32, c net.Conn) { <-peerClosed(c) }) // OK sent, no Hello
    dctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
    defer cancel()
    start := time.Now()
    err := guest.Probe(dctx, srv.Socket, os.Getuid())
    assert.ErrorContains(t, err, "hello:")
    assert.Less(t, time.Since(start), time.Second, "the Hello deadline follows ctx")
}

func TestHelloWrongFrame(t *testing.T) {
    // handler writes a Stdout frame first -> error "hello: expected hello, got stdout"
}

func TestProbeClosesConnection(t *testing.T) {
    closed := make(chan struct{})
    srv := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: 1}, func(c net.Conn) { <-peerClosed(c); close(closed) }))
    require.NoError(t, guest.Probe(ctx, srv.Socket, os.Getuid()))
    assert.Equal(t, 1, srv.Connections())
    select {
    case <-closed:
    case <-time.After(time.Second):
        t.Fatal("the agent side was not closed")
    }
}

// peerClosed returns a channel closed once a Read on c fails (the peer closed it); it discards what it reads.
func peerClosed(c net.Conn) <-chan struct{}
// rawListen starts a Unix listener under t.TempDir() that runs h on each accepted connection with no CONNECT handshake, and returns its path.
func rawListen(t *testing.T, h func(c net.Conn)) string
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./guest/`
Expected: FAIL to compile, `undefined: guest.Dial`

- [ ] **Step 3: Implement `guest/guest.go` and `guest/guesttest/server.go`**

Package doc for `guest`: hvmd's side of the vsock link to a workspace's agent, with the owner check explained (the jail root belongs to the VM's uid; a path-based connect could be redirected by a symlink to hvmd's own API socket).

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./guest/... && go test -count=1 -race ./guest/...`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add guest
git commit -m "feat(guest): dial, hello and probe over Firecracker's vsock socket"
```

---

### Task 5: The vsock device (`vmm`, `fcapi`)

**Files:**
- Modify: `vmm/fcapi/client.go`, `vmm/configure.go`, `vmm/jail.go`
- Test: `vmm/fcapi/client_test.go`, `vmm/configure_test.go`, `vmm/jail_test.go`

**Interfaces:**
- Produces:
  ```go
  // fcapi
  type Vsock struct { GuestCID uint32 `json:"guest_cid"`; UDSPath string `json:"uds_path"` }
  func (c *Client) PutVsock(ctx context.Context, v Vsock) error // PUT /vsock

  // vmm
  const VsockInJail = "/run/vsock.socket" // the vsock Unix socket Firecracker creates inside the chroot
  const GuestCID = 3
  type MachineConfig struct { ...; VsockPath string } // uds_path of the vsock device as Firecracker sees it; empty means no device
  type Jail struct { ...; VsockPath string } // Root + "/run/vsock.socket"
  ```
  `Configure` issues `PUT /vsock` with `{guest_cid: 3, uds_path: cfg.VsockPath}` after `PUT /network-interfaces/eth0` and before `PUT /actions`, only when `VsockPath` is not empty.

- [ ] **Step 1: Write the failing tests**

```go
// vmm/fcapi/client_test.go (add)
func TestPutVsock(t *testing.T) {
    srv := fcapitest.NewRecorder(t, 204)
    require.NoError(t, New(srv.Socket).PutVsock(ctx, Vsock{GuestCID: 3, UDSPath: "/run/vsock.socket"}))
    assert.Equal(t, []string{"PUT /vsock"}, srv.Lines())
    assert.JSONEq(t, `{"guest_cid":3,"uds_path":"/run/vsock.socket"}`, srv.At(0).Body)
}

// vmm/configure_test.go: TestConfigureOrder gains VsockPath: VsockInJail and expects
// []string{"PUT /machine-config", "PUT /boot-source", "PUT /drives/rootfs", "PUT /network-interfaces/eth0", "PUT /vsock", "PUT /actions"}
// with assert.JSONEq(t, `{"guest_cid":3,"uds_path":"/run/vsock.socket"}`, srv.At(4).Body) and InstanceStart at 5.
func TestConfigureWithoutVsock(t *testing.T) {
    // VsockPath empty -> the five calls of phase 2a, no PUT /vsock
}

// vmm/jail_test.go (add to the JailFor test or new)
func TestJailVsockPath(t *testing.T) {
    j, err := JailFor(JailConfig{ID: "abc", FirecrackerBin: "/opt/hvm/bin/firecracker", ChrootBase: "/srv/jailer"})
    require.NoError(t, err)
    assert.Equal(t, "/srv/jailer/firecracker/abc/root/run/vsock.socket", j.VsockPath)
}
```

`manager/start_test.go` `TestStartHappyPath` keeps passing for now (the manager does not set `VsockPath` until Task 7); do not touch it in this task.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./vmm/...`
Expected: FAIL to compile, `undefined: Vsock`, `unknown field VsockPath`

- [ ] **Step 3: Implement**

`PutVsock` is one more `c.put(ctx, "/vsock", v)`. `jail()` fills `VsockPath: filepath.Join(root, VsockInJail)`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./... && go test -count=1 ./vmm/... ./manager/`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add vmm
git commit -m "feat(vmm): configure the vsock device backed by the jail's Unix socket"
```

---

### Task 6: Bake the agent into the image (`image`, `manager.Config.Agent`, `hvmd --agent`)

**Files:**
- Create: `image/assets/hvm-agent.service`
- Modify: `image/provision.go`, `image/builder.go`, `manager/manager.go` (Config), `manager/create.go:151`, `manager/manager_test.go` (fixture), `cmd/hvmd/main.go` (flag, check, Config)
- Test: `image/provision_test.go`, `image/builder_test.go`, `cmd/hvmd/main_test.go`

**Interfaces:**
- Produces:
  ```go
  // image
  type DockerBuildx struct { Run run.Runner; WorkDir string; Agent string } // Agent: host path of the hvm-agent binary copied into the image; required
  var ErrNoAgent = errors.New("agent binary path not set")           // Build fails with it when Agent == ""
  func ProvisionDockerfile(baseRef string) string                      // unchanged signature; now ends with the three agent lines
  // writeProvisionContext(dir, baseRef, agentPath string) error: Dockerfile, autologin.conf, hvm-agent (0755, a copy of agentPath), hvm-agent.service (0644, embedded)

  // manager
  type Config struct { ...; Agent string } // host path of hvm-agent, handed to image.DockerBuildx
  ```
  The provisioning Dockerfile template ends with exactly:
  ```dockerfile
  COPY hvm-agent /usr/local/sbin/hvm-agent
  COPY hvm-agent.service /etc/systemd/system/hvm-agent.service
  RUN systemctl enable hvm-agent
  ```
  `image/assets/hvm-agent.service` is byte for byte the unit in the spec's "Image provisioning" section (`DefaultDependencies=no`, `After=local-fs.target`, `Before=network-pre.target`, `ExecStart=/usr/local/sbin/hvm-agent`, `Restart=always`, `RestartSec=1`, `WantedBy=sysinit.target`).
  `cmd/hvmd`: flag `--agent` default `/opt/hvm/bin/hvm-agent` (`config.agent`); `serve` fails before touching the store with `agent binary: <stat error>` or `agent binary: <path> is not a regular file`; `manager.Config{Agent: c.agent}`.

- [ ] **Step 1: Write the failing tests**

```go
// image/provision_test.go
func TestProvisionDockerfileInstallsAgent(t *testing.T) {
    df := image.ProvisionDockerfile("hvm-build/demo:user")
    assert.True(t, strings.HasSuffix(df, "COPY hvm-agent /usr/local/sbin/hvm-agent\nCOPY hvm-agent.service /etc/systemd/system/hvm-agent.service\nRUN systemctl enable hvm-agent\n"))
}

// image/builder_test.go: every DockerBuildx in the existing tests gets Agent: agentFile(t), a helper writing "AGENT" to <t.TempDir()>/hvm-agent, mode 0700.
func TestBuildWritesProvisionContext(t *testing.T) {
    // existing assertions, plus:
    agent, err := os.ReadFile(filepath.Join(work, "provision", "hvm-agent"))
    require.NoError(t, err)
    assert.Equal(t, "AGENT", string(agent))
    info, _ := os.Stat(filepath.Join(work, "provision", "hvm-agent"))
    assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
    unit, err := os.ReadFile(filepath.Join(work, "provision", "hvm-agent.service"))
    require.NoError(t, err)
    assert.Equal(t, "[Unit]\nDescription=HVM guest agent\nDefaultDependencies=no\nAfter=local-fs.target\nBefore=network-pre.target\n\n[Service]\nExecStart=/usr/local/sbin/hvm-agent\nRestart=always\nRestartSec=1\n\n[Install]\nWantedBy=sysinit.target\n", string(unit))
}

func TestBuildRequiresAgent(t *testing.T) {
    f := &run.Fake{}
    err := image.DockerBuildx{Run: f, WorkDir: t.TempDir()}.Build(ctx, image.BuildRequest{ContextDir: "/src", Dockerfile: "/src/D", Tag: "t", OutputTar: "/o.tar"})
    assert.ErrorIs(t, err, image.ErrNoAgent)
    assert.Empty(t, f.Calls, "checked before docker runs")
}

func TestBuildFailsWhenAgentMissing(t *testing.T) {
    // Agent: "/nonexistent/hvm-agent" -> error containing "hvm-agent" and "no such file"; the user stage ran (1 call), the provisioning stage did not
}

// cmd/hvmd/main_test.go: TestParseFlagsDefaults asserts c.agent == "/opt/hvm/bin/hvm-agent" and that --agent /x sets it.
```

The manager fixture (`newFixtureWithRecorder`) writes `hvm-agent` (any bytes, 0700) under a `t.TempDir()` and sets `Config.Agent` to it so `Create` keeps working. `TestBuildStopsWhenUserStageFails` keeps its `Agent` set too.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./image/ ./manager/ ./cmd/hvmd/`
Expected: FAIL (`unknown field Agent`, the suffix assertion)

- [ ] **Step 3: Implement**

Copy the agent with a plain `os.ReadFile`/`os.WriteFile` (it is a few MiB; no need for streaming) and `os.Chmod(…, 0o755)` after the write so the umask does not matter. Check `Agent == ""` at the top of `Build`. The order inside `Build` stays: user stage, then `writeProvisionContext`, then the provisioning stage.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./... && go test -count=1 ./image/ ./manager/ ./cmd/hvmd/`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add image manager cmd/hvmd
git commit -m "feat(image): bake hvm-agent and its unit into the provisioning layer"
```

---

### Task 7: Start waits for the agent (`manager`)

**Files:**
- Modify: `manager/manager.go` (Config, New), `manager/start.go`, `manager/export_test.go`, `manager/manager_test.go` (fixture)
- Test: `manager/start_test.go`

**Interfaces:**
- Consumes: `guest.Probe`, `guest.ErrProtocol` (Task 4); `vmm.VsockInJail`, `Jail.VsockPath` (Task 5).
- Produces:
  ```go
  type Config struct {
      ...
      // VsockSocket returns the vsock Unix socket of a jail and the uid that must own it; production returns j.VsockPath and uid.
      // nil means exactly that, so hvmd need not set it; tests point it at a guesttest.Server owned by the test's uid.
      VsockSocket func(j *vmm.Jail, uid int) (path string, owner int)
  }
  ```
  `manager/start.go`:
  - `agentReadyTimeout` is a package `var` of 30 s; `export_test.go` gains `ShortenAgentTimeout(t testing.TB, d time.Duration)`.
  - `boot` passes `VsockPath: vmm.VsockInJail` to `vmm.Configure`, then runs the new last stage: `waitForAgent(ctx, r, unit, path, owner)`; its error is returned as `fmt.Errorf("agent: %w", err)` and `launched` is true.
  - `waitForAPI` is generalised: `waitWithUnit(ctx context.Context, r run.Runner, unit string, timeout time.Duration, ready func(ctx context.Context) error) error` keeps the unit poller and the result mapping (`unit exited: <exit string>`, `unit status: <err>`, else ready's error); `waitForAPI` becomes `waitWithUnit(ctx, r, unit, apiReadyTimeout, client.WaitReady)`.
  - `waitForAgent` = `waitWithUnit(ctx, r, unit, agentReadyTimeout, probeLoop)` where `probeLoop` calls `guest.Probe(ctx, path, owner)` at once and then every `statusPoll` until it returns nil, an error that `errors.Is(err, guest.ErrProtocol)` (returned as is), or ctx is done. A ctx deadline hit (`context.DeadlineExceeded` from ready, with the unit still active) is reported as `fmt.Errorf("guest agent did not answer within %v", agentReadyTimeout)`, so the stage reads `agent: guest agent did not answer within 30s`; a protocol error reads `agent: protocol 2 not supported`.
  - The fixture: `newFixtureWithRecorder` starts `f.agent = guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: 1, Version: "test"}, nil))` and sets `Config.VsockSocket` to return `f.agent.Socket, os.Getuid()`. `VsockSocket` reads `f.agent` at call time (not a captured copy), so the fixture helper `withAgent(t, srv *guesttest.Server)` just assigns `f.agent = srv`, before or after a start, without rebuilding `f.m`.
  - `Reconcile` is untouched (it does not probe).

- [ ] **Step 1: Write the failing tests**

```go
// manager/start_test.go
// TestStartHappyPath: the API call list becomes the six calls with "PUT /vsock" before "PUT /actions"
// (slice the last 6), the vsock body is `{"guest_cid":3,"uds_path":"/run/vsock.socket"}`, and
// assert.GreaterOrEqual(t, f.agent.Connections(), 1, "the agent was probed").

func TestStartWaitsForLateAgent(t *testing.T) {
    f := newFixture(t)
    ShortenAgentTimeout(t, 3*time.Second)
    late := guesttest.Listen(t, func(port uint32, c net.Conn) {
        if late.Connections() < 3 { c.Close(); return } // refuse the first two probes
        guesttest.Agent(wire.Hello{Protocol: 1}, nil)(port, c)
    })
    f.withAgent(t, late)
    f.create(t, 1000, "demo")
    f.r.show = []string{showActive}
    got, err := f.m.Start(ctx, 1000, "demo")
    require.NoError(t, err)
    assert.Equal(t, "running", got.State)
    assert.GreaterOrEqual(t, late.Connections(), 3)
}

func TestStartFailsWhenAgentNeverAnswers(t *testing.T) {
    f := newFixture(t)
    ShortenAgentTimeout(t, 500*time.Millisecond)
    f.withAgent(t, guesttest.Refusing(t))
    w := f.create(t, 1000, "demo")
    f.r.show = []string{showActive}
    f.r.afterKill = showKilled
    _, err := f.m.Start(ctx, 1000, "demo")
    require.EqualError(t, err, "agent: guest agent did not answer within 500ms")
    row, _ := f.st.GetByID(ctx, w.ID)
    assert.Equal(t, "stopped", row.State)
    assert.Equal(t, err.Error(), row.LastError)
    assert.Contains(t, f.r.calls(), "systemctl kill --signal=KILL hvm-vm-"+w.ID+".service")
    assert.NoDirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
}

func TestStartFailsAtOnceOnProtocolMismatch(t *testing.T) {
    f := newFixture(t)
    ShortenAgentTimeout(t, 5*time.Second)
    f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: 2}, nil)))
    w := f.create(t, 1000, "demo")
    f.r.show = []string{showActive}
    f.r.afterKill = showKilled
    start := time.Now()
    _, err := f.m.Start(ctx, 1000, "demo")
    require.EqualError(t, err, "agent: protocol 2 not supported")
    assert.Less(t, time.Since(start), 2*time.Second)
    row, _ := f.st.GetByID(ctx, w.ID)
    assert.Equal(t, "stopped", row.State)
}

func TestStartFailsWhenVMDiesWaitingForAgent(t *testing.T) {
    f := newFixture(t)
    ShortenAgentTimeout(t, 5*time.Second)
    f.withAgent(t, guesttest.Refusing(t))
    w := f.create(t, 1000, "demo")
    f.r.show = []string{showActive, showActive, showActive, showFailed1} // active through launch and the API wait, then dead
    start := time.Now()
    _, err := f.m.Start(ctx, 1000, "demo")
    require.ErrorContains(t, err, "agent: unit exited: exit-code, exit status 1")
    assert.Less(t, time.Since(start), 3*time.Second)
    row, _ := f.st.GetByID(ctx, w.ID)
    assert.Equal(t, "stopped", row.State)
}

func TestStartSilentAgentAfterConnectIsBounded(t *testing.T) {
    // the server answers OK but never sends Hello; ShortenAgentTimeout 500 ms; Start fails with the "did not answer" error within 2 s
    // (the Hello deadline follows the stage's context deadline, so a hostile silent peer cannot hold the stage for 5 s per probe)
}
```

The `show` scripts: count how many `systemctl show` calls precede the agent stage in the fixture (reset-failed is a `Run`, not a show; `waitForAPI` polls every 200 ms and the recorder answers at once, so it usually makes 0 or 1 show calls). Make the script robust: the poller of `waitWithUnit` reads the script's next entry on each call and the last entry repeats, so `[showActive, showActive, showActive, showFailed1]` gives three active answers before the failure; if the API wait made none, the agent stage sees three actives (600 ms) then the failure. Either way the test's 3 s bound holds.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./manager/ -run 'TestStart'`
Expected: FAIL (`unknown field VsockSocket`, `undefined: ShortenAgentTimeout`)

- [ ] **Step 3: Implement**

`New` defaults `cfg.VsockSocket` to `func(j *vmm.Jail, uid int) (string, int) { return j.VsockPath, uid }` when nil. In `boot`, compute `path, owner := m.cfg.VsockSocket(jail, jc.UID)`. Update `Start`'s doc comment: the workspace is running once the agent answered.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./manager/ && go test -count=1 -race ./manager/`
Expected: PASS (the stop, remove, reconcile and watch tests still pass: `running` builds on `Start`, which now probes the fixture's agent)

- [ ] **Step 5: Commit**

```bash
git add manager
git commit -m "feat(manager): start waits for the guest agent before the workspace is running"
```

---

### Task 8: `Manager.Exec`

**Files:**
- Create: `manager/exec.go`
- Modify: `manager/manager.go` (ErrGuest)
- Test: `manager/exec_test.go`

**Interfaces:**
- Consumes: `guest.Dial`, `guest.Hello` (Task 4); `Config.VsockSocket` (Task 7); `wire` (Task 1).
- Produces:
  ```go
  // ErrGuest reports that the workspace's agent could not be reached or did not speak the protocol: "guest unreachable: <detail>".
  var ErrGuest = errors.New("guest unreachable")

  // Exec starts req in ownerUID's running workspace name and returns the guest side of the session: a stream of wire frames
  // on which the caller sends Stdin/StdinEOF and receives Stdout/Stderr/Exit/Error, and which the caller closes.
  // A workspace that is not running fails with ErrState; an empty argv with ErrInvalid; dial, hello and protocol failures with ErrGuest.
  func (m *Manager) Exec(ctx context.Context, ownerUID int, name string, req wire.ExecRequest) (io.ReadWriteCloser, error)
  ```
  Order inside `Exec`: `len(req.Argv) == 0` → `fmt.Errorf("%w: exec: argv must not be empty", ErrInvalid)`; `m.lock` (ErrBusy as usual) held only around `m.st.Get` and the state check (`stateError(w.State)` unless running); unlock; `vmm.JailFor(m.jailConfig(w))`; `path, owner := m.cfg.VsockSocket(jail, jc.UID)`; `guest.Dial(ctx, path, owner, wire.Port)`, `guest.Hello(ctx, conn)`, `wire.NewEncoder(conn).WriteJSON(wire.TypeExec, req)`; each failure closes the conn and returns `fmt.Errorf("%w: %w", ErrGuest, err)`. Return the conn.

- [ ] **Step 1: Write the failing tests**

```go
// manager/exec_test.go
func TestExecOnStoppedIsErrState(t *testing.T) {
    f := newFixture(t)
    f.create(t, 1000, "demo")
    _, err := f.m.Exec(ctx, 1000, "demo", wire.ExecRequest{Argv: []string{"id"}})
    assert.ErrorIs(t, err, ErrState)
    assert.ErrorContains(t, err, "workspace is stopped")
    assert.Equal(t, 0, f.agent.Connections(), "not dialed")
}

func TestExecUnknownWorkspace(t *testing.T) {
    // -> store.ErrNotFound
}

func TestExecRejectsEmptyArgv(t *testing.T) {
    // running workspace; Argv nil -> ErrInvalid, no connection made
}

func TestExecReturnsGuestStream(t *testing.T) {
    f := newFixture(t)
    got := make(chan wire.ExecRequest, 1)
    f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: 1}, func(c net.Conn) {
        dec, enc := wire.NewDecoder(c), wire.NewEncoder(c)
        fr, _ := dec.Read()
        var req wire.ExecRequest
        _ = fr.Unmarshal(&req)
        got <- req
        in, _ := dec.Read() // Stdin "ping"
        _ = enc.Write(wire.Frame{Type: wire.TypeStdout, Payload: append([]byte("pong:"), in.Payload...)})
        _ = enc.WriteJSON(wire.TypeExit, wire.Exit{Code: 4})
    })))
    f.running(t, 1000, "demo")
    stream, err := f.m.Exec(ctx, 1000, "demo", wire.ExecRequest{Argv: []string{"cat"}, User: "nobody", Dir: "/tmp"})
    require.NoError(t, err)
    defer stream.Close()
    assert.Equal(t, wire.ExecRequest{Argv: []string{"cat"}, User: "nobody", Dir: "/tmp"}, <-got)
    enc, dec := wire.NewEncoder(stream), wire.NewDecoder(stream)
    require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeStdin, Payload: []byte("ping")}))
    fr, err := dec.Read()
    require.NoError(t, err)
    assert.Equal(t, wire.TypeStdout, fr.Type)
    assert.Equal(t, "pong:ping", string(fr.Payload))
    fr, err = dec.Read()
    require.NoError(t, err)
    var exit wire.Exit
    require.NoError(t, fr.Unmarshal(&exit))
    assert.Equal(t, 4, exit.Code)
}

func TestExecDialFailureIsErrGuest(t *testing.T) {
    f := newFixture(t)
    f.running(t, 1000, "demo")
    f.withAgent(t, guesttest.Refusing(t)) // swap after start, so start succeeded
    _, err := f.m.Exec(ctx, 1000, "demo", wire.ExecRequest{Argv: []string{"id"}})
    assert.ErrorIs(t, err, ErrGuest)
    assert.ErrorIs(t, err, guest.ErrRefused)
}

func TestExecProtocolMismatchIsErrGuest(t *testing.T) {
    // agent swapped to Protocol 2 after start -> ErrGuest and guest.ErrProtocol; message contains "protocol 2 not supported"
}

func TestStopProceedsDuringExec(t *testing.T) {
    f := newFixture(t)
    ShortenStopTimings(t, 50*time.Millisecond)
    f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: 1}, func(c net.Conn) { io.Copy(io.Discard, c) }))) // a session that never ends
    f.running(t, 1000, "demo")
    stream, err := f.m.Exec(ctx, 1000, "demo", wire.ExecRequest{Argv: []string{"sleep", "300"}})
    require.NoError(t, err)
    defer stream.Close()
    f.r.show = []string{showExited0}
    w, err := f.m.Stop(ctx, 1000, "demo", 0)
    require.NoError(t, err)
    assert.Equal(t, "stopped", w.State)
}
```

`withAgent` after `running` works because the fixture's `VsockSocket` reads `f.agent` at call time (Task 7).

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./manager/ -run 'TestExec|TestStopProceedsDuringExec'`
Expected: FAIL to compile, `f.m.Exec undefined`

- [ ] **Step 3: Implement `manager/exec.go`**

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./manager/ && go test -count=1 -race ./manager/`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add manager
git commit -m "feat(manager): Exec opens an agent session in a running workspace"
```

---

### Task 9: The exec route (`daemon`, `api`)

**Files:**
- Create: `daemon/exec.go`
- Modify: `api/api.go` (constant and path comment), `daemon/server.go` (Manager interface, route, statusOf)
- Test: `daemon/exec_test.go`, `daemon/server_test.go` (fakeManager gains `exec`)

**Interfaces:**
- Consumes: `manager.Exec` signature and `manager.ErrGuest` (Task 8); `wire` (Task 1).
- Produces:
  ```go
  // api
  const ExecUpgrade = "hvm-exec/1" // the Upgrade token of POST /v1/workspaces/{name}/exec; the body is a wire.ExecRequest

  // daemon.Manager gains
  Exec(ctx context.Context, ownerUID int, name string, req wire.ExecRequest) (io.ReadWriteCloser, error)
  ```
  `daemon/exec.go`: `func (s *Server) exec(w http.ResponseWriter, r *http.Request, uid int)`, registered as `"POST "+ws+"/{name}/exec"`:
  1. `resolveOwner`; `r.Header.Get("Upgrade") != api.ExecUpgrade` → `fmt.Errorf("%w: want Upgrade: %s", errBadRequest, api.ExecUpgrade)` (400); body read with `io.LimitReader(r.Body, maxExecRequest+1)` where `maxExecRequest = 1 << 20`, over the limit or not JSON → 400 `exec request: ...`.
  2. `guest, err := s.m.Exec(r.Context(), owner, name, req)`; error → `writeError` (`statusOf` maps `manager.ErrGuest` to `http.StatusBadGateway`).
  3. `http.NewResponseController(w).Hijack()`; failure → close guest, `writeError` 500. Write `HTTP/1.1 101 Switching Protocols\r\nUpgrade: hvm-exec/1\r\nConnection: Upgrade\r\n\r\n` through the hijacked `bufio.ReadWriter` and flush.
  4. Two goroutines: client → guest reads frames from the hijacked `rw.Reader` (NOT the raw conn: bytes the client sent right after its request are buffered there) and writes them to guest; guest → client reads from guest and writes to the client conn. Each is `copyFrames(dst io.Writer, src io.Reader) error`: decode with `wire.NewDecoder`, encode with `wire.NewEncoder`, until an error. When either returns, close both conns and wait for the other. A guest-side decode error other than `io.EOF` is logged: `slog.Warn("exec: guest stream ended", "workspace", name, "owner", owner, "err", err)`; a client-side one is debug level.
  Hijacked connections are outside `ReadHeaderTimeout`/`IdleTimeout`, and `Serve`'s `Shutdown` does not wait for them (they end when hvmd exits).

- [ ] **Step 1: Write the failing tests**

`fakeManager` gains `exec func(owner int, name string, req wire.ExecRequest) (io.ReadWriteCloser, error)`. Helper in `exec_test.go`:

```go
// upgradeExec sends the exec request for name through c with the upgrade headers and returns the response; on 101 its Body is the raw stream.
func upgradeExec(t *testing.T, c *http.Client, name string, req wire.ExecRequest, headers map[string]string) *http.Response

// pipeExec returns a fakeManager whose Exec records its arguments and hands the daemon one end of a net.Pipe, returning the other to the test.
func pipeExec(t *testing.T) (*fakeManager, <-chan net.Conn, *struct{ owner int; name string; req wire.ExecRequest })

func TestExecRoundTrip(t *testing.T) {
    fm, guestCh, rec := pipeExec(t)
    resp := upgradeExec(t, serve(t, fm), "demo", wire.ExecRequest{Argv: []string{"cat"}, User: "nobody"}, nil)
    require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
    assert.Equal(t, "hvm-exec/1", resp.Header.Get("Upgrade"))
    stream, ok := resp.Body.(io.ReadWriteCloser)
    require.True(t, ok)
    guest := <-guestCh
    assert.Equal(t, "demo", rec.name); assert.Equal(t, []string{"cat"}, rec.req.Argv)
    cenc, cdec := wire.NewEncoder(stream), wire.NewDecoder(stream)
    genc, gdec := wire.NewEncoder(guest), wire.NewDecoder(guest)
    require.NoError(t, cenc.Write(wire.Frame{Type: wire.TypeStdin, Payload: []byte("abc")}))
    require.NoError(t, cenc.Write(wire.Frame{Type: wire.TypeStdinEOF}))
    f, _ := gdec.Read(); assert.Equal(t, "abc", string(f.Payload))
    f, _ = gdec.Read(); assert.Equal(t, wire.TypeStdinEOF, f.Type)
    require.NoError(t, genc.Write(wire.Frame{Type: wire.TypeStdout, Payload: []byte("out")}))
    require.NoError(t, genc.Write(wire.Frame{Type: wire.TypeStderr, Payload: []byte("err")}))
    require.NoError(t, genc.WriteJSON(wire.TypeExit, wire.Exit{Code: 3}))
    guest.Close()
    for _, want := range []wire.Type{wire.TypeStdout, wire.TypeStderr, wire.TypeExit} {
        f, err := cdec.Read(); require.NoError(t, err); assert.Equal(t, want, f.Type)
    }
    _, err := cdec.Read()
    assert.ErrorIs(t, err, io.EOF, "the client stream ends when the guest side does")
}

func TestExecClientDisconnectClosesGuest(t *testing.T) {
    // after the 101, stream.Close(); the guest end's Read returns an error within 2 s
}

func TestExecOversizedGuestFrameEndsStream(t *testing.T) {
    // guest writes the 5-byte header {5, 0, 1, 0, 1} (65537) and nothing else; the client's Read returns io.EOF (not a frame) within 2 s; the guest end is closed
}

func TestExecOversizedClientFrameEndsStream(t *testing.T) {
    // the client writes header {3, 0, 1, 0, 1}; the guest end's Read returns an error within 2 s
}

func TestExecErrorsBeforeUpgrade(t *testing.T) {
    // table: missing Upgrade header -> 400 containing "want Upgrade: hvm-exec/1"; body "{" -> 400; manager returns
    // fmt.Errorf("%w: workspace is stopped", manager.ErrState) -> 409 "wrong workspace state: workspace is stopped";
    // fmt.Errorf("%w: dial: refused", manager.ErrGuest) -> 502; store.ErrNotFound -> 404; manager.ErrInvalid -> 400.
    // Each response is JSON with Content-Type application/json (decodeError).
}

func TestExecOwnerQuery(t *testing.T) {
    // as root (skip unless os.Getuid()==0): ?owner=1000 reaches Exec with owner 1000; as non-root the request without owner reaches it with the caller's uid
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./daemon/`
Expected: FAIL to compile (`*fakeManager does not implement Manager` once the interface has Exec; `undefined: api.ExecUpgrade`)

- [ ] **Step 3: Implement**

Add the route in `New`, `ErrGuest` to `statusOf`, the fake's `Exec`, and `daemon/exec.go`. Package doc of `daemon` gains one sentence on the upgraded exec route.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./daemon/ ./api/ && go test -count=1 -race ./daemon/`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add api daemon
git commit -m "feat(daemon): exec route upgrading to the frame stream"
```

---

### Task 10: `client.Exec`

**Files:**
- Create: `client/exec.go`
- Test: `client/exec_test.go`

**Interfaces:**
- Consumes: `api.ExecUpgrade` (Task 9); `wire` (Task 1).
- Produces:
  ```go
  // ExecError is the agent's refusal to run the command (an Error frame): unknown user, missing directory, command not found.
  type ExecError struct { Message string }
  func (e *ExecError) Error() string // Message
  // ErrConnectionLost reports a stream that ended with neither Exit nor Error: "connection to guest lost".
  var ErrConnectionLost = errors.New("connection to guest lost")

  // Exec runs req in the workspace name, feeding stdin (nil: none) to the command and its output to stdout and stderr,
  // and returns the exit code. A non-101 answer is an *Error as for every other call.
  func (c *Client) Exec(ctx context.Context, name string, req wire.ExecRequest, stdin io.Reader, stdout, stderr io.Writer) (int, error)
  ```
  Implementation: build the request like `do` (query with `owner`, JSON body, `Content-Type: application/json`) plus headers `Connection: Upgrade` and `Upgrade: hvm-exec/1`; `resp.StatusCode != 101` → `readError(resp)` for non-2xx, else `fmt.Errorf("exec: unexpected status %d", …)`; `resp.Header.Get("Upgrade") != api.ExecUpgrade` → error. `stream := resp.Body.(io.ReadWriteCloser)` (Go's transport hands the connection over on 101); not one → error. `context.AfterFunc(ctx, func() { stream.Close() })` (stop it on return). A goroutine copies `stdin` into `TypeStdin` frames with a `wire.MaxPayload` buffer and then writes `TypeStdinEOF` (at once when stdin is nil); its write errors end it silently. The main loop decodes: `TypeStdout`/`TypeStderr` → write to the writer (a write error is returned as `exec: write stdout: …`); `TypeExit` → return the code (bad JSON → `exec: malformed exit frame: <err>`); `TypeError` → `&ExecError{Message}` (bad JSON → `exec: malformed error frame: <err>`); any other type → `exec: unexpected frame <type>`; `io.EOF`, `io.ErrUnexpectedEOF` or any read error → `ErrConnectionLost` (wrapped with the cause when it is not a plain EOF: `fmt.Errorf("%w: %v", ErrConnectionLost, err)`). Close the stream on return; a `ctx` that is done when the stream fails returns `ctx.Err()` instead of `ErrConnectionLost`.

- [ ] **Step 1: Write the failing tests**

```go
// execStub returns a stub whose exec handler hijacks, writes the 101, and runs h on the raw connection with the decoded request.
func execStub(t *testing.T, h func(req wire.ExecRequest, conn net.Conn)) *Client

func TestExecRoundTrip(t *testing.T) {
    c := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
        assert.Equal(t, []string{"cat"}, req.Argv); assert.Equal(t, "bob", req.User); assert.Equal(t, "/tmp", req.Dir)
        dec, enc := wire.NewDecoder(conn), wire.NewEncoder(conn)
        f, _ := dec.Read(); assert.Equal(t, "abc", string(f.Payload))
        f, _ = dec.Read(); assert.Equal(t, wire.TypeStdinEOF, f.Type)
        enc.Write(wire.Frame{Type: wire.TypeStdout, Payload: []byte("out")})
        enc.Write(wire.Frame{Type: wire.TypeStderr, Payload: []byte("err")})
        enc.WriteJSON(wire.TypeExit, wire.Exit{Code: 3})
    })
    var out, errb bytes.Buffer
    code, err := c.Exec(ctx, "demo", wire.ExecRequest{Argv: []string{"cat"}, User: "bob", Dir: "/tmp"}, strings.NewReader("abc"), &out, &errb)
    require.NoError(t, err)
    assert.Equal(t, 3, code)
    assert.Equal(t, "out", out.String()); assert.Equal(t, "err", errb.String())
}

func TestExecNilStdinSendsEOFAtOnce(t *testing.T) {
    // handler: first frame is StdinEOF; then Exit 0 -> code 0
}

func TestExecChunksLargeStdin(t *testing.T) {
    // stdin of 3*MaxPayload+1 bytes; every Stdin frame <= MaxPayload; concatenation equals the input; then StdinEOF
}

func TestExecErrorFrame(t *testing.T) {
    // handler writes Error{"unknown user \"bob\""}: err is *ExecError with that message; code 0 ignored
}

func TestExecConnectionLost(t *testing.T) {
    // handler writes Stdout "partial" then returns (conn closed): out == "partial", err ErrConnectionLost
}

func TestExecMalformedExitIsError(t *testing.T) {
    // handler writes Frame{TypeExit, []byte("{")}: err contains "malformed exit frame"; not ErrConnectionLost
}

func TestExecNonUpgradeStatus(t *testing.T) {
    // handler answers 409 {"error":"wrong workspace state: workspace is stopped"} without hijacking: *Error{Status: 409}
}

func TestExecSendsUpgradeHeadersAndOwner(t *testing.T) {
    // handler asserts r.Header.Get("Upgrade") == "hvm-exec/1", Connection contains "Upgrade", r.URL.Query().Get("owner") == "1000" with c.Owner = "1000", path "/v1/workspaces/de%20mo/exec" for name "de mo"
}

func TestExecCancelledContext(t *testing.T) {
    // handler never writes after the 101; cancel ctx after 100 ms; Exec returns within 1 s with context.Canceled
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./client/`
Expected: FAIL to compile, `c.Exec undefined`

- [ ] **Step 3: Implement `client/exec.go`**

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./client/ && go test -count=1 -race ./client/`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add client
git commit -m "feat(client): Exec over the upgraded stream"
```

---

### Task 11: `hvm exec`

**Files:**
- Modify: `cmd/hvm/main.go` (usage, commands map, exit mapping), `cmd/hvm/commands.go`
- Test: `cmd/hvm/main_test.go`

**Interfaces:**
- Consumes: `client.Exec`, `*client.ExecError`, `client.ErrConnectionLost` (Task 10).
- Produces (package `main`):
  ```go
  // exitError carries an exit status for run: Code is returned, and Err, when set, is printed first as "hvm: <err>".
  type exitError struct { Code int; Err error }
  func (e *exitError) Error() string
  // stdinSource returns hvm's stdin and whether it is a terminal; tests replace it. Production: os.Stdin and Stat().Mode()&os.ModeCharDevice != 0.
  var stdinSource = func() (io.Reader, bool)
  func exec(ctx context.Context, c *client.Client, args []string, stdout, stderr io.Writer) error // the "exec" command
  ```
  Usage line added under `commands:`: `  exec [--user NAME] [--workdir DIR] [--stdin] NAME -- CMD [ARGS]  run a command in a workspace`.
  `exec` parsing: `i := slices.Index(args, "--")`; `i < 0` → usage; `parseArgs(fs, args[:i], 1, stderr)` with flags `user`, `workdir`, `stdin`; `argv := args[i+1:]` empty → usage. `stdin, isTerminal := stdinSource()`; reader passed to `Exec` is nil when `isTerminal && !*stdinFlag`. Result mapping: `code != 0` → `&exitError{Code: code}`; `*client.ExecError` or `client.ErrConnectionLost` → `&exitError{Code: 125, Err: err}`; `ctx.Err() != nil` after a failure → `&exitError{Code: 130}` (interrupted, silent); any other error falls through to `run`'s usual `hvm: <err>` and 1.
  `run`: before the existing switch, `var ee *exitError; if errors.As(err, &ee) { if ee.Err != nil { fmt.Fprintf(stderr, "hvm: %v\n", ee.Err) }; return ee.Code }`.

- [ ] **Step 1: Write the failing tests**

```go
// execStub (local to cmd/hvm tests, like stubServer): a mux whose POST /v1/workspaces/{name}/exec hijacks, writes the 101 and runs h.
func execStub(t *testing.T, h func(req wire.ExecRequest, conn net.Conn)) string
// fakeStdin sets stdinSource to return r and isTerminal until t ends.
func fakeStdin(t *testing.T, r io.Reader, isTerminal bool)

func TestExecUsage(t *testing.T) {
    for _, args := range [][]string{
        {"exec", "demo", "id"},            // no --
        {"exec", "demo", "--"},            // nothing after --
        {"exec", "--", "id"},              // no NAME
        {"exec", "a", "b", "--", "id"},    // two names
        {"exec", "--bogus", "demo", "--", "id"},
    } {
        var out, errb bytes.Buffer
        assert.Equal(t, 2, run(ctx, args, &out, &errb, noEnv), "%q", args)
        assert.Contains(t, errb.String(), usage, "%q", args)
    }
}

func TestExecFlagsAndExitCode(t *testing.T) {
    fakeStdin(t, strings.NewReader("ignored"), true)
    sock := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
        assert.Equal(t, wire.ExecRequest{Argv: []string{"ls", "-l", "--all"}, User: "bob", Dir: "/srv"}, req)
        dec, enc := wire.NewDecoder(conn), wire.NewEncoder(conn)
        f, _ := dec.Read(); assert.Equal(t, wire.TypeStdinEOF, f.Type, "terminal stdin is not read")
        enc.Write(wire.Frame{Type: wire.TypeStdout, Payload: []byte("listing\n")})
        enc.Write(wire.Frame{Type: wire.TypeStderr, Payload: []byte("warn\n")})
        enc.WriteJSON(wire.TypeExit, wire.Exit{Code: 3})
    })
    var out, errb bytes.Buffer
    code := run(ctx, []string{"--socket", sock, "exec", "--user", "bob", "demo", "--workdir", "/srv", "--", "ls", "-l", "--all"}, &out, &errb, noEnv)
    assert.Equal(t, 3, code)
    assert.Equal(t, "listing\n", out.String())
    assert.Equal(t, "warn\n", errb.String())
}

func TestExecStdinFlagReadsTerminal(t *testing.T) {
    fakeStdin(t, strings.NewReader("typed"), true)
    // with --stdin the first frame is Stdin "typed", then StdinEOF; Exit 0 -> code 0
}

func TestExecPipedStdinIsForwarded(t *testing.T) {
    fakeStdin(t, strings.NewReader("piped"), false)
    // without --stdin a non-terminal stdin is forwarded: Stdin "piped", StdinEOF
}

func TestExecErrorFrameExits125(t *testing.T) {
    // handler writes Error{`unknown user "bob"`}: code 125, stderr "hvm: unknown user \"bob\"\n"
}

func TestExecLostConnectionExits125(t *testing.T) {
    // handler returns right after the 101: code 125, stderr "hvm: connection to guest lost\n"
}

func TestExecServerErrorExitsOne(t *testing.T) {
    // mux answers 409 {"error":"wrong workspace state: workspace is stopped"}: code 1, stderr "hvm: wrong workspace state: workspace is stopped\n"
}

func TestExecInterruptedExits130(t *testing.T) {
    // handler blocks until the connection closes; a ctx cancelled after 100 ms; code 130, stderr empty
}
```

`TestUsage`'s existing table is left alone; `exec` cases live in `TestExecUsage`.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./cmd/hvm/`
Expected: FAIL (`undefined: stdinSource`, usage mismatch)

- [ ] **Step 3: Implement**

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./cmd/hvm/ && go test -count=1 -race ./cmd/hvm/`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add cmd/hvm
git commit -m "feat(hvm): exec runs a command in a workspace"
```

---

### Task 12: Install, docs and end-to-end

**Files:**
- Modify: `scripts/install.sh`, `README.md`

**Interfaces:**
- Consumes: everything above.

- [ ] **Step 1: `scripts/install.sh`**

Add a third build between the two existing ones and its install:
```sh
CGO_ENABLED=0 go build -ldflags "-X main.version=$version" -o "$tmp/hvm-agent" ./cmd/hvm-agent
install -m 0755 "$tmp/hvm-agent" /opt/hvm/bin/hvm-agent
```
Update the header comment (three binaries). Check: `sh -n scripts/install.sh`.

- [ ] **Step 2: README**

- "Install hvmd": the script builds `hvmd`, `hvm` and `hvm-agent`; flags list gains `--agent` (`/opt/hvm/bin/hvm-agent`, the guest agent baked into every image at create; hvmd refuses to start without it).
- "Use the CLI": add after `hvm logs -f demo`:
  ```sh
  hvm exec demo -- id                      # run a command in the guest; exit code is the command's
  hvm exec --user nobody demo -- id        # as another guest user
  hvm exec demo -- cat < file              # stdin is forwarded when it is not a terminal (--stdin forces it)
  ```
  and a paragraph: `hvm start` returns once the guest agent has answered, which is as soon as systemd has mounted the root disk; a command run right after it may find the network still coming up. `exec` has no PTY: the command's flags are never parsed by `hvm` because `--` is required; `hvm` exits with the command's code, 125 when the agent refuses the command or the connection to the guest is lost, 1 for any error before the stream starts.
- "What lives on the host": the jail line gains `and its vsock socket root/run/vsock.socket`; the images line gains `each with /usr/local/sbin/hvm-agent and hvm-agent.service enabled`.
- "Restarts and reboots": one sentence: an `hvm exec` in flight when hvmd restarts ends with `connection to guest lost`; the VM and the command's guest keep running until the agent sees the dropped connection and terminates the command.
- "Known limitations": replace the first bullet with `No interactive shell until phase 4; hvm exec runs one command without a PTY.`; add `A workspace keeps the agent it was built with; rebuilding (phase 4) is how an agent upgrade reaches it.`
- New section "Smoke checks" before "Measured boot time", a numbered list taken from the spec's "Goal" paragraph (create bakes the agent, start waits and fails with the reason in `last_error`, `id` as root, `exit 3`, `cat < file | cmp - file`, `--user nobody`, killing the CLI during `sleep 300` leaves no `sleep` in the guest, exec after `systemctl restart hvmd`, `hvm stop` during an exec ends it with `connection to guest lost`).

- [ ] **Step 3: Full suite**

Run: `go vet ./... && go test -count=1 -race ./...`
Expected: PASS

- [ ] **Step 4: End-to-end on the root+KVM host**

Only when `os.Geteuid() == 0` and `/dev/kvm` exists on the machine running this plan; otherwise record "not run" in the report and skip to Step 5. From the repository root:

1. `sudo scripts/install.sh` → `hvmd <version> installed`; `systemctl is-active hvmd` → `active`; `ls -l /opt/hvm/bin/hvm-agent`.
2. `hvm rm --force demo` (ignore a not-found), then `hvm create -f examples/ubuntu/hvm.yaml` → the build log shows the `COPY hvm-agent` and `RUN systemctl enable hvm-agent` steps; `created demo (...)`.
3. `time hvm start demo` → returns in well under 30 s; `hvm ls` shows `running`; `ls -l /srv/jailer/firecracker/<id>/root/run/vsock.socket` is a socket owned by uid `10000+index`.
4. `hvm exec demo -- id` → `uid=0(root) gid=0(root) groups=0(root)`; `hvm exec demo -- sh -c 'exit 3'; echo $?` → `3`; `hvm exec demo -- cat < README.md | cmp - README.md` → silent, `echo $?` → `0`; `hvm exec --user nobody demo -- id` → `uid=65534(nobody)`; `hvm exec demo -- env` shows exactly the five variables; `hvm exec --workdir /nope demo -- pwd; echo $?` → `hvm: dir /nope: ...` and `125`; `hvm exec demo -- no-such-cmd; echo $?` → `125`.
5. `hvm exec demo -- sleep 300 &` then `kill -INT %1`; within 6 s `hvm exec demo -- pgrep sleep; echo $?` → `1` (no sleep left).
6. `sudo systemctl restart hvmd`; `hvm exec demo -- id` works again; `hvm ls` still `running`.
7. `hvm exec demo -- sleep 300 &` then `hvm stop demo` → the background job prints `hvm: connection to guest lost` and exits 125; `hvm ls` shows `stopped`.
8. Failure path: `hvm exec demo -- id; echo $?` on the stopped workspace → `hvm: wrong workspace state: workspace is stopped`, `1`.
9. `hvm start demo` again, then `hvm stop demo`, `hvm rm demo`.

Record the outputs (or "not run" with the reason) in the task report; fix what fails as its own commit (`fix(pkg): ...`).

- [ ] **Step 5: Commit**

```bash
git add scripts/install.sh README.md
git commit -m "docs: install hvm-agent, document hvm exec and the phase 2b smoke checks"
```
