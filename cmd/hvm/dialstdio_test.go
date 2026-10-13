package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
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
	err := dialStdio(ctx, absent, strings.NewReader(""), io.Discard)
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

// TestDialStdioSocketAfterVerb runs the helper as a context's ssh does,
// `hvm dial-stdio --socket PATH`: the flag after the verb names the socket,
// over the global --socket and $HVM_SOCKET.
func TestDialStdioSocketAfterVerb(t *testing.T) {
	absent := filepath.Join(t.TempDir(), "absent.sock")
	want := "hvm: dial unix " + absent + ": connect: no such file or directory\n"

	var out, errb bytes.Buffer
	code := run(ctx, []string{"dial-stdio", "--socket", absent}, &out, &errb, noEnv)
	assert.Equal(t, 1, code)
	assert.Equal(t, want, errb.String())
	assert.Empty(t, out.String())

	errb.Reset()
	other := filepath.Join(t.TempDir(), "other.sock")
	code = run(ctx, []string{"--socket", other, "dial-stdio", "--socket", absent}, &out, &errb, func(k string) string {
		if k == "HVM_SOCKET" {
			return other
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

	errb.Reset()
	assert.Equal(t, 2, run(ctx, []string{"dial-stdio", "--socket", "/x.sock", "extra"}, &out, &errb, noEnv))
	assert.Contains(t, errb.String(), usage)
	assert.Empty(t, out.String())
}

// silentServer listens on a Unix socket under t.TempDir(), accepts one
// connection and reads it to EOF without writing; it returns the socket's
// path, and cleanup waits for the reader to finish.
func silentServer(t *testing.T) string {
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
		io.Copy(io.Discard, c)
	}()
	t.Cleanup(func() {
		ln.Close()
		<-done
	})
	return path
}

func TestDialStdioInterrupted(t *testing.T) {
	sock := silentServer(t)
	pr, pw := io.Pipe()
	t.Cleanup(func() { pw.Close() })
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- dialStdio(cctx, sock, pr, io.Discard) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		assert.Error(t, err)
		assert.Error(t, cctx.Err())
	case <-time.After(2 * time.Second):
		t.Fatal("dialStdio did not return after ctx was cancelled")
	}
}

func TestRunDialStdioInterrupted(t *testing.T) {
	sock := silentServer(t)
	r, w, err := os.Pipe()
	require.NoError(t, err)
	orig := os.Stdin
	os.Stdin = r
	t.Cleanup(func() {
		os.Stdin = orig
		w.Close()
		r.Close()
	})
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var out, errb bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- run(cctx, []string{"--socket", sock, "dial-stdio"}, &out, &errb, noEnv) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case code := <-done:
		assert.Equal(t, 130, code)
		assert.Empty(t, errb.String())
		assert.Empty(t, out.String())
	case <-time.After(2 * time.Second):
		t.Fatal("run did not return after ctx was cancelled")
	}
}
