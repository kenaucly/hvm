package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kenaucly/hvm/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseForwardSpec(t *testing.T) {
	for in, want := range map[string]forwardSpec{
		"8080":      {8080, 8080},
		"8080:3000": {8080, 3000},
		"1:65535":   {1, 65535},
	} {
		got, err := parseForwardSpec(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"0", "65536:1", "1:0", "70000"} {
		_, err := parseForwardSpec(in)
		assert.EqualError(t, err, "port must be 1 to 65535", in)
	}
	for _, in := range []string{"a:b", "1:2:3", "", "8080:", ":3000", "x", "+8080", "08080", "8080:+1", "1:03000", "-1", " 8080", "8080 "} {
		_, err := parseForwardSpec(in)
		assert.EqualError(t, err, `bad forward spec "`+in+`"; want PORT or LOCAL:REMOTE`, in)
	}
}

func TestForwardOption(t *testing.T) {
	assert.Equal(t, "127.0.0.1:8080:127.0.0.1:3000", forwardOption(forwardSpec{8080, 3000}))
	assert.Equal(t, "127.0.0.1:5432:127.0.0.1:15432", forwardOption(forwardSpec{5432, 15432}))
}

func TestForwardComposesCommand(t *testing.T) {
	getenv, cfgDir, sock := sshEnv(t, demoWS, testKey, new(int32), nil)
	fakeSSH(t, "exit0", "")
	rec := recordExec(t)
	hvm, _ := os.Executable()
	code, out, errb := runHVM(getenv, "--socket", sock, "forward", "demo", "8080:3000", "9000", "--", "-v")
	require.Equal(t, 0, code, errb)
	assert.Empty(t, out)
	assert.Equal(t, "forwarding 127.0.0.1:8080 to demo:3000\nforwarding 127.0.0.1:9000 to demo:9000\n", errb)
	identity := filepath.Join(cfgDir, "hvm", "ssh", "default", "id_ed25519")
	known := filepath.Join(cfgDir, "hvm", "ssh", "known_hosts")
	assert.True(t, strings.HasSuffix(rec.path, "/ssh"), rec.path)
	assert.Equal(t, []string{"ssh", "-N", "-o", "ExitOnForwardFailure=yes",
		"-o", "ProxyCommand=" + hvm + " --socket " + sock + " dial-guest demo",
		"-o", "HostKeyAlias=demo.default.hvm",
		"-o", "UserKnownHostsFile=" + known,
		"-o", "StrictHostKeyChecking=yes", "-o", "IdentitiesOnly=yes",
		"-o", "IdentityFile=" + identity, "-o", "ForwardAgent=yes",
		"-l", "vscode",
		"-L", "127.0.0.1:8080:127.0.0.1:3000",
		"-L", "127.0.0.1:9000:127.0.0.1:9000",
		"demo.default.hvm", "-v"}, rec.argv)
	b, err := os.ReadFile(identity)
	require.NoError(t, err)
	assert.Equal(t, testKey.Private, string(b))
	b, _ = os.ReadFile(known)
	assert.Equal(t, "demo.default.hvm ssh-ed25519 AAAAHOST hvm host 1a2b\n", string(b))
}

func TestForwardReverse(t *testing.T) {
	getenv, _, sock := sshEnv(t, demoWS, testKey, new(int32), nil)
	fakeSSH(t, "exit0", "")
	rec := recordExec(t)
	code, out, errb := runHVM(getenv, "--socket", sock, "forward", "-R", "--user", "bob", "demo", "8080", "5432:15432")
	require.Equal(t, 0, code, errb)
	assert.Empty(t, out)
	assert.Equal(t, "forwarding demo:8080 to 127.0.0.1:8080\nforwarding demo:5432 to 127.0.0.1:15432\n", errb)
	assert.Equal(t, "bob", rec.argv[slices.Index(rec.argv, "-l")+1])
	i := slices.Index(rec.argv, "-R")
	require.GreaterOrEqual(t, i, 0, rec.argv)
	assert.Equal(t, []string{"-R", "127.0.0.1:8080:127.0.0.1:8080", "-R", "127.0.0.1:5432:127.0.0.1:15432"}, rec.argv[i:i+4])
	assert.NotContains(t, rec.argv, "-L")
	assert.Equal(t, "demo.default.hvm", rec.argv[len(rec.argv)-1])
}

func TestForwardErrors(t *testing.T) {
	// The spec cases serve a stopped workspace: their message proves every
	// SPEC is checked before the daemon is asked.
	stopped := api.Workspace{Name: "demo", State: "stopped", HostKey: "k"}
	for name, tc := range map[string]struct {
		ws   api.Workspace
		args []string
		msg  string
	}{
		"stopped":     {stopped, []string{"forward", "demo", "8080"}, "hvm: workspace is stopped\n"},
		"no host key": {api.Workspace{Name: "demo", State: "running"}, []string{"forward", "demo", "8080"}, "hvm: workspace demo has no host key; run hvm rebuild\n"},
		"bad spec":    {stopped, []string{"forward", "demo", "8080", "x"}, "hvm: bad forward spec \"x\"; want PORT or LOCAL:REMOTE\n"},
		"port 0":      {stopped, []string{"forward", "-R", "demo", "0"}, "hvm: port must be 1 to 65535\n"},
	} {
		t.Run(name, func(t *testing.T) {
			getenv, cfgDir, sock := sshEnv(t, tc.ws, testKey, new(int32), nil)
			fakeSSH(t, "exit0", "")
			rec := recordExec(t)
			code, out, errb := runHVM(getenv, append([]string{"--socket", sock}, tc.args...)...)
			assert.Equal(t, 1, code)
			assert.Equal(t, tc.msg, errb)
			assert.Empty(t, out)
			assert.Nil(t, rec.argv, "ssh was not run")
			assert.NoFileExists(t, filepath.Join(cfgDir, "hvm", "ssh", "known_hosts"))
			assert.NoFileExists(t, filepath.Join(cfgDir, "hvm", "ssh", "default", "id_ed25519"))
		})
	}
	getenv, _, sock := sshEnv(t, demoWS, testKey, new(int32), nil)
	rec := recordExec(t)
	code, _, errb := runHVM(getenv, "--socket", sock, "forward", "demo")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, usage)
	assert.Nil(t, rec.argv)
}

// A port with a sign or a leading zero is no port: Atoi alone would take it.
func TestForwardRejectsSignAndLeadingZero(t *testing.T) {
	for _, spec := range []string{"+8080", "08080"} {
		t.Run(spec, func(t *testing.T) {
			getenv, _, sock := sshEnv(t, demoWS, testKey, new(int32), nil)
			fakeSSH(t, "exit0", "")
			rec := recordExec(t)
			code, out, errb := runHVM(getenv, "--socket", sock, "forward", "demo", spec)
			assert.Equal(t, 1, code)
			assert.Equal(t, "hvm: bad forward spec \""+spec+"\"; want PORT or LOCAL:REMOTE\n", errb)
			assert.Empty(t, out)
			assert.Nil(t, rec.argv, "ssh was not run")
		})
	}
}

func TestForwardUsage(t *testing.T) {
	assert.Contains(t, usage, "\n  forward [-R] [--user NAME] NAME SPEC... [-- SSH-ARGS]  forward laptop ports to the guest (SPEC is PORT or LOCAL:REMOTE); -R forwards guest ports to the laptop\n")
}
