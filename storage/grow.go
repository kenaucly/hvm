package storage

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	"github.com/kenaucly/hvm/internal/run"
)

// FSSize returns the size in bytes of the ext4 filesystem in the image at
// path, read from its superblock: the block count times the block size. It
// can be smaller than the file when a grow was cut off after the truncate
// and before resize2fs finished. A file without an ext4 superblock is an
// error; only the primary superblock is read, so an image whose primary is
// damaged fails here rather than being repaired by Grow's e2fsck.
func FSSize(path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	sb := make([]byte, 1024)
	if _, err := f.ReadAt(sb, 1024); err != nil && !errors.Is(err, io.EOF) {
		return 0, err
	}
	if binary.LittleEndian.Uint16(sb[0x38:]) != 0xEF53 {
		return 0, fmt.Errorf("%s: no ext4 filesystem", filepath.Base(path))
	}
	blocks := uint64(binary.LittleEndian.Uint32(sb[0x04:]))
	if binary.LittleEndian.Uint32(sb[0x60:])&0x80 != 0 { // 64bit: the high half counts
		blocks |= uint64(binary.LittleEndian.Uint32(sb[0x150:])) << 32
	}
	return int64(blocks << (10 + binary.LittleEndian.Uint32(sb[0x18:]))), nil
}

// NeedsGrow reports whether the ext4 image at path must grow to hold
// sizeBytes: its filesystem is smaller, whether or not the file already is.
// A file larger than sizeBytes is refused with Grow's error, since growing
// it would shrink it.
func NeedsGrow(path string, sizeBytes int64) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	if info.Size() > sizeBytes {
		return false, shrinkError(path, info.Size(), sizeBytes)
	}
	fs, err := FSSize(path)
	if err != nil {
		return false, err
	}
	return fs < sizeBytes, nil
}

// ShrinkError is Grow's and NeedsGrow's refusal of an image file already
// larger than the size asked for.
type ShrinkError struct {
	Name       string // the image's file name, such as data.ext4
	Size, Want int64  // the file's size and the size asked for, in bytes
}

func (e *ShrinkError) Error() string {
	return fmt.Sprintf("%s is %d GiB on disk; refusing to shrink it to %d GiB", e.Name, e.Size>>30, e.Want>>30)
}

// shrinkError refuses to grow the image at path, size bytes long, to the
// smaller want.
func shrinkError(path string, size, want int64) error {
	return &ShrinkError{Name: filepath.Base(path), Size: size, Want: want}
}

// Grow extends the ext4 image at path to sizeBytes offline. An image already
// larger is refused before any command runs, so a record that lags the file
// can never shrink it; one already at sizeBytes is checked and resized
// without truncate, which completes a grow that stopped halfway.
func Grow(ctx context.Context, r run.Runner, path string, sizeBytes int64) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Size() > sizeBytes {
		return shrinkError(path, info.Size(), sizeBytes)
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
