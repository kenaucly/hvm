package vmm

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJailerArgs(t *testing.T) {
	args, err := JailerArgs(JailConfig{ID: "1a2b3c4d5e6f", JailerBin: "/opt/hvm/bin/jailer", FirecrackerBin: "/opt/hvm/bin/firecracker", ChrootBase: "/srv/jailer", UID: 10003, GID: 10003})
	require.NoError(t, err)
	assert.Equal(t, []string{"/opt/hvm/bin/jailer", "--id", "1a2b3c4d5e6f", "--exec-file", "/opt/hvm/bin/firecracker",
		"--uid", "10003", "--gid", "10003", "--chroot-base-dir", "/srv/jailer", "--cgroup-version", "2",
		"--", "--api-sock", "/run/firecracker.socket"}, args)
}

func TestJailerArgsDefaultsChrootBaseAndValidates(t *testing.T) {
	args, err := JailerArgs(JailConfig{ID: "demo", JailerBin: "/j", FirecrackerBin: "/f"})
	require.NoError(t, err)
	assert.Contains(t, args, "/srv/jailer")
	_, err = JailerArgs(JailConfig{ID: "../demo", JailerBin: "/j", FirecrackerBin: "/f"})
	assert.ErrorIs(t, err, ErrInvalidJail)
}

func TestJailForLayoutTouchesNothing(t *testing.T) {
	base := t.TempDir()
	j, err := JailFor(JailConfig{ID: "demo", FirecrackerBin: "/x/firecracker", ChrootBase: base})
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(base, "firecracker", "demo"), j.Dir)
	assert.Equal(t, filepath.Join(base, "firecracker", "demo", "root", "firecracker.log"), j.LogPath)
	assert.NoDirExists(t, j.Dir)
	_, err = JailFor(JailConfig{ID: "demo", FirecrackerBin: ""})
	assert.ErrorIs(t, err, ErrInvalidJail)
	require.NoError(t, RemoveJail(j)) // a JailFor jail is a valid RemoveJail argument
}

func TestJailVsockPath(t *testing.T) {
	j, err := JailFor(JailConfig{ID: "abc", FirecrackerBin: "/opt/hvm/bin/firecracker", ChrootBase: "/srv/jailer"})
	require.NoError(t, err)
	assert.Equal(t, "/srv/jailer/firecracker/abc/root/run/vsock.socket", j.VsockPath)
}

func TestJailForRejectsBadChrootBase(t *testing.T) {
	for _, base := range []string{"/", "//", "/./", "relative", "./srv"} {
		_, err := JailFor(JailConfig{ID: "demo", FirecrackerBin: "/x/firecracker", ChrootBase: base})
		assert.ErrorIs(t, err, ErrInvalidJail, base)
		_, err = JailerArgs(JailConfig{ID: "demo", FirecrackerBin: "/x/firecracker", ChrootBase: base})
		assert.ErrorIs(t, err, ErrInvalidJail, base)
	}
}

func TestPrepareJailCreatesEmptyLog(t *testing.T) {
	base := t.TempDir()
	kernel, rootfs := writeSources(t)
	cfg := JailConfig{ID: "demo", FirecrackerBin: "/x/firecracker", ChrootBase: base, KernelPath: kernel, RootfsPath: rootfs, UID: 10007, GID: 10007}
	j, err := PrepareJail(cfg)
	require.NoError(t, err)
	info, err := os.Stat(j.LogPath)
	require.NoError(t, err)
	assert.Equal(t, int64(0), info.Size())
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	if os.Geteuid() == 0 {
		assert.Equal(t, uint32(10007), info.Sys().(*syscall.Stat_t).Uid)
	}
}

// writeSources creates a kernel and a rootfs in a fresh temp dir and returns their paths.
func writeSources(t *testing.T) (kernel, rootfs string) {
	t.Helper()
	src := t.TempDir()
	kernel, rootfs = filepath.Join(src, "vmlinux"), filepath.Join(src, "rootfs.ext4")
	require.NoError(t, os.WriteFile(kernel, []byte("k"), 0o644))
	require.NoError(t, os.WriteFile(rootfs, []byte("r"), 0o644))
	return kernel, rootfs
}

func TestPrepareJailLinksResources(t *testing.T) {
	base := t.TempDir()
	kernel, rootfs := writeSources(t)
	j, err := PrepareJail(JailConfig{ID: "demo", FirecrackerBin: "/x/firecracker", ChrootBase: base, KernelPath: kernel, RootfsPath: rootfs})
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(base, "firecracker", "demo"), j.Dir)
	assert.Equal(t, filepath.Join(base, "firecracker", "demo", "root"), j.Root)
	assert.Equal(t, filepath.Join(j.Root, "run", "firecracker.socket"), j.SocketPath)
	assert.DirExists(t, filepath.Join(j.Root, "run"))
	assert.FileExists(t, filepath.Join(j.Root, "vmlinux"))
	assert.FileExists(t, filepath.Join(j.Root, "rootfs.ext4"))
	assert.Equal(t, filepath.Join(j.Root, "vmlinux"), filepath.Join(j.Root, KernelInJail))
	assert.Equal(t, filepath.Join(j.Root, "rootfs.ext4"), filepath.Join(j.Root, RootfsInJail))

	// Same filesystem, so both are hard links sharing the source inode.
	srcInfo, err := os.Stat(kernel)
	require.NoError(t, err)
	jailInfo, err := os.Stat(filepath.Join(j.Root, "vmlinux"))
	require.NoError(t, err)
	assert.True(t, os.SameFile(srcInfo, jailInfo), "kernel should be hard-linked")
}

func TestPrepareJailPlacesDataDisk(t *testing.T) {
	base := t.TempDir()
	kernel, rootfs := writeSources(t)
	data := filepath.Join(filepath.Dir(rootfs), "data.ext4")
	require.NoError(t, os.WriteFile(data, []byte("d"), 0o644))

	j, err := PrepareJail(JailConfig{ID: "demo", FirecrackerBin: "/x/firecracker", ChrootBase: base, UID: 10000, GID: 10000, KernelPath: kernel, RootfsPath: rootfs, DataPath: data})
	require.NoError(t, err)
	inJail := filepath.Join(j.Root, "data.ext4")
	assert.Equal(t, inJail, filepath.Join(j.Root, DataInJail))
	srcInfo, err := os.Stat(data)
	require.NoError(t, err)
	jailInfo, err := os.Stat(inJail)
	require.NoError(t, err)
	assert.True(t, os.SameFile(srcInfo, jailInfo), "data disk should be hard-linked")
	if os.Geteuid() == 0 {
		assertOwner(t, inJail, 10000, 10000)
	}

	j, err = PrepareJail(JailConfig{ID: "demo", FirecrackerBin: "/x/firecracker", ChrootBase: t.TempDir(), KernelPath: kernel, RootfsPath: rootfs})
	require.NoError(t, err)
	assert.NoFileExists(t, filepath.Join(j.Root, "data.ext4"), "no data disk without DataPath")
}

func TestPrepareJailCopiesDataDiskWhenLinkFails(t *testing.T) {
	orig := linkFile
	t.Cleanup(func() { linkFile = orig })
	linkFile = func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EXDEV}
	}
	kernel, rootfs := writeSources(t)
	data := filepath.Join(filepath.Dir(rootfs), "data.ext4")
	require.NoError(t, os.WriteFile(data, []byte("data bytes"), 0o600))

	j, err := PrepareJail(JailConfig{ID: "demo", FirecrackerBin: "/x/firecracker", ChrootBase: t.TempDir(), KernelPath: kernel, RootfsPath: rootfs, DataPath: data})
	require.NoError(t, err)
	inJail := filepath.Join(j.Root, DataInJail)
	jailInfo, err := os.Lstat(inJail)
	require.NoError(t, err)
	assert.True(t, jailInfo.Mode().IsRegular(), "the copy is a regular file")
	srcInfo, err := os.Stat(data)
	require.NoError(t, err)
	assert.False(t, os.SameFile(srcInfo, jailInfo), "a copy, not a link")
	got, err := os.ReadFile(inJail)
	require.NoError(t, err)
	assert.Equal(t, "data bytes", string(got))
}

func TestPrepareJailMissingDataDisk(t *testing.T) {
	kernel, rootfs := writeSources(t)
	missing := filepath.Join(t.TempDir(), "data.ext4")
	_, err := PrepareJail(JailConfig{ID: "demo", FirecrackerBin: "/x/firecracker", ChrootBase: t.TempDir(), KernelPath: kernel, RootfsPath: rootfs, DataPath: missing})
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "place data disk in jail:"), err.Error())
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestPrepareJailLeavesKernelOwnerAlone(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	base := t.TempDir()
	kernel, rootfs := writeSources(t)
	require.NoError(t, os.Chown(kernel, 0, 0))
	require.NoError(t, os.Chown(rootfs, 0, 0))

	j, err := PrepareJail(JailConfig{ID: "demo", FirecrackerBin: "/x/firecracker", ChrootBase: base, UID: 10000, GID: 10000, KernelPath: kernel, RootfsPath: rootfs})
	require.NoError(t, err)

	assertOwner(t, kernel, 0, 0)
	assertMode(t, kernel, 0o644)
	assertOwner(t, filepath.Join(j.Root, "vmlinux"), 0, 0)
	assertOwner(t, filepath.Join(j.Root, "rootfs.ext4"), 10000, 10000)
	assertOwner(t, filepath.Join(j.Root, "run"), 10000, 10000)
}

func TestPrepareJailReplacesStaleJail(t *testing.T) {
	base := t.TempDir()
	kernel, rootfs := writeSources(t)
	stale := filepath.Join(base, "firecracker", "demo", "root", "stale")
	require.NoError(t, os.MkdirAll(filepath.Dir(stale), 0o755))
	require.NoError(t, os.WriteFile(stale, []byte("old"), 0o644))

	j, err := PrepareJail(JailConfig{ID: "demo", FirecrackerBin: "/x/firecracker", ChrootBase: base, KernelPath: kernel, RootfsPath: rootfs})
	require.NoError(t, err)
	assert.NoFileExists(t, stale)
	assert.DirExists(t, filepath.Join(j.Root, "run"))
	assert.FileExists(t, filepath.Join(j.Root, "vmlinux"))
	assert.FileExists(t, filepath.Join(j.Root, "rootfs.ext4"))
}

func TestRemoveJailIsIdempotent(t *testing.T) {
	base := t.TempDir()
	kernel, rootfs := writeSources(t)
	j, err := PrepareJail(JailConfig{ID: "demo", FirecrackerBin: "/x/firecracker", ChrootBase: base, KernelPath: kernel, RootfsPath: rootfs})
	require.NoError(t, err)

	require.NoError(t, RemoveJail(j))
	assert.NoDirExists(t, j.Dir)
	assert.FileExists(t, kernel, "removing the jail must not touch the source kernel")
	require.NoError(t, RemoveJail(j))
}

func TestCopyFilePreservesMode(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	require.NoError(t, os.WriteFile(src, []byte("payload"), 0o640))
	require.NoError(t, os.Chmod(src, 0o640))

	require.NoError(t, copyFile(src, dst))
	data, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, "payload", string(data))
	assertMode(t, dst, 0o640)
}

func assertOwner(t *testing.T, path string, uid, gid uint32) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	st, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok)
	assert.Equal(t, uid, st.Uid, "uid of %s", path)
	assert.Equal(t, gid, st.Gid, "gid of %s", path)
}

func assertMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, mode, info.Mode().Perm(), "mode of %s", path)
}

func TestJailRejectsUnsafeNames(t *testing.T) {
	for name, cfg := range map[string]JailConfig{
		"empty ID":             {ID: "", FirecrackerBin: "/x/firecracker"},
		"dot ID":               {ID: ".", FirecrackerBin: "/x/firecracker"},
		"dotdot ID":            {ID: "..", FirecrackerBin: "/x/firecracker"},
		"ID with separator":    {ID: "a/b", FirecrackerBin: "/x/firecracker"},
		"ID climbing out":      {ID: "../../victim", FirecrackerBin: "/x/firecracker"},
		"empty FirecrackerBin": {ID: "demo", FirecrackerBin: ""},
		"FirecrackerBin is /":  {ID: "demo", FirecrackerBin: "/"},
	} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			kernel, rootfs := writeSources(t)
			// Something every bad path above would delete: a sibling jail,
			// the exec-name dir, and the base itself.
			sibling := filepath.Join(base, "firecracker", "other", "root", "keep")
			require.NoError(t, os.MkdirAll(filepath.Dir(sibling), 0o755))
			require.NoError(t, os.WriteFile(sibling, []byte("keep"), 0o644))
			victim := filepath.Join(base, "victim")
			require.NoError(t, os.WriteFile(victim, []byte("keep"), 0o644))
			cfg.ChrootBase = base
			cfg.JailerBin = "/x/jailer"
			cfg.KernelPath, cfg.RootfsPath = kernel, rootfs

			_, err := PrepareJail(cfg)
			assert.ErrorIs(t, err, ErrInvalidJail)
			_, err = JailerArgs(cfg)
			assert.ErrorIs(t, err, ErrInvalidJail)
			assert.ErrorIs(t, RemoveJail(cfg.jail()), ErrInvalidJail)

			assert.FileExists(t, sibling)
			assert.FileExists(t, victim)
			entries, err := os.ReadDir(base)
			require.NoError(t, err)
			assert.Len(t, entries, 2, "nothing created or removed under the base")
		})
	}
}

func TestRemoveJailRejectsHandBuiltJail(t *testing.T) {
	base := t.TempDir()
	assert.ErrorIs(t, RemoveJail(&Jail{Dir: base}), ErrInvalidJail)
	assert.ErrorIs(t, RemoveJail(nil), ErrInvalidJail)
	assert.DirExists(t, base)
}
