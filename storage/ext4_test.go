package storage

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/kenaucly/hvm/internal/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMakeExt4RejectsTooSmallDisk(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "big"), make([]byte, 900<<10), 0o644)) // 900 KiB
	f := &run.Fake{}
	err := MakeExt4(ctx, f, root, filepath.Join(t.TempDir(), "r.ext4"), 1<<20, RootExt4Options()) // 1 MiB
	require.ErrorIs(t, err, ErrDiskTooSmall)
	assert.Empty(t, f.Calls)
}

func TestMakeExt4Command(t *testing.T) {
	f := &run.Fake{}
	out := filepath.Join(t.TempDir(), "r.ext4")
	require.NoError(t, MakeExt4(ctx, f, "/tmp/root", out, 64<<20, RootExt4Options())) // 64 MiB: a sparse file this small works on tmpfs and quota-limited CI runners
	assert.Equal(t, []string{"mkfs.ext4 -F -q -L hvm-root -E root_owner=0:0 -d /tmp/root " + out}, f.Calls)
	fi, err := os.Stat(out)
	require.NoError(t, err)
	assert.EqualValues(t, 64<<20, fi.Size())
}

func TestMakeExt4DataOptions(t *testing.T) {
	f := &run.Fake{}
	out := filepath.Join(t.TempDir(), "d.ext4")
	require.NoError(t, MakeExt4(ctx, f, "/tmp/seed", out, 64<<20, Ext4Options{Label: DataLabel, Owner: "1000:1000"}))
	assert.Equal(t, []string{"mkfs.ext4 -F -q -L hvm-data -E root_owner=1000:1000 -d /tmp/seed " + out}, f.Calls)
}

func TestMakeExt4ReplacesExistingImage(t *testing.T) {
	out := filepath.Join(t.TempDir(), "r.ext4")
	require.NoError(t, os.WriteFile(out, bytes.Repeat([]byte("old"), 1<<20), 0o644)) // 3 MiB, all allocated
	// Hold the old image open, as an orphaned Firecracker would; this also
	// keeps its inode number from being reused for the new file.
	old, err := os.Open(out)
	require.NoError(t, err)
	defer old.Close()
	oldInfo, err := old.Stat()
	require.NoError(t, err)

	f := &run.Fake{}
	require.NoError(t, MakeExt4(ctx, f, "/tmp/root", out, 64<<20, RootExt4Options()))

	newInfo, err := os.Stat(out)
	require.NoError(t, err)
	assert.False(t, os.SameFile(oldInfo, newInfo), "outPath must be a new inode")
	assert.EqualValues(t, 64<<20, newInfo.Size())
	assert.Equal(t, os.FileMode(0o600), newInfo.Mode().Perm(), "the root disk is for its owner only")
	assert.EqualValues(t, 0, newInfo.Sys().(*syscall.Stat_t).Blocks, "new image must not keep the old allocated blocks")
	// The old inode is left as it was for whoever still has it open.
	stillOld, err := old.Stat()
	require.NoError(t, err)
	assert.EqualValues(t, 3<<20, stillOld.Size())
}

func TestMakeExt4Real(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	if _, err := exec.LookPath("mkfs.ext4"); err != nil {
		t.Skip("needs mkfs.ext4")
	}
	if _, err := exec.LookPath("e2fsck"); err != nil {
		t.Skip("needs e2fsck")
	}
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "etc/sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "etc/hostname"), []byte("demo\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "etc/sub/data"), make([]byte, 64<<10), 0o600))
	require.NoError(t, os.Symlink("sub/data", filepath.Join(root, "etc/link")))
	out := filepath.Join(t.TempDir(), "r.ext4")
	require.NoError(t, MakeExt4(ctx, run.Exec{}, root, out, 64<<20, RootExt4Options()))
	fsck := exec.Command("e2fsck", "-fn", out)
	msg, err := fsck.CombinedOutput()
	require.NoError(t, err, string(msg))
}

func TestRootExt4OptionsCannotBeChanged(t *testing.T) {
	a := RootExt4Options()
	assert.Equal(t, Ext4Options{Label: "hvm-root", Owner: "0:0"}, a)
	assert.Equal(t, a, RootExt4Options())
	a.Label, a.Owner = "x", "1:1"
	assert.Equal(t, Ext4Options{Label: "hvm-root", Owner: "0:0"}, RootExt4Options(), "a caller's copy is its own")
}
