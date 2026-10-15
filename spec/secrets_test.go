package spec

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadSecretsList(t *testing.T) {
	w, err := Load("testdata/secrets/hvm.yaml")
	require.NoError(t, err)
	assert.Equal(t, []Secret{
		{Name: "GITHUB_TOKEN", Export: true},
		{Name: "npmrc"},
		{Name: "OPENAI_API_KEY", Export: true, Source: Source{Command: "op read op://dev/openai/credential"}},
	}, w.Secrets)
}

func TestSourceKind(t *testing.T) {
	assert.Equal(t, "", Source{}.Kind())
	assert.Equal(t, "env", Source{Env: "X"}.Kind())
	assert.Equal(t, "file", Source{File: "/x"}.Kind())
	assert.Equal(t, "command", Source{Command: "true"}.Kind())
	assert.Equal(t, "value", Source{Value: "v"}.Kind())
}

func TestValidateSecrets(t *testing.T) {
	base := func(secrets ...Secret) Workspace {
		w := Workspace{Name: "demo", Secrets: secrets}
		w.ApplyDefaults()
		return w
	}
	long := strings.Repeat("A", 65)
	cases := map[string]struct {
		secrets []Secret
		msg     string
	}{
		"invalid name": {
			[]Secret{{Name: "GITHUB_TOKEN"}, {Name: "my-token"}},
			`secrets[1].name: "my-token" is not a valid name; use letters, digits and _`,
		},
		"empty name": {
			[]Secret{{}},
			`secrets[0].name: "" is not a valid name; use letters, digits and _`,
		},
		"duplicate": {
			[]Secret{{Name: "GITHUB_TOKEN"}, {Name: "npmrc"}, {Name: "GITHUB_TOKEN"}},
			"secrets[2].name: GITHUB_TOKEN is declared twice",
		},
		"reserved": {
			[]Secret{{Name: "PATH", Export: true}},
			"secrets[0].name: PATH is reserved",
		},
		"two sources": {
			[]Secret{{Name: "npmrc", Source: Source{Env: "NPMRC", File: "/x"}}},
			"secret npmrc: env and file given; use one",
		},
		"bad env name": {
			[]Secret{{Name: "npmrc", Source: Source{Env: "a b"}}},
			`secrets[0].env: "a b" is not a valid variable name; use letters, digits and _`,
		},
		"value": {
			[]Secret{{Name: "DEPLOY_KEY", Source: Source{Value: "k"}}},
			"secret DEPLOY_KEY: value is not allowed here; put it in hvm.secrets.yaml",
		},
		"65-byte name": {
			[]Secret{{Name: long}},
			"secrets[0].name: " + long + " is longer than 64 bytes",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := base(c.secrets...)
			assert.EqualError(t, w.Validate(), c.msg)
		})
	}

	w := base(Secret{Name: strings.Repeat("A", 64)}, Secret{Name: "_x1", Export: true, Source: Source{Command: "true"}})
	assert.NoError(t, w.Validate(), "a 64-byte name and a single source pass")
	for _, n := range ReservedNames {
		w := base(Secret{Name: n})
		assert.EqualError(t, w.Validate(), "secrets[0].name: "+n+" is reserved")
	}
}

func TestLoadSecretsListRefusesValue(t *testing.T) {
	p := filepath.Join(t.TempDir(), "hvm.yaml")
	require.NoError(t, os.WriteFile(p, []byte("name: demo\nsecrets:\n  - name: DEPLOY_KEY\n    value: k\n"), 0o644))
	_, err := Load(p)
	assert.EqualError(t, err, p+": secret DEPLOY_KEY: value is not allowed here; put it in hvm.secrets.yaml")
}

func TestLoadSecretsListRejectsUnknownKey(t *testing.T) {
	_, err := loadErr(t, "name: demo\nsecrets:\n  - name: X\n    foo: 1\n")
	assert.ErrorContains(t, err, "field foo not found in type spec.Secret")
}

func TestLoadSecretsListResolvesFiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	p := filepath.Join(dir, "hvm.yaml")
	body := "name: demo\nsecrets:\n" +
		"  - {name: a, file: rel/x}\n" +
		"  - {name: b, file: ~/x}\n" +
		"  - {name: c, file: \"~\"}\n" +
		"  - {name: d, file: /abs/../x}\n" +
		"  - {name: e}\n"
	require.NoError(t, os.WriteFile(p, []byte(body), 0o644))
	w, err := Load(p)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "rel/x"), w.Secrets[0].File)
	assert.Equal(t, filepath.Join(home, "x"), w.Secrets[1].File)
	assert.Equal(t, home, w.Secrets[2].File)
	assert.Equal(t, "/x", w.Secrets[3].File)
	assert.Equal(t, "", w.Secrets[4].File)
}

func TestLoadSecretsListWithoutHome(t *testing.T) {
	t.Setenv("HOME", "")
	_, err := loadErr(t, "name: demo\nsecrets:\n  - {name: npmrc, file: ~/.npmrc}\n")
	assert.ErrorContains(t, err, "secret npmrc: $HOME is not defined")
}

func TestLoadSecretsFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	m, err := LoadSecrets("testdata/secrets/hvm.secrets.yaml")
	require.NoError(t, err)
	assert.Equal(t, map[string]Source{
		"GITHUB_TOKEN": {Env: "GH_TOKEN_WORK"},
		"npmrc":        {File: filepath.Join(home, ".npmrc")},
		"DEPLOY_KEY":   {Value: "-----BEGIN OPENSSH PRIVATE KEY-----\n...\n"},
	}, m)
}

func TestLoadSecretsFileRelativePath(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "hvm.secrets.yaml")
	require.NoError(t, os.WriteFile(p, []byte("npmrc: {file: keys/npmrc}\n"), 0o644))
	m, err := LoadSecrets(p)
	require.NoError(t, err)
	assert.Equal(t, map[string]Source{"npmrc": {File: filepath.Join(dir, "keys/npmrc")}}, m)
}

func TestLoadSecretsFileRejects(t *testing.T) {
	cases := map[string]struct{ body, msg string }{
		"two fields":      {"npmrc:\n  env: NPMRC\n  file: ~/.npmrc\n", "secret npmrc: env and file given; use one"},
		"command value":   {"npmrc: {command: cat x, value: v}\n", "secret npmrc: command and value given; use one"},
		"bad env name":    {"npmrc: {env: a b}\n", `secret npmrc: env "a b" is not a valid variable name; use letters, digits and _`},
		"empty mapping":   {"npmrc: {}\n", "secret npmrc: one of env, file, command, value is required"},
		"null entry":      {"npmrc:\n", "secret npmrc: one of env, file, command, value is required"},
		"unknown field":   {"npmrc:\n  foo: x\n", "field foo not found in type spec.Source"},
		"export":          {"npmrc:\n  export: true\n", "field export not found in type spec.Source"},
		"second document": {"npmrc: {env: X}\n---\nb: {env: Y}\n", "more than one YAML document"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "hvm.secrets.yaml")
			require.NoError(t, os.WriteFile(p, []byte(c.body), 0o644))
			_, err := LoadSecrets(p)
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.msg)
			assert.True(t, strings.HasPrefix(err.Error(), p+": "), err.Error())
		})
	}
}

func TestLoadSecretsFileMissing(t *testing.T) {
	_, err := LoadSecrets(filepath.Join(t.TempDir(), "hvm.secrets.yaml"))
	assert.ErrorIs(t, err, fs.ErrNotExist)
}

func TestCheckOverrides(t *testing.T) {
	decls := []Secret{{Name: "GITHUB_TOKEN"}, {Name: "npmrc"}}
	assert.NoError(t, CheckOverrides(decls, map[string]Source{"GITHUB_TOKEN": {Env: "GH_TOKEN_WORK"}, "npmrc": {File: "/x"}}))
	assert.NoError(t, CheckOverrides(decls, nil))
	err := CheckOverrides(decls, map[string]Source{"GITHUB_TOKEN": {Env: "X"}, "DEPLOY_KEY": {Value: "k"}})
	assert.EqualError(t, err, "hvm.secrets.yaml: secret DEPLOY_KEY is not declared in hvm.yaml")
	err = CheckOverrides(decls, map[string]Source{"B": {Env: "X"}, "A": {Env: "Y"}})
	assert.EqualError(t, err, "hvm.secrets.yaml: secret A is not declared in hvm.yaml\n"+
		"hvm.secrets.yaml: secret B is not declared in hvm.yaml")
}

func TestCheckSecretName(t *testing.T) {
	long := strings.Repeat("A", MaxSecretName+1)
	assert.NoError(t, CheckSecretName(0, "GITHUB_TOKEN"))
	assert.NoError(t, CheckSecretName(0, strings.Repeat("A", MaxSecretName)))
	assert.EqualError(t, CheckSecretName(2, "my-token"), `secrets[2].name: "my-token" is not a valid name; use letters, digits and _`)
	assert.EqualError(t, CheckSecretName(1, long), "secrets[1].name: "+long+" is longer than 64 bytes")
	assert.EqualError(t, CheckSecretName(0, "PATH"), "secrets[0].name: PATH is reserved")
}
