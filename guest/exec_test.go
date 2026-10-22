package guest_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/guest"
	"github.com/kenaucly/hvm/guest/guesttest"
)

// execReq is the request the Exec tests send.
var execReq = wire.ExecRequest{Argv: []string{"/bin/sh", "-c", "make"}, User: "dev", Hook: "on_create"}

// readExec reads the Exec frame and the StdinEOF after it from conn and
// checks the request against execReq.
func readExec(t *testing.T, conn net.Conn) bool {
	dec := wire.NewDecoder(conn)
	f, err := dec.Read()
	if !assert.NoError(t, err) || !assert.Equal(t, wire.TypeExec, f.Type) {
		return false
	}
	var req wire.ExecRequest
	if !assert.NoError(t, f.Unmarshal(&req)) {
		return false
	}
	assert.Equal(t, execReq.Hook, req.Hook)
	assert.Equal(t, execReq.Argv, req.Argv)
	f, err = dec.Read()
	return assert.NoError(t, err) && assert.Equal(t, wire.TypeStdinEOF, f.Type)
}

func TestExecRelaysOutputAndExit(t *testing.T) {
	got := make(chan struct{})
	srv := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, func(conn net.Conn) {
		if !readExec(t, conn) {
			return
		}
		close(got)
		enc := wire.NewEncoder(conn)
		_ = enc.Write(wire.Frame{Type: wire.TypeStdout, Payload: []byte("hi\n")})
		_ = enc.Write(wire.Frame{Type: wire.TypeStderr, Payload: []byte("oops\n")})
		_ = enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: 1024})
		_ = enc.WriteJSON(wire.TypeExit, wire.Exit{Code: 3})
	}))
	var stdout, stderr bytes.Buffer
	code, err := guest.Exec(ctx, srv.Socket, os.Getuid(), execReq, &stdout, &stderr)
	require.NoError(t, err)
	assert.Equal(t, 3, code)
	assert.Equal(t, "hi\n", stdout.String())
	assert.Equal(t, "oops\n", stderr.String())
	select {
	case <-got:
	default:
		t.Fatal("the request did not reach the agent")
	}
}

func TestExecErrorFrame(t *testing.T) {
	srv := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, func(conn net.Conn) {
		if !readExec(t, conn) {
			return
		}
		_ = wire.NewEncoder(conn).WriteJSON(wire.TypeError, wire.Error{Message: `unknown user "x"`})
	}))
	_, err := guest.Exec(ctx, srv.Socket, os.Getuid(), execReq, io.Discard, io.Discard)
	var ee *guest.ExecError
	require.ErrorAs(t, err, &ee)
	assert.Equal(t, `unknown user "x"`, ee.Message)
	assert.EqualError(t, err, `unknown user "x"`)
}

func TestExecLostConnection(t *testing.T) {
	srv := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, func(conn net.Conn) {
		readExec(t, conn)
	}))
	_, err := guest.Exec(ctx, srv.Socket, os.Getuid(), execReq, io.Discard, io.Discard)
	assert.EqualError(t, err, "exec: connection to guest lost")
}

func TestExecUnexpectedFrame(t *testing.T) {
	srv := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, func(conn net.Conn) {
		if !readExec(t, conn) {
			return
		}
		_ = wire.NewEncoder(conn).Write(wire.Frame{Type: wire.TypeDone})
		_, _ = io.Copy(io.Discard, conn)
	}))
	_, err := guest.Exec(ctx, srv.Socket, os.Getuid(), execReq, io.Discard, io.Discard)
	assert.EqualError(t, err, "exec: unexpected frame "+wire.TypeDone.String())
}

func TestExecCancelCloses(t *testing.T) {
	sent := make(chan struct{})
	eof := make(chan struct{})
	srv := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, func(conn net.Conn) {
		if !readExec(t, conn) {
			return
		}
		close(sent)
		_, _ = io.Copy(io.Discard, conn)
		close(eof)
	}))
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		code int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		code, err := guest.Exec(cctx, srv.Socket, os.Getuid(), execReq, io.Discard, io.Discard)
		done <- result{code, err}
	}()
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("the request did not reach the agent")
	}
	cancel()
	select {
	case r := <-done:
		assert.ErrorIs(t, r.err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("exec did not return within a second of the cancel")
	}
	select {
	case <-eof:
	case <-time.After(5 * time.Second):
		t.Fatal("the agent did not see the connection close")
	}
}

func TestExecProtocolMismatch(t *testing.T) {
	srv := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: 7}, nil))
	_, err := guest.Exec(ctx, srv.Socket, os.Getuid(), execReq, io.Discard, io.Discard)
	assert.ErrorIs(t, err, guest.ErrProtocol)
}

// failWriter fails every write with errWrite.
type failWriter struct{}

var errWrite = errors.New("disk full")

func (failWriter) Write([]byte) (int, error) { return 0, errWrite }

func TestExecWriterErrorCloses(t *testing.T) {
	eof := make(chan struct{})
	srv := guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: wire.Protocol}, func(conn net.Conn) {
		if !readExec(t, conn) {
			return
		}
		_ = wire.NewEncoder(conn).Write(wire.Frame{Type: wire.TypeStdout, Payload: []byte("hi\n")})
		_, _ = io.Copy(io.Discard, conn)
		close(eof)
	}))
	_, err := guest.Exec(ctx, srv.Socket, os.Getuid(), execReq, failWriter{}, io.Discard)
	assert.ErrorIs(t, err, errWrite)
	select {
	case <-eof:
	case <-time.After(5 * time.Second):
		t.Fatal("the agent did not see the connection close")
	}
}
