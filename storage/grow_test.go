package storage_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/kenaucly/hvm/internal/run"
	"github.com/kenaucly/hvm/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var ctx = context.Background()

// exitErr returns the *exec.ExitError of a real process that exits with code.
func exitErr(t *testing.T, code int) error {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("needs sh")
	}
	err := exec.Command("sh", "-c", "exit "+strconv.Itoa(code)).Run()
	var ee *exec.ExitError
	require.True(t, errors.As(err, &ee), "sh -c exit %d: %v", code, err)
	return ee
}

// image creates a sparse file of size bytes in a temp directory and returns its path.
func image(t *testing.T, size int64) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "data.ext4")
	f, err := os.Create(path)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(size))
	require.NoError(t, f.Close())
	return path
}

func TestGrowCommands(t *testing.T) {
	path := image(t, 10<<30)
	f := &run.Fake{}
	require.NoError(t, storage.Grow(ctx, f, path, 20<<30))
	assert.Equal(t, []string{
		"truncate -s 21474836480 " + path,
		"e2fsck -f -p " + path,
		"resize2fs " + path,
	}, f.Calls)
}

func TestGrowRefusesToShrink(t *testing.T) {
	path := image(t, 20<<30)
	f := &run.Fake{}
	err := storage.Grow(ctx, f, path, 10<<30)
	assert.EqualError(t, err, "data.ext4 is 20 GiB on disk; refusing to shrink it to 10 GiB")
	assert.Empty(t, f.Calls, "nothing ran")
}

func TestGrowAtSizeCompletesHalfDoneGrow(t *testing.T) {
	path := image(t, 20<<30)
	f := &run.Fake{}
	require.NoError(t, storage.Grow(ctx, f, path, 20<<30))
	assert.Equal(t, []string{"e2fsck -f -p " + path, "resize2fs " + path}, f.Calls, "no truncate")
}

func TestGrowMissingImage(t *testing.T) {
	f := &run.Fake{}
	err := storage.Grow(ctx, f, filepath.Join(t.TempDir(), "data.ext4"), 1<<30)
	assert.ErrorIs(t, err, os.ErrNotExist)
	assert.Empty(t, f.Calls)
}

func TestGrowAcceptsFsckRepairs(t *testing.T) {
	path := image(t, 1<<29)
	// run.Exec wraps *exec.ExitError with %w; build one with a real exit status.
	for _, code := range []int{1, 2} {
		f := &run.Fake{Fail: map[string]error{"e2fsck": exitErr(t, code)}}
		assert.NoError(t, storage.Grow(ctx, f, path, 1<<30), code)
		assert.Len(t, f.Calls, 3)
	}
	f := &run.Fake{Fail: map[string]error{"e2fsck": exitErr(t, 4)}}
	err := storage.Grow(ctx, f, path, 1<<30)
	assert.ErrorContains(t, err, "exit status 4")
	assert.Len(t, f.Calls, 2, "resize2fs is not run")
}

func TestGrowFsckErrorNamesCommandOnce(t *testing.T) {
	path := image(t, 1<<29)
	f := &run.Fake{Fail: map[string]error{"e2fsck": errors.New("boom")}}
	err := storage.Grow(ctx, f, path, 1<<30)
	require.Error(t, err)
	assert.Equal(t, "boom", err.Error(), "run already names the command")
}
