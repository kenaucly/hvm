package manager_test

import (
	"io"
	"net"
	"strings"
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
	_, err := f.m.Exec(ctx, 1000, "demo", wire.ExecRequest{Argv: []string{"echo", strings.Repeat("x", 70<<10)}})
	assert.ErrorIs(t, err, ErrInvalid)
	assert.EqualError(t, err, "invalid request: exec: request over 65536 bytes")
	assert.Equal(t, before, f.agent.Connections(), "not dialed")
}

func TestExecReturnsGuestStream(t *testing.T) {
	f := newFixture(t)
	got := make(chan wire.ExecRequest, 1)
	f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: 1}, func(c net.Conn) {
		dec, enc := wire.NewDecoder(c), wire.NewEncoder(c)
		fr, err := dec.Read()
		if err != nil {
			return // Start's readiness probe: Hello, then close
		}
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
	f := newFixture(t)
	f.running(t, 1000, "demo")
	f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: 2}, nil))) // swap after start
	_, err := f.m.Exec(ctx, 1000, "demo", wire.ExecRequest{Argv: []string{"id"}})
	assert.ErrorIs(t, err, ErrGuest)
	assert.ErrorIs(t, err, guest.ErrProtocol)
	assert.ErrorContains(t, err, "protocol 2 not supported")
}

func TestStopProceedsDuringExec(t *testing.T) {
	f := newFixture(t)
	ShortenStopTimings(t, 50*time.Millisecond)
	f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: 1}, func(c net.Conn) { _, _ = io.Copy(io.Discard, c) }))) // a session that never ends
	f.running(t, 1000, "demo")
	stream, err := f.m.Exec(ctx, 1000, "demo", wire.ExecRequest{Argv: []string{"sleep", "300"}})
	require.NoError(t, err)
	defer stream.Close()
	f.r.show = []string{showExited0}
	w, err := f.m.Stop(ctx, 1000, "demo", 0)
	require.NoError(t, err)
	assert.Equal(t, "stopped", w.State)
}
