package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// lockDataDir takes an exclusive flock on <dataDir>/hvmd.lock, creating the
// file with mode 0600 if it is missing, so that only one hvmd at a time
// reconciles and serves the workspaces under dataDir. It fails at once with
// "another hvmd holds <dataDir>" when another process holds the lock. The
// lock lasts until the returned file is closed or the process exits; the
// caller keeps the file referenced until then.
func lockDataDir(dataDir string) (*os.File, error) {
	path := filepath.Join(dataDir, "hvmd.lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("another hvmd holds %s", dataDir)
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return f, nil
}
