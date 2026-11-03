package agent_test

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/kenaucly/hvm/agent"
	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/internal/sshkey/sshkeytest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The ids the fake lookup gives dev, and alice when it knows her.
const (
	devUID, devGID     = 2001, 3001
	aliceUID, aliceGID = 2002, 3002
)

// fakeLookup maps "" and "root" to 0 and "dev" to devUID and devGID, alice
// to aliceUID and aliceGID when alice is set, and fails any other name;
// each user's home is the user's name under home, root's "root". It
// records every name it was asked for and, as the chown of the writer,
// every owner set, without changing any, so the tests run unprivileged.
type fakeLookup struct {
	home   string
	alice  bool
	mu     sync.Mutex
	names  []string
	chowns []chownCall
}

// chownCall is an owner set on dir itself, or on a file in dir when file.
type chownCall struct {
	dir      string
	file     bool
	uid, gid int
}

func (l *fakeLookup) lookup(name string) (int, int, string, error) {
	l.mu.Lock()
	l.names = append(l.names, name)
	l.mu.Unlock()
	switch {
	case name == "", name == "root":
		return 0, 0, filepath.Join(l.home, "root"), nil
	case name == "dev":
		return devUID, devGID, filepath.Join(l.home, "dev"), nil
	case name == "alice" && l.alice:
		return aliceUID, aliceGID, filepath.Join(l.home, "alice"), nil
	case name == "broken":
		return 0, 0, "", fmt.Errorf("user broken: uid %q: invalid syntax", "x")
	}
	return 0, 0, "", fmt.Errorf("user %s: %w", name, agent.ErrUnknownUser)
}

func (l *fakeLookup) chown(f *os.File, uid, gid int) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	c := chownCall{dir: f.Name(), uid: uid, gid: gid}
	if !fi.IsDir() {
		c.dir, c.file = filepath.Dir(f.Name()), true
	}
	l.mu.Lock()
	l.chowns = append(l.chowns, c)
	l.mu.Unlock()
	return nil
}

func yes(string) (bool, error) { return true, nil }

// secretsUnder returns a RunSecrets under a fresh Root, with /run taken for
// a tmpfs and the fake lookup, its homes in another fresh directory.
func secretsUnder(t *testing.T) (agent.RunSecrets, string, *fakeLookup) {
	t.Helper()
	sw, root, l, _ := secretsLogged(t)
	return sw, root, l
}

// secretsLogged is secretsUnder with a logger writing to the returned
// buffer.
func secretsLogged(t *testing.T) (agent.RunSecrets, string, *fakeLookup, *bytes.Buffer) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "hvm")
	l := &fakeLookup{home: t.TempDir()}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	return agent.NewRunSecrets(root, recordUnder(t), yes, l.lookup, l.chown, log, nil), root, l, &logs
}

// recordUnder returns a record of copies in a directory that does not
// exist yet under a fresh temporary directory.
func recordUnder(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "lib", "paths")
}

// names returns the sorted names in dir.
func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	out := []string{}
	for _, e := range entries {
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	fi, err := os.Stat(path)
	require.NoError(t, err, path)
	assert.Equal(t, want, fi.Mode().Perm(), path)
}

func TestWriteSecretsCreatesFiles(t *testing.T) {
	sw, root, l := secretsUnder(t)
	err := sw.WriteSecrets("dev", []wire.Secret{
		{Name: "TOKEN", Export: true, Value: []byte("a'b\nc")},
		{Name: "npmrc", Value: []byte("//registry/:_authToken=x\n")},
	})
	require.NoError(t, err)

	assertMode(t, root, 0o755)
	assertMode(t, filepath.Join(root, "secrets"), 0o700)
	assert.Equal(t, []string{"TOKEN", "npmrc"}, names(t, filepath.Join(root, "secrets")), "no temporary file is left")

	b, err := os.ReadFile(filepath.Join(root, "secrets", "TOKEN"))
	require.NoError(t, err)
	assert.Equal(t, "a'b\nc", string(b))
	assertMode(t, filepath.Join(root, "secrets", "TOKEN"), 0o400)
	b, err = os.ReadFile(filepath.Join(root, "secrets", "npmrc"))
	require.NoError(t, err)
	assert.Equal(t, "//registry/:_authToken=x\n", string(b))
	assertMode(t, filepath.Join(root, "secrets", "npmrc"), 0o400)

	b, err = os.ReadFile(filepath.Join(root, "env"))
	require.NoError(t, err)
	assert.Equal(t, "export TOKEN='a'\\''b\nc'\n", string(b))
	assertMode(t, filepath.Join(root, "env"), 0o440)
	assert.Equal(t, []string{"env", "secrets"}, names(t, root), "no temporary file is left")

	assert.Equal(t, []string{"dev"}, l.names)
	secrets := filepath.Join(root, "secrets")
	assert.Equal(t, []chownCall{
		{dir: secrets, uid: devUID, gid: devGID},
		{dir: secrets, file: true, uid: devUID, gid: devGID},
		{dir: secrets, file: true, uid: devUID, gid: devGID},
		{dir: root, file: true, uid: 0, gid: devGID},
	}, l.chowns, "the directory and the secret files are dev's; the env file is root's, group dev")
}

func TestWriteSecretsReplacesAndRemoves(t *testing.T) {
	sw, root, _ := secretsUnder(t)
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{
		{Name: "TOKEN", Export: true, Value: []byte("old")},
		{Name: "KEY", Value: []byte("k")},
	}))
	// A file the agent did not write is swept too; a directory is left.
	require.NoError(t, os.WriteFile(filepath.Join(root, "secrets", "stray"), []byte("x"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(root, "secrets", "dir"), 0o700))

	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{{Name: "TOKEN2", Value: []byte("new")}}))
	assert.Equal(t, []string{"TOKEN2", "dir"}, names(t, filepath.Join(root, "secrets")))
	b, err := os.ReadFile(filepath.Join(root, "secrets", "TOKEN2"))
	require.NoError(t, err)
	assert.Equal(t, "new", string(b))
	_, err = os.Stat(filepath.Join(root, "env"))
	assert.ErrorIs(t, err, os.ErrNotExist, "no exported secret, no env file")

	require.NoError(t, os.Remove(filepath.Join(root, "secrets", "dir")))
	require.NoError(t, sw.WriteSecrets("dev", nil))
	assert.Empty(t, names(t, filepath.Join(root, "secrets")))
	_, err = os.Stat(filepath.Join(root, "env"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestWriteSecretsRewritesAReadOnlyFile(t *testing.T) {
	sw, root, _ := secretsUnder(t)
	require.NoError(t, sw.WriteSecrets("", []wire.Secret{{Name: "TOKEN", Export: true, Value: []byte("one")}}))
	require.NoError(t, sw.WriteSecrets("", []wire.Secret{{Name: "TOKEN", Export: true, Value: []byte("two")}}))
	b, err := os.ReadFile(filepath.Join(root, "secrets", "TOKEN"))
	require.NoError(t, err)
	assert.Equal(t, "two", string(b))
	b, err = os.ReadFile(filepath.Join(root, "env"))
	require.NoError(t, err)
	assert.Equal(t, "export TOKEN='two'\n", string(b))
}

func TestWriteSecretsNotTmpfs(t *testing.T) {
	root := filepath.Join(t.TempDir(), "hvm")
	l := &fakeLookup{home: t.TempDir()}
	var asked string
	no := func(dir string) (bool, error) { asked = dir; return false, nil }
	err := agent.NewRunSecrets(root, recordUnder(t), no, l.lookup, l.chown, nil, nil).WriteSecrets("dev", []wire.Secret{{Name: "TOKEN", Value: []byte("t")}})
	assert.EqualError(t, err, "/run is not a tmpfs")
	assert.Equal(t, filepath.Dir(root), asked, "the check is on Root's parent")
	_, err = os.Stat(root)
	assert.ErrorIs(t, err, os.ErrNotExist, "nothing is created")

	failing := func(string) (bool, error) { return false, errors.New("statfs /run: permission denied") }
	err = agent.NewRunSecrets(root, recordUnder(t), failing, l.lookup, l.chown, nil, nil).WriteSecrets("dev", nil)
	assert.EqualError(t, err, "statfs /run: permission denied")
	_, err = os.Stat(root)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestWriteSecretsUnknownUser(t *testing.T) {
	root := filepath.Join(t.TempDir(), "hvm")
	// The real lookup, through the test host's passwd file.
	err := agent.NewRunSecrets(root, recordUnder(t), yes, nil, nil, nil, nil).WriteSecrets("nobody2", []wire.Secret{{Name: "TOKEN", Value: []byte("t")}})
	assert.EqualError(t, err, "user nobody2: unknown user")
	_, err = os.Stat(root)
	assert.ErrorIs(t, err, os.ErrNotExist, "nothing is created")
}

func TestWriteSecretsRefusesABadName(t *testing.T) {
	sw, root, _ := secretsUnder(t)
	for _, name := range []string{"", ".", "..", "../x", "a/b", "my-token", "1A"} {
		err := sw.WriteSecrets("dev", []wire.Secret{{Name: "OK", Value: []byte("v")}, {Name: name, Value: []byte("t")}})
		assert.EqualError(t, err, fmt.Sprintf("secret %q: not a valid name", name))
	}
	_, err := os.Stat(root)
	assert.ErrorIs(t, err, os.ErrNotExist, "nothing is created")
}

func TestWriteSecretsWriteError(t *testing.T) {
	sw, root, _ := secretsUnder(t)
	// Root is a file: nothing can be created under it.
	require.NoError(t, os.WriteFile(root, nil, 0o600))
	err := sw.WriteSecrets("dev", []wire.Secret{{Name: "TOKEN", Value: []byte("t")}})
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "secrets: "), err.Error())
}

func TestWriteSecretsEmptySetMakesNoDir(t *testing.T) {
	sw, root, l := secretsUnder(t)
	require.NoError(t, sw.WriteSecrets("dev", nil))
	assert.NoDirExists(t, filepath.Join(root, "secrets"), "an empty set creates nothing")
	assert.Empty(t, l.chowns, "and chowns nothing")
}

func TestWriteSecretsEmptySetSweeps(t *testing.T) {
	sw, root, _ := secretsUnder(t)
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}))
	require.FileExists(t, filepath.Join(root, "env"))

	require.NoError(t, sw.WriteSecrets("dev", nil))
	entries, err := os.ReadDir(filepath.Join(root, "secrets"))
	require.NoError(t, err)
	for _, e := range entries {
		assert.False(t, e.Type().IsRegular(), "left behind: %s", e.Name())
	}
	assert.NoFileExists(t, filepath.Join(root, "env"))
}

func TestWriteSecretsWriteErrorLeavesNoTemp(t *testing.T) {
	root := filepath.Join(t.TempDir(), "hvm")
	l := &fakeLookup{home: t.TempDir()}
	chown := func(f *os.File, uid, gid int) error {
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		if fi.IsDir() {
			return nil
		}
		return errors.New("chown: operation not permitted")
	}
	err := agent.NewRunSecrets(root, recordUnder(t), yes, l.lookup, chown, nil, nil).WriteSecrets("dev", []wire.Secret{{Name: "A", Value: []byte("a")}})
	assert.EqualError(t, err, "secret A: write: chown: operation not permitted")
	assert.Empty(t, names(t, filepath.Join(root, "secrets")), "no temporary file is left")
}

func TestWriteSecretsRealChown(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root to chown")
	}
	root := filepath.Join(t.TempDir(), "hvm")
	l := &fakeLookup{home: t.TempDir()}
	// The fake lookup, the real default chown.
	record := recordUnder(t)
	require.NoError(t, agent.NewRunSecrets(root, record, yes, l.lookup, nil, nil, nil).WriteSecrets("dev", []wire.Secret{{Name: "TOKEN", Export: true, Value: []byte("t"), Path: "~/.ssh/t"}}))
	home := filepath.Join(l.home, "dev")
	for path, want := range map[string][2]uint32{
		filepath.Join(root, "secrets"):          {devUID, devGID},
		filepath.Join(root, "secrets", "TOKEN"): {devUID, devGID},
		filepath.Join(root, "env"):              {0, devGID},
		filepath.Dir(record):                    {0, 0},
		record:                                  {0, 0},
		home:                                    {devUID, devGID},
		filepath.Join(home, ".ssh"):             {devUID, devGID},
		filepath.Join(home, ".ssh", "t"):        {devUID, devGID},
	} {
		fi, err := os.Stat(path)
		require.NoError(t, err)
		st := fi.Sys().(*syscall.Stat_t)
		assert.Equal(t, want, [2]uint32{st.Uid, st.Gid}, path)
	}
}

// devHome creates and returns dev's home under the fake lookup's homes.
func devHome(t *testing.T, l *fakeLookup) string {
	t.Helper()
	home := filepath.Join(l.home, "dev")
	require.NoError(t, os.MkdirAll(home, 0o755))
	return home
}

// readString returns the contents of path.
func readString(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err, path)
	return string(b)
}

func TestWriteSecretsCopiesToPath(t *testing.T) {
	sw, root, l := secretsUnder(t)
	home := devHome(t, l)
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{{Name: "k", Value: []byte("key"), Path: "~/.ssh/id", Mode: 0o400}}))

	target := filepath.Join(home, ".ssh", "id")
	assert.Equal(t, "key", readString(t, target))
	assertMode(t, target, 0o400)
	assertMode(t, filepath.Join(home, ".ssh"), 0o700)
	assert.Equal(t, []string{"id"}, names(t, filepath.Join(home, ".ssh")), "no temporary file is left")
	assert.Equal(t, "key", readString(t, filepath.Join(root, "secrets", "k")), "the canonical file stays")

	assert.Equal(t, target+"\n", readString(t, sw.Record))
	assertMode(t, sw.Record, 0o600)
	assertMode(t, filepath.Dir(sw.Record), 0o700)
	assert.Equal(t, []string{"secrets"}, names(t, root), "the record is not on the tmpfs")

	secrets, ssh, lib := filepath.Join(root, "secrets"), filepath.Join(home, ".ssh"), filepath.Dir(sw.Record)
	assert.Equal(t, []chownCall{
		{dir: secrets, uid: devUID, gid: devGID},
		{dir: secrets, file: true, uid: devUID, gid: devGID},
		{dir: ssh, uid: devUID, gid: devGID},
		{dir: ssh, file: true, uid: devUID, gid: devGID},
		{dir: lib, uid: 0, gid: 0},
		{dir: lib, file: true, uid: 0, gid: 0},
	}, l.chowns, "the made parent and the copy are the owner's; the record, written last, and its directory are root's")
}

func TestWriteSecretsPathDefaults(t *testing.T) {
	sw, _, l := secretsUnder(t)
	home := devHome(t, l)
	abs := filepath.Join(l.home, "abs", "x")
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{
		{Name: "a", Value: []byte("1"), Path: "~/.a"},
		{Name: "b", Value: []byte("2"), Path: abs},
	}))
	assertMode(t, filepath.Join(home, ".a"), 0o600)
	assertMode(t, abs, 0o600)
	assertMode(t, filepath.Dir(abs), 0o700)
	assert.Equal(t, "1", readString(t, filepath.Join(home, ".a")))
	assert.Equal(t, "2", readString(t, abs))
	assert.Equal(t, filepath.Join(home, ".a")+"\n"+abs+"\n", readString(t, sw.Record))
	assert.Equal(t, []string{"dev"}, l.names, "no owner is the Setup's user")
	assert.Contains(t, l.chowns, chownCall{dir: home, file: true, uid: devUID, gid: devGID})
	assert.Contains(t, l.chowns, chownCall{dir: filepath.Dir(abs), uid: devUID, gid: devGID})
	assert.Contains(t, l.chowns, chownCall{dir: filepath.Dir(abs), file: true, uid: devUID, gid: devGID})
}

func TestWriteSecretsPathOwner(t *testing.T) {
	sw, root, l := secretsUnder(t)
	l.alice = true
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{{Name: "k", Value: []byte("v"), Path: "~/.k", Owner: "alice"}}))
	home := filepath.Join(l.home, "alice")
	assert.Equal(t, "v", readString(t, filepath.Join(home, ".k")), "~/ is the owner's home")
	assertMode(t, home, 0o700)
	assert.Equal(t, []string{"dev", "alice"}, l.names)
	assert.Equal(t, []chownCall{
		{dir: filepath.Join(root, "secrets"), uid: devUID, gid: devGID},
		{dir: filepath.Join(root, "secrets"), file: true, uid: devUID, gid: devGID},
		{dir: home, uid: aliceUID, gid: aliceGID},
		{dir: home, file: true, uid: aliceUID, gid: aliceGID},
		{dir: filepath.Dir(sw.Record), uid: 0, gid: 0},
		{dir: filepath.Dir(sw.Record), file: true, uid: 0, gid: 0},
	}, l.chowns, "the canonical file stays the Setup user's")

	sw, root, _ = secretsUnder(t)
	err := sw.WriteSecrets("dev", []wire.Secret{
		{Name: "a", Value: []byte("a")},
		{Name: "k", Value: []byte("v"), Path: "~/.k", Owner: "alice"},
	})
	assert.EqualError(t, err, "secret k: owner alice: unknown user")
	_, err = os.Stat(root)
	assert.ErrorIs(t, err, os.ErrNotExist, "nothing is written")

	// Any other lookup error already names the user, once.
	err = sw.WriteSecrets("dev", []wire.Secret{{Name: "k", Value: []byte("v"), Path: "~/.k", Owner: "broken"}})
	assert.EqualError(t, err, `secret k: user broken: uid "x": invalid syntax`)
}

func TestWriteSecretsRefusesPathUnderRoot(t *testing.T) {
	sw, root, _ := secretsUnder(t)
	for path, shown := range map[string]string{
		root + "/secrets/x":  root + "/secrets/x",
		root + "/../hvm/env": root + "/env",
		root:                 root,
	} {
		err := sw.WriteSecrets("dev", []wire.Secret{{Name: "k", Value: []byte("v"), Path: path}})
		assert.EqualError(t, err, fmt.Sprintf("secret k: path %s is inside %s", shown, root))
	}
	_, err := os.Stat(root)
	assert.ErrorIs(t, err, os.ErrNotExist, "nothing is written")

	// The record of copies is one path per line: a newline would split it,
	// and the next Setup would remove the second line as a dropped copy.
	// The victim is a file of this test's own, never a real path: the
	// suite runs as root on development hosts.
	victim := filepath.Join(t.TempDir(), "victim")
	require.NoError(t, os.WriteFile(victim, []byte("keep"), 0o600))
	split := filepath.Join(t.TempDir(), "a\n"+victim)
	err = sw.WriteSecrets("dev", []wire.Secret{{Name: "k", Value: []byte("v"), Path: split}})
	assert.EqualError(t, err, fmt.Sprintf("secret k: path %q contains a newline", split))
	_, err = os.Stat(root)
	assert.ErrorIs(t, err, os.ErrNotExist, "nothing is written")
	assert.Equal(t, "keep", readString(t, victim), "the second line is untouched")

	// A sibling whose name only starts with the root's is not inside it.
	sibling := root + "x"
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{{Name: "k", Value: []byte("v"), Path: sibling}}))
	assert.Equal(t, "v", readString(t, sibling))
}

func TestWriteSecretsRemovesDroppedPath(t *testing.T) {
	sw, root, l, logs := secretsLogged(t)
	home := devHome(t, l)
	paths := sw.Record
	other := filepath.Join(home, ".other")
	require.NoError(t, os.WriteFile(other, []byte("mine"), 0o600))

	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{
		{Name: "a", Value: []byte("a"), Path: "~/.a"},
		{Name: "b", Value: []byte("b"), Path: "~/.b"},
	}))
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{{Name: "a", Value: []byte("a"), Path: "~/.a"}}))
	assert.NoFileExists(t, filepath.Join(home, ".b"), "a dropped path is removed")
	assert.FileExists(t, filepath.Join(home, ".a"))
	assert.Equal(t, filepath.Join(home, ".a")+"\n", readString(t, paths))

	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{{Name: "a", Value: []byte("a")}}))
	assert.NoFileExists(t, filepath.Join(home, ".a"), "a secret that lost its path loses the copy")
	assert.FileExists(t, filepath.Join(root, "secrets", "a"))
	assert.NoFileExists(t, paths, "no path is left")
	assert.Empty(t, logs.String())

	// A recorded path that is now a directory, a symlink or gone is left as
	// it is and logged; a file never recorded is never touched.
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{
		{Name: "c", Value: []byte("c"), Path: "~/.c"},
		{Name: "d", Value: []byte("d"), Path: "~/.d"},
		{Name: "e", Value: []byte("e"), Path: "~/.e"},
	}))
	c, d, e := filepath.Join(home, ".c"), filepath.Join(home, ".d"), filepath.Join(home, ".e")
	require.NoError(t, os.Remove(c))
	require.NoError(t, os.Mkdir(c, 0o700))
	require.NoError(t, os.Remove(d))
	require.NoError(t, os.Symlink(other, d))
	require.NoError(t, os.Remove(e))
	require.NoError(t, sw.WriteSecrets("dev", nil))
	assert.DirExists(t, c)
	link, err := os.Readlink(d)
	require.NoError(t, err)
	assert.Equal(t, other, link)
	assert.Equal(t, "mine", readString(t, other))
	assert.NoFileExists(t, paths)
	for _, p := range []string{c, d, e} {
		assert.Contains(t, logs.String(), "path="+p, logs.String())
	}
	assert.NotContains(t, logs.String(), "level=ERROR")
}

// TestWriteSecretsKeepsUnremovedCopy pins the record after an unlink of a
// dropped copy fails: the path stays listed, so the next Setup tries again,
// and goes once the unlink succeeds.
func TestWriteSecretsKeepsUnremovedCopy(t *testing.T) {
	sw, _, l, logs := secretsLogged(t)
	home := devHome(t, l)
	a, b := filepath.Join(home, ".a"), filepath.Join(home, ".b")
	fail := true
	sw = agent.WithUnlink(sw, func(path string) error {
		if fail && path == b {
			return syscall.EBUSY
		}
		return syscall.Unlink(path)
	})
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{
		{Name: "a", Value: []byte("a"), Path: "~/.a"},
		{Name: "b", Value: []byte("b"), Path: "~/.b"},
	}))

	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{{Name: "a", Value: []byte("a"), Path: "~/.a"}}))
	assert.FileExists(t, b, "the unlink failed")
	assert.Contains(t, logs.String(), `msg="secret copy not removed" path=`+b)
	assert.Equal(t, a+"\n"+b+"\n", readString(t, sw.Record), "a copy not removed stays recorded")

	require.NoError(t, sw.WriteSecrets("dev", nil))
	assert.FileExists(t, b, "still failing, still kept")
	assert.Equal(t, b+"\n", readString(t, sw.Record))

	fail = false
	require.NoError(t, sw.WriteSecrets("dev", nil))
	assert.NoFileExists(t, a)
	assert.NoFileExists(t, b, "the next Setup removed it")
	assert.NoFileExists(t, sw.Record)
}

// TestWriteSecretsDropsUnreachableCopy pins a recorded copy whose parent
// directory became a regular file: Lstat fails with ENOTDIR, the copy is
// gone, and the record drops it rather than warn at every Setup.
func TestWriteSecretsDropsUnreachableCopy(t *testing.T) {
	sw, _, l, logs := secretsLogged(t)
	home := devHome(t, l)
	dir := filepath.Join(home, ".d")
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{{Name: "k", Value: []byte("v"), Path: "~/.d/k"}}))
	require.NoError(t, os.RemoveAll(dir))
	require.NoError(t, os.WriteFile(dir, []byte("mine"), 0o600))

	require.NoError(t, sw.WriteSecrets("dev", nil))
	assert.Contains(t, logs.String(), "path="+filepath.Join(dir, "k"))
	assert.NoFileExists(t, sw.Record, "an unreachable copy is gone")
	assert.Equal(t, "mine", readString(t, dir))
}

func TestRecordFileDefault(t *testing.T) {
	assert.Equal(t, "/var/lib/hvm/paths", agent.RecordFile, "on the root disk, not the tmpfs")
}

// TestWriteSecretsRecordOutlivesTmpfs pins why the record is on the root
// disk: a boot empties /run/hvm, and a copy dropped while the workspace
// was stopped must still go at the next Setup.
func TestWriteSecretsRecordOutlivesTmpfs(t *testing.T) {
	sw, root, l := secretsUnder(t)
	home := devHome(t, l)
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{{Name: "k", Value: []byte("v"), Path: "~/.k"}}))
	require.FileExists(t, filepath.Join(home, ".k"))

	require.NoError(t, os.RemoveAll(root))
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{{Name: "j", Value: []byte("w")}}))
	assert.NoFileExists(t, filepath.Join(home, ".k"), "the boot emptied the tmpfs, not the record")
	assert.NoFileExists(t, sw.Record, "no copy is left")
}

// TestWriteSecretsRecordAfterFailedCopy pins the record after a copy fails:
// the copies this run wrote and the recorded ones still wanted, never a
// path no Setup wrote, so that a later Setup cannot unlink a user's own
// file there.
func TestWriteSecretsRecordAfterFailedCopy(t *testing.T) {
	sw, _, l := secretsUnder(t)
	home := devHome(t, l)
	require.NoError(t, os.WriteFile(filepath.Join(home, "blocker"), nil, 0o600))
	a, c, d := filepath.Join(home, ".a"), filepath.Join(home, ".c"), filepath.Join(home, ".d")
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{
		{Name: "a", Value: []byte("a1"), Path: "~/.a"},
		{Name: "c", Value: []byte("c1"), Path: "~/.c"},
	}))

	err := sw.WriteSecrets("dev", []wire.Secret{
		{Name: "a", Value: []byte("a2"), Path: "~/.a"},
		{Name: "b", Value: []byte("b"), Path: "~/blocker/x"},
		{Name: "c", Value: []byte("c2"), Path: "~/.c"},
		{Name: "d", Value: []byte("d"), Path: "~/.d"},
	})
	assert.EqualError(t, err, "secret b: write: open: not a directory")
	assert.Equal(t, "a2", readString(t, a), "the copies before the failure are written")
	assert.Equal(t, "c1", readString(t, c), "the copies after it are not")
	assert.NoFileExists(t, d)
	assert.Equal(t, a+"\n"+c+"\n", readString(t, sw.Record), "a written, c recorded earlier, d never written")

	// d is now the user's own file: the next Setup without it leaves it.
	require.NoError(t, os.WriteFile(d, []byte("mine"), 0o600))
	require.NoError(t, sw.WriteSecrets("dev", nil))
	assert.NoFileExists(t, a)
	assert.NoFileExists(t, c)
	assert.Equal(t, "mine", readString(t, d))
	assert.NoFileExists(t, sw.Record)
}

func TestWriteSecretsPathRotation(t *testing.T) {
	sw, _, l := secretsUnder(t)
	home := devHome(t, l)
	target := filepath.Join(home, ".k")
	inode := func() uint64 {
		t.Helper()
		fi, err := os.Stat(target)
		require.NoError(t, err)
		return fi.Sys().(*syscall.Stat_t).Ino
	}
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{{Name: "k", Value: []byte("one"), Path: "~/.k", Mode: 0o400}}))
	before := inode()
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{{Name: "k", Value: []byte("two"), Path: "~/.k", Mode: 0o400}}))
	assert.Equal(t, "two", readString(t, target))
	assert.NotEqual(t, before, inode(), "the copy is replaced by rename, not rewritten")
	assert.Equal(t, []string{".k"}, names(t, home), "no temporary file is left")

	// A path that passes to another secret keeps its copy, with the new value.
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{{Name: "j", Value: []byte("three"), Path: "~/.k"}}))
	assert.Equal(t, "three", readString(t, target))
	assert.Equal(t, target+"\n", readString(t, sw.Record))
}

func TestEnvLineAndParse(t *testing.T) {
	assert.Equal(t, "export A='x'\\''y'\n", agent.EnvLine("A", []byte("x'y")))
	got, bad, err := agent.ParseEnvFile(strings.NewReader(agent.EnvLine("A", []byte("x'y")) + agent.EnvLine("B", nil)))
	require.NoError(t, err)
	assert.Empty(t, bad)
	assert.Equal(t, []string{"A=x'y", "B="}, got)

	multi := "line one\nit's 'quoted'\n\nend"
	got, bad, err = agent.ParseEnvFile(strings.NewReader(agent.EnvLine("K", []byte(multi)) + agent.EnvLine("Z", []byte("z"))))
	require.NoError(t, err)
	assert.Empty(t, bad)
	assert.Equal(t, []string{"K=" + multi, "Z=z"}, got)

	got, bad, err = agent.ParseEnvFile(strings.NewReader(""))
	require.NoError(t, err)
	assert.Empty(t, bad)
	assert.Empty(t, got)

	got, bad, err = agent.ParseEnvFile(strings.NewReader("export A='a'"))
	require.NoError(t, err)
	assert.Empty(t, bad)
	assert.Equal(t, []string{"A=a"}, got, "the last newline may be missing")
}

func TestParseEnvFileRejectsOtherFormats(t *testing.T) {
	for in, want := range map[string]struct {
		vars []string
		bad  []int
	}{
		"FOO=bar\n":                   {nil, []int{1}},
		"export A='a'\nB=b\n":         {[]string{"A=a"}, []int{2}},
		"export A=a\n":                {nil, []int{1}},
		"export ='a'\n":               {nil, []int{1}},
		"export A='a\n":               {nil, []int{1}},
		"export A='a'x\n":             {nil, []int{1}},
		"export A='a'\nexport B='b'x": {[]string{"A=a"}, []int{2}},
	} {
		vars, bad, err := agent.ParseEnvFile(strings.NewReader(in))
		require.NoError(t, err, "%q", in)
		assert.Equal(t, want.vars, vars, "%q", in)
		assert.Equal(t, want.bad, bad, "%q", in)
	}
}

func TestParseEnvFileSkipsBadLines(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		vars     []string
		bad      []int
	}{
		{"bad line between good ones", "export A='1'\ngarbage\nexport B='2'\n", []string{"A=1", "B=2"}, []int{2}},
		{"export inside a value is data", "export M='x\nexport X=y'\n", []string{"M=x\nexport X=y"}, nil},
		{"numbering counts value lines", "export M='a\nb'\ngarbage\nexport B='2'\n", []string{"M=a\nb", "B=2"}, []int{3}},
		{"unterminated value ends the parse", "export A='1'\nexport U='never\n", []string{"A=1"}, []int{2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vars, bad, err := agent.ParseEnvFile(strings.NewReader(tc.in))
			require.NoError(t, err)
			assert.Equal(t, tc.vars, vars)
			assert.Equal(t, tc.bad, bad)
		})
	}
}

func TestParseEnvFileTooLarge(t *testing.T) {
	line := agent.EnvLine("A", []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))
	var b strings.Builder
	for b.Len() <= 2<<20 {
		b.WriteString(line)
	}
	in := b.String()[:2<<20+1]
	_, _, err := agent.ParseEnvFile(strings.NewReader(in))
	assert.Error(t, err)

	_, _, err = agent.ParseEnvFile(strings.NewReader(in[:2<<20]))
	assert.NoError(t, err, "2 MiB itself is accepted")
}

func TestStatfsTmpfs(t *testing.T) {
	mounts, err := os.ReadFile("/proc/mounts")
	if err != nil {
		t.Skip("no /proc/mounts:", err)
	}
	shm := false
	for _, line := range strings.Split(string(mounts), "\n") {
		if f := strings.Fields(line); len(f) >= 3 && f[1] == "/dev/shm" && f[2] == "tmpfs" {
			shm = true
		}
	}
	if !shm {
		t.Skip("/dev/shm is not a tmpfs here")
	}
	tmpfs, err := agent.StatfsTmpfs("/proc")
	require.NoError(t, err)
	assert.False(t, tmpfs, "procfs is no tmpfs")
	tmpfs, err = agent.StatfsTmpfs("/dev/shm")
	require.NoError(t, err)
	assert.True(t, tmpfs, "/dev/shm is a tmpfs")
	_, err = agent.StatfsTmpfs("/nonexistent-hvm")
	assert.EqualError(t, err, "statfs /nonexistent-hvm: no such file or directory")
}

// pathChown is the fake lookup's chown adapted to the path signature of a
// Keyring: it records the owner set on path in the same list.
func (l *fakeLookup) pathChown(path string, uid, gid int) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	c := chownCall{dir: path, uid: uid, gid: gid}
	if !fi.IsDir() {
		c.dir, c.file = filepath.Dir(path), true
	}
	l.mu.Lock()
	l.chowns = append(l.chowns, c)
	l.mu.Unlock()
	return nil
}

// secretsWithKeys is secretsUnder with a Keyring under root/ssh whose
// chowns the fake lookup records, closed when t ends.
func secretsWithKeys(t *testing.T) (agent.RunSecrets, string, *fakeLookup, *agent.Keyring) {
	t.Helper()
	skipWithoutUnixSocket(t)
	root := filepath.Join(t.TempDir(), "hvm")
	l := &fakeLookup{home: t.TempDir()}
	k := agent.NewKeyring(filepath.Join(root, "ssh"), l.pathChown)
	t.Cleanup(func() { k.Close() })
	return agent.NewRunSecrets(root, recordUnder(t), yes, l.lookup, l.chown, nil, k), root, l, k
}

// sockLine is the env file line exporting the socket of k.
func sockLine(k *agent.Keyring) string {
	return agent.EnvLine("SSH_AUTH_SOCK", []byte(k.Socket()))
}

func TestWriteSecretsLoadsSSHKey(t *testing.T) {
	sw, root, l, k := secretsWithKeys(t)
	ed, pub := sshkeytest.Ed25519(t)
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{
		{Name: "git_ssh_key", Value: ed, SSHKey: true},
		{Name: "TOKEN", Export: true, Value: []byte("t")},
	}))

	assert.Equal(t, string(ed), readString(t, filepath.Join(root, "secrets", "git_ssh_key")), "the key is a secret file too")
	assert.Equal(t, filepath.Join(root, "ssh", "agent.sock"), k.Socket())
	assert.Equal(t, agent.EnvLine("TOKEN", []byte("t"))+sockLine(k), readString(t, filepath.Join(root, "env")))

	keys, err := dialAgent(t, k.Socket()).List()
	require.NoError(t, err)
	require.Len(t, keys, 1)
	assert.Equal(t, "git_ssh_key", keys[0].Comment)
	assert.Equal(t, pub.Marshal(), keys[0].Marshal())

	secrets, ssh := filepath.Join(root, "secrets"), filepath.Join(root, "ssh")
	assert.Equal(t, []chownCall{
		{dir: secrets, uid: devUID, gid: devGID},
		{dir: secrets, file: true, uid: devUID, gid: devGID},
		{dir: secrets, file: true, uid: devUID, gid: devGID},
		{dir: root, file: true, uid: 0, gid: devGID},
		{dir: ssh, uid: 0, gid: 0},
		{dir: ssh, file: true, uid: devUID, gid: devGID},
		{dir: ssh, uid: devUID, gid: devGID},
	}, l.chowns, "the keyring, loaded last, has its directory and socket dev's, the directory root's until the socket is in place")
}

func TestWriteSecretsEnvFileForKeyAlone(t *testing.T) {
	sw, root, l, k := secretsWithKeys(t)
	ed, _ := sshkeytest.Ed25519(t)
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{{Name: "git_ssh_key", Value: ed, SSHKey: true}}))

	env := filepath.Join(root, "env")
	assert.Equal(t, sockLine(k), readString(t, env), "the socket line alone")
	assertMode(t, env, 0o440)
	assert.Contains(t, l.chowns, chownCall{dir: root, file: true, uid: 0, gid: devGID}, "root's, group dev")
}

func TestWriteSecretsNoKeyNoSocketLine(t *testing.T) {
	sw, root, _, k := secretsWithKeys(t)
	ed, _ := sshkeytest.Ed25519(t)
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{
		{Name: "git_ssh_key", Value: ed, SSHKey: true},
		{Name: "TOKEN", Export: true, Value: []byte("t")},
	}))
	require.FileExists(t, k.Socket())

	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}))
	assert.Equal(t, agent.EnvLine("TOKEN", []byte("t")), readString(t, filepath.Join(root, "env")), "no SSH_AUTH_SOCK line")
	assert.NoDirExists(t, filepath.Join(root, "ssh"), "the socket and its directory are gone")
	assert.NoFileExists(t, filepath.Join(root, "ssh"))

	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{{Name: "git_ssh_key", Value: ed, SSHKey: true}}))
	require.FileExists(t, k.Socket())
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{{Name: "A", Value: []byte("a")}}))
	assert.NoFileExists(t, filepath.Join(root, "env"), "nothing exported and no key: no env file")
	assert.NoDirExists(t, filepath.Join(root, "ssh"))
}

func TestWriteSecretsRefusesBadKey(t *testing.T) {
	sw, root, l, k := secretsWithKeys(t)
	err := sw.WriteSecrets("dev", []wire.Secret{{Name: "A", Value: []byte("1")}, {Name: "K", Value: []byte("x"), SSHKey: true}})
	assert.EqualError(t, err, "secret K: not an openssh private key")
	_, err = os.Stat(root)
	assert.ErrorIs(t, err, os.ErrNotExist, "nothing is written")
	assert.NoFileExists(t, k.Socket())
	assert.Empty(t, l.names, "the keys are parsed before the user is looked up")

	err = sw.WriteSecrets("dev", []wire.Secret{{Name: "A", Value: []byte("1")}, {Name: "K", Value: sshkeytest.Encrypted(t), SSHKey: true}})
	assert.EqualError(t, err, "secret K: key has a passphrase; give it as passphrase beside the source, or decrypt a copy with ssh-keygen -p")
	_, err = os.Stat(root)
	assert.ErrorIs(t, err, os.ErrNotExist, "nothing is written")
	assert.NoFileExists(t, k.Socket())

	// A refusal after a good flagged set keeps that set's files and keys.
	ed, pub := sshkeytest.Ed25519(t)
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{{Name: "A", Value: []byte("1")}, {Name: "K", Value: ed, SSHKey: true}}))
	keys, err := dialAgent(t, k.Socket()).List()
	require.NoError(t, err)
	require.Len(t, keys, 1)

	err = sw.WriteSecrets("dev", []wire.Secret{{Name: "A", Value: []byte("1")}, {Name: "K", Value: []byte("x"), SSHKey: true}})
	assert.EqualError(t, err, "secret K: not an openssh private key")
	assert.Equal(t, string(ed), readString(t, filepath.Join(root, "secrets", "K")))
	assert.Equal(t, sockLine(k), readString(t, filepath.Join(root, "env")))
	keys, err = dialAgent(t, k.Socket()).List()
	require.NoError(t, err)
	require.Len(t, keys, 1)
	assert.Equal(t, "K", keys[0].Comment)
	assert.Equal(t, pub.Marshal(), keys[0].Marshal())
}

func TestWriteSecretsKeyWithPath(t *testing.T) {
	sw, _, l, k := secretsWithKeys(t)
	home := devHome(t, l)
	ed, _ := sshkeytest.Ed25519(t)
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{{Name: "git_ssh_key", Value: ed, SSHKey: true, Path: "~/.ssh/id"}}))

	assert.Equal(t, string(ed), readString(t, filepath.Join(home, ".ssh", "id")))
	keys, err := dialAgent(t, k.Socket()).List()
	require.NoError(t, err)
	require.Len(t, keys, 1)
	assert.Equal(t, "git_ssh_key", keys[0].Comment)
}

func TestWriteSecretsKeyringFailureAfterFiles(t *testing.T) {
	sw, root, l, k := secretsWithKeys(t)
	home := devHome(t, l)
	// The keyring's directory is a regular file: it cannot be made.
	require.NoError(t, os.MkdirAll(root, 0o755))
	require.NoError(t, os.WriteFile(k.Dir, nil, 0o600))
	ed, _ := sshkeytest.Ed25519(t)
	err := sw.WriteSecrets("dev", []wire.Secret{
		{Name: "git_ssh_key", Value: ed, SSHKey: true, Path: "~/.ssh/id"},
		{Name: "TOKEN", Export: true, Value: []byte("t")},
	})
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "ssh agent: "), err.Error())

	assert.Equal(t, string(ed), readString(t, filepath.Join(root, "secrets", "git_ssh_key")))
	assert.Equal(t, "t", readString(t, filepath.Join(root, "secrets", "TOKEN")))
	assert.Equal(t, agent.EnvLine("TOKEN", []byte("t"))+sockLine(k), readString(t, filepath.Join(root, "env")))
	assert.Equal(t, string(ed), readString(t, filepath.Join(home, ".ssh", "id")), "the copies are placed before the keyring loads")
}

func TestWriteSecretsNilKeysWithoutKeyTouchesNothing(t *testing.T) {
	root := filepath.Join(t.TempDir(), "hvm")
	l := &fakeLookup{home: t.TempDir()}
	sw := agent.NewRunSecrets(root, recordUnder(t), yes, l.lookup, l.chown, nil, nil)
	require.NoError(t, sw.WriteSecrets("dev", []wire.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}))
	assert.NoDirExists(t, filepath.Join(root, "ssh"))
	assert.NoFileExists(t, filepath.Join(root, "ssh"))
	assert.Equal(t, agent.EnvLine("TOKEN", []byte("t")), readString(t, filepath.Join(root, "env")))
}
