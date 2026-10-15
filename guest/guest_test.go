package guest_test

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/guest"
	"github.com/kenaucly/hvm/guest/guesttest"
)

var ctx = context.Background()

func TestDialHandshakeAndHello(t *testing.T) {
	ports := make(chan uint32, 1)
	execRead := make(chan struct{})
	srv := guesttest.Listen(t, func(port uint32, c net.Conn) {
		ports <- port
		guesttest.Agent(wire.Hello{Protocol: wire.Protocol, Version: "v1"}, func(c net.Conn) {
			defer close(execRead)
			f, err := wire.NewDecoder(c).Read() // the Exec we send below
			assert.NoError(t, err)
			assert.Equal(t, wire.TypeExec, f.Type)
		})(port, c)
	})
	conn, err := guest.Dial(ctx, srv.Socket, os.Getuid(), 1024)
	require.NoError(t, err)
	defer conn.Close()
	h, err := guest.Hello(ctx, conn)
	require.NoError(t, err)
	assert.Equal(t, wire.Hello{Protocol: wire.Protocol, Version: "v1"}, h)
	assert.Equal(t, uint32(1024), <-ports)
	require.NoError(t, wire.NewEncoder(conn).WriteJSON(wire.TypeExec, wire.ExecRequest{Argv: []string{"id"}}))
	select {
	case <-execRead:
	case <-time.After(5 * time.Second):
		t.Fatal("the agent did not receive the exec frame")
	}
}

func TestDialHelloAlreadyBuffered(t *testing.T) {
	srv := rawListen(t, func(c net.Conn) {
		br := bufio.NewReader(c)
		line, _ := br.ReadString('\n')
		assert.Equal(t, "CONNECT 1024\n", line)
		var buf bytes.Buffer
		buf.WriteString("OK 4000\n")
		_ = wire.NewEncoder(&buf).WriteJSON(wire.TypeHello, wire.Hello{Protocol: wire.Protocol, Version: "x"})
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

func TestDialRejectsBadReply(t *testing.T) {
	for _, reply := range []string{"OK\n", "OK 12x\n", "NO 4000\n", "OK 4000"} {
		t.Run(reply, func(t *testing.T) {
			srv := rawListen(t, func(c net.Conn) {
				_, _ = bufio.NewReader(c).ReadString('\n')
				_, _ = io.WriteString(c, reply)
			})
			_, err := guest.Dial(ctx, srv, os.Getuid(), 1024)
			assert.ErrorIs(t, err, guest.ErrRefused)
		})
	}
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

func TestDialCancelledContext(t *testing.T) {
	srv := rawListen(t, func(c net.Conn) { <-peerClosed(c) }) // never answers CONNECT
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	_, err := guest.Dial(cctx, srv, os.Getuid(), 1024)
	assert.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "vsock: ")
	assert.Less(t, time.Since(start), time.Second)
}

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

func TestDialRejectsWrongOwner(t *testing.T) {
	srv := guesttest.Refusing(t)
	_, err := guest.Dial(ctx, srv.Socket, os.Getuid()+1, 1024)
	assert.ErrorContains(t, err, "owned by uid")
	assert.Equal(t, 0, srv.Connections(), "no connection before the owner check")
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
	srv := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: 1, Version: "v1"}, nil))
	err := guest.Probe(ctx, srv.Socket, os.Getuid())
	assert.ErrorIs(t, err, guest.ErrProtocol)
	assert.EqualError(t, err, "protocol 1 not supported; run hvm rebuild")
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

func TestHelloCancelledContext(t *testing.T) {
	srv := guesttest.Listen(t, func(_ uint32, c net.Conn) { <-peerClosed(c) }) // OK sent, no Hello
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	conn, err := guest.Dial(cctx, srv.Socket, os.Getuid(), 1024)
	require.NoError(t, err)
	defer conn.Close()
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	_, err = guest.Hello(cctx, conn)
	assert.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "hello: ")
	assert.Less(t, time.Since(start), time.Second)
}

func TestHelloWrongFrame(t *testing.T) {
	srv := guesttest.Listen(t, func(_ uint32, c net.Conn) {
		_ = wire.NewEncoder(c).Write(wire.Frame{Type: wire.TypeStdout, Payload: []byte("hi")})
		<-peerClosed(c)
	})
	err := guest.Probe(ctx, srv.Socket, os.Getuid())
	assert.EqualError(t, err, "hello: expected hello, got stdout")
}

func TestHelloBadJSON(t *testing.T) {
	srv := guesttest.Listen(t, func(_ uint32, c net.Conn) {
		_ = wire.NewEncoder(c).Write(wire.Frame{Type: wire.TypeHello, Payload: []byte("{")})
		<-peerClosed(c)
	})
	err := guest.Probe(ctx, srv.Socket, os.Getuid())
	assert.ErrorContains(t, err, "hello: ")
	assert.NotErrorIs(t, err, guest.ErrProtocol)
}

func TestProbeClosesConnection(t *testing.T) {
	closed := make(chan struct{})
	srv := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, func(c net.Conn) { <-peerClosed(c); close(closed) }))
	require.NoError(t, guest.Probe(ctx, srv.Socket, os.Getuid()))
	assert.Equal(t, 1, srv.Connections())
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("the agent side was not closed")
	}
}

func TestConnectAnswers(t *testing.T) {
	for name, tc := range map[string]struct {
		reply func(enc *wire.Encoder)
		check func(t *testing.T, err error)
	}{
		"connected": {func(enc *wire.Encoder) { enc.Write(wire.Frame{Type: wire.TypeConnected}) }, func(t *testing.T, err error) { assert.NoError(t, err) }},
		"refused": {func(enc *wire.Encoder) {
			enc.WriteJSON(wire.TypeError, wire.Error{Message: "connect 127.0.0.1:22: connection refused"})
		}, func(t *testing.T, err error) {
			var ce *guest.ConnectError
			require.ErrorAs(t, err, &ce)
			assert.EqualError(t, err, "connect 127.0.0.1:22: connection refused")
		}},
		"other frame": {func(enc *wire.Encoder) { enc.Write(wire.Frame{Type: wire.TypeStdout, Payload: []byte("x")}) }, func(t *testing.T, err error) { assert.EqualError(t, err, "connect: expected connected, got stdout") }},
		"closed":      {func(enc *wire.Encoder) {}, func(t *testing.T, err error) { assert.ErrorIs(t, err, io.EOF) }},
	} {
		t.Run(name, func(t *testing.T) {
			srv := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, func(c net.Conn) {
				f, err := wire.NewDecoder(c).Read()
				require.NoError(t, err)
				assert.Equal(t, wire.TypeConnect, f.Type)
				assert.JSONEq(t, `{"port":22}`, string(f.Payload))
				tc.reply(wire.NewEncoder(c))
			}))
			conn, err := guest.Dial(ctx, srv.Socket, os.Getuid(), wire.Port)
			require.NoError(t, err)
			defer conn.Close()
			_, err = guest.Hello(ctx, conn)
			require.NoError(t, err)
			tc.check(t, guest.Connect(ctx, conn, 22))
		})
	}
}

func TestProbeConnect(t *testing.T) {
	srv := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, guesttest.HoldOpen))
	assert.NoError(t, guest.ProbeConnect(ctx, srv.Socket, os.Getuid(), 22))
	silent := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, nil))
	cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	err := guest.ProbeConnect(cctx, silent.Socket, os.Getuid(), 22)
	assert.Error(t, err, "a peer that never answers is bounded by ctx")
}

func TestSetupDoneAndError(t *testing.T) {
	hello := wire.Hello{Protocol: wire.Protocol}
	mounts := []wire.Mount{{Label: "hvm-data", Path: "/home"}}
	req := wire.Setup{
		Mounts:  mounts,
		Secrets: []wire.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}},
		User:    "dev",
	}
	srv := guesttest.Mounting(t, hello)
	require.NoError(t, guest.Setup(ctx, srv.Socket, os.Getuid(), req))
	assert.Equal(t, []wire.Setup{req}, srv.Setups(), "the agent sees the whole request")
	assert.Equal(t, mounts, srv.Mounts())
	require.NoError(t, guest.Setup(ctx, srv.Socket, os.Getuid(), wire.Setup{}))
	assert.Equal(t, []wire.Setup{req, {}}, srv.Setups(), "every request, in order")
	assert.Equal(t, mounts, srv.Mounts(), "the mounts of every request, flattened")

	failing := guesttest.FailingSetup(t, hello, "mount /home: no such device")
	err := guest.Setup(ctx, failing.Socket, os.Getuid(), req)
	var se *guest.SetupError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, "mount /home: no such device", se.Message)
	assert.EqualError(t, err, "mount /home: no such device")
	assert.Equal(t, mounts, failing.Mounts())

	old := guesttest.Mounting(t, wire.Hello{Protocol: 2})
	err = guest.Setup(ctx, old.Socket, os.Getuid(), req)
	assert.ErrorIs(t, err, guest.ErrProtocol)
	assert.ErrorContains(t, err, "protocol 2 not supported; run hvm rebuild")
	assert.Empty(t, old.Setups(), "no Setup goes to an agent of another protocol")
}

func TestSetupUnexpectedAnswer(t *testing.T) {
	srv := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, func(c net.Conn) {
		if _, err := wire.NewDecoder(c).Read(); err != nil {
			return
		}
		_ = wire.NewEncoder(c).Write(wire.Frame{Type: wire.TypeConnected})
		<-peerClosed(c)
	}))
	err := guest.Setup(ctx, srv.Socket, os.Getuid(), wire.Setup{})
	assert.EqualError(t, err, "setup: expected done, got connected")
}

func TestSetupBoundedByContext(t *testing.T) {
	silent := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, nil))
	cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := guest.Setup(cctx, silent.Socket, os.Getuid(), wire.Setup{})
	assert.ErrorContains(t, err, "setup: ", "a peer that never answers is bounded by ctx")
	assert.Less(t, time.Since(start), 2*time.Second)
}

func TestHoldOpenAnswersSetup(t *testing.T) {
	srv := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, guesttest.HoldOpen))
	assert.NoError(t, guest.Setup(ctx, srv.Socket, os.Getuid(), wire.Setup{Mounts: []wire.Mount{{Label: "hvm-data", Path: "/home"}}}))
}

func TestFreezeAndThawExchange(t *testing.T) {
	hello := wire.Hello{Protocol: wire.Protocol}
	srv := guesttest.Mounting(t, hello)
	require.NoError(t, guest.Freeze(ctx, srv.Socket, os.Getuid(), wire.Freeze{Paths: []string{"/home"}}))
	require.NoError(t, guest.Thaw(ctx, srv.Socket, os.Getuid(), wire.Thaw{Paths: []string{"/home"}}))
	assert.Equal(t, []wire.Type{wire.TypeFreeze, wire.TypeThaw}, srv.Requests())
	assert.Equal(t, []wire.Freeze{{Paths: []string{"/home"}}}, srv.Freezes())

	require.NoError(t, guest.Setup(ctx, srv.Socket, os.Getuid(), wire.Setup{}))
	require.NoError(t, guest.Freeze(ctx, srv.Socket, os.Getuid(), wire.Freeze{}))
	assert.Equal(t, []wire.Type{wire.TypeFreeze, wire.TypeThaw, wire.TypeSetup, wire.TypeFreeze}, srv.Requests(), "every request, in order")
	assert.Equal(t, []wire.Freeze{{Paths: []string{"/home"}}, {}}, srv.Freezes())
	assert.Equal(t, []wire.Setup{{}}, srv.Setups())

	held := guesttest.Listen(t, guesttest.Agent(hello, guesttest.HoldOpen))
	assert.NoError(t, guest.Freeze(ctx, held.Socket, os.Getuid(), wire.Freeze{Paths: []string{"/home"}}))
	assert.NoError(t, guest.Thaw(ctx, held.Socket, os.Getuid(), wire.Thaw{Paths: []string{"/home"}}))
}

func TestFreezeErrorReply(t *testing.T) {
	hello := wire.Hello{Protocol: wire.Protocol}
	srv := guesttest.FailingFreeze(t, hello, "freeze /home: busy")
	err := guest.Freeze(ctx, srv.Socket, os.Getuid(), wire.Freeze{Paths: []string{"/home"}})
	var fe *guest.FreezeError
	require.ErrorAs(t, err, &fe)
	assert.Equal(t, "freeze /home: busy", fe.Message)
	assert.EqualError(t, err, "freeze /home: busy")
	assert.NoError(t, guest.Thaw(ctx, srv.Socket, os.Getuid(), wire.Thaw{Paths: []string{"/home"}}), "only the Freeze fails")
	assert.NoError(t, guest.Setup(ctx, srv.Socket, os.Getuid(), wire.Setup{}))
	assert.Equal(t, []wire.Type{wire.TypeFreeze, wire.TypeThaw, wire.TypeSetup}, srv.Requests())
	assert.Equal(t, []wire.Freeze{{Paths: []string{"/home"}}}, srv.Freezes())

	srv = guesttest.FailingThaw(t, hello, "thaw /home: invalid")
	assert.NoError(t, guest.Freeze(ctx, srv.Socket, os.Getuid(), wire.Freeze{Paths: []string{"/home"}}), "only the Thaw fails")
	err = guest.Thaw(ctx, srv.Socket, os.Getuid(), wire.Thaw{Paths: []string{"/home"}})
	var te *guest.ThawError
	require.ErrorAs(t, err, &te)
	assert.Equal(t, "thaw /home: invalid", te.Message)
	assert.EqualError(t, err, "thaw /home: invalid")
}

func TestThawProtocolMismatch(t *testing.T) {
	old := guesttest.Mounting(t, wire.Hello{Protocol: 4})
	err := guest.Thaw(ctx, old.Socket, os.Getuid(), wire.Thaw{Paths: []string{"/home"}})
	assert.ErrorIs(t, err, guest.ErrProtocol)
	assert.ErrorContains(t, err, "protocol 4 not supported; run hvm rebuild")
	err = guest.Freeze(ctx, old.Socket, os.Getuid(), wire.Freeze{Paths: []string{"/home"}})
	assert.ErrorIs(t, err, guest.ErrProtocol)
	assert.Empty(t, old.Requests(), "nothing goes to an agent of another protocol")
}

func TestFreezeUnexpectedAnswer(t *testing.T) {
	srv := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, func(c net.Conn) {
		if _, err := wire.NewDecoder(c).Read(); err != nil {
			return
		}
		_ = wire.NewEncoder(c).Write(wire.Frame{Type: wire.TypeConnected})
		<-peerClosed(c)
	}))
	err := guest.Freeze(ctx, srv.Socket, os.Getuid(), wire.Freeze{})
	assert.EqualError(t, err, "freeze: expected done, got connected")
	err = guest.Thaw(ctx, srv.Socket, os.Getuid(), wire.Thaw{})
	assert.EqualError(t, err, "thaw: expected done, got connected")
}

func TestFreezeBoundedByContext(t *testing.T) {
	silent := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, nil))
	cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := guest.Freeze(cctx, silent.Socket, os.Getuid(), wire.Freeze{})
	assert.ErrorContains(t, err, "freeze: ", "a peer that never answers is bounded by ctx")
	assert.Less(t, time.Since(start), 2*time.Second)
}

// peerClosed returns a channel closed once a Read on c fails (the peer closed it); it discards what it reads.
func peerClosed(c net.Conn) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(io.Discard, c)
	}()
	return done
}

// rawListen starts a Unix listener under t.TempDir() that runs h on each accepted connection with no CONNECT handshake, and returns its path.
func rawListen(t *testing.T, h func(c net.Conn)) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v.sock")
	ln, err := net.Listen("unix", path)
	require.NoError(t, err)
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		conns []net.Conn
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer c.Close()
				h(c)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	return path
}
