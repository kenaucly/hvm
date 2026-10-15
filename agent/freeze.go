package agent

import (
	"errors"
	"fmt"
	"syscall"
)

// The FIFREEZE and FITHAW ioctl requests of linux/fs.h, which
// golang.org/x/sys/unix does not define: _IOWR('X', 119, int) and
// _IOWR('X', 120, int), that is direction 3 << 30, size 4 << 16, type 'X'
// 0x58 << 8 and number 119 or 120.
const (
	fiFreeze uint = 0xc0045877
	fiThaw   uint = 0xc0045878
)

// Freezer flushes and freezes filesystems for a Freeze request and thaws
// them for a Thaw.
type Freezer interface {
	// Freeze calls sync(2), then FIFREEZE on each path in order. A path
	// already frozen is fine. Errors read "freeze /home: <errno text>".
	Freeze(paths []string) error
	// Thaw calls FITHAW on each path in order. A path not frozen is fine.
	// Errors read "thaw /home: <errno text>".
	Thaw(paths []string) error
}

// FSFreezer is the real Freezer on Linux; elsewhere every ioctl fails
// "mount: unsupported on <GOOS>". Its zero value is the real one; the
// fields replace parts of it in tests.
type FSFreezer struct {
	// sync flushes every filesystem.
	sync func()
	// ioctl opens path O_RDONLY|O_DIRECTORY and issues req on it with an
	// int argument of 0.
	ioctl func(path string, req uint) error
}

// Freeze syncs every filesystem, then freezes the filesystem mounted at
// each path in order, stopping at the first failure. EBUSY, a filesystem
// already frozen, counts as done. It holds setupMu, so a freeze never
// interleaves with a Setup's mounting.
func (z FSFreezer) Freeze(paths []string) error {
	setupMu.Lock()
	defer setupMu.Unlock()
	sync, ioctl := z.sync, z.ioctl
	if sync == nil {
		sync = fsSync
	}
	if ioctl == nil {
		ioctl = fsIoctl
	}
	sync()
	for _, p := range paths {
		if err := ioctl(p, fiFreeze); err != nil && !errors.Is(err, syscall.EBUSY) {
			return fmt.Errorf("freeze %s: %w", p, err)
		}
	}
	return nil
}

// Thaw thaws the filesystem mounted at each path in order, stopping at the
// first failure. EINVAL, a filesystem not frozen, counts as done. It holds
// setupMu, as Freeze does.
func (z FSFreezer) Thaw(paths []string) error {
	setupMu.Lock()
	defer setupMu.Unlock()
	ioctl := z.ioctl
	if ioctl == nil {
		ioctl = fsIoctl
	}
	for _, p := range paths {
		if err := ioctl(p, fiThaw); err != nil && !errors.Is(err, syscall.EINVAL) {
			return fmt.Errorf("thaw %s: %w", p, err)
		}
	}
	return nil
}
