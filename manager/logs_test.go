package manager_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kenaucly/hvm/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLogsReadsConsole(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	require.NoError(t, os.WriteFile(filepath.Join(f.data, "vms", w.ID, "console.log"), []byte("boot\n"), 0o600))
	var buf bytes.Buffer
	require.NoError(t, f.m.Logs(ctx, 1000, "demo", false, &buf))
	assert.Equal(t, "boot\n", buf.String())
	err := f.m.Logs(ctx, 1001, "demo", false, &buf)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestLogsMissingFileIsEmpty(t *testing.T) {
	f := newFixture(t)
	f.create(t, 1000, "demo")
	var buf bytes.Buffer
	require.NoError(t, f.m.Logs(ctx, 1000, "demo", false, &buf))
	assert.Zero(t, buf.Len())
}

func TestLogsFollowEndsWhenStopped(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	require.NoError(t, f.st.SetState(ctx, w.ID, store.StateRunning, ""))
	path := filepath.Join(f.data, "vms", w.ID, "console.log")
	require.NoError(t, os.WriteFile(path, []byte("one\n"), 0o600))
	var buf bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- f.m.Logs(ctx, 1000, "demo", true, &buf) }()
	time.Sleep(300 * time.Millisecond)
	fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = fh.WriteString("two\n")
	require.NoError(t, err)
	require.NoError(t, fh.Close())
	time.Sleep(300 * time.Millisecond)
	require.NoError(t, f.st.SetState(ctx, w.ID, store.StateStopped, ""))
	require.NoError(t, <-done)
	assert.Equal(t, "one\ntwo\n", buf.String())
}

func TestLogsFollowEndsOnCancel(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	require.NoError(t, f.st.SetState(ctx, w.ID, store.StateRunning, ""))
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.m.Logs(lctx, 1000, "demo", true, &bytes.Buffer{}) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Logs did not return within 1 s of cancel")
	}
}

func TestLogsFollowEndsWhenSuspended(t *testing.T) {
	f := newFixture(t)
	w := f.suspended(t, 1000, "demo")
	path := filepath.Join(f.data, "vms", w.ID, "console.log")
	require.NoError(t, os.WriteFile(path, []byte("one\n"), 0o600))
	var buf bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- f.m.Logs(ctx, 1000, "demo", true, &buf) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Logs did not return within 1 s on a suspended workspace")
	}
	assert.Equal(t, "one\n", buf.String())
}

func TestLogsFollowEndsWhenSuspendedMidStream(t *testing.T) {
	f := newFixture(t)
	w := f.create(t, 1000, "demo")
	require.NoError(t, f.st.SetState(ctx, w.ID, store.StateRunning, ""))
	path := filepath.Join(f.data, "vms", w.ID, "console.log")
	require.NoError(t, os.WriteFile(path, []byte("one\n"), 0o600))
	var buf bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- f.m.Logs(ctx, 1000, "demo", true, &buf) }()
	time.Sleep(300 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("follow returned before the suspend: %v", err)
	default:
	}
	require.NoError(t, f.st.SetState(ctx, w.ID, store.StateSuspended, ""))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Logs did not return within 5 s of the suspend")
	}
	assert.Equal(t, "one\n", buf.String())
}
