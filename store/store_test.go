package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kenaucly/hvm/api"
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
	assert.Equal(t, len(migrations), v)
	var mode string
	require.NoError(t, s.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode))
	assert.Equal(t, "wal", mode)
	_, err = s.Create(ctx, demo("a", 1), nil)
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
	w, err := s.Create(ctx, demo("demo", 1000), nil)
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
		w, err := s.Create(ctx, demo(n, 1), nil)
		require.NoError(t, err)
		ids = append(ids, w.ID)
	}
	require.NoError(t, s.Delete(ctx, ids[1]))
	d, err := s.Create(ctx, demo("d", 1), nil)
	require.NoError(t, err)
	assert.Equal(t, 1, d.Idx)
	e, err := s.Create(ctx, demo("e", 1), nil)
	require.NoError(t, err)
	assert.Equal(t, 3, e.Idx)
}

func TestCreateNoFreeIndex(t *testing.T) {
	s := open(t)
	s.maxIndex = 0
	_, err := s.Create(ctx, demo("a", 1), nil)
	require.NoError(t, err)
	_, err = s.Create(ctx, demo("b", 1), nil)
	assert.ErrorIs(t, err, ErrNoIndex)
}

func TestCreateRejectsDuplicateNamePerOwner(t *testing.T) {
	s := open(t)
	_, err := s.Create(ctx, demo("demo", 1000), nil)
	require.NoError(t, err)
	_, err = s.Create(ctx, demo("demo", 1000), nil)
	assert.ErrorIs(t, err, ErrExists)
	_, err = s.Create(ctx, demo("demo", 1001), nil)
	assert.NoError(t, err)
}

func TestGetAndListByOwner(t *testing.T) {
	s := open(t)
	for _, w := range []Workspace{demo("a", 1000), demo("b", 1000), demo("a", 1001)} {
		_, err := s.Create(ctx, w, nil)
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
	w, err := s.Create(ctx, demo("a", 1), nil)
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

func TestMigrationAddsDefaultUser(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hvm.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, migrations[0])
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "INSERT INTO schema_version (version) VALUES (1)")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO workspaces (id, name, owner_uid, idx, state, last_error, vcpus, memory_mib, disk_gib,
		dns, image_tag, firecracker_version, kernel_path, created_at, updated_at)
		VALUES ('abc', 'old', 1000, 0, 'stopped', '', 2, 2048, 10, '["1.1.1.1"]', 'hvm/1000/old', 'v', '/k', '2026-10-13T00:00:00Z', '2026-10-13T00:00:00Z')`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	s, err := Open(path)
	require.NoError(t, err)
	defer s.Close()
	v, err := s.schemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, len(migrations), v)
	w, err := s.GetByID(ctx, "abc")
	require.NoError(t, err)
	assert.Equal(t, "", w.DefaultUser, "existing rows have no default user")
}

func TestDefaultUserRoundTrip(t *testing.T) {
	s := open(t)
	d := demo("a", 1)
	d.DefaultUser = "vscode"
	w, err := s.Create(ctx, d, nil)
	require.NoError(t, err)
	got, err := s.Get(ctx, 1, "a")
	require.NoError(t, err)
	assert.Equal(t, "vscode", got.DefaultUser)
	require.NoError(t, s.SetDefaultUser(ctx, w.ID, "1001"))
	got, _ = s.GetByID(ctx, w.ID)
	assert.Equal(t, "1001", got.DefaultUser)
	assert.ErrorIs(t, s.SetDefaultUser(ctx, "nope", "x"), ErrNotFound)
}

func TestMigrationAddsDataDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hvm.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	for _, m := range migrations[:2] {
		_, err = db.ExecContext(ctx, m)
		require.NoError(t, err)
	}
	_, err = db.ExecContext(ctx, "INSERT INTO schema_version (version) VALUES (2)")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO workspaces (id, name, owner_uid, idx, state, last_error, vcpus, memory_mib, disk_gib,
		dns, image_tag, firecracker_version, kernel_path, created_at, updated_at, default_user)
		VALUES ('abc', 'old', 1000, 0, 'stopped', '', 2, 2048, 10, '["1.1.1.1"]', 'hvm/1000/old', 'v', '/k', '2026-10-13T00:00:00Z', '2026-10-13T00:00:00Z', 'dev')`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	s, err := Open(path)
	require.NoError(t, err)
	defer s.Close()
	v, err := s.schemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, len(migrations), v)
	w, err := s.Get(ctx, 1000, "old")
	require.NoError(t, err)
	assert.Equal(t, "", w.DataMount, "existing rows have no data disk")
	assert.Equal(t, 0, w.DataGiB)
	assert.Equal(t, "dev", w.DefaultUser)
}

func TestDataDiskAndUpdateSpecRoundTrip(t *testing.T) {
	s := open(t)
	d := demo("demo", 1000)
	d.DataMount, d.DataGiB = "/home", 20
	w, err := s.Create(ctx, d, nil)
	require.NoError(t, err)
	got, err := s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, "/home", got.DataMount)
	assert.Equal(t, 20, got.DataGiB)
	before := got
	require.NoError(t, s.UpdateSpec(ctx, w.ID, SpecUpdate{VCPUs: 4, MemoryMiB: 4096, DiskGiB: 12,
		DNS: []string{"8.8.8.8"}, DataMount: "/work", DataGiB: 40, DefaultUser: "dev"}))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, [4]int{4, 4096, 12, 40}, [4]int{got.VCPUs, got.MemoryMiB, got.DiskGiB, got.DataGiB})
	assert.Equal(t, "/work", got.DataMount)
	assert.Equal(t, []string{"8.8.8.8"}, got.DNS)
	assert.Equal(t, "dev", got.DefaultUser)
	assert.True(t, got.UpdatedAt.After(w.UpdatedAt))
	assert.Equal(t, w.CreatedAt, got.CreatedAt)
	assert.Equal(t, before.Name, got.Name, "UpdateSpec leaves the name")
	assert.Equal(t, before.State, got.State, "UpdateSpec leaves the state")
	assert.Equal(t, before.Idx, got.Idx, "UpdateSpec leaves the network index")
	assert.Equal(t, before.ImageTag, got.ImageTag, "UpdateSpec leaves the image tag")
	assert.ErrorIs(t, s.UpdateSpec(ctx, "nope", SpecUpdate{}), ErrNotFound)
}

func TestMigrationAddsSecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hvm.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	for _, m := range migrations[:3] {
		_, err = db.ExecContext(ctx, m)
		require.NoError(t, err)
	}
	_, err = db.ExecContext(ctx, "INSERT INTO schema_version (version) VALUES (3)")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO workspaces (id, name, owner_uid, idx, state, last_error, vcpus, memory_mib, disk_gib,
		dns, image_tag, firecracker_version, kernel_path, created_at, updated_at, default_user, data_mount, data_gib)
		VALUES ('abc', 'old', 1000, 0, 'stopped', '', 2, 2048, 10, '["1.1.1.1"]', 'hvm/1000/old', 'v', '/k', '2026-10-13T00:00:00Z', '2026-10-13T00:00:00Z', 'dev', '/home', 20)`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	s, err := Open(path)
	require.NoError(t, err)
	defer s.Close()
	v, err := s.schemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, len(migrations), v)
	w, err := s.Get(ctx, 1000, "old")
	require.NoError(t, err)
	assert.Equal(t, "abc", w.ID)
	assert.Equal(t, "/home", w.DataMount)
	sec, err := s.Secrets(ctx, w.ID)
	require.NoError(t, err)
	assert.NotNil(t, sec)
	assert.Empty(t, sec, "existing rows have no secrets")
}

func TestSecretsRoundTrip(t *testing.T) {
	big := make([]byte, 70000)
	for i := range big {
		big[i] = byte(i)
	}
	// create returns a store holding workspace demo with secrets TOKEN and
	// KEY.
	create := func(t *testing.T) (*Store, Workspace) {
		t.Helper()
		s := open(t)
		w, err := s.Create(ctx, demo("demo", 1000), []Secret{
			{Name: "TOKEN", Export: true, Value: []byte("a\x00b\xff")},
			{Name: "KEY", Export: false, Value: big},
		})
		require.NoError(t, err)
		return s, w
	}

	t.Run("create stores the bytes and reads them in name order", func(t *testing.T) {
		s, w := create(t)
		got, err := s.Secrets(ctx, w.ID)
		require.NoError(t, err)
		assert.Equal(t, []Secret{
			{Name: "KEY", Export: false, Value: big},
			{Name: "TOKEN", Export: true, Value: []byte("a\x00b\xff")},
		}, got)
	})

	t.Run("replace leaves exactly the new set and bumps updated_at", func(t *testing.T) {
		s, w := create(t)
		require.NoError(t, s.ReplaceSecrets(ctx, w.ID, []Secret{{Name: "NEW", Export: true, Value: []byte("v")}}))
		got, err := s.Secrets(ctx, w.ID)
		require.NoError(t, err)
		assert.Equal(t, []Secret{{Name: "NEW", Export: true, Value: []byte("v")}}, got)
		after, err := s.GetByID(ctx, w.ID)
		require.NoError(t, err)
		assert.True(t, after.UpdatedAt.After(w.UpdatedAt))
		assert.Equal(t, w.CreatedAt, after.CreatedAt)
	})

	t.Run("an empty value is stored, not refused", func(t *testing.T) {
		s, w := create(t)
		require.NoError(t, s.ReplaceSecrets(ctx, w.ID, []Secret{{Name: "EMPTY"}}))
		got, err := s.Secrets(ctx, w.ID)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "EMPTY", got[0].Name)
		assert.Empty(t, got[0].Value)
	})

	t.Run("replace with no secrets leaves none", func(t *testing.T) {
		s, w := create(t)
		require.NoError(t, s.ReplaceSecrets(ctx, w.ID, nil))
		got, err := s.Secrets(ctx, w.ID)
		require.NoError(t, err)
		assert.NotNil(t, got)
		assert.Empty(t, got)
	})

	t.Run("an unknown workspace", func(t *testing.T) {
		s, _ := create(t)
		assert.ErrorIs(t, s.ReplaceSecrets(ctx, "nope", []Secret{{Name: "X", Value: []byte("x")}}), ErrNotFound)
		got, err := s.Secrets(ctx, "nope")
		require.NoError(t, err)
		assert.NotNil(t, got)
		assert.Empty(t, got)
	})

	t.Run("deleting the workspace removes its secrets", func(t *testing.T) {
		s, w := create(t)
		require.NoError(t, s.Delete(ctx, w.ID))
		var n int
		require.NoError(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM secrets").Scan(&n))
		assert.Equal(t, 0, n)
	})
}

func TestMigrationAddsSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hvm.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	for _, m := range migrations[:4] {
		_, err = db.ExecContext(ctx, m)
		require.NoError(t, err)
	}
	_, err = db.ExecContext(ctx, "INSERT INTO schema_version (version) VALUES (4)")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO workspaces (id, name, owner_uid, idx, state, last_error, vcpus, memory_mib, disk_gib,
		dns, image_tag, firecracker_version, kernel_path, created_at, updated_at, default_user, data_mount, data_gib)
		VALUES ('abc', 'old', 1000, 0, 'stopped', '', 2, 2048, 10, '["1.1.1.1"]', 'hvm/1000/old', 'v', '/k', '2026-10-14T00:00:00Z', '2026-10-14T00:00:00Z', 'dev', '/home', 20)`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	s, err := Open(path)
	require.NoError(t, err)
	defer s.Close()
	v, err := s.schemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, len(migrations), v)
	w, err := s.Get(ctx, 1000, "old")
	require.NoError(t, err)
	assert.Equal(t, "abc", w.ID)
	assert.Equal(t, "/home", w.DataMount)
	assert.Equal(t, "", w.SnapshotFirecracker)
	assert.Equal(t, "", w.SnapshotKernel)
}

func TestSetSnapshotRoundTrip(t *testing.T) {
	s := open(t)
	w, err := s.Create(ctx, demo("demo", 1000), nil)
	require.NoError(t, err)
	assert.Equal(t, "", w.SnapshotFirecracker)
	assert.Equal(t, "", w.SnapshotKernel)
	require.NoError(t, s.SetSnapshot(ctx, w.ID, "Firecracker v1.17.0", "6.12.100+deb13-cloud-amd64"))
	got, err := s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, "Firecracker v1.17.0", got.SnapshotFirecracker)
	assert.Equal(t, "6.12.100+deb13-cloud-amd64", got.SnapshotKernel)
	assert.True(t, got.UpdatedAt.After(w.UpdatedAt))
	assert.Equal(t, w.CreatedAt, got.CreatedAt)
	assert.Equal(t, w.State, got.State, "SetSnapshot leaves the state")
	require.NoError(t, s.SetSnapshot(ctx, w.ID, "", ""))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, "", got.SnapshotFirecracker)
	assert.Equal(t, "", got.SnapshotKernel)
	assert.ErrorIs(t, s.SetSnapshot(ctx, "nope", "Firecracker v1.17.0", "6.12.100+deb13-cloud-amd64"), ErrNotFound)
}

func TestSuspendedStatesListAsNotStopped(t *testing.T) {
	s := open(t)
	a, err := s.Create(ctx, demo("a", 1), nil)
	require.NoError(t, err)
	b, err := s.Create(ctx, demo("b", 1), nil)
	require.NoError(t, err)
	_, err = s.Create(ctx, demo("c", 1), nil)
	require.NoError(t, err)
	require.NoError(t, s.SetState(ctx, a.ID, StateSuspended, ""))
	require.NoError(t, s.SetState(ctx, b.ID, StateSuspending, ""))
	got, err := s.GetByID(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "suspended", got.State)
	got, err = s.GetByID(ctx, b.ID)
	require.NoError(t, err)
	assert.Equal(t, "suspending", got.State)
	ns, err := s.NotStopped(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{a.ID, b.ID}, ids(ns))
}

func TestMigrationAddsSnapshots(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hvm.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	for _, m := range migrations[:5] {
		_, err = db.ExecContext(ctx, m)
		require.NoError(t, err)
	}
	_, err = db.ExecContext(ctx, "INSERT INTO schema_version (version) VALUES (5)")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO workspaces (id, name, owner_uid, idx, state, last_error, vcpus, memory_mib, disk_gib,
		dns, image_tag, firecracker_version, kernel_path, created_at, updated_at, default_user, data_mount, data_gib,
		snapshot_firecracker, snapshot_kernel)
		VALUES ('abc', 'old', 1000, 0, 'suspended', '', 2, 2048, 10, '["1.1.1.1"]', 'hvm/1000/old', 'v', '/k', '2026-10-14T00:00:00Z', '2026-10-14T00:00:00Z', 'dev', '/home', 20, 'Firecracker v1.17.0', '6.12')`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	s, err := Open(path)
	require.NoError(t, err)
	defer s.Close()
	v, err := s.schemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, len(migrations), v)
	w, err := s.Get(ctx, 1000, "old")
	require.NoError(t, err)
	assert.Equal(t, "abc", w.ID)
	assert.Equal(t, "Firecracker v1.17.0", w.SnapshotFirecracker)
	sns, err := s.ListSnapshots(ctx, 0, true)
	require.NoError(t, err)
	assert.Empty(t, sns)
}

func TestSnapshottingStateListsAsNotStopped(t *testing.T) {
	s := open(t)
	a, err := s.Create(ctx, demo("a", 1), nil)
	require.NoError(t, err)
	_, err = s.Create(ctx, demo("b", 1), nil)
	require.NoError(t, err)
	require.NoError(t, s.SetState(ctx, a.ID, StateSnapshotting, ""))
	got, err := s.GetByID(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "snapshotting", got.State)
	ns, err := s.NotStopped(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{a.ID}, ids(ns))
}

func TestMigrationAddsHooksAndTargets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hvm.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	for _, m := range migrations[:6] {
		_, err = db.ExecContext(ctx, m)
		require.NoError(t, err)
	}
	for _, stmt := range []string{
		"INSERT INTO schema_version (version) VALUES (6)",
		`INSERT INTO workspaces (id, name, owner_uid, idx, state, last_error, vcpus, memory_mib, disk_gib,
		dns, image_tag, firecracker_version, kernel_path, created_at, updated_at, default_user, data_mount, data_gib,
		snapshot_firecracker, snapshot_kernel)
		VALUES ('abc', 'old', 1000, 0, 'stopped', '', 2, 2048, 10, '["1.1.1.1"]', 'hvm/1000/old', 'v', '/k', '2026-10-21T00:00:00Z', '2026-10-21T00:00:00Z', 'dev', '/home', 20, '', '')`,
		"INSERT INTO secrets (workspace_id, name, export, value) VALUES ('abc', 'TOKEN', 1, x'74')",
		`INSERT INTO snapshots (id, owner_uid, label, source, state, vcpus, memory_mib, disk_gib,
		dns, data_mount, data_gib, default_user, created_at)
		VALUES ('def', 1000, 'clean', 'old', 'ready', 2, 2048, 10, '["1.1.1.1"]', '/home', 20, 'dev', '2026-10-21T00:00:00Z')`,
		"INSERT INTO snapshot_secrets (snapshot_id, name, export, value) VALUES ('def', 'TOKEN', 1, x'74')",
	} {
		_, err = db.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())

	s, err := Open(path)
	require.NoError(t, err)
	defer s.Close()
	v, err := s.schemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, len(migrations), v)
	w, err := s.Get(ctx, 1000, "old")
	require.NoError(t, err)
	assert.True(t, w.Hooks.IsZero())
	assert.False(t, w.CreatePending)
	sec, err := s.Secrets(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, []Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}, sec)
	sn, err := s.GetSnapshot(ctx, 1000, "clean")
	require.NoError(t, err)
	assert.True(t, sn.Hooks.IsZero())
	assert.False(t, sn.CreatePending)
	sec, err = s.SnapshotSecrets(ctx, sn.ID)
	require.NoError(t, err)
	assert.Equal(t, []Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}, sec)
}

func TestHooksAndCreatePendingRoundTrip(t *testing.T) {
	s := open(t)
	d := demo("demo", 1000)
	d.Hooks = api.Hooks{OnCreate: []string{"a"}}
	d.CreatePending = true
	w, err := s.Create(ctx, d, nil)
	require.NoError(t, err)
	got, err := s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, w, got)
	assert.Equal(t, api.Hooks{OnCreate: []string{"a"}}, got.Hooks)
	assert.True(t, got.CreatePending)
	var raw string
	require.NoError(t, s.db.QueryRowContext(ctx, "SELECT hooks FROM workspaces WHERE id = ?", w.ID).Scan(&raw))
	assert.JSONEq(t, `{"on_create":["a"]}`, raw)

	other := api.Hooks{OnStart: []string{"b", "c"}, OnSecrets: []string{"d"}}
	require.NoError(t, s.UpdateSpec(ctx, w.ID, SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10, Hooks: other}))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, other, got.Hooks)
	assert.True(t, got.CreatePending, "UpdateSpec leaves create_pending")

	before := got.UpdatedAt
	require.NoError(t, s.SetCreatePending(ctx, w.ID, false))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.False(t, got.CreatePending)
	assert.True(t, got.UpdatedAt.After(before))
	require.NoError(t, s.SetCreatePending(ctx, w.ID, true))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.True(t, got.CreatePending)
	assert.ErrorIs(t, s.SetCreatePending(ctx, "nope", false), ErrNotFound)

	require.NoError(t, s.UpdateSpec(ctx, w.ID, SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10}))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.True(t, got.Hooks.IsZero())
	require.NoError(t, s.db.QueryRowContext(ctx, "SELECT hooks FROM workspaces WHERE id = ?", w.ID).Scan(&raw))
	assert.Empty(t, raw, "zero hooks are stored as an empty string")

	plain, err := s.Create(ctx, demo("plain", 1000), nil)
	require.NoError(t, err)
	got, err = s.GetByID(ctx, plain.ID)
	require.NoError(t, err)
	assert.True(t, got.Hooks.IsZero())
	assert.False(t, got.CreatePending)

	_, err = s.db.ExecContext(ctx, "UPDATE workspaces SET hooks = '{' WHERE id = ?", w.ID)
	require.NoError(t, err)
	_, err = s.GetByID(ctx, w.ID)
	assert.ErrorContains(t, err, "workspace "+w.ID+" hooks")
}

func TestSecretsTargetRoundTrip(t *testing.T) {
	s := open(t)
	secrets := []Secret{
		{Name: "CERT", Value: []byte("pem"), Path: "/etc/ssl/cert.pem", Owner: "dev:dev", Mode: "0640"},
		{Name: "TOKEN", Export: true, Value: []byte("t0k")},
	}
	w, err := s.Create(ctx, demo("demo", 1000), secrets)
	require.NoError(t, err)
	got, err := s.Secrets(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, secrets, got)

	replaced := []Secret{{Name: "KEY", Value: []byte("k"), Path: "/home/dev/.key", Owner: "dev", Mode: "600"}}
	require.NoError(t, s.ReplaceSecrets(ctx, w.ID, replaced))
	got, err = s.Secrets(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, replaced, got)
}

func TestMigrationAddsContextDigest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hvm.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	for _, m := range migrations[:7] {
		_, err = db.ExecContext(ctx, m)
		require.NoError(t, err)
	}
	for _, stmt := range []string{
		"INSERT INTO schema_version (version) VALUES (7)",
		`INSERT INTO workspaces (id, name, owner_uid, idx, state, last_error, vcpus, memory_mib, disk_gib,
		dns, image_tag, firecracker_version, kernel_path, created_at, updated_at, default_user, data_mount, data_gib,
		snapshot_firecracker, snapshot_kernel, hooks, create_pending)
		VALUES ('abc', 'old', 1000, 0, 'stopped', '', 2, 2048, 10, '["1.1.1.1"]', 'hvm/1000/old', 'v', '/k', '2026-10-22T00:00:00Z', '2026-10-22T00:00:00Z', 'dev', '/home', 20, '', '', '{"on_create":["a"]}', 1)`,
		`INSERT INTO snapshots (id, owner_uid, label, source, state, vcpus, memory_mib, disk_gib,
		dns, data_mount, data_gib, default_user, created_at, hooks, create_pending)
		VALUES ('def', 1000, 'clean', 'old', 'ready', 2, 2048, 10, '["1.1.1.1"]', '/home', 20, 'dev', '2026-10-22T00:00:00Z', '', 0)`,
	} {
		_, err = db.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())

	s, err := Open(path)
	require.NoError(t, err)
	defer s.Close()
	v, err := s.schemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, len(migrations), v)
	w, err := s.Get(ctx, 1000, "old")
	require.NoError(t, err)
	assert.Equal(t, "", w.ContextDigest)
	assert.Equal(t, api.Hooks{OnCreate: []string{"a"}}, w.Hooks)
	assert.True(t, w.CreatePending)
	sn, err := s.GetSnapshot(ctx, 1000, "clean")
	require.NoError(t, err)
	assert.Equal(t, "", sn.ContextDigest)
	assert.Equal(t, "old", sn.Source)
}

func TestContextDigestRoundTrip(t *testing.T) {
	s := open(t)
	d := demo("demo", 1000)
	d.ContextDigest = "sha256:aa"
	w, err := s.Create(ctx, d, nil)
	require.NoError(t, err)
	assert.Equal(t, "sha256:aa", w.ContextDigest)
	got, err := s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, w, got)

	require.NoError(t, s.UpdateSpec(ctx, w.ID, SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10, ContextDigest: "sha256:bb"}))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, "sha256:bb", got.ContextDigest)

	require.NoError(t, s.UpdateSpec(ctx, w.ID, SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10}))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, "", got.ContextDigest, "an empty digest clears the column")

	in := demoSnapshot("clean", 1000)
	in.ContextDigest = "sha256:cc"
	sn, err := s.CreateSnapshot(ctx, in, nil)
	require.NoError(t, err)
	assert.Equal(t, "sha256:cc", sn.ContextDigest)
	gotSn, err := s.GetSnapshot(ctx, 1000, "clean")
	require.NoError(t, err)
	assert.Equal(t, sn, gotSn)
	assert.Equal(t, "sha256:cc", gotSn.ContextDigest)
}

func TestMigrationAddsBuildSecretsDigest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hvm.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	for _, m := range migrations[:8] {
		_, err = db.ExecContext(ctx, m)
		require.NoError(t, err)
	}
	for _, stmt := range []string{
		"INSERT INTO schema_version (version) VALUES (8)",
		`INSERT INTO workspaces (id, name, owner_uid, idx, state, last_error, vcpus, memory_mib, disk_gib,
		dns, image_tag, firecracker_version, kernel_path, created_at, updated_at, default_user, data_mount, data_gib,
		snapshot_firecracker, snapshot_kernel, hooks, create_pending, context_digest)
		VALUES ('abc', 'old', 1000, 0, 'stopped', '', 2, 2048, 10, '["1.1.1.1"]', 'hvm/1000/old', 'v', '/k', '2026-10-22T00:00:00Z', '2026-10-22T00:00:00Z', 'dev', '/home', 20, '', '', '', 0, 'sha256:aa')`,
		`INSERT INTO snapshots (id, owner_uid, label, source, state, vcpus, memory_mib, disk_gib,
		dns, data_mount, data_gib, default_user, created_at, hooks, create_pending, context_digest)
		VALUES ('def', 1000, 'clean', 'old', 'ready', 2, 2048, 10, '["1.1.1.1"]', '/home', 20, 'dev', '2026-10-22T00:00:00Z', '', 0, 'sha256:bb')`,
	} {
		_, err = db.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())

	s, err := Open(path)
	require.NoError(t, err)
	defer s.Close()
	v, err := s.schemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, len(migrations), v)
	w, err := s.Get(ctx, 1000, "old")
	require.NoError(t, err)
	assert.Equal(t, "", w.BuildSecretsDigest)
	assert.Equal(t, "sha256:aa", w.ContextDigest)
	sn, err := s.GetSnapshot(ctx, 1000, "clean")
	require.NoError(t, err)
	assert.Equal(t, "", sn.BuildSecretsDigest)
	assert.Equal(t, "sha256:bb", sn.ContextDigest)
}

func TestBuildSecretsDigestRoundTrip(t *testing.T) {
	s := open(t)
	d := demo("demo", 1000)
	d.BuildSecretsDigest = "sha256:aa"
	w, err := s.Create(ctx, d, nil)
	require.NoError(t, err)
	assert.Equal(t, "sha256:aa", w.BuildSecretsDigest)
	got, err := s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, w, got)

	require.NoError(t, s.UpdateSpec(ctx, w.ID, SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10, BuildSecretsDigest: "sha256:bb"}))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, "sha256:bb", got.BuildSecretsDigest)

	require.NoError(t, s.UpdateSpec(ctx, w.ID, SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10}))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, "", got.BuildSecretsDigest, "an empty digest clears the column")

	in := demoSnapshot("clean", 1000)
	in.BuildSecretsDigest = "sha256:cc"
	sn, err := s.CreateSnapshot(ctx, in, nil)
	require.NoError(t, err)
	assert.Equal(t, "sha256:cc", sn.BuildSecretsDigest)
	gotSn, err := s.GetSnapshot(ctx, 1000, "clean")
	require.NoError(t, err)
	assert.Equal(t, sn, gotSn)
	assert.Equal(t, "sha256:cc", gotSn.BuildSecretsDigest)
	list, err := s.ListSnapshots(ctx, 1000, false)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, "sha256:cc", list[0].BuildSecretsDigest)
}

func TestMigrationAddsSSHKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hvm.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	for _, m := range migrations[:9] {
		_, err = db.ExecContext(ctx, m)
		require.NoError(t, err)
	}
	for _, stmt := range []string{
		"INSERT INTO schema_version (version) VALUES (9)",
		`INSERT INTO workspaces (id, name, owner_uid, idx, state, last_error, vcpus, memory_mib, disk_gib,
		dns, image_tag, firecracker_version, kernel_path, created_at, updated_at, default_user, data_mount, data_gib,
		snapshot_firecracker, snapshot_kernel, hooks, create_pending, context_digest, build_secrets_digest)
		VALUES ('abc', 'old', 1000, 0, 'stopped', '', 2, 2048, 10, '["1.1.1.1"]', 'hvm/1000/old', 'v', '/k', '2026-11-02T00:00:00Z', '2026-11-02T00:00:00Z', 'dev', '/home', 20, '', '', '', 0, '', '')`,
		"INSERT INTO secrets (workspace_id, name, export, value, path, owner, mode) VALUES ('abc', 'KEY', 0, x'6b', '~/.ssh/id', '', '')",
		`INSERT INTO snapshots (id, owner_uid, label, source, state, vcpus, memory_mib, disk_gib,
		dns, data_mount, data_gib, default_user, created_at, hooks, create_pending, context_digest, build_secrets_digest)
		VALUES ('def', 1000, 'clean', 'old', 'ready', 2, 2048, 10, '["1.1.1.1"]', '/home', 20, 'dev', '2026-11-02T00:00:00Z', '', 0, '', '')`,
		"INSERT INTO snapshot_secrets (snapshot_id, name, export, value, path, owner, mode) VALUES ('def', 'KEY', 0, x'6b', '~/.ssh/id', '', '')",
	} {
		_, err = db.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())

	s, err := Open(path)
	require.NoError(t, err)
	defer s.Close()
	v, err := s.schemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, len(migrations), v)
	want := []Secret{{Name: "KEY", Value: []byte("k"), Path: "~/.ssh/id"}}
	sec, err := s.Secrets(ctx, "abc")
	require.NoError(t, err)
	assert.Equal(t, want, sec)
	assert.False(t, sec[0].SSHKey)
	sec, err = s.SnapshotSecrets(ctx, "def")
	require.NoError(t, err)
	assert.Equal(t, want, sec)
	assert.False(t, sec[0].SSHKey)
}

func TestSecretsSSHKeyRoundTrip(t *testing.T) {
	s := open(t)
	in := []Secret{{Name: "A", Value: []byte("1")}, {Name: "K", Value: []byte("k"), SSHKey: true, Path: "~/.ssh/id"}}
	w, err := s.Create(ctx, demo("demo", 1000), in)
	require.NoError(t, err)
	got, err := s.Secrets(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, in, got)

	cleared := []Secret{{Name: "A", Value: []byte("1")}, {Name: "K", Value: []byte("k"), Path: "~/.ssh/id"}}
	require.NoError(t, s.ReplaceSecrets(ctx, w.ID, cleared))
	got, err = s.Secrets(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, cleared, got)
	assert.False(t, got[1].SSHKey)

	sn, err := s.CreateSnapshot(ctx, demoSnapshot("clean", 1000), in)
	require.NoError(t, err)
	got, err = s.SnapshotSecrets(ctx, sn.ID)
	require.NoError(t, err)
	assert.Equal(t, in, got)
	assert.True(t, got[1].SSHKey)
}

func TestMigrationAddsSecretsPendingAndAgentProtocol(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hvm.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	for _, m := range migrations[:10] {
		_, err = db.ExecContext(ctx, m)
		require.NoError(t, err)
	}
	for _, stmt := range []string{
		"INSERT INTO schema_version (version) VALUES (10)",
		`INSERT INTO workspaces (id, name, owner_uid, idx, state, last_error, vcpus, memory_mib, disk_gib,
		dns, image_tag, firecracker_version, kernel_path, created_at, updated_at, default_user, data_mount, data_gib,
		snapshot_firecracker, snapshot_kernel, hooks, create_pending, context_digest, build_secrets_digest)
		VALUES ('abc', 'old', 1000, 0, 'stopped', '', 2, 2048, 10, '["1.1.1.1"]', 'hvm/1000/old', 'v', '/k', '2026-11-02T00:00:00Z', '2026-11-02T00:00:00Z', 'dev', '/home', 20, '', '', '', 1, 'sha256:aa', '')`,
		`INSERT INTO snapshots (id, owner_uid, label, source, state, vcpus, memory_mib, disk_gib,
		dns, data_mount, data_gib, default_user, created_at, hooks, create_pending, context_digest, build_secrets_digest)
		VALUES ('def', 1000, 'clean', 'old', 'ready', 2, 2048, 10, '["1.1.1.1"]', '/home', 20, 'dev', '2026-11-02T00:00:00Z', '', 1, 'sha256:aa', '')`,
	} {
		_, err = db.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())

	s, err := Open(path)
	require.NoError(t, err)
	defer s.Close()
	v, err := s.schemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, len(migrations), v)
	w, err := s.GetByID(ctx, "abc")
	require.NoError(t, err)
	assert.False(t, w.SecretsPending)
	assert.Equal(t, 0, w.AgentProtocol)
	assert.True(t, w.CreatePending)
	assert.Equal(t, "sha256:aa", w.ContextDigest)
	sn, err := s.GetSnapshot(ctx, 1000, "clean")
	require.NoError(t, err)
	assert.Equal(t, 0, sn.AgentProtocol)
	assert.True(t, sn.CreatePending)
	assert.Equal(t, "sha256:aa", sn.ContextDigest)
}

func TestSecretsPendingRoundTrip(t *testing.T) {
	s := open(t)
	w, err := s.Create(ctx, demo("demo", 1000), nil)
	require.NoError(t, err)
	assert.False(t, w.SecretsPending)
	got, err := s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.False(t, got.SecretsPending)

	before := got.UpdatedAt
	require.NoError(t, s.SetSecretsPending(ctx, w.ID, true))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.True(t, got.SecretsPending)
	assert.True(t, got.UpdatedAt.After(before))

	require.NoError(t, s.SetSecretsPending(ctx, w.ID, false))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.False(t, got.SecretsPending)

	assert.ErrorIs(t, s.SetSecretsPending(ctx, "nope", true), ErrNotFound)
}

func TestAgentProtocolRoundTrip(t *testing.T) {
	s := open(t)
	d := demo("demo", 1000)
	d.AgentProtocol = 8
	w, err := s.Create(ctx, d, nil)
	require.NoError(t, err)
	assert.Equal(t, 8, w.AgentProtocol)
	got, err := s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, w, got)
	assert.Equal(t, 8, got.AgentProtocol)

	nine := 9
	require.NoError(t, s.UpdateSpec(ctx, w.ID, SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10, AgentProtocol: &nine}))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, 9, got.AgentProtocol)

	before := got.UpdatedAt
	require.NoError(t, s.SetAgentProtocol(ctx, w.ID, 7))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, 7, got.AgentProtocol)
	assert.True(t, got.UpdatedAt.After(before))
	assert.ErrorIs(t, s.SetAgentProtocol(ctx, "nope", 7), ErrNotFound)

	in := demoSnapshot("clean", 1000)
	in.AgentProtocol = 8
	sn, err := s.CreateSnapshot(ctx, in, nil)
	require.NoError(t, err)
	assert.Equal(t, 8, sn.AgentProtocol)
	gotSn, err := s.GetSnapshot(ctx, 1000, "clean")
	require.NoError(t, err)
	assert.Equal(t, sn, gotSn)
	assert.Equal(t, 8, gotSn.AgentProtocol)
	list, err := s.ListSnapshots(ctx, 1000, false)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, 8, list[0].AgentProtocol)
}

func TestUpdateSpecAgentProtocolPointer(t *testing.T) {
	s := open(t)
	w, err := s.Create(ctx, demo("demo", 1000), nil)
	require.NoError(t, err)
	nine := 9
	require.NoError(t, s.UpdateSpec(ctx, w.ID, SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10, AgentProtocol: &nine}))
	require.NoError(t, s.UpdateSpec(ctx, w.ID, SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10}))
	got, err := s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, 9, got.AgentProtocol, "nil leaves the recorded protocol")

	zero := 0
	require.NoError(t, s.UpdateSpec(ctx, w.ID, SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10, AgentProtocol: &zero}))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, got.AgentProtocol, "a pointer to 0 clears it")

	eleven := 11
	require.NoError(t, s.UpdateSpec(ctx, w.ID, SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10, AgentProtocol: &eleven}))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, 11, got.AgentProtocol, "a pointer to 11 writes it")
}

func TestUpdateSpecCreatePending(t *testing.T) {
	s := open(t)
	d := demo("demo", 1000)
	d.CreatePending = true
	w, err := s.Create(ctx, d, nil)
	require.NoError(t, err)

	require.NoError(t, s.UpdateSpec(ctx, w.ID, SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10}))
	got, err := s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.True(t, got.CreatePending, "a nil CreatePending leaves the column")

	no, yes := false, true
	require.NoError(t, s.UpdateSpec(ctx, w.ID, SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10, CreatePending: &no}))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.False(t, got.CreatePending)

	require.NoError(t, s.UpdateSpec(ctx, w.ID, SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10, CreatePending: &yes}))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.True(t, got.CreatePending)
}

func TestMigrationAddsDataHookAndEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hvm.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	for _, m := range migrations[:11] {
		_, err = db.ExecContext(ctx, m)
		require.NoError(t, err)
	}
	for _, stmt := range []string{
		"INSERT INTO schema_version (version) VALUES (11)",
		`INSERT INTO workspaces (id, name, owner_uid, idx, state, last_error, vcpus, memory_mib, disk_gib,
		dns, image_tag, firecracker_version, kernel_path, created_at, updated_at, default_user, data_mount, data_gib,
		snapshot_firecracker, snapshot_kernel, hooks, create_pending, context_digest, build_secrets_digest,
		secrets_pending, agent_protocol)
		VALUES ('abc', 'old', 1000, 0, 'stopped', '', 2, 2048, 10, '["1.1.1.1"]', 'hvm/1000/old', 'v', '/k', '2026-11-03T00:00:00Z', '2026-11-03T00:00:00Z', 'dev', '/home', 20, '', '', '', 1, 'sha256:aa', '', 0, 9)`,
		`INSERT INTO snapshots (id, owner_uid, label, source, state, vcpus, memory_mib, disk_gib,
		dns, data_mount, data_gib, default_user, created_at, hooks, create_pending, context_digest, build_secrets_digest, agent_protocol)
		VALUES ('def', 1000, 'clean', 'old', 'ready', 2, 2048, 10, '["1.1.1.1"]', '/home', 20, 'dev', '2026-11-03T00:00:00Z', '', 1, 'sha256:aa', '', 9)`,
	} {
		_, err = db.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())

	s, err := Open(path)
	require.NoError(t, err)
	defer s.Close()
	v, err := s.schemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, len(migrations), v)
	want := map[string]string{
		"data_create_pending": "0", "image_env": "''", "image_workdir": "''", "env": "''", "workdir": "''",
	}
	for _, table := range []string{"workspaces", "snapshots"} {
		rows, err := s.db.QueryContext(ctx, "SELECT name, dflt_value FROM pragma_table_info('"+table+"')")
		require.NoError(t, err)
		got := map[string]string{}
		for rows.Next() {
			var name string
			var dflt sql.NullString
			require.NoError(t, rows.Scan(&name, &dflt))
			if _, ok := want[name]; ok {
				got[name] = dflt.String
			}
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		assert.Equal(t, want, got, table)
	}
	w, err := s.GetByID(ctx, "abc")
	require.NoError(t, err)
	assert.False(t, w.DataCreatePending)
	assert.Nil(t, w.ImageEnv)
	assert.Equal(t, "", w.ImageWorkdir)
	assert.Nil(t, w.Env)
	assert.Equal(t, "", w.Workdir)
	assert.True(t, w.CreatePending)
	assert.Equal(t, 9, w.AgentProtocol)
	sn, err := s.GetSnapshot(ctx, 1000, "clean")
	require.NoError(t, err)
	assert.False(t, sn.DataCreatePending)
	assert.Nil(t, sn.ImageEnv)
	assert.Equal(t, "", sn.ImageWorkdir)
	assert.Nil(t, sn.Env)
	assert.Equal(t, "", sn.Workdir)
	assert.True(t, sn.CreatePending)
	assert.Equal(t, 9, sn.AgentProtocol)
}

func TestDataCreatePendingRoundTrip(t *testing.T) {
	s := open(t)
	d := demo("demo", 1000)
	d.DataCreatePending = true
	w, err := s.Create(ctx, d, nil)
	require.NoError(t, err)
	assert.True(t, w.DataCreatePending)
	got, err := s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, w, got)
	assert.True(t, got.DataCreatePending)

	before := got.UpdatedAt
	require.NoError(t, s.SetDataCreatePending(ctx, w.ID, false))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.False(t, got.DataCreatePending)
	assert.True(t, got.UpdatedAt.After(before))
	assert.ErrorIs(t, s.SetDataCreatePending(ctx, "nope", true), ErrNotFound)

	require.NoError(t, s.SetDataCreatePending(ctx, w.ID, true))
	require.NoError(t, s.UpdateSpec(ctx, w.ID, SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10}))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.True(t, got.DataCreatePending, "a nil DataCreatePending leaves the column")

	no, yes := false, true
	require.NoError(t, s.UpdateSpec(ctx, w.ID, SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10, DataCreatePending: &no}))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.False(t, got.DataCreatePending)

	require.NoError(t, s.UpdateSpec(ctx, w.ID, SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10, DataCreatePending: &yes}))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.True(t, got.DataCreatePending)
}

func TestEnvRoundTrip(t *testing.T) {
	s := open(t)
	d := demo("demo", 1000)
	d.Env = map[string]string{"PATH": "/x", "A": "it's"}
	d.Workdir = "~/app"
	w, err := s.Create(ctx, d, nil)
	require.NoError(t, err)
	got, err := s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, w, got)
	assert.Equal(t, map[string]string{"PATH": "/x", "A": "it's"}, got.Env)
	assert.Equal(t, "~/app", got.Workdir)
	assert.Nil(t, got.ImageEnv)
	assert.Equal(t, "", got.ImageWorkdir)

	require.NoError(t, s.UpdateSpec(ctx, w.ID, SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10,
		ImageEnv: []string{"PATH=/usr/bin", "PS1=\\$ "}, ImageWorkdir: "/srv",
		Env: map[string]string{"B": "2"}, Workdir: "/work"}))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"PATH=/usr/bin", "PS1=\\$ "}, got.ImageEnv)
	assert.Equal(t, "/srv", got.ImageWorkdir)
	assert.Equal(t, map[string]string{"B": "2"}, got.Env)
	assert.Equal(t, "/work", got.Workdir)

	require.NoError(t, s.UpdateSpec(ctx, w.ID, SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10,
		ImageEnv: []string{}, Env: map[string]string{}}))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.Nil(t, got.ImageEnv, "an empty list reads back nil")
	assert.Nil(t, got.Env, "an empty map reads back nil")
	assert.Equal(t, "", got.ImageWorkdir)
	assert.Equal(t, "", got.Workdir)
	var imageEnv, env string
	require.NoError(t, s.db.QueryRowContext(ctx, "SELECT image_env, env FROM workspaces WHERE id = ?", w.ID).Scan(&imageEnv, &env))
	assert.Equal(t, "", imageEnv)
	assert.Equal(t, "", env)

	e, err := s.Create(ctx, Workspace{Name: "empty", OwnerUID: 1000, Env: map[string]string{}}, nil)
	require.NoError(t, err)
	got, err = s.GetByID(ctx, e.ID)
	require.NoError(t, err)
	assert.Nil(t, got.Env)
}

// TestMigrationAddsBalloon checks migration 13 adds the balloon column and
// reads a row written before it as having no balloon device.
func TestMigrationAddsBalloon(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hvm.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	for _, m := range migrations[:12] {
		_, err = db.ExecContext(ctx, m)
		require.NoError(t, err)
	}
	for _, stmt := range []string{
		"INSERT INTO schema_version (version) VALUES (12)",
		`INSERT INTO workspaces (id, name, owner_uid, idx, state, last_error, vcpus, memory_mib, disk_gib,
		dns, image_tag, firecracker_version, kernel_path, created_at, updated_at, default_user, data_mount, data_gib)
		VALUES ('abc', 'old', 1000, 0, 'suspended', '', 2, 2048, 10, '["1.1.1.1"]', 'hvm/1000/old', 'v', '/k', '2026-11-16T00:00:00Z', '2026-11-16T00:00:00Z', 'dev', '', 0)`,
	} {
		_, err = db.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())

	s, err := Open(path)
	require.NoError(t, err)
	defer s.Close()
	v, err := s.schemaVersion(ctx)
	require.NoError(t, err)
	assert.Equal(t, len(migrations), v)
	assert.Equal(t, 13, v)
	w, err := s.GetByID(ctx, "abc")
	require.NoError(t, err)
	assert.Equal(t, "old", w.Name)
	assert.False(t, w.Balloon)
}

// TestSetBalloon checks a created row has no balloon, SetBalloon records
// one and UpdateSpec leaves the column alone.
func TestSetBalloon(t *testing.T) {
	s := open(t)
	w, err := s.Create(ctx, demo("demo", 1000), nil)
	require.NoError(t, err)
	assert.False(t, w.Balloon)
	got, err := s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.False(t, got.Balloon)

	before := got.UpdatedAt
	require.NoError(t, s.SetBalloon(ctx, w.ID, true))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.True(t, got.Balloon)
	assert.True(t, got.UpdatedAt.After(before))
	assert.ErrorIs(t, s.SetBalloon(ctx, "nope", true), ErrNotFound)

	require.NoError(t, s.UpdateSpec(ctx, w.ID, SpecUpdate{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10}))
	got, err = s.GetByID(ctx, w.ID)
	require.NoError(t, err)
	assert.True(t, got.Balloon, "UpdateSpec leaves the column")
}
