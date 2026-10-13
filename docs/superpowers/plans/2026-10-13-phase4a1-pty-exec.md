# Phase 4a-1: PTY exec Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Protocol 2 of the agent wire: pty exec sessions with resize, connect sessions that relay a guest TCP port, stdin credits, a deterministic shutdown, and `hvm exec -t` on top.

**Architecture:** The frame codec gains four frame types and `Protocol = 2`. The agent dispatches on the first frame after `Hello`: `Exec` runs a command through the `Runner` (now with a pty variant), `Connect` dials loopback and relays bytes. The stdin queue becomes a credit window on both ends. The client grows `ExecTTY`; the CLI's `exec` gains `-t`. hvmd changes only its quota name.

**Tech Stack:** Go 1.24, `golang.org/x/sys/unix` (pty ioctls), `golang.org/x/term` (raw mode, new direct dependency), testify.

**Spec:** `docs/superpowers/specs/2026-10-13-phase4a-interactive-shell-design.md`, the 4a-1 half named in its "Execution" section. 4a-2 (`hvm ssh`, keys, provisioning sshd, the hvmd connect endpoint) is a separate plan and must not leak in here.

## Global Constraints

- `wire.Protocol = 2`; `MaxPayload` stays `64 << 10`; frame numbers: `Connect` 9, `Connected` 10, `Resize` 11, `Credit` 12.
- Stdin window: `262144` bytes granted after an `Exec` is accepted, `65536` more each time 64 KiB were written into the command; over-send is `Error` `stdin window exceeded`.
- A pty session sends `Stdout` frames only, never `Stderr`.
- Connect dials `127.0.0.1:<port>` with a 5 s timeout; the `Error` message is `connect 127.0.0.1:<port>: <reason>` (`connection refused`, `i/o timeout`).
- `hvm-agent.service` gains `KillMode=mixed` and `TimeoutStopSec=10`; the 2b spec's unit text and `image/builder_test.go` change with it.
- `--max-execs` becomes `--max-sessions` (default 32, 0 unlimited), `manager.Quota.Sessions`, message `quota exceeded: sessions: <n> open`.
- `hvm exec -t` / `--tty` needs a terminal on stdin and stdout: `hvm: --tty needs a terminal`, exit 2. It implies `--stdin`. Exit codes otherwise as `exec` today (command's, 125, 130).
- No `Signal` frame. No change to hvmd's relay, `guest`, `daemon` or `api` beyond the quota rename.
- All tests run without root, KVM or vsock and pass with `-race`. Every commit carries the two trailers the session uses.
- Prose and doc comments: no em-dashes, no parentheses in error messages, messages lower-case as elsewhere in the repo.

## Review Focus

1. A pty request with `rows` or `cols` zero (a client whose size lookup failed): the pty gets 24 rows by 80 columns, not 0 by 0. Test in Task 3.
2. A `Credit` frame reaching a client whose stdin is nil, or arriving after `StdinEOF`: ignored, never a protocol error. Test in Task 7.
3. `hvm exec -t` must restore the terminal on every exit path, including an `Error` frame and a lost connection. Test in Task 8.
4. A numeric user with no passwd entry (`1001`) fails with `unknown user "1001"`, the same message shape as a name. Test in Task 3.
5. Bytes that arrive after the window was exceeded must not reach the command, and the session must end with `Error` then close, not hang. Test in Task 2.

---

### Task 1: wire protocol 2

**Files:**
- Modify: `agent/wire/wire.go`
- Test: `agent/wire/wire_test.go`

**Interfaces:**
- Produces:
  ```go
  const Protocol = 2
  const (
      StdinWindow = 256 << 10 // bytes granted when an Exec is accepted
      CreditStep  = 64 << 10  // bytes per further Credit
  )
  const (
      TypeConnect   Type = 9  // host -> agent, JSON Connect
      TypeConnected Type = 10 // agent -> host, no payload; raw bytes follow
      TypeResize    Type = 11 // host -> agent, JSON Size
      TypeCredit    Type = 12 // agent -> host, JSON Credit
  )
  type ExecRequest struct {
      Argv []string `json:"argv"`
      User string   `json:"user"`
      Dir  string   `json:"dir"`
      Pty  bool     `json:"pty,omitempty"`
      Term string   `json:"term,omitempty"`
      Rows uint16   `json:"rows,omitempty"`
      Cols uint16   `json:"cols,omitempty"`
  }
  type Connect struct { Port int `json:"port"` }
  type Size struct { Rows uint16 `json:"rows"`; Cols uint16 `json:"cols"` }
  type Credit struct { Bytes int `json:"bytes"` }
  ```
  `Type.String` returns `connect`, `connected`, `resize`, `credit`.

- [ ] **Step 1: Write the failing tests** in `agent/wire/wire_test.go`

```go
func TestProtocolIsTwo(t *testing.T) { assert.Equal(t, 2, wire.Protocol) }

func TestNewTypeNames(t *testing.T) {
    assert.Equal(t, "connect", wire.TypeConnect.String())
    assert.Equal(t, "connected", wire.TypeConnected.String())
    assert.Equal(t, "resize", wire.TypeResize.String())
    assert.Equal(t, "credit", wire.TypeCredit.String())
    assert.Equal(t, "type 13", wire.Type(13).String())
}

func TestExecRequestPtyFieldsOmittedWhenZero(t *testing.T) {
    b, err := json.Marshal(wire.ExecRequest{Argv: []string{"id"}})
    require.NoError(t, err)
    assert.Equal(t, `{"argv":["id"],"user":"","dir":""}`, string(b))
    b, err = json.Marshal(wire.ExecRequest{Argv: []string{"sh"}, Pty: true, Term: "xterm", Rows: 24, Cols: 80})
    require.NoError(t, err)
    assert.Equal(t, `{"argv":["sh"],"user":"","dir":"","pty":true,"term":"xterm","rows":24,"cols":80}`, string(b))
}

func TestControlPayloadsRoundTrip(t *testing.T) {
    var buf bytes.Buffer
    enc, dec := wire.NewEncoder(&buf), wire.NewDecoder(&buf)
    require.NoError(t, enc.WriteJSON(wire.TypeConnect, wire.Connect{Port: 22}))
    require.NoError(t, enc.WriteJSON(wire.TypeResize, wire.Size{Rows: 50, Cols: 132}))
    require.NoError(t, enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: wire.StdinWindow}))
    require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeConnected}))
    var c wire.Connect
    f, err := dec.Read(); require.NoError(t, err); require.NoError(t, f.Unmarshal(&c)); assert.Equal(t, 22, c.Port)
    var s wire.Size
    f, err = dec.Read(); require.NoError(t, err); require.NoError(t, f.Unmarshal(&s)); assert.Equal(t, wire.Size{Rows: 50, Cols: 132}, s)
    var cr wire.Credit
    f, err = dec.Read(); require.NoError(t, err); require.NoError(t, f.Unmarshal(&cr)); assert.Equal(t, 262144, cr.Bytes)
    f, err = dec.Read(); require.NoError(t, err); assert.Equal(t, wire.TypeConnected, f.Type); assert.Nil(t, f.Payload)
    assert.Equal(t, 65536, wire.CreditStep)
}
```

- [ ] **Step 2: Run to verify they fail**

Run: `go test ./agent/wire/ -run 'TestProtocolIsTwo|TestNewTypeNames|TestExecRequestPty|TestControlPayloads' -v`
Expected: compile failure on the undefined names.

- [ ] **Step 3: Implement** the constants, types and `String` cases in `agent/wire/wire.go`. Update the package doc's frame list and the `ExecRequest` doc (`Term`, `Rows`, `Cols` only matter with `Pty`; a zero size means 24 by 80). Any test in the repo asserting `hello.Protocol == 1` (`agent/agent_test.go` line near `assert.Equal(t, 1, hello.Protocol)`, `guest`, `manager` fixtures) changes to 2 or to `wire.Protocol`.

- [ ] **Step 4: Run the suite**

Run: `go test -race ./...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add agent/wire agent guest manager
git commit -m "feat(wire): protocol 2 with connect, resize and credit frames"
```

---

### Task 2: stdin credits in the agent

**Files:**
- Modify: `agent/agent.go` (`pump`, `readInput`, `stdinQueue`)
- Test: `agent/agent_test.go`

**Interfaces:**
- Consumes: `wire.StdinWindow`, `wire.CreditStep`, `wire.TypeCredit`, `wire.Credit`.
- Produces: `newStdinQueue(stdin io.WriteCloser, enc *wire.Encoder) *stdinQueue`; `(*stdinQueue).push(b []byte) error` returning `errWindowExceeded` (`errors.New("stdin window exceeded")`) when the bytes received since the session began exceed what was granted. `readInput(dec, in, p)` gains the process (Task 3 uses it for `Resize`); on `errWindowExceeded` it sends `Error` with the message and returns, which takes the existing disconnect path.
- Behaviour: right after `r.Start` succeeds and before any output, `pump` sends `Credit{StdinWindow}`. Each time the queue's `write` has pushed `CreditStep` more bytes into the command since the last grant, it sends `Credit{CreditStep}` and raises the grant.

- [ ] **Step 1: Add a test helper** in `agent/agent_test.go`: `readFrameSkippingCredit(t, dec) wire.Frame` returns the next frame that is not `Credit`, and `readCredit(t, dec) int` requires the next frame to be `Credit` and returns its bytes. Existing tests that read the first frame after `sendExec` switch to `readFrameSkippingCredit` where they expect `Stdout`, `Stderr`, `Exit` or `Error` (not `expectError` for a refused start: no `Credit` precedes an `Error` from `Start`).

- [ ] **Step 2: Write the failing tests**

```go
func TestServeGrantsInitialWindow(t *testing.T) {
    r := newFakeRunner()
    _, enc, dec, _ := session(t, r)
    sendExec(t, enc, wire.ExecRequest{Argv: []string{"cat"}})
    assert.Equal(t, wire.StdinWindow, readCredit(t, dec))
}

func TestServeGrantsMoreAfterConsumption(t *testing.T) {
    r := newFakeRunner()
    _, enc, dec, _ := session(t, r)
    sendExec(t, enc, wire.ExecRequest{Argv: []string{"cat"}})
    readCredit(t, dec)
    waitStarted(t, r)
    p := r.proc
    chunk := bytes.Repeat([]byte("x"), wire.MaxPayload)
    // 64 KiB in one frame; the fake's stdin must be drained for write to proceed.
    go func() { _, _ = io.CopyN(io.Discard, p.stdinR, int64(wire.CreditStep)) }()
    require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeStdin, Payload: chunk}))
    assert.Equal(t, wire.CreditStep, readCredit(t, dec))
}

func TestServeWindowExceededIsError(t *testing.T) {
    r := newFakeRunner()
    _, enc, dec, done := session(t, r)
    sendExec(t, enc, wire.ExecRequest{Argv: []string{"cat"}})
    readCredit(t, dec)
    waitStarted(t, r)
    p := r.proc
    chunk := bytes.Repeat([]byte("x"), wire.MaxPayload)
    for i := 0; i < wire.StdinWindow/wire.MaxPayload; i++ {
        require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeStdin, Payload: chunk}))
    }
    require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeStdin, Payload: []byte("y")})) // 256 KiB + 1
    expectError(t, dec, "stdin window exceeded")
    waitSignals(t, p, []syscall.Signal{syscall.SIGTERM})
    p.finish(143)
    assert.Contains(t, waitDone(t, done).Error(), "peer closed before the command exited")
    // The command never saw the byte beyond the window (the fake's stdin was not drained, so nothing was written at all).
}
```

- [ ] **Step 3: Run to verify they fail**

Run: `go test -race ./agent/ -run 'TestServeGrants|TestServeWindowExceeded' -v`
Expected: FAIL (no Credit frame, no Error).

- [ ] **Step 4: Implement** the window in `stdinQueue` (fields `granted`, `received`, `written`, `lastGrant int`; `push` checks `received+len(b) > granted`; `write` after each chunk adds to `written` and, while `written-lastGrant >= wire.CreditStep`, sends `Credit{CreditStep}`, `lastGrant += CreditStep`, `granted += CreditStep`). `pump` sends the initial `Credit` right after constructing the queue. `readInput` handles the `push` error by `sendError` and returning.

- [ ] **Step 5: Run the suite**

Run: `go test -race ./agent/...`
Expected: PASS, including every pre-existing session test under the helper change.

- [ ] **Step 6: Commit**

```bash
git add agent
git commit -m "feat(agent): stdin credit window"
```

---

### Task 3: pty sessions in the agent

**Files:**
- Create: `agent/pty.go` (pty open and the pty process), `agent/pty_test.go`
- Modify: `agent/agent.go` (`Process.Resize`, `readInput` handling `Resize`), `agent/exec.go` (`ExecRunner.Start` branching on `Pty`, numeric user lookup), `agent/agent_test.go` (fake gains `Resize`), `agent/exec_test.go`

**Interfaces:**
- Consumes: `wire.ExecRequest.Pty/Term/Rows/Cols`, `wire.TypeResize`, `wire.Size`.
- Produces: `Process` gains `Resize(rows, cols uint16) error` (no-op returning nil without a pty). `ExecRunner.Start` with `req.Pty` returns a `*ptyProcess`. `lookupUser` resolves an all-digit name with `user.LookupId` and reports `unknown user "1001"` on failure.
- Pty details the tests do not determine: open `/dev/ptmx` with `unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC`, unlock with `TIOCSPTLCK`, number from `TIOCGPTN`, open `/dev/pts/N` the same way; chown the slave to the user's uid and gid with mode 0620; set the size with `TIOCSWINSZ` before start, 24 by 80 when either is zero; `cmd.Stdin`, `cmd.Stdout`, `cmd.Stderr` are the slave `*os.File`; `SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}` plus the credential as today, no `Setpgid`; `TERM` added to the environment (`xterm` when `req.Term` is empty); close the slave in the parent after `Start`. `Stdin()` returns the master wrapped so `Close` is a no-op; `Stdout()` is the master; `Stderr()` is an empty reader; `Resize` is `TIOCSWINSZ` on the master; `Signal` sends to the foreground group from `TIOCGPGRP` on the master, falling back to the child's own group when that ioctl fails; `Wait` runs `cmd.Wait` then closes the master, and a read of the master that fails with `EIO` ends the output cleanly (map it to `io.EOF` in the reader).

- [ ] **Step 1: Write the failing tests** in `agent/pty_test.go` (skip when `/dev/ptmx` cannot be opened)

```go
func TestPtySizeAndResize(t *testing.T) {
    p := start(t, wire.ExecRequest{Argv: []string{"sh", "-c", "stty size; read x; stty size"}, User: self(t), Pty: true, Term: "xterm", Rows: 30, Cols: 100})
    out := bufio.NewReader(p.Stdout())
    line, _ := out.ReadString('\n')
    assert.Equal(t, "30 100\r\n", line)
    require.NoError(t, p.Resize(40, 120))
    _, err := p.Stdin().Write([]byte("\n"))
    require.NoError(t, err)
    _, _ = out.ReadString('\n') // the echoed newline
    line, _ = out.ReadString('\n')
    assert.Equal(t, "40 120\r\n", line)
    code, err := p.Wait()
    require.NoError(t, err)
    assert.Equal(t, 0, code)
}

func TestPtyZeroSizeIs24By80(t *testing.T) {
    p := start(t, wire.ExecRequest{Argv: []string{"stty", "size"}, User: self(t), Pty: true})
    out, _ := io.ReadAll(p.Stdout())
    assert.Equal(t, "24 80\r\n", string(out))
    p.Wait()
}

func TestPtyExitCodeAndEIOIsClean(t *testing.T) {
    p := start(t, wire.ExecRequest{Argv: []string{"sh", "-c", "echo hi; exit 3"}, User: self(t), Pty: true})
    out, err := io.ReadAll(p.Stdout())
    assert.NoError(t, err, "EIO after the child exited is the end of output, not an error")
    assert.Equal(t, "hi\r\n", string(out))
    code, err := p.Wait()
    require.NoError(t, err)
    assert.Equal(t, 3, code)
    _, err = p.Stderr().Read(make([]byte, 1))
    assert.ErrorIs(t, err, io.EOF)
}

func TestPtyTermAndInputEcho(t *testing.T) {
    p := start(t, wire.ExecRequest{Argv: []string{"sh", "-c", "echo $TERM; cat"}, User: self(t), Pty: true, Term: "screen"})
    out := bufio.NewReader(p.Stdout())
    line, _ := out.ReadString('\n')
    assert.Equal(t, "screen\r\n", line)
    _, err := p.Stdin().Write([]byte("abc\n"))
    require.NoError(t, err)
    line, _ = out.ReadString('\n')
    assert.Equal(t, "abc\r\n", line, "the pty echoes what was typed")
    line, _ = out.ReadString('\n')
    assert.Equal(t, "abc\r\n", line, "and cat prints it")
    require.NoError(t, p.Stdin().Close(), "Close on a pty stdin is a no-op")
    require.NoError(t, p.Signal(syscall.SIGKILL))
    code, _ := p.Wait()
    assert.Equal(t, 137, code)
}

func TestPtySignalReachesForegroundGroup(t *testing.T) {
    p := start(t, wire.ExecRequest{Argv: []string{"sh", "-c", "sleep 30; echo survived"}, User: self(t), Pty: true})
    time.Sleep(100 * time.Millisecond)
    require.NoError(t, p.Signal(syscall.SIGINT)) // sh is non-interactive: sleep is in sh's own group, which is the foreground group
    out, _ := io.ReadAll(p.Stdout())
    assert.NotContains(t, string(out), "survived")
    p.Wait()
}

func TestPtyWaitClosesMasterHeldByEscapedChild(t *testing.T) {
    // same shape as TestExecRunnerWaitClosesPipesHeldByEscapedChild in exec_test.go, with Pty: true
}
```

In `agent/exec_test.go`:

```go
func TestExecRunnerNumericUser(t *testing.T) {
    u := current(t)
    p := start(t, wire.ExecRequest{Argv: []string{"id", "-u"}, User: u.Uid})
    r := collect(t, p)
    assert.Equal(t, u.Uid+"\n", r.stdout)
    _, err := agent.ExecRunner{}.Start(context.Background(), wire.ExecRequest{Argv: []string{"id"}, User: "4000000000"})
    assert.EqualError(t, err, `unknown user "4000000000"`)
}
```

In `agent/agent_test.go`, with the fake gaining `Resize` that records the last size:

```go
func TestServeForwardsResize(t *testing.T) {
    r := newFakeRunner()
    _, enc, dec, _ := session(t, r)
    sendExec(t, enc, wire.ExecRequest{Argv: []string{"sh"}, Pty: true})
    readCredit(t, dec)
    waitStarted(t, r)
    p := r.proc
    require.NoError(t, enc.WriteJSON(wire.TypeResize, wire.Size{Rows: 50, Cols: 132}))
    assert.Eventually(t, func() bool { return p.lastResize() == wire.Size{Rows: 50, Cols: 132} }, time.Second, 10*time.Millisecond)
}
```

- [ ] **Step 2: Run to verify they fail**

Run: `go test -race ./agent/ -run 'TestPty|TestExecRunnerNumericUser|TestServeForwardsResize' -v`
Expected: compile failures (`Resize`, `Pty`) and `unknown user`.

- [ ] **Step 3: Implement** `agent/pty.go`, the `Start` branch, `Resize` on both process types, the numeric lookup and the `Resize` case in `readInput` (a `Resize` on a non-pty process calls `Resize` too, which is a no-op). Update the `Process` doc for the pty rules.

- [ ] **Step 4: Run the suite**

Run: `go test -race ./agent/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add agent
git commit -m "feat(agent): pty exec sessions with resize"
```

---

### Task 4: connect sessions in the agent

**Files:**
- Create: `agent/connect.go`
- Modify: `agent/agent.go` (`Serve` dispatching on the first frame; `readRequest` returns the frame), `cmd/hvm-agent/main.go` (package doc only)
- Test: `agent/connect_test.go`

**Interfaces:**
- Consumes: `wire.TypeConnect`, `wire.Connect`, `wire.TypeConnected`.
- Produces: `serveConnect(ctx context.Context, conn io.ReadWriteCloser, enc *wire.Encoder, dec *wire.Decoder, port int, closeConn func()) error` in `agent/connect.go`; `var connectTimeout = 5 * time.Second` (added to `SetTimings`' siblings in `export_test.go` as `SetConnectTimeout`); `connectError(addr string, err error) string` producing `connect 127.0.0.1:22: connection refused` (the `*os.SyscallError`'s inner error text when there is one, else `err.Error()`).
- `Serve`: after `Hello`, the first frame is `Exec` (today's path), `Connect` (new), or anything else (`expected exec or connect, got <type>` as the `Error` and the returned error). A `Connect` whose payload does not parse is `bad connect request: <err>`. A port outside 1 to 65535 is `Error` `port must be 1 to 65535`.
- After `Connected`: two copies, `conn → tcp` and `tcp → conn`, each closing both ends when it returns; `serveConnect` returns nil once both have ended. ctx ending closes `conn` as for exec. Nothing buffered by the decoder is lost: `Decoder` reads exactly one frame.

- [ ] **Step 1: Write the failing tests** in `agent/connect_test.go`

```go
// listen returns a loopback listener whose accepted connections echo bytes back, and its port.
func TestServeConnectRelaysBytes(t *testing.T) {
    port := echoListener(t)
    r := newFakeRunner()
    conn, enc, dec, done := session(t, r)
    require.NoError(t, enc.WriteJSON(wire.TypeConnect, wire.Connect{Port: port}))
    f := readFrame(t, dec)
    require.Equal(t, wire.TypeConnected, f.Type)
    _, err := conn.Write([]byte("ping"))
    require.NoError(t, err)
    buf := make([]byte, 4)
    _, err = io.ReadFull(conn, buf)
    require.NoError(t, err)
    assert.Equal(t, "ping", string(buf))
    require.NoError(t, conn.Close())
    assert.NoError(t, waitDone(t, done))
    assert.False(t, r.wasStarted())
}

func TestServeConnectGuestCloseEndsSession(t *testing.T) {
    // the listener closes its accepted connection after reading one byte; the host sees EOF and Serve returns nil
}

func TestServeConnectRefusedIsError(t *testing.T) {
    port := closedPort(t) // listen, note the port, close
    _, enc, dec, done := session(t, newFakeRunner())
    require.NoError(t, enc.WriteJSON(wire.TypeConnect, wire.Connect{Port: port}))
    expectError(t, dec, fmt.Sprintf("connect 127.0.0.1:%d: connection refused", port))
    assert.NoError(t, waitDone(t, done))
}

func TestServeConnectBadPort(t *testing.T) {
    _, enc, dec, _ := session(t, newFakeRunner())
    require.NoError(t, enc.WriteJSON(wire.TypeConnect, wire.Connect{Port: 70000}))
    expectError(t, dec, "port must be 1 to 65535")
}

func TestServeConnectCancelCloses(t *testing.T) {
    // ctx cancelled mid-relay: the host end reads EOF within a second; Serve returns ctx.Err()
}
```

Update `TestServeNonExecFirstFrameIsError` to expect `expected exec or connect, got stdin`.

- [ ] **Step 2: Run to verify they fail**

Run: `go test -race ./agent/ -run 'TestServeConnect|TestServeNonExecFirstFrame' -v`
Expected: FAIL with `expected exec, got connect`.

- [ ] **Step 3: Implement** `agent/connect.go` and the dispatch in `Serve`. Rewrite the package doc of `agent` and the command doc of `cmd/hvm-agent` to say "one exec or connect session per connection".

- [ ] **Step 4: Run the suite**

Run: `go test -race ./agent/... ./cmd/hvm-agent/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add agent cmd/hvm-agent
git commit -m "feat(agent): connect sessions relay a guest port"
```

---

### Task 5: shutdown ordering

**Files:**
- Modify: `image/assets/hvm-agent.service`, `image/builder_test.go` (the byte-for-byte unit string), `docs/superpowers/specs/2026-10-13-phase2b-guest-agent-exec-design.md` (the unit text block)
- Test: `agent/agent_test.go`

**Interfaces:** none new. The unit's `[Service]` becomes, in this order:

```
[Service]
ExecStart=/usr/local/sbin/hvm-agent
Restart=always
RestartSec=1
KillMode=mixed
TimeoutStopSec=10
```

- [ ] **Step 1: Write the failing tests**

In `image/builder_test.go`, change the expected unit string to the new text (the `[Unit]` and `[Install]` sections unchanged).

In `agent/agent_test.go`:

```go
func TestServeCancelClosesWithoutExit(t *testing.T) {
    agent.SetTimings(t, time.Second, 50*time.Millisecond)
    ctx, cancel := context.WithCancel(context.Background())
    r := newFakeRunner()
    conn, enc, dec, done := sessionContext(t, ctx, r)
    sendExec(t, enc, wire.ExecRequest{Argv: []string{"sleep"}})
    readCredit(t, dec)
    waitStarted(t, r)
    p := r.proc
    cancel()
    waitSignals(t, p, []syscall.Signal{syscall.SIGTERM})
    p.finish(143) // the command dies of the SIGTERM the agent sent, as sleep would
    _, err := dec.Read()
    assert.True(t, errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF), "the stream ends with no Exit frame, got %v", err)
    assert.ErrorIs(t, waitDone(t, done), context.Canceled)
    _ = conn
}
```

- [ ] **Step 2: Run to verify the unit test fails**

Run: `go test ./image/ -run TestBuild -v` (the test that reads the unit) and `go test -race ./agent/ -run TestServeCancelClosesWithoutExit -v`
Expected: the image test FAILS on the unit text; the agent test passes already if the cancel path never writes `Exit`, which it must. If the agent test fails, the cancel path writes `Exit` after the close and the ordering in `pump` must change: `closeConn` before the `Exit` write once `ctx` is done.

- [ ] **Step 3: Update** the unit asset, the 2b spec's unit block, and README smoke check 9 to drop its parenthetical caveat (the README gets its full edit in Task 9; here only check 9's text).

- [ ] **Step 4: Run the suite**

Run: `go test -race ./image/... ./agent/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add image agent docs/superpowers/specs/2026-10-13-phase2b-guest-agent-exec-design.md README.md
git commit -m "fix(agent): deterministic shutdown with KillMode=mixed"
```

---

### Task 6: the session cap rename

**Files:**
- Modify: `manager/manager.go`, `manager/exec.go`, `manager/exec_test.go`, `cmd/hvmd/main.go`, `cmd/hvmd/main_test.go`, `README.md` (hvmd flags paragraph)

**Interfaces:**
- Produces: `manager.Quota.Sessions int` replaces `Execs`; the counter map and its helpers are renamed `sessions`; the error is `fmt.Errorf("%w: sessions: %d open", ErrQuota, n)`; hvmd flag `--max-sessions`, default 32, help `exec and connect sessions one user may have open (0: unlimited)`; the non-negative validation message lists `--max-sessions`.

- [ ] **Step 1: Update the tests** in `manager/exec_test.go` (`Quota.Sessions`, the message `quota exceeded: sessions: 32 open`) and `cmd/hvmd/main_test.go` (`--max-sessions` default 32, `--max-sessions -1` rejected, `Quota{Sessions: 32}`).

- [ ] **Step 2: Run to verify they fail**

Run: `go test ./manager/ ./cmd/hvmd/`
Expected: compile failure on `Sessions`.

- [ ] **Step 3: Rename** across `manager` and `cmd/hvmd`; README's hvmd flags paragraph says `--max-sessions` (32 by default, 0 for unlimited) caps the exec and connect sessions one user may have open; `scripts/install.sh` if it mentions the flag.

- [ ] **Step 4: Run the suite**

Run: `go test -race ./...` and `grep -rn 'max-execs\|Quota.Execs\|execs:' --include='*.go' --include='*.md' --include='*.sh' . | grep -v docs/superpowers/specs/2026-10-13-phase2c`
Expected: PASS; the grep prints nothing.

- [ ] **Step 5: Commit**

```bash
git add manager cmd/hvmd README.md scripts
git commit -m "refactor(manager): the exec cap counts sessions"
```

---

### Task 7: client credits and ExecTTY

**Files:**
- Modify: `client/exec.go`
- Test: `client/exec_test.go`

**Interfaces:**
- Consumes: `wire.TypeCredit`, `wire.Credit`, `wire.TypeResize`, `wire.Size`, `wire.ExecRequest.Pty`.
- Produces:
  ```go
  func (c *Client) Exec(ctx context.Context, name string, req wire.ExecRequest, stdin io.Reader, stdout, stderr io.Writer) (int, error) // unchanged signature
  func (c *Client) ExecTTY(ctx context.Context, name string, req wire.ExecRequest, tty io.ReadWriter, resize <-chan wire.Size) (int, error)
  ```
  `ExecTTY` sets `req.Pty = true`, writes `Stdout` and `Stderr` payloads to `tty`, sends a `Resize` frame for each value from `resize` (nil allowed) until the session ends, and otherwise behaves as `Exec` (errors, `ErrConnectionLost`, `ctx`).
- Window: an unexported `window` (mutex, cond, `n int`, `closed bool`) shared by the stdin sender and the frame reader. The sender reads at most `min(wire.MaxPayload, n)` bytes per frame and waits while `n == 0`; a `Credit` adds to `n`; the session ending closes the window, which unblocks the sender. A `Credit` is never an error, whether stdin is nil or already at EOF. Both `Exec` and `ExecTTY` go through one unexported `runSession(ctx, stream io.ReadWriteCloser, stdin io.Reader, stdout, stderr io.Writer, resize <-chan wire.Size) (int, error)`; the upgrade request is factored into `upgrade(ctx, name, req) (io.ReadWriteCloser, error)`.

- [ ] **Step 1: Write the failing tests** in `client/exec_test.go`

```go
func TestExecHonoursCredits(t *testing.T) {
    // the fake agent grants 256 KiB, reads Stdin frames, then grants 64 KiB more after a pause
    got := make(chan int, 2) // bytes received before and after the second credit
    c := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
        enc, dec := wire.NewEncoder(conn), wire.NewDecoder(conn)
        require.NoError(t, enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: wire.StdinWindow}))
        n := readStdinBytesUntilQuiet(t, dec, 200*time.Millisecond) // helper: sum Stdin payloads until no frame for the quiet period
        got <- n
        require.NoError(t, enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: wire.CreditStep}))
        got <- readStdinBytesUntilQuiet(t, dec, 200*time.Millisecond)
        require.NoError(t, enc.WriteJSON(wire.TypeExit, wire.Exit{Code: 0}))
    })
    stdin := bytes.NewReader(make([]byte, wire.StdinWindow+wire.CreditStep+1))
    code, err := c.Exec(context.Background(), "ws", wire.ExecRequest{Argv: []string{"cat"}}, stdin, io.Discard, io.Discard)
    require.NoError(t, err)
    assert.Equal(t, 0, code)
    assert.Equal(t, wire.StdinWindow, <-got)
    assert.Equal(t, wire.CreditStep, <-got)
}

func TestExecCreditWithNilStdinIsIgnored(t *testing.T) {
    c := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
        enc := wire.NewEncoder(conn)
        require.NoError(t, enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: wire.StdinWindow}))
        readStdin(t, wire.NewDecoder(conn)) // StdinEOF at once
        require.NoError(t, enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: wire.CreditStep}))
        require.NoError(t, enc.WriteJSON(wire.TypeExit, wire.Exit{Code: 0}))
    })
    code, err := c.Exec(context.Background(), "ws", wire.ExecRequest{Argv: []string{"id"}}, nil, io.Discard, io.Discard)
    require.NoError(t, err)
    assert.Equal(t, 0, code)
}

func TestExecTTYSendsPtyResizeAndOutput(t *testing.T) {
    var seen wire.ExecRequest
    c := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
        seen = req
        enc, dec := wire.NewEncoder(conn), wire.NewDecoder(conn)
        require.NoError(t, enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: wire.StdinWindow}))
        f, err := dec.Read(); require.NoError(t, err)
        require.Equal(t, wire.TypeResize, f.Type)
        var s wire.Size; require.NoError(t, f.Unmarshal(&s)); assert.Equal(t, wire.Size{Rows: 50, Cols: 132}, s)
        require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeStdout, Payload: []byte("$ ")}))
        f, err = dec.Read(); require.NoError(t, err)
        assert.Equal(t, wire.TypeStdin, f.Type); assert.Equal(t, "ls\r", string(f.Payload))
        require.NoError(t, enc.WriteJSON(wire.TypeExit, wire.Exit{Code: 3}))
    })
    tty := newFakeTTY("ls\r") // Read yields the string then blocks until closed; Write collects
    resize := make(chan wire.Size, 1)
    resize <- wire.Size{Rows: 50, Cols: 132}
    code, err := c.ExecTTY(context.Background(), "ws", wire.ExecRequest{Argv: []string{"sh"}, Term: "xterm", Rows: 24, Cols: 80}, tty, resize)
    require.NoError(t, err)
    assert.Equal(t, 3, code)
    assert.True(t, seen.Pty); assert.Equal(t, "xterm", seen.Term); assert.Equal(t, uint16(24), seen.Rows)
    assert.Equal(t, "$ ", tty.written())
}
```

- [ ] **Step 2: Run to verify they fail**

Run: `go test -race ./client/ -run 'TestExecHonoursCredits|TestExecCreditWithNilStdin|TestExecTTY' -v`
Expected: compile failure on `ExecTTY`; `TestExecHonoursCredits` fails because every byte is sent at once.

- [ ] **Step 3: Implement** the window, `runSession`, `upgrade`, `ExecTTY`.

- [ ] **Step 4: Run the suite**

Run: `go test -race ./client/... ./daemon/... ./cmd/hvm/...`
Expected: PASS (the daemon relay tests send no `Credit`; they must still pass, which they do because a missing `Credit` only stalls stdin, and their stdin is small or nil; adjust any daemon test that sends more than 256 KiB of stdin to grant a `Credit` first).

- [ ] **Step 5: Commit**

```bash
git add client daemon
git commit -m "feat(client): stdin credits and ExecTTY"
```

---

### Task 8: `hvm exec -t`

**Files:**
- Modify: `cmd/hvm/commands.go` (`exec`), `cmd/hvm/main.go` (usage line), `go.mod` (`golang.org/x/term`)
- Create: `cmd/hvm/tty.go`
- Test: `cmd/hvm/main_test.go`

**Interfaces:**
- Consumes: `client.ExecTTY`, `wire.Size`.
- Produces, in `cmd/hvm/tty.go`:
  ```go
  // terminal is how exec reaches the controlling terminal; tests replace it.
  type terminal interface {
      IsTerminal(fd int) bool
      MakeRaw(fd int) (restore func(), err error)
      Size(fd int) (wire.Size, error)
      Resizes(ctx context.Context) <-chan wire.Size // SIGWINCH, each delivering the new size
  }
  var term terminal = realTerminal{} // golang.org/x/term and signal.Notify(SIGWINCH)
  ```
  `exec` gains `-t` and `--tty` (one `bool` bound twice). With it: `stdin` and `stdout` must both be terminals (`os.Stdin.Fd()`, `os.Stdout.Fd()` through `term.IsTerminal`), else `hvm: --tty needs a terminal` and `errUsage`'s exit 2; the request gets `Term: os.Getenv("TERM")`, the size of stdout (zero on error); `MakeRaw` on stdin with `restore` deferred; `client.ExecTTY(ctx, name, req, ttyReadWriter{os.Stdin, stdout}, term.Resizes(ctx))`; exit mapping as `exec`. Usage line: `exec [-t] [--user NAME] [--workdir DIR] [--stdin] NAME -- CMD [ARGS]  run a command in a workspace; -t gives it a terminal`.

- [ ] **Step 1: Write the failing tests** in `cmd/hvm/main_test.go`, with a `fakeTerminal` (isTerminal bool, size, a `restored` counter, a resize channel) installed by `fakeTerm(t, ft)`

```go
func TestExecTTYNeedsTerminal(t *testing.T) {
    fakeTerm(t, &fakeTerminal{isTerminal: false})
    fakeStdin(t, strings.NewReader(""), false)
    var stderr bytes.Buffer
    code := run([]string{"--socket", execStub(t, func(wire.ExecRequest, net.Conn) {}), "exec", "-t", "ws", "--", "sh"}, noEnv, &bytes.Buffer{}, &stderr)
    assert.Equal(t, 2, code)
    assert.Equal(t, "hvm: --tty needs a terminal\n", stderr.String())
}

func TestExecTTYSendsPtyAndRestores(t *testing.T) {
    ft := &fakeTerminal{isTerminal: true, size: wire.Size{Rows: 24, Cols: 80}, resize: make(chan wire.Size, 1)}
    fakeTerm(t, ft)
    t.Setenv("TERM", "xterm-256color")
    pr, pw := io.Pipe()
    fakeStdin(t, pr, true)
    var seen wire.ExecRequest
    sock := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
        seen = req
        enc := wire.NewEncoder(conn)
        require.NoError(t, enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: wire.StdinWindow}))
        require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeStdout, Payload: []byte("$ ")}))
        require.NoError(t, enc.WriteJSON(wire.TypeExit, wire.Exit{Code: 3}))
    })
    var stdout bytes.Buffer
    code := run([]string{"--socket", sock, "exec", "--tty", "ws", "--", "sh"}, os.Getenv, &stdout, io.Discard)
    pw.Close()
    assert.Equal(t, 3, code)
    assert.True(t, seen.Pty)
    assert.Equal(t, "xterm-256color", seen.Term)
    assert.Equal(t, wire.Size{Rows: 24, Cols: 80}, wire.Size{Rows: seen.Rows, Cols: seen.Cols})
    assert.Equal(t, "$ ", stdout.String())
    assert.Equal(t, 1, ft.restored, "raw mode undone once")
}

func TestExecTTYRestoresOnErrorFrame(t *testing.T) {
    // Error frame instead of Exit: exit 125, message printed, ft.restored == 1
}

func TestExecTTYRestoresOnLostConnection(t *testing.T) {
    // the stub closes without a frame: exit 125 "connection to guest lost", ft.restored == 1
}
```

Also extend `TestUsage` for the new usage line and `TestExecUsage` so `-t` without `--` is still a usage error.

- [ ] **Step 2: Run to verify they fail**

Run: `go test -race ./cmd/hvm/ -run 'TestExecTTY|TestUsage' -v`
Expected: FAIL (`-t` unknown flag).

- [ ] **Step 3: Implement** `cmd/hvm/tty.go` and the `exec` changes; `go get golang.org/x/term@latest` then `go mod tidy`.

- [ ] **Step 4: Run the suite and the cross-build**

Run: `go test -race ./... && GOOS=darwin GOARCH=arm64 go build ./cmd/hvm`
Expected: PASS and a clean build.

- [ ] **Step 5: Commit**

```bash
git add cmd/hvm go.mod go.sum
git commit -m "feat(hvm): exec -t gives the command a terminal"
```

---

### Task 9: docs and roadmap

**Files:**
- Modify: `README.md`, `docs/ROADMAP.md`, `docs/superpowers/specs/2026-10-13-phase2c-consolidation-design.md` (one sentence)

- [ ] **Step 1: README**
  - "Use the CLI": add `hvm exec -t demo -- bash              # an interactive shell; -t gives the command a terminal`.
  - "Use from a laptop": one sentence that `-t` works through a context.
  - "Restarts and reboots" or wherever the agent is described: a sentence that on `hvm stop` the agent closes its sessions before the commands end, so an exec in flight always reports `connection to guest lost`.
  - Known limitations: remove "No interactive shell until phase 4" and the "Input piped into a command that never reads it is buffered" bullets; reword the pre-2b bullet to "Workspaces created before phase 4a have agents speaking protocol 1, so `hvm start` fails with `agent: protocol 1 not supported`; remove and re-create them (rebuild arrives in 4b)".
  - Smoke checks: check 9 without its caveat (done in Task 5, verify); new check 14: `hvm exec -t demo -- bash` gives a prompt; `stty size` matches the window and follows a resize; Ctrl-C at `sleep 100` returns to the prompt; `exit 3` exits `hvm` with 3. New check 15, which the 4a-2 plan renumbers to 18 when it adds its own 15 to 17: `hvm stop demo` during `hvm exec demo -- sleep 300` prints `connection to guest lost`, exit 125, in 10 of 10 runs.
- [ ] **Step 2: Roadmap**: 4a row becomes `In progress: 4a-1 (PTY exec) done 2026-10-13, 4a-2 (hvm ssh) next`; the 4a section's shutdown-ordering paragraph is replaced by one sentence saying it was fixed in 4a-1 with `KillMode=mixed`; link the spec and this plan.
- [ ] **Step 3: 2c spec**: after the flow-control bullet add "Shipped in 4a-1 as the credit window." and after the `--max-execs` paragraph "Renamed `--max-sessions` in 4a-1."
- [ ] **Step 4: Verify** `go test -race ./...` still passes and `git grep -n 'phase 4a' README.md` shows only intended mentions.
- [ ] **Step 5: Commit**

```bash
git add README.md docs
git commit -m "docs: README and roadmap for phase 4a-1"
```

---

## Manual e2e (controller, after the final review)

On this host: `go build ./... && sh scripts/install.sh`, re-create `demo` from `examples/ubuntu/hvm.yaml` (the old one speaks protocol 1: confirm `hvm start` of it fails with `agent: protocol 1 not supported` first), then README smoke checks 3 to 12, 14 and the new stop check, and check 14 again through a `hvmtest` context as phase 3's check 13 did.
