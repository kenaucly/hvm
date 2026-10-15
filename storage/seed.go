package storage

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// ErrSeed reports that the mount path cannot seed a data disk.
var ErrSeed = errors.New("data mount is not a directory in the image")

// seedError is ErrSeed for one mount path.
type seedError struct{ mount string }

func (e *seedError) Error() string {
	return "data mount " + e.mount + " is not a directory in the image"
}

func (e *seedError) Is(target error) bool { return target == ErrSeed }

// ErrNoUser is matched by LookupUser's error for a name absent from passwd.
var ErrNoUser = errors.New("default user not found in the image")

// userError is ErrNoUser for one user name.
type userError struct{ name string }

func (e *userError) Error() string {
	return fmt.Sprintf("default user %q not found in the image", e.name)
}

func (e *userError) Is(target error) bool { return target == ErrNoUser }

// Seed is what a data disk is populated from.
type Seed struct {
	Dir   string // a directory to pass to mkfs.ext4 -d
	Owner string // "uid:gid" of the filesystem root
}

// PrepareSeed takes the directory at mount out of the tree at rootDir into
// seedDir, a sibling path on the same filesystem that must not exist, and
// leaves an empty directory with the same mode and owner at mount as the
// mount point. A mount path that is absent is created, seedDir is created
// empty, and Owner is what defaultOwner returns; defaultOwner is called only
// then, and its error is returned as it is. Every component of mount is
// checked with Lstat: a symlink anywhere in it, or a file, is ErrSeed
// wrapped as "data mount /home is not a directory in the image".
func PrepareSeed(rootDir, seedDir, mount string, defaultOwner func() (string, error)) (Seed, error) {
	rel := strings.TrimPrefix(filepath.Clean("/"+mount), "/")
	if rel == "" {
		return Seed{}, &seedError{mount}
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return Seed{}, fmt.Errorf("seed %s: %w", mount, err)
	}
	defer root.Close()
	cur := ""
	for _, part := range strings.Split(rel, "/") {
		cur = filepath.Join(cur, part)
		info, err := root.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			return absentSeed(root, rel, seedDir, defaultOwner)
		}
		if err != nil {
			return Seed{}, fmt.Errorf("seed %s: %w", mount, err)
		}
		if !info.IsDir() { // Lstat: a symlink is not a directory
			return Seed{}, &seedError{mount}
		}
	}
	// No component is a symlink, so the plain path stays inside rootDir.
	path := filepath.Join(rootDir, rel)
	info, err := os.Stat(path)
	if err != nil {
		return Seed{}, fmt.Errorf("seed %s: %w", mount, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return Seed{}, fmt.Errorf("seed %s: no owner for %s", mount, path)
	}
	if err := os.Rename(path, seedDir); err != nil {
		return Seed{}, fmt.Errorf("seed %s: %w", mount, err)
	}
	if err := root.Mkdir(rel, info.Mode().Perm()); err != nil {
		return Seed{}, fmt.Errorf("seed %s: %w", mount, err)
	}
	// Chmod after Mkdir: the umask may have narrowed the mode, and Mkdir
	// takes no setgid or sticky bit.
	if err := os.Chmod(path, info.Mode()&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky)); err != nil {
		return Seed{}, fmt.Errorf("seed %s: %w", mount, err)
	}
	if err := os.Chown(path, int(st.Uid), int(st.Gid)); err != nil {
		return Seed{}, fmt.Errorf("seed %s: %w", mount, err)
	}
	return Seed{Dir: seedDir, Owner: fmt.Sprintf("%d:%d", st.Uid, st.Gid)}, nil
}

// absentSeed creates the mount point rel under root and an empty seedDir,
// which must not exist yet, owned as defaultOwner says.
func absentSeed(root *os.Root, rel, seedDir string, defaultOwner func() (string, error)) (Seed, error) {
	owner, err := defaultOwner()
	if err != nil {
		return Seed{}, err
	}
	if err := mkdirAll(root, rel); err != nil {
		return Seed{}, fmt.Errorf("seed /%s: %w", rel, err)
	}
	if err := os.Mkdir(seedDir, 0o755); err != nil {
		return Seed{}, fmt.Errorf("seed /%s: %w", rel, err)
	}
	return Seed{Dir: seedDir, Owner: owner}, nil
}

// LookupUser returns "uid:gid" of name from rootDir's etc/passwd, read
// through an os.Root; "" is root, "0:0". A name that is not there is
// `default user "dev" not found in the image`, matching ErrNoUser.
func LookupUser(rootDir, name string) (string, error) {
	if name == "" {
		return "0:0", nil
	}
	notFound := &userError{name}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return "", fmt.Errorf("lookup user %s: %w", name, err)
	}
	defer root.Close()
	f, err := root.Open("etc/passwd")
	if errors.Is(err, fs.ErrNotExist) {
		return "", notFound
	}
	if err != nil {
		return "", fmt.Errorf("lookup user %s: %w", name, err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Split(sc.Text(), ":")
		if len(fields) < 4 || fields[0] != name {
			continue
		}
		uid, uerr := strconv.ParseUint(fields[2], 10, 32)
		gid, gerr := strconv.ParseUint(fields[3], 10, 32)
		if uerr != nil || gerr != nil {
			return "", fmt.Errorf("default user %q has a malformed passwd entry", name)
		}
		return fmt.Sprintf("%d:%d", uid, gid), nil
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("lookup user %s: %w", name, err)
	}
	return "", notFound
}
