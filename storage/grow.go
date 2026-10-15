package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	"github.com/kenaucly/hvm/internal/run"
)

// Grow extends the ext4 image at path to sizeBytes offline. An image already
// larger is refused before any command runs, so a record that lags the file
// can never shrink it; one already at sizeBytes is checked and resized
// without truncate, which completes a grow that stopped halfway.
func Grow(ctx context.Context, r run.Runner, path string, sizeBytes int64) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if size := info.Size(); size > sizeBytes {
		return fmt.Errorf("%s is %d GiB on disk; refusing to shrink it to %d GiB", filepath.Base(path), size>>30, sizeBytes>>30)
	}
	if info.Size() < sizeBytes {
		if err := r.Run(ctx, "truncate", "-s", strconv.FormatInt(sizeBytes, 10), path); err != nil {
			return err
		}
	}
	// resize2fs insists on a freshly checked filesystem. e2fsck exits 1 or 2
	// when it repaired something, which still leaves a clean filesystem.
	// The error goes back as it is: run already names the command.
	if err := r.Run(ctx, "e2fsck", "-f", "-p", path); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || (exitErr.ExitCode() != 1 && exitErr.ExitCode() != 2) {
			return err
		}
	}
	return r.Run(ctx, "resize2fs", path)
}
