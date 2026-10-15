package agent

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

// errUnsupported is what the real resolve, mountinfo and mount return where
// the agent cannot mount: everywhere but Linux.
var errUnsupported = errors.New("mount: unsupported on " + runtime.GOOS)

// setupMu serialises Mount and WriteSecrets across sessions: hvmd resends
// Setup when a reply is late, and a second session reading the mount table
// while a slow mount(2) is still running would stack a second mount on the
// first, as two writers of the secret set would interleave their files and
// sweeps.
var setupMu sync.Mutex

// LabelMounter mounts by filesystem label on Linux; elsewhere every Mount
// fails "mount: unsupported on <GOOS>". Its zero value is the real one; the
// fields replace parts of it in tests.
type LabelMounter struct {
	// resolve returns the device holding the filesystem labelled label.
	resolve func(label string) (dev string, err error)
	// mountinfo opens the mount table, in /proc/self/mountinfo format.
	mountinfo func() (io.ReadCloser, error)
	// mount mounts the ext4 filesystem on dev at the existing path.
	mount func(dev, path string) error
}

// Mount mounts the ext4 filesystem labelled label at path, creating path,
// and returns nil when path is already mounted from that very device. A path
// already mounted from another device is an error. An existing path is
// matched against the mount table by its target, symlinks resolved. One
// Mount runs at a time.
func (m LabelMounter) Mount(label, path string) error {
	setupMu.Lock()
	defer setupMu.Unlock()
	resolve, mountinfo, mount := m.resolve, m.mountinfo, m.mount
	if resolve == nil {
		resolve = resolveLabel
	}
	if mountinfo == nil {
		mountinfo = openMountinfo
	}
	if mount == nil {
		mount = mountExt4
	}

	dev, err := resolve(label)
	if errors.Is(err, errUnsupported) {
		return err
	}
	if err != nil {
		return fmt.Errorf("label %s: %w", label, err)
	}
	target := path
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		target = resolved
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("mount %s: %w", path, err)
	}
	r, err := mountinfo()
	if err != nil {
		return fmt.Errorf("mount %s: %w", path, err)
	}
	src, ok := mountedFrom(r, target)
	_ = r.Close()
	if ok {
		if src == dev {
			return nil
		}
		return fmt.Errorf("mount %s: already mounted from %s", path, src)
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return fmt.Errorf("mount %s: %w", path, err)
	}
	if err := mount(dev, target); err != nil {
		return fmt.Errorf("mount %s: %w", path, err)
	}
	return nil
}

// mountedFrom reads a mount table in /proc/self/mountinfo format and returns
// the source of the mount at path, the last one when mounts are stacked
// there. Field 4 of a line is the root of the mount within its filesystem
// and field 5 the mount point; past the "-" separator come the filesystem
// type and the source. Only a line whose root is / counts: a bind mount of
// a subdirectory at path is not the filesystem itself.
func mountedFrom(r io.Reader, path string) (source string, ok bool) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 5 || fields[3] != "/" || unescapeMountinfo(fields[4]) != path {
			continue
		}
		for i := 5; i+2 < len(fields); i++ {
			if fields[i] == "-" {
				source, ok = unescapeMountinfo(fields[i+2]), true
				break
			}
		}
	}
	return source, ok
}

// unescapeMountinfo undoes the octal escapes, such as \040 for a space, that
// the kernel writes in mountinfo fields.
func unescapeMountinfo(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// Where the ext4 volume label sits: 16 bytes at offset 0x78 of the
// superblock, which starts 1024 bytes into the device.
const (
	labelOffset = 1024 + 0x78
	labelLen    = 16
)

// labelOf returns the ext4 volume label in sb, the first bytes of a device,
// up to its first NUL; "" when sb is too short to hold it.
func labelOf(sb []byte) string {
	if len(sb) < labelOffset+labelLen {
		return ""
	}
	label := sb[labelOffset : labelOffset+labelLen]
	if i := bytes.IndexByte(label, 0); i >= 0 {
		label = label[:i]
	}
	return string(label)
}
