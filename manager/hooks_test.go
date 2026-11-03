package manager_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/guest/guesttest"
	. "github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hookScript is how a hookAgent answers the Exec of one command: a Stdout
// frame with out when it is not empty, then Exit with code, or, with hang,
// nothing more until hvmd closes the connection.
type hookScript struct {
	out  string
	code int
	hang bool
}

// hookAgent is a fake agent for hook tests: it answers a Setup, a Freeze or
// a Thaw with Done and a Connect with Connected, as guesttest.HoldOpen does,
// so a start's probes succeed, recording each Setup, and an Exec by the
// script of its command, the last argument of its argv, recording the
// request.
type hookAgent struct {
	*guesttest.Server
	scripts map[string]hookScript
	// hung receives the command of a hanging Exec once hvmd closed its
	// connection.
	hung chan string

	mu     sync.Mutex
	execs  []wire.ExecRequest
	setups []wire.Setup
	refuse bool // close every connection after a Connect was answered
	probed bool
}

// newHookAgent returns a hookAgent answering with scripts.
func newHookAgent(t *testing.T, scripts map[string]hookScript) *hookAgent {
	t.Helper()
	a := &hookAgent{scripts: scripts, hung: make(chan string, 8)}
	agent := guesttest.Agent(wire.Hello{Protocol: wire.Protocol, Version: "test"}, a.serve)
	a.Server = guesttest.Listen(t, func(port uint32, conn net.Conn) {
		a.mu.Lock()
		refused := a.refuse && a.probed
		a.mu.Unlock()
		if refused {
			return
		}
		agent(port, conn)
	})
	return a
}

// refuseAfterProbes makes a refuse every connection once a start's sshd
// probe was answered, as an agent gone after the boot.
func (a *hookAgent) refuseAfterProbes() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refuse = true
}

func (a *hookAgent) serve(conn net.Conn) {
	f, err := wire.NewDecoder(conn).Read()
	if err != nil {
		return
	}
	enc := wire.NewEncoder(conn)
	switch f.Type {
	case wire.TypeExec:
		a.exec(conn, enc, f)
		return
	case wire.TypeSetup, wire.TypeFreeze, wire.TypeThaw:
		var req wire.Setup
		if f.Type == wire.TypeSetup && f.Unmarshal(&req) == nil {
			a.mu.Lock()
			a.setups = append(a.setups, req)
			a.mu.Unlock()
		}
		if enc.Write(wire.Frame{Type: wire.TypeDone}) != nil {
			return
		}
	case wire.TypeConnect:
		a.mu.Lock()
		a.probed = true
		a.mu.Unlock()
		if enc.Write(wire.Frame{Type: wire.TypeConnected}) != nil {
			return
		}
	}
	_, _ = io.Copy(io.Discard, conn)
}

// exec records the Exec f and answers it by its command's script, then reads
// until hvmd closes the connection.
func (a *hookAgent) exec(conn net.Conn, enc *wire.Encoder, f wire.Frame) {
	var req wire.ExecRequest
	if f.Unmarshal(&req) != nil || len(req.Argv) == 0 {
		return
	}
	cmd := req.Argv[len(req.Argv)-1]
	a.mu.Lock()
	a.execs = append(a.execs, req)
	sc := a.scripts[cmd]
	a.mu.Unlock()
	if sc.out != "" {
		if enc.Write(wire.Frame{Type: wire.TypeStdout, Payload: []byte(sc.out)}) != nil {
			return
		}
	}
	if sc.hang {
		_, _ = io.Copy(io.Discard, conn)
		a.hung <- cmd
		return
	}
	if enc.WriteJSON(wire.TypeExit, wire.Exit{Code: sc.code}) != nil {
		return
	}
	_, _ = io.Copy(io.Discard, conn)
}

// script makes a answer the Exec of cmd with sc from now on.
func (a *hookAgent) script(cmd string, sc hookScript) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.scripts[cmd] = sc
}

// Execs returns every Exec request received so far, in order.
func (a *hookAgent) Execs() []wire.ExecRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]wire.ExecRequest(nil), a.execs...)
}

// Setups returns every Setup request received so far, in order.
func (a *hookAgent) Setups() []wire.Setup {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]wire.Setup(nil), a.setups...)
}

// hooksOf returns the hook names of reqs, in order.
func hooksOf(reqs []wire.ExecRequest) []string {
	var names []string
	for _, r := range reqs {
		names = append(names, r.Hook)
	}
	return names
}

// createWithHooks is create with hooks, its image's default user dev.
func (f *fixture) createWithHooks(t *testing.T, owner int, name string, hooks api.Hooks) api.Workspace {
	t.Helper()
	f.r.output("docker image inspect", imageConfig("dev\n"))
	w, err := f.m.Create(ctx, owner, api.CreateSpec{Name: name, Hooks: hooks}, contextTar(t), io.Discard)
	require.NoError(t, err)
	return w
}

// startLogged starts owner's workspace name with its unit reported active
// and returns the result and what the start wrote to its log.
func (f *fixture) startLogged(t *testing.T, owner int, name string) (api.Workspace, string, error) {
	t.Helper()
	f.r.show = []string{showActive}
	var log bytes.Buffer
	w, err := f.m.Start(ctx, owner, name, &log)
	return w, log.String(), err
}

// restart stops owner's running workspace name and starts it again, as
// startLogged does.
func (f *fixture) restart(t *testing.T, owner int, name string) (api.Workspace, string, error) {
	t.Helper()
	ShortenStopTimings(t, 50*time.Millisecond)
	f.r.show = []string{showExited0}
	_, err := f.m.Stop(ctx, owner, name, 0)
	require.NoError(t, err)
	return f.startLogged(t, owner, name)
}

func TestHookErrorText(t *testing.T) {
	err := error(&HookError{Hook: "on_create", Index: 2, Count: 2, Code: 1})
	assert.EqualError(t, err, "on_create 2/2 failed: exit status 1")
	assert.ErrorIs(t, err, ErrHook)

	err = &HookError{Hook: "on_create", Index: 1, Count: 1, TimedOut: true, Timeout: "10m"}
	assert.EqualError(t, err, "on_create 1/1: timed out after 10m")
	assert.ErrorIs(t, err, ErrHook)
}

func TestStartHookTimesOut(t *testing.T) {
	f := newFixture(t)
	a := newHookAgent(t, map[string]hookScript{"echo one": {out: "one\n"}, "sleep 300": {hang: true}})
	f.withAgent(t, a.Server)
	w := f.createWithHooks(t, 1000, "demo", api.Hooks{Timeout: "1s",
		OnCreate: []string{"echo one", "sleep 300"}, OnStart: []string{"echo two"}})
	_, log, err := f.startLogged(t, 1000, "demo")
	require.EqualError(t, err, "on_create 2/2: timed out after 1s; workspace is running")
	var he *HookError
	require.ErrorAs(t, err, &he)
	assert.True(t, he.TimedOut)
	assert.Zero(t, he.Code)
	assert.ErrorIs(t, err, ErrHook)
	assert.NotErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, "hvm: on_create 1/2: echo one\none\nhvm: on_create 2/2: sleep 300\n", log)
	select {
	case cmd := <-a.hung:
		assert.Equal(t, "sleep 300", cmd, "the exec connection was closed")
	case <-time.After(10 * time.Second):
		t.Fatal("the exec connection was not closed")
	}
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateRunning, row.State)
	assert.True(t, row.CreatePending, "the next start reruns on_create")
	assert.Empty(t, row.LastError)
	assert.Equal(t, []string{"on_create", "on_create"}, hooksOf(a.Execs()), "no on_start")
}

// A start cancelled while a command runs under a timeout is interrupted,
// not timed out.
func TestStartHookTimeoutUnderCancel(t *testing.T) {
	f := newFixture(t)
	a := newHookAgent(t, map[string]hookScript{"sleep 300": {hang: true}})
	f.withAgent(t, a.Server)
	f.createWithHooks(t, 1000, "demo", api.Hooks{Timeout: "10s", OnCreate: []string{"sleep 300"}})
	f.r.show = []string{showActive}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := f.m.Start(cctx, 1000, "demo", io.Discard)
		done <- err
	}()
	require.Eventually(t, func() bool { return len(a.Execs()) == 1 }, 10*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	cancel()
	var err error
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("start did not return after its context was cancelled")
	}
	require.Error(t, err)
	assert.Contains(t, err.Error(), "on_create 1/1 interrupted")
	assert.ErrorIs(t, err, context.Canceled)
	assert.NotErrorIs(t, err, ErrHook)
	select {
	case <-a.hung:
	case <-time.After(10 * time.Second):
		t.Fatal("the exec connection was not closed")
	}
}

func TestStartRunsCreateThenStartHooks(t *testing.T) {
	f := newFixture(t)
	a := newHookAgent(t, map[string]hookScript{"echo one": {out: "one\n"}, "echo two": {out: "two\n"}})
	f.withAgent(t, a.Server)
	w := f.createWithHooks(t, 1000, "demo", api.Hooks{OnCreate: []string{"echo one"}, OnStart: []string{"echo two"}})
	assert.True(t, w.CreatePending)
	assert.Equal(t, api.Hooks{OnCreate: []string{"echo one"}, OnStart: []string{"echo two"}}, w.Hooks)

	got, log, err := f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, "hvm: on_create 1/1: echo one\none\nhvm: on_start 1/1: echo two\ntwo\n", log)
	assert.Equal(t, "running", got.State)
	assert.False(t, got.CreatePending, "the workspace returned is the row after the hooks")
	assert.Equal(t, []wire.ExecRequest{
		{Argv: []string{"/bin/sh", "-c", "echo one"}, User: "dev", Hook: "on_create"},
		{Argv: []string{"/bin/sh", "-c", "echo two"}, User: "dev", Hook: "on_start"},
	}, a.Execs())
	row := storeRow(t, f, w.ID)
	assert.False(t, row.CreatePending)
	assert.Equal(t, store.StateRunning, row.State)

	_, log, err = f.restart(t, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, "hvm: on_start 1/1: echo two\ntwo\n", log, "on_create runs once per root disk")
	assert.Equal(t, []string{"on_create", "on_start", "on_start"}, hooksOf(a.Execs()))
}

func TestHooksCarryEnvAndWorkdir(t *testing.T) {
	f := newFixture(t)
	a := newHookAgent(t, map[string]hookScript{"echo one": {out: "one\n"}})
	f.withAgent(t, a.Server)
	f.createWithHooks(t, 1000, "demo", api.Hooks{Workdir: "~/app", Env: map[string]string{"B": "2", "A": "1"},
		OnCreate: []string{"echo one"}})
	_, _, err := f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, []wire.ExecRequest{{Argv: []string{"/bin/sh", "-c", "echo one"}, User: "dev",
		Dir: "~/app", Env: []string{"A=1", "B=2"}, Hook: "on_create"}}, a.Execs())
}

func TestHooksWithoutEnvSendNone(t *testing.T) {
	f := newFixture(t)
	a := newHookAgent(t, map[string]hookScript{"echo one": {out: "one\n"}})
	f.withAgent(t, a.Server)
	f.createWithHooks(t, 1000, "demo", api.Hooks{OnCreate: []string{"echo one"}})
	_, _, err := f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	execs := a.Execs()
	require.Len(t, execs, 1)
	assert.Empty(t, execs[0].Dir)
	assert.Nil(t, execs[0].Env)
}

func TestStartWithoutHooksClearsCreatePending(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	_, log, err := f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	assert.Empty(t, log)
	assert.False(t, storeRow(t, f, w.ID).CreatePending)
	assert.NotContains(t, f.agent.Requests(), wire.TypeExec)
}

func TestStartHookFailureLeavesRunning(t *testing.T) {
	f := newFixture(t)
	a := newHookAgent(t, map[string]hookScript{"true": {}, "false": {code: 1}})
	f.withAgent(t, a.Server)
	w := f.createWithHooks(t, 1000, "demo", api.Hooks{OnCreate: []string{"true", "false"}, OnStart: []string{"echo two"}})

	got, log, err := f.startLogged(t, 1000, "demo")
	require.EqualError(t, err, "on_create 2/2 failed: exit status 1; workspace is running")
	assert.ErrorIs(t, err, ErrHook)
	var he *HookError
	require.ErrorAs(t, err, &he)
	assert.Equal(t, HookError{Hook: "on_create", Index: 2, Count: 2, Code: 1}, *he)
	assert.Equal(t, "hvm: on_create 1/2: true\nhvm: on_create 2/2: false\n", log)
	assert.Equal(t, "running", got.State)
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateRunning, row.State)
	assert.Empty(t, row.LastError, "the boot itself succeeded")
	assert.True(t, row.CreatePending)
	assert.Equal(t, []string{"on_create", "on_create"}, hooksOf(a.Execs()), "on_start does not run")

	// A second start finds the workspace running; after a stop, the next
	// start runs on_create again.
	_, _, err = f.startLogged(t, 1000, "demo")
	require.ErrorIs(t, err, ErrState)
	_, log, err = f.restart(t, 1000, "demo")
	require.ErrorIs(t, err, ErrHook)
	assert.Equal(t, "hvm: on_create 1/2: true\nhvm: on_create 2/2: false\n", log)
	assert.Len(t, a.Execs(), 4)
}

func TestStartHookOutputWithoutNewline(t *testing.T) {
	f := newFixture(t)
	a := newHookAgent(t, map[string]hookScript{"printf partial": {out: "partial"}, "printf tail": {out: "tail"}})
	f.withAgent(t, a.Server)
	f.createWithHooks(t, 1000, "demo", api.Hooks{OnCreate: []string{"printf partial"}, OnStart: []string{"printf tail"}})
	_, log, err := f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, "hvm: on_create 1/1: printf partial\npartial\nhvm: on_start 1/1: printf tail\ntail", log,
		"a marker starts a line of its own; the last output is kept whole")
}

func TestStartHookInterrupted(t *testing.T) {
	f := newFixture(t)
	a := newHookAgent(t, map[string]hookScript{"sleep 300": {out: "waiting\n", hang: true}})
	f.withAgent(t, a.Server)
	w := f.createWithHooks(t, 1000, "demo", api.Hooks{OnCreate: []string{"sleep 300"}, OnStart: []string{"echo two"}})
	f.r.show = []string{showActive}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		w   api.Workspace
		err error
	}
	done := make(chan result, 1)
	var log lockedBuffer
	logs := captureLog(t)
	go func() {
		got, err := f.m.Start(cctx, 1000, "demo", &log)
		done <- result{got, err}
	}()
	require.Eventually(t, func() bool { return len(a.Execs()) == 1 }, 10*time.Second, 10*time.Millisecond)

	// The lock is held through the hooks.
	_, err := f.m.Stop(ctx, 1000, "demo", 0)
	assert.ErrorIs(t, err, ErrBusy)
	_, err = f.m.Suspend(ctx, 1000, "demo")
	assert.ErrorIs(t, err, ErrBusy)
	_, err = f.m.Exec(ctx, 1000, "demo", wire.ExecRequest{Argv: []string{"true"}})
	assert.ErrorIs(t, err, ErrBusy)
	_, err = f.m.Connect(ctx, 1000, "demo", 22)
	assert.ErrorIs(t, err, ErrBusy)

	cancel()
	var res result
	select {
	case res = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("start did not return after its context was cancelled")
	}
	require.Error(t, res.err)
	assert.Contains(t, res.err.Error(), "on_create 1/1 interrupted")
	assert.ErrorIs(t, res.err, context.Canceled)
	assert.NotErrorIs(t, res.err, ErrHook)
	assert.Equal(t, "hvm: on_create 1/1: sleep 300\nwaiting\n", log.String())
	assert.Contains(t, logs.String(), `msg="start: hook interrupted" workspace=`+w.ID+` err="on_create 1/1 interrupted"`)
	select {
	case cmd := <-a.hung:
		assert.Equal(t, "sleep 300", cmd, "the exec connection was closed")
	case <-time.After(10 * time.Second):
		t.Fatal("the exec connection was not closed")
	}
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateRunning, row.State)
	assert.Empty(t, row.LastError)
	assert.True(t, row.CreatePending, "the next start reruns on_create")
	assert.Equal(t, []string{"on_create"}, hooksOf(a.Execs()))

	a.script("sleep 300", hookScript{})
	_, out, err := f.restart(t, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, "hvm: on_create 1/1: sleep 300\nhvm: on_start 1/1: echo two\n", out)
	assert.False(t, storeRow(t, f, w.ID).CreatePending)
}

func TestStartHookUnreachable(t *testing.T) {
	f := newFixture(t)
	a := newHookAgent(t, nil)
	f.withAgent(t, a.Server)
	w := f.createWithHooks(t, 1000, "demo", api.Hooks{OnStart: []string{"echo two"}})
	a.refuseAfterProbes()
	got, log, err := f.startLogged(t, 1000, "demo")
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "on_start 1/1: guest unreachable: "), err.Error())
	assert.ErrorIs(t, err, ErrGuest)
	assert.NotErrorIs(t, err, ErrHook)
	assert.Equal(t, "hvm: on_start 1/1: echo two\n", log)
	assert.Equal(t, "running", got.State)
	row := storeRow(t, f, w.ID)
	assert.Equal(t, store.StateRunning, row.State)
	assert.Empty(t, row.LastError)
	assert.False(t, row.CreatePending, "an empty on_create still ends the pending state")
}

// A guest failure under a timeout is still a guest failure, not a timeout.
func TestStartHookUnreachableUnderTimeout(t *testing.T) {
	f := newFixture(t)
	a := newHookAgent(t, nil)
	f.withAgent(t, a.Server)
	f.createWithHooks(t, 1000, "demo", api.Hooks{Timeout: "10m", OnStart: []string{"echo two"}})
	a.refuseAfterProbes()
	_, _, err := f.startLogged(t, 1000, "demo")
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "on_start 1/1: guest unreachable: "), err.Error())
	assert.NotContains(t, err.Error(), "timed out")
	assert.ErrorIs(t, err, ErrGuest)
	assert.NotErrorIs(t, err, ErrHook)
}

func TestStartNilLogIsDiscarded(t *testing.T) {
	f := newFixture(t)
	a := newHookAgent(t, map[string]hookScript{"echo one": {out: "one\n"}})
	f.withAgent(t, a.Server)
	f.createWithHooks(t, 1000, "demo", api.Hooks{OnCreate: []string{"echo one"}})
	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo", nil)
	require.NoError(t, err)
	assert.Len(t, a.Execs(), 1)
}

func TestResumeRunsOnlyPendingCreate(t *testing.T) {
	clocksource(t, "tsc\n")
	f := newFixture(t)
	a := newHookAgent(t, map[string]hookScript{"echo one": {out: "one\n"}, "echo two": {out: "two\n"}})
	f.withAgent(t, a.Server)
	w := f.createWithHooks(t, 1000, "demo", api.Hooks{OnCreate: []string{"echo one"}, OnStart: []string{"echo two"}})
	_, _, err := f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	running, err := f.m.Get(ctx, 1000, "demo")
	require.NoError(t, err)

	// create_pending set, as a rebuild interrupted mid-hook would leave it.
	require.NoError(t, f.st.SetCreatePending(ctx, w.ID, true))
	f.suspend(t, running)
	n := len(a.Execs())
	_, log, err := f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, "hvm: on_create 1/1: echo one\none\n", log, "a resume runs no on_start")
	assert.Equal(t, []string{"on_create"}, hooksOf(a.Execs()[n:]))
	assert.False(t, storeRow(t, f, w.ID).CreatePending)

	f.suspend(t, running)
	n = len(a.Execs())
	_, log, err = f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	assert.Empty(t, log)
	assert.Len(t, a.Execs(), n, "nothing runs")
}

func TestSetSecretsRunsHook(t *testing.T) {
	f := newFixture(t)
	a := newHookAgent(t, map[string]hookScript{"reload": {out: "reloaded\n"}, "fail": {out: "no\n", code: 1}})
	f.withAgent(t, a.Server)
	w := f.createWithHooks(t, 1000, "demo", api.Hooks{OnSecrets: []string{"reload"}})

	var log bytes.Buffer
	_, _, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t")}}, &log)
	require.NoError(t, err)
	assert.Empty(t, log.String(), "a stopped workspace runs nothing")
	assert.Empty(t, a.Execs())

	_, _, err = f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	log.Reset()
	got, _, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t2")}}, &log)
	require.NoError(t, err)
	assert.Equal(t, "running", got.State)
	assert.Equal(t, "hvm: on_secrets 1/1: reload\nreloaded\n", log.String())
	assert.Equal(t, []wire.ExecRequest{{Argv: []string{"/bin/sh", "-c", "reload"}, User: "dev", Hook: "on_secrets"}}, a.Execs())

	row := storeRow(t, f, w.ID)
	require.NoError(t, f.st.UpdateSpec(ctx, w.ID, store.SpecUpdate{
		VCPUs: row.VCPUs, MemoryMiB: row.MemoryMiB, DiskGiB: row.DiskGiB, DNS: row.DNS, DefaultUser: row.DefaultUser,
		Hooks: api.Hooks{OnSecrets: []string{"fail"}},
	}))
	log.Reset()
	got, _, err = f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t3")}}, &log)
	require.EqualError(t, err, "on_secrets 1/1 failed: exit status 1; secrets delivered")
	assert.ErrorIs(t, err, ErrHook)
	assert.Equal(t, "running", got.State)
	assert.Equal(t, "hvm: on_secrets 1/1: fail\nno\n", log.String())
	assert.Equal(t, []store.Secret{{Name: "TOKEN", Value: []byte("t3")}}, secretRows(t, f, w.ID))
}

func TestSetSecretsHookUnreachable(t *testing.T) {
	f := newFixture(t)
	a := newHookAgent(t, nil)
	f.withAgent(t, a.Server)
	f.createWithHooks(t, 1000, "demo", api.Hooks{OnSecrets: []string{"reload"}})
	_, _, err := f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	a.refuseAfterProbes()
	// The delivery's Setup is refused too: the hook never runs.
	_, _, err = f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t")}}, io.Discard)
	require.ErrorIs(t, err, ErrGuest)
	assert.True(t, strings.HasPrefix(err.Error(), "secrets stored; delivery failed: "), err.Error())
	assert.Empty(t, a.Execs())
	assert.False(t, errors.Is(err, ErrHook))
}

// setHooks replaces workspace id's hooks with hooks in the store.
func setHooks(t *testing.T, f *fixture, id string, hooks api.Hooks) {
	t.Helper()
	u := SpecUpdateOf(storeRow(t, f, id))
	u.Hooks = hooks
	require.NoError(t, f.st.UpdateSpec(ctx, id, u))
}

// While a delivery or its hook has still to succeed, the same set is not
// unchanged: it is delivered and the hook runs again until both succeed.
func TestSetSecretsRedeliversWhilePending(t *testing.T) {
	f := newFixture(t)
	a := newHookAgent(t, map[string]hookScript{"reload": {}, "fail": {code: 1}})
	f.withAgent(t, a.Server)
	w := f.createWithHooks(t, 1000, "demo", api.Hooks{OnSecrets: []string{"fail"}})
	_, _, err := f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	list := []api.Secret{{Name: "TOKEN", Value: []byte("t1")}}

	_, unchanged, err := f.m.SetSecrets(ctx, 1000, "demo", list, io.Discard)
	require.EqualError(t, err, "on_secrets 1/1 failed: exit status 1; secrets delivered")
	assert.False(t, unchanged)
	assert.True(t, storeRow(t, f, w.ID).SecretsPending)
	setups, execs := len(a.Setups()), len(a.Execs())

	_, unchanged, err = f.m.SetSecrets(ctx, 1000, "demo", list, io.Discard)
	require.EqualError(t, err, "on_secrets 1/1 failed: exit status 1; secrets delivered")
	assert.False(t, unchanged)
	assert.Len(t, a.Setups(), setups+1, "delivered again")
	assert.Len(t, a.Execs(), execs+1, "the hook ran again")
	assert.True(t, storeRow(t, f, w.ID).SecretsPending)

	setHooks(t, f, w.ID, api.Hooks{OnSecrets: []string{"reload"}})
	setups, execs = len(a.Setups()), len(a.Execs())
	_, unchanged, err = f.m.SetSecrets(ctx, 1000, "demo", list, io.Discard)
	require.NoError(t, err)
	assert.False(t, unchanged)
	assert.Len(t, a.Setups(), setups+1, "delivered again")
	got := a.Execs()
	require.Len(t, got, execs+1)
	assert.Equal(t, []string{"/bin/sh", "-c", "reload"}, got[len(got)-1].Argv)
	assert.False(t, storeRow(t, f, w.ID).SecretsPending)

	setups = len(a.Setups())
	_, unchanged, err = f.m.SetSecrets(ctx, 1000, "demo", list, io.Discard)
	require.NoError(t, err)
	assert.True(t, unchanged)
	assert.Len(t, a.Setups(), setups, "no new Setup")
}

// The pending flag outlives a stop and a start: a stopped workspace only
// stores, a start delivers without clearing it, and the next delivery to
// the running workspace whose hook succeeds clears it.
func TestSetSecretsPendingSurvivesStopAndStart(t *testing.T) {
	f := newFixture(t)
	a := newHookAgent(t, map[string]hookScript{"reload": {}, "fail": {code: 1}})
	f.withAgent(t, a.Server)
	w := f.createWithHooks(t, 1000, "demo", api.Hooks{OnSecrets: []string{"fail"}})
	_, _, err := f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	list := []api.Secret{{Name: "TOKEN", Value: []byte("t1")}}
	_, _, err = f.m.SetSecrets(ctx, 1000, "demo", list, io.Discard)
	require.ErrorIs(t, err, ErrHook)
	require.True(t, storeRow(t, f, w.ID).SecretsPending)

	ShortenStopTimings(t, 50*time.Millisecond)
	f.r.show = []string{showExited0}
	_, err = f.m.Stop(ctx, 1000, "demo", 0)
	require.NoError(t, err)
	execs := len(a.Execs())
	_, unchanged, err := f.m.SetSecrets(ctx, 1000, "demo", list, io.Discard)
	require.NoError(t, err)
	assert.False(t, unchanged)
	assert.Len(t, a.Execs(), execs, "a stopped workspace runs nothing")
	assert.True(t, storeRow(t, f, w.ID).SecretsPending)

	setHooks(t, f, w.ID, api.Hooks{OnSecrets: []string{"reload"}})
	setups := len(a.Setups())
	_, _, err = f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	got := a.Setups()
	require.Len(t, got, setups+1, "the start delivered")
	assert.Equal(t, []wire.Secret{{Name: "TOKEN", Value: []byte("t1")}}, got[len(got)-1].Secrets)
	assert.Equal(t, []string{"on_secrets"}, hooksOf(a.Execs()[execs:]), "the start ran the pending on_secrets")
	assert.False(t, storeRow(t, f, w.ID).SecretsPending)

	setups, execs = len(a.Setups()), len(a.Execs())
	_, unchanged, err = f.m.SetSecrets(ctx, 1000, "demo", list, io.Discard)
	require.NoError(t, err)
	assert.True(t, unchanged, "nothing is pending any more")
	assert.Len(t, a.Setups(), setups)
	assert.Len(t, a.Execs(), execs)
}

func TestSetSecretsHookTimesOut(t *testing.T) {
	f := newFixture(t)
	a := newHookAgent(t, map[string]hookScript{"sleep 300": {hang: true}})
	f.withAgent(t, a.Server)
	w := f.createWithHooks(t, 1000, "demo", api.Hooks{Timeout: "1s", OnSecrets: []string{"sleep 300"}})
	_, _, err := f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	_, _, err = f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t1")}}, io.Discard)
	require.EqualError(t, err, "on_secrets 1/1: timed out after 1s; secrets delivered")
	assert.ErrorIs(t, err, ErrHook)
	assert.True(t, storeRow(t, f, w.ID).SecretsPending)
	select {
	case cmd := <-a.hung:
		assert.Equal(t, "sleep 300", cmd, "the exec connection was closed")
	case <-time.After(10 * time.Second):
		t.Fatal("the exec connection was not closed")
	}
}

// createWithDataHooks is createWithHooks for a workspace with a data disk at
// /home, a directory in its image.
func (f *fixture) createWithDataHooks(t *testing.T, owner int, name string, hooks api.Hooks) api.Workspace {
	t.Helper()
	tree := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(tree, "home"), 0o755))
	f.r.tree = tree
	f.r.output("docker image inspect", imageConfig("dev\n"))
	w, err := f.m.Create(ctx, owner, api.CreateSpec{Name: name, Hooks: hooks, Data: &api.DataSpec{Mount: "/home"}}, contextTar(t), io.Discard)
	require.NoError(t, err)
	return w
}

func TestStartRunsDataHookOnceInOrder(t *testing.T) {
	f := newFixture(t)
	a := newHookAgent(t, map[string]hookScript{"c": {}, "d": {out: "seeded\n"}, "s": {}})
	f.withAgent(t, a.Server)
	w := f.createWithDataHooks(t, 1000, "demo", api.Hooks{OnCreate: []string{"c"}, OnDataCreate: []string{"d"}, OnStart: []string{"s"}})
	assert.True(t, w.CreatePending)
	assert.True(t, w.DataCreatePending)

	got, log, err := f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, "hvm: on_create 1/1: c\nhvm: on_data_create 1/1: d\nseeded\nhvm: on_start 1/1: s\n", log)
	assert.Equal(t, []wire.ExecRequest{
		{Argv: []string{"/bin/sh", "-c", "c"}, User: "dev", Hook: "on_create"},
		{Argv: []string{"/bin/sh", "-c", "d"}, User: "dev", Hook: "on_data_create"},
		{Argv: []string{"/bin/sh", "-c", "s"}, User: "dev", Hook: "on_start"},
	}, a.Execs())
	assert.False(t, got.DataCreatePending, "the workspace returned is the row after the hooks")
	row := storeRow(t, f, w.ID)
	assert.False(t, row.CreatePending)
	assert.False(t, row.DataCreatePending)

	n := len(a.Execs())
	_, log, err = f.restart(t, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, "hvm: on_start 1/1: s\n", log, "on_data_create runs once per data disk")
	assert.Equal(t, []string{"on_start"}, hooksOf(a.Execs()[n:]))
	row = storeRow(t, f, w.ID)
	assert.False(t, row.CreatePending)
	assert.False(t, row.DataCreatePending)
}

func TestStartDataHookFailureKeepsPending(t *testing.T) {
	f := newFixture(t)
	a := newHookAgent(t, map[string]hookScript{"c": {}, "d": {code: 1}, "s": {}})
	f.withAgent(t, a.Server)
	w := f.createWithDataHooks(t, 1000, "demo", api.Hooks{OnCreate: []string{"c"}, OnDataCreate: []string{"d"}, OnStart: []string{"s"}})

	got, log, err := f.startLogged(t, 1000, "demo")
	require.EqualError(t, err, "on_data_create 1/1 failed: exit status 1; workspace is running")
	assert.ErrorIs(t, err, ErrHook)
	assert.Equal(t, "hvm: on_create 1/1: c\nhvm: on_data_create 1/1: d\n", log)
	assert.Equal(t, "running", got.State)
	row := storeRow(t, f, w.ID)
	assert.True(t, row.DataCreatePending)
	assert.False(t, row.CreatePending, "on_create finished before on_data_create failed")
	assert.Equal(t, []string{"on_create", "on_data_create"}, hooksOf(a.Execs()), "on_start does not run")

	n := len(a.Execs())
	_, log, err = f.restart(t, 1000, "demo")
	require.ErrorIs(t, err, ErrHook)
	assert.Equal(t, "hvm: on_data_create 1/1: d\n", log)
	assert.Equal(t, []string{"on_data_create"}, hooksOf(a.Execs()[n:]), "on_create is not run again")
	assert.True(t, storeRow(t, f, w.ID).DataCreatePending)
}

func TestStartResumeRunsPendingDataHook(t *testing.T) {
	clocksource(t, "tsc\n")
	f := newFixture(t)
	a := newHookAgent(t, map[string]hookScript{"d": {out: "seeded\n"}, "s": {}})
	f.withAgent(t, a.Server)
	w := f.createWithDataHooks(t, 1000, "demo", api.Hooks{OnDataCreate: []string{"d"}, OnStart: []string{"s"}})
	_, _, err := f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	running, err := f.m.Get(ctx, 1000, "demo")
	require.NoError(t, err)

	require.NoError(t, f.st.SetDataCreatePending(ctx, w.ID, true))
	f.suspend(t, running)
	n := len(a.Execs())
	_, log, err := f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, "hvm: on_data_create 1/1: d\nseeded\n", log, "a resume runs no on_start")
	assert.Equal(t, []string{"on_data_create"}, hooksOf(a.Execs()[n:]))
	assert.False(t, storeRow(t, f, w.ID).DataCreatePending)
}

func TestStartEmptiedDataHookClears(t *testing.T) {
	f := newFixture(t)
	a := newHookAgent(t, map[string]hookScript{"s": {}})
	f.withAgent(t, a.Server)
	w := f.createWithDataHooks(t, 1000, "demo", api.Hooks{OnStart: []string{"s"}})
	require.True(t, w.DataCreatePending)

	_, log, err := f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, "hvm: on_start 1/1: s\n", log)
	assert.Equal(t, []string{"on_start"}, hooksOf(a.Execs()))
	assert.False(t, storeRow(t, f, w.ID).DataCreatePending, "an empty on_data_create still ends the pending state")
}

// createWithSecretsHook is createWithHooks with on_start echo start and
// on_secrets echo sec, its agent a answering both with exit 0.
func (f *fixture) createWithSecretsHook(t *testing.T) (*hookAgent, api.Workspace) {
	t.Helper()
	a := newHookAgent(t, map[string]hookScript{"echo start": {}, "echo sec": {}})
	f.withAgent(t, a.Server)
	w := f.createWithHooks(t, 1000, "demo", api.Hooks{OnStart: []string{"echo start"}, OnSecrets: []string{"echo sec"}})
	return a, w
}

func TestStartRunsPendingOnSecrets(t *testing.T) {
	f := newFixture(t)
	a, w := f.createWithSecretsHook(t)
	require.NoError(t, f.st.SetSecretsPending(ctx, w.ID, true))

	got, log, err := f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, []string{"on_start", "on_secrets"}, hooksOf(a.Execs()))
	assert.Contains(t, log, "hvm: on_secrets 1/1: echo sec")
	assert.False(t, storeRow(t, f, w.ID).SecretsPending)
	assert.Equal(t, "running", got.State)
}

func TestStartKeepsPendingOnSecretsOnFailure(t *testing.T) {
	f := newFixture(t)
	a, w := f.createWithSecretsHook(t)
	a.script("echo sec", hookScript{code: 1})
	require.NoError(t, f.st.SetSecretsPending(ctx, w.ID, true))

	got, _, err := f.startLogged(t, 1000, "demo")
	require.EqualError(t, err, "on_secrets 1/1 failed: exit status 1; workspace is running")
	assert.NotContains(t, err.Error(), "; secrets delivered")
	assert.ErrorIs(t, err, ErrHook)
	assert.Equal(t, "running", got.State)
	row := storeRow(t, f, w.ID)
	assert.True(t, row.SecretsPending)
	assert.Equal(t, store.StateRunning, row.State)
	assert.Empty(t, row.LastError, "the boot itself succeeded")
}

func TestStartSkipsOnSecretsWhenOnStartFails(t *testing.T) {
	f := newFixture(t)
	a, w := f.createWithSecretsHook(t)
	a.script("echo start", hookScript{code: 1})
	require.NoError(t, f.st.SetSecretsPending(ctx, w.ID, true))

	_, _, err := f.startLogged(t, 1000, "demo")
	require.EqualError(t, err, "on_start 1/1 failed: exit status 1; workspace is running")
	assert.Equal(t, []string{"on_start"}, hooksOf(a.Execs()), "on_secrets does not run")
	assert.True(t, storeRow(t, f, w.ID).SecretsPending)
}

func TestStartWithoutFlagSkipsOnSecrets(t *testing.T) {
	f := newFixture(t)
	a, w := f.createWithSecretsHook(t)

	_, log, err := f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, []string{"on_start"}, hooksOf(a.Execs()))
	assert.NotContains(t, log, "on_secrets")
	assert.False(t, storeRow(t, f, w.ID).SecretsPending)
}

func TestResumeRunsPendingOnSecrets(t *testing.T) {
	clocksource(t, "tsc\n")
	f := newFixture(t)
	a, w := f.createWithSecretsHook(t)
	_, _, err := f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	running, err := f.m.Get(ctx, 1000, "demo")
	require.NoError(t, err)

	f.suspend(t, running)
	require.NoError(t, f.st.SetSecretsPending(ctx, w.ID, true))
	n := len(a.Execs())
	_, log, err := f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	assert.Equal(t, "hvm: on_secrets 1/1: echo sec\n", log, "a resume runs no on_start")
	assert.Equal(t, []string{"on_secrets"}, hooksOf(a.Execs()[n:]))
	assert.False(t, storeRow(t, f, w.ID).SecretsPending)
}
