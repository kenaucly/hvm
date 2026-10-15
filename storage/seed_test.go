package storage_test

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/kenaucly/hvm/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// owner returns a defaultOwner func that always gives o.
func owner(o string) func() (string, error) {
	return func() (string, error) { return o, nil }
}

func TestPrepareSeedMovesDirectoryOut(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "home", "dev"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "home", "dev", ".bashrc"), []byte("x"), 0o644))
	require.NoError(t, os.Chmod(filepath.Join(root, "home"), 0o751))
	seedDir := filepath.Join(filepath.Dir(root), "seed-"+filepath.Base(root))
	s, err := storage.PrepareSeed(root, seedDir, "/home", owner("1000:1000"))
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
	s, err := storage.PrepareSeed(root, seedDir, "/srv/data", owner("1000:1000"))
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
		_, err := storage.PrepareSeed(root, filepath.Join(t.TempDir(), "seed"), m, owner("0:0"))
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

func TestLookupUserMissingIsErrNoUser(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "etc"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "etc", "passwd"),
		[]byte("root:x:0:0:root:/root:/bin/sh\n"), 0o644))
	_, err := storage.LookupUser(root, "dev")
	assert.ErrorIs(t, err, storage.ErrNoUser)
	assert.EqualError(t, err, `default user "dev" not found in the image`)
	_, err = storage.LookupUser(t.TempDir(), "dev")
	assert.ErrorIs(t, err, storage.ErrNoUser, "no passwd file at all")
	assert.EqualError(t, err, `default user "dev" not found in the image`)
}

func TestPrepareSeedLooksUpOwnerOnlyWhenAbsent(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "home"), 0o755))
	never := func() (string, error) {
		t.Fatal("defaultOwner called for a mount present in the image")
		return "", nil
	}
	s, err := storage.PrepareSeed(root, filepath.Join(t.TempDir(), "seed"), "/home", never)
	require.NoError(t, err)
	assert.Equal(t, fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), s.Owner)

	s, err = storage.PrepareSeed(root, filepath.Join(t.TempDir(), "seed"), "/srv/data", owner("7:7"))
	require.NoError(t, err)
	assert.Equal(t, "7:7", s.Owner)

	boom := errors.New("boom")
	_, err = storage.PrepareSeed(t.TempDir(), filepath.Join(t.TempDir(), "seed"), "/srv/data",
		func() (string, error) { return "", boom })
	assert.Equal(t, boom, err, "the owner's error is returned as it is")
}

func TestPrepareSeedRefusesExistingSeedDir(t *testing.T) {
	root := t.TempDir()
	seedDir := filepath.Join(t.TempDir(), "seed")
	require.NoError(t, os.Mkdir(seedDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "leftover"), []byte("x"), 0o644))
	_, err := storage.PrepareSeed(root, seedDir, "/srv/data", owner("0:0"))
	assert.Error(t, err, "a leftover seed directory is never seeded from")
}

func TestPrepareSeedRestoresSpecialBits(t *testing.T) {
	for _, tc := range []struct {
		dir  string
		mode fs.FileMode
		bit  fs.FileMode
	}{
		{"home", 0o775 | fs.ModeSetgid, fs.ModeSetgid},
		{"work", 0o777 | fs.ModeSticky, fs.ModeSticky},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, tc.dir)
			require.NoError(t, os.Mkdir(path, 0o755))
			require.NoError(t, os.Chmod(path, tc.mode))
			info, err := os.Stat(path)
			require.NoError(t, err)
			if info.Mode()&tc.bit == 0 {
				t.Skipf("chmod %v did not take as this user", tc.mode)
			}
			_, err = storage.PrepareSeed(root, filepath.Join(t.TempDir(), "seed"), "/"+tc.dir, owner("0:0"))
			require.NoError(t, err)
			info, err = os.Stat(path)
			require.NoError(t, err)
			assert.Equal(t, tc.mode.Perm(), info.Mode().Perm())
			assert.NotZero(t, info.Mode()&tc.bit, "the special bit is kept on the mount point")
		})
	}
}
