package manager_test

import (
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/guest"
	"github.com/kenaucly/hvm/guest/guesttest"
	. "github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// idReq is a valid exec request.
var idReq = wire.ExecRequest{Argv: []string{"id"}}

// capped returns a fixture whose owners may have n sessions open at once and
// whose agent holds every session open.
func capped(t *testing.T, n int) *fixture {
	t.Helper()
	f := newFixture(t)
	f.m = New(f.cfgWith(func(c *Config) { c.Quota.Sessions = n }), f.st)
	f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, guesttest.HoldOpen)))
	return f
}

func TestExecOnStoppedIsErrState(t *testing.T) {
	f := newFixture(t)
	f.create(t, 1000, "demo")
	_, err := f.m.Exec(ctx, 1000, "demo", wire.ExecRequest{Argv: []string{"id"}})
	assert.ErrorIs(t, err, ErrState)
	assert.ErrorContains(t, err, "workspace is stopped")
	assert.Equal(t, 0, f.agent.Connections(), "not dialed")
}

func TestExecUnknownWorkspace(t *testing.T) {
	f := newFixture(t)
	_, err := f.m.Exec(ctx, 1000, "ghost", wire.ExecRequest{Argv: []string{"id"}})
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.Equal(t, 0, f.agent.Connections(), "not dialed")
}

func TestExecRejectsEmptyArgv(t *testing.T) {
	f := newFixture(t)
	f.running(t, 1000, "demo")
	before := f.agent.Connections() // Start's readiness probes
	_, err := f.m.Exec(ctx, 1000, "demo", wire.ExecRequest{})
	assert.ErrorIs(t, err, ErrInvalid)
	assert.ErrorContains(t, err, "exec: argv must not be empty")
	assert.Equal(t, before, f.agent.Connections(), "not dialed")
}

func TestExecRejectsOversizedRequest(t *testing.T) {
	f := newFixture(t)
	f.running(t, 1000, "demo")
	before := f.agent.Connections() // Start's readiness probes
	_, err := f.m.Exec(ctx, 1000, "demo", wire.ExecRequest{Argv: []string{"echo", strings.Repeat("x", 2<<20)}})
	assert.ErrorIs(t, err, ErrInvalid)
	assert.EqualError(t, err, "invalid request: exec: request over 2097152 bytes")
	assert.Equal(t, before, f.agent.Connections(), "not dialed")
}

func TestExecReturnsGuestStream(t *testing.T) {
	f := newFixture(t)
	got := make(chan wire.ExecRequest, 1)
	f.running(t, 1000, "demo")
	f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, func(c net.Conn) {
		dec, enc := wire.NewDecoder(c), wire.NewEncoder(c)
		fr, err := dec.Read()
		if err != nil {
			return
		}
		var req wire.ExecRequest
		_ = fr.Unmarshal(&req)
		got <- req
		in, _ := dec.Read() // Stdin "ping"
		_ = enc.Write(wire.Frame{Type: wire.TypeStdout, Payload: append([]byte("pong:"), in.Payload...)})
		_ = enc.WriteJSON(wire.TypeExit, wire.Exit{Code: 4})
	})))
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

func TestExecFillsDefaultUser(t *testing.T) {
	f := newFixture(t)
	f.r.output("docker image inspect", imageConfig("vscode\n"))
	got := make(chan wire.ExecRequest, 2)
	f.running(t, 1000, "demo")
	f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, func(c net.Conn) {
		fr, err := wire.NewDecoder(c).Read()
		if err != nil {
			return
		}
		var req wire.ExecRequest
		_ = fr.Unmarshal(&req)
		got <- req
	})))
	s, err := f.m.Exec(ctx, 1000, "demo", wire.ExecRequest{Argv: []string{"id"}})
	require.NoError(t, err)
	s.Close()
	assert.Equal(t, "vscode", (<-got).User)
	s, err = f.m.Exec(ctx, 1000, "demo", wire.ExecRequest{Argv: []string{"id"}, User: "nobody"})
	require.NoError(t, err)
	s.Close()
	assert.Equal(t, "nobody", (<-got).User, "a given user is left alone")
}

// TestExecRefusesProtocolSeven pins the refusal of the agent the phase
// before this one baked: the message carries the number it announced.
func TestExecRefusesProtocolSeven(t *testing.T) {
	f := newFixture(t)
	f.running(t, 1000, "demo")
	f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: 7}, nil))) // swap after start
	_, err := f.m.Exec(ctx, 1000, "demo", wire.ExecRequest{Argv: []string{"id"}})
	assert.ErrorIs(t, err, guest.ErrProtocol)
	assert.ErrorContains(t, err, "protocol 7 not supported; run hvm rebuild")
}

func TestExecProtocolMismatchIsErrGuest(t *testing.T) {
	f := newFixture(t)
	f.running(t, 1000, "demo")
	f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: 1}, nil))) // swap after start
	_, err := f.m.Exec(ctx, 1000, "demo", wire.ExecRequest{Argv: []string{"id"}})
	assert.ErrorIs(t, err, ErrGuest)
	assert.ErrorIs(t, err, guest.ErrProtocol)
	assert.ErrorContains(t, err, "protocol 1 not supported")
}

func TestStopProceedsDuringExec(t *testing.T) {
	f := newFixture(t)
	ShortenStopTimings(t, 50*time.Millisecond)
	f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, guesttest.HoldOpen))) // a session that never ends
	f.running(t, 1000, "demo")
	stream, err := f.m.Exec(ctx, 1000, "demo", wire.ExecRequest{Argv: []string{"sleep", "300"}})
	require.NoError(t, err)
	defer stream.Close()
	f.r.show = []string{showExited0}
	w, err := f.m.Stop(ctx, 1000, "demo", 0)
	require.NoError(t, err)
	assert.Equal(t, "stopped", w.State)
}

func TestExecCapRefusesThe33rd(t *testing.T) {
	f := capped(t, 32)
	f.running(t, 1000, "demo")
	var open []io.ReadWriteCloser
	t.Cleanup(func() {
		for _, s := range open {
			_ = s.Close()
		}
	})
	for i := 0; i < 32; i++ {
		s, err := f.m.Exec(ctx, 1000, "demo", idReq)
		require.NoError(t, err, "exec %d", i+1)
		open = append(open, s)
	}
	before := f.agent.Connections()
	_, err := f.m.Exec(ctx, 1000, "demo", idReq)
	assert.ErrorIs(t, err, ErrQuota)
	assert.EqualError(t, err, "quota exceeded: sessions: 32 open")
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
	f.running(t, 1000, "a")
	f.running(t, 1000, "b")
	f.running(t, 1001, "c")
	var open []io.ReadWriteCloser
	t.Cleanup(func() {
		for _, s := range open {
			_ = s.Close()
		}
	})
	for _, name := range []string{"a", "b"} {
		s, err := f.m.Exec(ctx, 1000, name, idReq)
		require.NoError(t, err, name)
		open = append(open, s)
	}
	for _, name := range []string{"a", "b"} {
		_, err := f.m.Exec(ctx, 1000, name, idReq)
		assert.ErrorIs(t, err, ErrQuota, name)
		assert.EqualError(t, err, "quota exceeded: sessions: 2 open", name)
	}
	s, err := f.m.Exec(ctx, 1001, "c", idReq) // owner 1000's count is not 1001's
	require.NoError(t, err)
	open = append(open, s)
}

func TestExecStreamCloseTwiceReleasesOnce(t *testing.T) {
	// With a cap of 2 and another stream held open, a double release would
	// bring the count to 0 and let two more execs in; a single one lets one.
	f := capped(t, 2)
	f.running(t, 1000, "demo")
	s, err := f.m.Exec(ctx, 1000, "demo", idReq)
	require.NoError(t, err)
	other, err := f.m.Exec(ctx, 1000, "demo", idReq)
	require.NoError(t, err)
	t.Cleanup(func() { _ = other.Close() })
	require.NoError(t, s.Close())
	assert.NoError(t, s.Close())
	s2, err := f.m.Exec(ctx, 1000, "demo", idReq) // s's slot is free again
	require.NoError(t, err)
	t.Cleanup(func() { _ = s2.Close() })
	_, err = f.m.Exec(ctx, 1000, "demo", idReq) // and it was given back once
	assert.ErrorIs(t, err, ErrQuota)
	assert.ErrorContains(t, err, "quota exceeded: sessions: 2 open")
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
	_ = s.Close()
}

func TestExecZeroCapIsUnlimited(t *testing.T) {
	f := newFixture(t)
	f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, guesttest.HoldOpen)))
	f.running(t, 1000, "demo")
	var open []io.ReadWriteCloser
	t.Cleanup(func() {
		for _, s := range open {
			_ = s.Close()
		}
	})
	for i := 0; i < 33; i++ {
		s, err := f.m.Exec(ctx, 1000, "demo", idReq)
		require.NoError(t, err, "exec %d", i+1)
		open = append(open, s)
	}
}

func TestExecDuringStartIsStarting(t *testing.T) {
	f := newFixture(t)
	ShortenAgentTimeout(t, 3*time.Second)
	var probes atomic.Int32
	late := guesttest.Listen(t, func(port uint32, c net.Conn) {
		if probes.Add(1) < 4 { // refuse the first three probes: the start lasts well over half a second
			_ = c.Close()
			return
		}
		guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, guesttest.HoldOpen)(port, c)
	})
	f.withAgent(t, late)
	f.create(t, 1000, "demo")
	f.r.show = []string{showActive}
	done := make(chan error, 1)
	go func() { _, err := f.m.Start(ctx, 1000, "demo", io.Discard); done <- err }()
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

func TestExecConcurrentOpensDoNotCollide(t *testing.T) {
	f := capped(t, 0)
	f.running(t, 1000, "demo")
	const n = 32
	streams := make([]io.ReadWriteCloser, n)
	errs := make([]error, n)
	t.Cleanup(func() {
		for _, s := range streams {
			if s != nil {
				_ = s.Close()
			}
		}
	})
	gate := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate // release every exec at once so they race for the state check
			streams[i], errs[i] = f.m.Exec(ctx, 1000, "demo", idReq)
		}()
	}
	close(gate)
	wg.Wait()
	for i, err := range errs {
		require.NoError(t, err, "exec %d", i+1)
	}
}

func TestExecRefusesSuspended(t *testing.T) {
	f := newFixture(t)
	f.suspended(t, 1000, "demo")
	before := f.agent.Connections()
	_, err := f.m.Exec(ctx, 1000, "demo", idReq)
	assert.ErrorIs(t, err, ErrState)
	assert.EqualError(t, err, "wrong workspace state: workspace is suspended")
	assert.Equal(t, before, f.agent.Connections(), "not dialed")
}
