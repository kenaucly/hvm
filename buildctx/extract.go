// Package buildctx moves a Docker build context between the CLI and the
// daemon as a tar stream: Pack writes it honouring .dockerignore, and Extract
// unpacks an untrusted stream without ever writing outside its target.
package buildctx

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// ErrTooLarge is returned by Extract when the regular files in the stream
// add up to more than its byte limit.
var ErrTooLarge = errors.New("build context exceeds size limit")

// Extract unpacks the tar stream r into dir, which must already exist. Only
// regular files, directories and symlinks are accepted; every entry must name
// a path inside dir. Every path is resolved through an os.Root on dir, so a
// symlink in the stream that points outside the tree makes a later write
// through it fail, never a write on the host. Symlink targets are stored
// verbatim and never resolved. Modes keep only the permission bits; owners
// and mtimes are not preserved. When the regular files total more than
// maxBytes, Extract fails with ErrTooLarge.
func Extract(r io.Reader, dir string, maxBytes int64) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("buildctx: %w", err)
	}
	defer root.Close()
	tr := tar.NewReader(r)
	var total int64
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("buildctx: %w", err)
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name := path.Clean(strings.TrimSuffix(h.Name, "/"))
		// filepath.IsLocal accepts ".", which is also what path.Clean makes of "".
		if name == "." || !filepath.IsLocal(name) {
			return fmt.Errorf("buildctx: entry %q: path escapes the context", h.Name)
		}
		mode := fs.FileMode(h.Mode) & 0o777
		switch h.Typeflag {
		case tar.TypeDir:
			err = extractDir(root, name, mode)
		case tar.TypeReg:
			if h.Size > maxBytes-total {
				return fmt.Errorf("buildctx: entry %q: %w", name, ErrTooLarge)
			}
			var n int64
			n, err = extractFile(root, name, mode, io.LimitReader(tr, maxBytes-total+1))
			total += n
			if err == nil && total > maxBytes {
				return fmt.Errorf("buildctx: entry %q: %w", name, ErrTooLarge)
			}
		case tar.TypeSymlink:
			err = extractSymlink(root, name, h.Linkname)
		default:
			return fmt.Errorf("buildctx: entry %q: unsupported entry type", name)
		}
		if err != nil {
			return fmt.Errorf("buildctx: entry %q: %w", name, err)
		}
	}
}

// extractDir creates the directory name and any missing parents.
func extractDir(root *os.Root, name string, mode fs.FileMode) error {
	if err := mkdirAll(root, path.Dir(name)); err != nil {
		return err
	}
	if err := root.Mkdir(name, mode); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

// extractFile creates name, which must not exist yet, and copies r into it.
// It returns the number of bytes written.
func extractFile(root *os.Root, name string, mode fs.FileMode, r io.Reader) (int64, error) {
	if err := mkdirAll(root, path.Dir(name)); err != nil {
		return 0, err
	}
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return n, err
}

// extractSymlink creates name as a symlink to target. os.Root has no Symlink,
// so the link is made with symlinkat(2) on the parent directory opened
// through the root; the target string is never resolved.
func extractSymlink(root *os.Root, name, target string) error {
	parent := path.Dir(name)
	if err := mkdirAll(root, parent); err != nil {
		return err
	}
	d, err := root.OpenFile(parent, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := unix.Symlinkat(target, int(d.Fd()), path.Base(name)); err != nil {
		return &os.LinkError{Op: "symlinkat", Old: target, New: name, Err: err}
	}
	return nil
}

// mkdirAll creates the slash-separated rel and its parents under root, one
// component at a time; existing entries are left alone.
func mkdirAll(root *os.Root, rel string) error {
	if rel == "." {
		return nil
	}
	cur := ""
	for _, part := range strings.Split(rel, "/") {
		cur = path.Join(cur, part)
		if err := root.Mkdir(cur, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return nil
}
