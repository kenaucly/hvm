package agent_test

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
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
	// The directory is root's while the socket is chowned at its
	// temporary path and renamed, and the user's last.
	assert.Equal(t, []pathChown{
		{path: k.Dir, uid: 0, gid: 0},
		{path: filepath.Join(k.Dir, ".agent.sock.tmp"), uid: 2001, gid: 3001},
		{path: k.Dir, uid: 2001, gid: 3001},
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

	// The served ring takes the client's flags: an RSA key signs with
	// SHA-256 when asked, where a plain Agent would sign with SHA-1.
	rsaPub := publicOf(t, rsaPEM)
	sig, err = client.SignWithFlags(rsaPub, []byte("data"), sshagent.SignatureFlagRsaSha256)
	require.NoError(t, err)
	assert.Equal(t, ssh.KeyAlgoRSASHA256, sig.Format)
	assert.NoError(t, rsaPub.Verify([]byte("data"), sig))
}

func TestKeyringDirRootsUntilSocketInPlace(t *testing.T) {
	skipWithoutUnixSocket(t)
	dir := filepath.Join(t.TempDir(), "ssh")
	tmp, sock := filepath.Join(dir, ".agent.sock.tmp"), filepath.Join(dir, "agent.sock")
	// Each chown records the owner set and which of the two socket paths
	// exist at that moment.
	var steps []string
	chown := func(path string, uid, gid int) error {
		_, tmpErr := os.Lstat(tmp)
		_, sockErr := os.Lstat(sock)
		steps = append(steps, fmt.Sprintf("%s %d:%d tmp=%t sock=%t", filepath.Base(path), uid, gid, tmpErr == nil, sockErr == nil))
		return nil
	}
	// A directory left by an earlier load, open to its user.
	require.NoError(t, os.Mkdir(dir, 0o755))
	k := agent.NewKeyring(dir, chown)
	t.Cleanup(func() { k.Close() })
	edPEM, _ := sshkeytest.Ed25519(t)

	require.NoError(t, k.Load([]agent.LoadedKey{{Name: "git_ssh_key", Key: parseKey(t, edPEM)}}, 2001, 3001))
	assert.Equal(t, []string{
		"ssh 0:0 tmp=false sock=false",
		".agent.sock.tmp 2001:3001 tmp=true sock=false",
		"ssh 2001:3001 tmp=false sock=true",
	}, steps, "root's before the bind, the user's once the socket is in place")
	fi, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o700), fi.Mode().Perm())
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

	// A connection keeps the ring it was accepted with, emptied by the
	// Load that replaced it: the old key is gone and the new set never
	// shows there.
	keys, err = first.List()
	require.NoError(t, err)
	assert.Empty(t, keys)
}

func TestKeyringReloadsLockedRing(t *testing.T) {
	k, _ := newKeyring(t)
	edPEM, _ := sshkeytest.Ed25519(t)
	rsaPEM := sshkeytest.RSA(t)
	require.NoError(t, k.Load([]agent.LoadedKey{{Name: "git_ssh_key", Key: parseKey(t, edPEM)}}, 2001, 3001))

	// ssh-add -x: the client locks the served ring through the protocol.
	locker := dialAgent(t, k.Socket())
	require.NoError(t, locker.Lock([]byte("passphrase")))
	keys, err := dialAgent(t, k.Socket()).List()
	require.NoError(t, err)
	require.Empty(t, keys, "a locked ring lists nothing")

	require.NoError(t, k.Load([]agent.LoadedKey{{Name: "deploy", Key: parseKey(t, rsaPEM)}}, 2001, 3001))
	keys, err = dialAgent(t, k.Socket()).List()
	require.NoError(t, err)
	require.Len(t, keys, 1, "the next Load serves the new set unlocked")
	assert.Equal(t, "deploy", keys[0].Comment)
	assert.Equal(t, publicOf(t, rsaPEM).Marshal(), keys[0].Marshal())

	require.NoError(t, k.Load([]agent.LoadedKey{{Name: "deploy", Key: parseKey(t, rsaPEM)}}, 2001, 3001))
	require.NoError(t, k.Load(nil, 2001, 3001))
}

func TestKeyringFailedLoadKeepsRing(t *testing.T) {
	k, _ := newKeyring(t)
	edPEM, edPub := sshkeytest.Ed25519(t)
	rsaPEM := sshkeytest.RSA(t)
	require.NoError(t, k.Load([]agent.LoadedKey{{Name: "git_ssh_key", Key: parseKey(t, edPEM)}}, 2001, 3001))
	held := dialAgent(t, k.Socket())

	err := k.Load([]agent.LoadedKey{
		{Name: "deploy", Key: parseKey(t, rsaPEM)},
		{Name: "k", Key: "not a key"},
	}, 2001, 3001)
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "ssh agent: "), err.Error())

	for name, client := range map[string]sshagent.ExtendedAgent{"new": dialAgent(t, k.Socket()), "held": held} {
		keys, err := client.List()
		require.NoError(t, err, name)
		require.Len(t, keys, 1, "%s client: the previous set stays served", name)
		assert.Equal(t, "git_ssh_key", keys[0].Comment, name)
		assert.Equal(t, edPub.Marshal(), keys[0].Marshal(), name)
	}
}

func TestKeyringHeldConnectionNeverSeesLaterSet(t *testing.T) {
	k, _ := newKeyring(t)
	edPEM, _ := sshkeytest.Ed25519(t)
	rsaPEM := sshkeytest.RSA(t)
	require.NoError(t, k.Load([]agent.LoadedKey{{Name: "git_ssh_key", Key: parseKey(t, edPEM)}}, 2001, 3001))
	held := dialAgent(t, k.Socket())
	keys, err := held.List()
	require.NoError(t, err)
	require.Len(t, keys, 1)

	require.NoError(t, k.Load(nil, 2001, 3001))
	keys, err = held.List()
	require.NoError(t, err)
	assert.Empty(t, keys, "the dropped key is gone from the held connection")

	require.NoError(t, k.Load([]agent.LoadedKey{{Name: "deploy", Key: parseKey(t, rsaPEM)}}, 2001, 3001))
	keys, err = held.List()
	require.NoError(t, err)
	assert.Empty(t, keys, "the later set never reaches a connection from before")
	keys, err = dialAgent(t, k.Socket()).List()
	require.NoError(t, err)
	require.Len(t, keys, 1)
	assert.Equal(t, "deploy", keys[0].Comment)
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

func TestKeyringEmptySetLeavesForeignDir(t *testing.T) {
	k, _ := newKeyring(t)
	var logged bytes.Buffer
	agent.WithKeyringLog(k, slog.New(slog.NewTextHandler(&logged, nil)))
	edPEM, _ := sshkeytest.Ed25519(t)
	require.NoError(t, k.Load([]agent.LoadedKey{{Name: "git_ssh_key", Key: parseKey(t, edPEM)}}, 2001, 3001))
	// The directory's user put a file of their own in it.
	foreign := filepath.Join(k.Dir, "notes")
	require.NoError(t, os.WriteFile(foreign, []byte("mine"), 0o600))

	require.NoError(t, k.Load(nil, 2001, 3001))
	_, err := os.Lstat(k.Socket())
	assert.ErrorIs(t, err, fs.ErrNotExist, "the socket is gone")
	assert.DirExists(t, k.Dir)
	assert.FileExists(t, foreign)
	assert.Contains(t, logged.String(), "level=INFO")
	assert.Contains(t, logged.String(), `msg="ssh agent directory left in place"`)
	assert.Contains(t, logged.String(), "reason=\"not empty\"")

	require.NoError(t, k.Load([]agent.LoadedKey{{Name: "git_ssh_key", Key: parseKey(t, edPEM)}}, 2001, 3001))
	keys, err := dialAgent(t, k.Socket()).List()
	require.NoError(t, err)
	assert.Len(t, keys, 1, "the next load reuses the directory")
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

// failingChown records like chownRecorder and fails the call numbered
// failOn, counting from one, with boom; zero never fails.
type failingChown struct {
	chownRecorder
	calls, failOn int
}

func (f *failingChown) chown(path string, uid, gid int) error {
	f.mu.Lock()
	f.calls++
	fail := f.calls == f.failOn
	f.mu.Unlock()
	if fail {
		return errors.New("boom")
	}
	return f.chownRecorder.chown(path, uid, gid)
}

func TestKeyringFailedChownLeavesNoSocket(t *testing.T) {
	for name, failOn := range map[string]int{
		// The second chown is the temporary socket's, before the rename.
		"tmp socket": 2,
		// The third chown is the directory's final one, after the rename.
		"final directory": 3,
	} {
		t.Run(name, func(t *testing.T) {
			skipWithoutUnixSocket(t)
			fc := &failingChown{failOn: failOn}
			k := agent.NewKeyring(filepath.Join(t.TempDir(), "ssh"), fc.chown)
			t.Cleanup(func() { k.Close() })
			edPEM, _ := sshkeytest.Ed25519(t)
			keys := []agent.LoadedKey{{Name: "git_ssh_key", Key: parseKey(t, edPEM)}}

			err := k.Load(keys, 2001, 3001)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "boom")
			_, err = os.Lstat(k.Socket())
			assert.ErrorIs(t, err, fs.ErrNotExist, "no socket nobody listens on")
			_, err = os.Lstat(filepath.Join(k.Dir, ".agent.sock.tmp"))
			assert.ErrorIs(t, err, fs.ErrNotExist, "no temporary socket")

			require.NoError(t, k.Load(keys, 2001, 3001))
			listed, err := dialAgent(t, k.Socket()).List()
			require.NoError(t, err)
			assert.Len(t, listed, 1)
		})
	}
}

func TestKeyringRemovesLeftoverTmp(t *testing.T) {
	k, _ := newKeyring(t)
	tmp := filepath.Join(k.Dir, ".agent.sock.tmp")
	require.NoError(t, os.MkdirAll(k.Dir, 0o700))
	require.NoError(t, os.WriteFile(tmp, []byte("left"), 0o600))
	edPEM, _ := sshkeytest.Ed25519(t)

	require.NoError(t, k.Load([]agent.LoadedKey{{Name: "git_ssh_key", Key: parseKey(t, edPEM)}}, 2001, 3001))
	_, err := os.Lstat(tmp)
	assert.ErrorIs(t, err, fs.ErrNotExist)
	keys, err := dialAgent(t, k.Socket()).List()
	require.NoError(t, err)
	assert.Len(t, keys, 1)
}

func TestKeyringReupsMissingSocket(t *testing.T) {
	for name, replace := range map[string]func(t *testing.T, sock string){
		"removed": func(t *testing.T, sock string) {
			require.NoError(t, os.Remove(sock))
		},
		"regular file": func(t *testing.T, sock string) {
			require.NoError(t, os.Remove(sock))
			require.NoError(t, os.WriteFile(sock, []byte("not a socket"), 0o600))
		},
	} {
		t.Run(name, func(t *testing.T) {
			k, _ := newKeyring(t)
			edPEM, _ := sshkeytest.Ed25519(t)
			keys := []agent.LoadedKey{{Name: "git_ssh_key", Key: parseKey(t, edPEM)}}
			require.NoError(t, k.Load(keys, 2001, 3001))
			replace(t, k.Socket())

			require.NoError(t, k.Load(keys, 2001, 3001))
			listed, err := dialAgent(t, k.Socket()).List()
			require.NoError(t, err)
			require.Len(t, listed, 1)
			assert.Equal(t, "git_ssh_key", listed[0].Comment)
		})
	}
}

// TestKeyringRechownsOnLoad pins that a Load for another owner binds the
// socket again, the directory root's while it does, and that a Load for
// the same owner with the socket intact touches no file.
func TestKeyringRechownsOnLoad(t *testing.T) {
	k, rec := newKeyring(t)
	edPEM, _ := sshkeytest.Ed25519(t)
	keys := []agent.LoadedKey{{Name: "git_ssh_key", Key: parseKey(t, edPEM)}}
	require.NoError(t, k.Load(keys, 2001, 3001))
	require.NoError(t, k.Load(keys, 2002, 3002))

	tmp := filepath.Join(k.Dir, ".agent.sock.tmp")
	want := []pathChown{
		{path: k.Dir, uid: 0, gid: 0},
		{path: tmp, uid: 2001, gid: 3001},
		{path: k.Dir, uid: 2001, gid: 3001},
		{path: k.Dir, uid: 0, gid: 0},
		{path: tmp, uid: 2002, gid: 3002},
		{path: k.Dir, uid: 2002, gid: 3002},
	}
	rec.mu.Lock()
	assert.Equal(t, want, rec.chowns, "the new owner takes a fresh socket while the directory is root's")
	rec.mu.Unlock()
	listed, err := dialAgent(t, k.Socket()).List()
	require.NoError(t, err)
	assert.Len(t, listed, 1)

	require.NoError(t, k.Load(keys, 2002, 3002))
	rec.mu.Lock()
	assert.Equal(t, want, rec.chowns, "the same owner records no chown")
	rec.mu.Unlock()
	listed, err = dialAgent(t, k.Socket()).List()
	require.NoError(t, err)
	assert.Len(t, listed, 1)
}
