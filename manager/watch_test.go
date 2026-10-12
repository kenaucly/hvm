package manager_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// watch runs f.m.Watch until the test ends, waiting for it to return.
func (f *fixture) watch(t *testing.T) {
	t.Helper()
	wctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.m.Watch(wctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

// stoppedEventually waits up to 2 s for workspace id to be stopped.
func (f *fixture) stoppedEventually(t *testing.T, id string) {
	t.Helper()
	require.Eventually(t, func() bool {
		row, _ := f.st.GetByID(ctx, id)
		return row.State == "stopped"
	}, 2*time.Second, 20*time.Millisecond)
}

func TestWatcherNoticesCleanExit(t *testing.T) {
	f := newFixture(t)
	w := f.running(t, 1000, "demo")
	f.r.show = []string{showActive, showActive, showExited0}
	f.watch(t)
	f.stoppedEventually(t, w.ID)
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Empty(t, row.LastError)
	assert.NoDirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
	assert.Contains(t, f.r.calls(), "ip link del hvm0")
}

func TestWatcherRecordsCrash(t *testing.T) {
	f := newFixture(t)
	w := f.running(t, 1000, "demo")
	f.r.show = []string{showActive, showActive, showFailed1}
	f.watch(t)
	f.stoppedEventually(t, w.ID)
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "exit-code, exit status 1", row.LastError)
	assert.NoDirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
	assert.Contains(t, f.r.calls(), "ip link del hvm0")
}

func TestWatcherLeavesActiveAlone(t *testing.T) {
	f := newFixture(t)
	w := f.running(t, 1000, "demo")
	f.r.show = []string{showActive}
	wctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	f.m.Watch(wctx)
	row, _ := f.st.GetByID(ctx, w.ID)
	assert.Equal(t, "running", row.State)
	assert.DirExists(t, filepath.Join(f.chroot, "firecracker", w.ID))
}
