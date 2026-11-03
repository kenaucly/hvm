package manager_test

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/guest/guesttest"
	"github.com/kenaucly/hvm/internal/sshkey/sshkeytest"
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
	got, _, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}, io.Discard)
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
	f.r.output("docker image inspect", imageConfig("dev\n"))
	w := f.createWithData(t, 1000, "demo", "/home", 20)
	_, _, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}, io.Discard)
	require.NoError(t, err)
	f.r.show = []string{showActive}
	_, err = f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	got, _, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Export: true, Value: []byte("t2")}, {Name: "NPMRC", Value: []byte("n")}}, io.Discard)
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

// An empty list, nil as the wire delivers it, clears the stored rows and delivers a Setup without
// secrets to a running workspace; with nothing stored it is unchanged.
func TestSetSecretsEmptyListClearsRows(t *testing.T) {
	f := newFixture(t)
	f.withAgent(t, guesttest.Mounting(t, wire.Hello{Protocol: wire.Protocol}))
	w := f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "A", Value: []byte("1")}, {Name: "B", Value: []byte("2")}})
	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	require.Len(t, secretRows(t, f, w.ID), 2)
	setups := len(f.agent.Setups())

	got, unchanged, err := f.m.SetSecrets(ctx, 1000, "demo", nil, io.Discard)
	require.NoError(t, err)
	assert.False(t, unchanged)
	assert.Equal(t, "running", got.State)
	assert.Empty(t, got.Secrets)
	assert.Empty(t, secretRows(t, f, w.ID))
	all := f.agent.Setups()
	require.Len(t, all, setups+1, "the empty set was delivered")
	assert.Empty(t, all[len(all)-1].Secrets)

	f.create(t, 1000, "bare")
	_, unchanged, err = f.m.SetSecrets(ctx, 1000, "bare", nil, io.Discard)
	require.NoError(t, err)
	assert.True(t, unchanged)
}

func TestSetSecretsDeliveryFailureKeepsRows(t *testing.T) {
	f := newFixture(t)
	f.withAgent(t, guesttest.Mounting(t, wire.Hello{Protocol: wire.Protocol}))
	w := f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}})
	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	f.withAgent(t, guesttest.FailingSetup(t, wire.Hello{Protocol: wire.Protocol}, "secret TOKEN: write: boom"))
	_, _, err = f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Export: true, Value: []byte("t2")}}, io.Discard)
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
	_, _, err = f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t2")}}, io.Discard)
	require.True(t, errors.Is(err, ErrGuest), err)
	assert.EqualError(t, err, "secrets stored; the guest agent is too old to take them; stop the workspace and run hvm rebuild")
	assert.Equal(t, []store.Secret{{Name: "TOKEN", Value: []byte("t2")}}, secretRows(t, f, w.ID))
}

func TestSetSecretsOldAgentRecordsProtocol(t *testing.T) {
	f := newFixture(t)
	f.withAgent(t, guesttest.Mounting(t, wire.Hello{Protocol: wire.Protocol}))
	w := f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t")}})
	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	f.withAgent(t, guesttest.Listen(t, guesttest.Agent(wire.Hello{Protocol: 3}, nil)))
	_, _, err = f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t2")}}, io.Discard)
	assert.EqualError(t, err, "secrets stored; the guest agent is too old to take them; stop the workspace and run hvm rebuild")
	assert.Equal(t, 3, storeRow(t, f, w.ID).AgentProtocol, "the refusal records the agent's protocol")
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
	key, _ := sshkeytest.Ed25519(t)
	assert.Equal(t, []wire.Secret{{Name: "K", Value: key, SSHKey: true, Path: "~/.ssh/id"}},
		SetupFromRows(w, []store.Secret{{Name: "K", Value: key, SSHKey: true, Path: "~/.ssh/id"}}).Secrets,
		"the ssh_key flag")
}

// framePath returns a clean path of 4096 bytes under ~/ for secret i, none a
// prefix of another.
func framePath(i int) string {
	p := fmt.Sprintf("~/%05d_", i)
	return p + strings.Repeat("p", 4096-len(p))
}

// frameSecrets returns n secrets with empty values, each copied to its own
// framePath: nothing bounds their number, so they alone can fill a frame.
func frameSecrets(n int) []api.Secret {
	list := make([]api.Secret, n)
	for i := range list {
		list[i] = api.Secret{Name: fmt.Sprintf("S%05d", i), Path: framePath(i)}
	}
	return list
}

const frameError = "invalid request: secrets and environment do not fit the setup frame of 2 MiB"

func TestCheckSetupFrame(t *testing.T) {
	w := store.Workspace{Name: "demo", DefaultUser: "dev", ImageEnv: []string{"F="}}
	var rows []store.Secret
	for i := range 400 {
		rows = append(rows, store.Secret{Name: fmt.Sprintf("S%05d", i), Path: framePath(i)})
	}
	// payload is the encoded Setup's payload length: the frame less the
	// wire's 5-byte header, the length the encoder and the agent's decoder
	// compare against wire.MaxPayload.
	payload := func() int {
		var buf bytes.Buffer
		require.NoError(t, wire.NewEncoder(&buf).WriteJSON(wire.TypeSetup, SetupFromRows(w, rows)))
		return buf.Len() - 5
	}
	// Fill the payload to the limit exactly with one image env entry.
	w.ImageEnv[0] += strings.Repeat("f", wire.MaxPayload-payload())
	require.Equal(t, wire.MaxPayload, payload())
	assert.NoError(t, CheckSetupFrame(w, rows), "a payload at the limit fits")

	more := append(slices.Clone(rows), store.Secret{Name: "S99999", Path: framePath(99999)})
	err := CheckSetupFrame(w, more)
	require.ErrorIs(t, err, ErrInvalid)
	assert.EqualError(t, err, frameError, "one more 4096 byte path is over")

	w.ImageEnv[0] += "f"
	err = CheckSetupFrame(w, rows)
	require.ErrorIs(t, err, ErrInvalid)
	assert.EqualError(t, err, frameError, "a payload one byte over the limit")
}

func TestSetSecretsRefusesOversizedFrame(t *testing.T) {
	f := newFixture(t)
	f.withAgent(t, guesttest.Mounting(t, wire.Hello{Protocol: wire.Protocol}))
	f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t")}})
	f.r.show = []string{showActive}
	w, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	require.Equal(t, "running", w.State)
	setups := len(f.agent.Setups())
	_, _, err = f.m.SetSecrets(ctx, 1000, "demo", frameSecrets(600), io.Discard)
	require.ErrorIs(t, err, ErrInvalid)
	assert.EqualError(t, err, frameError)
	assert.Equal(t, []store.Secret{{Name: "TOKEN", Value: []byte("t")}}, secretRows(t, f, w.ID), "the stored rows are unchanged")
	assert.Len(t, f.agent.Setups(), setups, "the agent received no Setup")
	assert.False(t, storeRow(t, f, w.ID).SecretsPending)
}

func TestCreateRefusesOversizedFrame(t *testing.T) {
	f := newFixture(t)
	_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Secrets: frameSecrets(600)}, contextTar(t), io.Discard)
	require.ErrorIs(t, err, ErrInvalid)
	assert.EqualError(t, err, frameError)
	_, err = f.st.Get(ctx, 1000, "demo")
	assert.ErrorIs(t, err, store.ErrNotFound, "the row is removed again")
	entries, err := os.ReadDir(filepath.Join(f.data, "vms"))
	assert.True(t, errors.Is(err, fs.ErrNotExist) || err == nil && len(entries) == 0, "the workspace directory is removed: %v %v", entries, err)
	assert.Contains(t, f.r.calls(), "docker rmi hvm/1000/demo:user", "the user image is dropped")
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
	gotW, _, err := f.m.SetSecrets(ctx, 1000, "demo", list, io.Discard)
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
	_, _, err = f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t")}}, io.Discard)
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
	_, _, err = f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t2")}}, io.Discard)
	assert.ErrorIs(t, err, ErrBusy)
	assert.Equal(t, []store.Secret{{Name: "TOKEN", Value: []byte("t")}}, secretRows(t, f, w.ID))
}

func TestSetSecretsLimits(t *testing.T) {
	f := newFixture(t)
	w := f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t")}})
	_, _, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "DEPLOY_KEY", Value: bytes.Repeat([]byte("k"), 70<<10)}}, io.Discard)
	require.ErrorIs(t, err, ErrInvalid)
	assert.EqualError(t, err, "invalid request: secret DEPLOY_KEY: 70 KiB is over the 64 KiB limit")
	assert.Equal(t, []store.Secret{{Name: "TOKEN", Value: []byte("t")}}, secretRows(t, f, w.ID))
}

func TestSetSecretsNotFound(t *testing.T) {
	f := newFixture(t)
	_, _, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t")}}, io.Discard)
	assert.True(t, errors.Is(err, store.ErrNotFound), err)
}

func TestSetSecretsStoredWhenSuspended(t *testing.T) {
	f := newFixture(t)
	w := f.suspended(t, 1000, "demo")
	_, _, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "OLD", Value: []byte("o")}}, io.Discard)
	require.NoError(t, err)
	setups := len(f.agent.Setups())
	got, _, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "suspended", got.State)
	assert.Equal(t, []api.SecretInfo{{Name: "TOKEN", Export: true}}, got.Secrets)
	assert.Equal(t, []store.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}, secretRows(t, f, w.ID))
	assert.Len(t, f.agent.Setups(), setups, "a suspended workspace only stores")
}

// An unchanged set, in any order, stores, delivers and runs nothing.
func TestSetSecretsUnchangedDoesNothing(t *testing.T) {
	f := newFixture(t)
	a := newHookAgent(t, map[string]hookScript{"echo ran": {out: "ran\n"}})
	f.withAgent(t, a.Server)
	f.r.output("docker image inspect", imageConfig("dev\n"))
	w, err := f.m.Create(ctx, 1000, api.CreateSpec{
		Name:    "demo",
		Hooks:   api.Hooks{OnSecrets: []string{"echo ran"}},
		Secrets: []api.Secret{{Name: "A", Value: []byte("1")}, {Name: "B", Value: []byte("2")}},
	}, contextTar(t), io.Discard)
	require.NoError(t, err)
	_, _, err = f.startLogged(t, 1000, "demo")
	require.NoError(t, err)
	rows, updated := secretRows(t, f, w.ID), storeRow(t, f, w.ID).UpdatedAt
	setups, execs := len(a.Setups()), len(a.Execs())
	require.Equal(t, 1, setups, "the start sent its Setup")

	var log bytes.Buffer
	got, unchanged, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "B", Value: []byte("2")}, {Name: "A", Value: []byte("1")}}, &log)
	require.NoError(t, err)
	assert.True(t, unchanged)
	assert.Equal(t, "running", got.State)
	assert.Equal(t, []api.SecretInfo{{Name: "A"}, {Name: "B"}}, got.Secrets)
	assert.NotContains(t, log.String(), "echo ran", "no on_secrets marker")
	assert.Empty(t, log.String())
	assert.Len(t, a.Setups(), setups, "no second Setup")
	assert.Len(t, a.Execs(), execs, "no hook ran")
	assert.Equal(t, rows, secretRows(t, f, w.ID))
	assert.Equal(t, updated, storeRow(t, f, w.ID).UpdatedAt, "the rows were not replaced")
}

func TestSetSecretsModeChangeStores(t *testing.T) {
	f := newFixture(t)
	w := f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "A", Value: []byte("1")}, {Name: "npmrc", Value: []byte("n"), Path: "~/.npmrc"}})
	got, unchanged, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "A", Value: []byte("1")}, {Name: "npmrc", Value: []byte("n"), Path: "~/.npmrc", Mode: "0400"}}, io.Discard)
	require.NoError(t, err)
	assert.False(t, unchanged)
	assert.Equal(t, []api.SecretInfo{{Name: "A"}, {Name: "npmrc", Path: "~/.npmrc", Mode: "0400"}}, got.Secrets)
	assert.Equal(t, []store.Secret{{Name: "A", Value: []byte("1")}, {Name: "npmrc", Value: []byte("n"), Path: "~/.npmrc", Mode: "0400"}}, secretRows(t, f, w.ID))
}

func TestSetSecretsValueChangeStores(t *testing.T) {
	f := newFixture(t)
	f.withAgent(t, guesttest.Mounting(t, wire.Hello{Protocol: wire.Protocol}))
	w := f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "A", Value: []byte("1")}, {Name: "B", Value: []byte("2")}})
	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	setups := len(f.agent.Setups())
	_, unchanged, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "A", Value: []byte("1")}, {Name: "B", Value: []byte("3")}}, io.Discard)
	require.NoError(t, err)
	assert.False(t, unchanged)
	want := []store.Secret{{Name: "A", Value: []byte("1")}, {Name: "B", Value: []byte("3")}}
	assert.Equal(t, want, secretRows(t, f, w.ID))
	got := f.agent.Setups()
	require.Len(t, got, setups+1, "the new set was delivered")
	assert.Equal(t, []wire.Secret{{Name: "A", Value: []byte("1")}, {Name: "B", Value: []byte("3")}}, got[len(got)-1].Secrets)
}

// The store reads an empty value back as nil; the same empty value sent
// again is still unchanged.
func TestSetSecretsUnchangedEmptyValue(t *testing.T) {
	f := newFixture(t)
	f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "E", Value: []byte{}}})
	_, unchanged, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "E", Value: []byte{}}}, io.Discard)
	require.NoError(t, err)
	assert.True(t, unchanged)
}

// A changed ssh_key flag over the same value is a changed set: it is stored
// and reported, and the same flagged set again is unchanged.
func TestSetSecretsSSHKeyFlagChangeStores(t *testing.T) {
	f := newFixture(t)
	key, _ := sshkeytest.Ed25519(t)
	w := f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "K", Value: key}})
	flagged := []api.Secret{{Name: "K", Value: key, SSHKey: true}}
	got, unchanged, err := f.m.SetSecrets(ctx, 1000, "demo", flagged, io.Discard)
	require.NoError(t, err)
	assert.False(t, unchanged)
	assert.Equal(t, []store.Secret{{Name: "K", Value: key, SSHKey: true}}, secretRows(t, f, w.ID))
	assert.Equal(t, []api.SecretInfo{{Name: "K", SSHKey: true}}, got.Secrets)
	_, unchanged, err = f.m.SetSecrets(ctx, 1000, "demo", flagged, io.Discard)
	require.NoError(t, err)
	assert.True(t, unchanged)
}

// TestStartCarriesSSHKey pins that a start's Setup carries the ssh_key flag.
func TestStartCarriesSSHKey(t *testing.T) {
	f := newFixture(t)
	f.withAgent(t, guesttest.Mounting(t, wire.Hello{Protocol: wire.Protocol}))
	key, _ := sshkeytest.Ed25519(t)
	f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "K", Value: key, SSHKey: true}})
	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	got := f.agent.Setups()
	require.NotEmpty(t, got)
	assert.Equal(t, []wire.Secret{{Name: "K", Value: key, SSHKey: true}}, got[len(got)-1].Secrets)
}

// TestCreateRefusesBadSSHKey pins that a flagged value that is not an
// unencrypted key refuses the create before any build.
func TestCreateRefusesBadSSHKey(t *testing.T) {
	f := newFixture(t)
	_, err := f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Secrets: []api.Secret{{Name: "K", SSHKey: true, Value: []byte("x")}}}, contextTar(t), io.Discard)
	assert.ErrorIs(t, err, ErrInvalid)
	assert.ErrorContains(t, err, "secret K: not an openssh private key")
	_, err = f.st.Get(ctx, 1000, "demo")
	assert.ErrorIs(t, err, store.ErrNotFound)

	_, err = f.m.Create(ctx, 1000, api.CreateSpec{Name: "demo", Secrets: []api.Secret{{Name: "K", SSHKey: true, Value: sshkeytest.Encrypted(t)}}}, contextTar(t), io.Discard)
	assert.ErrorIs(t, err, ErrInvalid)
	assert.ErrorContains(t, err, "secret K: key has a passphrase; give it as passphrase beside the source, or decrypt a copy with ssh-keygen -p")
	_, err = f.st.Get(ctx, 1000, "demo")
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.Equal(t, -1, indexOf(f.r.calls(), "docker buildx build"), "refused before the build")
}

// A build-only secret in the list is neither stored nor counted: the same
// stored set with one added is unchanged.
func TestSetSecretsBuildOnlyIgnored(t *testing.T) {
	f := newFixture(t)
	w := f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "A", Value: []byte("1")}})
	got, unchanged, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "A", Value: []byte("1")}, {Name: "K", BuildOnly: true, Value: []byte("k")}}, io.Discard)
	require.NoError(t, err)
	assert.True(t, unchanged)
	assert.Equal(t, []api.SecretInfo{{Name: "A"}}, got.Secrets)
	assert.Equal(t, []store.Secret{{Name: "A", Value: []byte("1")}}, secretRows(t, f, w.ID))
}

func TestSetSecretsDeliveryFailureSetsPending(t *testing.T) {
	f := newFixture(t)
	f.withAgent(t, guesttest.Mounting(t, wire.Hello{Protocol: wire.Protocol}))
	w := f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t")}})
	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	assert.False(t, storeRow(t, f, w.ID).SecretsPending)
	f.withAgent(t, guesttest.FailingSetup(t, wire.Hello{Protocol: wire.Protocol}, "secret TOKEN: write: boom"))
	_, _, err = f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t2")}}, io.Discard)
	require.ErrorIs(t, err, ErrGuest)
	assert.Equal(t, []store.Secret{{Name: "TOKEN", Value: []byte("t2")}}, secretRows(t, f, w.ID), "the rows were replaced")
	assert.True(t, storeRow(t, f, w.ID).SecretsPending)
}

// failSecretWrites makes every insert into the fixture's secrets table fail
// until the returned func runs, through a trigger added over a second
// connection to the store's database file.
func failSecretWrites(t *testing.T, f *fixture) (restore func()) {
	t.Helper()
	db, err := sql.Open("sqlite", f.db)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	_, err = db.Exec("CREATE TRIGGER fail_secrets BEFORE INSERT ON secrets BEGIN SELECT RAISE(ABORT, 'boom'); END")
	require.NoError(t, err)
	return func() {
		_, err := db.Exec("DROP TRIGGER fail_secrets")
		require.NoError(t, err)
	}
}

// The flag is set before the rows are replaced: a failed write leaves the
// old rows behind a set flag, and the next call with the same old values
// delivers them rather than returning unchanged.
func TestSetSecretsReplaceFailureSetsPending(t *testing.T) {
	f := newFixture(t)
	f.withAgent(t, guesttest.Mounting(t, wire.Hello{Protocol: wire.Protocol}))
	w := f.createWithSecrets(t, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t")}})
	f.r.show = []string{showActive}
	_, err := f.m.Start(ctx, 1000, "demo", io.Discard)
	require.NoError(t, err)
	setups := len(f.agent.Setups())

	restore := failSecretWrites(t, f)
	_, _, err = f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t2")}}, io.Discard)
	require.ErrorContains(t, err, "boom")
	assert.Equal(t, []store.Secret{{Name: "TOKEN", Value: []byte("t")}}, secretRows(t, f, w.ID), "the old rows stay")
	assert.True(t, storeRow(t, f, w.ID).SecretsPending)
	assert.Len(t, f.agent.Setups(), setups, "nothing was delivered")

	restore()
	_, unchanged, err := f.m.SetSecrets(ctx, 1000, "demo", []api.Secret{{Name: "TOKEN", Value: []byte("t")}}, io.Discard)
	require.NoError(t, err)
	assert.False(t, unchanged)
	assert.Len(t, f.agent.Setups(), setups+1, "the old rows were delivered")
	assert.False(t, storeRow(t, f, w.ID).SecretsPending)
}

func TestSetupCarriesEnvironment(t *testing.T) {
	w := store.Workspace{DefaultUser: "dev", ImageEnv: []string{"PATH=/opt/bin", "PS1=$ "},
		Env: map[string]string{"B": "2", "A": "1"}, ImageWorkdir: "/srv"}
	got := SetupFromRows(w, nil)
	assert.Equal(t, []string{"PATH=/opt/bin", "PS1=$ "}, got.ImageEnv, "the image's ENV as stored")
	assert.Equal(t, []string{"A=1", "B=2"}, got.Env, "the env key in name order")
	assert.Equal(t, "/srv", got.Workdir, "the image's WORKDIR without a workdir key")

	w.Workdir = "~/app"
	assert.Equal(t, "~/app", SetupFromRows(w, nil).Workdir, "the workdir key wins")

	got = SetupFromRows(store.Workspace{DefaultUser: "dev"}, nil)
	assert.Nil(t, got.ImageEnv)
	assert.Nil(t, got.Env)
	assert.Empty(t, got.Workdir)
}
