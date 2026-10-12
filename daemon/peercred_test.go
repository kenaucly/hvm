package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveOwner(t *testing.T) {
	q := func(s string) url.Values { v, _ := url.ParseQuery(s); return v }
	owner, all, err := resolveOwner(1000, q(""))
	require.NoError(t, err)
	assert.Equal(t, 1000, owner)
	assert.False(t, all)
	_, _, err = resolveOwner(1000, q("owner=5"))
	require.Error(t, err)
	assert.Equal(t, 403, statusOf(err))
	_, _, err = resolveOwner(1000, q("owner=1000"))
	require.Error(t, err)
	assert.Equal(t, 403, statusOf(err))
	owner, all, err = resolveOwner(0, q(""))
	require.NoError(t, err)
	assert.Equal(t, 0, owner)
	assert.True(t, all)
	owner, all, err = resolveOwner(0, q("owner=1000"))
	require.NoError(t, err)
	assert.Equal(t, 1000, owner)
	assert.False(t, all)
	_, _, err = resolveOwner(0, q("owner=bob"))
	assert.Equal(t, 400, statusOf(err))
	_, _, err = resolveOwner(0, q("owner=-1"))
	assert.Equal(t, 400, statusOf(err))
}

func TestStatusOf(t *testing.T) {
	assert.Equal(t, 404, statusOf(fmt.Errorf("x: %w", store.ErrNotFound)))
	assert.Equal(t, 409, statusOf(store.ErrExists))
	assert.Equal(t, 409, statusOf(store.ErrNoIndex))
	assert.Equal(t, 409, statusOf(manager.ErrState))
	assert.Equal(t, 409, statusOf(manager.ErrBusy))
	assert.Equal(t, 400, statusOf(manager.ErrInvalid))
	assert.Equal(t, 413, statusOf(fmt.Errorf("%w: buildctx: %w", manager.ErrInvalid, &http.MaxBytesError{Limit: 1})))
	assert.Equal(t, 400, statusOf(errSpecTooLarge))
	assert.Equal(t, 500, statusOf(errors.New("disk on fire")))
}

func TestListenSocketMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run", "hvmd.sock")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, nil, 0o600)) // stale
	ln, err := Listen(path)
	require.NoError(t, err)
	defer ln.Close()
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o666), info.Mode().Perm())
	assert.Equal(t, os.ModeSocket, info.Mode().Type())
}

func TestListenCreatesDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run", "hvm", "hvmd.sock")
	ln, err := Listen(path)
	require.NoError(t, err)
	defer ln.Close()
	info, err := os.Stat(filepath.Dir(path))
	require.NoError(t, err)
	assert.True(t, info.IsDir())
}

func TestPeerCredNeedsAUnixConn(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	_, ok := peerUID(peerCred(context.Background(), a))
	assert.False(t, ok)
}

func TestPeerCredOverUnixSocket(t *testing.T) {
	ln, err := Listen(filepath.Join(t.TempDir(), "hvmd.sock"))
	require.NoError(t, err)
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		accepted <- c
	}()
	client, err := net.Dial("unix", ln.Addr().String())
	require.NoError(t, err)
	defer client.Close()
	server := <-accepted
	require.NotNil(t, server)
	defer server.Close()
	uid, ok := peerUID(peerCred(context.Background(), server))
	require.True(t, ok)
	assert.Equal(t, os.Getuid(), uid)
}

func TestListenRefusesLiveSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hvmd.sock")
	ln, err := Listen(path)
	require.NoError(t, err)
	defer ln.Close()
	_, err = Listen(path)
	require.EqualError(t, err, "socket "+path+" is in use by another daemon")
	// The first listener still owns the socket and accepts connections.
	accepted := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			c.Close()
		}
		accepted <- err
	}()
	c, err := net.Dial("unix", path)
	require.NoError(t, err)
	c.Close()
	require.NoError(t, <-accepted)
}

func TestListenReplacesStaleSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hvmd.sock")
	old, err := net.Listen("unix", path)
	require.NoError(t, err)
	old.(*net.UnixListener).SetUnlinkOnClose(false)
	require.NoError(t, old.Close()) // leaves a socket nobody listens on
	require.FileExists(t, path)
	ln, err := Listen(path)
	require.NoError(t, err)
	defer ln.Close()
	c, err := net.Dial("unix", path)
	require.NoError(t, err)
	c.Close()
}
