package vmm

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSnapshotPathsAndJailConstants(t *testing.T) {
	assert.Equal(t, "/d/snapshot", SnapshotDir("/d"))
	state, memory := SnapshotFiles("/d")
	assert.Equal(t, "/d/snapshot/vmstate", state)
	assert.Equal(t, "/d/snapshot/memory", memory)
	assert.Equal(t, "/snapshot/vmstate", SnapshotStateInJail)
	assert.Equal(t, "/snapshot/memory", SnapshotMemoryInJail)
}

func TestPrepareSnapshotDirEmptiesAndModes(t *testing.T) {
	j := snapshotJail(t)
	inJail := filepath.Join(j.Root, "snapshot")
	require.NoError(t, os.MkdirAll(inJail, 0o755))
	stale := filepath.Join(inJail, "memory")
	require.NoError(t, os.WriteFile(stale, []byte("stale"), 0o644))

	require.NoError(t, PrepareSnapshotDir(j, 10007, 10007))
	assert.NoFileExists(t, stale)
	info, err := os.Lstat(inJail)
	require.NoError(t, err)
	assert.True(t, info.IsDir())
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	if os.Geteuid() == 0 {
		assert.Equal(t, uint32(10007), info.Sys().(*syscall.Stat_t).Uid)
		assert.Equal(t, uint32(10007), info.Sys().(*syscall.Stat_t).Gid)
	}
}

func TestTakeSnapshotRenames(t *testing.T) {
	j := snapshotJail(t)
	dir := t.TempDir()
	writeJailSnapshot(t, j)

	require.NoError(t, TakeSnapshot(j, dir))
	assertTakenSnapshot(t, j, dir)
}

func TestTakeSnapshotCopiesAcrossFilesystems(t *testing.T) {
	orig := renameFile
	t.Cleanup(func() { renameFile = orig })
	renameFile = func(oldpath, newpath string) error {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
	}
	j := snapshotJail(t)
	dir := t.TempDir()
	writeJailSnapshot(t, j)

	require.NoError(t, TakeSnapshot(j, dir))
	assertTakenSnapshot(t, j, dir)
}

func TestTakeSnapshotKeepsSnapshotWhenJailDirStays(t *testing.T) {
	orig := removeAll
	t.Cleanup(func() { removeAll = orig })
	removeAll = func(string) error { return syscall.EACCES }
	j := snapshotJail(t)
	dir := t.TempDir()
	writeJailSnapshot(t, j)

	require.NoError(t, TakeSnapshot(j, dir))
	state, memory := SnapshotFiles(dir)
	assert.FileExists(t, state)
	assert.FileExists(t, memory)
	assert.DirExists(t, filepath.Join(j.Root, "snapshot"), "left for the jail's removal")
}

func TestTakeSnapshotRefusesSymlinkAndFIFO(t *testing.T) {
	j := snapshotJail(t)
	dir := t.TempDir()
	writeJailSnapshot(t, j)
	memory := filepath.Join(j.Root, SnapshotMemoryInJail)
	target := filepath.Join(t.TempDir(), "target")
	require.NoError(t, os.WriteFile(target, []byte("target"), 0o644))
	require.NoError(t, os.Remove(memory))
	require.NoError(t, os.Symlink(target, memory))
	assert.EqualError(t, TakeSnapshot(j, dir), "memory: not a regular file")
	assert.NoDirExists(t, SnapshotDir(dir))
	assertUntouched(t, target)

	writeJailSnapshot(t, j)
	require.NoError(t, os.Remove(memory))
	if err := syscall.Mkfifo(memory, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	assert.EqualError(t, TakeSnapshot(j, dir), "memory: not a regular file")
	assert.NoDirExists(t, SnapshotDir(dir))
}

func TestTakeSnapshotCopyRefusesSymlinkAndFIFO(t *testing.T) {
	// The copy fallback meets a symlink or a FIFO swapped in after the Lstat
	// check and must refuse it on the open file.
	target := filepath.Join(t.TempDir(), "target")
	require.NoError(t, os.WriteFile(target, []byte("target"), 0o644))
	orig := renameFile
	t.Cleanup(func() { renameFile = orig })
	for _, kind := range []string{"symlink", "fifo"} {
		j := snapshotJail(t)
		dir := t.TempDir()
		writeJailSnapshot(t, j)
		memory := filepath.Join(j.Root, SnapshotMemoryInJail)
		var swapErr error
		renameFile = func(oldpath, newpath string) error {
			if oldpath == memory {
				swapErr = os.Remove(memory)
				if swapErr == nil && kind == "symlink" {
					swapErr = os.Symlink(target, memory)
				} else if swapErr == nil {
					swapErr = syscall.Mkfifo(memory, 0o600)
				}
			}
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
		}
		err := TakeSnapshot(j, dir)
		if swapErr != nil {
			t.Skipf("swap in %s: %v", kind, swapErr)
		}
		assert.EqualError(t, err, "memory: not a regular file", kind)
		assert.NoDirExists(t, SnapshotDir(dir), kind)
	}
	assertUntouched(t, target)
}

func TestTakeSnapshotDirSyncFailureRemovesSnapshot(t *testing.T) {
	orig := syncDir
	t.Cleanup(func() { syncDir = orig })
	var synced string
	syncDir = func(path string) error {
		synced = path
		return syscall.EIO
	}
	j := snapshotJail(t)
	dir := t.TempDir()
	writeJailSnapshot(t, j)

	assert.EqualError(t, TakeSnapshot(j, dir), "sync snapshot dir: input/output error")
	assert.Equal(t, SnapshotDir(dir), synced)
	assert.NoDirExists(t, SnapshotDir(dir))
}

func TestTakeSnapshotRefusesHardLink(t *testing.T) {
	orig := renameFile
	t.Cleanup(func() { renameFile = orig })
	for _, exdev := range []bool{false, true} {
		renameFile = orig
		if exdev {
			renameFile = func(oldpath, newpath string) error {
				return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
			}
		}
		j := snapshotJail(t)
		dir := t.TempDir()
		writeJailSnapshot(t, j)
		state := filepath.Join(j.Root, SnapshotStateInJail)
		if err := os.Link(state, filepath.Join(j.Root, "other")); err != nil {
			t.Skipf("link: %v", err)
		}

		assert.EqualError(t, TakeSnapshot(j, dir), "vmstate: hard linked", "exdev %v", exdev)
		assert.NoDirExists(t, SnapshotDir(dir), "exdev %v", exdev)
		for in, want := range map[string]string{SnapshotStateInJail: "state", SnapshotMemoryInJail: "memory"} {
			got, err := os.ReadFile(filepath.Join(j.Root, in))
			require.NoError(t, err, "exdev %v", exdev)
			assert.Equal(t, want, string(got), "exdev %v", exdev)
		}
		got, err := os.ReadFile(filepath.Join(j.Root, "other"))
		require.NoError(t, err)
		assert.Equal(t, "state", string(got))
	}
}

func TestTakeSnapshotCopyRefusesHardLinkAfterCheck(t *testing.T) {
	// The copy fallback meets a hard link made after the Lstat check and
	// must refuse it on the open file.
	orig := renameFile
	t.Cleanup(func() { renameFile = orig })
	j := snapshotJail(t)
	dir := t.TempDir()
	writeJailSnapshot(t, j)
	memory := filepath.Join(j.Root, SnapshotMemoryInJail)
	var linkErr error
	renameFile = func(oldpath, newpath string) error {
		if oldpath == memory {
			linkErr = os.Link(memory, filepath.Join(j.Root, "other"))
		}
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
	}
	err := TakeSnapshot(j, dir)
	if linkErr != nil {
		t.Skipf("link: %v", linkErr)
	}
	assert.EqualError(t, err, "memory: hard linked")
	assert.NoDirExists(t, SnapshotDir(dir))
}

func TestPlaceSnapshotLinksOrCopies(t *testing.T) {
	orig := linkFile
	t.Cleanup(func() { linkFile = orig })
	for _, exdev := range []bool{false, true} {
		linkFile = orig
		j := snapshotJail(t) // before the fake: PrepareJail refuses a disk link that fails with EXDEV
		if exdev {
			linkFile = func(oldname, newname string) error {
				return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EXDEV}
			}
		}
		dir := t.TempDir()
		state, memory := SnapshotFiles(dir)
		require.NoError(t, os.Mkdir(SnapshotDir(dir), 0o700))
		require.NoError(t, os.WriteFile(state, []byte("state"), 0o600))
		require.NoError(t, os.WriteFile(memory, []byte("memory"), 0o600))

		require.NoError(t, PlaceSnapshot(j, dir, 10007, 10007), "exdev %v", exdev)
		info, err := os.Lstat(filepath.Join(j.Root, "snapshot"))
		require.NoError(t, err)
		assert.True(t, info.IsDir())
		assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
		for src, in := range map[string]string{state: SnapshotStateInJail, memory: SnapshotMemoryInJail} {
			path := filepath.Join(j.Root, in)
			jailInfo, err := os.Lstat(path)
			require.NoError(t, err)
			assert.True(t, jailInfo.Mode().IsRegular())
			assert.Equal(t, os.FileMode(0o600), jailInfo.Mode().Perm())
			srcInfo, err := os.Stat(src)
			require.NoError(t, err)
			assert.Equal(t, !exdev, os.SameFile(srcInfo, jailInfo), "linked unless the link fails, exdev %v", exdev)
			want, err := os.ReadFile(src)
			require.NoError(t, err)
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, want, got)
			if os.Geteuid() == 0 {
				assert.Equal(t, uint32(10007), jailInfo.Sys().(*syscall.Stat_t).Uid)
				assert.Equal(t, uint32(10007), jailInfo.Sys().(*syscall.Stat_t).Gid)
			}
		}
	}
}

func TestPlaceSnapshotNamesStateFirst(t *testing.T) {
	j := snapshotJail(t)
	dir := t.TempDir()
	state, memory := SnapshotFiles(dir)
	require.NoError(t, os.Mkdir(SnapshotDir(dir), 0o700))
	require.NoError(t, os.WriteFile(state, []byte("state"), 0o600))
	require.NoError(t, os.WriteFile(memory, []byte("memory"), 0o600))
	orig := linkFile
	t.Cleanup(func() { linkFile = orig })
	linkFile = func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EIO}
	}

	for range 10 {
		err := PlaceSnapshot(j, dir, 10007, 10007)
		require.Error(t, err)
		assert.Contains(t, err.Error(), state, "the state file is placed first")
		assert.NotContains(t, err.Error(), memory)
	}
}

func TestSnapshotRejectsHandBuiltJail(t *testing.T) {
	dir := t.TempDir()
	for _, j := range []*Jail{nil, {Dir: "/tmp/x"}, {Dir: "/tmp/x", Root: "/tmp/x/root"}} {
		assert.ErrorIs(t, PrepareSnapshotDir(j, 10007, 10007), ErrInvalidJail)
		assert.ErrorIs(t, TakeSnapshot(j, dir), ErrInvalidJail)
		assert.ErrorIs(t, PlaceSnapshot(j, dir, 10007, 10007), ErrInvalidJail)
	}
	assert.NoDirExists(t, SnapshotDir(dir))
}

// snapshotJail prepares a real jail under a temporary chroot base.
func snapshotJail(t *testing.T) *Jail {
	t.Helper()
	kernel, rootfs := writeSources(t)
	j, err := PrepareJail(JailConfig{ID: "demo", FirecrackerBin: "/x/firecracker", ChrootBase: t.TempDir(), KernelPath: kernel, RootfsPath: rootfs})
	require.NoError(t, err)
	return j
}

// writeJailSnapshot writes vmstate and memory as Firecracker would, into a
// fresh root/snapshot of j.
func writeJailSnapshot(t *testing.T, j *Jail) {
	t.Helper()
	require.NoError(t, PrepareSnapshotDir(j, 10007, 10007))
	writeJailFile(t, j, SnapshotStateInJail, "state")
	writeJailFile(t, j, SnapshotMemoryInJail, "memory")
}

func writeJailFile(t *testing.T, j *Jail, inJail, content string) {
	t.Helper()
	path := filepath.Join(j.Root, inJail)
	require.NoError(t, os.RemoveAll(path))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	if os.Geteuid() == 0 {
		require.NoError(t, os.Chown(path, 10007, 10007))
	}
}

// assertUntouched checks a symlink target outside the jail still holds what
// the test wrote.
func assertUntouched(t *testing.T, target string) {
	t.Helper()
	info, err := os.Stat(target)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "target", string(got))
}

// assertTakenSnapshot checks dir/snapshot holds the two files written by
// writeJailSnapshot with the modes TakeSnapshot promises, and that nothing is
// left in the jail.
func assertTakenSnapshot(t *testing.T, j *Jail, dir string) {
	t.Helper()
	info, err := os.Lstat(SnapshotDir(dir))
	require.NoError(t, err)
	assert.True(t, info.IsDir())
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	state, memory := SnapshotFiles(dir)
	for path, want := range map[string]string{state: "state", memory: "memory"} {
		info, err := os.Lstat(path)
		require.NoError(t, err)
		assert.True(t, info.Mode().IsRegular())
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), path)
		if os.Geteuid() == 0 {
			assert.Equal(t, uint32(0), info.Sys().(*syscall.Stat_t).Uid, path)
			assert.Equal(t, uint32(0), info.Sys().(*syscall.Stat_t).Gid, path)
		}
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, want, string(got))
	}
	assert.NoFileExists(t, filepath.Join(j.Root, SnapshotStateInJail))
	assert.NoFileExists(t, filepath.Join(j.Root, SnapshotMemoryInJail))
	assert.NoDirExists(t, filepath.Join(j.Root, "snapshot"))
}
