// Package storage turns a flattened rootfs tarball into a bootable ext4 root
// disk.
package storage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/kenaucly/hvm/internal/run"
	"golang.org/x/sys/unix"
)

// GuestIdentity is the per-workspace identity written into the guest's /etc.
type GuestIdentity struct {
	Hostname string
	DNS      []string
}

// ExtractTar unpacks tarPath into destDir, keeping numeric ownership,
// permissions and xattrs (file capabilities). It needs root to do so.
func ExtractTar(ctx context.Context, r run.Runner, tarPath, destDir string) error {
	return r.Run(ctx, "tar", "--numeric-owner", "--xattrs", "--xattrs-include=*", "-xpf", tarPath, "-C", destDir)
}

// Finalize writes the guest identity files into the extracted tree at
// rootDir. BuildKit bind-mounts /etc/hosts and /etc/resolv.conf during RUN,
// so a Dockerfile cannot set them. Any existing file or symlink at these
// paths is replaced by a regular file. Every path is resolved through an
// os.Root on rootDir, so a symlinked directory in the image that points
// outside the tree (such as an absolute etc -> /elsewhere) is an error, never
// a write on the host.
func Finalize(rootDir string, id GuestIdentity) error {
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return fmt.Errorf("finalize: %w", err)
	}
	defer root.Close()
	for _, f := range IdentityFiles(id) {
		if err := WriteFile(root, f.Rel, f.Content, f.Mode); err != nil {
			return fmt.Errorf("finalize %s: %w", f.Rel, err)
		}
	}
	return nil
}

// IdentityFile is one file under /etc that carries the guest's identity.
type IdentityFile struct {
	Rel     string // "etc/hostname"
	Content string
	Mode    fs.FileMode
}

// IdentityFiles renders the four files Finalize writes for id, in Finalize's
// order: etc/hostname, etc/hosts, etc/resolv.conf, etc/machine-id.
func IdentityFiles(id GuestIdentity) []IdentityFile {
	var resolv strings.Builder
	for _, ip := range id.DNS {
		fmt.Fprintf(&resolv, "nameserver %s\n", ip)
	}
	return []IdentityFile{
		{"etc/hostname", id.Hostname + "\n", 0o644},
		{"etc/hosts", "127.0.0.1 localhost\n::1 localhost ip6-localhost ip6-loopback\n127.0.1.1 " + id.Hostname + "\n", 0o644},
		{"etc/resolv.conf", resolv.String(), 0o644},
		{"etc/machine-id", "", 0o444}, // systemd fills it on first boot
	}
}

// WriteFile replaces whatever is at rel under root, a symlink there
// included and never followed, with a regular file holding content with
// mode, creating parent dirs. It writes rel+".tmp", removing a stale one a
// crash left first, and renames it over rel within rel's directory, so a
// reader always finds either the old file or the new one. A directory at
// rel fails the rename and stays, and the .tmp is removed. Finalize and
// the guest agent share it.
func WriteFile(root *os.Root, rel, content string, mode fs.FileMode) error {
	dir := filepath.Dir(rel)
	if err := mkdirAll(root, dir); err != nil {
		return err
	}
	tmp := rel + ".tmp"
	if err := root.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	if err == nil {
		err = f.Chmod(mode) // umask may have narrowed mode
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = renameIn(root, dir, filepath.Base(tmp), filepath.Base(rel))
	}
	if err != nil {
		root.Remove(tmp)
		return err
	}
	return nil
}

// renameIn renames from to to in dir under root through a descriptor on
// dir opened through root (os.Root has no Rename before Go 1.25), so the
// rename stays in the directory the file was written in.
func renameIn(root *os.Root, dir, from, to string) error {
	d, err := root.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	rc, err := d.SyscallConn()
	if err != nil {
		return err
	}
	var rerr error
	if err := rc.Control(func(fd uintptr) { rerr = unix.Renameat(int(fd), from, int(fd), to) }); err != nil {
		return err
	}
	if rerr != nil {
		return &os.LinkError{Op: "rename", Old: filepath.Join(dir, from), New: filepath.Join(dir, to), Err: rerr}
	}
	return nil
}

// mkdirAll creates dir under root one component at a time (os.Root has no
// MkdirAll before Go 1.25). An existing component must be a directory, or a
// symlink to one that stays inside root.
func mkdirAll(root *os.Root, dir string) error {
	cur := ""
	for _, part := range strings.Split(filepath.ToSlash(dir), "/") {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		err := root.Mkdir(cur, 0o755)
		if err == nil {
			continue
		}
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
		info, err := root.Stat(cur)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%s: not a directory", cur)
		}
	}
	return nil
}
