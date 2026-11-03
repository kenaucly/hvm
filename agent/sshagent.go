package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	sshagent "golang.org/x/crypto/ssh/agent"
	"golang.org/x/sys/unix"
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
	// the keys' user while a key is loaded and removed when none is. Close
	// leaves the socket and the directory in place.
	Dir string

	chown func(path string, uid, gid int) error // nil means os.Lchown
	log   *slog.Logger                          // nil means slog.Default()

	mu sync.Mutex
	// ring is the keyring a newly accepted connection is served with. It
	// is an ExtendedAgent, so ServeAgent passes a client's signature flags
	// on and an RSA key signs with SHA-2 when the client asks for it.
	ring     sshagent.ExtendedAgent
	listener net.Listener
}

// Socket returns the path of the agent's socket, Dir/agent.sock.
func (k *Keyring) Socket() string {
	return filepath.Join(k.Dir, "agent.sock")
}

// Load replaces the keys in the ring with keys, each under its name as the
// comment. It adds them to a fresh keyring and swaps that in only once
// every key is added, so a failed Add, or a lock a client put on the ring
// being served, never touches that ring. With at least one key it then
// makes sure the socket is up, the directory 0700 and the socket 0600, both
// owned by uid and gid; with none it closes the listener and removes the
// socket and the directory. With the listener already up, a socket file
// that is gone or no longer a socket brings it up again, and otherwise the
// socket and the directory are chowned to uid and gid, so a changed user
// takes them over. A connection keeps the ring it was accepted with,
// emptied when a Load replaces it, so it never sees a later set.
func (k *Keyring) Load(keys []LoadedKey, uid, gid int) error {
	ring, ok := sshagent.NewKeyring().(sshagent.ExtendedAgent)
	if !ok {
		return errors.New("ssh agent: keyring cannot sign with flags")
	}
	for _, key := range keys {
		if err := ring.Add(sshagent.AddedKey{PrivateKey: key.Key, Comment: key.Name}); err != nil {
			return fmt.Errorf("ssh agent: %w", err)
		}
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(keys) == 0 {
		k.swap(ring)
		return k.down()
	}
	if k.listener != nil {
		fi, err := os.Lstat(k.Socket())
		if err != nil || fi.Mode()&fs.ModeSocket == 0 {
			// Removed, or replaced by something else: nobody can reach
			// the listener, so bind it again.
			if err := k.closeListener(); err != nil {
				return fmt.Errorf("ssh agent: %w", err)
			}
		} else {
			chown := k.chownFunc()
			if err := chown(k.Socket(), uid, gid); err != nil {
				return fmt.Errorf("ssh agent: %w", err)
			}
			if err := chown(k.Dir, uid, gid); err != nil {
				return fmt.Errorf("ssh agent: %w", err)
			}
		}
	}
	// The listener's first connection waits for k.mu, so it is served the
	// new ring, never an empty one.
	if k.listener == nil {
		if err := k.up(uid, gid); err != nil {
			return fmt.Errorf("ssh agent: %w", err)
		}
	}
	k.swap(ring)
	return nil
}

// Close closes the listener and leaves the socket and the directory in
// place. Connections already accepted are served until their clients close
// them.
func (k *Keyring) Close() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.closeListener()
}

// swap makes ring the one new connections are served with and empties the
// one it replaces, so a connection accepted before the swap no longer
// signs with a key the new set dropped. A ring a client locked refuses the
// RemoveAll and keeps its keys behind the lock, on connections no Load
// serves again.
func (k *Keyring) swap(ring sshagent.ExtendedAgent) {
	old := k.ring
	k.ring = ring
	if old != nil {
		_ = old.RemoveAll()
	}
}

// up makes the directory, binds the socket at a temporary path, sets its
// mode and owner and renames it over Dir/agent.sock, which replaces a stale
// socket file without following it, then starts accepting. The directory
// stays root's until the socket is in place, so the user it is chowned to
// last never owns it while the temporary socket is chmodded and renamed. A
// failure removes the temporary socket and, once renamed, Dir/agent.sock, so
// no socket is left that nobody listens on.
func (k *Keyring) up(uid, gid int) error {
	chown := k.chownFunc()
	if err := os.MkdirAll(k.Dir, 0o700); err != nil {
		return err
	}
	// Owner first, mode second: a user who owns the directory from an
	// earlier load cannot change its mode once root owns it.
	if err := chown(k.Dir, 0, 0); err != nil {
		return err
	}
	if err := os.Chmod(k.Dir, 0o700); err != nil {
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
	renamed := false
	if err == nil {
		err = os.Rename(tmp, k.Socket())
		renamed = err == nil
	}
	if err == nil {
		err = chown(k.Dir, uid, gid)
	}
	if err != nil {
		l.Close()
		os.Remove(tmp)
		if renamed {
			os.Remove(k.Socket())
		}
		return err
	}
	k.listener = l
	go k.serve(l)
	return nil
}

// chownFunc returns the chown Load and up set owners with.
func (k *Keyring) chownFunc() func(path string, uid, gid int) error {
	if k.chown == nil {
		// Lchown, since the user may own a directory left from before
		// and put a link in it.
		return os.Lchown
	}
	return k.chown
}

// down closes the listener and removes the socket and the directory. A
// directory that holds anything else, which its user can put there, is
// logged and left for the next load to reuse.
func (k *Keyring) down() error {
	if err := k.closeListener(); err != nil {
		return fmt.Errorf("ssh agent: %w", err)
	}
	if err := os.Remove(k.Socket()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("ssh agent: %w", err)
	}
	err := os.Remove(k.Dir)
	switch {
	case err == nil, errors.Is(err, fs.ErrNotExist):
		return nil
	case errors.Is(err, unix.ENOTEMPTY):
		log := k.log
		if log == nil {
			log = slog.Default()
		}
		log.Info("ssh agent directory left in place", "path", k.Dir, "reason", "not empty")
		return nil
	}
	return fmt.Errorf("ssh agent: %w", err)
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

// serve accepts connections on l until it is closed, serving each in its
// own goroutine with the ring current when it was accepted, so a protocol
// error on one never touches another. A connection accepted after l
// stopped being the listener is closed, never served a later set.
func (k *Keyring) serve(l net.Listener) {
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
		k.mu.Lock()
		ring, current := k.ring, k.listener == l
		k.mu.Unlock()
		if !current {
			conn.Close()
			continue
		}
		go func() {
			defer conn.Close()
			sshagent.ServeAgent(ring, conn)
		}()
	}
}
