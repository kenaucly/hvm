package storage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/kenaucly/hvm/internal/run"
)

// ErrDiskTooSmall reports that the root tree does not fit the requested disk.
var ErrDiskTooSmall = errors.New("disk too small for image")

// maxFillPercent is how much of the disk the tree's file data may use,
// leaving room for ext4 metadata.
const maxFillPercent = 85

// Ext4Options names the filesystem and owns its root directory.
type Ext4Options struct {
	Label string // mkfs.ext4 -L
	Owner string // "uid:gid" for -E root_owner
}

// rootOptions is what RootExt4Options returns; unexported so that no
// caller can change it.
var rootOptions = Ext4Options{Label: "hvm-root", Owner: "0:0"}

// RootExt4Options makes a root disk: label hvm-root owned by root.
func RootExt4Options() Ext4Options { return rootOptions }

// DataLabel is the label of every data disk.
const DataLabel = "hvm-data"

// MakeExt4 creates a sparse ext4 image of sizeBytes at outPath populated
// from rootDir, labelled and with its root directory owned as opts says. Any
// existing file at outPath is unlinked and replaced by a new one, never
// written in place. It fails with ErrDiskTooSmall before touching
// outPath when the regular files under rootDir exceed 85% of sizeBytes.
func MakeExt4(ctx context.Context, r run.Runner, rootDir, outPath string, sizeBytes int64, opts Ext4Options) error {
	used, err := treeSize(rootDir)
	if err != nil {
		return err
	}
	if used > sizeBytes*maxFillPercent/100 {
		return fmt.Errorf("%w: image content is %.1f MiB, more than %d%% of the %.1f MiB disk",
			ErrDiskTooSmall, mib(used), maxFillPercent, mib(sizeBytes))
	}
	// Unlink rather than overwrite: the old image's blocks are not reused,
	// and a Firecracker that still has it open keeps its own inode.
	if err := os.Remove(outPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// Owner-only: PrepareJail hands this inode to the VM's uid, and other
	// users of the host have no business reading a workspace's disk.
	f, err := os.OpenFile(outPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil { // exactly 0600 whatever the umask
		f.Close()
		return err
	}
	if err := f.Truncate(sizeBytes); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return r.Run(ctx, "mkfs.ext4", "-F", "-q", "-L", opts.Label, "-E", "root_owner="+opts.Owner, "-d", rootDir, outPath)
}

// treeSize sums the sizes of regular files under root. A missing root is
// empty.
func treeSize(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == root && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("size %s: %w", root, err)
	}
	return total, nil
}

func mib(n int64) float64 { return float64(n) / (1 << 20) }
