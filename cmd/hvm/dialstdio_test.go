package main

import (
	"bytes"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// relayServer listens on a Unix socket under t.TempDir(), serves the first
// connection with handle (closing it afterwards) and returns the client end
// of that connection; cleanup closes it and waits for handle to return.
func relayServer(t *testing.T, handle func(net.Conn)) *net.UnixConn {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s.sock")
	ln, err := net.Listen("unix", path)
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		handle(c)
	}()
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	require.NoError(t, err)
	t.Cleanup(func() {
		conn.Close()
		ln.Close()
		<-done
	})
	return conn
}

// failingWriter accepts its first write and fails every later one with
// io.ErrClosedPipe.
type failingWriter struct{ writes int }

func (w *failingWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes > 1 {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

func TestRelayHalfCloses(t *testing.T) {
	conn := relayServer(t, func(c net.Conn) {
		b, err := io.ReadAll(c)
		assert.NoError(t, err)
		c.Write(bytes.ToUpper(b))
	})
	var out bytes.Buffer
	require.NoError(t, relay(conn, strings.NewReader("hello"), &out))
	assert.Equal(t, "HELLO", out.String())
}

func TestRelayEndsWhenServerCloses(t *testing.T) {
	conn := relayServer(t, func(c net.Conn) { io.WriteString(c, "bye") })
	pr, pw := io.Pipe()
	// Unblock the stdin copier once the test is done with it.
	t.Cleanup(func() { pw.Close() })
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- relay(conn, pr, &out) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("relay did not return after the server closed")
	}
	assert.Equal(t, "bye", out.String())
}

func TestRelayWriteFailure(t *testing.T) {
	conn := relayServer(t, func(c net.Conn) {
		buf := bytes.Repeat([]byte("x"), 4096)
		for {
			if _, err := c.Write(buf); err != nil {
				return
			}
		}
	})
	err := relay(conn, strings.NewReader(""), &failingWriter{})
	assert.ErrorIs(t, err, io.ErrClosedPipe)
}

func TestDialStdioUnreachable(t *testing.T) {
	absent := filepath.Join(t.TempDir(), "absent.sock")
	err := dialStdio(absent, strings.NewReader(""), io.Discard)
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "dial unix "), err.Error())
	assert.Contains(t, err.Error(), "absent.sock")

	var out, errb bytes.Buffer
	code := run(ctx, []string{"--socket", absent, "dial-stdio"}, &out, &errb, noEnv)
	assert.Equal(t, 1, code)
	assert.True(t, strings.HasPrefix(errb.String(), "hvm: dial unix "), errb.String())
	assert.Contains(t, errb.String(), "absent.sock")
	assert.Empty(t, out.String())
}

func TestDialStdioSocketFromEnv(t *testing.T) {
	absent := filepath.Join(t.TempDir(), "absent.sock")
	var out, errb bytes.Buffer
	code := run(ctx, []string{"dial-stdio"}, &out, &errb, func(k string) string {
		if k == "HVM_SOCKET" {
			return absent
		}
		return ""
	})
	assert.Equal(t, 1, code)
	assert.Equal(t, "hvm: dial unix "+absent+": connect: no such file or directory\n", errb.String())
}

func TestDialStdioIgnoresContext(t *testing.T) {
	absent := filepath.Join(t.TempDir(), "absent.sock")
	want := "hvm: dial unix " + absent + ": connect: no such file or directory\n"

	var out, errb bytes.Buffer
	code := run(ctx, []string{"--context", "nope", "--socket", absent, "dial-stdio"}, &out, &errb, noEnv)
	assert.Equal(t, 1, code)
	assert.Equal(t, want, errb.String())

	out.Reset()
	errb.Reset()
	code = run(ctx, []string{"--socket", absent, "dial-stdio"}, &out, &errb, func(k string) string {
		if k == "HVM_CONTEXT" {
			return "nope"
		}
		return ""
	})
	assert.Equal(t, 1, code)
	assert.Equal(t, want, errb.String())
}

func TestDialStdioExtraArgs(t *testing.T) {
	var out, errb bytes.Buffer
	assert.Equal(t, 2, run(ctx, []string{"dial-stdio", "extra"}, &out, &errb, noEnv))
	assert.Contains(t, errb.String(), usage)
	assert.Empty(t, out.String())
}
