package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// contextEnv returns a getenv whose XDG_CONFIG_HOME is a fresh temporary
// directory, and the contexts file it implies.
func contextEnv(t *testing.T) (getenv func(string) string, path string) {
	t.Helper()
	dir := t.TempDir()
	getenv = func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return dir
		}
		return ""
	}
	return getenv, filepath.Join(dir, "hvm", "contexts.yaml")
}

// runContext runs `hvm context args...` with getenv and returns the exit
// status, stdout and stderr.
func runContext(getenv func(string) string, args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(ctx, append([]string{"context"}, args...), &out, &errb, getenv)
	return code, out.String(), errb.String()
}

// spaces matches a run of spaces, which collapse removes.
var spaces = regexp.MustCompile(` +`)

// collapse replaces every run of spaces in s with one space, so tabwriter
// padding is not pinned.
func collapse(s string) string {
	return spaces.ReplaceAllString(s, " ")
}

func TestContextAddUseLs(t *testing.T) {
	getenv, _ := contextEnv(t)
	code, out, errb := runContext(getenv, "add", "box", "ssh://me@box", "--socket", "/run/hvm/hvmd.sock")
	require.Equal(t, 0, code, errb)
	assert.Empty(t, out)
	assert.Empty(t, errb)

	code, out, errb = runContext(getenv, "use", "box")
	require.Equal(t, 0, code, errb)
	assert.Empty(t, out)
	assert.Empty(t, errb)

	code, out, errb = runContext(getenv, "ls")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "NAME SSH SOCKET USER\n"+
		"default - /run/hvm/hvmd.sock\n"+
		"box* ssh://me@box /run/hvm/hvmd.sock\n", collapse(out))
	assert.Empty(t, errb)
}

func TestContextAddUser(t *testing.T) {
	getenv, path := contextEnv(t)
	code, _, errb := runContext(getenv, "add", "box", "ssh://me@box", "--user", "dev")
	require.Equal(t, 0, code, errb)
	b, _ := os.ReadFile(path)
	assert.Contains(t, string(b), "user: dev")
	require.NoError(t, os.WriteFile(path, append(b, "    default:\n        user: root\n"...), 0o600)) // hand-edited default entry, indentation as yaml.v3 writes contexts
	code, out, errb := runContext(getenv, "ls")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "NAME SSH SOCKET USER\n"+
		"default* - /run/hvm/hvmd.sock root\n"+
		"box ssh://me@box /run/hvm/hvmd.sock dev\n", collapse(out))
}

func TestContextLsAlignsUser(t *testing.T) {
	getenv, _ := contextEnv(t)
	code, _, errb := runContext(getenv, "add", "box", "ssh://me@box", "--user", "dev")
	require.Equal(t, 0, code, errb)
	code, out, errb := runContext(getenv, "ls")
	require.Equal(t, 0, code, errb)
	lines := strings.Split(out, "\n")
	require.Len(t, lines, 4, out)
	assert.Equal(t, strings.Index(lines[0], "USER"), strings.Index(lines[2], "dev"), "USER aligns past a row without a user:\n%s", out)
	assert.True(t, strings.HasSuffix(lines[1], "/run/hvm/hvmd.sock"), "a row without a user ends after its socket: %q", lines[1])
}

func TestContextAddSocket(t *testing.T) {
	getenv, _ := contextEnv(t)
	code, _, errb := runContext(getenv, "add", "--socket", "/srv/hvmd.sock", "alpha", "ssh://alpha:2222")
	require.Equal(t, 0, code, errb)
	code, _, errb = runContext(getenv, "add", "beta", "ssh://beta")
	require.Equal(t, 0, code, errb)

	code, out, errb := runContext(getenv, "ls")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "NAME SSH SOCKET USER\n"+
		"default* - /run/hvm/hvmd.sock\n"+
		"alpha ssh://alpha:2222 /srv/hvmd.sock\n"+
		"beta ssh://beta /run/hvm/hvmd.sock\n", collapse(out))
}

func TestContextAddErrors(t *testing.T) {
	getenv, _ := contextEnv(t)
	code, _, errb := runContext(getenv, "add", "box", "ssh://me@box")
	require.Equal(t, 0, code, errb)

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"add", "box", "ssh://other"}, "hvm: context already exists: \"box\"\n"},
		{[]string{"add", "Bad", "ssh://x"}, "invalid context name"},
		{[]string{"add", "d", "http://x"}, "scheme must be ssh"},
		{[]string{"add", "default", "ssh://x"}, "hvm: invalid context name \"default\"\n"},
		{[]string{"add", "rel", "ssh://x", "--socket", "hvmd.sock"}, "not an absolute path"},
		{[]string{"add", "box"}, usage},
		{[]string{"add", "a", "ssh://a", "extra"}, usage},
		{[]string{"add", "a", "ssh://a", "--bogus"}, usage},
	} {
		code, out, errb := runContext(getenv, tc.args...)
		assert.Equal(t, 2, code, "%q", tc.args)
		assert.Contains(t, errb, tc.want, "%q", tc.args)
		assert.Empty(t, out, "%q", tc.args)
	}
}

func TestContextAddRejectsInvalidUser(t *testing.T) {
	getenv, path := contextEnv(t)
	for _, user := range []string{"a b", "a\x01b"} {
		code, out, errb := runContext(getenv, "add", "box", "ssh://me@box", "--user", user)
		assert.Equal(t, 2, code, "%q", user)
		assert.Equal(t, fmt.Sprintf("hvm: invalid user %q\n", user), errb)
		assert.Empty(t, out)
		assert.NoFileExists(t, path, "nothing is saved")
	}
}

func TestContextRmAndUnknown(t *testing.T) {
	getenv, _ := contextEnv(t)
	code, _, errb := runContext(getenv, "add", "box", "ssh://me@box")
	require.Equal(t, 0, code, errb)
	code, _, errb = runContext(getenv, "use", "box")
	require.Equal(t, 0, code, errb)

	code, out, errb := runContext(getenv, "rm", "box")
	require.Equal(t, 0, code, errb)
	assert.Empty(t, out)
	assert.Empty(t, errb)

	code, out, errb = runContext(getenv, "ls")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "NAME SSH SOCKET USER\ndefault* - /run/hvm/hvmd.sock\n", collapse(out))

	for _, verb := range []string{"rm", "use"} {
		code, out, errb = runContext(getenv, verb, "nope")
		assert.Equal(t, 1, code, verb)
		assert.Equal(t, "hvm: unknown context \"nope\"\n", errb, verb)
		assert.Empty(t, out, verb)
	}

	code, out, errb = runContext(getenv, "rm", "default")
	assert.Equal(t, 2, code)
	assert.Equal(t, "hvm: invalid context name \"default\"\n", errb)
	assert.Empty(t, out)
}

func TestContextLsWithDanglingCurrent(t *testing.T) {
	getenv, path := contextEnv(t)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("current: gone\n"), 0o600))

	code, out, errb := runContext(getenv, "ls")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "NAME SSH SOCKET USER\ndefault - /run/hvm/hvmd.sock\n", collapse(out))

	code, out, errb = runContext(getenv, "use", "default")
	require.Equal(t, 0, code, errb)
	assert.Empty(t, out)
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(b), "gone")

	code, out, errb = runContext(getenv, "ls")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "NAME SSH SOCKET USER\ndefault* - /run/hvm/hvmd.sock\n", collapse(out))
}

func TestContextUsage(t *testing.T) {
	getenv, _ := contextEnv(t)
	for _, args := range [][]string{
		nil,               // no verb
		{"frob"},          // unknown verb
		{"use"},           // missing NAME
		{"rm", "a", "b"},  // extra argument
		{"ls", "extra"},   // extra argument
		{"ls", "--bogus"}, // unknown flag
	} {
		code, out, errb := runContext(getenv, args...)
		assert.Equal(t, 2, code, "%q", args)
		assert.Contains(t, errb, usage, "%q", args)
		assert.Empty(t, out, "%q", args)
	}
}

func TestContextFileError(t *testing.T) {
	getenv, path := contextEnv(t)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("current: [\n"), 0o600))

	code, out, errb := runContext(getenv, "ls")
	assert.Equal(t, 1, code)
	assert.Contains(t, errb, "hvm: contexts file "+path)
	assert.Empty(t, out)
}

func TestContextNoConfigDir(t *testing.T) {
	code, out, errb := runContext(noEnv, "ls")
	assert.Equal(t, 1, code)
	assert.Equal(t, "hvm: neither $XDG_CONFIG_HOME nor $HOME is set\n", errb)
	assert.Empty(t, out)
}
