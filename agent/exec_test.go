package agent_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kenaucly/hvm/agent"
	"github.com/kenaucly/hvm/agent/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// self is the user the exec tests run commands as: the test's own user, or
// "" (root) when the test runs as root.
func self(t *testing.T) string {
	t.Helper()
	u, err := user.Current()
	require.NoError(t, err)
	if u.Uid == "0" {
		return ""
	}
	return u.Username
}

// current is the record of the user commands run as.
func current(t *testing.T) *user.User {
	t.Helper()
	u, err := user.Current()
	require.NoError(t, err)
	return u
}

// result is what a finished command produced.
type result struct {
	stdout, stderr string
	code           int
	err            error
}

// collect reads p's outputs to their end, then waits for it, as Serve does.
func collect(t *testing.T, p agent.Process) result {
	t.Helper()
	var (
		wg       sync.WaitGroup
		out, ebs []byte
	)
	wg.Add(2)
	go func() { defer wg.Done(); out, _ = io.ReadAll(p.Stdout()) }()
	go func() { defer wg.Done(); ebs, _ = io.ReadAll(p.Stderr()) }()
	wg.Wait()
	code, err := p.Wait()
	return result{stdout: string(out), stderr: string(ebs), code: code, err: err}
}

// start runs req with an ExecRunner whose env file and environment
// directory do not exist, so the host's own /run/hvm/env and /etc/hvm never
// leak into a test, and kills the command's
// process group when the test ends.
func start(t *testing.T, req wire.ExecRequest) agent.Process {
	t.Helper()
	r := agent.ExecRunner{Hostname: "ws", EnvDir: filepath.Join(t.TempDir(), "hvm"), EnvFile: filepath.Join(t.TempDir(), "env")}
	p, err := r.Start(context.Background(), req)
	require.NoError(t, err)
	// A test that fails before its command ends leaves no child behind.
	t.Cleanup(func() { _ = p.Signal(syscall.SIGKILL) })
	return p
}

func TestExecRunnerExitCodeAndOutput(t *testing.T) {
	p := start(t, wire.ExecRequest{Argv: []string{"sh", "-c", "echo out; echo err >&2; exit 3"}, User: self(t)})
	require.NoError(t, p.Stdin().Close())
	r := collect(t, p)
	require.NoError(t, r.err)
	assert.Equal(t, "out\n", r.stdout)
	assert.Equal(t, "err\n", r.stderr)
	assert.Equal(t, 3, r.code)
}

func TestExecRunnerStdinAndEnv(t *testing.T) {
	u := current(t)
	p := start(t, wire.ExecRequest{
		Argv: []string{"sh", "-c", `cat; echo "$PATH|$HOME|$USER|$LANG|$HVM_WORKSPACE|$PWD"; env`},
		User: self(t),
		Dir:  "/",
	})
	_, err := p.Stdin().Write([]byte("in\n"))
	require.NoError(t, err)
	require.NoError(t, p.Stdin().Close())
	r := collect(t, p)
	require.NoError(t, r.err)
	require.Equal(t, 0, r.code, r.stderr)

	head := "in\n/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin|" + u.HomeDir + "|" + u.Username + "|C.UTF-8|ws|/\n"
	require.True(t, strings.HasPrefix(r.stdout, head), "stdout %q", r.stdout)

	var keys []string
	for _, line := range strings.Split(strings.TrimSuffix(strings.TrimPrefix(r.stdout, head), "\n"), "\n") {
		key, _, _ := strings.Cut(line, "=")
		switch key {
		case "PWD", "OLDPWD", "SHLVL", "_":
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	assert.Equal(t, []string{"HOME", "HVM_WORKSPACE", "LANG", "PATH", "USER"}, keys)
}

func TestExecRunnerExportsEnvFile(t *testing.T) {
	envFile := filepath.Join(t.TempDir(), "env")
	require.NoError(t, os.WriteFile(envFile, []byte(agent.EnvLine("TOKEN", []byte("t"))), 0o400))
	home := current(t).HomeDir
	req := wire.ExecRequest{Argv: []string{"sh", "-c", "echo $TOKEN $HOME"}, User: self(t)}

	p, err := agent.ExecRunner{EnvDir: t.TempDir(), EnvFile: envFile}.Start(context.Background(), req)
	require.NoError(t, err)
	r := collect(t, p)
	require.NoError(t, r.err)
	assert.Equal(t, "t "+home+"\n", r.stdout)

	p, err = agent.ExecRunner{EnvDir: t.TempDir(), EnvFile: filepath.Join(t.TempDir(), "missing")}.Start(context.Background(), req)
	require.NoError(t, err)
	r = collect(t, p)
	require.NoError(t, r.err)
	assert.Equal(t, home+"\n", r.stdout, "a missing env file adds nothing")
}

// TestExecRunnerEnvFileOrder pins where the exported secrets go: after the
// five fixed entries and before TERM.
func TestExecRunnerEnvFileOrder(t *testing.T) {
	needPty(t)
	envFile := filepath.Join(t.TempDir(), "env")
	require.NoError(t, os.WriteFile(envFile, []byte(agent.EnvLine("A", []byte("1"))+agent.EnvLine("B", []byte("2"))), 0o400))
	p, err := agent.ExecRunner{Hostname: "ws", EnvDir: t.TempDir(), EnvFile: envFile}.Start(context.Background(), wire.ExecRequest{
		Argv: []string{"env"},
		User: self(t),
		Pty:  true,
		Term: "vt100",
	})
	require.NoError(t, err)
	out, _ := io.ReadAll(p.Stdout())
	_, _ = p.Wait()
	var keys []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\r\n") {
		key, _, _ := strings.Cut(line, "=")
		keys = append(keys, key)
	}
	assert.Equal(t, []string{"PATH", "HOME", "USER", "LANG", "HVM_WORKSPACE", "A", "B", "TERM"}, keys)
}

// envKeys runs env through r for req and returns the variable names it
// printed, in order, without the ones the shell or env add.
func envKeys(t *testing.T, r agent.ExecRunner, req wire.ExecRequest) []string {
	t.Helper()
	req.Argv, req.User = []string{"env"}, self(t)
	p, err := r.Start(context.Background(), req)
	require.NoError(t, err)
	out, _ := io.ReadAll(p.Stdout())
	_, _ = p.Wait()
	var keys []string
	for _, line := range strings.Split(strings.TrimSpace(strings.ReplaceAll(string(out), "\r\n", "\n")), "\n") {
		key, _, _ := strings.Cut(line, "=")
		keys = append(keys, key)
	}
	return keys
}

// TestExecRunnerHookVariable pins HVM_HOOK: after the env file's variables
// and before TERM, and only when the request names a hook.
func TestExecRunnerHookVariable(t *testing.T) {
	envFile := filepath.Join(t.TempDir(), "env")
	require.NoError(t, os.WriteFile(envFile, []byte(agent.EnvLine("A", []byte("1"))), 0o400))
	r := agent.ExecRunner{Hostname: "ws", EnvDir: t.TempDir(), EnvFile: envFile}

	assert.Equal(t, []string{"PATH", "HOME", "USER", "LANG", "HVM_WORKSPACE", "A", "HVM_HOOK"},
		envKeys(t, r, wire.ExecRequest{Hook: "on_start"}))
	assert.Equal(t, []string{"PATH", "HOME", "USER", "LANG", "HVM_WORKSPACE", "A"},
		envKeys(t, r, wire.ExecRequest{}), "no hook, no variable")

	p, err := r.Start(context.Background(), wire.ExecRequest{Argv: []string{"sh", "-c", "echo $HVM_HOOK"}, User: self(t), Hook: "on_create"})
	require.NoError(t, err)
	res := collect(t, p)
	require.NoError(t, res.err)
	assert.Equal(t, "on_create\n", res.stdout)

	needPty(t)
	assert.Equal(t, []string{"PATH", "HOME", "USER", "LANG", "HVM_WORKSPACE", "A", "HVM_HOOK", "TERM"},
		envKeys(t, r, wire.ExecRequest{Hook: "on_start", Pty: true}))
}

// TestExecRunnerHostnameFromIdentifier pins that HVM_WORKSPACE follows the
// Identifier, so an exec after a rename sees the applied name.
func TestExecRunnerHostnameFromIdentifier(t *testing.T) {
	r := agent.ExecRunner{Hostname: "ws", Identity: &fakeIdentifier{name: "demo2"}, EnvDir: t.TempDir(), EnvFile: filepath.Join(t.TempDir(), "env")}
	p, err := r.Start(context.Background(), wire.ExecRequest{Argv: []string{"sh", "-c", "echo $HVM_WORKSPACE"}, User: self(t)})
	require.NoError(t, err)
	res := collect(t, p)
	require.NoError(t, res.err)
	assert.Equal(t, "demo2\n", res.stdout)
}

func TestExecRunnerBadEnvFile(t *testing.T) {
	_, err := agent.ExecRunner{EnvDir: t.TempDir(), EnvFile: t.TempDir()}.Start(context.Background(), wire.ExecRequest{Argv: []string{"true"}, User: self(t)})
	assert.ErrorContains(t, err, "secrets env: ")
}

func TestExecInjectsGoodLinesAndLogs(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	envFile := filepath.Join(t.TempDir(), "env")
	content := agent.EnvLine("A", []byte("1")) + "garbage\n" + agent.EnvLine("B", []byte("2"))
	require.NoError(t, os.WriteFile(envFile, []byte(content), 0o400))
	p, err := agent.ExecRunner{EnvDir: t.TempDir(), EnvFile: envFile}.Start(context.Background(), wire.ExecRequest{Argv: []string{"sh", "-c", "echo $A $B"}, User: self(t)})
	require.NoError(t, err)
	r := collect(t, p)
	require.NoError(t, r.err)
	assert.Equal(t, "1 2\n", r.stdout, "the good lines are injected")

	assert.Equal(t, 1, strings.Count(logs.String(), "level=WARN"), logs.String())
	assert.Contains(t, logs.String(), `msg="secrets env file" path=`+envFile+" line=2", logs.String())
}

func TestExecRunnerSignalIs128Plus(t *testing.T) {
	p := start(t, wire.ExecRequest{Argv: []string{"sleep", "30"}, User: self(t)})
	require.NoError(t, p.Signal(syscall.SIGTERM))
	r := collect(t, p)
	require.NoError(t, r.err)
	assert.Equal(t, 143, r.code)
}

func TestExecRunnerSignalsTheGroup(t *testing.T) {
	p := start(t, wire.ExecRequest{Argv: []string{"sh", "-c", "sleep 30 & wait"}, User: self(t)})
	// Let sh start its child before the group is killed.
	time.Sleep(100 * time.Millisecond)
	require.NoError(t, p.Signal(syscall.SIGKILL))

	done := make(chan result, 1)
	go func() { done <- collect(t, p) }()
	select {
	case r := <-done:
		require.NoError(t, r.err)
		assert.Equal(t, 137, r.code)
	case <-time.After(2 * time.Second):
		t.Fatal("the command did not end within 2s of a group SIGKILL")
	}
	// The group is gone: signalling it again is not an error.
	assert.NoError(t, p.Signal(syscall.SIGKILL))
}

func TestExecRunnerWaitClosesPipesHeldByEscapedChild(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid not found:", err)
	}
	p := start(t, wire.ExecRequest{Argv: []string{"sh", "-c", "setsid sleep 5 & echo started; wait"}, User: self(t)})
	buf := make([]byte, len("started\n"))
	_, err := io.ReadFull(p.Stdout(), buf)
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond) // let setsid move the child out of the group
	require.NoError(t, p.Signal(syscall.SIGKILL))
	code, err := p.Wait()
	require.NoError(t, err)
	assert.Equal(t, 137, code)
	done := make(chan error, 1)
	go func() { _, err := p.Stdout().Read(make([]byte, 1)); done <- err }()
	select {
	case err := <-done:
		assert.Error(t, err, "the read ended although the escaped sleep still holds the pipe")
	case <-time.After(2 * time.Second):
		t.Fatal("Stdout read did not end within 2s of Wait")
	}
}

func TestExecRunnerUnknownUser(t *testing.T) {
	_, err := agent.ExecRunner{EnvDir: t.TempDir()}.Start(context.Background(), wire.ExecRequest{Argv: []string{"id"}, User: "no-such-user-hvm"})
	assert.EqualError(t, err, `unknown user "no-such-user-hvm"`)
}

func TestExecRunnerNumericUser(t *testing.T) {
	u := current(t)
	p := start(t, wire.ExecRequest{Argv: []string{"id", "-u"}, User: u.Uid})
	r := collect(t, p)
	assert.Equal(t, u.Uid+"\n", r.stdout)
	_, err := agent.ExecRunner{EnvDir: t.TempDir()}.Start(context.Background(), wire.ExecRequest{Argv: []string{"id"}, User: "4000000000"})
	assert.EqualError(t, err, `unknown user "4000000000"`)
}

func TestExecRunnerMissingDir(t *testing.T) {
	_, err := agent.ExecRunner{EnvDir: t.TempDir()}.Start(context.Background(), wire.ExecRequest{
		Argv: []string{"pwd"}, User: self(t), Dir: filepath.Join(t.TempDir(), "nope"),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no such file")
}

func TestExecRunnerDirNotADirectory(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o644))

	_, err := agent.ExecRunner{EnvDir: t.TempDir()}.Start(context.Background(), wire.ExecRequest{Argv: []string{"pwd"}, User: self(t), Dir: file})
	assert.EqualError(t, err, "dir "+file+": not a directory")
}

func TestExecRunnerNotFound(t *testing.T) {
	_, err := agent.ExecRunner{EnvDir: t.TempDir()}.Start(context.Background(), wire.ExecRequest{Argv: []string{"definitely-not-a-command"}, User: self(t)})
	assert.EqualError(t, err, "definitely-not-a-command: not found in PATH")
}

func TestExecRunnerDefaultDirIsHomeThenRoot(t *testing.T) {
	want := current(t).HomeDir
	if fi, err := os.Stat(want); err != nil || !fi.IsDir() {
		want = "/"
	}
	p := start(t, wire.ExecRequest{Argv: []string{"pwd"}, User: self(t)})
	r := collect(t, p)
	require.NoError(t, r.err)
	assert.Equal(t, want+"\n", r.stdout)
}

func TestExecRunnerIgnoresTheAgentsPath(t *testing.T) {
	t.Setenv("PATH", "/nonexistent")
	p := start(t, wire.ExecRequest{Argv: []string{"sh", "-c", "echo $0"}, User: self(t)})
	r := collect(t, p)
	require.NoError(t, r.err)
	assert.Equal(t, "sh\n", r.stdout, "argv[0] stays as the request spelled it")
}

// envDir returns a directory holding an env file of entries, NAME=value
// each, when there are any, and a workdir file of workdir when it is set,
// as OSEnvironment writes them.
func envDir(t *testing.T, workdir string, entries ...string) string {
	t.Helper()
	dir := t.TempDir()
	if len(entries) > 0 {
		var b strings.Builder
		for _, e := range entries {
			name, value, _ := strings.Cut(e, "=")
			b.WriteString(agent.EnvLine(name, []byte(value)))
		}
		require.NoError(t, os.WriteFile(filepath.Join(dir, "env"), []byte(b.String()), 0o644))
	}
	if workdir != "" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "workdir"), []byte(workdir+"\n"), 0o644))
	}
	return dir
}

// run starts req as self(t) through r and returns what it printed.
func run(t *testing.T, r agent.ExecRunner, req wire.ExecRequest) result {
	t.Helper()
	req.User = self(t)
	p, err := r.Start(context.Background(), req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Signal(syscall.SIGKILL) })
	res := collect(t, p)
	require.NoError(t, res.err)
	require.Equal(t, 0, res.code, res.stderr)
	return res
}

// homeOrRoot is the directory a command runs in when nothing is
// configured: the user's home when it is a directory, else /.
func homeOrRoot(t *testing.T) string {
	t.Helper()
	home := current(t).HomeDir
	if fi, err := os.Stat(home); err != nil || !fi.IsDir() {
		return "/"
	}
	return home
}

func TestExecRunnerUsesEnvDir(t *testing.T) {
	missingSecrets := filepath.Join(t.TempDir(), "env")

	// Review Focus 2: a bare argv0 is looked up along the file's PATH,
	// which replaces the agent's, and a slashed one is taken as it is.
	bin := filepath.Join(t.TempDir(), "bin")
	require.NoError(t, os.Mkdir(bin, 0o755))
	hello := filepath.Join(bin, "hello")
	require.NoError(t, os.WriteFile(hello, []byte("#!/bin/sh\necho hello $FOO\n"), 0o755))
	r := agent.ExecRunner{Hostname: "ws", EnvDir: envDir(t, "", "PATH="+bin, "FOO=bar"), EnvFile: missingSecrets}
	assert.Equal(t, "hello bar\n", run(t, r, wire.ExecRequest{Argv: []string{"hello"}}).stdout)
	_, err := r.Start(context.Background(), wire.ExecRequest{Argv: []string{"sh"}, User: self(t)})
	assert.EqualError(t, err, "sh: not found in PATH", "the file's PATH replaces the agent's")
	r.EnvDir = envDir(t, "", "PATH="+t.TempDir())
	assert.Equal(t, "hello\n", run(t, r, wire.ExecRequest{Argv: []string{hello}}).stdout)

	// The configured workdir.
	work := t.TempDir()
	r = agent.ExecRunner{Hostname: "ws", EnvDir: envDir(t, work), EnvFile: missingSecrets}
	assert.Equal(t, work+"\n", run(t, r, wire.ExecRequest{Argv: []string{"sh", "-c", "pwd"}}).stdout)

	// The request's Dir wins over it, and a missing Dir is still an error.
	other := t.TempDir()
	assert.Equal(t, other+"\n", run(t, r, wire.ExecRequest{Argv: []string{"sh", "-c", "pwd"}, Dir: other}).stdout)
	missing := filepath.Join(t.TempDir(), "nope")
	_, err = r.Start(context.Background(), wire.ExecRequest{Argv: []string{"pwd"}, User: self(t), Dir: missing})
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "dir "+missing+": "), err.Error())

	// A configured workdir that does not exist falls back to the home with
	// one warning.
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	r.EnvDir = envDir(t, missing)
	assert.Equal(t, homeOrRoot(t)+"\n", run(t, r, wire.ExecRequest{Argv: []string{"sh", "-c", "pwd"}}).stdout)
	assert.Equal(t, 1, strings.Count(logs.String(), "level=WARN"), logs.String())
	assert.Contains(t, logs.String(), "msg=workdir path="+missing+" ", logs.String())

	// The order: the base, the file's entries, a file entry replacing a
	// base one in place, the exported secrets, a secret replacing a file
	// entry in place, then HVM_HOOK.
	secrets := filepath.Join(t.TempDir(), "env")
	require.NoError(t, os.WriteFile(secrets, []byte(agent.EnvLine("FOO", []byte("secret"))+agent.EnvLine("TOKEN", []byte("t"))), 0o400))
	r = agent.ExecRunner{Hostname: "ws", EnvDir: envDir(t, "", "LANG=en_GB.UTF-8", "BAR=1", "FOO=bar"), EnvFile: secrets}
	assert.Equal(t, []string{"PATH", "HOME", "USER", "LANG", "HVM_WORKSPACE", "BAR", "FOO", "TOKEN", "HVM_HOOK"},
		envKeys(t, r, wire.ExecRequest{Hook: "on_data_create"}))
	assert.Equal(t, "secret en_GB.UTF-8 on_data_create\n",
		run(t, r, wire.ExecRequest{Argv: []string{"sh", "-c", "echo $FOO $LANG $HVM_HOOK"}, Hook: "on_data_create"}).stdout)

	// A missing EnvDir is as before.
	r = agent.ExecRunner{Hostname: "ws", EnvDir: filepath.Join(t.TempDir(), "missing"), EnvFile: missingSecrets}
	assert.Equal(t, []string{"PATH", "HOME", "USER", "LANG", "HVM_WORKSPACE"}, envKeys(t, r, wire.ExecRequest{}))
	assert.Equal(t, homeOrRoot(t)+"\n", run(t, r, wire.ExecRequest{Argv: []string{"sh", "-c", "pwd"}}).stdout)
}

// TestExecRunnerRequestEnvOrder pins the request's env: after the exported
// secrets and before HVM_HOOK, an entry replacing one of its name in place,
// each value expanded against the environment built so far, earlier request
// entries included, an unknown name giving "".
func TestExecRunnerRequestEnvOrder(t *testing.T) {
	envPath, err := exec.LookPath("env")
	require.NoError(t, err)
	bin := t.TempDir()
	require.NoError(t, os.Symlink(envPath, filepath.Join(bin, "env")))
	secrets := filepath.Join(t.TempDir(), "env")
	require.NoError(t, os.WriteFile(secrets, []byte(agent.EnvLine("A", []byte("secret"))+agent.EnvLine("S", []byte("1"))), 0o400))
	r := agent.ExecRunner{Hostname: "ws", EnvDir: envDir(t, "", "A=file", "PATH="+bin), EnvFile: secrets}

	out := run(t, r, wire.ExecRequest{
		Argv: []string{"env"},
		Env:  []string{"A=request", "PATH=$HOME/.local/bin:$PATH", "B=$A-$S-$C", "HVM_HOOK=x"},
		Hook: "on_start",
	}).stdout
	var keys []string
	vars := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		k, v, _ := strings.Cut(line, "=")
		keys = append(keys, k)
		vars[k] = v
	}
	assert.Equal(t, []string{"PATH", "HOME", "USER", "LANG", "HVM_WORKSPACE", "A", "S", "B", "HVM_HOOK"}, keys)
	assert.Equal(t, "request", vars["A"])
	assert.Equal(t, current(t).HomeDir+"/.local/bin:"+bin, vars["PATH"])
	assert.Equal(t, "request-1-", vars["B"])
	assert.Equal(t, "on_start", vars["HVM_HOOK"], "HVM_HOOK comes after the request's entries")
}

// TestExecRunnerRequestPathFindsCommand pins a bare argv[0] looked up along
// the PATH the request's env makes, found only in the directory it adds.
func TestExecRunnerRequestPathFindsCommand(t *testing.T) {
	// A script rather than a symlink to env: a multicall coreutils, as
	// Ubuntu 26 ships, refuses to run under a name that is not its own. The
	// script names env by its path, since the command's PATH is the file's.
	envPath, err := exec.LookPath("env")
	require.NoError(t, err)
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "hvmenv"), []byte("#!/bin/sh\nexec "+envPath+" \"$@\"\n"), 0o755))
	r := agent.ExecRunner{Hostname: "ws", EnvDir: envDir(t, "", "PATH="+t.TempDir()), EnvFile: filepath.Join(t.TempDir(), "env")}

	_, err = r.Start(context.Background(), wire.ExecRequest{Argv: []string{"hvmenv"}, User: self(t)})
	assert.EqualError(t, err, "hvmenv: not found in PATH", "not found without the request's PATH")
	out := run(t, r, wire.ExecRequest{Argv: []string{"hvmenv"}, Env: []string{"PATH=" + bin + ":$PATH"}}).stdout
	assert.Contains(t, out, "PATH="+bin+":")
}

// TestExecRunnerDirTilde pins a request Dir starting with ~/ resolved
// against the user's home, a missing one staying an error.
func TestExecRunnerDirTilde(t *testing.T) {
	home := current(t).HomeDir
	if fi, err := os.Stat(home); err != nil || !fi.IsDir() {
		t.Skip("the user's home is not a directory")
	}
	r := agent.ExecRunner{Hostname: "ws", EnvDir: t.TempDir(), EnvFile: filepath.Join(t.TempDir(), "env")}
	assert.Equal(t, home+"\n", run(t, r, wire.ExecRequest{Argv: []string{"pwd"}, Dir: "~/"}).stdout)

	// A ~/ path relative to the home that lands under the test's temp
	// directory, since resolveHome joins and cleans the ..
	work := t.TempDir()
	rel, err := filepath.Rel(home, work)
	require.NoError(t, err)
	assert.Equal(t, work+"\n", run(t, r, wire.ExecRequest{Argv: []string{"pwd"}, Dir: "~/" + rel}).stdout)

	rel, err = filepath.Rel(home, filepath.Join(t.TempDir(), "nope"))
	require.NoError(t, err)
	_, err = r.Start(context.Background(), wire.ExecRequest{Argv: []string{"pwd"}, User: self(t), Dir: "~/" + rel})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dir ")
	assert.Contains(t, err.Error(), "no such file")
}
