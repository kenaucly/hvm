package agent_test

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kenaucly/hvm/agent"
)

func TestLabelMounterRule(t *testing.T) {
	info := func(s string) func() (io.ReadCloser, error) {
		return func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(s)), nil }
	}
	resolve := func(label string) (string, error) {
		if label == "hvm-data" {
			return "/dev/vdb", nil
		}
		return "", errors.New("no such disk")
	}
	var mounted []string
	mnt := func(dev, path string) error { mounted = append(mounted, dev+" "+path); return nil }
	home := filepath.Join(tempDir(t), "home")

	m := agent.NewLabelMounter(resolve, info(""), mnt)
	require.NoError(t, m.Mount("hvm-data", home))
	assert.Equal(t, []string{"/dev/vdb " + home}, mounted)
	assert.DirExists(t, home, "the mount point is created")

	mounted = nil
	m = agent.NewLabelMounter(resolve, info("36 25 0:32 / "+home+" rw - ext4 /dev/vdb rw\n"), mnt)
	require.NoError(t, m.Mount("hvm-data", home))
	assert.Empty(t, mounted, "already mounted from that device")

	m = agent.NewLabelMounter(resolve, info("36 25 0:32 / "+home+" rw - ext4 /dev/vdc rw\n"), mnt)
	assert.EqualError(t, m.Mount("hvm-data", home), "mount "+home+": already mounted from /dev/vdc")

	m = agent.NewLabelMounter(resolve, info(""), mnt)
	assert.EqualError(t, m.Mount("other", home), "label other: no such disk")

	m = agent.NewLabelMounter(resolve, info(""), func(string, string) error { return syscall.ENODEV })
	assert.EqualError(t, m.Mount("hvm-data", home), "mount "+home+": no such device")

	m = agent.NewLabelMounter(resolve, func() (io.ReadCloser, error) { return nil, errors.New("boom") }, mnt)
	assert.EqualError(t, m.Mount("hvm-data", home), "mount "+home+": boom")
	assert.Empty(t, mounted)
}

// tempDir is t.TempDir with its symlinks resolved, as mountinfo would show it.
func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return dir
}

func TestLabelMounterSerialisesConcurrentMounts(t *testing.T) {
	home := filepath.Join(tempDir(t), "home")
	var mu sync.Mutex
	table := ""
	mountinfo := func() (io.ReadCloser, error) {
		mu.Lock()
		defer mu.Unlock()
		return io.NopCloser(strings.NewReader(table)), nil
	}
	entered, release := make(chan struct{}, 2), make(chan struct{})
	calls := 0
	mnt := func(dev, path string) error {
		mu.Lock()
		calls++
		mu.Unlock()
		entered <- struct{}{}
		<-release // a mount(2) slower than the Setup reply timeout
		mu.Lock()
		table += "36 25 0:32 / " + path + " rw - ext4 " + dev + " rw\n"
		mu.Unlock()
		return nil
	}
	m := agent.NewLabelMounter(func(string) (string, error) { return "/dev/vdb", nil }, mountinfo, mnt)
	errs := make(chan error, 2)
	go func() { errs <- m.Mount("hvm-data", home) }()
	<-entered
	go func() { errs <- m.Mount("hvm-data", home) }() // the resent Setup's session
	time.Sleep(50 * time.Millisecond)                 // let it reach the mount table if it can
	close(release)
	require.NoError(t, <-errs)
	require.NoError(t, <-errs)
	assert.Equal(t, 1, calls, "the second session sees the first mount and mounts nothing")
}

func TestLabelMounterResolvesSymlinkedPath(t *testing.T) {
	dir := tempDir(t)
	target := filepath.Join(dir, "data", "home")
	require.NoError(t, os.MkdirAll(target, 0o755))
	link := filepath.Join(dir, "home")
	require.NoError(t, os.Symlink(target, link))
	var mounted []string
	mnt := func(dev, path string) error { mounted = append(mounted, dev+" "+path); return nil }
	info := func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("36 25 0:32 / " + target + " rw - ext4 /dev/vdb rw\n")), nil
	}
	m := agent.NewLabelMounter(func(string) (string, error) { return "/dev/vdb", nil }, info, mnt)
	require.NoError(t, m.Mount("hvm-data", link))
	assert.Empty(t, mounted, "the symlink's target is already mounted from that device")
}

func TestMountedFromIgnoresSubdirBind(t *testing.T) {
	home := filepath.Join(tempDir(t), "home")
	var mounted []string
	mnt := func(dev, path string) error { mounted = append(mounted, dev+" "+path); return nil }
	resolve := func(string) (string, error) { return "/dev/vdb", nil }
	info := func(s string) func() (io.ReadCloser, error) {
		return func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(s)), nil }
	}

	// A subdirectory of the data disk bound at the path is not the disk.
	m := agent.NewLabelMounter(resolve, info("36 25 0:32 /sub "+home+" rw - ext4 /dev/vdb rw\n"), mnt)
	require.NoError(t, m.Mount("hvm-data", home))
	assert.Equal(t, []string{"/dev/vdb " + home}, mounted, "a bind of /sub is no match")

	mounted = nil
	m = agent.NewLabelMounter(resolve, info("36 25 0:32 / "+home+" rw - ext4 /dev/vdb rw\n"), mnt)
	require.NoError(t, m.Mount("hvm-data", home))
	assert.Empty(t, mounted, "the disk's root at the path is a match")
}
