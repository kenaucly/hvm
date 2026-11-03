package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/kenaucly/hvm/agent/wire"
)

// commandPath is the PATH every command starts from, which the entries of
// the environment directory may replace.
const commandPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// ExecRunner runs commands with os/exec as the user of the request.
// HVM_WORKSPACE carries Identity's Hostname at each Start when Identity is
// set, else Hostname; EnvFile is the exported secrets' env file, read at
// every Start, "" meaning /run/hvm/env. Its variables reach only a command
// running as root or as a user in the file's group, mirroring the file's
// 0440 mode. EnvDir is the directory of the env and workdir files Setup
// writes, read at every Start, "" meaning /etc/hvm.
type ExecRunner struct {
	Hostname string
	Identity Identifier
	EnvFile  string
	EnvDir   string
}

// Start runs req.Argv as req.User (root when empty, a uid when all digits)
// in the directory workDir picks from req.Dir, a leading ~/ resolved
// against the user's home, the configured workdir and the user's home. Its
// environment is a fixed base, then the entries of EnvDir's env file, then
// the variables of the secrets' env file, none when it does not exist or
// when req.User is neither root nor in the file's group, then the entries
// of req.Env, each value's $NAME expanded against the environment built so
// far, an unknown name giving "", then HVM_HOOK when req.Hook is set, a
// later entry replacing an earlier one of its name in place. A bare argv[0]
// is looked up along the PATH of the base and the env file, before the
// secrets are read, since a secret never names PATH; a PATH in req.Env
// reaches the command but not that lookup. The command runs in a process
// group of its own on pipes or, with req.Pty, in a session of its own on a
// new pty with TERM set last. ctx is not tied to the command: Serve ends it
// with its own SIGTERM, SIGKILL sequence.
func (r ExecRunner) Start(_ context.Context, req wire.ExecRequest) (Process, error) {
	u, err := lookupUser(req.User)
	if err != nil {
		return nil, err
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("user %s: uid %q: %w", u.Username, u.Uid, err)
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("user %s: gid %q: %w", u.Username, u.Gid, err)
	}

	fileEnv, configured := readEnvDir(r.EnvDir)
	dir, err := workDir(resolveHome(req.Dir, u.HomeDir), resolveHome(configured, u.HomeDir), u.HomeDir)
	if err != nil {
		return nil, err
	}
	hostname := r.Hostname
	if r.Identity != nil {
		hostname = r.Identity.Hostname()
	}

	env := []string{
		"PATH=" + commandPath,
		"HOME=" + u.HomeDir,
		"USER=" + u.Username,
		"LANG=C.UTF-8",
		"HVM_WORKSPACE=" + hostname,
	}
	for _, e := range fileEnv {
		env = setEnv(env, e)
	}
	searchPath, _ := getEnv(env, "PATH")
	path, err := findCommand(req.Argv[0], searchPath)
	if err != nil {
		return nil, err
	}
	gs := groups(u)
	secrets, err := readEnvFile(r.EnvFile, uint32(uid), uint32(gid), gs)
	if err != nil {
		return nil, fmt.Errorf("secrets env: %w", err)
	}
	for _, e := range secrets {
		env = setEnv(env, e)
	}
	for _, e := range req.Env {
		k, v, _ := strings.Cut(e, "=")
		v = os.Expand(v, func(name string) string {
			val, _ := getEnv(env, name)
			return val
		})
		env = setEnv(env, k+"="+v)
	}
	if req.Hook != "" {
		env = setEnv(env, "HVM_HOOK="+req.Hook)
	}

	// The command is built from the resolved path, which has a slash, so
	// exec.Command does not search the agent's own PATH; Args keeps argv[0]
	// as the request spelled it.
	cmd := exec.Command(path, req.Argv[1:]...)
	cmd.Args[0] = req.Argv[0]
	cmd.Dir = dir
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{}
	if int(uid) != os.Getuid() || int(gid) != os.Getgid() {
		cmd.SysProcAttr.Credential = &syscall.Credential{
			Uid:    uint32(uid),
			Gid:    uint32(gid),
			Groups: gs,
		}
	}

	if req.Pty {
		term := req.Term
		if term == "" {
			term = "xterm"
		}
		cmd.Env = setEnv(cmd.Env, "TERM="+term)
		return startPty(cmd, int(uid), int(gid), req.Rows, req.Cols)
	}

	cmd.SysProcAttr.Setpgid = true

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &execProcess{cmd: cmd, stdin: stdin, stdout: stdout, stderr: stderr}, nil
}

// readEnvFile returns the variables of the env file at path, /run/hvm/env
// when it is "", for a command running as uid with primary group gid and
// supplementary groups; none when the file does not exist or envFileFor
// says it is not for that command. An entry ParseEnvFile cannot parse is
// left out and logged as a warning naming its line.
func readEnvFile(path string, uid, gid uint32, groups []uint32) ([]string, error) {
	if path == "" {
		path = defaultEnvFile
	}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !envFileFor(info, uid, gid, groups) {
		return nil, nil
	}
	vars, bad, err := ParseEnvFile(f)
	if err != nil {
		return nil, err
	}
	for _, n := range bad {
		slog.Warn("secrets env file", "path", path, "line", n)
	}
	return vars, nil
}

// readEnvDir returns the entries of the env file in dir, /etc/hvm when it
// is "", and the content of its workdir file without one trailing newline;
// a file that does not exist means none. An entry ParseEnvFile cannot parse
// is left out and logged as a warning naming its line, and a file that
// cannot be read is logged and means none, so an exec never fails on them.
func readEnvDir(dir string) (env []string, workdir string) {
	if dir == "" {
		dir = defaultEnvDir
	}
	envPath := filepath.Join(dir, "env")
	if f, err := os.Open(envPath); err == nil {
		vars, bad, err := ParseEnvFile(f)
		f.Close()
		if err != nil {
			slog.Warn("env file", "path", envPath, "err", err)
		}
		for _, n := range bad {
			slog.Warn("env file", "path", envPath, "line", n)
		}
		env = vars
	} else if !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("env file", "path", envPath, "err", err)
	}
	workdirPath := filepath.Join(dir, "workdir")
	if b, err := os.ReadFile(workdirPath); err == nil {
		workdir = strings.TrimSuffix(string(b), "\n")
	} else if !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("workdir file", "path", workdirPath, "err", err)
	}
	return env, workdir
}

// resolveHome returns p with a leading ~/ replaced by home.
func resolveHome(p, home string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		return filepath.Join(home, rest)
	}
	return p
}

// envFileFor reports whether the env file described by info is for a
// command running as uid with primary group gid and supplementary groups:
// always for root, otherwise only when gid or one of groups is the file's
// group, which is what its 0440 mode lets read it.
func envFileFor(info os.FileInfo, uid, gid uint32, groups []uint32) bool {
	if uid == 0 {
		return true
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	if st.Gid == gid {
		return true
	}
	for _, g := range groups {
		if g == st.Gid {
			return true
		}
	}
	return false
}

// lookupUser resolves name, root when it is empty and a uid when it is all
// digits.
func lookupUser(name string) (*user.User, error) {
	if name == "" {
		u, err := user.LookupId("0")
		if err != nil {
			return nil, fmt.Errorf("root user: %w", err)
		}
		return u, nil
	}
	lookup := user.Lookup
	if allDigits(name) {
		lookup = user.LookupId
	}
	u, err := lookup(name)
	if err != nil {
		return nil, fmt.Errorf("unknown user %q", name)
	}
	return u, nil
}

// allDigits reports whether s is non-empty and only ASCII digits.
func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// workDir is dir when set, which must be a directory; otherwise configured
// when set and a directory, a configured one that is not falling back with
// a warning; otherwise home when it is a directory, else "/".
func workDir(dir, configured, home string) (string, error) {
	if dir != "" {
		fi, err := os.Stat(dir)
		if err != nil {
			return "", fmt.Errorf("dir %s: %w", dir, err)
		}
		if !fi.IsDir() {
			return "", fmt.Errorf("dir %s: %w", dir, syscall.ENOTDIR)
		}
		return dir, nil
	}
	if configured != "" {
		fi, err := os.Stat(configured)
		if err == nil && fi.IsDir() {
			return configured, nil
		}
		if err == nil {
			err = syscall.ENOTDIR
		}
		slog.Warn("workdir", "path", configured, "err", err)
	}
	if fi, err := os.Stat(home); err == nil && fi.IsDir() {
		return home, nil
	}
	return "/", nil
}

// findCommand returns argv0 itself when it has a slash, else the first
// executable regular file named argv0 in an absolute directory of path.
func findCommand(argv0, path string) (string, error) {
	if strings.Contains(argv0, "/") {
		return argv0, nil
	}
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue
		}
		p := filepath.Join(dir, argv0)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s: not found in PATH", argv0)
}

// groups returns u's supplementary group ids; none when they cannot be
// listed.
func groups(u *user.User) []uint32 {
	ids, err := u.GroupIds()
	if err != nil {
		return nil
	}
	var gs []uint32
	for _, id := range ids {
		if g, err := strconv.ParseUint(id, 10, 32); err == nil {
			gs = append(gs, uint32(g))
		}
	}
	return gs
}

// execProcess is a command started by ExecRunner.
type execProcess struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.Reader
	stderr io.Reader
}

func (p *execProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *execProcess) Stdout() io.Reader     { return p.stdout }
func (p *execProcess) Stderr() io.Reader     { return p.stderr }

// Resize does nothing: the command has no terminal.
func (p *execProcess) Resize(rows, cols uint16) error { return nil }

// Wait waits for the command and returns its exit status, 128+signal when a
// signal killed it.
func (p *execProcess) Wait() (int, error) {
	return exitCode(p.cmd.Wait())
}

// exitCode turns the result of cmd.Wait into an exit code, 128+signal when
// a signal killed the command; an err that is no exit status is returned.
func exitCode(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok {
			if ws.Signaled() {
				return 128 + int(ws.Signal()), nil
			}
			return ws.ExitStatus(), nil
		}
		return exitErr.ExitCode(), nil
	}
	return -1, err
}

// Signal sends sig to the command's process group; a group that is already
// gone is not an error.
func (p *execProcess) Signal(sig syscall.Signal) error {
	return signalGroup(p.cmd.Process.Pid, sig)
}

// signalGroup sends sig to the process group pgid; a group that is already
// gone is not an error.
func signalGroup(pgid int, sig syscall.Signal) error {
	err := syscall.Kill(-pgid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
