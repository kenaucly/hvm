package agent_test

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/kenaucly/hvm/agent"
	"github.com/kenaucly/hvm/internal/sshkey"
	"github.com/kenaucly/hvm/internal/sshkey/sshkeytest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	sshagent "golang.org/x/crypto/ssh/agent"
)

// pathChown is an owner set on path.
type pathChown struct {
	path     string
	uid, gid int
}

// chownRecorder records every owner set, without changing any, so the
// tests run unprivileged.
type chownRecorder struct {
	mu     sync.Mutex
	chowns []pathChown
}

func (r *chownRecorder) chown(path string, uid, gid int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.chowns = append(r.chowns, pathChown{path: path, uid: uid, gid: gid})
	return nil
}

// skipWithoutUnixSocket skips t when a unix socket cannot be bound in a
// temporary directory.
func skipWithoutUnixSocket(t *testing.T) {
	t.Helper()
	l, err := net.Listen("unix", filepath.Join(t.TempDir(), "probe.sock"))
	if err != nil {
		t.Skipf("cannot bind a unix socket: %v", err)
	}
	l.Close()
}

// newKeyring returns a Keyring over a directory under t.TempDir() that
// does not exist yet, with a recording chown, closed when t ends.
func newKeyring(t *testing.T) (*agent.Keyring, *chownRecorder) {
	t.Helper()
	skipWithoutUnixSocket(t)
	rec := &chownRecorder{}
	k := agent.NewKeyring(filepath.Join(t.TempDir(), "ssh"), rec.chown)
	t.Cleanup(func() { k.Close() })
	return k, rec
}

// dialAgent connects to the agent on sock, closing the connection when t
// ends.
func dialAgent(t *testing.T, sock string) sshagent.ExtendedAgent {
	t.Helper()
	conn, err := net.Dial("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	return sshagent.NewClient(conn)
}

// parseKey parses pem as the key a LoadedKey carries.
func parseKey(t *testing.T, pem []byte) any {
	t.Helper()
	key, err := sshkey.ParsePrivate(pem)
	require.NoError(t, err)
	return key
}

// publicOf returns the public key of the private key in pem.
func publicOf(t *testing.T, pem []byte) ssh.PublicKey {
	t.Helper()
	signer, err := ssh.ParsePrivateKey(pem)
	require.NoError(t, err)
	return signer.PublicKey()
}

func TestKeyringServesKeys(t *testing.T) {
	k, rec := newKeyring(t)
	edPEM, edPub := sshkeytest.Ed25519(t)
	rsaPEM := sshkeytest.RSA(t)

	require.NoError(t, k.Load([]agent.LoadedKey{
		{Name: "git_ssh_key", Key: parseKey(t, edPEM)},
		{Name: "deploy", Key: parseKey(t, rsaPEM)},
	}, 2001, 3001))

	assert.Equal(t, filepath.Join(k.Dir, "agent.sock"), k.Socket())
	dir, err := os.Stat(k.Dir)
	require.NoError(t, err)
	assert.True(t, dir.IsDir())
	assert.Equal(t, fs.FileMode(0o700), dir.Mode().Perm())
	sock, err := os.Stat(k.Socket())
	require.NoError(t, err)
	assert.Equal(t, fs.ModeSocket, sock.Mode().Type())
	assert.Equal(t, fs.FileMode(0o600), sock.Mode().Perm())
	// The socket is chowned at its temporary path, before the rename.
	assert.Equal(t, []pathChown{
		{path: k.Dir, uid: 2001, gid: 3001},
		{path: filepath.Join(k.Dir, ".agent.sock.tmp"), uid: 2001, gid: 3001},
	}, rec.chowns)

	client := dialAgent(t, k.Socket())
	keys, err := client.List()
	require.NoError(t, err)
	require.Len(t, keys, 2)
	byComment := map[string][]byte{}
	for _, key := range keys {
		byComment[key.Comment] = key.Marshal()
	}
	assert.Equal(t, map[string][]byte{
		"git_ssh_key": edPub.Marshal(),
		"deploy":      publicOf(t, rsaPEM).Marshal(),
	}, byComment)

	sig, err := client.Sign(edPub, []byte("data"))
	require.NoError(t, err)
	assert.NoError(t, edPub.Verify([]byte("data"), sig))
}

func TestKeyringReplacesSet(t *testing.T) {
	k, _ := newKeyring(t)
	edPEM, _ := sshkeytest.Ed25519(t)
	rsaPEM := sshkeytest.RSA(t)

	require.NoError(t, k.Load([]agent.LoadedKey{{Name: "git_ssh_key", Key: parseKey(t, edPEM)}}, 2001, 3001))
	sock := k.Socket()
	first := dialAgent(t, sock)
	keys, err := first.List()
	require.NoError(t, err)
	require.Len(t, keys, 1)

	require.NoError(t, k.Load([]agent.LoadedKey{{Name: "deploy", Key: parseKey(t, rsaPEM)}}, 2001, 3001))
	assert.Equal(t, sock, k.Socket())
	rsaPub := publicOf(t, rsaPEM).Marshal()

	keys, err = dialAgent(t, sock).List()
	require.NoError(t, err)
	require.Len(t, keys, 1)
	assert.Equal(t, "deploy", keys[0].Comment)
	assert.Equal(t, rsaPub, keys[0].Marshal())

	keys, err = first.List()
	require.NoError(t, err)
	require.Len(t, keys, 1)
	assert.Equal(t, "deploy", keys[0].Comment)
	assert.Equal(t, rsaPub, keys[0].Marshal())
}

func TestKeyringEmptySetRemovesSocket(t *testing.T) {
	k, _ := newKeyring(t)
	edPEM, _ := sshkeytest.Ed25519(t)

	require.NoError(t, k.Load([]agent.LoadedKey{{Name: "git_ssh_key", Key: parseKey(t, edPEM)}}, 2001, 3001))
	held := dialAgent(t, k.Socket())
	_, err := held.List()
	require.NoError(t, err)

	require.NoError(t, k.Load(nil, 2001, 3001))
	_, err = os.Lstat(k.Socket())
	assert.ErrorIs(t, err, fs.ErrNotExist)
	_, err = os.Lstat(k.Dir)
	assert.ErrorIs(t, err, fs.ErrNotExist)
	_, err = net.Dial("unix", k.Socket())
	assert.Error(t, err)

	assert.NoError(t, k.Load(nil, 2001, 3001))
}

func TestKeyringReplacesStaleSocket(t *testing.T) {
	k, _ := newKeyring(t)
	require.NoError(t, os.MkdirAll(k.Dir, 0o700))
	stale, err := net.Listen("unix", k.Socket())
	require.NoError(t, err)
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	require.NoError(t, stale.Close())
	_, err = os.Lstat(k.Socket())
	require.NoError(t, err, "the stale socket file stays")

	edPEM, _ := sshkeytest.Ed25519(t)
	require.NoError(t, k.Load([]agent.LoadedKey{{Name: "git_ssh_key", Key: parseKey(t, edPEM)}}, 2001, 3001))
	keys, err := dialAgent(t, k.Socket()).List()
	require.NoError(t, err)
	assert.Len(t, keys, 1)
}

func TestKeyringTwoClients(t *testing.T) {
	k, _ := newKeyring(t)
	edPEM, _ := sshkeytest.Ed25519(t)
	require.NoError(t, k.Load([]agent.LoadedKey{{Name: "git_ssh_key", Key: parseKey(t, edPEM)}}, 2001, 3001))

	conn, err := net.Dial("unix", k.Socket())
	require.NoError(t, err)
	defer conn.Close()
	one := sshagent.NewClient(conn)
	two := dialAgent(t, k.Socket())

	keys, err := one.List()
	require.NoError(t, err)
	assert.Len(t, keys, 1)
	keys, err = two.List()
	require.NoError(t, err)
	assert.Len(t, keys, 1)

	require.NoError(t, conn.Close())
	_, err = one.List()
	assert.Error(t, err)
	keys, err = two.List()
	require.NoError(t, err)
	assert.Len(t, keys, 1)
}

func TestKeyringRefusesBadKey(t *testing.T) {
	k, _ := newKeyring(t)

	err := k.Load([]agent.LoadedKey{{Name: "k", Key: "not a key"}}, 2001, 3001)
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "ssh agent: "), err.Error())
	_, err = os.Lstat(k.Socket())
	assert.True(t, errors.Is(err, fs.ErrNotExist), "no socket: %v", err)
}

func TestKeyringClose(t *testing.T) {
	k, _ := newKeyring(t)
	edPEM, _ := sshkeytest.Ed25519(t)
	require.NoError(t, k.Load([]agent.LoadedKey{{Name: "git_ssh_key", Key: parseKey(t, edPEM)}}, 2001, 3001))

	require.NoError(t, k.Close())
	_, err := net.Dial("unix", k.Socket())
	assert.Error(t, err)
}
