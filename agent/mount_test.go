package agent_test

import (
	"errors"
	"io"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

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
	home := filepath.Join(t.TempDir(), "home")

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
