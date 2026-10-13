package main

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestListenVsock(t *testing.T) {
	fd, err := listenVsock(wire.Port)
	if errors.Is(err, unix.EAFNOSUPPORT) || errors.Is(err, unix.EADDRINUSE) || errors.Is(err, unix.ENODEV) {
		t.Skip("no vsock on this host:", err)
	}
	require.NoError(t, err)
	unix.Close(fd)
}

// unixListener is a non-blocking AF_UNIX listening socket standing in for
// vsock, which accept and listener do not depend on; dial connects to it.
func unixListener(t *testing.T) (fd int, dial func() net.Conn) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s")
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	require.NoError(t, err)
	require.NoError(t, unix.Bind(fd, &unix.SockaddrUnix{Name: path}))
	require.NoError(t, unix.Listen(fd, 4))
	return fd, func() net.Conn {
		c, err := net.Dial("unix", path)
		require.NoError(t, err)
		t.Cleanup(func() { c.Close() })
		return c
	}
}

func TestListenerAcceptsAConnection(t *testing.T) {
	fd, dial := unixListener(t)
	l, err := newListener(fd)
	require.NoError(t, err)
	defer l.Close()

	c := dial()
	f, err := l.Accept()
	require.NoError(t, err)
	defer f.Close()
	_, err = c.Write([]byte("ping"))
	require.NoError(t, err)
	buf := make([]byte, 4)
	_, err = io.ReadFull(f, buf)
	require.NoError(t, err)
	assert.Equal(t, "ping", string(buf))
}

func TestAcceptedConnCloseUnblocksRead(t *testing.T) {
	fd, dial := unixListener(t)
	l, err := newListener(fd)
	require.NoError(t, err)
	defer l.Close()

	dial()
	f, err := l.Accept()
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { _, err := f.Read(make([]byte, 1)); done <- err }()
	time.Sleep(50 * time.Millisecond)
	require.NoError(t, f.Close())
	select {
	case err := <-done:
		assert.ErrorIs(t, err, os.ErrClosed)
	case <-time.After(2 * time.Second):
		t.Fatal("Read still blocked 2s after Close")
	}
}

func TestListenerCloseUnblocksAccept(t *testing.T) {
	fd, _ := unixListener(t)
	l, err := newListener(fd)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { _, err := l.Accept(); done <- err }()
	time.Sleep(50 * time.Millisecond)
	require.NoError(t, l.Close())
	select {
	case err := <-done:
		assert.ErrorIs(t, err, os.ErrClosed)
	case <-time.After(2 * time.Second):
		t.Fatal("Accept still blocked 2s after Close")
	}
}

func TestAcceptEmptyQueue(t *testing.T) {
	fd, _ := unixListener(t)
	defer unix.Close(fd)
	_, err := accept(fd)
	assert.ErrorIs(t, err, unix.EAGAIN)
}
