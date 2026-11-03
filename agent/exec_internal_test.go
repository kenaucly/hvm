package agent

import (
	"bytes"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// statInfo is an os.FileInfo whose Sys is a syscall.Stat_t owned by root
// with group gid, as the agent writes the env file.
type statInfo struct{ gid uint32 }

func (s statInfo) Name() string       { return "env" }
func (s statInfo) Size() int64        { return 0 }
func (s statInfo) Mode() fs.FileMode  { return 0o440 }
func (s statInfo) ModTime() time.Time { return time.Time{} }
func (s statInfo) IsDir() bool        { return false }
func (s statInfo) Sys() any           { return &syscall.Stat_t{Uid: 0, Gid: s.gid} }

// TestExecRunnerEnvFileNotForOtherGroups pins who gets the exported
// secrets: root, and a user whose primary or supplementary group is the env
// file's group; nobody else.
func TestExecRunnerEnvFileNotForOtherGroups(t *testing.T) {
	info := statInfo{gid: 10000}
	assert.True(t, envFileFor(info, 0, 0, nil), "root")
	assert.True(t, envFileFor(info, 0, 65534, []uint32{65534}), "root whatever its group")
	assert.True(t, envFileFor(info, 10000, 10000, []uint32{10000}), "the default user")
	assert.True(t, envFileFor(info, 10001, 10001, []uint32{10001, 27, 10000}), "a member of the file's group")
	assert.False(t, envFileFor(info, 65534, 65534, []uint32{65534}), "nobody")
	assert.False(t, envFileFor(info, 10001, 10001, nil), "another user with no groups listed")
}

// TestReadEnvDir pins what an exec reads back: the env file's good entries,
// a bad line logged, and the workdir without one trailing newline; nothing
// from a directory that holds neither file.
func TestReadEnvDir(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	dir := t.TempDir()
	content := EnvLine("A", []byte("1")) + "garbage\n" + EnvLine("B", []byte("two\nlines"))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "env"), []byte(content), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "workdir"), []byte("~/app\n\n"), 0o644))
	env, workdir := readEnvDir(dir)
	assert.Equal(t, []string{"A=1", "B=two\nlines"}, env)
	assert.Equal(t, "~/app\n", workdir, "one trailing newline is trimmed")
	assert.Equal(t, 1, strings.Count(logs.String(), "level=WARN"), logs.String())
	assert.Contains(t, logs.String(), `msg="env file" path=`+filepath.Join(dir, "env")+" line=2", logs.String())

	env, workdir = readEnvDir(t.TempDir())
	assert.Nil(t, env)
	assert.Empty(t, workdir)
}

// TestWorkDirConfigured pins the configured workdir: ~/ resolved against
// the home, taken when it is a directory, else the home.
func TestWorkDirConfigured(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(home, "app"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(home, "file"), nil, 0o644))

	assert.Equal(t, filepath.Join(home, "app"), resolveHome("~/app", home))
	assert.Equal(t, home, resolveHome("~/", home), "~/ alone is the home")
	start, err := workDir("", resolveHome("~/", home), "/")
	require.NoError(t, err)
	assert.Equal(t, home, start, "a configured ~/ starts in the home, not the fallback")
	other := filepath.Join(t.TempDir(), "~", "x")
	assert.Equal(t, other, resolveHome(other, home), "only a leading ~/ is the home")
	for _, tc := range []struct{ configured, want string }{
		{filepath.Join(home, "app"), filepath.Join(home, "app")},
		{"", home},
		{filepath.Join(home, "missing"), home},
		{filepath.Join(home, "file"), home},
	} {
		dir, err := workDir("", tc.configured, home)
		require.NoError(t, err)
		assert.Equal(t, tc.want, dir, tc.configured)
	}
	dir, err := workDir(filepath.Join(home, "file"), filepath.Join(home, "app"), home)
	assert.EqualError(t, err, "dir "+filepath.Join(home, "file")+": not a directory", "a Dir that is no directory is still refused")
	assert.Empty(t, dir)
}
