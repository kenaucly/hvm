package storage_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/kenaucly/hvm/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrepareSeedMovesDirectoryOut(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "home", "dev"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "home", "dev", ".bashrc"), []byte("x"), 0o644))
	require.NoError(t, os.Chmod(filepath.Join(root, "home"), 0o751))
	seedDir := filepath.Join(filepath.Dir(root), "seed-"+filepath.Base(root))
	s, err := storage.PrepareSeed(root, seedDir, "/home", "1000:1000")
	require.NoError(t, err)
	assert.Equal(t, seedDir, s.Dir)
	assert.Equal(t, fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), s.Owner, "the directory's owner, not the default")
	assert.FileExists(t, filepath.Join(seedDir, "dev", ".bashrc"))
	entries, _ := os.ReadDir(filepath.Join(root, "home"))
	assert.Empty(t, entries, "the mount point is empty")
	info, _ := os.Stat(filepath.Join(root, "home"))
	assert.Equal(t, os.FileMode(0o751), info.Mode().Perm())
}

func TestPrepareSeedAbsentPath(t *testing.T) {
	root := t.TempDir()
	seedDir := filepath.Join(t.TempDir(), "seed")
	s, err := storage.PrepareSeed(root, seedDir, "/srv/data", "1000:1000")
	require.NoError(t, err)
	assert.Equal(t, seedDir, s.Dir)
	assert.Equal(t, "1000:1000", s.Owner)
	assert.DirExists(t, filepath.Join(root, "srv", "data"))
	entries, err := os.ReadDir(seedDir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestPrepareSeedRefusesFileSymlinkAndEscape(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "work"), nil, 0o644))
	require.NoError(t, os.Symlink("/", filepath.Join(root, "home")))
	require.NoError(t, os.Mkdir(filepath.Join(root, "srv"), 0o755))
	require.NoError(t, os.Symlink("..", filepath.Join(root, "srv", "up")))
	for _, m := range []string{"/work", "/home", "/srv/up/x"} {
		_, err := storage.PrepareSeed(root, filepath.Join(t.TempDir(), "seed"), m, "0:0")
		assert.ErrorIs(t, err, storage.ErrSeed, m)
		assert.EqualError(t, err, "data mount "+m+" is not a directory in the image", m)
	}
	_, err := os.Lstat(filepath.Join(root, "home"))
	assert.NoError(t, err, "nothing was moved")
}

func TestLookupUser(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "etc"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "etc", "passwd"),
		[]byte("root:x:0:0:root:/root:/bin/sh\ndev:x:1001:1002:Dev:/home/dev:/bin/bash\n"), 0o644))
	owner, err := storage.LookupUser(root, "dev")
	require.NoError(t, err)
	assert.Equal(t, "1001:1002", owner)
	owner, err = storage.LookupUser(root, "")
	require.NoError(t, err)
	assert.Equal(t, "0:0", owner)
	_, err = storage.LookupUser(root, "nobody")
	assert.EqualError(t, err, `default user "nobody" not found in the image`)
	_, err = storage.LookupUser(t.TempDir(), "")
	assert.NoError(t, err, "root needs no passwd file")
}
