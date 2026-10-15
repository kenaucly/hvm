package fscopy

import (
	"bytes"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// writeSparse writes a 64 MiB file holding 4 KiB of data at the start and at
// 32 MiB, the rest holes, and returns its path and contents.
func writeSparse(t *testing.T) (string, []byte) {
	t.Helper()
	const size = 64 << 20
	path := filepath.Join(t.TempDir(), "src")
	f, err := os.Create(path)
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, f.Truncate(size))
	want := make([]byte, size)
	for _, off := range []int64{0, 32 << 20} {
		chunk := bytes.Repeat([]byte{byte(off>>20) + 1}, 4096)
		_, err := f.WriteAt(chunk, off)
		require.NoError(t, err)
		copy(want[off:], chunk)
	}
	return path, want
}

// copyWithSparse copies src into a new file with CopySparse and returns the
// new file's path.
func copyWithSparse(t *testing.T, src string) string {
	t.Helper()
	in, err := os.Open(src)
	require.NoError(t, err)
	defer in.Close()
	dst := filepath.Join(t.TempDir(), "dst")
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	require.NoError(t, err)
	require.NoError(t, CopySparse(out, in))
	require.NoError(t, out.Close())
	return dst
}

func allocated(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info.Sys().(*syscall.Stat_t).Blocks * 512
}

func TestCopySparseKeepsHoles(t *testing.T) {
	src, want := writeSparse(t)
	if allocated(t, src) >= 1<<20 {
		t.Skipf("the filesystem of %s is not sparse", filepath.Dir(src))
	}
	dst := copyWithSparse(t, src)

	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, len(want), len(got))
	assert.True(t, bytes.Equal(want, got), "contents differ")
	assert.Less(t, allocated(t, dst), int64(1<<20), "holes stay holes")
}

func TestCopySparseTrailingHoleAndEmpty(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct {
		name string
		data string
		size int64
	}{
		{"tail", "head", 1 << 20},
		{"hole", "", 1 << 20},
		{"empty", "", 0},
	} {
		src := filepath.Join(dir, c.name)
		require.NoError(t, os.WriteFile(src, []byte(c.data), 0o600))
		require.NoError(t, os.Truncate(src, c.size))
		want, err := os.ReadFile(src)
		require.NoError(t, err)
		got, err := os.ReadFile(copyWithSparse(t, src))
		require.NoError(t, err)
		assert.Equal(t, len(want), len(got), c.name)
		assert.True(t, bytes.Equal(want, got), c.name)
	}
}

func TestCopySparseFallsBackWithoutSeekData(t *testing.T) {
	orig := seekData
	t.Cleanup(func() { seekData = orig })
	for _, errno := range []syscall.Errno{syscall.EINVAL, syscall.ENOTSUP} {
		calls := 0
		seekData = func(f *os.File, off int64) (int64, error) {
			calls++
			return 0, &os.PathError{Op: "seek", Path: f.Name(), Err: errno}
		}
		src, want := writeSparse(t)
		got, err := os.ReadFile(copyWithSparse(t, src))
		require.NoError(t, err)
		assert.Equal(t, 1, calls, errno.Error())
		assert.Equal(t, len(want), len(got), errno.Error())
		assert.True(t, bytes.Equal(want, got), errno.Error())
	}
}

func TestCopySparseOtherSeekErrorFails(t *testing.T) {
	orig := seekData
	t.Cleanup(func() { seekData = orig })
	seekData = func(f *os.File, off int64) (int64, error) {
		return 0, &os.PathError{Op: "seek", Path: f.Name(), Err: syscall.EIO}
	}
	src, _ := writeSparse(t)
	in, err := os.Open(src)
	require.NoError(t, err)
	defer in.Close()
	out, err := os.Create(filepath.Join(t.TempDir(), "dst"))
	require.NoError(t, err)
	defer out.Close()
	assert.ErrorIs(t, CopySparse(out, in), syscall.EIO)
}

// writeClonable writes a 4 MiB file holding 4 KiB of data at the start and at
// 3 MiB, the rest holes, and returns its path and contents.
func writeClonable(t *testing.T) (string, []byte) {
	t.Helper()
	const size = 4 << 20
	path := filepath.Join(t.TempDir(), "src")
	f, err := os.Create(path)
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, f.Truncate(size))
	want := make([]byte, size)
	for _, off := range []int64{0, 3 << 20} {
		chunk := bytes.Repeat([]byte{byte(off>>20) + 1}, 4096)
		_, err := f.WriteAt(chunk, off)
		require.NoError(t, err)
		copy(want[off:], chunk)
	}
	return path, want
}

// assertCloned checks that dst holds want, has mode 0600 and that no
// "<dst>.tmp" is left.
func assertCloned(t *testing.T, dst string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, len(want), len(got))
	assert.True(t, bytes.Equal(want, got), "contents differ")
	info, err := os.Stat(dst)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	assert.NoFileExists(t, dst+".tmp")
}

// setClone replaces the clone seam for the rest of the test.
func setClone(t *testing.T, f func(dst, src *os.File) error) {
	t.Helper()
	orig := clone
	t.Cleanup(func() { clone = orig })
	clone = f
}

func TestCloneKeepsHolesAndMode(t *testing.T) {
	src, want := writeClonable(t)
	dst := filepath.Join(t.TempDir(), "dst")
	require.NoError(t, Clone(dst, src))

	assertCloned(t, dst, want)
	var st unix.Stat_t
	require.NoError(t, unix.Stat(dst, &st))
	assert.Less(t, st.Blocks, int64(len(want)/512), "holes stay holes")
}

func TestCloneRefusesExistingDst(t *testing.T) {
	src, _ := writeClonable(t)
	dst := filepath.Join(t.TempDir(), "dst")
	require.NoError(t, os.WriteFile(dst, []byte("keep"), 0o644))

	err := Clone(dst, src)
	assert.ErrorIs(t, err, fs.ErrExist)
	assert.EqualError(t, err, dst+": file exists")
	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, "keep", string(got))
	assert.NoFileExists(t, dst+".tmp")
}

func TestCloneFallsBackWhenUnsupported(t *testing.T) {
	src, want := writeClonable(t)
	for _, errno := range []unix.Errno{unix.EOPNOTSUPP, unix.EXDEV, unix.EINVAL, unix.ENOTTY} {
		calls := 0
		setClone(t, func(dst, src *os.File) error {
			calls++
			return errno
		})
		dst := filepath.Join(t.TempDir(), "dst")
		require.NoError(t, Clone(dst, src), errno.Error())
		assert.Equal(t, 1, calls, errno.Error())
		assertCloned(t, dst, want)
	}

	setClone(t, func(dst, src *os.File) error { return unix.EIO })
	dst := filepath.Join(t.TempDir(), "dst")
	assert.EqualError(t, Clone(dst, src), "clone "+dst+": input/output error")
	assert.NoFileExists(t, dst)
	assert.NoFileExists(t, dst+".tmp")
}

func TestCloneUsesReflinkWhenItWorks(t *testing.T) {
	src, want := writeClonable(t)
	calls := 0
	setClone(t, func(dst, src *os.File) error {
		calls++
		_, err := io.Copy(dst, src)
		return err
	})
	dst := filepath.Join(t.TempDir(), "dst")
	require.NoError(t, Clone(dst, src))
	assert.Equal(t, 1, calls)
	assertCloned(t, dst, want)
}
