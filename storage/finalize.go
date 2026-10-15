// Package storage turns a flattened rootfs tarball into a bootable ext4 root disk.
package storage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	"github.com/kenaucly/hvm/internal/run"
)

// GuestIdentity is the per-workspace identity written into the guest's /etc.
type GuestIdentity struct {
	Hostname string
	Addr     netip.Prefix // guest address with /30, e.g. 172.16.0.2/30
	Gateway  netip.Addr   // e.g. 172.16.0.1
	DNS      []string
}

// ExtractTar unpacks tarPath into destDir, keeping numeric ownership,
// permissions and xattrs (file capabilities). It needs root to do so.
func ExtractTar(ctx context.Context, r run.Runner, tarPath, destDir string) error {
	return r.Run(ctx, "tar", "--numeric-owner", "--xattrs", "--xattrs-include=*", "-xpf", tarPath, "-C", destDir)
}

// Finalize writes the guest identity files into the extracted tree at rootDir.
// BuildKit bind-mounts /etc/hosts and /etc/resolv.conf during RUN, so a
// Dockerfile cannot set them. Any existing file or symlink at these paths is
// replaced by a regular file. Every path is resolved through an os.Root on
// rootDir, so a symlinked directory in the image that points outside the tree
// (such as an absolute etc -> /elsewhere) is an error, never a write on the host.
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

// IdentityFiles renders the five files Finalize writes for id, in Finalize's order:
// etc/hostname, etc/hosts, etc/resolv.conf, etc/machine-id, etc/systemd/network/10-eth0.network.
func IdentityFiles(id GuestIdentity) []IdentityFile {
	var resolv, dnsLines strings.Builder
	for _, ip := range id.DNS {
		fmt.Fprintf(&resolv, "nameserver %s\n", ip)
		fmt.Fprintf(&dnsLines, "DNS=%s\n", ip)
	}
	return []IdentityFile{
		{"etc/hostname", id.Hostname + "\n", 0o644},
		{"etc/hosts", "127.0.0.1 localhost\n::1 localhost ip6-localhost ip6-loopback\n127.0.1.1 " + id.Hostname + "\n", 0o644},
		{"etc/resolv.conf", resolv.String(), 0o644},
		{"etc/machine-id", "", 0o444}, // systemd fills it on first boot
		{"etc/systemd/network/10-eth0.network",
			"[Match]\nName=eth0\n\n[Network]\nAddress=" + id.Addr.String() + "\nGateway=" + id.Gateway.String() + "\n" + dnsLines.String(), 0o644},
	}
}

// WriteFile removes whatever is at rel under root (without following a
// symlink there) and creates a fresh regular file with content and mode,
// creating parent dirs. Finalize and the guest agent share it.
func WriteFile(root *os.Root, rel, content string, mode fs.FileMode) error {
	if err := mkdirAll(root, filepath.Dir(rel)); err != nil {
		return err
	}
	if err := root.Remove(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil { // umask may have narrowed mode
		f.Close()
		return err
	}
	return f.Close()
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
