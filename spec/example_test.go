package spec

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/kenaucly/hvm/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// examples is every example workspace directory with the name its hvm.yaml
// gives.
var examples = []struct{ dir, name string }{
	{"../examples/ubuntu", "demo"},
	{"../examples/almalinux", "alma"},
}

// TestExampleActiveKeysAreDefaults keeps each example the plain workspace
// the README's smoke checks expect: every active key spells out its default,
// so the file loads as one holding only its name and secrets would.
func TestExampleActiveKeysAreDefaults(t *testing.T) {
	for _, ex := range examples {
		t.Run(filepath.Base(ex.dir), func(t *testing.T) {
			w, err := Load(filepath.Join(ex.dir, "hvm.yaml"))
			require.NoError(t, err)
			want := Workspace{Name: ex.name, Secrets: []Secret{{Name: "GITHUB_TOKEN", Export: true}}}
			want.ApplyDefaults()
			require.NoError(t, want.resolvePaths(filepath.Dir(w.Build.Dockerfile)))
			assert.Equal(t, &want, w)

			overrides, err := LoadSecrets(filepath.Join(ex.dir, "hvm.secrets.yaml"))
			require.NoError(t, err)
			assert.Equal(t, map[string]Source{"GITHUB_TOKEN": {Env: "GITHUB_TOKEN"}}, overrides)
			require.NoError(t, CheckOverrides(w.Secrets, overrides))
		})
	}
}

// commentedKey matches a commented-out YAML key or list item, not prose.
var commentedKey = regexp.MustCompile(`(?m)^(\s*)# (\s*(?:- |[a-z_A-Z]+:(?: |$)))`)

// uncomment writes name from src into dir with its commented-out keys
// switched on.
func uncomment(t *testing.T, src, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(src, name))
	require.NoError(t, err)
	p := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(p, commentedKey.ReplaceAll(b, []byte("$1$2")), 0o600))
	return p
}

// TestExampleCommentedKeysAreValid keeps the optional features each example
// shows in comments loadable once switched on.
func TestExampleCommentedKeysAreValid(t *testing.T) {
	for _, ex := range examples {
		t.Run(filepath.Base(ex.dir), func(t *testing.T) {
			dir := t.TempDir()
			w, err := Load(uncomment(t, ex.dir, dir, "hvm.yaml"))
			require.NoError(t, err)
			assert.Equal(t, &Data{Mount: "/home", SizeGiB: 10}, w.Data)
			assert.Equal(t, []string{"1.1.1.1", "9.9.9.9"}, w.Network.DNS)
			names := []string{}
			for _, s := range w.Secrets {
				names = append(names, s.Name+":"+s.Kind())
			}
			assert.Equal(t, []string{"GITHUB_TOKEN:", "NPMRC:file", "SENTRY_DSN:env", "OPENAI_API_KEY:command",
				"CLAUDE_CODE_OAUTH_TOKEN:", "GIT_SSH_KEY:file", "git_ssh_key:file", "DEPLOY_KEY:file"}, names)
			assert.True(t, w.Secrets[4].Optional)
			key := w.Secrets[5]
			assert.Equal(t, []string{"~/.ssh/id_ed25519", "root", "0600"}, []string{key.Path, key.Owner, key.Mode})
			assert.False(t, key.SSHKey)
			assert.True(t, w.Secrets[6].SSHKey)
			assert.Empty(t, w.Secrets[6].Path)
			assert.True(t, w.Secrets[7].BuildOnly)
			assert.Equal(t, api.Hooks{
				Timeout:      "10m",
				OnCreate:     []string{"curl -fsSL https://github.com/acme/app/raw/main/install-tools | sh"},
				OnDataCreate: []string{"git clone https://github.com/acme/app ~/app"},
				OnStart:      []string{"~/app/scripts/warm-cache"},
				OnSecrets:    []string{"~/app/scripts/reload-secrets"},
				Env:          map[string]string{"PATH": "$HOME/.local/bin:$PATH"},
				Workdir:      "/srv",
			}, w.Hooks)
			assert.Equal(t, map[string]string{"PATH": "$HOME/.local/bin:$PATH", "POETRY_VIRTUALENVS_IN_PROJECT": "true"}, w.Env)
			assert.Equal(t, "~/app", w.Workdir)

			overrides, err := LoadSecrets(uncomment(t, ex.dir, dir, "hvm.secrets.yaml"))
			require.NoError(t, err)
			kinds := map[string]string{}
			for name, s := range overrides {
				kinds[name] = s.Kind()
			}
			assert.Equal(t, map[string]string{"GITHUB_TOKEN": "env", "NPMRC": "file", "OPENAI_API_KEY": "command", "SENTRY_DSN": "value", "git_ssh_key": "file"}, kinds)
			require.NotNil(t, overrides["git_ssh_key"].Passphrase)
			assert.Equal(t, "WORK_KEY_PASS", overrides["git_ssh_key"].Passphrase.Env)
			require.NoError(t, CheckOverrides(w.Secrets, overrides))
		})
	}
}
