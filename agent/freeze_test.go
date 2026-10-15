package agent_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"golang.org/x/sys/unix"

	"github.com/kenaucly/hvm/agent"
)

// The FIFREEZE and FITHAW request numbers on Linux.
const (
	fiFreeze uint = 0xc0045877
	fiThaw   uint = 0xc0045878
)

// fakeFS records sync and ioctl calls in order as "sync" or
// "<path> <req>", and fails the ioctl on a path listed in errs.
type fakeFS struct {
	calls []string
	errs  map[string]error
}

func (f *fakeFS) freezer() agent.FSFreezer {
	return agent.NewFSFreezer(
		func() { f.calls = append(f.calls, "sync") },
		func(path string, req uint) error {
			name := map[uint]string{fiFreeze: "FIFREEZE", fiThaw: "FITHAW"}[req]
			if name == "" {
				name = "unknown"
			}
			f.calls = append(f.calls, path+" "+name)
			return f.errs[path]
		},
	)
}

func TestFSFreezerSyncsThenFreezesInOrder(t *testing.T) {
	fs := &fakeFS{}
	assert.NoError(t, fs.freezer().Freeze([]string{"/home", "/data"}))
	assert.Equal(t, []string{"sync", "/home FIFREEZE", "/data FIFREEZE"}, fs.calls)
}

func TestFSFreezerSyncsWithoutPaths(t *testing.T) {
	fs := &fakeFS{}
	assert.NoError(t, fs.freezer().Freeze(nil))
	assert.Equal(t, []string{"sync"}, fs.calls)
}

func TestFSFreezerThawsInOrder(t *testing.T) {
	fs := &fakeFS{}
	assert.NoError(t, fs.freezer().Thaw([]string{"/home", "/data"}))
	assert.Equal(t, []string{"/home FITHAW", "/data FITHAW"}, fs.calls, "a thaw does not sync")
}

func TestFSFreezerIgnoresBusyAndInval(t *testing.T) {
	fs := &fakeFS{errs: map[string]error{"/home": unix.EBUSY}}
	assert.NoError(t, fs.freezer().Freeze([]string{"/home"}), "already frozen")

	fs = &fakeFS{errs: map[string]error{"/home": unix.EINVAL}}
	assert.NoError(t, fs.freezer().Thaw([]string{"/home"}), "not frozen")

	fs = &fakeFS{errs: map[string]error{"/home": unix.EPERM}}
	assert.EqualError(t, fs.freezer().Freeze([]string{"/home", "/data"}), "freeze /home: operation not permitted")
	assert.Equal(t, []string{"sync", "/home FIFREEZE"}, fs.calls, "stops at the first failure")

	fs = &fakeFS{errs: map[string]error{"/home": unix.EINVAL}}
	assert.EqualError(t, fs.freezer().Freeze([]string{"/home"}), "freeze /home: invalid argument", "only a thaw ignores EINVAL")
	fs = &fakeFS{errs: map[string]error{"/home": unix.EBUSY}}
	assert.EqualError(t, fs.freezer().Thaw([]string{"/home"}), "thaw /home: device or resource busy", "only a freeze ignores EBUSY")
}

func TestFSFreezerThawStopsAtFirstError(t *testing.T) {
	fs := &fakeFS{errs: map[string]error{"/data": unix.EPERM}}
	err := fs.freezer().Thaw([]string{"/home", "/data", "/work"})
	assert.EqualError(t, err, "thaw /data: operation not permitted")
	assert.Equal(t, []string{"/home FITHAW", "/data FITHAW"}, fs.calls)
}
