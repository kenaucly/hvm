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

	dir := t.TempDir()
	p := filepath.Join(dir, "hvm.yaml")
	require.NoError(t, os.WriteFile(p, []byte("name: demo\nsecrets:\n  - name: K\n    file: k\n    build_only: true\n"), 0o644))
	w, err = Load(p)
	require.NoError(t, err)
	assert.Equal(t, []Secret{{Name: "K", BuildOnly: true, Source: Source{File: filepath.Join(dir, "k")}}}, w.Secrets)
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
		"duplicate path": {
			[]Secret{{Name: "a", Path: "/etc/k"}, {Name: "b", Path: "/etc/k"}},
			"secrets[1].path: duplicate of secrets[0]",
		},
		"duplicate home path": {
			[]Secret{{Name: "a", Path: "~/.k"}, {Name: "b"}, {Name: "c", Path: "~/.k"}},
			"secrets[2].path: duplicate of secrets[0]",
		},
		"duplicate home path same owner": {
			[]Secret{{Name: "a", Path: "~/.k", Owner: "alice"}, {Name: "b", Path: "~/.k", Owner: "alice"}},
			"secrets[1].path: duplicate of secrets[0]",
		},
		"duplicate absolute path other owner": {
			[]Secret{{Name: "a", Path: "/etc/k", Owner: "alice"}, {Name: "b", Path: "/etc/k", Owner: "bob"}},
			"secrets[1].path: duplicate of secrets[0]",
		},
		"build_only with export": {
			[]Secret{{Name: "K", BuildOnly: true, Export: true}},
			"secrets[0]: build_only takes no export, path, owner, mode or ssh_key",
		},
		"build_only with path": {
			[]Secret{{Name: "K", BuildOnly: true, Path: "/x"}},
			"secrets[0]: build_only takes no export, path, owner, mode or ssh_key",
		},
		"build_only with owner": {
			[]Secret{{Name: "K", BuildOnly: true, Owner: "root"}},
			"secrets[0]: build_only takes no export, path, owner, mode or ssh_key",
		},
		"build_only with mode": {
			[]Secret{{Name: "K", BuildOnly: true, Mode: "0600"}},
			"secrets[0]: build_only takes no export, path, owner, mode or ssh_key",
		},
		"build_only with ssh_key": {
			[]Secret{{Name: "K", BuildOnly: true, SSHKey: true}},
			"secrets[0]: build_only takes no export, path, owner, mode or ssh_key",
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
	w = base(Secret{Name: "a", Path: "~/.k"}, Secret{Name: "b", Path: "/root/.k"}, Secret{Name: "c", Path: "/etc/k"},
		Secret{Name: "d", Path: "~/.k", Owner: "alice"}, Secret{Name: "e", Path: "~/.k", Owner: "bob"})
	assert.NoError(t, w.Validate(), "paths are compared as written: the CLI cannot know homes")
	w = base(Secret{Name: "K", BuildOnly: true, Optional: true, Source: Source{File: "k"}})
	assert.NoError(t, w.Validate(), "build_only goes with optional and a source")
	assert.Contains(t, ReservedNames, "HVM_HOOK", "hooks see HVM_HOOK after the secrets")
	assert.Contains(t, ReservedNames, "SSH_AUTH_SOCK")
	assert.Contains(t, ReservedNames, "SSH_AUTH_SOCK_FORWARDED")
	for _, n := range ReservedNames {
		w := base(Secret{Name: n})
		assert.EqualError(t, w.Validate(), "secrets[0].name: "+n+" is reserved")
	}
}

func TestLoadSecretsListSSHKey(t *testing.T) {
	w := load(t, "name: demo\nsecrets:\n  - name: git_ssh_key\n    ssh_key: true\n    path: ~/.ssh/id_ed25519\n")
	assert.Equal(t, []Secret{{Name: "git_ssh_key", SSHKey: true, Path: "~/.ssh/id_ed25519"}}, w.Secrets)

	w = load(t, "name: demo\nsecrets:\n  - {name: k, ssh_key: true, export: true, path: ~/.k, owner: dev, mode: \"0600\"}\n")
	assert.Equal(t, []Secret{{Name: "k", SSHKey: true, Export: true, Path: "~/.k", Owner: "dev", Mode: "0600"}}, w.Secrets)

	_, err := loadErr(t, "name: demo\nsecrets:\n  - name: k\n    ssh_key: true\n    agent: true\n")
	assert.ErrorContains(t, err, "field agent not found in type spec.Secret")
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

func TestLoadSecretsListTarget(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	w := load(t, "name: demo\nsecrets:\n"+
		"  - {name: k, file: ~/.k, optional: true, path: ~/.ssh/id_ed25519, owner: dev, mode: \"0400\"}\n")
	assert.Equal(t, []Secret{{
		Name: "k", Optional: true, Path: "~/.ssh/id_ed25519", Owner: "dev", Mode: "0400",
		Source: Source{File: filepath.Join(home, ".k")},
	}}, w.Secrets)
}

// targetCases are the path, owner and mode inputs CheckSecretTarget refuses,
// each with its message for secrets[i] after the "secrets[i]." prefix.
var targetCases = map[string]struct{ path, owner, mode, msg string }{
	"relative":       {"etc/key", "", "", `path: "etc/key" is not absolute; use /... or ~/...`},
	"tilde alone":    {"~", "", "", `path: "~" is not absolute; use /... or ~/...`},
	"tilde user":     {"~dev/x", "", "", `path: "~dev/x" is not absolute; use /... or ~/...`},
	"run hvm below":  {"/run/hvm/secrets/x", "", "", "path: /run/hvm/secrets/x is inside /run/hvm"},
	"run hvm itself": {"/run/hvm", "", "", "path: /run/hvm is inside /run/hvm"},
	"run hvm x":      {"/run/hvm/x", "", "", "path: /run/hvm/x is inside /run/hvm"},
	"proc":           {"/proc/x", "", "", "path: /proc/x is inside /proc"},
	"sys":            {"/sys/x", "", "", "path: /sys/x is inside /sys"},
	"dev":            {"/dev/x", "", "", "path: /dev/x is inside /dev"},
	"var lib hvm":    {"/var/lib/hvm/paths", "", "", "path: /var/lib/hvm/paths is inside /var/lib/hvm"},
	"newline":        {"/etc/a\nb", "", "", "path: must not contain a newline"},
	"newline first":  {"a\nb", "", "", "path: must not contain a newline"},
	"tilde newline":  {"~/a\nb", "", "", "path: must not contain a newline"},
	"unclean":        {"/a/../b", "", "", `path: must be a clean path, got "/a/../b"`},
	"trailing slash": {"/etc/k/", "", "", `path: must be a clean path, got "/etc/k/"`},
	"tilde dotdot":   {"~/..", "", "", `path: must be a clean path, got "~/.."`},
	"tilde unclean":  {"~/a//b", "", "", `path: must be a clean path, got "~/a//b"`},
	"root":           {"/", "", "", "path: must not be /"},
	"owner alone":    {"", "dev", "", "owner: needs path"},
	"mode alone":     {"", "", "0600", "mode: needs path"},
	"mode 0200":      {"/etc/k", "", "0200", `mode: "0200" is not three or four octal digits from 0400 to 0777`},
	"mode 0800":      {"/etc/k", "", "0800", `mode: "0800" is not three or four octal digits from 0400 to 0777`},
	"mode 1777":      {"/etc/k", "", "1777", `mode: "1777" is not three or four octal digits from 0400 to 0777`},
	"mode 60":        {"/etc/k", "", "60", `mode: "60" is not three or four octal digits from 0400 to 0777`},
	"mode 00600":     {"/etc/k", "", "00600", `mode: "00600" is not three or four octal digits from 0400 to 0777`},
	"mode 0o600":     {"/etc/k", "", "0o600", `mode: "0o600" is not three or four octal digits from 0400 to 0777`},
}

// targetAccepted are path, owner and mode triples CheckSecretTarget passes.
var targetAccepted = [][3]string{
	{"", "", ""},
	{"/etc/k", "", ""},
	{"/etc/k", "", "600"},
	{"/etc/k", "", "0777"},
	{"/etc/k", "", "0400"},
	{"/etc/k", "dev", "0640"},
	{"~/.ssh/id_ed25519", "", ""},
	{"/run/hvmx", "", ""},
	{"/devices/k", "", ""},
	{"/var/lib/hvmx", "", ""},
	{"/var/lib/k", "", ""},
	{"/run/k", "", ""},
}

func TestValidateSecretsTarget(t *testing.T) {
	validate := func(path, owner, mode string) error {
		w := Workspace{Name: "demo", Secrets: []Secret{{Name: "k", Path: path, Owner: owner, Mode: mode}}}
		w.ApplyDefaults()
		return w.Validate()
	}
	for name, c := range targetCases {
		t.Run(name, func(t *testing.T) {
			assert.EqualError(t, validate(c.path, c.owner, c.mode), "secrets[0]."+c.msg)
		})
	}
	for _, a := range targetAccepted {
		assert.NoError(t, validate(a[0], a[1], a[2]), a)
	}
}

func TestLoadSecretsListTargetPrefixed(t *testing.T) {
	_, err := loadErr(t, "name: demo\nsecrets:\n  - {name: k, path: etc/key}\n")
	require.Error(t, err)
	assert.True(t, strings.HasSuffix(err.Error(), `hvm.yaml: secrets[0].path: "etc/key" is not absolute; use /... or ~/...`), err.Error())
}

func TestCheckSecretTarget(t *testing.T) {
	for name, c := range targetCases {
		t.Run(name, func(t *testing.T) {
			assert.EqualError(t, CheckSecretTarget(2, c.path, c.owner, c.mode), "secrets[2]."+c.msg)
		})
	}
	for _, a := range targetAccepted {
		assert.NoError(t, CheckSecretTarget(2, a[0], a[1], a[2]), a)
	}
	assert.Equal(t, "0600", DefaultSecretMode)
}

func TestSecretTargets(t *testing.T) {
	targets := SecretTargets{}
	require.NoError(t, targets.Check(0, "~/a", ""))
	require.NoError(t, targets.Check(1, "", ""))
	require.NoError(t, targets.Check(2, "", ""), "an empty path is never a duplicate")
	require.NoError(t, targets.Check(3, "/root/a", ""), "a home is not known on the CLI")
	assert.EqualError(t, targets.Check(4, "~/a/", ""), "secrets[4].path: duplicate of secrets[0]")
	assert.EqualError(t, targets.Check(5, "/root/a", "alice"), "secrets[5].path: duplicate of secrets[3]", "an absolute path is one file whoever owns it")
	require.NoError(t, targets.Check(6, "~/a", "alice"), "~/ is the owner's home")
	require.NoError(t, targets.Check(7, "~/a", "bob"))
	assert.EqualError(t, targets.Check(8, "~/a", "alice"), "secrets[8].path: duplicate of secrets[6]")
	require.NoError(t, targets.Check(9, "~/b", "alice"))
}

func TestPassphraseAccepted(t *testing.T) {
	w := load(t, "name: demo\nsecrets:\n  - name: K\n    ssh_key: true\n    file: k\n    passphrase: {env: P}\n")
	require.Len(t, w.Secrets, 1)
	assert.Equal(t, &Source{Env: "P"}, w.Secrets[0].Passphrase)
	assert.Equal(t, "file", w.Secrets[0].Kind(), "the passphrase is not a kind of the source")

	// A relative passphrase file resolves against hvm.yaml's directory.
	dir := t.TempDir()
	p := filepath.Join(dir, "hvm.yaml")
	require.NoError(t, os.WriteFile(p, []byte("name: demo\nsecrets:\n  - {name: K, ssh_key: true, file: k, passphrase: {file: pass}}\n"), 0o644))
	w, err := Load(p)
	require.NoError(t, err)
	assert.Equal(t, &Source{File: filepath.Join(dir, "pass")}, w.Secrets[0].Passphrase)

	dir = t.TempDir()
	p = filepath.Join(dir, "hvm.secrets.yaml")
	require.NoError(t, os.WriteFile(p, []byte("K: {file: k, passphrase: {value: pass}}\nL: {file: l, passphrase: {file: lp}}\n"), 0o600))
	m, err := LoadSecrets(p)
	require.NoError(t, err)
	assert.Equal(t, map[string]Source{
		"K": {File: filepath.Join(dir, "k"), Passphrase: &Source{Value: "pass"}},
		"L": {File: filepath.Join(dir, "l"), Passphrase: &Source{File: filepath.Join(dir, "lp")}},
	}, m)
}

func TestPassphraseRefusals(t *testing.T) {
	for name, c := range map[string]struct{ entry, msg string }{
		"without ssh_key": {"{name: K, file: k, passphrase: {env: P}}", "secrets[0].passphrase: needs ssh_key"},
		"two kinds":       {"{name: K, ssh_key: true, file: k, passphrase: {env: P, file: f}}", "secrets[0].passphrase: env and file given; use one"},
		"nested":          {"{name: K, ssh_key: true, file: k, passphrase: {passphrase: {env: P}}}", "secrets[0].passphrase: passphrase is not allowed here"},
		"empty":           {"{name: K, ssh_key: true, file: k, passphrase: {}}", "secrets[0].passphrase: one of env, file, command, value is required"},
		"bad env name":    {"{name: K, ssh_key: true, file: k, passphrase: {env: a b}}", `secrets[0].passphrase: env "a b" is not a valid variable name; use letters, digits and _`},
		"value":           {"{name: K, ssh_key: true, file: k, passphrase: {value: x}}", "secret K: passphrase: value is not allowed here; put it in hvm.secrets.yaml"},
		"unknown key":     {"{name: K, ssh_key: true, file: k, passphrase: {foo: x}}", "field foo not found in type spec.Source"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadErr(t, "name: demo\nsecrets:\n  - "+c.entry+"\n")
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.msg)
		})
	}

	for name, c := range map[string]struct{ body, msg string }{
		"two kinds":    {"K: {file: k, passphrase: {env: P, value: v}}\n", "secret K: passphrase: env and value given; use one"},
		"nested":       {"K: {file: k, passphrase: {env: P, passphrase: {env: Q}}}\n", "secret K: passphrase: passphrase is not allowed here"},
		"empty":        {"K: {file: k, passphrase: {}}\n", "secret K: passphrase: one of env, file, command, value is required"},
		"bad env name": {"K: {file: k, passphrase: {env: a b}}\n", `secret K: passphrase: env "a b" is not a valid variable name; use letters, digits and _`},
		"unknown key":  {"K: {file: k, passphrase: {foo: x}}\n", "field foo not found in type spec.Source"},
	} {
		t.Run("secrets file "+name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "hvm.secrets.yaml")
			require.NoError(t, os.WriteFile(p, []byte(c.body), 0o600))
			_, err := LoadSecrets(p)
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.msg)
		})
	}
}

func TestPassphraseFileWithoutHome(t *testing.T) {
	t.Setenv("HOME", "")
	_, err := loadErr(t, "name: demo\nsecrets:\n  - {name: K, ssh_key: true, file: /k, passphrase: {file: ~/p}}\n")
	assert.ErrorContains(t, err, "secret K: passphrase: $HOME is not defined")

	p := filepath.Join(t.TempDir(), "hvm.secrets.yaml")
	require.NoError(t, os.WriteFile(p, []byte("K: {env: K, passphrase: {file: ~/p}}\n"), 0o600))
	_, err = LoadSecrets(p)
	assert.ErrorContains(t, err, "secret K: passphrase: $HOME is not defined")
}

func TestCheckOverridesPassphrase(t *testing.T) {
	decls := []Secret{{Name: "K", SSHKey: true}, {Name: "T"}}
	assert.NoError(t, CheckOverrides(decls, map[string]Source{"K": {Env: "K", Passphrase: &Source{Env: "P"}}}))
	err := CheckOverrides(decls, map[string]Source{"T": {Env: "T", Passphrase: &Source{Env: "P"}}})
	assert.EqualError(t, err, "hvm.secrets.yaml: secret T: passphrase: needs ssh_key")
}
