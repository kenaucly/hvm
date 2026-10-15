// Package fscopy copies files, as reflinks where the filesystem shares
// extents and otherwise keeping holes.
package fscopy

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// seekData is f.Seek(off, SEEK_DATA), a variable so that tests can take the
// fallback for a filesystem without SEEK_DATA.
var seekData = func(f *os.File, off int64) (int64, error) {
	return f.Seek(off, unix.SEEK_DATA)
}

// CopySparse copies src, read from offset 0, into dst, written from offset 0,
// leaving the holes of src as holes in dst: it walks the data extents with
// SEEK_DATA and SEEK_HOLE, copies each at its own offset and truncates dst to
// the length of src, so that a trailing hole keeps the length. On a
// filesystem without SEEK_DATA it copies everything once with io.Copy.
func CopySparse(dst, src *os.File) error {
	info, err := src.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	for off := int64(0); off < size; {
		data, err := seekData(src, off)
		if errors.Is(err, unix.ENXIO) {
			break
		}
		if off == 0 && (errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOTSUP)) {
			if _, err := src.Seek(0, io.SeekStart); err != nil {
				return err
			}
			_, err := io.Copy(dst, src)
			return err
		}
		if err != nil {
			return err
		}
		hole, err := src.Seek(data, unix.SEEK_HOLE)
		if err != nil {
			return err
		}
		hole = min(hole, size)
		if hole <= data {
			break
		}
		if _, err := src.Seek(data, io.SeekStart); err != nil {
			return err
		}
		if _, err := dst.Seek(data, io.SeekStart); err != nil {
			return err
		}
		if _, err := io.CopyN(dst, src, hole-data); err != nil {
			return err
		}
		off = hole
	}
	return dst.Truncate(size)
}

// clone is the FICLONE ioctl, making dst share the extents of src, a variable
// so that tests can take either branch on any filesystem.
var clone = func(dst, src *os.File) error {
	return unix.IoctlFileClone(int(dst.Fd()), int(src.Fd()))
}

// Clone copies src to dst, which must not exist, as a reflink (FICLONE) when the
// filesystem supports it and otherwise sparsely. dst is written under a ".tmp"
// suffix, fsynced, renamed into place, and its directory fsynced; dst gets 0600.
func Clone(dst, src string) error {
	if _, err := os.Lstat(dst); err == nil {
		// EEXIST reads "file exists" and is fs.ErrExist to errors.Is.
		return fmt.Errorf("%s: %w", dst, unix.EEXIST)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := fill(out, in, dst); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return syncDir(filepath.Dir(dst))
}

// fill copies in into out, a reflink when the filesystem supports one and
// otherwise with CopySparse, sets its mode to 0600 and fsyncs it. dst names
// the final file in an error.
func fill(out, in *os.File, dst string) error {
	if err := clone(out, in); err != nil {
		if !errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.EXDEV) &&
			!errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOTTY) {
			return fmt.Errorf("clone %s: %w", dst, err)
		}
		if err := CopySparse(out, in); err != nil {
			return err
		}
	}
	if err := out.Chmod(0o600); err != nil {
		return err
	}
	return out.Sync()
}

// syncDir fsyncs the directory dir, making a rename in it durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		d.Close()
		return err
	}
	return d.Close()
}
