package vmm

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/kenaucly/hvm/internal/fscopy"
)

// Paths of the snapshot state and memory files as Firecracker sees them
// inside the chroot.
const (
	SnapshotStateInJail  = "/snapshot/vmstate"
	SnapshotMemoryInJail = "/snapshot/memory"
)

// SnapshotDir returns <dir>/snapshot, where a workspace keeps its snapshot.
func SnapshotDir(dir string) string {
	return filepath.Join(dir, "snapshot")
}

// SnapshotFiles returns the state and memory file paths under SnapshotDir(dir).
func SnapshotFiles(dir string) (state, memory string) {
	d := SnapshotDir(dir)
	return filepath.Join(d, filepath.Base(SnapshotStateInJail)), filepath.Join(d, filepath.Base(SnapshotMemoryInJail))
}

// jailSnapshotDir returns root/snapshot in j, the directory Firecracker
// writes a snapshot to and loads one from.
func jailSnapshotDir(j *Jail) string {
	return filepath.Join(j.Root, filepath.Dir(SnapshotStateInJail))
}

// PrepareSnapshotDir makes root/snapshot in j, mode 0700, owned by uid:gid
// when running as root; an existing one is emptied. It returns
// ErrInvalidJail, touching nothing, for a Jail RemoveJail would refuse.
func PrepareSnapshotDir(j *Jail, uid, gid int) error {
	if err := checkJail(j); err != nil {
		return err
	}
	d := jailSnapshotDir(j)
	if err := os.RemoveAll(d); err != nil {
		return fmt.Errorf("remove stale snapshot dir: %w", err)
	}
	if err := os.Mkdir(d, 0o700); err != nil {
		return fmt.Errorf("create snapshot dir: %w", err)
	}
	if err := os.Chmod(d, 0o700); err != nil {
		return fmt.Errorf("create snapshot dir: %w", err)
	}
	if os.Geteuid() == 0 {
		if err := os.Chown(d, uid, gid); err != nil {
			return fmt.Errorf("chown snapshot dir: %w", err)
		}
	}
	return nil
}

// TakeSnapshot moves vmstate and memory from j's root/snapshot into
// SnapshotDir(dir), replacing any previous one, making the directory 0700 and
// each file 0600, all owned by root when running as root. Each file is
// renamed, or copied when the rename crosses filesystems. Anything but a
// regular file at either jail path fails with "<name>: not a regular file",
// and a file with more than one link with "<name>: hard linked"; a symlink is
// never followed. The files and the directory are fsynced before it returns.
// On any failure SnapshotDir(dir) is removed. On success the emptied
// root/snapshot is removed too, best effort: a failure
// there is ignored, since the snapshot is complete by then and removing the
// jail removes the directory anyway. It returns ErrInvalidJail, touching
// nothing, for a Jail RemoveJail would refuse.
func TakeSnapshot(j *Jail, dir string) (err error) {
	if err := checkJail(j); err != nil {
		return err
	}
	out := SnapshotDir(dir)
	if err := os.RemoveAll(out); err != nil {
		return fmt.Errorf("remove stale snapshot: %w", err)
	}
	if err := os.Mkdir(out, 0o700); err != nil {
		return fmt.Errorf("create snapshot dir: %w", err)
	}
	defer func() {
		if err != nil {
			os.RemoveAll(out)
		}
	}()
	if err := os.Chmod(out, 0o700); err != nil {
		return fmt.Errorf("create snapshot dir: %w", err)
	}
	if os.Geteuid() == 0 {
		if err := os.Chown(out, 0, 0); err != nil {
			return fmt.Errorf("chown snapshot dir: %w", err)
		}
	}
	for _, in := range []string{SnapshotStateInJail, SnapshotMemoryInJail} {
		name := filepath.Base(in)
		if err := moveOut(filepath.Join(j.Root, in), filepath.Join(out, name), name); err != nil {
			return err
		}
	}
	if err := syncDir(out); err != nil {
		return fmt.Errorf("sync snapshot dir: %w", err)
	}
	_ = removeAll(jailSnapshotDir(j))
	return nil
}

// removeAll is os.RemoveAll for TakeSnapshot's final removal, a variable so
// that tests can make it fail.
var removeAll = os.RemoveAll

// syncDir fsyncs the directory at path so that the entries in it are
// durable; a variable so that tests can make it fail.
var syncDir = func(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		d.Close()
		return err
	}
	return d.Close()
}

// PlaceSnapshot links, or copies across filesystems, SnapshotFiles(dir) into
// j's root/snapshot, made afresh as PrepareSnapshotDir does, and hands the
// files to uid:gid when running as root. A hard link shares its inode with
// the file under SnapshotDir(dir), so the chown changes that file's owner
// too, as it does for the disks. It returns ErrInvalidJail, touching nothing,
// for a Jail RemoveJail would refuse.
func PlaceSnapshot(j *Jail, dir string, uid, gid int) error {
	if err := PrepareSnapshotDir(j, uid, gid); err != nil {
		return err
	}
	state, memory := SnapshotFiles(dir)
	for _, f := range []struct{ src, in string }{
		{state, SnapshotStateInJail},
		{memory, SnapshotMemoryInJail},
	} {
		dst := filepath.Join(j.Root, f.in)
		if err := linkOrCopy(f.src, dst); err != nil {
			return fmt.Errorf("place snapshot in jail: %w", err)
		}
		if os.Geteuid() == 0 {
			if err := os.Chown(dst, uid, gid); err != nil {
				return fmt.Errorf("chown snapshot: %w", err)
			}
		}
	}
	return nil
}

// moveOut moves the regular file src to the new path dst, renaming it or,
// across filesystems, copying it and removing src, then settles dst.
func moveOut(src, dst, name string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return notRegular(name)
	}
	if err := oneLink(info, name); err != nil {
		return err
	}
	err = renameFile(src, dst)
	if errors.Is(err, syscall.EXDEV) {
		if err := copyRegular(src, dst, name); err != nil {
			return err
		}
		err = os.Remove(src)
	}
	if err != nil {
		return err
	}
	return settle(dst, name)
}

// copyRegular copies src to a new file dst, mode 0600, refusing anything but
// a regular file without following a symlink or blocking on a FIFO.
func copyRegular(src, dst, name string) error {
	in, err := openRegular(src, name)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := fscopy.CopySparse(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// settle makes path, which must be a regular file, mode 0600 and, when
// running as root, owned by root, through the open file so that nothing
// swapped in at path is followed, and fsyncs it so that the new mode and
// owner, and a copy's data, are durable.
func settle(path, name string) error {
	f, err := openRegular(path, name)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Chmod(0o600); err != nil {
		return err
	}
	if os.Geteuid() == 0 {
		if err := f.Chown(0, 0); err != nil {
			return err
		}
	}
	return f.Sync()
}

// openRegular opens path for reading with O_NOFOLLOW and O_NONBLOCK and
// returns "<name>: not a regular file" for a symlink or anything else but a
// regular file, and "<name>: hard linked" for one with more than one link.
func openRegular(path, name string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, notRegular(name)
	}
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, notRegular(name)
	}
	if err := oneLink(info, name); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func notRegular(name string) error {
	return fmt.Errorf("%s: not a regular file", name)
}

// oneLink returns "<name>: hard linked" when info is a file with more than
// one link, so that a move never takes one name of a file still reachable at
// another path. The files TakeSnapshot moves always have one link:
// PlaceSnapshot hard-links <dir>/snapshot/* into the jail at a resume, but
// PrepareSnapshotDir makes the jail's snapshot/ afresh before the next create
// and TakeSnapshot removes the old <dir>/snapshot before the move; a renamed
// file keeps its single link and a copy is a new file. When info carries no
// Stat_t it returns nil.
func oneLink(info os.FileInfo, name string) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Nlink == 1 {
		return nil
	}
	return fmt.Errorf("%s: hard linked", name)
}
