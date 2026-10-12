package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var ctx = context.Background()

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "hvm.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func demo(name string, owner int) Workspace {
	return Workspace{Name: name, OwnerUID: owner, VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10, DNS: []string{"1.1.1.1"},
		ImageTag: fmt.Sprintf("hvm/%d/%s", owner, name), FirecrackerVersion: "Firecracker v1.17.0", KernelPath: "/opt/hvm/vmlinux"}
}

func names(ws []Workspace) (out []string) {
	for _, w := range ws {
		out = append(out, w.Name)
	}
	return out
}

func ids(ws []Workspace) (out []string) {
	for _, w := range ws {
		out = append(out, w.ID)
	}
	return out
}

func TestOpenMigratesAndIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hvm.db")
	s, err := Open(path)
	require.NoError(t, err)
	v, err := s.schemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, v)
	var mode string
	require.NoError(t, s.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode))
	assert.Equal(t, "wal", mode)
	_, err = s.Create(ctx, demo("a", 1))
	require.NoError(t, err)
	require.NoError(t, s.Close())
	s, err = Open(path)
	require.NoError(t, err)
	defer s.Close()
	rows, err := s.List(ctx, 0, true)
	require.NoError(t, err)
	assert.Len(t, rows, 1)
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestCreateFillsIdentity(t *testing.T) {
	s := open(t)
	w, err := s.Create(ctx, demo("demo", 1000))
	require.NoError(t, err)
	assert.Regexp(t, `^[0-9a-f]{12}$`, w.ID)
	assert.Equal(t, 0, w.Idx)
	assert.Equal(t, StateStopped, w.State)
	assert.Empty(t, w.LastError)
	assert.Equal(t, time.UTC, w.CreatedAt.Location())
	assert.Equal(t, w.CreatedAt, w.UpdatedAt)
	got, err := s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, w, got)
}

func TestCreatePicksSmallestFreeIndex(t *testing.T) {
	s := open(t)
	var ids []string
	for _, n := range []string{"a", "b", "c"} {
		w, err := s.Create(ctx, demo(n, 1))
		require.NoError(t, err)
		ids = append(ids, w.ID)
	}
	require.NoError(t, s.Delete(ctx, ids[1]))
	d, err := s.Create(ctx, demo("d", 1))
	require.NoError(t, err)
	assert.Equal(t, 1, d.Idx)
	e, err := s.Create(ctx, demo("e", 1))
	require.NoError(t, err)
	assert.Equal(t, 3, e.Idx)
}

func TestCreateNoFreeIndex(t *testing.T) {
	s := open(t)
	s.maxIndex = 0
	_, err := s.Create(ctx, demo("a", 1))
	require.NoError(t, err)
	_, err = s.Create(ctx, demo("b", 1))
	assert.ErrorIs(t, err, ErrNoIndex)
}

func TestCreateRejectsDuplicateNamePerOwner(t *testing.T) {
	s := open(t)
	_, err := s.Create(ctx, demo("demo", 1000))
	require.NoError(t, err)
	_, err = s.Create(ctx, demo("demo", 1000))
	assert.ErrorIs(t, err, ErrExists)
	_, err = s.Create(ctx, demo("demo", 1001))
	assert.NoError(t, err)
}

func TestGetAndListByOwner(t *testing.T) {
	s := open(t)
	for _, w := range []Workspace{demo("a", 1000), demo("b", 1000), demo("a", 1001)} {
		_, err := s.Create(ctx, w)
		require.NoError(t, err)
	}
	_, err := s.Get(ctx, 1001, "b")
	assert.ErrorIs(t, err, ErrNotFound)
	w, err := s.Get(ctx, 1001, "a")
	require.NoError(t, err)
	assert.Equal(t, 1001, w.OwnerUID)
	mine, err := s.List(ctx, 1000, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, names(mine))
	all, err := s.List(ctx, 0, true)
	require.NoError(t, err)
	assert.Len(t, all, 3)
	none, err := s.List(ctx, 0, false)
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestSetStateAndNotStopped(t *testing.T) {
	s := open(t)
	w, err := s.Create(ctx, demo("a", 1))
	require.NoError(t, err)
	ns, err := s.NotStopped(ctx)
	require.NoError(t, err)
	assert.Empty(t, ns)
	require.NoError(t, s.SetState(ctx, w.ID, StateRunning, ""))
	got, err := s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, StateRunning, got.State)
	assert.False(t, got.UpdatedAt.Before(w.UpdatedAt))
	ns, err = s.NotStopped(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{w.ID}, ids(ns))
	require.NoError(t, s.SetState(ctx, w.ID, StateStopped, "signal, exit status 9"))
	got, _ = s.GetByID(ctx, w.ID)
	assert.Equal(t, "signal, exit status 9", got.LastError)
	assert.ErrorIs(t, s.SetState(ctx, "000000000000", StateStopped, ""), ErrNotFound)
	assert.ErrorIs(t, s.Delete(ctx, "000000000000"), ErrNotFound)
}
