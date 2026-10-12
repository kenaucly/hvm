package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// liveSocketProbe bounds Listen's check for a daemon already serving the socket.
const liveSocketProbe = 500 * time.Millisecond

// Listen listens on the Unix socket socketPath for hvmd's API. It creates the
// socket's directory (mode 0755) if needed, removes a stale socket left by an
// earlier daemon, and makes the socket accessible to every user (mode 0666):
// requests are authorised per caller from the socket's peer credentials. It
// fails, leaving the socket alone, when another daemon still accepts
// connections on it or when whether one does cannot be told.
func Listen(socketPath string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o755); err != nil {
		return nil, err
	}
	conn, err := net.DialTimeout("unix", socketPath, liveSocketProbe)
	switch {
	case err == nil:
		conn.Close()
		return nil, fmt.Errorf("socket %s is in use by another daemon", socketPath)
	case errors.Is(err, unix.ECONNREFUSED) || errors.Is(err, unix.ENOENT):
		// Stale, or not there: nobody is listening.
	default:
		return nil, fmt.Errorf("probe socket %s: %w", socketPath, err)
	}
	if err := os.Remove(socketPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(socketPath, 0o666); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// peerUIDKey is the context key of the connecting process's uid.
type peerUIDKey struct{}

// peerCred is the http.Server's ConnContext: it adds the uid of the process
// at the other end of a Unix socket connection to ctx. On any other
// connection, or when SO_PEERCRED fails, ctx is returned without a uid.
func peerCred(ctx context.Context, conn net.Conn) context.Context {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return ctx
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return ctx
	}
	var ucred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		ucred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil || credErr != nil {
		return ctx
	}
	return context.WithValue(ctx, peerUIDKey{}, int(ucred.Uid))
}

// peerUID returns the uid peerCred added to ctx, if any.
func peerUID(ctx context.Context) (int, bool) {
	uid, ok := ctx.Value(peerUIDKey{}).(int)
	return uid, ok
}
