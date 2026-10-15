package agent_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/kenaucly/hvm/agent"
	"github.com/kenaucly/hvm/agent/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The ids the fake lookup gives dev.
const devUID, devGID = 2001, 3001

// fakeLookup maps "" and "root" to 0 and "dev" to devUID and devGID, and
// fails any other name. It records every name it was asked for and, as the
// chown of the writer, every owner set, without changing any, so the tests
// run unprivileged.
type fakeLookup struct {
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

func (l *fakeLookup) lookup(name string) (int, int, error) {
	l.mu.Lock()
	l.names = append(l.names, name)
	l.mu.Unlock()
	switch name {
	case "", "root":
		return 0, 0, nil
	case "dev":
		return devUID, devGID, nil
	}
	return 0, 0, fmt.Errorf("user %s: unknown user", name)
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
// a tmpfs and the fake lookup.
func secretsUnder(t *testing.T) (agent.RunSecrets, string, *fakeLookup) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "hvm")
	l := &fakeLookup{}
	return agent.NewRunSecrets(root, yes, l.lookup, l.chown), root, l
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
	l := &fakeLookup{}
	var asked string
	no := func(dir string) (bool, error) { asked = dir; return false, nil }
	err := agent.NewRunSecrets(root, no, l.lookup, l.chown).WriteSecrets("dev", []wire.Secret{{Name: "TOKEN", Value: []byte("t")}})
	assert.EqualError(t, err, "/run is not a tmpfs")
	assert.Equal(t, filepath.Dir(root), asked, "the check is on Root's parent")
	_, err = os.Stat(root)
	assert.ErrorIs(t, err, os.ErrNotExist, "nothing is created")

	failing := func(string) (bool, error) { return false, errors.New("statfs /run: permission denied") }
	err = agent.NewRunSecrets(root, failing, l.lookup, l.chown).WriteSecrets("dev", nil)
	assert.EqualError(t, err, "statfs /run: permission denied")
	_, err = os.Stat(root)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestWriteSecretsUnknownUser(t *testing.T) {
	root := filepath.Join(t.TempDir(), "hvm")
	// The real lookup, through the test host's passwd file.
	err := agent.NewRunSecrets(root, yes, nil, nil).WriteSecrets("nobody2", []wire.Secret{{Name: "TOKEN", Value: []byte("t")}})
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
	l := &fakeLookup{}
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
	err := agent.NewRunSecrets(root, yes, l.lookup, chown).WriteSecrets("dev", []wire.Secret{{Name: "A", Value: []byte("a")}})
	assert.EqualError(t, err, "secret A: write: chown: operation not permitted")
	assert.Empty(t, names(t, filepath.Join(root, "secrets")), "no temporary file is left")
}

func TestWriteSecretsRealChown(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root to chown")
	}
	root := filepath.Join(t.TempDir(), "hvm")
	l := &fakeLookup{}
	// The fake lookup, the real default chown.
	require.NoError(t, agent.NewRunSecrets(root, yes, l.lookup, nil).WriteSecrets("dev", []wire.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}))
	for path, want := range map[string][2]uint32{
		filepath.Join(root, "secrets"):          {devUID, devGID},
		filepath.Join(root, "secrets", "TOKEN"): {devUID, devGID},
		filepath.Join(root, "env"):              {0, devGID},
	} {
		fi, err := os.Stat(path)
		require.NoError(t, err)
		st := fi.Sys().(*syscall.Stat_t)
		assert.Equal(t, want, [2]uint32{st.Uid, st.Gid}, path)
	}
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
