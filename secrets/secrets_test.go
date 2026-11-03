package secrets

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/internal/sshkey"
	"github.com/kenaucly/hvm/internal/sshkey/sshkeytest"
	"github.com/kenaucly/hvm/spec"
)

// fakeEnv returns an env lookup over m; a missing key is unset.
func fakeEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// call is one invocation of a fake Runner.
type call struct{ command, dir string }

// fakeRunner returns a Runner that records its calls in calls and answers
// from out, failing the test for a command it does not know.
func fakeRunner(t *testing.T, calls *[]call, out map[string]string) Runner {
	return func(command, dir string) ([]byte, error) {
		*calls = append(*calls, call{command, dir})
		v, ok := out[command]
		if !ok {
			t.Errorf("unexpected command %q", command)
			return nil, nil
		}
		return []byte(v), nil
	}
}

// noRunner is a Runner that fails the test when called.
func noRunner(t *testing.T) Runner {
	return func(command, dir string) ([]byte, error) {
		t.Errorf("unexpected command %q", command)
		return nil, nil
	}
}

func TestResolvePrecedence(t *testing.T) {
	dir := t.TempDir()
	npmrc := filepath.Join(dir, "npmrc")
	require.NoError(t, os.WriteFile(npmrc, []byte("//registry\n"), 0o600))
	decls := []spec.Secret{
		{Name: "GITHUB_TOKEN", Export: true},
		{Name: "npmrc", Source: spec.Source{File: npmrc}},
		{Name: "OPENAI_API_KEY", Export: true, Source: spec.Source{Command: "op read x"}},
	}
	overrides := map[string]spec.Source{
		"GITHUB_TOKEN":   {Env: "GH_TOKEN_WORK"},
		"OPENAI_API_KEY": {Command: "pass show y"},
	}
	env := fakeEnv(map[string]string{"GH_TOKEN_WORK": "t1", "GITHUB_TOKEN": "wrong"})
	var calls []call
	run := fakeRunner(t, &calls, map[string]string{"pass show y": "sk\n"})

	got, _, err := Resolve(dir, decls, overrides, env, run)
	require.NoError(t, err)
	assert.Equal(t, []api.Secret{
		{Name: "GITHUB_TOKEN", Export: true, Value: []byte("t1")},
		{Name: "npmrc", Value: []byte("//registry\n")},
		{Name: "OPENAI_API_KEY", Export: true, Value: []byte("sk")},
	}, got)
	assert.Equal(t, []call{{"pass show y", dir}}, calls)
}

func TestResolveDefaultsToOwnVariable(t *testing.T) {
	decls := []spec.Secret{{Name: "GITHUB_TOKEN", Export: true}}

	got, _, err := Resolve("/w", decls, nil, fakeEnv(map[string]string{"GITHUB_TOKEN": "t0"}), noRunner(t))
	require.NoError(t, err)
	assert.Equal(t, []api.Secret{{Name: "GITHUB_TOKEN", Export: true, Value: []byte("t0")}}, got)

	_, _, err = Resolve("/w", decls, nil, fakeEnv(nil), noRunner(t))
	require.EqualError(t, err, "secret GITHUB_TOKEN: variable GITHUB_TOKEN is not set")

	overrides := map[string]spec.Source{"GITHUB_TOKEN": {Env: "GH_TOKEN_WORK"}}
	_, _, err = Resolve("/w", decls, overrides, fakeEnv(map[string]string{"GITHUB_TOKEN": "t0"}), noRunner(t))
	require.EqualError(t, err, "secret GITHUB_TOKEN: variable GH_TOKEN_WORK is not set")
}

func TestResolveUndeclaredOverride(t *testing.T) {
	decls := []spec.Secret{{Name: "GITHUB_TOKEN"}}
	overrides := map[string]spec.Source{"OTHER": {Value: "v"}}
	_, _, err := Resolve("/w", decls, overrides, fakeEnv(map[string]string{"GITHUB_TOKEN": "t"}), noRunner(t))
	require.EqualError(t, err, "hvm.secrets.yaml: secret OTHER is not declared in hvm.yaml")
}

func TestResolveValueAndFileErrors(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	decls := []spec.Secret{{Name: "npmrc", Source: spec.Source{File: missing}}}

	overrides := map[string]spec.Source{"npmrc": {Value: "v"}}
	got, _, err := Resolve(dir, decls, overrides, fakeEnv(nil), noRunner(t))
	require.NoError(t, err)
	assert.Equal(t, []api.Secret{{Name: "npmrc", Value: []byte("v")}}, got)

	_, _, err = Resolve(dir, decls, nil, fakeEnv(nil), noRunner(t))
	require.EqualError(t, err, "secret npmrc: open "+missing+": no such file or directory")
}

func TestResolveCommandErrors(t *testing.T) {
	dir := t.TempDir()
	decls := []spec.Secret{{Name: "OPENAI_API_KEY", Export: true, Source: spec.Source{Command: "op read x"}}}
	_, exitErr := ShellRunner(io.Discard)("exit 1", dir)
	require.Error(t, exitErr)

	failing := func(command, dir string) ([]byte, error) { return nil, exitErr }
	_, _, err := Resolve(dir, decls, nil, fakeEnv(nil), failing)
	require.EqualError(t, err, "secret OPENAI_API_KEY: command exited with status 1")

	unstarted := func(command, dir string) ([]byte, error) { return nil, exec.ErrNotFound }
	_, _, err = Resolve(dir, decls, nil, fakeEnv(nil), unstarted)
	require.EqualError(t, err, "secret OPENAI_API_KEY: command: executable file not found in $PATH")

	for _, out := range []string{"", "\n"} {
		var calls []call
		_, _, err = Resolve(dir, decls, nil, fakeEnv(nil), fakeRunner(t, &calls, map[string]string{"op read x": out}))
		require.EqualError(t, err, "secret OPENAI_API_KEY: command printed nothing", "output %q", out)
	}

	var calls []call
	got, _, err := Resolve(dir, decls, nil, fakeEnv(nil), fakeRunner(t, &calls, map[string]string{"op read x": "x\n\n"}))
	require.NoError(t, err)
	assert.Equal(t, []api.Secret{{Name: "OPENAI_API_KEY", Export: true, Value: []byte("x\n")}}, got)
}

func TestResolveChecksResult(t *testing.T) {
	decls := []spec.Secret{{Name: "TOKEN", Export: true, Source: spec.Source{Command: "c"}}}
	var calls []call
	_, _, err := Resolve("/w", decls, nil, fakeEnv(nil), fakeRunner(t, &calls, map[string]string{"c": "a\x00b"}))
	require.EqualError(t, err, "secret TOKEN: exported value contains a NUL byte")
}

func TestShellRunner(t *testing.T) {
	dir := t.TempDir()
	var buf bytes.Buffer
	out, err := ShellRunner(&buf)("echo out; echo err >&2; pwd", dir)
	require.NoError(t, err)
	assert.Equal(t, "out\n"+dir+"\n", string(out))
	assert.Equal(t, "err\n", buf.String())
}

func TestShellRunnerStdinIsEmpty(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs /proc/self/fd")
	}
	out, err := ShellRunner(io.Discard)("readlink /proc/self/fd/0", t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, "/dev/null\n", string(out))
}

// overLimit is Check's message for a value read capped at MaxValue+1 bytes,
// the most a file source reads: 65 KiB whatever the source's real size.
var overLimit = fmt.Sprintf("secret BIG: %d KiB is over the 64 KiB limit", (MaxValue+1+1023)/1024)

func TestFileSourceOverLimitStopsReading(t *testing.T) {
	require.Equal(t, "secret BIG: 65 KiB is over the 64 KiB limit", overLimit)
	dir := t.TempDir()
	p := filepath.Join(dir, "big")
	require.NoError(t, os.WriteFile(p, bytes.Repeat([]byte("a"), 200<<10), 0o600))
	decls := []spec.Secret{{Name: "BIG", Source: spec.Source{File: p}}}
	_, _, err := Resolve(dir, decls, nil, fakeEnv(nil), noRunner(t))
	require.EqualError(t, err, overLimit)
}

func TestCommandSourceOverLimitStopsReading(t *testing.T) {
	dir := t.TempDir()
	decls := []spec.Secret{{Name: "BIG", Source: spec.Source{Command: "c"}}}
	var calls []call
	big := fakeRunner(t, &calls, map[string]string{"c": strings.Repeat("a", 200<<10)})
	_, _, err := Resolve(dir, decls, nil, fakeEnv(nil), big)
	require.EqualError(t, err, overLimit)
	decls[0].Command = "head -c 204800 /dev/zero | tr '\\0' a"
	_, _, err = Resolve(dir, decls, nil, fakeEnv(nil), ShellRunner(io.Discard))
	require.EqualError(t, err, overLimit)
}

func TestShellRunnerCapsOutput(t *testing.T) {
	out, err := ShellRunner(io.Discard)("head -c 204800 /dev/zero", t.TempDir())
	require.NoError(t, err, "the command runs to its end")
	assert.Len(t, out, MaxValue+2)
}

func TestCommandSourceAtLimitKeepsNewlineRule(t *testing.T) {
	dir := t.TempDir()
	at := strings.Repeat("a", MaxValue)
	for out, want := range map[string]error{
		at + "\n":      nil,
		at + "\nx":     errors.New(overLimit),
		at + "\n\n":    errors.New(overLimit),
		at + "\n" + at: errors.New(overLimit),
	} {
		decls := []spec.Secret{{Name: "BIG", Source: spec.Source{Command: "c"}}}
		var calls []call
		_, _, err := Resolve(dir, decls, nil, fakeEnv(nil), fakeRunner(t, &calls, map[string]string{"c": out}))
		if want == nil {
			assert.NoError(t, err, "output of %d bytes", len(out))
		} else {
			assert.EqualError(t, err, want.Error(), "output of %d bytes", len(out))
		}
	}
}

func TestTotalRoundsUp(t *testing.T) {
	var list []api.Secret
	for i := range 16 {
		list = append(list, api.Secret{Name: "S" + strings.Repeat("_", i), Value: bytes.Repeat([]byte("a"), MaxValue)})
	}
	list = append(list, api.Secret{Name: "LAST", Value: []byte("a")})
	err := Check(list)
	require.EqualError(t, err, "secrets: 1.1 MiB in all is over the 1 MiB limit")
}

func TestCheck(t *testing.T) {
	kib := func(n int) []byte { return bytes.Repeat([]byte("a"), n<<10) }

	require.NoError(t, Check(nil))
	require.NoError(t, Check([]api.Secret{{Name: "DEPLOY_KEY", Value: kib(64)}}))

	err := Check([]api.Secret{{Name: "DEPLOY_KEY", Value: kib(70)}})
	require.EqualError(t, err, "secret DEPLOY_KEY: 70 KiB is over the 64 KiB limit")

	err = Check([]api.Secret{{Name: "DEPLOY_KEY", Value: append(kib(64), 'a')}})
	require.EqualError(t, err, "secret DEPLOY_KEY: 65 KiB is over the 64 KiB limit")

	var many []api.Secret
	for i := range 17 {
		many = append(many, api.Secret{Name: "S" + strings.Repeat("_", i), Value: kib(64)})
	}
	err = Check(many)
	require.EqualError(t, err, "secrets: 1.1 MiB in all is over the 1 MiB limit")
	require.NoError(t, Check(many[:16]))

	err = Check([]api.Secret{{Name: "TOKEN", Export: true, Value: []byte("a\x00b")}})
	require.EqualError(t, err, "secret TOKEN: exported value contains a NUL byte")
	require.NoError(t, Check([]api.Secret{{Name: "TOKEN", Value: []byte("a\x00b")}}))

	long := strings.Repeat("A", 65)
	err = Check([]api.Secret{
		{Name: "PATH"},
		{Name: "my-token"},
		{Name: "GITHUB_TOKEN"},
		{Name: "GITHUB_TOKEN"},
		{Name: long},
	})
	require.EqualError(t, err, strings.Join([]string{
		"secrets[0].name: PATH is reserved",
		`secrets[1].name: "my-token" is not a valid name; use letters, digits and _`,
		"secrets[3].name: GITHUB_TOKEN is declared twice",
		"secrets[4].name: " + long + " is longer than 64 bytes",
	}, "\n"))

	err = Check([]api.Secret{{Name: "A", Path: "~/.k"}, {Name: "B", Path: "/root/.k"}, {Name: "C", Path: "~/.k"}, {Name: "HVM_HOOK"}, {Name: "D", Path: "~/.k", Owner: "alice"}})
	require.EqualError(t, err, strings.Join([]string{
		"secrets[2].path: duplicate of secrets[0]",
		"secrets[3].name: HVM_HOOK is reserved",
	}, "\n"))

	err = Check([]api.Secret{{Name: "my-token", Export: true, Value: []byte{0}}, {Name: "BIG", Value: kib(65)}})
	require.EqualError(t, err, strings.Join([]string{
		`secrets[0].name: "my-token" is not a valid name; use letters, digits and _`,
		"secret my-token: exported value contains a NUL byte",
		"secret BIG: 65 KiB is over the 64 KiB limit",
	}, "\n"))

	// A flagged value must be an unencrypted openssh private key.
	ed, _ := sshkeytest.Ed25519(t)
	require.NoError(t, Check([]api.Secret{{Name: "K", SSHKey: true, Value: ed}}))
	require.NoError(t, Check([]api.Secret{{Name: "K", SSHKey: true, Value: sshkeytest.RSA(t)}}))
	err = Check([]api.Secret{{Name: "K", SSHKey: true, Value: []byte("ghp_x")}})
	require.EqualError(t, err, "secret K: not an openssh private key")
	assert.ErrorIs(t, err, sshkey.ErrNotKey)
	err = Check([]api.Secret{{Name: "K", SSHKey: true, Value: sshkeytest.Encrypted(t)}})
	require.EqualError(t, err, "secret K: key has a passphrase; give it as passphrase beside the source, or decrypt a copy with ssh-keygen -p")
	assert.ErrorIs(t, err, sshkey.ErrPassphrase)
	require.NoError(t, Check([]api.Secret{{Name: "K", Value: []byte("ghp_x")}}), "an unflagged value is not parsed")
	err = Check([]api.Secret{{Name: "K", SSHKey: true, Value: []byte("ghp_x")}, {Name: "L", SSHKey: true, Value: sshkeytest.Encrypted(t)}})
	require.EqualError(t, err, strings.Join([]string{
		"secret K: not an openssh private key",
		"secret L: key has a passphrase; give it as passphrase beside the source, or decrypt a copy with ssh-keygen -p",
	}, "\n"))
}

func TestResolveSkipsOptional(t *testing.T) {
	dir := t.TempDir()
	_, exitErr := ShellRunner(io.Discard)("exit 1", dir)
	require.Error(t, exitErr)
	failing := func(command, dir string) ([]byte, error) { return nil, exitErr }
	silent := func(command, dir string) ([]byte, error) { return nil, nil }
	env := fakeEnv(map[string]string{"SET": "b"})
	for _, tc := range []struct {
		name string
		src  spec.Source
		run  Runner
	}{
		{"unset variable", spec.Source{Env: "UNSET"}, noRunner(t)},
		{"own variable unset", spec.Source{}, noRunner(t)},
		{"missing file", spec.Source{File: filepath.Join(dir, "missing")}, noRunner(t)},
		{"failing command", spec.Source{Command: "c"}, failing},
		{"silent command", spec.Source{Command: "c"}, silent},
	} {
		decls := []spec.Secret{
			{Name: "A", Optional: true, Source: tc.src},
			{Name: "B", Source: spec.Source{Env: "SET"}},
		}
		list, skipped, err := Resolve(dir, decls, nil, env, tc.run)
		require.NoError(t, err, tc.name)
		assert.Equal(t, []api.Secret{{Name: "B", Value: []byte("b")}}, list, tc.name)
		assert.Equal(t, []string{"A"}, skipped, tc.name)
	}

	// A required secret still fails.
	decls := []spec.Secret{{Name: "A", Source: spec.Source{Env: "UNSET"}}}
	_, _, err := Resolve(dir, decls, nil, env, noRunner(t))
	require.EqualError(t, err, "secret A: variable UNSET is not set")
}

func TestResolveOptionalWithValueIsKept(t *testing.T) {
	decls := []spec.Secret{{Name: "A", Optional: true}}
	list, skipped, err := Resolve("/w", decls, nil, fakeEnv(map[string]string{"A": "a"}), noRunner(t))
	require.NoError(t, err)
	assert.Equal(t, []api.Secret{{Name: "A", Value: []byte("a")}}, list)
	assert.Empty(t, skipped)
}

func TestResolveCarriesTarget(t *testing.T) {
	decls := []spec.Secret{{Name: "git_ssh_key", Path: "~/.ssh/id_ed25519", Owner: "alice", Mode: "0400", Source: spec.Source{Value: "k"}}}
	list, _, err := Resolve("/w", decls, nil, fakeEnv(nil), noRunner(t))
	require.NoError(t, err)
	assert.Equal(t, []api.Secret{{Name: "git_ssh_key", Path: "~/.ssh/id_ed25519", Owner: "alice", Mode: "0400", Value: []byte("k")}}, list)
}

func TestResolveCarriesSSHKey(t *testing.T) {
	ed, _ := sshkeytest.Ed25519(t)
	decls := []spec.Secret{{Name: "K", SSHKey: true}}
	list, _, err := Resolve(t.TempDir(), decls, map[string]spec.Source{"K": {Value: string(ed)}}, fakeEnv(nil), noRunner(t))
	require.NoError(t, err)
	assert.Equal(t, []api.Secret{{Name: "K", SSHKey: true, Value: ed}}, list)

	_, _, err = Resolve(t.TempDir(), decls, map[string]spec.Source{"K": {Value: "x"}}, fakeEnv(nil), noRunner(t))
	require.EqualError(t, err, "secret K: not an openssh private key")
}

func TestResolveCarriesBuildOnly(t *testing.T) {
	decls := []spec.Secret{{Name: "K", BuildOnly: true, Source: spec.Source{Value: "k"}}}
	list, _, err := Resolve(t.TempDir(), decls, nil, fakeEnv(nil), noRunner(t))
	require.NoError(t, err)
	assert.Equal(t, []api.Secret{{Name: "K", BuildOnly: true, Value: []byte("k")}}, list)
}

func TestCheckTarget(t *testing.T) {
	require.EqualError(t, Check([]api.Secret{{Name: "k", Mode: "0600"}}), "secrets[0].mode: needs path")
	require.NoError(t, Check([]api.Secret{{Name: "k", Path: "/etc/k", Owner: "root", Mode: "0600"}}))
}

func TestReport(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	decls := []spec.Secret{
		{Name: "A"},
		{Name: "B", Optional: true, Source: spec.Source{File: missing}},
		{Name: "C", Source: spec.Source{Command: "c"}},
	}
	var calls []call
	got, err := Report(dir, decls, nil, fakeEnv(map[string]string{"A": "a"}), fakeRunner(t, &calls, map[string]string{"c": "v\n"}))
	require.NoError(t, err)
	assert.Equal(t, []call{{"c", dir}}, calls)
	require.Len(t, got, 3)
	assert.Equal(t, Status{Name: "A", Source: "env A"}, got[0])
	assert.Equal(t, Status{Name: "B", Source: "file " + missing, Optional: true, Err: got[1].Err}, got[1])
	assert.EqualError(t, got[1].Err, "open "+missing+": no such file or directory")
	assert.Equal(t, Status{Name: "C", Source: "command"}, got[2])

	// An override supplies the source, and an undeclared one is the error.
	got, err = Report(dir, decls[:1], map[string]spec.Source{"A": {Value: "x"}}, fakeEnv(nil), noRunner(t))
	require.NoError(t, err)
	assert.Equal(t, []Status{{Name: "A", Source: "value"}}, got)
	_, err = Report(dir, decls, map[string]spec.Source{"OTHER": {Value: "v"}}, fakeEnv(nil), noRunner(t))
	require.EqualError(t, err, "hvm.secrets.yaml: secret OTHER is not declared in hvm.yaml")

	// A flagged value that resolves is parsed; one that does not keeps the
	// resolve error and its optional flag; an optional one that resolves
	// but does not parse is not optional, as Resolve fails on it.
	ed, _ := sshkeytest.Ed25519(t)
	flagged := []spec.Secret{
		{Name: "K", SSHKey: true, Source: spec.Source{Value: "x"}},
		{Name: "L", SSHKey: true, Source: spec.Source{Value: string(sshkeytest.Encrypted(t))}},
		{Name: "M", SSHKey: true, Source: spec.Source{Value: string(ed)}},
		{Name: "N", SSHKey: true, Optional: true, Source: spec.Source{File: missing}},
		{Name: "O", SSHKey: true, Optional: true, Source: spec.Source{Value: "x"}},
	}
	got, err = Report(dir, flagged, nil, fakeEnv(nil), noRunner(t))
	require.NoError(t, err)
	require.Len(t, got, 5)
	assert.Equal(t, Status{Name: "K", Source: "value", Err: sshkey.ErrNotKey}, got[0])
	assert.Equal(t, Status{Name: "L", Source: "value", Err: sshkey.ErrPassphrase}, got[1])
	assert.Equal(t, Status{Name: "M", Source: "value"}, got[2])
	assert.Equal(t, Status{Name: "N", Source: "file " + missing, Optional: true, Err: got[3].Err}, got[3])
	assert.EqualError(t, got[3].Err, "open "+missing+": no such file or directory")
	assert.Equal(t, Status{Name: "O", Source: "value", Err: sshkey.ErrNotKey}, got[4])
}

// TestCheckOversizedKeyReportsSize pins one error for a flagged value over
// the limit: the size, never a parse error for a value no key is as long as.
func TestCheckOversizedKeyReportsSize(t *testing.T) {
	err := Check([]api.Secret{{Name: "K", Value: bytes.Repeat([]byte("x"), MaxValue+1), SSHKey: true}})
	require.EqualError(t, err, "secret K: 65 KiB is over the 64 KiB limit")
	assert.NotContains(t, err.Error(), "not an openssh private key")
}

func TestResolveDecryptsKey(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "key")
	require.NoError(t, os.WriteFile(keyFile, sshkeytest.Encrypted(t), 0o600))
	decl := spec.Secret{Name: "K", SSHKey: true, Source: spec.Source{File: keyFile, Passphrase: &spec.Source{Env: "P"}}}

	list, skipped, err := Resolve(dir, []spec.Secret{decl}, nil, fakeEnv(map[string]string{"P": "pass"}), noRunner(t))
	require.NoError(t, err)
	assert.Empty(t, skipped)
	require.Len(t, list, 1)
	_, err = sshkey.ParsePrivate(list[0].Value)
	require.NoError(t, err)
	again, _, err := Resolve(dir, []spec.Secret{decl}, nil, fakeEnv(map[string]string{"P": "pass"}), noRunner(t))
	require.NoError(t, err)
	assert.Equal(t, list, again, "the same key and passphrase resolve to the same value")

	// A passphrase from a file, and from a value override.
	// A passphrase file loses one trailing newline, as echo writes it.
	passFile := filepath.Join(dir, "pass")
	require.NoError(t, os.WriteFile(passFile, []byte("pass\n"), 0o600))
	fromFile := decl
	fromFile.Passphrase = &spec.Source{File: passFile}
	list, _, err = Resolve(dir, []spec.Secret{fromFile}, nil, fakeEnv(nil), noRunner(t))
	require.NoError(t, err)
	_, err = sshkey.ParsePrivate(list[0].Value)
	require.NoError(t, err)
	override := map[string]spec.Source{"K": {File: keyFile, Passphrase: &spec.Source{Value: "pass"}}}
	list, _, err = Resolve(dir, []spec.Secret{{Name: "K", SSHKey: true}}, override, fakeEnv(nil), noRunner(t))
	require.NoError(t, err)
	_, err = sshkey.ParsePrivate(list[0].Value)
	require.NoError(t, err)

	_, _, err = Resolve(dir, []spec.Secret{decl}, nil, fakeEnv(map[string]string{"P": "wrong"}), noRunner(t))
	require.EqualError(t, err, "secret K: wrong passphrase")
	assert.ErrorIs(t, err, sshkey.ErrWrongPassphrase)

	_, _, err = Resolve(dir, []spec.Secret{decl}, nil, fakeEnv(nil), noRunner(t))
	require.EqualError(t, err, "secret K: passphrase: variable P is not set")

	// An optional secret is skipped when its passphrase does not resolve,
	// and fails on a wrong one, as on a key that does not parse.
	optional := decl
	optional.Optional = true
	list, skipped, err = Resolve(dir, []spec.Secret{optional}, nil, fakeEnv(nil), noRunner(t))
	require.NoError(t, err)
	assert.Empty(t, list)
	assert.Equal(t, []string{"K"}, skipped)
	_, _, err = Resolve(dir, []spec.Secret{optional}, nil, fakeEnv(map[string]string{"P": "wrong"}), noRunner(t))
	require.EqualError(t, err, "secret K: wrong passphrase")

	// An empty passphrase is refused, from a file as from the environment.
	empty := decl
	empty.Passphrase = &spec.Source{File: filepath.Join(dir, "empty")}
	require.NoError(t, os.WriteFile(empty.Passphrase.File, []byte("\n"), 0o600))
	_, _, err = Resolve(dir, []spec.Secret{empty}, nil, fakeEnv(nil), noRunner(t))
	require.EqualError(t, err, "secret K: passphrase: value is empty")
	_, _, err = Resolve(dir, []spec.Secret{decl}, map[string]spec.Source{"K": {File: keyFile, Passphrase: &spec.Source{Value: ""}}}, fakeEnv(nil), noRunner(t))
	require.EqualError(t, err, "secret K: passphrase: value is empty")

	// A passphrase over the limit is refused before decrypting.
	long := strings.Repeat("x", MaxValue+1)
	_, _, err = Resolve(dir, []spec.Secret{decl}, nil, fakeEnv(map[string]string{"P": long}), noRunner(t))
	require.EqualError(t, err, "secret K: passphrase: value is longer than 64 KiB")

	// An unencrypted key is sent as it is whatever the passphrase.
	plain, _ := sshkeytest.Ed25519(t)
	require.NoError(t, os.WriteFile(keyFile, plain, 0o600))
	list, _, err = Resolve(dir, []spec.Secret{decl}, nil, fakeEnv(map[string]string{"P": "any"}), noRunner(t))
	require.NoError(t, err)
	assert.Equal(t, plain, list[0].Value)

	// A declaration without a source of its own keeps its passphrase on
	// the variable named after it.
	own := spec.Secret{Name: "K", SSHKey: true, Source: spec.Source{Passphrase: &spec.Source{Env: "P"}}}
	_, _, err = Resolve(dir, []spec.Secret{own}, nil, fakeEnv(map[string]string{"K": string(sshkeytest.Encrypted(t)), "P": "wrong"}), noRunner(t))
	require.EqualError(t, err, "secret K: wrong passphrase")
}

func TestReportPassphrase(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "key")
	require.NoError(t, os.WriteFile(keyFile, sshkeytest.Encrypted(t), 0o600))
	decls := []spec.Secret{
		{Name: "K", SSHKey: true, Source: spec.Source{File: keyFile, Passphrase: &spec.Source{Env: "P"}}},
		{Name: "O", SSHKey: true, Optional: true, Source: spec.Source{File: keyFile, Passphrase: &spec.Source{Env: "Q"}}},
		{Name: "W", SSHKey: true, Optional: true, Source: spec.Source{File: keyFile, Passphrase: &spec.Source{Env: "W"}}},
	}
	env := fakeEnv(map[string]string{"P": "pass", "W": "wrong"})
	got, err := Report(dir, decls, nil, env, noRunner(t))
	require.NoError(t, err)
	require.Len(t, got, 3)
	assert.Equal(t, Status{Name: "K", Source: "file " + keyFile, Passphrase: "env P"}, got[0])
	assert.Equal(t, Status{Name: "O", Source: "file " + keyFile, Passphrase: "env Q", Optional: true, Err: got[1].Err}, got[1])
	assert.EqualError(t, got[1].Err, "passphrase: variable Q is not set")
	assert.Equal(t, Status{Name: "W", Source: "file " + keyFile, Passphrase: "env W", Err: sshkey.ErrWrongPassphrase}, got[2])

	// A value passphrase is described by its kind and never shown.
	got, err = Report(dir, decls[:1], map[string]spec.Source{"K": {File: keyFile, Passphrase: &spec.Source{Value: "wrong"}}}, fakeEnv(nil), noRunner(t))
	require.NoError(t, err)
	assert.Equal(t, []Status{{Name: "K", Source: "file " + keyFile, Passphrase: "value", Err: sshkey.ErrWrongPassphrase}}, got)
	assert.NotContains(t, got[0].Source+got[0].Passphrase, "wrong")
}
