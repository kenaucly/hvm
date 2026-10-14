package storage_test

import (
	"context"
	"errors"
	"os/exec"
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

func TestGrowCommands(t *testing.T) {
	f := &run.Fake{}
	require.NoError(t, storage.Grow(ctx, f, "/d/data.ext4", 20<<30))
	assert.Equal(t, []string{
		"truncate -s 21474836480 /d/data.ext4",
		"e2fsck -f -p /d/data.ext4",
		"resize2fs /d/data.ext4",
	}, f.Calls)
}

func TestGrowAcceptsFsckRepairs(t *testing.T) {
	// run.Exec wraps *exec.ExitError with %w; build one with a real exit status.
	for _, code := range []int{1, 2} {
		f := &run.Fake{Fail: map[string]error{"e2fsck": exitErr(t, code)}}
		assert.NoError(t, storage.Grow(ctx, f, "/d/data.ext4", 1<<30), code)
		assert.Len(t, f.Calls, 3)
	}
	f := &run.Fake{Fail: map[string]error{"e2fsck": exitErr(t, 4)}}
	err := storage.Grow(ctx, f, "/d/data.ext4", 1<<30)
	assert.ErrorContains(t, err, "e2fsck /d/data.ext4: ")
	assert.Len(t, f.Calls, 2, "resize2fs is not run")
}
