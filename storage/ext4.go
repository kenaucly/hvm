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

// MakeExt4 creates a sparse ext4 image of sizeBytes at outPath populated
// from rootDir. It fails with ErrDiskTooSmall before touching outPath when
// the regular files under rootDir exceed 85% of sizeBytes.
func MakeExt4(ctx context.Context, r run.Runner, rootDir, outPath string, sizeBytes int64) error {
	used, err := treeSize(rootDir)
	if err != nil {
		return err
	}
	if used > sizeBytes*maxFillPercent/100 {
		return fmt.Errorf("%w: image content is %.1f MiB, more than %d%% of the %.1f MiB disk",
			ErrDiskTooSmall, mib(used), maxFillPercent, mib(sizeBytes))
	}
	f, err := os.OpenFile(outPath, os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Truncate(outPath, sizeBytes); err != nil {
		return err
	}
	return r.Run(ctx, "mkfs.ext4", "-F", "-q", "-L", "hvm-root", "-E", "root_owner=0:0", "-d", rootDir, outPath)
}

// treeSize sums the sizes of regular files under root. A missing root is empty.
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
