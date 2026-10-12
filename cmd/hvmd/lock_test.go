package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestLockDataDirIsExclusive(t *testing.T) {
	dir := t.TempDir()
	f, err := lockDataDir(dir)
	require.NoError(t, err)
	info, err := os.Stat(filepath.Join(dir, "hvmd.lock"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	// Another open file description, as a second hvmd would have, cannot
	// take the lock while f holds it.
	other, err := os.Open(filepath.Join(dir, "hvmd.lock"))
	require.NoError(t, err)
	defer other.Close()
	assert.ErrorIs(t, unix.Flock(int(other.Fd()), unix.LOCK_EX|unix.LOCK_NB), unix.EWOULDBLOCK)
	_, err = lockDataDir(dir)
	assert.EqualError(t, err, "another hvmd holds "+dir)

	require.NoError(t, f.Close())
	f, err = lockDataDir(dir)
	require.NoError(t, err, "the lock is free once its holder closes it")
	require.NoError(t, f.Close())
}

func TestLockDataDirMissingDirectory(t *testing.T) {
	_, err := lockDataDir(filepath.Join(t.TempDir(), "absent"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}
