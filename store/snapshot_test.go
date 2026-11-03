package store

import (
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kenaucly/hvm/api"
)

func demoSnapshot(label string, owner int) Snapshot {
	return Snapshot{Label: label, Source: "demo", OwnerUID: owner, VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10,
		DNS: []string{"1.1.1.1", "8.8.8.8"}, DataMount: "/home", DataGiB: 20, DefaultUser: "dev"}
}

func labels(sns []Snapshot) (out []string) {
	for _, sn := range sns {
		out = append(out, sn.Label)
	}
	return out
}

func TestSnapshotRoundTrip(t *testing.T) {
	s := open(t)
	secrets := []Secret{
		{Name: "TOKEN", Export: true, Value: []byte("t0k")},
		{Name: "API_KEY", Value: []byte("k3y"), Path: "/etc/app/key", Owner: "dev", Mode: "0600"},
	}
	in := demoSnapshot("clean", 1000)
	in.Hooks = api.Hooks{OnCreate: []string{"make setup"}, OnStart: []string{"make serve"}}
	in.CreatePending = true
	in.AgentProtocol = 9
	in.DataCreatePending = true
	in.ImageEnv = []string{"PATH=/usr/bin", "PS1=\\$ "}
	in.ImageWorkdir = "/srv"
	in.Env = map[string]string{"PATH": "/x", "A": "it's"}
	in.Workdir = "~/app"
	sn, err := s.CreateSnapshot(ctx, in, secrets)
	require.NoError(t, err)
	assert.Equal(t, SnapshotStateCreating, sn.State)
	assert.Regexp(t, regexp.MustCompile(`^[0-9a-f]{12}$`), sn.ID)
	assert.WithinDuration(t, time.Now(), sn.CreatedAt, time.Second)
	assert.Equal(t, time.UTC, sn.CreatedAt.Location())

	got, err := s.GetSnapshot(ctx, 1000, "clean")
	require.NoError(t, err)
	assert.Equal(t, sn, got)
	assert.Equal(t, "demo", got.Source)
	assert.Equal(t, []string{"1.1.1.1", "8.8.8.8"}, got.DNS)
	assert.Equal(t, "/home", got.DataMount)
	assert.Equal(t, 20, got.DataGiB)
	assert.Equal(t, "dev", got.DefaultUser)
	assert.Equal(t, in.Hooks, got.Hooks)
	assert.True(t, got.CreatePending)
	assert.Equal(t, 9, got.AgentProtocol)
	assert.True(t, got.DataCreatePending)
	assert.Equal(t, []string{"PATH=/usr/bin", "PS1=\\$ "}, got.ImageEnv)
	assert.Equal(t, "/srv", got.ImageWorkdir)
	assert.Equal(t, map[string]string{"PATH": "/x", "A": "it's"}, got.Env)
	assert.Equal(t, "~/app", got.Workdir)

	sec, err := s.SnapshotSecrets(ctx, sn.ID)
	require.NoError(t, err)
	assert.Equal(t, []Secret{
		{Name: "API_KEY", Value: []byte("k3y"), Path: "/etc/app/key", Owner: "dev", Mode: "0600"},
		{Name: "TOKEN", Export: true, Value: []byte("t0k")},
	}, sec)

	require.NoError(t, s.SetSnapshotState(ctx, sn.ID, SnapshotStateReady))
	got, err = s.GetSnapshot(ctx, 1000, "clean")
	require.NoError(t, err)
	assert.Equal(t, "ready", got.State)

	_, err = s.CreateSnapshot(ctx, demoSnapshot("alpha", 1000), nil)
	require.NoError(t, err)
	list, err := s.ListSnapshots(ctx, 1000, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"alpha", "clean"}, labels(list))
	assert.True(t, list[0].Hooks.IsZero())
	assert.False(t, list[0].CreatePending)
	assert.Equal(t, 0, list[0].AgentProtocol)
	assert.False(t, list[0].DataCreatePending)
	assert.Nil(t, list[0].ImageEnv)
	assert.Equal(t, "", list[0].ImageWorkdir)
	assert.Nil(t, list[0].Env)
	assert.Equal(t, "", list[0].Workdir)

	require.NoError(t, s.DeleteSnapshot(ctx, sn.ID))
	_, err = s.GetSnapshot(ctx, 1000, "clean")
	assert.ErrorIs(t, err, ErrSnapshotNotFound)
	sec, err = s.SnapshotSecrets(ctx, sn.ID)
	require.NoError(t, err)
	assert.Empty(t, sec)
	var n int
	require.NoError(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM snapshot_secrets WHERE snapshot_id = ?", sn.ID).Scan(&n))
	assert.Equal(t, 0, n, "secrets are deleted by cascade")

	assert.ErrorIs(t, s.DeleteSnapshot(ctx, sn.ID), ErrSnapshotNotFound)
	assert.ErrorIs(t, s.SetSnapshotState(ctx, "000000000000", SnapshotStateReady), ErrSnapshotNotFound)
}

func TestSnapshotLabelUniquePerOwner(t *testing.T) {
	s := open(t)
	first, err := s.CreateSnapshot(ctx, demoSnapshot("clean", 1000), nil)
	require.NoError(t, err)
	assert.Equal(t, SnapshotStateCreating, first.State)
	_, err = s.CreateSnapshot(ctx, demoSnapshot("clean", 1000), []Secret{{Name: "A", Value: []byte("a")}})
	assert.ErrorIs(t, err, ErrSnapshotExists)
	assert.EqualError(t, err, "snapshot already exists")

	other, err := s.CreateSnapshot(ctx, demoSnapshot("clean", 1001), nil)
	require.NoError(t, err)
	assert.NotEqual(t, first.ID, other.ID)

	_, err = s.Create(ctx, demo("clean", 1000), nil)
	require.NoError(t, err, "a workspace and a snapshot may share a name")
	got, err := s.GetSnapshot(ctx, 1000, "clean")
	require.NoError(t, err)
	assert.Equal(t, first.ID, got.ID)
}

func TestListSnapshotsAll(t *testing.T) {
	s := open(t)
	_, err := s.CreateSnapshot(ctx, demoSnapshot("beta", 1001), nil)
	require.NoError(t, err)
	_, err = s.CreateSnapshot(ctx, demoSnapshot("zeta", 1000), nil)
	require.NoError(t, err)

	mine, err := s.ListSnapshots(ctx, 1000, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"zeta"}, labels(mine))

	all, err := s.ListSnapshots(ctx, 0, true)
	require.NoError(t, err)
	require.Len(t, all, 2)
	assert.Equal(t, []string{"zeta", "beta"}, labels(all), "owner first, then label")
	assert.Equal(t, []int{1000, 1001}, []int{all[0].OwnerUID, all[1].OwnerUID})

	none, err := s.ListSnapshots(ctx, 1002, false)
	require.NoError(t, err)
	assert.Empty(t, none)
}
