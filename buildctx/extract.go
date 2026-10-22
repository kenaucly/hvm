// Package buildctx moves a Docker build context between the CLI and the
// daemon as a tar stream: Pack writes it honouring .dockerignore, and Extract
// unpacks an untrusted stream without ever writing outside its target.
// Digest names a stream's content, so a changed context can be told apart.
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
	x, err := newExtractor(dir, maxBytes)
	if err != nil {
		return err
	}
	defer x.root.Close()
	return walk(r, x.visit)
}

// walk reads the tar stream r and calls visit for each entry with its header,
// its cleaned name and its body. It skips global headers and rejects, before
// visit sees them, an entry naming a path outside the context and any entry
// that is not a regular file, a directory or a symlink. An error from visit
// stops the walk and is returned wrapped with the entry's name.
func walk(r io.Reader, visit func(h *tar.Header, name string, body io.Reader) error) error {
	tr := tar.NewReader(r)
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
		switch h.Typeflag {
		case tar.TypeDir, tar.TypeReg, tar.TypeSymlink:
		default:
			return fmt.Errorf("buildctx: entry %q: unsupported entry type", name)
		}
		if err := visit(h, name, tr); err != nil {
			return fmt.Errorf("buildctx: entry %q: %w", name, err)
		}
	}
}

// extractor writes the entries walk visits under root, counting the bytes of
// regular files against max.
type extractor struct {
	root       *os.Root
	max, total int64
}

// newExtractor opens dir as the root of an extractor; the caller closes it.
func newExtractor(dir string, maxBytes int64) (*extractor, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("buildctx: %w", err)
	}
	return &extractor{root: root, max: maxBytes}, nil
}

// visit extracts one entry; it fails with ErrTooLarge once the regular files
// add up to more than the extractor's limit.
func (x *extractor) visit(h *tar.Header, name string, body io.Reader) error {
	mode := fs.FileMode(h.Mode) & 0o777
	switch h.Typeflag {
	case tar.TypeDir:
		return extractDir(x.root, name, mode)
	case tar.TypeReg:
		if h.Size > x.max-x.total {
			return ErrTooLarge
		}
		n, err := extractFile(x.root, name, mode, io.LimitReader(body, x.max-x.total+1))
		x.total += n
		if err == nil && x.total > x.max {
			return ErrTooLarge
		}
		return err
	default: // tar.TypeSymlink, the only other type walk lets through
		return extractSymlink(x.root, name, h.Linkname)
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
