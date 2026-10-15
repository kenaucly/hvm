package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeBlockTree points sysBlock and devDir at a fresh tree until t ends and
// returns its dev directory.
func fakeBlockTree(t *testing.T) (sys, dev string) {
	t.Helper()
	dir := t.TempDir()
	sys, dev = filepath.Join(dir, "sys", "block"), filepath.Join(dir, "dev")
	require.NoError(t, os.MkdirAll(sys, 0o755))
	require.NoError(t, os.MkdirAll(dev, 0o755))
	oldSys, oldDev := sysBlock, devDir
	sysBlock, devDir = sys, dev
	t.Cleanup(func() { sysBlock, devDir = oldSys, oldDev })
	return sys, dev
}

// addDisk adds disk name to the fake tree, its first 2 KiB holding an ext4
// superblock labelled label.
func addDisk(t *testing.T, sys, dev, name, label string) {
	t.Helper()
	require.NoError(t, os.Mkdir(filepath.Join(sys, name), 0o755))
	sb := make([]byte, 2048)
	copy(sb[labelOffset:labelOffset+labelLen], label)
	require.NoError(t, os.WriteFile(filepath.Join(dev, name), sb, 0o600))
}

func TestResolveLabelFakeTree(t *testing.T) {
	sys, dev := fakeBlockTree(t)
	addDisk(t, sys, dev, "vda", "rootfs")
	addDisk(t, sys, dev, "vdb", "hvm-data")
	// A disk too short to read is skipped.
	require.NoError(t, os.Mkdir(filepath.Join(sys, "vdc"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dev, "vdc"), []byte("x"), 0o600))

	got, err := resolveLabel("hvm-data")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dev, "vdb"), got)

	_, err = resolveLabel("hvm-other")
	assert.ErrorIs(t, err, errNoDisk)
}

func TestResolveLabelByLabelLink(t *testing.T) {
	sys, dev := fakeBlockTree(t)
	addDisk(t, sys, dev, "vdb", "hvm-data")
	byLabel := filepath.Join(dev, "disk", "by-label")
	require.NoError(t, os.MkdirAll(byLabel, 0o755))
	require.NoError(t, os.Symlink("../../vdb", filepath.Join(byLabel, "hvm-work")))

	got, err := resolveLabel("hvm-work")
	require.NoError(t, err)
	want, err := filepath.EvalSymlinks(filepath.Join(dev, "vdb"))
	require.NoError(t, err)
	assert.Equal(t, want, got, "udev's link wins over the scan")
}
