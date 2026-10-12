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
// replaced by a regular file.
func Finalize(rootDir string, id GuestIdentity) error {
	var resolv, dnsLines strings.Builder
	for _, ip := range id.DNS {
		fmt.Fprintf(&resolv, "nameserver %s\n", ip)
		fmt.Fprintf(&dnsLines, "DNS=%s\n", ip)
	}
	files := []struct {
		rel     string
		content string
		mode    fs.FileMode
	}{
		{"etc/hostname", id.Hostname + "\n", 0o644},
		{"etc/hosts", "127.0.0.1 localhost\n127.0.1.1 " + id.Hostname + "\n", 0o644},
		{"etc/resolv.conf", resolv.String(), 0o644},
		{"etc/machine-id", "", 0o444}, // systemd fills it on first boot
		{"etc/systemd/network/10-eth0.network",
			"[Match]\nName=eth0\n\n[Network]\nAddress=" + id.Addr.String() + "\nGateway=" + id.Gateway.String() + "\n" + dnsLines.String(), 0o644},
	}
	for _, f := range files {
		if err := replaceFile(filepath.Join(rootDir, f.rel), f.content, f.mode); err != nil {
			return fmt.Errorf("finalize %s: %w", f.rel, err)
		}
	}
	return nil
}

// replaceFile removes whatever is at path (without following a symlink) and
// creates a fresh regular file with content and mode, creating parent dirs.
func replaceFile(path, content string, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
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
