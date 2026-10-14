package storage

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"

	"github.com/kenaucly/hvm/internal/run"
)

// Grow extends the ext4 image at path to sizeBytes offline.
func Grow(ctx context.Context, r run.Runner, path string, sizeBytes int64) error {
	if err := r.Run(ctx, "truncate", "-s", strconv.FormatInt(sizeBytes, 10), path); err != nil {
		return err
	}
	// resize2fs insists on a freshly checked filesystem. e2fsck exits 1 or 2
	// when it repaired something, which still leaves a clean filesystem.
	if err := r.Run(ctx, "e2fsck", "-f", "-p", path); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || (exitErr.ExitCode() != 1 && exitErr.ExitCode() != 2) {
			return fmt.Errorf("e2fsck %s: %w", path, err)
		}
	}
	return r.Run(ctx, "resize2fs", path)
}
