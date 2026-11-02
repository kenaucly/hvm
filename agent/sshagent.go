package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	sshagent "golang.org/x/crypto/ssh/agent"
)

// LoadedKey is a private key for the Keyring, as ssh.ParseRawPrivateKey
// returns it, under the name of the secret that holds it.
type LoadedKey struct {
	Name string
	Key  any
}

// Keyring is an in-memory ssh agent served on a unix socket, Dir/agent.sock,
// that exists while at least one key is loaded. The agent protocol has no
// key export, so a client can sign with a key, never read it.
type Keyring struct {
	// Dir is the directory that holds the socket, made 0700 and owned by
	// the keys' user while a key is loaded and removed when none is.
	Dir string

	chown func(path string, uid, gid int) error // nil means os.Lchown

	mu       sync.Mutex
	ring     sshagent.Agent
	listener net.Listener
}

// Socket returns the path of the agent's socket, Dir/agent.sock.
func (k *Keyring) Socket() string {
	return filepath.Join(k.Dir, "agent.sock")
}

// Load replaces the keys in the ring with keys, each under its name as the
// comment. With at least one key it then makes sure the socket is up, the
// directory 0700 and the socket 0600, both owned by uid and gid; with none
// it closes the listener and removes the socket and the directory. The
// keys are added before the socket comes up, so a client never finds the
// ring empty.
func (k *Keyring) Load(keys []LoadedKey, uid, gid int) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.ring == nil {
		k.ring = sshagent.NewKeyring()
	}
	if err := k.ring.RemoveAll(); err != nil {
		return fmt.Errorf("ssh agent: %w", err)
	}
	for _, key := range keys {
		if err := k.ring.Add(sshagent.AddedKey{PrivateKey: key.Key, Comment: key.Name}); err != nil {
			return fmt.Errorf("ssh agent: %w", err)
		}
	}
	if len(keys) == 0 {
		return k.down()
	}
	if k.listener != nil {
		return nil
	}
	if err := k.up(uid, gid); err != nil {
		return fmt.Errorf("ssh agent: %w", err)
	}
	return nil
}

// Close closes the listener. Connections already accepted are served until
// their clients close them.
func (k *Keyring) Close() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.closeListener()
}

// up makes the directory, binds the socket at a temporary path, sets its
// mode and owner and renames it over Dir/agent.sock, which replaces a stale
// socket file without following it, then starts accepting.
func (k *Keyring) up(uid, gid int) error {
	chown := k.chown
	if chown == nil {
		// Lchown, since the user owns Dir and could put a symlink in it.
		chown = os.Lchown
	}
	if err := makeDir(k.Dir, 0o700); err != nil {
		return err
	}
	if err := chown(k.Dir, uid, gid); err != nil {
		return err
	}
	tmp := filepath.Join(k.Dir, ".agent.sock.tmp")
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	l, err := net.Listen("unix", tmp)
	if err != nil {
		return err
	}
	// The socket leaves tmp at the rename; Close must never unlink a path
	// that a later bind may hold.
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	err = os.Chmod(tmp, 0o600)
	if err == nil {
		err = chown(tmp, uid, gid)
	}
	if err == nil {
		err = os.Rename(tmp, k.Socket())
	}
	if err != nil {
		l.Close()
		os.Remove(tmp)
		return err
	}
	k.listener = l
	go serve(l, k.ring)
	return nil
}

// down closes the listener and removes the socket and the directory; a
// directory that holds anything else is an error.
func (k *Keyring) down() error {
	if err := k.closeListener(); err != nil {
		return fmt.Errorf("ssh agent: %w", err)
	}
	for _, path := range []string{k.Socket(), k.Dir} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("ssh agent: %w", err)
		}
	}
	return nil
}

// closeListener closes the listener if it is up.
func (k *Keyring) closeListener() error {
	if k.listener == nil {
		return nil
	}
	err := k.listener.Close()
	k.listener = nil
	return err
}

// serve accepts connections on l until it is closed, serving each with
// ring in its own goroutine, so a protocol error on one never touches
// another.
func serve(l net.Listener, ring sshagent.Agent) {
	for {
		conn, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			// Out of descriptors, say: wait rather than spin or stop.
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go func() {
			defer conn.Close()
			sshagent.ServeAgent(ring, conn)
		}()
	}
}
