// Package vmm runs Firecracker microVMs under the Firecracker jailer.
package vmm

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
)

// DefaultChrootBase is the jailer's chroot base when JailConfig.ChrootBase is empty.
const DefaultChrootBase = "/srv/jailer"

// Paths of the kernel and root disk as Firecracker sees them inside the chroot.
const (
	KernelInJail = "/vmlinux"
	RootfsInJail = "/rootfs.ext4"
)

// socketInJail is the Firecracker API socket path inside the chroot.
const socketInJail = "/run/firecracker.socket"

// JailConfig describes one jailed Firecracker process.
type JailConfig struct {
	ID             string // the workspace name, already validated by spec
	JailerBin      string
	FirecrackerBin string
	ChrootBase     string // default "/srv/jailer"
	UID, GID       int
	KernelPath     string // on the host
	RootfsPath     string // on the host
}

// Jail is the host-side layout of a jailer chroot.
type Jail struct {
	Dir        string // <ChrootBase>/<basename(FirecrackerBin)>/<ID>, removed on cleanup
	Root       string // Dir + "/root"
	SocketPath string // Root + "/run/firecracker.socket"
}

func (cfg JailConfig) chrootBase() string {
	if cfg.ChrootBase == "" {
		return DefaultChrootBase
	}
	return cfg.ChrootBase
}

func (cfg JailConfig) jail() *Jail {
	dir := filepath.Join(cfg.chrootBase(), filepath.Base(cfg.FirecrackerBin), cfg.ID)
	root := filepath.Join(dir, "root")
	return &Jail{Dir: dir, Root: root, SocketPath: filepath.Join(root, socketInJail)}
}

// PrepareJail lays out a fresh chroot for cfg, replacing any previous one, with
// the kernel and root disk linked (or copied across filesystems) inside it.
// When running as root it hands the run directory and the root disk to
// cfg.UID:cfg.GID. The kernel is never chowned or chmodded: the link shares
// its inode with the host copy every VM uses.
func PrepareJail(cfg JailConfig) (*Jail, error) {
	j := cfg.jail()
	if err := os.RemoveAll(j.Dir); err != nil {
		return nil, fmt.Errorf("remove stale jail: %w", err)
	}
	run := filepath.Join(j.Root, "run")
	if err := os.MkdirAll(run, 0o755); err != nil {
		return nil, fmt.Errorf("create jail: %w", err)
	}
	if err := linkOrCopy(cfg.KernelPath, filepath.Join(j.Root, KernelInJail)); err != nil {
		return nil, fmt.Errorf("place kernel in jail: %w", err)
	}
	rootfs := filepath.Join(j.Root, RootfsInJail)
	if err := linkOrCopy(cfg.RootfsPath, rootfs); err != nil {
		return nil, fmt.Errorf("place rootfs in jail: %w", err)
	}
	if os.Geteuid() == 0 {
		for _, p := range []string{run, rootfs} {
			if err := os.Chown(p, cfg.UID, cfg.GID); err != nil {
				return nil, fmt.Errorf("chown jail: %w", err)
			}
		}
	}
	return j, nil
}

// JailerCommand returns the jailer invocation for cfg; the caller starts it.
func JailerCommand(cfg JailConfig) *exec.Cmd {
	return exec.Command(cfg.JailerBin,
		"--id", cfg.ID,
		"--exec-file", cfg.FirecrackerBin,
		"--uid", strconv.Itoa(cfg.UID),
		"--gid", strconv.Itoa(cfg.GID),
		"--chroot-base-dir", cfg.chrootBase(),
		"--cgroup-version", "2",
		"--", "--api-sock", socketInJail,
	)
}

// RemoveJail deletes the jail directory. A missing directory is not an error.
func RemoveJail(j *Jail) error {
	if err := os.RemoveAll(j.Dir); err != nil {
		return fmt.Errorf("remove jail: %w", err)
	}
	return nil
}

// linkOrCopy hard-links src to dst, falling back to a copy when they are on
// different filesystems.
func linkOrCopy(src, dst string) error {
	err := os.Link(src, dst)
	if errors.Is(err, syscall.EXDEV) {
		return copyFile(src, dst)
	}
	return err
}

// copyFile copies src to a new file dst with the same permission bits.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Chmod(info.Mode().Perm()); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
