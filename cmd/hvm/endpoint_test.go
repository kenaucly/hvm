package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMain runs the test binary as the fake ssh when HVM_FAKE_SSH is set, and
// the tests otherwise.
func TestMain(m *testing.M) {
	if mode := os.Getenv("HVM_FAKE_SSH"); mode != "" {
		os.Exit(fakeSSHMain(mode))
	}
	os.Exit(m.Run())
}

// fakeSSHMain is the fake ssh: mode "relay" runs the remote command line ssh
// was given, `hvm dial-stdio --socket PATH` after `-- HOST`, as sshd would,
// with PATH (quoted for the remote shell) replaced by $HVM_FAKE_SOCKET; a
// command line without --socket fails rather than reach dial-stdio's default
// socket, a real hvmd. Mode "exitN" exits with status N.
func fakeSSHMain(mode string) int {
	if mode == "relay" {
		args := os.Args[1:]
		i := slices.Index(args, "--")
		if i < 0 || len(args) < i+3 || args[i+2] != "hvm" {
			fmt.Fprintf(os.Stderr, "fake ssh: no remote hvm command in %q\n", args)
			return 2
		}
		remote := slices.Clone(args[i+3:])
		j := slices.Index(remote, "--socket")
		if j < 0 || j+1 >= len(remote) {
			fmt.Fprintf(os.Stderr, "fake ssh: no --socket in %q\n", args)
			return 2
		}
		remote[j+1] = os.Getenv("HVM_FAKE_SOCKET")
		return run(context.Background(), remote, os.Stdout, os.Stderr, os.Getenv)
	}
	if n, ok := strings.CutPrefix(mode, "exit"); ok {
		if code, err := strconv.Atoi(n); err == nil {
			return code
		}
	}
	fmt.Fprintf(os.Stderr, "fake ssh: unknown mode %q\n", mode)
	return 2
}

// fakeSSH puts an ssh first on PATH, until t ends, that runs this test binary
// as the fake ssh in mode, relaying to socket in mode "relay".
func fakeSSH(t *testing.T, mode, socket string) {
	t.Helper()
	bin, err := os.Executable()
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\nexec \"$HVM_TEST_BIN\" \"$@\"\n"), 0o700))
	t.Setenv("HVM_TEST_BIN", bin)
	t.Setenv("HVM_FAKE_SSH", mode)
	t.Setenv("HVM_FAKE_SOCKET", socket)
	// Under -race a fake that ran goroutines sleeps a second before exiting,
	// which Close would end with SIGKILL.
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// noSSH empties PATH until t ends, so a remote endpoint cannot start ssh.
func noSSH(t *testing.T) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
}

// remoteEnv returns a getenv whose XDG_CONFIG_HOME is a fresh temporary
// directory, whose HVM_CONTEXT and HVM_SOCKET are read from vars (which the
// test may change between runs) and which passes HOME and PATH through to
// os.Getenv; and the contexts file it implies. Until t ends, defaultSocket is
// an absent path, so no command reaches an hvmd running on this machine.
func remoteEnv(t *testing.T, vars map[string]string) (getenv func(string) string, path string) {
	t.Helper()
	dir := t.TempDir()
	orig := defaultSocket
	defaultSocket = filepath.Join(dir, "absent.sock")
	t.Cleanup(func() { defaultSocket = orig })
	getenv = func(k string) string {
		switch k {
		case "XDG_CONFIG_HOME":
			return dir
		case "HVM_CONTEXT", "HVM_SOCKET":
			return vars[k]
		case "HOME", "PATH":
			return os.Getenv(k)
		}
		return ""
	}
	return getenv, filepath.Join(dir, "hvm", "contexts.yaml")
}

// writeContexts writes the contexts file at path with one context, box at
// ssh://me@localhost, and current as the current context.
func writeContexts(t *testing.T, path, current string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("current: "+current+"\n"+
		"contexts:\n  box:\n    ssh: ssh://me@localhost\n    socket: /run/hvm/hvmd.sock\n"), 0o600))
}

// emptyLsStub starts a stub hvmd that lists no workspaces and returns its
// socket.
func emptyLsStub(t *testing.T) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("[]"))
	})
	return stubServer(t, mux)
}

// emptyTable is what ls prints for no workspaces, through a context when
// remote.
func emptyTable(t *testing.T, remote bool) string {
	t.Helper()
	var b bytes.Buffer
	require.NoError(t, writeTable(&b, nil, remote || getuid() == 0))
	return b.String()
}

// runHVM runs hvm with args and getenv and returns the exit status, stdout
// and stderr.
func runHVM(getenv func(string) string, args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(ctx, args, &out, &errb, getenv)
	return code, out.String(), errb.String()
}

func TestLsThroughContext(t *testing.T) {
	fakeSSH(t, "relay", emptyLsStub(t))
	vars := map[string]string{}
	getenv, path := remoteEnv(t, vars)
	want := emptyTable(t, true)

	writeContexts(t, path, "box")
	code, out, errb := runHVM(getenv, "ls")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, want, out)
	assert.Empty(t, errb)

	writeContexts(t, path, "default")
	code, out, errb = runHVM(getenv, "--context", "box", "ls")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, want, out)
	assert.Empty(t, errb)

	vars["HVM_CONTEXT"] = "box"
	code, out, errb = runHVM(getenv, "ls")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, want, out)
	assert.Empty(t, errb)
}

func TestSelectionPrecedence(t *testing.T) {
	noSSH(t)
	stub := emptyLsStub(t)
	vars := map[string]string{}
	getenv, path := remoteEnv(t, vars)
	writeContexts(t, path, "box")
	want := emptyTable(t, false)

	// A socket means the local daemon, whatever the current context.
	code, out, errb := runHVM(getenv, "--socket", stub, "ls")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, want, out)

	vars["HVM_SOCKET"] = stub
	code, out, errb = runHVM(getenv, "ls")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, want, out)

	// A socket and a context together, both flags or both variables.
	for _, tc := range []struct {
		args []string
		vars map[string]string
	}{
		{[]string{"--socket", stub, "--context", "box", "ls"}, nil},
		{[]string{"--socket", stub, "--context", "box", "ls"}, map[string]string{"HVM_SOCKET": stub, "HVM_CONTEXT": "box"}},
		{[]string{"ls"}, map[string]string{"HVM_SOCKET": stub, "HVM_CONTEXT": "box"}},
	} {
		clear(vars)
		for k, v := range tc.vars {
			vars[k] = v
		}
		code, out, errb := runHVM(getenv, tc.args...)
		assert.Equal(t, 2, code, "%q %v", tc.args, tc.vars)
		assert.Equal(t, "hvm: --socket and --context are exclusive\n"+usage, errb, "%q %v", tc.args, tc.vars)
		assert.Empty(t, out, "%q %v", tc.args, tc.vars)
	}

	// The default context is the local daemon at defaultSocket.
	orig := defaultSocket
	defaultSocket = stub
	t.Cleanup(func() { defaultSocket = orig })
	clear(vars)
	vars["HVM_CONTEXT"] = "default"
	code, out, errb = runHVM(getenv, "ls")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, want, out)

	clear(vars)
	code, out, errb = runHVM(getenv, "--context", "default", "ls")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, want, out)
}

// A flag beats the other flag's variable, so a ProxyCommand pinned with
// --context or --socket survives an exported $HVM_SOCKET or $HVM_CONTEXT.
func TestFlagBeatsOtherVariable(t *testing.T) {
	noSSH(t)
	stub := emptyLsStub(t)
	vars := map[string]string{}
	getenv, path := remoteEnv(t, vars)
	writeContexts(t, path, "box")
	want := emptyTable(t, false)

	// --socket with $HVM_CONTEXT naming a remote context: the socket wins,
	// so nothing tries ssh, which noSSH would fail.
	vars["HVM_CONTEXT"] = "box"
	code, out, errb := runHVM(getenv, "--socket", stub, "ls")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, want, out)

	// --context default with $HVM_SOCKET naming an absent socket: the
	// context wins and reaches defaultSocket.
	orig := defaultSocket
	defaultSocket = stub
	t.Cleanup(func() { defaultSocket = orig })
	clear(vars)
	vars["HVM_SOCKET"] = filepath.Join(t.TempDir(), "absent.sock")
	code, out, errb = runHVM(getenv, "--context", "default", "ls")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, want, out)

	ep, err := resolve("", "default", getenv, io.Discard, io.Discard)
	require.NoError(t, err)
	assert.Empty(t, ep.socket, "the ProxyCommand pins --context default, not the variable's socket")
	ep, err = resolve(stub, "", func(k string) string {
		if k == "HVM_CONTEXT" {
			return "box"
		}
		return getenv(k)
	}, io.Discard, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, stub, ep.socket)
	assert.Equal(t, "default", ep.name)
}

func TestDanglingCurrentContextFails(t *testing.T) {
	noSSH(t)
	getenv, path := remoteEnv(t, nil)
	writeContexts(t, path, "gone")

	code, out, errb := runHVM(getenv, "ls")
	assert.Equal(t, 1, code)
	assert.Equal(t, "hvm: unknown context \"gone\"\n", errb)
	assert.Empty(t, out)

	code, out, errb = runHVM(getenv, "--context", "nope", "ls")
	assert.Equal(t, 1, code)
	assert.Equal(t, "hvm: unknown context \"nope\"\n", errb)
	assert.Empty(t, out)
}

func TestConnectMessages(t *testing.T) {
	for mode, want := range map[string]string{
		"exit255": "hvm: connect to localhost: ssh exited with status 255\n",
		"exit127": "hvm: hvm is not installed on localhost\n",
		"exit1":   "hvm: connect to localhost: ssh exited with status 1\n",
	} {
		t.Run(mode, func(t *testing.T) {
			fakeSSH(t, mode, "")
			getenv, path := remoteEnv(t, nil)
			writeContexts(t, path, "box")
			code, out, errb := runHVM(getenv, "ls")
			assert.Equal(t, 1, code)
			assert.Equal(t, want, errb)
			assert.Empty(t, out)
		})
	}
}

// exec through an ssh that fails before the stream starts exits 1 with the
// ssh mapping, not 125.
func TestExecConnectMessages(t *testing.T) {
	for mode, want := range map[string]string{
		"exit127": "hvm: hvm is not installed on localhost\n",
		"exit255": "hvm: connect to localhost: ssh exited with status 255\n",
	} {
		t.Run(mode, func(t *testing.T) {
			fakeStdin(t, strings.NewReader(""), true)
			fakeSSH(t, mode, "")
			getenv, path := remoteEnv(t, nil)
			writeContexts(t, path, "box")
			code, out, errb := runHVM(getenv, "exec", "demo", "--", "id")
			assert.Equal(t, 1, code)
			assert.Equal(t, want, errb)
			assert.Empty(t, out)
		})
	}
}

// A stream that ends without Exit through the tunnel exits 125: exec's own
// status wins over the ssh mapping.
func TestExecThroughTunnelLostConnection(t *testing.T) {
	fakeStdin(t, strings.NewReader(""), true)
	sock := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
		assert.NoError(t, wire.NewEncoder(conn).Write(wire.Frame{Type: wire.TypeStdout, Payload: []byte("partial\n")}))
	})
	fakeSSH(t, "relay", sock)
	getenv, path := remoteEnv(t, nil)
	writeContexts(t, path, "box")

	code, out, errb := runHVM(getenv, "exec", "demo", "--", "id")
	assert.Equal(t, 125, code)
	assert.Equal(t, "hvm: connection to guest lost\n", errb)
	assert.Equal(t, "partial\n", out)
}

// Through a context the OWNER column is always shown: the local uid says
// nothing about the user the context logs in as.
func TestLsThroughContextShowsOwner(t *testing.T) {
	fakeUID(t, 1000) // not root, so the context is why OWNER shows
	fakeSSH(t, "relay", stubServer(t, lsMux()))
	getenv, path := remoteEnv(t, nil)
	writeContexts(t, path, "box")

	code, out, errb := runHVM(getenv, "ls")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, lsWithOwner, out)
	assert.Empty(t, errb)
}

// TestExecInterruptAfterLostStreamExits130 is Ctrl-C through a context:
// the interrupt reaches ssh too, which may exit, ending the stream, before
// hvm's own signal handling cancels ctx. The interrupt still wins.
func TestExecInterruptAfterLostStreamExits130(t *testing.T) {
	fakeStdin(t, strings.NewReader(""), true)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sock := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
		readStdin(t, wire.NewDecoder(conn))
		conn.Close()
		time.AfterFunc(50*time.Millisecond, cancel)
	})
	fakeSSH(t, "relay", sock)
	getenv, path := remoteEnv(t, nil)
	writeContexts(t, path, "box")

	var out, errb bytes.Buffer
	assert.Equal(t, 130, run(cctx, []string{"exec", "demo", "--", "sleep", "60"}, &out, &errb, getenv))
	assert.Empty(t, errb.String())
	assert.Empty(t, out.String())
}

// With -t Ctrl-C reaches the guest as a byte and never ends ssh, so a lost
// stream through a context is reported without the interrupt grace.
func TestExecTTYSkipsGrace(t *testing.T) {
	longGrace(t)
	fakeTerm(t, &fakeTerminal{isTerminal: true})
	fakeStdin(t, strings.NewReader(""), true)
	closed := make(chan time.Time, 1)
	sock := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
		closed <- time.Now()
		conn.Close()
	})
	fakeSSH(t, "relay", sock)
	getenv, path := remoteEnv(t, nil)
	writeContexts(t, path, "box")

	code, out, errb := runHVM(getenv, "exec", "-t", "demo", "--", "sh")
	returned := time.Now()
	assert.Equal(t, 125, code)
	assert.Equal(t, "hvm: connection to guest lost\n", errb)
	assert.Empty(t, out)
	select {
	case c := <-closed:
		assert.Less(t, returned.Sub(c), 2*time.Second, "no %v grace", interruptGrace)
	case <-time.After(time.Second):
		t.Fatal("the stub never ran")
	}
}

// TestLogsInterruptAfterLostStreamExits0 is Ctrl-C on logs -f through a
// context: the interrupt reaches ssh too, which may exit, ending the stream,
// before hvm's own signal handling cancels ctx. The interrupt still wins.
func TestLogsInterruptAfterLostStreamExits0(t *testing.T) {
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/workspaces/{name}/logs", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("login: \n"))
		w.(http.Flusher).Flush()
		time.AfterFunc(50*time.Millisecond, cancel)
		panic(http.ErrAbortHandler) // closes the connection mid-response
	})
	fakeSSH(t, "relay", stubServer(t, mux))
	getenv, path := remoteEnv(t, nil)
	writeContexts(t, path, "box")

	var out, errb bytes.Buffer
	assert.Equal(t, 0, run(cctx, []string{"logs", "-f", "demo"}, &out, &errb, getenv))
	assert.Empty(t, errb.String())
	assert.Equal(t, "login: \n", out.String())
}

func TestContextsFileErrorOnlyWithoutSocket(t *testing.T) {
	noSSH(t)
	getenv, path := remoteEnv(t, nil)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("current: [\n"), 0o600))

	code, out, errb := runHVM(getenv, "ls")
	assert.Equal(t, 1, code)
	assert.True(t, strings.HasPrefix(errb, "hvm: contexts file "+path+": "), errb)
	assert.Empty(t, out)

	code, out, errb = runHVM(getenv, "--socket", emptyLsStub(t), "ls")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, emptyTable(t, false), out)
}

// hvm context runs before endpoint selection: it works with a bad
// $HVM_CONTEXT, and with a socket and a context both given.
func TestContextCommandSkipsSelection(t *testing.T) {
	noSSH(t)
	vars := map[string]string{"HVM_CONTEXT": "nope", "HVM_SOCKET": "/absent.sock"}
	getenv, path := remoteEnv(t, vars)
	writeContexts(t, path, "default")

	code, out, errb := runHVM(getenv, "--context", "gone", "context", "use", "box")
	require.Equal(t, 0, code, errb)
	assert.Empty(t, out)
	assert.Empty(t, errb)
	code, out, errb = runHVM(getenv, "context", "ls")
	require.Equal(t, 0, code, errb)
	assert.Contains(t, out, "box*")
}

func TestResolveCarriesContextUser(t *testing.T) {
	getenv, path := remoteEnv(t, map[string]string{})
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("contexts:\n  default:\n    user: dev\n  box:\n    ssh: ssh://me@localhost\n    user: me\n"), 0o600))
	ep, err := resolve("", "box", getenv, io.Discard, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "box", ep.name)
	assert.Equal(t, "me", ep.user)
	assert.Empty(t, ep.socket)
	ep, err = resolve("", "", getenv, io.Discard, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "default", ep.name)
	assert.Equal(t, "dev", ep.user, "the default entry's user applies to the local daemon")
	ep, err = resolve("/tmp/x.sock", "", getenv, io.Discard, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "/tmp/x.sock", ep.socket)
	assert.Equal(t, "default", ep.name)
	assert.Empty(t, ep.user, "a socket never reads the file")
	require.NoError(t, os.WriteFile(path, []byte("contexts:\n  default:\n    ssh: ssh://nope\n"), 0o600))
	ep, err = resolve("", "default", getenv, io.Discard, io.Discard)
	require.NoError(t, err, "--context default survives a broken file")
	assert.Empty(t, ep.user)
}

func TestRelativeSocketIsPinnedAbsolute(t *testing.T) {
	vars := map[string]string{}
	getenv, _, sock := sshEnv(t, demoWS, testKey, new(int32), vars)
	fakeSSH(t, "exit0", "")
	t.Chdir(filepath.Dir(sock))
	want := " --socket " + sock + " dial-guest demo\n"

	code, out, errb := runHVM(getenv, "--socket", filepath.Base(sock), "ssh-config", "demo")
	require.Equal(t, 0, code, errb)
	assert.Contains(t, out, want)

	vars["HVM_SOCKET"] = filepath.Base(sock)
	code, out, errb = runHVM(getenv, "ssh-config", "demo")
	require.Equal(t, 0, code, errb)
	assert.Contains(t, out, want)
}

func TestUnknownContextFieldsWarn(t *testing.T) {
	getenv, path := remoteEnv(t, nil)
	defaultSocket = emptyLsStub(t)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("theme: dark\n"+
		"contexts:\n  box:\n    ssh: ssh://me@localhost\n    color: red\n"), 0o600))
	code, out, errb := runHVM(getenv, "ls")
	require.Equal(t, 0, code, errb)
	assert.Equal(t, emptyTable(t, false), out)
	assert.Equal(t, "hvm: contexts file "+path+": ignoring unknown fields: contexts.box.color, theme\n", errb)

	code, out, errb = runHVM(getenv, "context", "ls")
	require.Equal(t, 0, code, errb)
	assert.Contains(t, out, "box")
	assert.Equal(t, "hvm: contexts file "+path+": ignoring unknown fields: contexts.box.color, theme\n", errb)

	code, _, errb = runHVM(getenv, "context", "use", "box")
	assert.Equal(t, 1, code)
	assert.Equal(t, "hvm: contexts file "+path+": fields this hvm does not know: contexts.box.color, theme; upgrade hvm to change contexts\n", errb)
}
