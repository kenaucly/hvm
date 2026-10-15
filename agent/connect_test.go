package agent_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// listen returns a loopback listener that serves each accepted connection
// with handle, and its port. The listener closes when t ends.
func listen(t *testing.T, handle func(net.Conn)) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go handle(c)
		}
	}()
	return l.Addr().(*net.TCPAddr).Port
}

// echoListener returns the port of a loopback listener whose accepted
// connections echo bytes back.
func echoListener(t *testing.T) int {
	t.Helper()
	return listen(t, func(c net.Conn) {
		defer c.Close()
		_, _ = io.Copy(c, c)
	})
}

// closedPort returns a loopback port nothing listens on: it listens, notes
// the port and closes.
func closedPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())
	return port
}

// expectEOF fails the test unless conn reads EOF within a second. A
// net.Pipe whose far end has already closed fails SetReadDeadline with
// io.ErrClosedPipe, which is that same end.
func expectEOF(t *testing.T, conn net.Conn) {
	t.Helper()
	err := conn.SetReadDeadline(time.Now().Add(time.Second))
	if errors.Is(err, io.ErrClosedPipe) {
		return
	}
	require.NoError(t, err)
	_, err = io.ReadAll(conn)
	assert.NoError(t, err, "the host end did not read EOF")
}

func TestServeConnectRelaysBytes(t *testing.T) {
	port := echoListener(t)
	r := newFakeRunner()
	conn, enc, dec, done := session(t, r)
	require.NoError(t, enc.WriteJSON(wire.TypeConnect, wire.Connect{Port: port}))
	f := readFrame(t, dec)
	require.Equal(t, wire.TypeConnected, f.Type, "payload %q", f.Payload)
	assert.Empty(t, f.Payload)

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
	got := make(chan byte, 1)
	port := listen(t, func(c net.Conn) {
		b := make([]byte, 1)
		if _, err := io.ReadFull(c, b); err == nil {
			got <- b[0]
		}
		c.Close()
	})
	conn, enc, dec, done := session(t, newFakeRunner())
	require.NoError(t, enc.WriteJSON(wire.TypeConnect, wire.Connect{Port: port}))
	require.Equal(t, wire.TypeConnected, readFrame(t, dec).Type)

	_, err := conn.Write([]byte("x"))
	require.NoError(t, err)
	expectEOF(t, conn)
	assert.Equal(t, byte('x'), <-got)
	assert.NoError(t, waitDone(t, done))
}

func TestServeConnectRefusedIsError(t *testing.T) {
	port := closedPort(t)
	_, enc, dec, done := session(t, newFakeRunner())
	require.NoError(t, enc.WriteJSON(wire.TypeConnect, wire.Connect{Port: port}))
	expectError(t, dec, fmt.Sprintf("connect 127.0.0.1:%d: connection refused", port))
	assert.NoError(t, waitDone(t, done))
}

func TestServeConnectBadPort(t *testing.T) {
	for _, port := range []int{0, -1, 65536, 70000} {
		_, enc, dec, done := session(t, newFakeRunner())
		require.NoError(t, enc.WriteJSON(wire.TypeConnect, wire.Connect{Port: port}))
		expectError(t, dec, "port must be 1 to 65535")
		assert.NoError(t, waitDone(t, done))
	}
}

func TestServeConnectBadPayloadIsError(t *testing.T) {
	r := newFakeRunner()
	_, enc, dec, done := session(t, r)
	require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeConnect, Payload: []byte("{")}))

	f := readFrame(t, dec)
	require.Equal(t, wire.TypeError, f.Type)
	var e wire.Error
	require.NoError(t, f.Unmarshal(&e))
	assert.Contains(t, e.Message, "bad connect request: ")
	assert.Error(t, waitDone(t, done))
	assert.False(t, r.wasStarted())
}

func TestServeConnectCancelCloses(t *testing.T) {
	port := echoListener(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, enc, dec, done := sessionContext(t, ctx, newFakeRunner())
	require.NoError(t, enc.WriteJSON(wire.TypeConnect, wire.Connect{Port: port}))
	require.Equal(t, wire.TypeConnected, readFrame(t, dec).Type)
	_, err := conn.Write([]byte("ping"))
	require.NoError(t, err)
	buf := make([]byte, 4)
	_, err = io.ReadFull(conn, buf)
	require.NoError(t, err)

	cancel()
	expectEOF(t, conn)
	assert.ErrorIs(t, waitDone(t, done), context.Canceled)
}
