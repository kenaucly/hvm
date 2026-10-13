package main

import (
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"
)

// listenBacklog is the length of the vsock listener's accept queue.
const listenBacklog = 16

// listenVsock binds an AF_VSOCK stream socket to port on any CID and returns its descriptor.
// The descriptor is non-blocking so that newListener can hand it to the Go
// poller.
func listenVsock(port uint32) (int, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return -1, fmt.Errorf("vsock socket: %w", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: port}); err != nil {
		unix.Close(fd)
		return -1, fmt.Errorf("bind vsock port %d: %w", port, err)
	}
	if err := unix.Listen(fd, listenBacklog); err != nil {
		unix.Close(fd)
		return -1, fmt.Errorf("listen on vsock port %d: %w", port, err)
	}
	return fd, nil
}

// accept takes the next connection of fd, non-blocking so that Close unblocks a pending Read, as an *os.File.
// It retries EINTR; every other error, EAGAIN on a non-blocking fd with an
// empty queue and ECONNABORTED among them, is returned as is.
func accept(fd int) (*os.File, error) {
	for {
		nfd, _, err := unix.Accept4(fd, unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return os.NewFile(uintptr(nfd), "vsock"), nil
	}
}

// listener accepts connections on a non-blocking listening socket through
// the Go poller. Linux does not wake an accept(2) blocked on a descriptor
// that another thread closes, so the poller is what lets Close end a pending
// Accept.
type listener struct {
	f      *os.File
	rc     syscall.RawConn
	closed atomic.Bool
}

// newListener takes ownership of the non-blocking listening socket fd.
func newListener(fd int) (*listener, error) {
	f := os.NewFile(uintptr(fd), "vsock-listener")
	rc, err := f.SyscallConn()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("listener: %w", err)
	}
	return &listener{f: f, rc: rc}, nil
}

// Accept waits for the next connection, skipping connections that were
// aborted before they were taken. After Close it returns an error matching
// os.ErrClosed.
func (l *listener) Accept() (*os.File, error) {
	for {
		var (
			conn *os.File
			err  error
		)
		rerr := l.rc.Read(func(fd uintptr) bool {
			conn, err = accept(int(fd))
			return !errors.Is(err, unix.EAGAIN)
		})
		if rerr != nil {
			// The poller reports a closed file with an unexported error.
			if l.closed.Load() {
				return nil, fmt.Errorf("accept: %w", os.ErrClosed)
			}
			return nil, fmt.Errorf("accept: %w", rerr)
		}
		if errors.Is(err, unix.ECONNABORTED) {
			continue
		}
		return conn, err
	}
}

// Close closes the listening socket and ends a pending Accept.
func (l *listener) Close() error {
	l.closed.Store(true)
	return l.f.Close()
}
