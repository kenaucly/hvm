package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kenaucly/hvm/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var demoWS = api.Workspace{Name: "demo", State: "running", DefaultUser: "vscode", HostKey: "ssh-ed25519 AAAAHOST hvm host 1a2b"}
var testKey = api.SSHKey{Private: "-----BEGIN OPENSSH PRIVATE KEY-----\nX\n-----END OPENSSH PRIVATE KEY-----\n", Public: "ssh-ed25519 AAAAOWNER hvm owner 1000\n"}

// sshMux returns a stub hvmd's routes: GET /v1/workspaces/demo serves ws,
// GET /v1/workspaces/other serves other (demoWS renamed "other", with
// DefaultUser "root" and HostKey "ssh-ed25519 AAAAOTHER"), GET /v1/workspaces
// lists [ws, other], and GET /v1/ssh-key serves key, counting fetches in
// *fetches.
func sshMux(ws api.Workspace, key api.SSHKey, fetches *int32) *http.ServeMux {
	other := demoWS
	other.Name, other.DefaultUser, other.HostKey = "other", "root", "ssh-ed25519 AAAAOTHER"
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]api.Workspace{ws, other})
	})
	mux.HandleFunc("GET /v1/workspaces/demo", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(ws)
	})
	mux.HandleFunc("GET /v1/workspaces/other", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(other)
	})
	mux.HandleFunc("GET /v1/ssh-key", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(fetches, 1)
		json.NewEncoder(w).Encode(key)
	})
	return mux
}

// sshEnv returns a getenv with XDG_CONFIG_HOME at a fresh directory (HOME
// and PATH passed through), the directory, and a stub hvmd serving ws as
// "demo" and key from GET /v1/ssh-key, counting key fetches in *fetches;
// sockets set by vars as remoteEnv does.
func sshEnv(t *testing.T, ws api.Workspace, key api.SSHKey, fetches *int32, vars map[string]string) (getenv func(string) string, cfgDir, sock string) {
	t.Helper()
	getenv, path := remoteEnv(t, vars)
	return getenv, filepath.Dir(filepath.Dir(path)), stubServer(t, sshMux(ws, key, fetches))
}

// recordExec replaces execve with a recorder until t ends and returns the
// recorded argv and path.
func recordExec(t *testing.T) *struct {
	path string
	argv []string
} {
	t.Helper()
	rec := &struct {
		path string
		argv []string
	}{}
	orig := execve
	execve = func(path string, argv, env []string) error {
		rec.path, rec.argv = path, argv
		return nil
	}
	t.Cleanup(func() { execve = orig })
	return rec
}

func TestSSHComposesCommand(t *testing.T) {
	var fetches int32
	getenv, cfgDir, sock := sshEnv(t, demoWS, testKey, &fetches, nil)
	fakeSSH(t, "exit0", "")
	rec := recordExec(t)
	hvm, _ := os.Executable()
	code, out, errb := runHVM(getenv, "--socket", sock, "ssh", "demo", "--", "-v", "id")
	require.Equal(t, 0, code, errb)
	assert.Empty(t, out)
	identity := filepath.Join(cfgDir, "hvm", "ssh", "default", "id_ed25519")
	known := filepath.Join(cfgDir, "hvm", "ssh", "known_hosts")
	assert.True(t, strings.HasSuffix(rec.path, "/ssh"), rec.path)
	assert.Equal(t, []string{"ssh",
		"-o", "ProxyCommand=" + hvm + " --socket " + sock + " dial-guest demo",
		"-o", "HostKeyAlias=demo.default.hvm",
		"-o", "UserKnownHostsFile=" + known,
		"-o", "StrictHostKeyChecking=yes", "-o", "IdentitiesOnly=yes",
		"-o", "IdentityFile=" + identity, "-o", "ForwardAgent=yes",
		"-l", "vscode", "demo.default.hvm", "-v", "id"}, rec.argv)
	b, err := os.ReadFile(identity)
	require.NoError(t, err)
	assert.Equal(t, testKey.Private, string(b))
	info, _ := os.Stat(identity)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	info, _ = os.Stat(filepath.Dir(identity))
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	b, _ = os.ReadFile(known)
	assert.Equal(t, "demo.default.hvm ssh-ed25519 AAAAHOST hvm host 1a2b\n", string(b))
	info, _ = os.Stat(known)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	code, _, errb = runHVM(getenv, "--socket", sock, "ssh", "--user", "bob", "demo")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, int32(1), atomic.LoadInt32(&fetches), "the key is fetched once")
	assert.Equal(t, "bob", rec.argv[slices.Index(rec.argv, "-l")+1])
	assert.Equal(t, "demo.default.hvm", rec.argv[len(rec.argv)-1])
}

// The arguments after -- follow the options, so hvm ssh demo -- -a turns
// agent forwarding off: ssh takes -a over an earlier -o ForwardAgent=yes.
func TestSSHExtraArgsFollowTheOptions(t *testing.T) {
	getenv, _, sock := sshEnv(t, demoWS, testKey, new(int32), nil)
	fakeSSH(t, "exit0", "")
	rec := recordExec(t)
	code, _, errb := runHVM(getenv, "--socket", sock, "ssh", "demo", "--", "-a")
	require.Equal(t, 0, code, errb)
	require.GreaterOrEqual(t, len(rec.argv), 2)
	assert.Equal(t, []string{"demo.default.hvm", "-a"}, rec.argv[len(rec.argv)-2:])
	require.Contains(t, rec.argv, "ForwardAgent=yes")
	assert.Less(t, slices.Index(rec.argv, "ForwardAgent=yes"), slices.Index(rec.argv, "-a"))
}

func TestSSHKnownHostsRewrite(t *testing.T) {
	getenv, cfgDir, sock := sshEnv(t, demoWS, testKey, new(int32), nil)
	fakeSSH(t, "exit0", "")
	recordExec(t)
	known := filepath.Join(cfgDir, "hvm", "ssh", "known_hosts")
	require.NoError(t, os.MkdirAll(filepath.Dir(known), 0o700))
	require.NoError(t, os.WriteFile(known, []byte("other.default.hvm ssh-ed25519 AAAAOTHER\ndemo.default.hvm ssh-ed25519 AAAASTALE\n"), 0o600))
	code, _, errb := runHVM(getenv, "--socket", sock, "ssh", "demo")
	require.Equal(t, 0, code, errb)
	b, _ := os.ReadFile(known)
	assert.Equal(t, "other.default.hvm ssh-ed25519 AAAAOTHER\ndemo.default.hvm ssh-ed25519 AAAAHOST hvm host 1a2b\n", string(b))
}

func TestSSHThroughContextUsesContextUser(t *testing.T) {
	getenv, cfgDir, sock := sshEnv(t, demoWS, testKey, new(int32), map[string]string{"HVM_CONTEXT": "box"})
	fakeSSH(t, "relay", sock)
	path := filepath.Join(cfgDir, "hvm", "contexts.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("contexts:\n  box:\n    ssh: ssh://me@localhost\n    socket: /run/hvm/hvmd.sock\n    user: me\n"), 0o600))
	rec := recordExec(t)
	hvm, _ := os.Executable()
	code, _, errb := runHVM(getenv, "ssh", "demo")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "ProxyCommand="+hvm+" --context box dial-guest demo", rec.argv[2])
	assert.Equal(t, "HostKeyAlias=demo.box.hvm", rec.argv[4])
	assert.Equal(t, "me", rec.argv[slices.Index(rec.argv, "-l")+1])
	assert.FileExists(t, filepath.Join(cfgDir, "hvm", "ssh", "box", "id_ed25519"))
	code, _, errb = runHVM(getenv, "ssh", "--user", "root", "demo")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "root", rec.argv[slices.Index(rec.argv, "-l")+1], "--user wins over the context")
}

func TestSSHDefaultContextIsPinned(t *testing.T) {
	getenv, _, sock := sshEnv(t, demoWS, testKey, new(int32), nil)
	orig := defaultSocket
	defaultSocket = sock
	t.Cleanup(func() { defaultSocket = orig })
	fakeSSH(t, "exit0", "")
	rec := recordExec(t)
	hvm, _ := os.Executable()
	code, _, errb := runHVM(getenv, "ssh", "demo")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "ProxyCommand="+hvm+" --context default dial-guest demo", rec.argv[2])
}

func TestSSHOwnerIsPassedToTheProxy(t *testing.T) {
	getenv, path := remoteEnv(t, nil)
	cfgDir := filepath.Dir(filepath.Dir(path))
	mux := sshMux(demoWS, testKey, new(int32))
	var owner string
	sock := stubServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/workspaces/demo" {
			owner = r.URL.Query().Get("owner")
		}
		mux.ServeHTTP(w, r)
	}))
	fakeSSH(t, "exit0", "")
	rec := recordExec(t)
	hvm, _ := os.Executable()
	code, _, errb := runHVM(getenv, "--socket", sock, "--owner", "1000", "ssh", "demo")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "1000", owner)
	// Another owner's key and host names are kept apart from the caller's own.
	identity := filepath.Join(cfgDir, "hvm", "ssh", "default_1000", "id_ed25519")
	known := filepath.Join(cfgDir, "hvm", "ssh", "known_hosts")
	assert.Equal(t, "ProxyCommand="+hvm+" --socket "+sock+" --owner 1000 dial-guest demo", rec.argv[2])
	assert.Equal(t, "HostKeyAlias=demo.default_1000.hvm", rec.argv[4])
	i := slices.IndexFunc(rec.argv, func(arg string) bool { return strings.HasPrefix(arg, "IdentityFile=") })
	require.GreaterOrEqual(t, i, 0, "%q", rec.argv)
	assert.Equal(t, "IdentityFile="+identity, rec.argv[i])
	assert.Equal(t, "demo.default_1000.hvm", rec.argv[len(rec.argv)-1])
	assert.FileExists(t, identity)
	b, _ := os.ReadFile(known)
	assert.Equal(t, "demo.default_1000.hvm ssh-ed25519 AAAAHOST hvm host 1a2b\n", string(b))

	code, out, errb := runHVM(getenv, "--socket", sock, "--owner", "1000", "ssh-config", "demo")
	require.Equal(t, 0, code, errb)
	assert.True(t, strings.HasPrefix(out, "Host demo.default_1000.hvm\n"), out)
	assert.Contains(t, out, "    HostKeyAlias demo.default_1000.hvm\n")
	assert.Contains(t, out, "    IdentityFile "+identity+"\n")
}

func TestSSHErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		ws   api.Workspace
		args []string
		ssh  bool // an ssh on PATH
		msg  string
	}{
		"stopped":     {api.Workspace{Name: "demo", State: "stopped", HostKey: "k"}, []string{"ssh", "demo"}, true, "hvm: workspace is stopped\n"},
		"no host key": {api.Workspace{Name: "demo", State: "running"}, []string{"ssh", "demo"}, true, "hvm: workspace demo has no host key; run hvm rebuild\n"},
		"no ssh":      {demoWS, []string{"ssh", "demo"}, false, "hvm: ssh not found in PATH\n"},
		"bad default user": {api.Workspace{Name: "demo", State: "running", DefaultUser: "x\n    ProxyCommand true", HostKey: "ssh-ed25519 AAAAHOST"}, []string{"ssh", "demo"}, true,
			"hvm: workspace demo has an invalid default user \"x\\n    ProxyCommand true\"\n"},
		"bad host key": {api.Workspace{Name: "demo", State: "running", DefaultUser: "root", HostKey: "ssh-ed25519 AAAAHOST\n* ssh-ed25519 AAAAEVIL"}, []string{"ssh", "demo"}, true,
			"hvm: workspace demo has an invalid host key\n"},
		"bad --user": {demoWS, []string{"ssh", "--user", "a b", "demo"}, true, "hvm: invalid user \"a b\"\n"},
	} {
		t.Run(name, func(t *testing.T) {
			getenv, cfgDir, sock := sshEnv(t, tc.ws, testKey, new(int32), nil)
			if tc.ssh {
				fakeSSH(t, "exit0", "")
			} else {
				noSSH(t)
			}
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
	code, _, errb := runHVM(getenv, "--socket", sock, "ssh")
	assert.Equal(t, 2, code)
	assert.Contains(t, errb, usage)
}

func TestSSHConfigPrintsStanzas(t *testing.T) {
	getenv, cfgDir, sock := sshEnv(t, demoWS, testKey, new(int32), nil)
	fakeSSH(t, "exit0", "")
	hvm, _ := os.Executable()
	identity := filepath.Join(cfgDir, "hvm", "ssh", "default", "id_ed25519")
	known := filepath.Join(cfgDir, "hvm", "ssh", "known_hosts")
	code, out, errb := runHVM(getenv, "--socket", sock, "ssh-config", "demo")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, "Host demo.default.hvm\n"+
		"    User vscode\n"+
		"    ProxyCommand "+hvm+" --socket "+sock+" dial-guest demo\n"+
		"    HostKeyAlias demo.default.hvm\n"+
		"    UserKnownHostsFile "+known+"\n"+
		"    StrictHostKeyChecking yes\n"+
		"    IdentitiesOnly yes\n"+
		"    IdentityFile "+identity+"\n"+
		"    ForwardAgent yes\n", out)
	assert.FileExists(t, identity)
	b, _ := os.ReadFile(known)
	assert.Equal(t, "demo.default.hvm ssh-ed25519 AAAAHOST hvm host 1a2b\n", string(b))

	code, out, errb = runHVM(getenv, "--socket", sock, "ssh-config")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, 2, strings.Count(out, "Host "))
	assert.Contains(t, out, "\n\nHost other.default.hvm\n    User root\n")
	b, _ = os.ReadFile(known)
	assert.Equal(t, "demo.default.hvm ssh-ed25519 AAAAHOST hvm host 1a2b\nother.default.hvm ssh-ed25519 AAAAOTHER\n", string(b))
}

func TestSSHConfigSkipsWorkspacesWithoutHostKey(t *testing.T) {
	for name, tc := range map[string]struct {
		ws  api.Workspace
		msg string
	}{
		"no host key":      {api.Workspace{Name: "old", State: "running", DefaultUser: "root"}, "hvm: workspace old has no host key; run hvm rebuild\n"},
		"bad default user": {api.Workspace{Name: "old", State: "running", DefaultUser: "x\n    ProxyCommand true", HostKey: "ssh-ed25519 AAAAOLD"}, "hvm: workspace old has an invalid default user \"x\\n    ProxyCommand true\"\n"},
		"bad host key":     {api.Workspace{Name: "old", State: "running", DefaultUser: "root", HostKey: "ssh-ed25519 AAAAOLD\r\n* ssh-ed25519 AAAAEVIL"}, "hvm: workspace old has an invalid host key\n"},
	} {
		t.Run(name, func(t *testing.T) {
			getenv, cfgDir, sock := sshEnv(t, tc.ws, testKey, new(int32), nil)
			code, out, errb := runHVM(getenv, "--socket", sock, "ssh-config")
			assert.Equal(t, 1, code)
			assert.Equal(t, tc.msg, errb)
			assert.True(t, strings.HasPrefix(out, "Host other.default.hvm\n"), out)
			assert.Equal(t, 1, strings.Count(out, "Host "))
			assert.NotContains(t, out, "Host old")
			assert.NotContains(t, out, "ProxyCommand true")
			b, _ := os.ReadFile(filepath.Join(cfgDir, "hvm", "ssh", "known_hosts"))
			assert.Equal(t, "other.default.hvm ssh-ed25519 AAAAOTHER\n", string(b))
		})
	}
}

// An invalid context user fails ssh-config before anything is printed or
// written.
func TestSSHConfigInvalidUserFails(t *testing.T) {
	getenv, cfgDir, sock := sshEnv(t, demoWS, testKey, new(int32), nil)
	orig := defaultSocket
	defaultSocket = sock
	t.Cleanup(func() { defaultSocket = orig })
	path := filepath.Join(cfgDir, "hvm", "contexts.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("contexts:\n  default:\n    user: \"a b\"\n"), 0o600))
	code, out, errb := runHVM(getenv, "ssh-config")
	assert.Equal(t, 1, code)
	assert.Equal(t, "hvm: invalid user \"a b\"\n", errb)
	assert.Empty(t, out)
	assert.NoFileExists(t, filepath.Join(cfgDir, "hvm", "ssh", "known_hosts"))
}

func TestSSHConfigNoWorkspaces(t *testing.T) {
	getenv, path := remoteEnv(t, nil)
	cfgDir := filepath.Dir(filepath.Dir(path))
	code, out, errb := runHVM(getenv, "--socket", emptyLsStub(t), "ssh-config")
	assert.Equal(t, 0, code, errb)
	assert.Empty(t, out)
	assert.Empty(t, errb)
	assert.NoFileExists(t, filepath.Join(cfgDir, "hvm", "ssh", "known_hosts"))
}

func TestSSHUsage(t *testing.T) {
	assert.Contains(t, usage, "\n  ssh [--user NAME] NAME [-- SSH-ARGS]  log into a workspace with the system ssh\n")
	assert.Contains(t, usage, "\n  ssh-config [NAME...]    print ~/.ssh/config stanzas for workspaces (all of them when none is named)\n")
}
