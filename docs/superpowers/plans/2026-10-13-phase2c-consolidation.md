# HVM Phase 2c: consolidation after `hvm exec` — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Close every follow-up the phase 2b review parked: a per-owner cap on open execs, `workspace is starting` instead of `busy` during a start, an agent that reaps an escaped child, survives `EMFILE`, and never hits systemd's start limit, a `Dial` that honours a cancel in its connect window, and an hvmd that logs a reset after `Exit` at debug.

**Architecture:** No new packages, no wire protocol change. `manager` gains an in-memory per-owner counter claimed by `Exec` and released by the stream's `Close`; `agent` adds a second `killDelay` timer on the disconnect path that lets the waiter call `Wait` with the pipes still open; `cmd/hvm-agent` moves its accept loop into a `serve` function over an `acceptor` interface so a scripted listener can test the retry; the rest are one-function fixes with a test each.

**Tech Stack:** Go 1.24, stdlib plus `golang.org/x/sys/unix`, testify in tests. Unchanged from 2b.

**Spec:** `docs/superpowers/specs/2026-10-13-phase2c-consolidation-design.md`, on top of `docs/superpowers/specs/2026-10-13-phase2b-guest-agent-exec-design.md` (its plan: `docs/superpowers/plans/2026-10-13-phase2b-guest-agent-exec.md`).

## Global Constraints

- Module `github.com/kenaucly/hvm`; Go 1.24. Runtime dependencies stay `gopkg.in/yaml.v3`, `golang.org/x/sys`, `modernc.org/sqlite`; `github.com/stretchr/testify` in `_test.go` files only. No new modules.
- `wire.Protocol` stays `1`; no frame type is added or changed.
- `os/exec` is allowed only in `internal/run` and package `agent`.
- Error texts: `quota exceeded: execs: 32 open` (403), `wrong workspace state: workspace is starting` / `... stopping` (409), `workspace busy: NAME` (409, unchanged); the `hvm` CLI prints them after `hvm: ` and exits 1.
- Timings: `killDelay` stays 5 s; the reap timer is another `killDelay` after `SIGKILL`; the agent's accept retry pause is 100 ms; `agentReadyTimeout`, `statusPoll` and `replyTimeout` are unchanged.
- `hvmd --max-execs` defaults to 32; 0 means unlimited; negative is rejected with the other quota flags.
- The unit `hvm-agent.service` is exactly the text in Task 6; `image/builder_test.go` pins it byte for byte and the 2b spec carries the same text.
- Tests pass without root, KVM or vsock on the host (`go vet ./... && go test -count=1 -race ./...`). Unix socket paths under 108 bytes. Never `t.Parallel()` in `cmd/hvm` tests.
- Commit messages: `feat(pkg): ...`, `fix(pkg): ...`, `docs: ...`, each ending with the session's attribution trailers.
- Out of scope: stdin flow control (documented as a limitation), surfacing the agent's version, failing a pre-2b workspace fast, per-workspace caps, everything in `docs/ROADMAP.md` phases 3 to 5.

## Review Focus

1. **The exec stream closed twice.** hvmd closes it once when the hijack fails and the relay closes it again; the slot must be released exactly once, never going negative. Test: Task 1 `TestExecStreamCloseTwiceReleasesOnce`.
2. **An owner's execs spread over several workspaces.** The cap is per owner, so 2 open in workspace `a` and `b` together refuse a third. Test: Task 1 `TestExecCapIsPerOwnerAcrossWorkspaces`.
3. **A process that exits between `SIGKILL` and the reap timer.** The session ends at once and the later timer must not touch a closed channel. Test: Task 2 `TestServeDisconnectExitBeforeReapEndsAtOnce`.
4. **A guest reset before any `Exit`** (the agent died mid-command). That is still a warning, not a debug line. Test: Task 5 `TestExecResetBeforeExitIsAWarning`.
5. **`ENFILE` as well as `EMFILE`.** Both mean "no descriptor now, retry"; the loop must survive each. Test: Task 3 `TestServeRetriesWhenOutOfDescriptors` scripts both.

---

### Task 1: Per-owner exec cap and `workspace is starting` (`manager`)

**Files:**
- Modify: `manager/manager.go` (Quota, Manager fields, New)
- Modify: `manager/exec.go`
- Modify: `manager/export_test.go` (Lock)
- Test: `manager/exec_test.go`

**Interfaces:**
- Consumes: `m.lock`, `stateError`, `ErrQuota`, `ErrBusy`, `ErrState`, `ErrGuest` (existing); fixture helpers `newFixture`, `f.cfgWith`, `f.withAgent`, `f.running`, `f.create`, `f.agent.Connections()`, `ShortenAgentTimeout`.
- Produces:
  ```go
  // Quota ... (existing doc) Execs is the most exec sessions one owner may have
  // open at once across all their workspaces, checked by Exec, not Create.
  type Quota struct {
      Workspaces int
      VCPUs      int
      MemoryMiB  int
      DiskGiB    int
      Execs      int
  }

  // Manager gains:
  //   execMu sync.Mutex
  //   execs  map[int]int // open exec sessions per owner uid
  // New initialises execs.

  // claimExec counts one more open exec for ownerUID, failing with
  // "quota exceeded: execs: <n> open" (n = already open) when one more would
  // pass cfg.Quota.Execs; 0 is no limit.
  func (m *Manager) claimExec(ownerUID int) error
  // releaseExec gives back a slot claimExec took.
  func (m *Manager) releaseExec(ownerUID int)

  // execStream is what Exec returns: the guest connection, whose Close also
  // releases the owner's slot. Both happen once; a second Close returns nil.
  type execStream struct {
      io.ReadWriteCloser
      release func()
      once    sync.Once
  }
  func (s *execStream) Close() error

  // export_test.go: Lock takes ownerUID's workspace lock as an action does.
  func Lock(m *Manager, ownerUID int, name string) (unlock func(), err error) { return m.lock(ownerUID, name) }
  ```
  Order inside `Exec`: argv check, marshal, size check (unchanged) → `claimExec` → `runningWorkspace` → jail, dial, hello, write `Exec` frame; every error after `claimExec` calls `releaseExec` before returning; success returns `&execStream{ReadWriteCloser: conn, release: func() { m.releaseExec(ownerUID) }}`.
  `runningWorkspace` on `ErrBusy` from `m.lock`: `w, err := m.st.Get(ctx, ownerUID, name)` outside the lock; `err` → return it; `w.State != store.StateRunning` → `stateError(w.State)`; else the original `ErrBusy` error. Update `Exec`'s doc: a workspace that is not running fails with ErrState even while another action holds it; ErrBusy only when the row says running.

- [ ] **Step 1: Write the failing tests**

All in `manager/exec_test.go`. `holdOpen` is the agent handler `func(c net.Conn) { _, _ = io.Copy(io.Discard, c) }` (already used by `TestStopProceedsDuringExec`; extract it to a package-level var). `idReq` is `wire.ExecRequest{Argv: []string{"id"}}`. `capped(t, n)` returns a fixture with `Quota.Execs = n` and the hold-open agent: `f := newFixture(t); f.m = New(f.cfgWith(func(c *Config) { c.Quota.Execs = n }), f.st); f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: 1}, holdOpen)))`.

```go
func TestExecCapRefusesThe33rd(t *testing.T) {
    f := capped(t, 32)
    f.running(t, 1000, "demo")
    var open []io.ReadWriteCloser
    t.Cleanup(func() { for _, s := range open { s.Close() } })
    for i := 0; i < 32; i++ {
        s, err := f.m.Exec(ctx, 1000, "demo", idReq)
        require.NoError(t, err, "exec %d", i+1)
        open = append(open, s)
    }
    before := f.agent.Connections()
    _, err := f.m.Exec(ctx, 1000, "demo", idReq)
    assert.ErrorIs(t, err, ErrQuota)
    assert.EqualError(t, err, "quota exceeded: execs: 32 open")
    assert.Equal(t, before, f.agent.Connections(), "not dialed")

    require.NoError(t, open[0].Close()) // closing one frees a slot
    s, err := f.m.Exec(ctx, 1000, "demo", idReq)
    require.NoError(t, err)
    open = append(open, s)
    _, err = f.m.Exec(ctx, 1000, "demo", idReq)
    assert.ErrorIs(t, err, ErrQuota)
}

func TestExecCapIsPerOwnerAcrossWorkspaces(t *testing.T) {
    f := capped(t, 2)
    f.running(t, 1000, "a"); f.running(t, 1000, "b"); f.running(t, 1001, "c")
    // 1000 opens one in a and one in b: a third anywhere of theirs is refused with "execs: 2 open"
    // 1001 opens one in c: no error (owner 1000's count is not theirs)
    // (open streams closed by t.Cleanup)
}

func TestExecStreamCloseTwiceReleasesOnce(t *testing.T) {
    f := capped(t, 1)
    f.running(t, 1000, "demo")
    s, err := f.m.Exec(ctx, 1000, "demo", idReq)
    require.NoError(t, err)
    require.NoError(t, s.Close())
    assert.NoError(t, s.Close())
    s2, err := f.m.Exec(ctx, 1000, "demo", idReq) // the slot is free again
    require.NoError(t, err)
    defer s2.Close()
    _, err = f.m.Exec(ctx, 1000, "demo", idReq) // and it is counted once, not zero times
    assert.ErrorIs(t, err, ErrQuota)
}

func TestExecFailedDialReleasesSlot(t *testing.T) {
    f := capped(t, 1)
    f.running(t, 1000, "demo")
    good := f.agent
    f.withAgent(t, guesttest.Refusing(t))
    _, err := f.m.Exec(ctx, 1000, "demo", idReq)
    require.ErrorIs(t, err, ErrGuest)
    f.withAgent(t, good)
    s, err := f.m.Exec(ctx, 1000, "demo", idReq)
    require.NoError(t, err)
    s.Close()
}

func TestExecZeroCapIsUnlimited(t *testing.T) {
    // default fixture (Quota{}), hold-open agent, running demo: 33 Execs all succeed; close them in t.Cleanup
}

func TestExecDuringStartIsStarting(t *testing.T) {
    f := newFixture(t)
    ShortenAgentTimeout(t, 3*time.Second)
    var probes atomic.Int32
    late := guesttest.Listen(t, func(port uint32, c net.Conn) {
        if probes.Add(1) < 4 { // refuse the first three probes: the start lasts well over half a second
            c.Close()
            return
        }
        guesttest.Agent(wire.Hello{Protocol: 1}, nil)(port, c)
    })
    f.withAgent(t, late)
    f.create(t, 1000, "demo")
    f.r.show = []string{showActive}
    done := make(chan error, 1)
    go func() { _, err := f.m.Start(ctx, 1000, "demo"); done <- err }()
    require.Eventually(t, func() bool {
        w, err := f.m.Get(ctx, 1000, "demo")
        return err == nil && w.State == "starting"
    }, 2*time.Second, 10*time.Millisecond)
    _, err := f.m.Exec(ctx, 1000, "demo", idReq)
    assert.ErrorIs(t, err, ErrState)
    assert.ErrorContains(t, err, "workspace is starting")
    assert.NotErrorIs(t, err, ErrBusy)
    require.NoError(t, <-done)
}

func TestExecWhileLockHeldOnRunningRowIsBusy(t *testing.T) {
    f := newFixture(t)
    f.running(t, 1000, "demo")
    unlock, err := Lock(f.m, 1000, "demo")
    require.NoError(t, err)
    defer unlock()
    _, err = f.m.Exec(ctx, 1000, "demo", idReq)
    assert.ErrorIs(t, err, ErrBusy)
    assert.ErrorContains(t, err, "workspace busy: demo")
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./manager/ -run 'TestExec'`
Expected: FAIL to compile (`Execs` unknown field, `Lock` undefined)

- [ ] **Step 3: Implement**

`manager/manager.go`: the `Execs` field and its doc, the two Manager fields, `execs: map[int]int{}` in `New`. `manager/exec.go`: `claimExec`, `releaseExec`, `execStream`, the `Exec` order and the `runningWorkspace` busy branch from the Interfaces block. `manager/export_test.go`: `Lock`. `checkQuota` needs no change: its `q == (Quota{})` shortcut merely stops applying when `Execs` is set, and every other limit is 0 then.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./manager/ && go test -count=1 -race ./manager/`
Expected: PASS (every existing exec, start and stop test included)

- [ ] **Step 5: Commit**

```bash
git add manager
git commit -m "feat(manager): cap open execs per owner; exec during a start reports the state"
```

---

### Task 2: Reap an escaped child on disconnect (`agent`)

**Files:**
- Modify: `agent/agent.go` (Process doc, pump, terminate)
- Test: `agent/agent_test.go` (fakeProcess.Wait, two tests), `agent/exec_test.go` (one test)

**Interfaces:**
- Consumes: `SetTimings(t, request, kill)` (export_test.go); fake helpers `newFakeRunner`, `session`, `sendExec`, `waitStarted`, `waitSignals`, `waitDone`, `fakeProcess.onSignal`, `finish`, `recorded`.
- Produces:
  ```go
  // Process.Wait doc gains: "On the disconnect path Serve calls Wait while
  // Stdout and Stderr may still be open, once the command group has been
  // killed; Wait must then close the pipes it gave out, as os/exec does, so
  // a descendant that kept them cannot hold the session."

  // terminate sends SIGTERM to p's process group, SIGKILL killDelay later if
  // p has not exited by then, closes reap another killDelay after that if p
  // has still not exited, and returns once p has exited.
  func terminate(p Process, exited <-chan struct{}, reap chan<- struct{})
  ```
  In `pump`: `reap := make(chan struct{})`; a goroutine turns `outputs.Wait()` into a closed `outputsDone` channel; the waiter does `select { case <-outputsDone: case <-reap: }` then `p.Wait()` then `close(exited)`; the disconnect branch calls `terminate(p, exited, reap)`. `terminate` closes `reap` only when the second timer fires with `exited` still open (select on the timer against `exited`), so it is closed at most once and never after a normal exit. Keep `all.Add` in step with the goroutine count. Update the waiter's comment (today it says Wait is called only after both outputs ended).

  `fakeProcess` (agent_test.go): a `finished atomic.Bool` set by `finish`, and a `waitWithPipesOpen atomic.Bool`; `Wait` becomes: `code := <-p.exit; p.waitWithPipesOpen.Store(!p.finished.Load()); p.outW.Close(); p.errW.Close(); return code, p.waitErr`. Closing an already closed `io.PipeWriter` is a no-op, so the normal-path tests are unchanged.

- [ ] **Step 1: Write the failing tests**

```go
// agent/agent_test.go
func TestServeDisconnectReapsWhenPipesStayOpen(t *testing.T) {
    agent.SetTimings(t, time.Second, 50*time.Millisecond)
    r := newFakeRunner()
    // The leader dies on SIGKILL, but an escaped child keeps the pipes: the
    // fake delivers the exit code without closing outW/errW.
    r.proc.onSignal = func(sig syscall.Signal) {
        if sig == syscall.SIGKILL {
            r.proc.exit <- 137
        }
    }
    host, enc, _, done := session(t, r)
    sendExec(t, enc, wire.ExecRequest{Argv: []string{"sh", "-c", "setsid sleep 300 & wait"}})
    waitStarted(t, r)

    start := time.Now()
    require.NoError(t, host.Close())
    err := waitDone(t, done)                         // waitDone's 2 s bound is 40 killDelays
    assert.Less(t, time.Since(start), 4*50*time.Millisecond)
    require.Error(t, err)
    assert.Contains(t, err.Error(), "peer closed before the command exited")
    assert.Equal(t, []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL}, r.proc.recorded())
    assert.True(t, r.proc.waitWithPipesOpen.Load(), "Wait was called with the output pipes still open")
}

func TestServeDisconnectExitBeforeReapEndsAtOnce(t *testing.T) {
    agent.SetTimings(t, time.Second, 300*time.Millisecond)
    r := newFakeRunner()
    r.proc.onSignal = func(sig syscall.Signal) {
        if sig == syscall.SIGKILL {
            r.proc.finish(137) // a normal death: pipes close, then the code
        }
    }
    host, enc, _, done := session(t, r)
    sendExec(t, enc, wire.ExecRequest{Argv: []string{"sleep", "100"}})
    waitStarted(t, r)
    start := time.Now()
    require.NoError(t, host.Close())
    assert.Error(t, waitDone(t, done))
    assert.Less(t, time.Since(start), 500*time.Millisecond, "ended at the SIGKILL, not at the reap timer")
    assert.False(t, r.proc.waitWithPipesOpen.Load())
    time.Sleep(400 * time.Millisecond) // past where the reap timer would have fired: nothing panics
}
```

```go
// agent/exec_test.go
func TestExecRunnerWaitClosesPipesHeldByEscapedChild(t *testing.T) {
    p := start(t, wire.ExecRequest{Argv: []string{"sh", "-c", "setsid sleep 5 & echo started; wait"}, User: self(t)})
    buf := make([]byte, len("started\n"))
    _, err := io.ReadFull(p.Stdout(), buf)
    require.NoError(t, err)
    time.Sleep(100 * time.Millisecond) // let setsid move the child out of the group
    require.NoError(t, p.Signal(syscall.SIGKILL))
    code, err := p.Wait()
    require.NoError(t, err)
    assert.Equal(t, 137, code)
    done := make(chan error, 1)
    go func() { _, err := p.Stdout().Read(make([]byte, 1)); done <- err }()
    select {
    case err := <-done:
        assert.Error(t, err, "the read ended although the escaped sleep still holds the pipe")
    case <-time.After(2 * time.Second):
        t.Fatal("Stdout read did not end within 2s of Wait")
    }
}
```
Skip the runner test with `t.Skip` if `exec.LookPath("setsid")` fails.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./agent/ -run 'TestServeDisconnectReapsWhenPipesStayOpen|TestServeDisconnectExitBeforeReapEndsAtOnce|TestExecRunnerWaitClosesPipesHeldByEscapedChild' -count=1`
Expected: `TestServeDisconnectReapsWhenPipesStayOpen` FAIL (`Serve did not return`); the other two may pass already (`waitWithPipesOpen` compiles only once the fake is updated: add the fake fields first).

- [ ] **Step 3: Implement**

`agent/agent.go` as in the Interfaces block; `fakeProcess.Wait` and fields as described.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./agent/... && go test -count=1 -race ./agent/...`
Expected: PASS, including `TestServeDisconnectTerminatesThenKills` and `TestServeDisconnectKillTimerStopsWhenProcessExits`.

- [ ] **Step 5: Commit**

```bash
git add agent
git commit -m "fix(agent): reap the leader on disconnect so an escaped child cannot hold the session"
```

---

### Task 3: Survive `EMFILE`/`ENFILE` in the accept loop (`cmd/hvm-agent`)

**Files:**
- Modify: `cmd/hvm-agent/main.go`
- Create: `cmd/hvm-agent/main_test.go`

**Interfaces:**
- Consumes: `*listener` (vsock.go: `Accept() (*os.File, error)`, `Close() error`); `agent.Serve`, `agent.ExecRunner`.
- Produces:
  ```go
  // acceptor is what serve takes connections from: the vsock listener, or a
  // scripted one in tests.
  type acceptor interface {
      Accept() (*os.File, error)
      Close() error
  }

  // acceptRetryDelay is the pause after an Accept that failed for want of a
  // descriptor (EMFILE, ENFILE).
  var acceptRetryDelay = 100 * time.Millisecond

  // serve accepts connections on l and serves each as one session with r
  // until ctx ends or Accept fails for a reason other than running out of
  // descriptors, which is logged and retried after acceptRetryDelay. It
  // closes l, waits for every session, and returns nil when ctx ended it,
  // else the Accept error.
  func serve(ctx context.Context, l acceptor, r agent.Runner, log *slog.Logger) error
  ```
  `serve` derives `ctx, cancel := context.WithCancel(ctx)`, registers `context.AfterFunc(ctx, func() { l.Close() })`, and keeps today's loop body: on `errors.Is(err, unix.EMFILE) || errors.Is(err, unix.ENFILE)` → `log.Warn("accept", "err", err)`, `time.Sleep(acceptRetryDelay)`, `continue`; any other error → `stopping := ctx.Err() != nil && errors.Is(err, os.ErrClosed)`, `cancel()`, `l.Close()`, `sessions.Wait()`, return nil (after `log.Info("stopped")`) or `err`. Sessions log through `log`, not `slog`. `run` shrinks to: signal context, `listenVsock`, `newListener`, hostname, `log.Info("listening", ...)`, `return serve(ctx, l, agent.ExecRunner{Hostname: hostname}, slog.Default())`.
  No change to `vsock.go`: `listener.Accept` already returns the `unix.Errno` from `accept4` unwrapped, so `errors.Is(err, unix.EMFILE)` matches; the reviewer checks that this stays so.

- [ ] **Step 1: Write the failing test**

```go
// cmd/hvm-agent/main_test.go
// scriptedAcceptor answers Accept from a script, then blocks until Close and
// answers os.ErrClosed as the real listener does.
type scriptedAcceptor struct {
    script []func() (*os.File, error)
    closed chan struct{}
    once   sync.Once
}
func (a *scriptedAcceptor) Accept() (*os.File, error) { /* pop the script; when empty: <-a.closed; return nil, fmt.Errorf("accept: %w", os.ErrClosed) */ }
func (a *scriptedAcceptor) Close() error { a.once.Do(func() { close(a.closed) }); return nil }

// socketpair returns the two ends of a non-blocking AF_UNIX stream pair as files.
func socketpair(t *testing.T) (a, b *os.File) {
    fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
    require.NoError(t, err)
    a, b = os.NewFile(uintptr(fds[0]), "a"), os.NewFile(uintptr(fds[1]), "b")
    t.Cleanup(func() { a.Close(); b.Close() })
    return a, b
}

func TestServeRetriesWhenOutOfDescriptors(t *testing.T) {
    var logs bytes.Buffer
    log := slog.New(slog.NewTextHandler(&logs, nil))
    agentEnd, testEnd := socketpair(t)
    l := &scriptedAcceptor{closed: make(chan struct{}), script: []func() (*os.File, error){
        func() (*os.File, error) { return nil, unix.EMFILE },
        func() (*os.File, error) { return nil, unix.ENFILE },
        func() (*os.File, error) { return agentEnd, nil },
    }}
    ctx, cancel := context.WithCancel(context.Background())
    defer cancel()
    done := make(chan error, 1)
    go func() { done <- serve(ctx, l, agent.ExecRunner{Hostname: "ws"}, log) }()

    f, err := wire.NewDecoder(testEnd).Read() // the third accept was served: its Hello arrives
    require.NoError(t, err)
    assert.Equal(t, wire.TypeHello, f.Type)
    require.NoError(t, testEnd.Close()) // a probe: the session ends with nil
    cancel()
    select {
    case err := <-done:
        assert.NoError(t, err)
    case <-time.After(2 * time.Second):
        t.Fatal("serve did not return after cancel")
    }
    assert.Equal(t, 2, strings.Count(logs.String(), "level=WARN"), logs.String())
    assert.Contains(t, logs.String(), "msg=accept")
    assert.Contains(t, logs.String(), "too many open files")
}

func TestServeStopsOnOtherAcceptErrors(t *testing.T) {
    // script: one Accept returning errors.New("boom"); serve returns an error containing "boom" within 2 s; no WARN line
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./cmd/hvm-agent/ -run TestServe -count=1`
Expected: FAIL to compile, `serve` undefined

- [ ] **Step 3: Implement `serve` and shrink `run`**

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./cmd/hvm-agent/ && go test -count=1 -race ./cmd/hvm-agent/ && CGO_ENABLED=0 go build -o /dev/null ./cmd/hvm-agent`
Expected: PASS, build OK

- [ ] **Step 5: Commit**

```bash
git add cmd/hvm-agent
git commit -m "fix(hvm-agent): retry accept after EMFILE or ENFILE instead of exiting"
```

---

### Task 4: Register the cancel after the deadline (`guest`)

**Files:**
- Modify: `guest/guest.go` (`Dial`)
- Test: `guest/guest_test.go`

**Interfaces:**
- Consumes: `rawListen`, `peerClosed`, `ctx` (guest_test.go).
- Produces: no signature change. In `Dial`, the `stop := context.AfterFunc(ctx, ...)` / `defer stop()` pair moves to just after the `conn.SetDeadline(deadline(ctx, replyTimeout))` call succeeds, with the same order `Hello` already has; `refused` keeps closing the conn. The reorder itself has no window a test can hit deterministically (it is microseconds wide); the test below pins the bound, and the reviewer checks the order in the diff.

- [ ] **Step 1: Write the test**

```go
func TestDialCancelBetweenConnectAndReply(t *testing.T) {
    srv := rawListen(t, func(c net.Conn) { <-peerClosed(c) }) // never answers CONNECT
    cctx, cancel := context.WithCancel(ctx)
    defer cancel()
    time.AfterFunc(50*time.Millisecond, cancel)
    start := time.Now()
    _, err := guest.Dial(cctx, srv, os.Getuid(), 1024)
    assert.ErrorIs(t, err, context.Canceled)
    assert.Less(t, time.Since(start), 500*time.Millisecond)
}
```

- [ ] **Step 2: Run it**

Run: `go test ./guest/ -run TestDialCancelBetweenConnectAndReply -count=1`
Expected: PASS already (see Interfaces); it is the regression guard for the reorder.

- [ ] **Step 3: Reorder in `Dial`**

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./guest/... && go test -count=1 -race ./guest/...`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add guest
git commit -m "fix(guest): Dial arms the cancel after the CONNECT deadline is set"
```

---

### Task 5: A reset after `Exit` is not a warning (`daemon`)

**Files:**
- Modify: `daemon/exec.go` (`relay`, `copyFrames`)
- Test: `daemon/exec_test.go`

**Interfaces:**
- Consumes: `captureLog`, `newWriteFailingGuest`, `upgradeExec`, `serve`, `errWithin`, `fakeManager` (daemon tests).
- Produces:
  ```go
  // copyFrames ... returns whether an Exit frame was forwarded before it
  // ended, and why it ended (as today).
  func copyFrames(dst io.Writer, src io.Reader) (exited bool, err error)
  ```
  `relay`'s `result` gains `exited bool`. The debug case becomes `guestSide && errors.Is(end.err, syscall.ECONNRESET) && (end.exited || drained)`; its comment: a guest that resets after its Exit, or while being drained after a failed write, ended a healthy session. Update `relay`'s doc sentence about log levels to match.

- [ ] **Step 1: Write the failing tests**

```go
func TestExecResetAfterExitIsNotAWarning(t *testing.T) {
    logs := captureLog(t)
    guest := newWriteFailingGuest() // nothing is written toward it here
    t.Cleanup(func() { guest.w.Close() })
    fm := &fakeManager{exec: func(int, string, wire.ExecRequest) (io.ReadWriteCloser, error) { return guest, nil }}
    resp := upgradeExec(t, serve(t, fm), "demo", wire.ExecRequest{Argv: []string{"true"}}, nil)
    require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
    stream, ok := resp.Body.(io.ReadWriteCloser)
    require.True(t, ok)

    require.NoError(t, wire.NewEncoder(guest.w).WriteJSON(wire.TypeExit, wire.Exit{Code: 0}))
    var f wire.Frame
    err := errWithin(t, func() (err error) { f, err = wire.NewDecoder(stream).Read(); return err })
    require.NoError(t, err)
    assert.Equal(t, wire.TypeExit, f.Type)
    require.NoError(t, guest.w.CloseWithError(&net.OpError{Op: "read", Net: "unix", Err: os.NewSyscallError("read", syscall.ECONNRESET)}))

    assert.Eventually(t, func() bool { return strings.Contains(logs.String(), `level=DEBUG msg="exec: guest stream ended"`) },
        2*time.Second, 10*time.Millisecond)
    assert.NotContains(t, logs.String(), "level=WARN")
}

func TestExecResetBeforeExitIsAWarning(t *testing.T) {
    // same setup; the guest writes one Stdout frame "partial", the client reads it, then the guest resets:
    // Eventually `level=WARN msg="exec: guest stream ended"`.
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./daemon/ -run 'TestExecResetAfterExitIsNotAWarning|TestExecResetBeforeExitIsAWarning' -count=1`
Expected: `TestExecResetAfterExitIsNotAWarning` FAIL (a WARN line); the other passes.

- [ ] **Step 3: Implement**

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./daemon/ && go test -count=1 -race ./daemon/`
Expected: PASS, `TestExecResetAfterFailedWriteToGuestIsNotAWarning` and `TestExecOversizedGuestFrameEndsStream` included.

- [ ] **Step 5: Commit**

```bash
git add daemon
git commit -m "fix(daemon): a guest reset after Exit is logged at debug, drained or not"
```

---

### Task 6: `StartLimitIntervalSec=0` in the agent unit (`image`, 2b spec)

**Files:**
- Modify: `image/assets/hvm-agent.service`
- Modify: `image/builder_test.go` (the byte-for-byte assertion)
- Modify: `docs/superpowers/specs/2026-10-13-phase2b-guest-agent-exec-design.md` (the unit text block)

**Interfaces:**
- Produces: the unit, exactly:
  ```
  [Unit]
  Description=HVM guest agent
  DefaultDependencies=no
  After=local-fs.target
  Before=network-pre.target
  StartLimitIntervalSec=0

  [Service]
  ExecStart=/usr/local/sbin/hvm-agent
  Restart=always
  RestartSec=1

  [Install]
  WantedBy=sysinit.target
  ```
  (trailing newline, no trailing spaces.)

- [ ] **Step 1: Update the test**

In `image/builder_test.go`, the expected string gains `StartLimitIntervalSec=0\n` after `Before=network-pre.target\n`.

- [ ] **Step 2: Run it to verify it fails**

Run: `go test ./image/ -count=1`
Expected: FAIL on the unit comparison

- [ ] **Step 3: Update the asset and the 2b spec**

Same line added to `image/assets/hvm-agent.service` and to the unit block in the 2b spec (around its line 86), nowhere else.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test -count=1 ./image/ && git diff --stat`
Expected: PASS; three files changed.

- [ ] **Step 5: Commit**

```bash
git add image docs/superpowers/specs/2026-10-13-phase2b-guest-agent-exec-design.md
git commit -m "fix(image): hvm-agent.service never trips systemd's start limit"
```

---

### Task 7: `hvmd --max-execs` (`cmd/hvmd`)

**Files:**
- Modify: `cmd/hvmd/main.go` (flag, validation)
- Modify: `README.md` (hvmd flags paragraph)
- Test: `cmd/hvmd/main_test.go`

**Interfaces:**
- Consumes: `manager.Quota.Execs` (Task 1).
- Produces: `fs.IntVar(&c.quota.Execs, "max-execs", 32, "exec sessions one user may have open (0: unlimited)")` after `--max-disk-gib`; the non-negative check and its message gain `--max-execs` (`"--max-workspaces, --max-vcpus, --max-memory-mib, --max-disk-gib and --max-execs must not be negative"`); `Quota: c.quota` already carries it to the Manager.

- [ ] **Step 1: Update the tests**

`TestParseFlagsDefaults`: the default quota is `manager.Quota{Execs: 32}` ("only the exec cap by default"); the all-flags case adds `"--max-execs", "4"` and expects `Execs: 4`. `TestParseFlagsRejects` gains `{"--max-execs", "-1"}`.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./cmd/hvmd/ -run TestParseFlags -count=1`
Expected: FAIL (`Execs` 0, `-1` accepted)

- [ ] **Step 3: Implement the flag and the README line**

README "Install hvmd" flags paragraph: after `--max-disk-gib`, the sentence becomes: the per-user quotas `--max-workspaces`, `--max-vcpus`, `--max-memory-mib` and `--max-disk-gib` (all unlimited by default) and `--max-execs` (32, the exec sessions one user may have open at once across their workspaces; 0 for unlimited). Keep the sentence about what a quota counts; add: an exec past the cap fails with `quota exceeded: execs: 32 open`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go vet ./cmd/hvmd/ && go test -count=1 -race ./cmd/hvmd/`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add cmd/hvmd README.md
git commit -m "feat(hvmd): --max-execs caps open exec sessions per user, 32 by default"
```

---

### Task 8: Docs, roadmap and end-to-end

**Files:**
- Modify: `README.md` (Known limitations, Smoke checks)
- Modify: `docs/ROADMAP.md` (status table)

**Interfaces:**
- Consumes: everything above.

- [ ] **Step 1: README**

- "Known limitations": a bullet `Input piped into a command that never reads it is buffered in the guest until the command exits or the connection drops; flow control arrives with the PTY work (phase 4a).`
- "Smoke checks": three more items after 9:
  10. Open 32 execs, `for i in $(seq 32); do hvm exec demo -- sleep 300 & done; sleep 2`; a 33rd, `hvm exec demo -- id`, fails with `hvm: quota exceeded: execs: 32 open` and exit 1; `kill $(jobs -p)`, and after a few seconds `hvm exec demo -- id` works again.
  11. `hvm stop demo; hvm start demo & sleep 0.5; hvm exec demo -- id` fails with `hvm: wrong workspace state: workspace is starting` and exit 1; `wait` and the start succeeds.
  12. `hvm exec demo -- sh -c 'setsid sleep 300 & wait' &` then `kill -INT %1`; within 12 s `hvm exec demo -- journalctl -u hvm-agent --no-pager | tail -3` shows the session ending with `peer closed before the command exited`, `hvm exec demo -- id` works, and `hvm exec demo -- pgrep -x sleep` exits 0: the escaped `sleep` lives, the session does not.

- [ ] **Step 2: Roadmap**

In `docs/ROADMAP.md`'s status table, the 2c row's status becomes `Done 2026-10-13`. The 2c section keeps its bullets as the record of what was parked, with one sentence added above them: `Done; spec at docs/superpowers/specs/2026-10-13-phase2c-consolidation-design.md. Every item below was fixed with a unit test except the stdin queue, which stays unbounded until the PTY work and is listed under Known limitations in the README.` The open 3-vs-4a decision stays as it is.

- [ ] **Step 3: Full suite**

Run: `go vet ./... && go test -count=1 -race ./...`
Expected: PASS

- [ ] **Step 4: End-to-end on the root+KVM host**

Only when `os.Geteuid() == 0` and `/dev/kvm` exists on the machine running this plan; otherwise record "not run" in the report and skip to Step 5. From the repository root:

1. `sudo scripts/install.sh` → installed; `systemctl is-active hvmd` → `active`; `hvmd --help 2>&1 | grep max-execs` shows the default 32.
2. `hvm rm --force demo` (ignore a not-found), `hvm create -f examples/ubuntu/hvm.yaml`, `hvm start demo`; `hvm exec demo -- systemctl cat hvm-agent | grep StartLimitIntervalSec` → `StartLimitIntervalSec=0`.
3. README smoke checks 3 to 9 (2b), then 10, 11 and 12 (this phase), recording each output.
4. `hvm stop demo`, `hvm rm demo`.

Record the outputs (or "not run" with the reason) in the task report; fix what fails as its own commit (`fix(pkg): ...`).

- [ ] **Step 5: Commit**

```bash
git add README.md docs/ROADMAP.md
git commit -m "docs: phase 2c limitations, smoke checks and roadmap status"
```
