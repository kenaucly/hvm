package manager_test

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/guest/guesttest"
	. "github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// secretRows returns the store's secrets of workspace id.
func secretRows(t *testing.T, f *fixture, id string) []store.Secret {
	t.Helper()
	rows, err := f.st.Secrets(ctx, id)
	require.NoError(t, err)
	return rows
}

func TestSetSecretsStoredWhenStopped(t *testing.T) {
	f := newFixture(t)
	f.withAgent(t, guesttest.Mounting(t, wire.Hello{Protocol: wire.Protocol}))
	w := f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "OLD", Value: []byte("o")}})
	got, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "stopped", got.State)
	assert.Equal(t, []api.SecretInfo{{Name: "TOKEN", Export: true}}, got.Secrets)
	assert.Equal(t, []store.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}, secretRows(t, f, w.ID))
	assert.Empty(t, f.agent.Setups(), "a stopped workspace only stores")
}

func TestSetSecretsDeliversWhenRunning(t *testing.T) {
	tree := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tree, "etc"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tree, "etc", "passwd"), []byte("root:x:0:0::/root:/bin/sh\ndev:x:1001:1001::/home/dev:/bin/sh\n"), 0o644))
	f := newFixture(t)
	f.withAgent(t, guesttest.Mounting(t, wire.Hello{Protocol: wire.Protocol}))
	f.r.tree = tree
	f.r.output("docker image inspect", "dev\n")
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	_, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}, io.Discard)
	require.NoError(t, err)
	f.r.show = []string{showActive}
	_, err = f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	got, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Export: true, Value: []byte("t2")}, {Name: "NPMRC", Value: []byte("n")}}, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "running", got.State)
	assert.Equal(t, []api.SecretInfo{{Name: "NPMRC"}, {Name: "TOKEN", Export: true}}, got.Secrets)
	// The second Setup is built from the rows SetSecrets wrote, not read back:
	// its mount, names and values, in name order as a start sends them.
	mounts := []wire.Mount{{Label: "hvm-data", Path: "/home"}}
	id := IdentityOf(storeRow(t, f, w.ID))
	assert.Equal(t, []wire.Setup{
		{Mounts: mounts, Secrets: []wire.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}, User: "dev", Identity: id},
		{Mounts: mounts, Secrets: []wire.Secret{{Name: "NPMRC", Value: []byte("n")}, {Name: "TOKEN", Export: true, Value: []byte("t2")}}, User: "dev", Identity: id},
	}, f.agent.Setups())
	assert.Equal(t, []store.Secret{{Name: "NPMRC", Value: []byte("n")}, {Name: "TOKEN", Export: true, Value: []byte("t2")}}, secretRows(t, f, w.ID))
}

func TestSetSecretsDeliveryFailureKeepsRows(t *testing.T) {
	f := newFixture(t)
	f.withAgent(t, guesttest.Mounting(t, wire.Hello{Protocol: wire.Protocol}))
	w := f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}})
	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	f.withAgent(t, guesttest.FailingSetup(t, wire.Hello{Protocol: wire.Protocol}, "secret TOKEN: write: boom"))
	_, err = f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Export: true, Value: []byte("t2")}}, io.Discard)
	require.ErrorIs(t, err, ErrGuest)
	assert.EqualError(t, err, "secrets stored; delivery failed: secret TOKEN: write: boom; they apply at the next start")
	assert.Len(t, f.agent.Setups(), 1, "the new set was sent")
	assert.Equal(t, []store.Secret{{Name: "TOKEN", Export: true, Value: []byte("t2")}}, secretRows(t, f, w.ID))
	assert.Equal(t, "running", storeRow(t, f, w.ID).State)
}

func TestSetSecretsOldAgentSaysRebuild(t *testing.T) {
	f := newFixture(t)
	f.withAgent(t, guesttest.Mounting(t, wire.Hello{Protocol: wire.Protocol}))
	w := f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t")}})
	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: 3}, nil)))
	_, err = f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t2")}}, io.Discard)
	require.True(t, errors.Is(err, ErrGuest), err)
	assert.EqualError(t, err, "secrets stored; the guest agent is too old to take them; stop the workspace and run hvm rebuild")
	assert.Equal(t, []store.Secret{{Name: "TOKEN", Value: []byte("t2")}}, secretRows(t, f, w.ID))
}

func TestSetupFromRows(t *testing.T) {
	w := store.Workspace{DefaultUser: "dev", DataMount: "/home", DataGiB: 20}
	rows := []store.Secret{{Name: "NPMRC", Value: []byte("n")}, {Name: "TOKEN", Export: true, Value: []byte("t")}}
	assert.Equal(t, wire.Setup{
		Mounts:   []wire.Mount{{Label: "hvm-data", Path: "/home"}},
		Secrets:  []wire.Secret{{Name: "NPMRC", Value: []byte("n")}, {Name: "TOKEN", Export: true, Value: []byte("t")}},
		User:     "dev",
		Identity: IdentityOf(w),
	}, SetupFromRows(w, rows))
	w = store.Workspace{DefaultUser: "dev"}
	assert.Equal(t, wire.Setup{User: "dev", Identity: IdentityOf(w)}, SetupFromRows(w, nil),
		"no data disk and no rows")
}

func TestSetupCarriesTargets(t *testing.T) {
	w := store.Workspace{DefaultUser: "dev"}
	rows := []store.Secret{
		{Name: "k", Value: []byte("v"), Path: "~/.k", Owner: "dev", Mode: "0400"},
		{Name: "m", Value: []byte("w"), Path: "/etc/m", Mode: "640"},
		{Name: "n", Value: []byte("x")},
	}
	assert.Equal(t, []wire.Secret{
		{Name: "k", Value: []byte("v"), Path: "~/.k", Owner: "dev", Mode: 0o400},
		{Name: "m", Value: []byte("w"), Path: "/etc/m", Mode: 0o640},
		{Name: "n", Value: []byte("x")},
	}, SetupFromRows(w, rows).Secrets)

	// A stored mode that does not parse is a programming error: it is
	// logged and sent as 0, the defaults.
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	got := SetupFromRows(w, []store.Secret{{Name: "k", Path: "~/.k", Mode: "0x9"}}).Secrets
	assert.Equal(t, []wire.Secret{{Name: "k", Path: "~/.k"}}, got)
	assert.Contains(t, logs.String(), `mode=0x9`, logs.String())

	f := newFixture(t)
	f.withAgent(t, guesttest.Mounting(t, wire.Hello{Protocol: wire.Protocol}))
	ws := f.create(t, 1000, "demo")
	list := []api.Secret{{Name: "k", Value: []byte("v"), Path: "~/.k", Owner: "dev", Mode: "0400"}}
	gotW, err := f.m.SetSecrets(ctx, 1000, "demo", list, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, []api.SecretInfo{{Name: "k", Path: "~/.k", Owner: "dev", Mode: "0400"}}, gotW.Secrets)
	assert.Equal(t, []store.Secret{{Name: "k", Value: []byte("v"), Path: "~/.k", Owner: "dev", Mode: "0400"}}, secretRows(t, f, ws.ID))
}

func TestSetupCarriesWorkspaceIdentity(t *testing.T) {
	w := store.Workspace{Idx: 1, Name: "demo2", DNS: []string{"1.1.1.1"}}
	want := wire.Identity{Hostname: "demo2", DNS: []string{"1.1.1.1"}}
	assert.Equal(t, want, IdentityOf(w))
	assert.Equal(t, want, SetupFromRows(w, nil).Identity)
}

func TestSetSecretsUnreachableGuestKeepsRows(t *testing.T) {
	f := newFixture(t)
	f.withAgent(t, guesttest.Mounting(t, wire.Hello{Protocol: wire.Protocol}))
	w := f.create(t, 1000, "demo")
	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	f.withAgent(t, guesttest.Refusing(t))
	_, err = f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t")}}, io.Discard)
	require.ErrorIs(t, err, ErrGuest)
	assert.True(t, strings.HasPrefix(err.Error(), "secrets stored; delivery failed: "), err.Error())
	assert.Contains(t, err.Error(), "; they apply at the next start")
	assert.Equal(t, []store.Secret{{Name: "TOKEN", Value: []byte("t")}}, secretRows(t, f, w.ID))
}

func TestSetSecretsBusyDuringStart(t *testing.T) {
	f := newFixture(t)
	w := f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t")}})
	unlock, err := Lock(f.m, 1000, "demo")
	require.NoError(t, err)
	defer unlock()
	_, err = f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t2")}}, io.Discard)
	assert.ErrorIs(t, err, ErrBusy)
	assert.Equal(t, []store.Secret{{Name: "TOKEN", Value: []byte("t")}}, secretRows(t, f, w.ID))
}

func TestSetSecretsLimits(t *testing.T) {
	f := newFixture(t)
	w := f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t")}})
	_, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "DEPLOY_KEY", Value: bytes.Repeat([]byte("k"), 70<<10)}}, io.Discard)
	require.ErrorIs(t, err, ErrInvalid)
	assert.EqualError(t, err, "invalid request: secret DEPLOY_KEY: 70 KiB is over the 64 KiB limit")
	assert.Equal(t, []store.Secret{{Name: "TOKEN", Value: []byte("t")}}, secretRows(t, f, w.ID))
}

func TestSetSecretsNotFound(t *testing.T) {
	f := newFixture(t)
	_, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t")}}, io.Discard)
	assert.True(t, errors.Is(err, store.ErrNotFound), err)
}

func TestSetSecretsStoredWhenSuspended(t *testing.T) {
	f := newFixture(t)
	w := f.suspended(t, 1000, "demo")
	_, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "OLD", Value: []byte("o")}}, io.Discard)
	require.NoError(t, err)
	setups := len(f.agent.Setups())
	got, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "suspended", got.State)
	assert.Equal(t, []api.SecretInfo{{Name: "TOKEN", Export: true}}, got.Secrets)
	assert.Equal(t, []store.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}, secretRows(t, f, w.ID))
	assert.Len(t, f.agent.Setups(), setups, "a suspended workspace only stores")
}
