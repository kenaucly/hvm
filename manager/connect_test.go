package manager_test

import (
	"bytes"
	"io"
	"net"
	"testing"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/guest/guesttest"
	. "github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConnectRefusesOtherPorts(t *testing.T) {
	f := newFixture(t)
	f.running(t, 1000, "demo")
	before := f.agent.Connections()
	_, err := f.m.Connect(ctx, 1000, "demo", 23)
	assert.ErrorIs(t, err, ErrPort)
	assert.EqualError(t, err, "port 22 only")
	assert.Equal(t, before, f.agent.Connections(), "not dialed")
}

func TestConnectRelaysBytes(t *testing.T) {
	f := newFixture(t)
	f.running(t, 1000, "demo")
	f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, func(c net.Conn) {
		fr, _ := wire.NewDecoder(c).Read()
		assert.Equal(t, wire.TypeConnect, fr.Type)
		wire.NewEncoder(c).Write(wire.Frame{Type: wire.TypeConnected})
		b := make([]byte, 4)
		io.ReadFull(c, b)
		c.Write(bytes.ToUpper(b))
	})))
	s, err := f.m.Connect(ctx, 1000, "demo", 22)
	require.NoError(t, err)
	defer s.Close()
	_, err = s.Write([]byte("ping"))
	require.NoError(t, err)
	b := make([]byte, 4)
	_, err = io.ReadFull(s, b)
	require.NoError(t, err)
	assert.Equal(t, "PING", string(b))
}

func TestConnectErrorsAreErrGuestAndReleaseTheSlot(t *testing.T) {
	for name, serve := range map[string]func(c net.Conn){
		"refused": func(c net.Conn) {
			wire.NewDecoder(c).Read()
			wire.NewEncoder(c).WriteJSON(wire.TypeError, wire.Error{Message: "connect 127.0.0.1:22: connection refused"})
		},
		"wrong frame": func(c net.Conn) {
			wire.NewDecoder(c).Read()
			wire.NewEncoder(c).Write(wire.Frame{Type: wire.TypeStdout})
		},
		"closed": func(c net.Conn) { wire.NewDecoder(c).Read() },
	} {
		t.Run(name, func(t *testing.T) {
			f := capped(t, 1)
			f.running(t, 1000, "demo")
			good := f.agent
			f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, serve)))
			_, err := f.m.Connect(ctx, 1000, "demo", 22)
			require.ErrorIs(t, err, ErrGuest)
			if name == "refused" {
				assert.EqualError(t, err, "guest unreachable: connect 127.0.0.1:22: connection refused")
			}
			f.withAgent(t, good)
			s, err := f.m.Connect(ctx, 1000, "demo", 22)
			require.NoError(t, err, "the slot was released")
			s.Close()
		})
	}
}

func TestConnectStateAndNotFound(t *testing.T) {
	f := newFixture(t)
	f.create(t, 1000, "demo")
	_, err := f.m.Connect(ctx, 1000, "demo", 22)
	assert.ErrorIs(t, err, ErrState)
	_, err = f.m.Connect(ctx, 1000, "ghost", 22)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestSessionCapCountsConnectAndExecTogether(t *testing.T) {
	f := capped(t, 2)
	f.running(t, 1000, "demo")
	e, err := f.m.Exec(ctx, 1000, "demo", idReq)
	require.NoError(t, err)
	defer e.Close()
	c, err := f.m.Connect(ctx, 1000, "demo", 22)
	require.NoError(t, err)
	defer c.Close()
	_, err = f.m.Connect(ctx, 1000, "demo", 22)
	assert.EqualError(t, err, "quota exceeded: sessions: 2 open")
	_, err = f.m.Exec(ctx, 1000, "demo", idReq)
	assert.EqualError(t, err, "quota exceeded: sessions: 2 open")
}

func TestConnectRefusesSuspended(t *testing.T) {
	f := newFixture(t)
	f.suspended(t, 1000, "demo")
	before := f.agent.Connections()
	_, err := f.m.Connect(ctx, 1000, "demo", 22)
	assert.ErrorIs(t, err, ErrState)
	assert.EqualError(t, err, "wrong workspace state: workspace is suspended")
	assert.Equal(t, before, f.agent.Connections(), "not dialed")
}
