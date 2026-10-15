package storage_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/kenaucly/hvm/internal/run"
	"github.com/kenaucly/hvm/storage"
	"github.com/kenaucly/hvm/storage/storagetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFSSizeReadsSuperblock(t *testing.T) {
	path := image(t, 30<<30)
	require.NoError(t, storagetest.WriteSuperblock(path, 20<<30))
	got, err := storage.FSSize(path)
	require.NoError(t, err)
	assert.Equal(t, int64(20)<<30, got, "the filesystem, not the file")
}

func TestFSSizeHighBlockCount(t *testing.T) {
	path := image(t, 1<<20)
	require.NoError(t, storagetest.WriteSuperblock(path, 20<<40)) // 20 TiB: past 2^32 blocks
	got, err := storage.FSSize(path)
	require.NoError(t, err)
	assert.Equal(t, int64(20)<<40, got)
}

func TestFSSizeNoFilesystem(t *testing.T) {
	path := image(t, 1<<20)
	_, err := storage.FSSize(path)
	assert.EqualError(t, err, "data.ext4: no ext4 filesystem")
	_, err = storage.FSSize(filepath.Join(t.TempDir(), "missing.ext4"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

// TestFSSizeRealImage pins the superblock reading against the real tools: a
// truncate alone leaves the filesystem's size, resize2fs moves it.
func TestFSSizeRealImage(t *testing.T) {
	for _, tool := range []string{"mkfs.ext4", "resize2fs", "e2fsck"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("needs " + tool)
		}
	}
	path := image(t, 64<<20)
	require.NoError(t, exec.Command("mkfs.ext4", "-F", "-q", path).Run())
	got, err := storage.FSSize(path)
	require.NoError(t, err)
	assert.Equal(t, int64(64)<<20, got)

	require.NoError(t, os.Truncate(path, 128<<20))
	got, err = storage.FSSize(path)
	require.NoError(t, err)
	assert.Equal(t, int64(64)<<20, got, "a truncate alone does not grow the filesystem")

	require.NoError(t, storage.Grow(ctx, run.Exec{}, path, 128<<20))
	got, err = storage.FSSize(path)
	require.NoError(t, err)
	assert.Equal(t, int64(128)<<20, got)
}

func TestNeedsGrow(t *testing.T) {
	path := image(t, 30<<30)
	require.NoError(t, storagetest.WriteSuperblock(path, 20<<30))
	need, err := storage.NeedsGrow(path, 30<<30)
	require.NoError(t, err)
	assert.True(t, need, "file at size, filesystem short: a grow cut off before resize2fs")
	need, err = storage.NeedsGrow(path, 40<<30)
	require.NoError(t, err)
	assert.True(t, need)

	require.NoError(t, storagetest.WriteSuperblock(path, 30<<30))
	need, err = storage.NeedsGrow(path, 30<<30)
	require.NoError(t, err)
	assert.False(t, need, "filesystem fills the request")

	_, err = storage.NeedsGrow(path, 25<<30)
	assert.EqualError(t, err, "data.ext4 is 30 GiB on disk; refusing to shrink it to 25 GiB", "Grow's own refusal")
}
