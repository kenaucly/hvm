package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSSHPath(t *testing.T) {
	for in, want := range map[string]string{
		"/a/b":     "/a/b",
		"/a/%h":    "/a/%%h",
		"/a b/c":   `"/a b/c"`,
		"/a b/%x":  `"/a b/%%x"`,
		"/a/%%/%h": "/a/%%%%/%%h",
	} {
		assert.Equal(t, want, sshPath(in), in)
	}
}

func TestStanzaEscapesPaths(t *testing.T) {
	dir := "/home/a b/%x"
	out := stanza("hvm --socket '/s %p' dial-guest demo", "demo.default.hvm",
		dir+"/known_hosts", dir+"/id_ed25519", "vscode")
	assert.Contains(t, out, "    IdentityFile \"/home/a b/%%x/id_ed25519\"\n    ForwardAgent yes\n")
	assert.Contains(t, out, "    UserKnownHostsFile \"/home/a b/%%x/known_hosts\"\n")
	assert.Contains(t, out, "    ProxyCommand hvm --socket '/s %p' dial-guest demo\n",
		"the proxy is escaped by proxyCommand, not again")
}

func TestProxyCommandDoublesPercent(t *testing.T) {
	ep := &endpoint{socket: "/a b/%s/hvmd.sock"}
	assert.Equal(t, `/x/%%h/hvm --socket '/a b/%%s/hvmd.sock' dial-guest demo`, proxyCommand("/x/%h/hvm", ep, "demo"))
}

// oddEnv is sshEnv with a config directory and a socket whose paths hold a
// space and a %: it returns getenv, the hvm config directory and the socket.
func oddEnv(t *testing.T) (getenv func(string) string, cfgDir, sock string) {
	t.Helper()
	getenv, path := remoteEnv(t, nil)
	xdg := filepath.Join(filepath.Dir(filepath.Dir(path)), "a b", "%x")
	sockDir := filepath.Join(t.TempDir(), "s %p")
	require.NoError(t, os.MkdirAll(sockDir, 0o700))
	sock = filepath.Join(sockDir, "hvmd.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	srv := &http.Server{Handler: sshMux(demoWS, testKey, new(int32))}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return xdg
		}
		return getenv(k)
	}, filepath.Join(xdg, "hvm"), sock
}

func TestSSHArgsEscapePaths(t *testing.T) {
	getenv, cfgDir, sock := oddEnv(t)
	fakeSSH(t, "exit0", "")
	rec := recordExec(t)
	hvm, _ := os.Executable()
	code, _, errb := runHVM(getenv, "--socket", sock, "ssh", "demo")
	require.Equal(t, 0, code, errb)
	identity := filepath.Join(cfgDir, "ssh", "default", "id_ed25519")
	known := filepath.Join(cfgDir, "ssh", "known_hosts")
	require.FileExists(t, identity)
	require.FileExists(t, known)
	esc := func(p string) string { return `"` + strings.ReplaceAll(p, "%", "%%") + `"` }
	assert.Equal(t, []string{"ssh",
		"-o", "ProxyCommand=" + strings.ReplaceAll(hvm, "%", "%%") + " --socket '" + strings.ReplaceAll(sock, "%", "%%") + "' dial-guest demo",
		"-o", "HostKeyAlias=demo.default.hvm",
		"-o", "UserKnownHostsFile=" + esc(known),
		"-o", "StrictHostKeyChecking=yes", "-o", "IdentitiesOnly=yes",
		"-o", "IdentityFile=" + esc(identity), "-o", "ForwardAgent=yes",
		"-l", "vscode", "demo.default.hvm"}, rec.argv)
	assert.NotContains(t, rec.argv, "-i", "-i takes no quotes and no %% escape")
}

func TestSSHConfigEscapesPaths(t *testing.T) {
	getenv, cfgDir, sock := oddEnv(t)
	hvm, _ := os.Executable()
	code, out, errb := runHVM(getenv, "--socket", sock, "ssh-config", "demo")
	require.Equal(t, 0, code, errb)
	esc := func(p string) string { return `"` + strings.ReplaceAll(p, "%", "%%") + `"` }
	assert.Contains(t, out, "    ProxyCommand "+strings.ReplaceAll(hvm, "%", "%%")+" --socket '"+strings.ReplaceAll(sock, "%", "%%")+"' dial-guest demo\n")
	assert.Contains(t, out, "    UserKnownHostsFile "+esc(filepath.Join(cfgDir, "ssh", "known_hosts"))+"\n")
	assert.Contains(t, out, "    IdentityFile "+esc(filepath.Join(cfgDir, "ssh", "default", "id_ed25519"))+"\n    ForwardAgent yes\n")
}

func TestWriteKnownHostConcurrent(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := writeKnownHost(dir, fmt.Sprintf("w%d.default.hvm", i), fmt.Sprintf("ssh-ed25519 KEY%d", i))
			assert.NoError(t, err)
		}()
	}
	wg.Wait()
	b, err := os.ReadFile(filepath.Join(dir, "known_hosts"))
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	slices.Sort(lines)
	var want []string
	for i := range 20 {
		want = append(want, fmt.Sprintf("w%d.default.hvm ssh-ed25519 KEY%d", i, i))
	}
	slices.Sort(want)
	assert.Equal(t, want, lines)
	assert.FileExists(t, filepath.Join(dir, "known_hosts.lock"))
}
