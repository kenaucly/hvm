package contexts_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/kenaucly/hvm/contexts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// env returns a getenv over vars.
func env(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

// sshContext is a Context for the ssh URL s, its socket unset; it fails the test when ParseURL refuses s.
func sshContext(t *testing.T, s string) contexts.Context {
	t.Helper()
	u, err := contexts.ParseURL(s)
	require.NoError(t, err)
	return contexts.Context{SSH: u}
}

// emptyStore loads a store from a missing file in a fresh temp dir.
func emptyStore(t *testing.T) *contexts.Store {
	t.Helper()
	s, err := contexts.Load(filepath.Join(t.TempDir(), "contexts.yaml"))
	require.NoError(t, err)
	return s
}

// writeFile writes body to contexts.yaml in a fresh temp dir and returns its path.
func writeFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "contexts.yaml")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	return path
}

func TestPath(t *testing.T) {
	p, err := contexts.Path(env(map[string]string{"XDG_CONFIG_HOME": "/x", "HOME": "/h"}))
	require.NoError(t, err)
	assert.Equal(t, "/x/hvm/contexts.yaml", p)

	p, err = contexts.Path(env(map[string]string{"HOME": "/h"}))
	require.NoError(t, err)
	assert.Equal(t, "/h/.config/hvm/contexts.yaml", p)

	_, err = contexts.Path(env(nil))
	assert.EqualError(t, err, "neither $XDG_CONFIG_HOME nor $HOME is set")
}

func TestParseURL(t *testing.T) {
	u, err := contexts.ParseURL("ssh://me@box:2222")
	require.NoError(t, err)
	assert.Equal(t, "box", u.Hostname())
	assert.Equal(t, "2222", u.Port())
	assert.Equal(t, "me", u.User.Username())
	assert.Equal(t, "ssh://me@box:2222", u.String())

	u, err = contexts.ParseURL("ssh://box")
	require.NoError(t, err)
	assert.Nil(t, u.User)
	assert.Empty(t, u.Port())
	assert.Equal(t, "box", u.Hostname())

	for s, want := range map[string]string{
		"http://box":     `ssh url "http://box": scheme must be ssh`,
		"ssh://":         `ssh url "ssh://": missing host`,
		"ssh://box/path": `ssh url "ssh://box/path": path, query and fragment are not allowed`,
		"ssh://box?x=1":  `ssh url "ssh://box?x=1": path, query and fragment are not allowed`,
		"ssh://box#f":    `ssh url "ssh://box#f": path, query and fragment are not allowed`,
	} {
		_, err := contexts.ParseURL(s)
		assert.EqualError(t, err, want, s)
	}
}

func TestParseURLRejectsPassword(t *testing.T) {
	_, err := contexts.ParseURL("ssh://me:secret@box")
	assert.EqualError(t, err, `ssh url "ssh://me:secret@box": password not supported`)
}

func TestValidName(t *testing.T) {
	for _, n := range []string{"a", "box", "my-box-2", "a234567890123456789012345678901"} {
		assert.True(t, contexts.ValidName(n), n)
	}
	for _, n := range []string{"", "Bad_Name", "-a", "a-", "1a", "a2345678901234567890123456789012"} {
		assert.False(t, contexts.ValidName(n), n)
	}
}

func TestLoadMissingIsEmpty(t *testing.T) {
	s := emptyStore(t)
	assert.Equal(t, "default", s.Current())
	assert.Equal(t, []string{"default"}, s.Names())
}

func TestAddSaveLoad(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "config", "hvm")
	path := filepath.Join(dir, "contexts.yaml")
	s, err := contexts.Load(path)
	require.NoError(t, err)

	require.NoError(t, s.Add("box", sshContext(t, "ssh://me@box")))
	c, err := s.Get("box")
	require.NoError(t, err)
	assert.Equal(t, contexts.DefaultSocket, c.Socket)
	require.NoError(t, s.Add("alpha", contexts.Context{SSH: sshContext(t, "ssh://alpha:2222").SSH, Socket: "/tmp/h.sock"}))
	require.NoError(t, s.Use("box"))
	require.NoError(t, s.Save())

	got, err := contexts.Load(path)
	require.NoError(t, err)
	assert.Equal(t, "box", got.Current())
	assert.Equal(t, []string{"default", "alpha", "box"}, got.Names())
	c, err = got.Get("box")
	require.NoError(t, err)
	assert.Equal(t, "ssh://me@box", c.SSH.String())
	assert.Equal(t, contexts.DefaultSocket, c.Socket)
	c, err = got.Get("alpha")
	require.NoError(t, err)
	assert.Equal(t, "ssh://alpha:2222", c.SSH.String())
	assert.Equal(t, "/tmp/h.sock", c.Socket)

	fi, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	di, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), di.Mode().Perm())
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "contexts.yaml", entries[0].Name())
}

func TestLoadDefaultsSocket(t *testing.T) {
	path := writeFile(t, "contexts:\n  box:\n    ssh: ssh://box\n")
	s, err := contexts.Load(path)
	require.NoError(t, err)
	c, err := s.Get("box")
	require.NoError(t, err)
	assert.Equal(t, contexts.DefaultSocket, c.Socket)
}

func TestAddRejects(t *testing.T) {
	s := emptyStore(t)
	require.NoError(t, s.Add("box", sshContext(t, "ssh://box")))

	err := s.Add("box", sshContext(t, "ssh://other"))
	assert.ErrorIs(t, err, contexts.ErrExists)
	assert.EqualError(t, err, `context already exists: "box"`)

	assert.EqualError(t, s.Add("default", sshContext(t, "ssh://box")), `invalid context name "default"`)
	assert.EqualError(t, s.Add("Bad_Name", sshContext(t, "ssh://box")), `invalid context name "Bad_Name"`)
	c := sshContext(t, "ssh://box")
	c.Socket = "run/hvm.sock"
	assert.EqualError(t, s.Add("rel", c), `socket "run/hvm.sock": not an absolute path`)
	assert.EqualError(t, s.Add("nossh", contexts.Context{}), "missing ssh url")

	assert.Equal(t, []string{"default", "box"}, s.Names())
}

func TestRemoveCurrentFallsBack(t *testing.T) {
	s := emptyStore(t)
	require.NoError(t, s.Add("box", sshContext(t, "ssh://box")))
	require.NoError(t, s.Use("box"))
	require.NoError(t, s.Remove("box"))
	assert.Equal(t, "default", s.Current())
	assert.Equal(t, []string{"default"}, s.Names())

	err := s.Remove("default")
	assert.EqualError(t, err, `invalid context name "default"`)
	assert.NotErrorIs(t, err, contexts.ErrNotFound)

	err = s.Remove("nope")
	assert.ErrorIs(t, err, contexts.ErrNotFound)
	assert.EqualError(t, err, `unknown context "nope"`)
}

func TestRemoveOtherKeepsCurrent(t *testing.T) {
	s := emptyStore(t)
	require.NoError(t, s.Add("box", sshContext(t, "ssh://box")))
	require.NoError(t, s.Add("other", sshContext(t, "ssh://other")))
	require.NoError(t, s.Use("box"))
	require.NoError(t, s.Remove("other"))
	assert.Equal(t, "box", s.Current())
}

func TestUseGetUnknown(t *testing.T) {
	s := emptyStore(t)
	require.NoError(t, s.Add("box", sshContext(t, "ssh://box")))

	err := s.Use("nope")
	assert.ErrorIs(t, err, contexts.ErrNotFound)
	assert.EqualError(t, err, `unknown context "nope"`)
	_, err = s.Get("nope")
	assert.ErrorIs(t, err, contexts.ErrNotFound)
	assert.EqualError(t, err, `unknown context "nope"`)

	require.NoError(t, s.Use("box"))
	require.NoError(t, s.Use("default"))
	assert.Equal(t, "default", s.Current())
	_, err = s.Get("default")
	assert.ErrorIs(t, err, contexts.ErrNotFound)
}

func TestLoadMalformed(t *testing.T) {
	for _, body := range []string{
		"current: [\n",
		"contexts:\n  box:\n    ssh: http://box\n",
		"contexts:\n  Bad_Name:\n    ssh: ssh://box\n",
		"contexts:\n  default:\n    ssh: ssh://box\n",
		"contexts:\n  box:\n    ssh: ssh://box\n    socket: relative\n",
		"contexts:\n  box:\n    ssh: [1]\n",
		"theme: dark\ncurrent: [a]\n",
		"theme: dark\ncontexts:\n  box:\n    ssh: http://box\n",
		"- a\n",
	} {
		path := writeFile(t, body)
		_, err := contexts.Load(path)
		require.Error(t, err, body)
		assert.Contains(t, err.Error(), "contexts file "+path+": ", body)
	}

	// A current naming no stored context loads; resolving it is the CLI's job.
	s, err := contexts.Load(writeFile(t, "current: gone\n"))
	require.NoError(t, err)
	assert.Equal(t, "gone", s.Current())
	assert.Equal(t, []string{"default"}, s.Names())
}

func TestLoadEmptyFile(t *testing.T) {
	s, err := contexts.Load(writeFile(t, ""))
	require.NoError(t, err)
	assert.Equal(t, "default", s.Current())
}

func TestLoadUnreadable(t *testing.T) {
	dir := t.TempDir()
	_, err := contexts.Load(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "contexts file "+dir+": ")
}

func TestSaveDefaultOmitsCurrent(t *testing.T) {
	path := writeFile(t, "current: gone\n")
	s, err := contexts.Load(path)
	require.NoError(t, err)
	require.NoError(t, s.Use("default"))
	require.NoError(t, s.Save())
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(b), "current")
}

func TestUserRoundTrips(t *testing.T) {
	path := filepath.Join(t.TempDir(), "contexts.yaml")
	s, _ := contexts.Load(path)
	u, _ := contexts.ParseURL("ssh://box")
	require.NoError(t, s.Add("box", contexts.Context{SSH: u, User: "me"}))
	require.NoError(t, s.Save())
	s, err := contexts.Load(path)
	require.NoError(t, err)
	c, _ := s.Get("box")
	assert.Equal(t, "me", c.User)
	assert.Equal(t, "", s.DefaultUser())
}

func TestDefaultEntryWithUserOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "contexts.yaml")
	require.NoError(t, os.WriteFile(path, []byte("contexts:\n  default:\n    user: dev\n  box:\n    ssh: ssh://box\n"), 0o600))
	s, err := contexts.Load(path)
	require.NoError(t, err)
	assert.Equal(t, "dev", s.DefaultUser())
	assert.Equal(t, []string{"default", "box"}, s.Names())
	_, err = s.Get("default")
	assert.ErrorIs(t, err, contexts.ErrNotFound)
	require.NoError(t, s.Save())
	b, _ := os.ReadFile(path)
	assert.Contains(t, string(b), "default:\n        user: dev\n")

	require.NoError(t, os.WriteFile(path, []byte("contexts:\n  default:\n    ssh: ssh://box\n"), 0o600))
	_, err = contexts.Load(path)
	assert.EqualError(t, err, "contexts file "+path+`: context "default": only user may be set`)
}

func TestConfigDir(t *testing.T) {
	d, err := contexts.ConfigDir(func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return "/x"
		}
		return ""
	})
	require.NoError(t, err)
	assert.Equal(t, "/x/hvm", d)
	d, _ = contexts.ConfigDir(func(k string) string {
		if k == "HOME" {
			return "/home/me"
		}
		return ""
	})
	assert.Equal(t, "/home/me/.config/hvm", d)
}

// unknownFile has a top-level field and a context field this hvm does not
// know.
const unknownFile = "theme: dark\ncurrent: box\ncontexts:\n  box:\n    ssh: ssh://me@box\n    color: red\n"

func TestLoadIgnoresUnknownFields(t *testing.T) {
	s, err := contexts.Load(writeFile(t, unknownFile))
	require.NoError(t, err)
	c, err := s.Get("box")
	require.NoError(t, err)
	assert.Equal(t, "ssh://me@box", c.SSH.String())
	assert.Equal(t, contexts.DefaultSocket, c.Socket)
	assert.Equal(t, "box", s.Current())
	assert.Equal(t, []string{"contexts.box.color", "theme"}, s.Unknown())

	s, err = contexts.Load(writeFile(t, "contexts:\n  default:\n    user: me\n    shell: fish\n  box:\n    ssh: ssh://box\n"))
	require.NoError(t, err)
	assert.Equal(t, "me", s.DefaultUser())
	assert.Equal(t, []string{"contexts.default.shell"}, s.Unknown())
}

func TestSaveRefusesUnknownFields(t *testing.T) {
	path := writeFile(t, unknownFile)
	s, err := contexts.Load(path)
	require.NoError(t, err)
	require.NoError(t, s.Add("other", sshContext(t, "ssh://other")))
	err = s.Save()
	assert.EqualError(t, err, "contexts file "+path+": fields this hvm does not know: contexts.box.color, theme; upgrade hvm to change contexts")
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, unknownFile, string(b), "the file is unchanged")

	path = writeFile(t, "current: box\ncontexts:\n  box:\n    ssh: ssh://me@box\n")
	s, err = contexts.Load(path)
	require.NoError(t, err)
	assert.Empty(t, s.Unknown())
	require.NoError(t, s.Add("other", sshContext(t, "ssh://other")))
	require.NoError(t, s.Save())
	s, err = contexts.Load(path)
	require.NoError(t, err)
	assert.Equal(t, []string{"default", "box", "other"}, s.Names())
}
