package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/buildctx"
	"github.com/kenaucly/hvm/client"
	"github.com/kenaucly/hvm/spec"
)

// parseArgs parses args with fs, accepting flags before, between and after
// the positional arguments, and returns the positional ones; want is how many
// there must be, any number when negative. On a mismatch or a parse error it
// prints the usage to stderr and returns errUsage.
func parseArgs(fs *flag.FlagSet, args []string, want int, stderr io.Writer) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, errUsage // fs has printed the error and the usage
		}
		rest := fs.Args()
		if len(rest) == 0 {
			break
		}
		if n := len(args) - len(rest); n > 0 && args[n-1] == "--" {
			pos = append(pos, rest...)
			break
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
	if want >= 0 && len(pos) != want {
		fmt.Fprint(stderr, usage)
		return nil, errUsage
	}
	return pos, nil
}

// create builds and registers the workspace of the hvm.yaml named by -f, or
// in the current directory, under the name --name gives when it is given,
// with its secrets resolved on this machine, streaming the build output to
// stdout.
func create(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	w, err := buildFromSpec(ctx, ep, newFlagSet("create", stderr), args, stdout, stderr, ep.client.Create)
	if err != nil {
		return err
	}
	printDone(stdout, "created", w)
	return nil
}

// rebuild rebuilds the stopped workspace of the hvm.yaml named by -f, the
// one --name gives when it is given, from a fresh build, keeping its data
// disk unless --drop-data is given and replacing its secrets with those
// resolved on this machine, and streams the build output to stdout.
func rebuild(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("rebuild", stderr)
	dropData := fs.Bool("drop-data", false, "lose the data disk when the YAML no longer declares it")
	w, err := buildFromSpec(ctx, ep, fs, args, stdout, stderr, func(ctx context.Context, cs api.CreateSpec, buildCtx io.Reader, log io.Writer) (api.Workspace, error) {
		return ep.client.Rebuild(ctx, cs.Name, cs, buildCtx, log, *dropData)
	})
	if err != nil {
		return err
	}
	printDone(stdout, "rebuilt", w)
	return nil
}

// buildCall is a create or rebuild client call: it sends cs and the packed
// build context buildCtx, streaming the build output to log.
type buildCall func(ctx context.Context, cs api.CreateSpec, buildCtx io.Reader, log io.Writer) (api.Workspace, error)

// printDone prints a build or resize command's completion line for w, as
// "VERB NAME (ID)".
func printDone(stdout io.Writer, verb string, w api.Workspace) {
	fmt.Fprintf(stdout, "%s %s (%s)\n", verb, w.Name, w.ID)
}

// buildFromSpec parses the -f, --secrets and --name flags from args with
// fs, which may hold flags of its own, loads the hvm.yaml -f names, under
// the name --name gives when it is given, resolves its secrets with ep's
// environment and passes its spec, secrets included, and its packed build
// context, without the hvm.yaml or the secrets files, to call through
// packAndCall. A secret that does not resolve fails before anything is
// sent.
func buildFromSpec(ctx context.Context, ep *endpoint, fs *flag.FlagSet, args []string, stdout, stderr io.Writer, call buildCall) (api.Workspace, error) {
	path, secretsPath, name, err := parseSpecFlags(fs, args, stderr)
	if err != nil {
		return api.Workspace{}, err
	}
	ws, err := spec.LoadAs(path, name)
	if err != nil {
		return api.Workspace{}, err
	}
	cs, ctxDir, err := buildSpec(ws)
	if err != nil {
		return api.Workspace{}, err
	}
	if cs.Secrets, err = resolveSecrets(ws, filepath.Dir(path), secretsPath, ep.getenv, stderr); err != nil {
		return api.Workspace{}, err
	}
	return packAndCall(ctx, cs, ctxDir, path, secretsPath, stdout, call)
}

// packAndCall passes cs and the build context ctxDir, packed as it is read
// and never holding the files packExclude names for the hvm.yaml at path and
// secretsPath, to call, with stdout for the build output.
func packAndCall(ctx context.Context, cs api.CreateSpec, ctxDir, path, secretsPath string, stdout io.Writer, call buildCall) (api.Workspace, error) {
	pr, pw := io.Pipe()
	// Closing the read side when the call returns ends a Pack still writing.
	defer pr.Close()
	exclude := packExclude(path, secretsPath)
	go func() { pw.CloseWithError(buildctx.Pack(ctxDir, pw, exclude...)) }()
	return call(ctx, cs, pr, stdout)
}

// packExclude returns the files a pack of the build context of the hvm.yaml
// at path leaves out: that hvm.yaml, so an edit of it never changes the
// context's digest, secretsPath and the default secrets file next to the
// hvm.yaml, which is left out too when another is in use, since a stray one
// may hold inline values. Pack matches them by file identity, so any
// spelling of these paths will do.
func packExclude(path, secretsPath string) []string {
	return []string{path, secretsPath, filepath.Join(filepath.Dir(path), "hvm.secrets.yaml")}
}

// resize applies the resources and disk sizes of the hvm.yaml named by -f to
// its stopped workspace, the one --name gives when it is given. It takes no
// --secrets, never reads a secrets file and needs no Dockerfile: it sends no
// build paths.
func resize(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("resize", stderr)
	f := fs.String("f", "", "path to hvm.yaml (default hvm.yaml in the current directory)")
	name := fs.String("name", "", nameUsage)
	if _, err := parseArgs(fs, args, 0, stderr); err != nil {
		return err
	}
	if err := checkNameFlag(fs, *name); err != nil {
		return err
	}
	path, err := specPath(*f)
	if err != nil {
		return err
	}
	ws, err := spec.LoadAs(path, *name)
	if err != nil {
		return err
	}
	cs := createSpec(ws)
	w, err := ep.client.Resize(ctx, cs.Name, cs)
	if err != nil {
		return err
	}
	printDone(stdout, "resized", w)
	return nil
}

// specPath returns f, the -f flag, or when it is "" hvm.yaml in the current
// directory, and a usage error when there is none.
func specPath(f string) (string, error) {
	if f != "" {
		return f, nil
	}
	if _, err := os.Stat("hvm.yaml"); errors.Is(err, os.ErrNotExist) {
		return "", &exitError{Code: 2, Err: errors.New("no -f given and no hvm.yaml in the current directory")}
	}
	// Any other Stat error is spec.Load's to report.
	return "hvm.yaml", nil
}

// nameUsage is the help text of --name.
const nameUsage = "workspace name, in place of the YAML's name"

// checkNameFlag refuses, as a command-line mistake with exit status 2, a
// --name that was given to the parsed fs with a value, name, that is not a
// workspace name, the empty one included: a flag that is given is never
// taken as absent, so --name "$N" with N unset does not fall back to the
// YAML's name.
func checkNameFlag(fs *flag.FlagSet, name string) error {
	given := false
	fs.Visit(func(f *flag.Flag) { given = given || f.Name == "name" })
	if !given || spec.NamePattern.MatchString(name) {
		return nil
	}
	return &exitError{Code: 2, Err: fmt.Errorf("--name: must match %s, got %q", spec.NamePattern, name)}
}

// parseSpecFlags adds -f (default: hvm.yaml in the current directory),
// --secrets (default: hvm.secrets.yaml next to the hvm.yaml when it exists,
// else none) and --name (default: none, the YAML's name stands) to fs,
// parses args with it and returns the two paths and the name, which
// checkNameFlag has passed before -f is resolved.
func parseSpecFlags(fs *flag.FlagSet, args []string, stderr io.Writer) (path, secretsPath, name string, err error) {
	f := fs.String("f", "", "path to hvm.yaml (default hvm.yaml in the current directory)")
	secretsFile := fs.String("secrets", "", "path to the secrets file (default hvm.secrets.yaml next to hvm.yaml, when it exists)")
	n := fs.String("name", "", nameUsage)
	if _, err := parseArgs(fs, args, 0, stderr); err != nil {
		return "", "", "", err
	}
	if err := checkNameFlag(fs, *n); err != nil {
		return "", "", "", err
	}
	if path, err = specPath(*f); err != nil {
		return "", "", "", err
	}
	if *secretsFile != "" {
		return path, *secretsFile, *n, nil
	}
	def := filepath.Join(filepath.Dir(path), "hvm.secrets.yaml")
	if _, err := os.Stat(def); errors.Is(err, os.ErrNotExist) {
		return path, "", *n, nil
	}
	// Any other Stat error is LoadSecrets' to report.
	return path, def, *n, nil
}

// buildSpec resolves ws's context and Dockerfile as create does, and returns
// the CreateSpec, without secrets, and the context directory to pack.
func buildSpec(ws *spec.Workspace) (api.CreateSpec, string, error) {
	// Pack walks nothing below a context that is itself a symlink, so both
	// paths are resolved first and the Dockerfile is placed relative to the
	// resolved context.
	ctxDir, err := filepath.EvalSymlinks(ws.Build.Context)
	if err != nil {
		return api.CreateSpec{}, "", fmt.Errorf("build.context: %w", err)
	}
	dockerfile, err := filepath.EvalSymlinks(ws.Build.Dockerfile)
	if err != nil {
		return api.CreateSpec{}, "", fmt.Errorf("build.dockerfile: %w", err)
	}
	rel, err := filepath.Rel(ctxDir, dockerfile)
	if err != nil || !filepath.IsLocal(rel) {
		return api.CreateSpec{}, "", errors.New("dockerfile must be inside build.context")
	}
	cs := createSpec(ws)
	cs.Dockerfile = filepath.ToSlash(rel)
	return cs, ctxDir, nil
}

// createSpec returns ws's resources, network, data disk and hooks as a
// CreateSpec, without build paths or secrets.
func createSpec(ws *spec.Workspace) api.CreateSpec {
	cs := api.CreateSpec{
		Name: ws.Name,
		Resources: api.Resources{
			VCPUs:     api.Int(ws.Resources.VCPUs),
			MemoryMiB: api.Int(ws.Resources.MemoryMiB),
			DiskGiB:   api.Int(ws.Resources.DiskGiB),
		},
		Network: api.Network{DNS: ws.Network.DNS},
		Hooks:   ws.Hooks,
		Env:     ws.Env,
		Workdir: ws.Workdir,
	}
	if ws.Data != nil {
		cs.Data = &api.DataSpec{Mount: ws.Data.Mount, SizeGiB: api.Int(ws.Data.SizeGiB)}
	}
	return cs
}

// getuid returns the caller's uid; tests replace it.
var getuid = os.Getuid

// showOwner reports whether a listing through ep shows an OWNER column:
// when run as root, or through a context, where the local uid says nothing
// about the login user.
func showOwner(ep *endpoint) bool {
	return ep.client.Remote || getuid() == 0
}

// ls prints the workspaces as a table, with their owners as showOwner
// decides.
func ls(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	if _, err := parseArgs(newFlagSet("ls", stderr), args, 0, stderr); err != nil {
		return err
	}
	ws, err := ep.client.List(ctx)
	if err != nil {
		return err
	}
	return writeTable(stdout, ws, showOwner(ep))
}

// inspect prints one workspace as indented JSON, with the memory its VM
// holds when it is running.
func inspect(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	pos, err := parseArgs(newFlagSet("inspect", stderr), args, 1, stderr)
	if err != nil {
		return err
	}
	w, err := ep.client.Inspect(ctx, pos[0])
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(w, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "%s\n", b)
	return err
}

// start boots a workspace, printing the stream's log lines, its hooks'
// output and markers, to stdout as they arrive. A hook's failure is the
// stream's error, returned unchanged; ctx being done exits 130 silently.
func start(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	pos, err := parseArgs(newFlagSet("start", stderr), args, 1, stderr)
	if err != nil {
		return err
	}
	_, err = ep.client.Start(ctx, pos[0], stdout)
	if err != nil && ctx.Err() != nil {
		return &exitError{Code: 130} // interrupted
	}
	return err
}

// suspend snapshots a running workspace to disk.
func suspend(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	pos, err := parseArgs(newFlagSet("suspend", stderr), args, 1, stderr)
	if err != nil {
		return err
	}
	_, err = ep.client.Suspend(ctx, pos[0])
	return err
}

// reclaim squeezes a running workspace's file cache back to the host and
// prints how much memory that freed, under the name the answer carries.
func reclaim(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	pos, err := parseArgs(newFlagSet("reclaim", stderr), args, 1, stderr)
	if err != nil {
		return err
	}
	res, err := ep.client.Reclaim(ctx, pos[0])
	if err != nil {
		return err
	}
	if res.Reclaimed {
		_, err = fmt.Fprintf(stdout, "reclaimed %d MiB from %s\n", res.FreedMiB, res.Name)
	} else {
		_, err = fmt.Fprintf(stdout, "nothing to reclaim from %s\n", res.Name)
	}
	return err
}

// stop shuts a workspace down, giving the guest --grace to power off.
func stop(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("stop", stderr)
	grace := fs.Duration("grace", 0, "how long the guest gets to power off (default: hvmd's)")
	pos, err := parseArgs(fs, args, 1, stderr)
	if err != nil {
		return err
	}
	_, err = ep.client.Stop(ctx, pos[0], *grace)
	return err
}

// rm removes a workspace; --force removes it even when running.
func rm(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("rm", stderr)
	force := fs.Bool("force", false, "remove even when running")
	pos, err := parseArgs(fs, args, 1, stderr)
	if err != nil {
		return err
	}
	return ep.client.Remove(ctx, pos[0], *force)
}

// logs prints a workspace's console log; -f keeps printing new output until
// hvmd ends the stream or the user interrupts it, which is not an error.
func logs(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("logs", stderr)
	follow := fs.Bool("f", false, "follow the log")
	pos, err := parseArgs(fs, args, 1, stderr)
	if err != nil {
		return err
	}
	err = ep.client.Logs(ctx, pos[0], *follow, stdout)
	// An error hvmd answered with is no lost stream: no interrupt to wait for.
	var hvmdErr *client.Error
	if *follow && err != nil && !errors.As(err, &hvmdErr) && interrupted(ctx, ep.client.Remote, false) {
		return nil // interrupted: Ctrl-C is how a follow ends
	}
	return err
}

// stdinSource returns hvm's stdin and whether it is a terminal; tests
// replace it. A stdin whose Stat fails counts as not a terminal.
var stdinSource = func() (io.Reader, bool) {
	fi, err := os.Stdin.Stat()
	return os.Stdin, err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// exec runs the command after -- in a workspace, streaming its output to
// stdout and stderr, and exits with its code. Stdin is forwarded unless it is
// a terminal, which is read only with --stdin. With -t or --tty the command
// runs on a pseudo-terminal instead, which implies --stdin: stdin and stdout
// must be terminals, stdin is put in raw mode until the session ends and
// window changes follow the command. An agent refusal, a lost connection or
// a protocol error after the upgrade exits 125; an interrupt exits 130
// silently.
func exec(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	i := slices.Index(args, "--")
	if i < 0 {
		fmt.Fprint(stderr, usage)
		return errUsage
	}
	fs := newFlagSet("exec", stderr)
	user := fs.String("user", "", "run as this user (default root)")
	workdir := fs.String("workdir", "", "run in this directory (default the configured workdir, else the user's home)")
	stdinFlag := fs.Bool("stdin", false, "forward stdin even when it is a terminal (implied by -t)")
	var tty bool
	fs.BoolVar(&tty, "t", false, "run the command on a terminal")
	fs.BoolVar(&tty, "tty", false, "run the command on a terminal")
	pos, err := parseArgs(fs, args[:i], 1, stderr)
	if err != nil {
		return err
	}
	argv := args[i+1:]
	if len(argv) == 0 {
		fmt.Fprint(stderr, usage)
		return errUsage
	}

	req := wire.ExecRequest{Argv: argv, User: *user, Dir: *workdir}
	var code int
	if tty {
		code, err = execTTY(ctx, ep.client, pos[0], req, stdout, stderr)
	} else {
		// stdin stays an untyped nil when it must not be read: Exec tests it
		// against nil.
		var stdin io.Reader
		if src, isTerminal := stdinSource(); !isTerminal || *stdinFlag {
			stdin = src
		}
		code, err = ep.client.Exec(ctx, pos[0], req, stdin, stdout, stderr)
	}
	var execErr *client.ExecError
	switch {
	case err == nil && code != 0:
		return &exitError{Code: code}
	case err == nil:
		return nil
	case ctx.Err() != nil, errors.Is(err, client.ErrConnectionLost) && interrupted(ctx, ep.client.Remote, tty):
		return &exitError{Code: 130} // interrupted
	case errors.As(err, &execErr), errors.Is(err, client.ErrConnectionLost), errors.Is(err, client.ErrProtocol):
		return &exitError{Code: 125, Err: err}
	default:
		return err
	}
}

// execTTY runs req on a pseudo-terminal through term, which it holds in raw
// mode until the session ends: the terminal's type and size go with the
// request, its window changes follow as Resize frames, and the command's
// input and output are stdinSource's reader and stdout. Without a terminal on
// both stdin and stdout it prints "hvm: --tty needs a terminal" and returns
// errUsage.
func execTTY(ctx context.Context, c *client.Client, name string, req wire.ExecRequest, stdout, stderr io.Writer) (int, error) {
	inFd, outFd := int(os.Stdin.Fd()), int(os.Stdout.Fd())
	if !term.IsTerminal(inFd) || !term.IsTerminal(outFd) {
		fmt.Fprintln(stderr, "hvm: --tty needs a terminal")
		return 0, errUsage
	}
	req.Term = os.Getenv("TERM")
	// The resize watch ends with the session, not with ctx. It starts before
	// the size is read, so a window change from then on is not lost.
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	resizes := term.Resizes(rctx)
	if size, err := term.Size(outFd); err == nil {
		req.Rows, req.Cols = size.Rows, size.Cols
	}
	restore, err := term.MakeRaw(inFd)
	if err != nil {
		return 0, fmt.Errorf("terminal raw mode: %w", err)
	}
	defer restore()
	stdin, _ := stdinSource()
	return c.ExecTTY(ctx, name, req, ttyReadWriter{stdin, stdout}, resizes)
}

// interruptGrace is how long exec and logs -f wait, once a stream through a
// context is lost, for an interrupt that arrived with the loss before they
// report the loss. A var so tests can lengthen it.
var interruptGrace = 250 * time.Millisecond

// interrupted reports whether ctx is cancelled now or, when remote and not
// tty, within interruptGrace. Ctrl-C reaches a context's ssh too, which may
// exit and end a stream before hvm's own signal handling cancels ctx: a
// stream lost with an interrupt is the interrupt. A local stream has no ssh
// to end, and on a tty Ctrl-C reaches the guest as a byte, so neither waits.
func interrupted(ctx context.Context, remote, tty bool) bool {
	if ctx.Err() != nil || !remote || tty {
		return ctx.Err() != nil
	}
	timer := time.NewTimer(interruptGrace)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return true
	case <-timer.C:
		return false
	}
}

// showVersion prints the CLI's version and those hvmd reports.
func showVersion(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	if _, err := parseArgs(newFlagSet("version", stderr), args, 0, stderr); err != nil {
		return err
	}
	v, err := ep.client.Version(ctx)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "hvm %s\nhvmd %s\nfirecracker %s\nkernel %s\n", version, v.HVMD, v.Firecracker, v.Kernel)
	return err
}
