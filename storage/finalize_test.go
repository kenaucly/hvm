package storage

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/kenaucly/hvm/internal/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var ctx = context.Background()

func assertFile(t *testing.T, root, rel, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(root, rel))
	require.NoError(t, err)
	assert.Equal(t, want, string(got), rel)
}

func TestFinalizeWritesGuestIdentity(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "etc"), 0o755))
	require.NoError(t, os.Symlink("../run/systemd/resolve/stub-resolv.conf", filepath.Join(root, "etc/resolv.conf")))
	id := GuestIdentity{Hostname: "demo", DNS: []string{"1.1.1.1", "9.9.9.9"}}
	require.NoError(t, Finalize(root, id))
	assertFile(t, root, "etc/hostname", "demo\n")
	assertFile(t, root, "etc/hosts", "127.0.0.1 localhost\n::1 localhost ip6-localhost ip6-loopback\n127.0.1.1 demo\n")
	assertFile(t, root, "etc/resolv.conf", "nameserver 1.1.1.1\nnameserver 9.9.9.9\n")
	assertFile(t, root, "etc/machine-id", "")
	assert.NoFileExists(t, filepath.Join(root, "etc/systemd/network/10-eth0.network"))
	fi, err := os.Lstat(filepath.Join(root, "etc/resolv.conf"))
	require.NoError(t, err)
	assert.True(t, fi.Mode().IsRegular())
	fi, err = os.Lstat(filepath.Join(root, "etc/machine-id"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o444), fi.Mode().Perm())
}

func TestIdentityFilesMatchFinalize(t *testing.T) {
	two := GuestIdentity{Hostname: "demo", DNS: []string{"1.1.1.1", "9.9.9.9"}}
	none := two
	none.DNS = nil
	for _, tc := range []struct {
		name string
		id   GuestIdentity
		dns  int
	}{{"two dns", two, 2}, {"no dns", none, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, Finalize(root, tc.id))
			files := IdentityFiles(tc.id)
			rels := make([]string, len(files))
			for i, f := range files {
				rels[i] = f.Rel
				got, err := os.ReadFile(filepath.Join(root, f.Rel))
				require.NoError(t, err)
				assert.Equal(t, string(got), f.Content, f.Rel)
				fi, err := os.Lstat(filepath.Join(root, f.Rel))
				require.NoError(t, err)
				assert.Equal(t, fi.Mode().Perm(), f.Mode, f.Rel)
			}
			require.Equal(t, []string{"etc/hostname", "etc/hosts", "etc/resolv.conf", "etc/machine-id"}, rels)
			assert.Equal(t, tc.dns, strings.Count(files[2].Content, "nameserver "))
			if tc.dns == 0 {
				assert.Empty(t, files[2].Content)
			}
		})
	}
}

func TestFinalizeReplacesExistingReadOnlyMachineID(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "etc"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "etc/machine-id"), []byte("0123456789abcdef\n"), 0o444))
	id := GuestIdentity{Hostname: "demo"}
	require.NoError(t, Finalize(root, id))
	assertFile(t, root, "etc/machine-id", "")
	assertFile(t, root, "etc/resolv.conf", "")
}

func TestExtractTarCommand(t *testing.T) {
	f := &run.Fake{}
	require.NoError(t, ExtractTar(ctx, f, "/out/rootfs.tar", "/work/root"))
	assert.Equal(t, []string{"tar --numeric-owner --xattrs --xattrs-include=* -xpf /out/rootfs.tar -C /work/root"}, f.Calls)
}

func TestFinalizeRefusesSymlinkedEtcOutsideRoot(t *testing.T) {
	root := t.TempDir()
	elsewhere := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(elsewhere, "hostname"), []byte("host\n"), 0o644))
	require.NoError(t, os.Symlink(elsewhere, filepath.Join(root, "etc")))
	id := GuestIdentity{Hostname: "demo", DNS: []string{"1.1.1.1"}}

	require.Error(t, Finalize(root, id))

	entries, err := os.ReadDir(elsewhere)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.Equal(t, []string{"hostname"}, names, "nothing may be created outside the root")
	assertFile(t, elsewhere, "hostname", "host\n")
}

// TestWriteFileReplacesAtomically pins the rename: a reader holding the old
// file still reads the old content while the path reads the new one, so no
// moment passes without a file at the path.
func TestWriteFileReplacesAtomically(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	require.NoError(t, WriteFile(root, "etc/hvm/env", "old\n", 0o644))
	old, err := os.Open(filepath.Join(dir, "etc/hvm/env"))
	require.NoError(t, err)
	defer old.Close()

	require.NoError(t, WriteFile(root, "etc/hvm/env", "new\n", 0o640))
	assertFile(t, dir, "etc/hvm/env", "new\n")
	b, err := io.ReadAll(old)
	require.NoError(t, err)
	assert.Equal(t, "old\n", string(b), "the old file was renamed over, not truncated")
	info, err := os.Stat(filepath.Join(dir, "etc/hvm/env"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o640), info.Mode().Perm())
	_, err = os.Lstat(filepath.Join(dir, "etc/hvm/env.tmp"))
	assert.ErrorIs(t, err, os.ErrNotExist, "no temporary file is left")
}

func TestWriteFileReplacesStaleTmp(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "etc"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "etc/x.tmp"), []byte("stale"), 0o600))
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	require.NoError(t, WriteFile(root, "etc/x", "demo\n", 0o644))
	assertFile(t, dir, "etc/x", "demo\n")
	_, err = os.Lstat(filepath.Join(dir, "etc/x.tmp"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestWriteFileRefusesDirectoryInTheWay(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "etc/x"), 0o755))
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	err = WriteFile(root, "etc/x", "demo\n", 0o644)
	require.Error(t, err)
	assert.True(t, errors.Is(err, syscall.EISDIR) || errors.Is(err, fs.ErrExist), "%v", err)
	info, err := os.Lstat(filepath.Join(dir, "etc/x"))
	require.NoError(t, err)
	assert.True(t, info.IsDir(), "the directory stays")
	_, err = os.Lstat(filepath.Join(dir, "etc/x.tmp"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestWriteFileReplacesSymlink(t *testing.T) {
	dir := t.TempDir()
	elsewhere := t.TempDir()
	target := filepath.Join(elsewhere, "resolv.conf")
	require.NoError(t, os.WriteFile(target, []byte("host\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "etc"), 0o755))
	require.NoError(t, os.Symlink(target, filepath.Join(dir, "etc/resolv.conf")))
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()

	require.NoError(t, WriteFile(root, "etc/resolv.conf", "nameserver 1.1.1.1\n", 0o644))
	info, err := os.Lstat(filepath.Join(dir, "etc/resolv.conf"))
	require.NoError(t, err)
	assert.True(t, info.Mode().IsRegular(), "the symlink is replaced by a regular file")
	assertFile(t, dir, "etc/resolv.conf", "nameserver 1.1.1.1\n")
	assertFile(t, elsewhere, "resolv.conf", "host\n")
}

// TestWriteFileNeverLeavesThePathMissing rewrites a file while a reader
// opens it in a loop: with the rename, every open finds a file.
func TestWriteFileNeverLeavesThePathMissing(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	require.NoError(t, WriteFile(root, "etc/hvm/env", "0\n", 0o644))

	path := filepath.Join(dir, "etc/hvm/env")
	stop := make(chan struct{})
	var stopOnce sync.Once
	stopReader := func() { stopOnce.Do(func() { close(stop) }) }
	defer stopReader() // a failed write must not leave the reader spinning
	missed := make(chan int, 1)
	go func() {
		n := 0
		for {
			select {
			case <-stop:
				missed <- n
				return
			default:
			}
			if f, err := os.Open(path); err != nil {
				n++
			} else {
				f.Close()
			}
		}
	}()
	for i := range 2000 {
		require.NoError(t, WriteFile(root, "etc/hvm/env", strconv.Itoa(i)+"\n", 0o644))
	}
	stopReader()
	assert.Zero(t, <-missed, "an open found no file at the path")
}
