// Package vmm runs Firecracker microVMs under the Firecracker jailer.
package vmm

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// ErrInvalidJail reports a jail ID or Firecracker binary that would put the
// jail directory somewhere other than its own <base>/<exec>/<id>.
var ErrInvalidJail = errors.New("invalid jail")

// DefaultChrootBase is the jailer's chroot base when JailConfig.ChrootBase is empty.
const DefaultChrootBase = "/srv/jailer"

// Paths of the kernel and root disk as Firecracker sees them inside the chroot.
const (
	KernelInJail = "/vmlinux"
	RootfsInJail = "/rootfs.ext4"
)

// DataInJail is the data disk's path as Firecracker sees it.
const DataInJail = "/data.ext4"

// socketInJail is the Firecracker API socket path inside the chroot.
const socketInJail = "/run/firecracker.socket"

// VsockInJail is the vsock Unix socket Firecracker creates inside the chroot.
const VsockInJail = "/run/vsock.socket"

// LogInJail is the Firecracker log file inside the chroot, for --log-path.
const LogInJail = "/firecracker.log"

// JailConfig describes one jailed Firecracker process.
type JailConfig struct {
	ID             string // the workspace name; must not be empty, "." or ".." or contain "/"
	JailerBin      string
	FirecrackerBin string // must be non-empty; its base name is a path component of the jail
	ChrootBase     string // default "/srv/jailer"
	UID, GID       int
	KernelPath     string // on the host
	RootfsPath     string // on the host; hard-linked into the jail and, as root, chowned to UID:GID
	DataPath       string // on the host; hard-linked into the jail and, as root, chowned to UID:GID; empty means no data disk
}

// Jail is the host-side layout of a jailer chroot.
type Jail struct {
	Dir        string // <ChrootBase>/<basename(FirecrackerBin)>/<ID>, removed on cleanup
	Root       string // Dir + "/root"
	SocketPath string // Root + "/run/firecracker.socket"
	LogPath    string // Root + "/firecracker.log"
	VsockPath  string // Root + "/run/vsock.socket"

	id, execName string // the two components Dir ends with; checked by RemoveJail
}

// checkName rejects a value that would not be exactly one path component.
func checkName(what, name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, os.PathSeparator) {
		return fmt.Errorf("%w: %s %q", ErrInvalidJail, what, name)
	}
	return nil
}

// validate checks that cfg's jail directory is <base>/<exec>/<id> with both
// exec and id single path components and base an absolute path below /, so
// removing it cannot reach anything else.
func (cfg JailConfig) validate() error {
	if err := checkName("ID", cfg.ID); err != nil {
		return err
	}
	if cfg.FirecrackerBin == "" {
		return fmt.Errorf("%w: empty FirecrackerBin", ErrInvalidJail)
	}
	if err := checkName("FirecrackerBin base name", filepath.Base(cfg.FirecrackerBin)); err != nil {
		return err
	}
	if base := cfg.chrootBase(); !filepath.IsAbs(base) || filepath.Clean(base) == "/" {
		return fmt.Errorf("%w: ChrootBase %q must be an absolute path other than /", ErrInvalidJail, base)
	}
	return nil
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
	return &Jail{
		Dir:        dir,
		Root:       root,
		SocketPath: filepath.Join(root, socketInJail),
		LogPath:    filepath.Join(root, LogInJail),
		VsockPath:  filepath.Join(root, VsockInJail),
		id:         cfg.ID,
		execName:   filepath.Base(cfg.FirecrackerBin),
	}
}

// JailFor returns cfg's jail layout without touching anything on disk; the
// result is a valid RemoveJail argument. It returns ErrInvalidJail for a cfg
// PrepareJail would refuse.
func JailFor(cfg JailConfig) (*Jail, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg.jail(), nil
}

// PrepareJail lays out a fresh chroot for cfg, replacing any previous one, with
// the kernel and root disk linked (or copied across filesystems) inside it
// and an empty LogPath file, mode 0600. When cfg.DataPath is set, the data
// disk is placed at DataInJail the same way as the root disk. When running as
// root it hands the run directory, the root disk, the data disk and the log
// file to cfg.UID:cfg.GID. The kernel is never chowned or chmodded: the link
// shares its inode with the host copy every VM uses.
//
// The root and data disks, by contrast, are hard-linked when they can be, so
// chowning them changes the owner of the caller's cfg.RootfsPath and
// cfg.DataPath themselves. If PrepareJail fails part way it leaves Dir behind;
// the next PrepareJail or RemoveJail for the same config removes it. A cfg
// that fails validation returns ErrInvalidJail before anything on disk is
// touched.
func PrepareJail(cfg JailConfig) (*Jail, error) {
	j, err := JailFor(cfg)
	if err != nil {
		return nil, err
	}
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
	owned := []string{run, rootfs}
	if cfg.DataPath != "" {
		data := filepath.Join(j.Root, DataInJail)
		if err := linkOrCopy(cfg.DataPath, data); err != nil {
			return nil, fmt.Errorf("place data disk in jail: %w", err)
		}
		owned = append(owned, data)
	}
	if err := createEmpty(j.LogPath, 0o600); err != nil {
		return nil, fmt.Errorf("create firecracker log: %w", err)
	}
	if os.Geteuid() == 0 {
		for _, p := range append(owned, j.LogPath) {
			if err := os.Chown(p, cfg.UID, cfg.GID); err != nil {
				return nil, fmt.Errorf("chown jail: %w", err)
			}
		}
	}
	return j, nil
}

// JailerArgs returns the jailer argv for cfg, the jailer binary first; the
// caller runs it. It returns ErrInvalidJail for a cfg PrepareJail would refuse.
func JailerArgs(cfg JailConfig) ([]string, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return []string{cfg.JailerBin,
		"--id", cfg.ID,
		"--exec-file", cfg.FirecrackerBin,
		"--uid", strconv.Itoa(cfg.UID),
		"--gid", strconv.Itoa(cfg.GID),
		"--chroot-base-dir", cfg.chrootBase(),
		"--cgroup-version", "2",
		"--", "--api-sock", socketInJail,
	}, nil
}

// RemoveJail deletes the jail directory. A missing directory is not an error.
// It returns ErrInvalidJail, touching nothing, for a Jail that was not built
// from a valid JailConfig (Dir must end in <exec>/<id>, both single components).
func RemoveJail(j *Jail) error {
	if err := checkJail(j); err != nil {
		return err
	}
	if err := os.RemoveAll(j.Dir); err != nil {
		return fmt.Errorf("remove jail: %w", err)
	}
	return nil
}

// checkJail returns ErrInvalidJail for a Jail that was not built from a valid
// JailConfig: Dir must end in <exec>/<id>, both single components.
func checkJail(j *Jail) error {
	if j == nil {
		return fmt.Errorf("%w: nil jail", ErrInvalidJail)
	}
	if err := checkName("ID", j.id); err != nil {
		return err
	}
	if err := checkName("FirecrackerBin base name", j.execName); err != nil {
		return err
	}
	if filepath.Base(j.Dir) != j.id || filepath.Base(filepath.Dir(j.Dir)) != j.execName {
		return fmt.Errorf("%w: dir %q does not end in %s/%s", ErrInvalidJail, j.Dir, j.execName, j.id)
	}
	return nil
}

// linkFile is os.Link; tests replace it to take the copy path.
var linkFile = os.Link

// renameFile is os.Rename; tests replace it to take the copy path.
var renameFile = os.Rename

// linkOrCopy hard-links src to dst, falling back to a copy when they are on
// different filesystems.
func linkOrCopy(src, dst string) error {
	err := linkFile(src, dst)
	if errors.Is(err, syscall.EXDEV) {
		return copyFile(src, dst)
	}
	return err
}

// createEmpty creates path as an empty file with exactly mode perm,
// truncating it if it exists; the explicit Chmod keeps the umask out of it.
func createEmpty(path string, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	return f.Close()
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
