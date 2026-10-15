package spec

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const exampleDir = "../examples/ubuntu"

// TestExampleActiveKeysAreDefaults keeps examples/ubuntu the plain workspace
// the README's smoke checks expect: every active key spells out its default,
// so the file loads as one holding only its name and secrets would.
func TestExampleActiveKeysAreDefaults(t *testing.T) {
	w, err := Load(filepath.Join(exampleDir, "hvm.yaml"))
	require.NoError(t, err)
	want := Workspace{Name: "demo", Secrets: []Secret{{Name: "GITHUB_TOKEN", Export: true}}}
	want.ApplyDefaults()
	require.NoError(t, want.resolvePaths(filepath.Dir(w.Build.Dockerfile)))
	assert.Equal(t, &want, w)

	overrides, err := LoadSecrets(filepath.Join(exampleDir, "hvm.secrets.yaml"))
	require.NoError(t, err)
	assert.Equal(t, map[string]Source{"GITHUB_TOKEN": {Env: "GITHUB_TOKEN"}}, overrides)
	require.NoError(t, CheckOverrides(w.Secrets, overrides))
}

// commentedKey matches a commented-out YAML key or list item, not prose.
var commentedKey = regexp.MustCompile(`(?m)^(\s*)# (\s*(?:- |[a-z_A-Z]+:(?: |$)))`)

// uncomment writes name from exampleDir into dir with its commented-out keys
// switched on.
func uncomment(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(exampleDir, name))
	require.NoError(t, err)
	p := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(p, commentedKey.ReplaceAll(b, []byte("$1$2")), 0o600))
	return p
}

// TestExampleCommentedKeysAreValid keeps the optional features the example
// shows in comments loadable once switched on.
func TestExampleCommentedKeysAreValid(t *testing.T) {
	dir := t.TempDir()
	w, err := Load(uncomment(t, dir, "hvm.yaml"))
	require.NoError(t, err)
	assert.Equal(t, &Data{Mount: "/home", SizeGiB: 10}, w.Data)
	assert.Equal(t, []string{"1.1.1.1", "9.9.9.9"}, w.Network.DNS)
	names := []string{}
	for _, s := range w.Secrets {
		names = append(names, s.Name+":"+s.Kind())
	}
	assert.Equal(t, []string{"GITHUB_TOKEN:", "NPMRC:file", "SENTRY_DSN:env", "OPENAI_API_KEY:command"}, names)

	overrides, err := LoadSecrets(uncomment(t, dir, "hvm.secrets.yaml"))
	require.NoError(t, err)
	kinds := map[string]string{}
	for name, s := range overrides {
		kinds[name] = s.Kind()
	}
	assert.Equal(t, map[string]string{"GITHUB_TOKEN": "env", "NPMRC": "file", "OPENAI_API_KEY": "command", "SENTRY_DSN": "value"}, kinds)
	require.NoError(t, CheckOverrides(w.Secrets, overrides))
}
