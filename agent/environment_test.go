package agent_test

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kenaucly/hvm/agent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMergeEnv pins the merge of Review Focus 3: image entries as they are,
// a literal $ included, YAML entries expanded against the base, the image's
// entries and the YAML entries before them, an unknown name expanding to ""
// and a ~ kept, a YAML name replacing the image's entry in place.
func TestMergeEnv(t *testing.T) {
	base := []string{"PATH=/usr/bin", "HOME=/home/dev", "USER=dev"}
	image := []string{"PATH=/opt/bin:/usr/bin", "PS1=\\$ "}
	env := []string{"LANG=C.UTF-8", "PATH=$HOME/.local/bin:${PATH}", "X=$NOPE"}
	assert.Equal(t, []string{"PATH=/home/dev/.local/bin:/opt/bin:/usr/bin", "PS1=\\$ ", "LANG=C.UTF-8", "X="}, agent.MergeEnv(base, image, env))
	assert.Nil(t, agent.MergeEnv(base, nil, nil))

	assert.Equal(t, []string{"A=1", "B=1:/usr/bin", "C=~/x"}, agent.MergeEnv(base, nil, []string{"A=1", "B=$A:$PATH", "C=~/x"}),
		"a YAML entry sees the ones before it, and the base PATH without an image one")
	assert.Equal(t, []string{"A=$B"}, agent.MergeEnv(base, []string{"A=$B"}, nil), "image entries are never expanded")
}

// readMode returns the content and permission bits of the file at path.
func readMode(t *testing.T, path string) (string, os.FileMode) {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	info, err := os.Stat(path)
	require.NoError(t, err)
	return string(b), info.Mode().Perm()
}

func TestOSEnvironmentWritesFiles(t *testing.T) {
	root := t.TempDir()
	e := agent.NewOSEnvironment(root, nil, nil)
	require.NoError(t, e.Write(self(t), []string{"PATH=/opt/bin"}, []string{"A=it's", "B=two\nlines"}, "~/app"))

	envPath := filepath.Join(root, "etc", "hvm", "env")
	content, mode := readMode(t, envPath)
	assert.Equal(t, agent.EnvLine("PATH", []byte("/opt/bin"))+agent.EnvLine("A", []byte("it's"))+agent.EnvLine("B", []byte("two\nlines")), content)
	assert.Equal(t, os.FileMode(0o644), mode)
	content, mode = readMode(t, filepath.Join(root, "etc", "hvm", "workdir"))
	assert.Equal(t, "~/app\n", content)
	assert.Equal(t, os.FileMode(0o644), mode)
	info, err := os.Stat(filepath.Join(root, "etc", "hvm"))
	require.NoError(t, err)
	assert.True(t, info.IsDir())

	// Review Focus 4: a quote and a newline round-trip.
	f, err := os.Open(envPath)
	require.NoError(t, err)
	vars, bad, err := agent.ParseEnvFile(f)
	f.Close()
	require.NoError(t, err)
	assert.Empty(t, bad)
	assert.Equal(t, []string{"PATH=/opt/bin", "A=it's", "B=two\nlines"}, vars)

	// Review Focus 6: an empty environment removes both files.
	require.NoError(t, e.Write(self(t), nil, nil, ""))
	_, err = os.Stat(envPath)
	assert.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Join(root, "etc", "hvm", "workdir"))
	assert.ErrorIs(t, err, os.ErrNotExist)
	info, err = os.Stat(filepath.Join(root, "etc", "hvm"))
	require.NoError(t, err)
	assert.True(t, info.IsDir(), "etc/hvm stays")

	// Removing what is not there is no error.
	require.NoError(t, e.Write(self(t), nil, nil, ""))
}

func TestOSEnvironmentWriteError(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "etc"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "etc", "hvm"), nil, 0o644))
	err := agent.NewOSEnvironment(root, nil, nil).Write(self(t), []string{"A=1"}, nil, "/srv")
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "env file: "), err.Error())
	err = agent.NewOSEnvironment(root, nil, nil).Write(self(t), nil, nil, "")
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "env file: "), "a removal fails the same way: %s", err.Error())

	root = t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "etc", "hvm", "workdir", "x"), 0o755))
	err = agent.NewOSEnvironment(root, nil, nil).Write(self(t), []string{"A=1"}, nil, "/srv")
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "workdir file: "), err.Error())
}

func TestOSEnvironmentUnknownUser(t *testing.T) {
	root := t.TempDir()
	lookup := func(string) (*user.User, error) { return nil, errors.New(`unknown user "ghost"`) }
	err := agent.NewOSEnvironment(root, nil, lookup).Write("ghost", nil, []string{"A=$HOME"}, "/srv")
	assert.EqualError(t, err, `unknown user "ghost"`)
	_, err = os.Stat(filepath.Join(root, "etc"))
	assert.ErrorIs(t, err, os.ErrNotExist, "nothing is written")
}

// TestOSEnvironmentExpandsForTheUser pins the base a YAML entry expands
// against: the looked-up user's HOME and USER, the agent's PATH and LANG,
// and HVM_WORKSPACE from the Identifier, "" without one.
func TestOSEnvironmentExpandsForTheUser(t *testing.T) {
	root := t.TempDir()
	lookup := func(name string) (*user.User, error) {
		return &user.User{Username: name, HomeDir: "/home/" + name, Uid: "1000", Gid: "1000"}, nil
	}
	env := []string{"P=$HOME/.local/bin:$PATH", "U=$USER", "L=$LANG", "W=${HVM_WORKSPACE}.internal"}
	require.NoError(t, agent.NewOSEnvironment(root, &fakeIdentifier{name: "demo2"}, lookup).Write("dev", nil, env, ""))
	content, _ := readMode(t, filepath.Join(root, "etc", "hvm", "env"))
	assert.Equal(t, agent.EnvLine("P", []byte("/home/dev/.local/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"))+
		agent.EnvLine("U", []byte("dev"))+agent.EnvLine("L", []byte("C.UTF-8"))+agent.EnvLine("W", []byte("demo2.internal")), content)

	require.NoError(t, agent.NewOSEnvironment(root, nil, lookup).Write("dev", nil, []string{"W=${HVM_WORKSPACE}.internal"}, ""))
	content, _ = readMode(t, filepath.Join(root, "etc", "hvm", "env"))
	assert.Equal(t, agent.EnvLine("W", []byte(".internal")), content, "no Identifier, no name")
}

// TestOSEnvironmentSkipsBadImageEntries pins the image entries Write drops,
// one warning each: a name that is not a shell variable name, an entry
// without =, and a variable the agent owns; PATH, LANG and TERM stay.
func TestOSEnvironmentSkipsBadImageEntries(t *testing.T) {
	root := t.TempDir()
	var logs bytes.Buffer
	e := agent.WithEnvironmentLog(agent.NewOSEnvironment(root, nil, nil), slog.New(slog.NewTextHandler(&logs, nil)))
	image := []string{"foo.bar=1", "NOEQUALS", "SSH_AUTH_SOCK=/x", "HOME=/root", "USER=x", "HVM_WORKSPACE=x", "HVM_HOOK=x", "SSH_AUTH_SOCK_FORWARDED=x",
		"PATH=/opt/bin", "LANG=C", "TERM=dumb", "OK=1"}
	require.NoError(t, e.Write(self(t), image, nil, ""))
	content, _ := readMode(t, filepath.Join(root, "etc", "hvm", "env"))
	assert.Equal(t, agent.EnvLine("PATH", []byte("/opt/bin"))+agent.EnvLine("LANG", []byte("C"))+
		agent.EnvLine("TERM", []byte("dumb"))+agent.EnvLine("OK", []byte("1")), content)
	assert.Equal(t, 8, strings.Count(logs.String(), "level=WARN"), logs.String())
	assert.Contains(t, logs.String(), `name=foo.bar`)
	assert.Contains(t, logs.String(), `name=NOEQUALS`)
	assert.Contains(t, logs.String(), `name=SSH_AUTH_SOCK`)

	// Every image entry skipped leaves no file.
	require.NoError(t, e.Write(self(t), []string{"foo.bar=1"}, nil, ""))
	_, err := os.Stat(filepath.Join(root, "etc", "hvm", "env"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}
