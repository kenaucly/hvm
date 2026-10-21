package agent_test

import (
	"bytes"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	return f.clocked(nil, nil, nil)
}

// clocked is freezer with now, settime and log in place of the real ones;
// a nil settime fails the test when called, so that no test sets the
// clock of the host it runs on.
func (f *fakeFS) clocked(now func() int64, settime func(ns int64) error, log *slog.Logger) agent.FSFreezer {
	if settime == nil {
		settime = func(int64) error { panic("settime called") }
	}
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
		now, settime, log,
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
	assert.NoError(t, fs.freezer().Thaw([]string{"/home", "/data"}, 0))
	assert.Equal(t, []string{"/home FITHAW", "/data FITHAW"}, fs.calls, "a thaw does not sync")
}

func TestFSFreezerIgnoresBusyAndInval(t *testing.T) {
	fs := &fakeFS{errs: map[string]error{"/home": unix.EBUSY}}
	assert.NoError(t, fs.freezer().Freeze([]string{"/home"}), "already frozen")

	fs = &fakeFS{errs: map[string]error{"/home": unix.EINVAL}}
	assert.NoError(t, fs.freezer().Thaw([]string{"/home"}, 0), "not frozen")

	fs = &fakeFS{errs: map[string]error{"/home": unix.EPERM}}
	assert.EqualError(t, fs.freezer().Freeze([]string{"/home", "/data"}), "freeze /home: operation not permitted")
	assert.Equal(t, []string{"sync", "/home FIFREEZE"}, fs.calls, "stops at the first failure")

	fs = &fakeFS{errs: map[string]error{"/home": unix.EINVAL}}
	assert.EqualError(t, fs.freezer().Freeze([]string{"/home"}), "freeze /home: invalid argument", "only a thaw ignores EINVAL")
	fs = &fakeFS{errs: map[string]error{"/home": unix.EBUSY}}
	assert.EqualError(t, fs.freezer().Thaw([]string{"/home"}, 0), "thaw /home: device or resource busy", "only a freeze ignores EBUSY")
}

func TestFSFreezerThawStopsAtFirstError(t *testing.T) {
	fs := &fakeFS{errs: map[string]error{"/data": unix.EPERM}}
	err := fs.freezer().Thaw([]string{"/home", "/data", "/work"}, 0)
	assert.EqualError(t, err, "thaw /data: operation not permitted")
	assert.Equal(t, []string{"/home FITHAW", "/data FITHAW"}, fs.calls)
}

// clock is a fake clock for FSFreezer: now answers at, and settime records
// every value it is asked to set and fails with err.
type clock struct {
	at   int64
	sets []int64
	err  error
}

func (c *clock) now() int64 { return c.at }

func (c *clock) settime(ns int64) error {
	c.sets = append(c.sets, ns)
	return c.err
}

// T is an arbitrary instant for the clock tests.
const T = int64(1_800_000_000) * int64(time.Second)

func TestFSFreezerThawStepsClockForward(t *testing.T) {
	fs, c := &fakeFS{}, &clock{at: T}
	var logs bytes.Buffer
	z := fs.clocked(c.now, c.settime, slog.New(slog.NewTextHandler(&logs, nil)))
	require.NoError(t, z.Thaw([]string{"/home"}, T+int64(5*time.Second)))
	assert.Equal(t, []int64{T + int64(5*time.Second)}, c.sets)
	assert.Equal(t, []string{"/home FITHAW"}, fs.calls)
	assert.Contains(t, logs.String(), `msg="clock stepped forward by 5s"`, logs.String())
}

func TestFSFreezerThawLeavesClockAlone(t *testing.T) {
	for _, now := range []int64{T - int64(5*time.Second), T + int64(500*time.Millisecond), T + int64(time.Second), T, 0} {
		fs, c := &fakeFS{}, &clock{at: T}
		var logs bytes.Buffer
		z := fs.clocked(c.now, c.settime, slog.New(slog.NewTextHandler(&logs, nil)))
		require.NoError(t, z.Thaw(nil, now))
		assert.Empty(t, c.sets, "now %d", now-T)
		assert.Empty(t, logs.String(), "now %d", now-T)
	}
}

func TestFSFreezerThawSettimeErrorIsLogged(t *testing.T) {
	fs, c := &fakeFS{}, &clock{at: T, err: unix.EPERM}
	var logs bytes.Buffer
	z := fs.clocked(c.now, c.settime, slog.New(slog.NewTextHandler(&logs, nil)))
	assert.NoError(t, z.Thaw([]string{"/home"}, T+int64(time.Minute)), "the thaw stays successful")
	assert.Len(t, c.sets, 1)
	assert.Contains(t, logs.String(), `msg="clock: settime: operation not permitted"`, logs.String())
	assert.NotContains(t, logs.String(), "stepped", logs.String())
}

func TestFSFreezerThawErrorDoesNotStep(t *testing.T) {
	fs, c := &fakeFS{errs: map[string]error{"/home": unix.EPERM}}, &clock{at: T}
	z := fs.clocked(c.now, c.settime, nil)
	assert.Error(t, z.Thaw([]string{"/home"}, T+int64(time.Minute)))
	assert.Empty(t, c.sets)
}
