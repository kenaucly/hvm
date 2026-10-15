// Package vmm runs Firecracker microVMs under the Firecracker jailer.
package vmm

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/kenaucly/hvm/internal/fscopy"
)

// ErrInvalidJail reports a jail ID or Firecracker binary that would put the
// jail directory somewhere other than its own <base>/<exec>/<id>.
var ErrInvalidJail = errors.New("invalid jail")

// ErrJailFilesystem reports a root or data disk on another filesystem than
// the jail, which PrepareJail could only copy into it, losing the guest's
// writes when the jail is removed.
var ErrJailFilesystem = errors.New("jail and disks on different filesystems")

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

// PrepareJail lays out a fresh chroot for cfg, replacing any previous one,
// with the kernel linked (or copied across filesystems) inside it, the root
// disk hard-linked inside it and an empty LogPath file, mode 0600. When
// cfg.DataPath is set, the data disk is hard-linked at DataInJail the same
// way as the root disk. When running as root it hands the run directory, the
// root disk, the data disk and the log file to cfg.UID:cfg.GID. The kernel is
// never chowned or chmodded: the link shares its inode with the host copy
// every VM uses.
//
// The root and data disks are hard-linked, never copied: the guest writes to
// them and the jail is removed at stop and at suspend, so a copy would lose
// every write. A disk on another filesystem than the jail, or one the kernel
// refuses to link across mounts, is refused with ErrJailFilesystem. Chowning
// the disks changes the owner of the caller's cfg.RootfsPath and cfg.DataPath
// themselves. If PrepareJail fails after creating Dir it removes Dir again,
// best effort; whatever is left the next PrepareJail or RemoveJail for the
// same config removes. A cfg that fails validation returns ErrInvalidJail
// before anything on disk is touched.
func PrepareJail(cfg JailConfig) (_ *Jail, err error) {
	j, err := JailFor(cfg)
	if err != nil {
		return nil, err
	}
	if err := os.RemoveAll(j.Dir); err != nil {
		return nil, fmt.Errorf("remove stale jail: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(j.Dir)
		}
	}()
	run := filepath.Join(j.Root, "run")
	if err := os.MkdirAll(run, 0o755); err != nil {
		return nil, fmt.Errorf("create jail: %w", err)
	}
	if err := linkOrCopy(cfg.KernelPath, filepath.Join(j.Root, KernelInJail)); err != nil {
		return nil, fmt.Errorf("place kernel in jail: %w", err)
	}
	rootfs := filepath.Join(j.Root, RootfsInJail)
	if err := placeDisk("rootfs", cfg.RootfsPath, rootfs); err != nil {
		return nil, err
	}
	owned := []string{run, rootfs}
	if cfg.DataPath != "" {
		data := filepath.Join(j.Root, DataInJail)
		if err := placeDisk("data disk", cfg.DataPath, data); err != nil {
			return nil, err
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

// placeDisk hard-links the disk src to dst, whose directory exists. A src
// on another filesystem than that directory, or one link refuses with EXDEV
// as it does across two mounts of one filesystem, is ErrJailFilesystem,
// prefixed with dst's base name and followed by the remedy; any other error
// is prefixed with "place <what> in jail".
func placeDisk(what, src, dst string) error {
	refuse := fmt.Errorf("%s: %w; put --jailer-dir on the filesystem of --data-dir", filepath.Base(dst), ErrJailFilesystem)
	jailDev, err := fileDev(filepath.Dir(dst))
	if err != nil {
		return fmt.Errorf("place %s in jail: %w", what, err)
	}
	diskDev, err := fileDev(src)
	if err != nil {
		return fmt.Errorf("place %s in jail: %w", what, err)
	}
	if jailDev != diskDev {
		return refuse
	}
	if err := linkFile(src, dst); err != nil {
		if errors.Is(err, syscall.EXDEV) {
			return refuse
		}
		return fmt.Errorf("place %s in jail: %w", what, err)
	}
	return nil
}

// fileDev returns the device of the filesystem path is on; tests replace it.
var fileDev = func(path string) (uint64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("stat %s: no device", path)
	}
	return uint64(st.Dev), nil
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

// linkFile is os.Link; tests replace it to fail the link.
var linkFile = os.Link

// renameFile is os.Rename; tests replace it to take the copy path.
var renameFile = os.Rename

// linkOrCopy hard-links src to dst, falling back to a copy when they are on
// different filesystems. It places the read-only kernel and snapshot files,
// never a disk the guest writes: see placeDisk.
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
	if err := fscopy.CopySparse(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Chmod(info.Mode().Perm()); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
