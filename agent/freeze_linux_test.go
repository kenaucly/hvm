package agent_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/kenaucly/hvm/agent"
)

// loopMount mounts a fresh 32 MiB ext4 image under t.TempDir() and returns
// its mount point, skipping the test when it cannot. t.Cleanup thaws and
// unmounts it, in that order, so a failed test never leaves it frozen.
func loopMount(t *testing.T) string {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("freezing a filesystem needs root")
	}
	if _, err := exec.LookPath("mkfs.ext4"); err != nil {
		t.Skip("mkfs.ext4 not found")
	}
	dir := t.TempDir()
	img, mnt := filepath.Join(dir, "fs.img"), filepath.Join(dir, "mnt")
	require.NoError(t, os.Mkdir(mnt, 0o755))
	require.NoError(t, os.WriteFile(img, nil, 0o600))
	require.NoError(t, os.Truncate(img, 32<<20))
	if out, err := exec.Command("mkfs.ext4", "-q", "-F", img).CombinedOutput(); err != nil {
		t.Skipf("mkfs.ext4: %v: %s", err, out)
	}
	if out, err := exec.Command("mount", "-o", "loop", img, mnt).CombinedOutput(); err != nil {
		t.Skipf("mount -o loop: %v: %s", err, out)
	}
	t.Cleanup(func() {
		_ = agent.FSFreezer{}.Thaw([]string{mnt}, 0)
		if out, err := exec.Command("umount", mnt).CombinedOutput(); err != nil {
			t.Errorf("umount %s: %v: %s", mnt, err, out)
		}
	})
	return mnt
}

func TestFSFreezerFreezesALoopMount(t *testing.T) {
	mnt := loopMount(t)
	fz := agent.FSFreezer{}

	require.NoError(t, fz.Freeze([]string{mnt}))
	assert.NoError(t, fz.Freeze([]string{mnt}), "freezing twice is fine")

	wrote := make(chan error, 1)
	go func() {
		f, err := os.Create(filepath.Join(mnt, "f"))
		if err == nil {
			_, err = f.WriteString("x")
			if err == nil {
				err = unix.Fsync(int(f.Fd()))
			}
			if cerr := f.Close(); err == nil {
				err = cerr
			}
		}
		wrote <- err
	}()
	select {
	case err := <-wrote:
		t.Fatalf("a write to a frozen filesystem returned: %v", err)
	case <-time.After(200 * time.Millisecond):
	}

	require.NoError(t, fz.Thaw([]string{mnt}, 0))
	select {
	case err := <-wrote:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the write did not return after the thaw")
	}
	assert.NoError(t, fz.Thaw([]string{mnt}, 0), "thawing twice is fine")
}
