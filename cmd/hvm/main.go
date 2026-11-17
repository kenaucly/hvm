// Command hvm is the command-line client of hvmd: it creates, rebuilds,
// resizes, lists, starts, stops and removes workspaces, stores their
// secrets and applies an hvm.yaml's changes through the daemon's API
// socket, locally or on a remote host over ssh.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/kenaucly/hvm/contexts"
)

// version is the CLI's version, set at link time with -X main.version=.
var version = "dev"

// defaultSocket is the local hvmd's API socket: the default context's, and
// dial-stdio's when neither --socket nor $HVM_SOCKET names one. A var so tests
// can point it at a stub.
var defaultSocket = "/run/hvm/hvmd.sock"

// usage is printed on a usage error.
const usage = `usage: hvm [--socket PATH | --context NAME] [--owner UID] <command> [args]
       hvm --version

commands:
  apply [-f hvm.yaml] [--name NAME] [--secrets FILE] [--dry-run] [--drop-data] [--no-start]  plan and apply the YAML: create, stop, rebuild, resize, secrets and start as needed; --dry-run prints the plan only
  create [-f hvm.yaml] [--name NAME] [--secrets FILE]  build and register a workspace; secrets come from hvm.secrets.yaml next to it
  rebuild [-f hvm.yaml] [--name NAME] [--secrets FILE] [--drop-data]  rebuild a stopped workspace from a fresh build; its data disk is kept; --drop-data loses the data disk when the YAML no longer declares it
  resize [-f hvm.yaml] [--name NAME]  apply the YAML's resources and disk sizes to a stopped workspace; disks only grow
  secrets [-f hvm.yaml] [--name NAME] [--secrets FILE] [--check]  resolve the YAML's secrets on this machine and store them; a running workspace gets them at once; --check reports whether each resolves and sends nothing
  ls                      list workspaces
  inspect NAME            show one workspace as JSON
  start NAME              boot a workspace
  suspend NAME            snapshot a running workspace to disk and free its memory; hvm start resumes it
  snapshot take NAME LABEL  copy a workspace's disks to a labelled snapshot on the host; a running one pauses for the copy
  snapshot ls             list snapshots as LABEL SOURCE SIZE CREATED STATE
  snapshot rm LABEL       delete a snapshot
  clone LABEL NAME        make a stopped workspace from a snapshot, with its spec and secrets
  restore NAME LABEL      replace a stopped workspace's disks with a snapshot's
  stop NAME [--grace 10s] shut a workspace down
  reclaim NAME            squeeze a running workspace's file cache and give the memory back to the host
  rm NAME [--force]       remove a workspace
  logs NAME [-f]          print the console log
  version                 show daemon and CLI versions
  exec [-t] [--user NAME] [--workdir DIR] [--stdin] NAME -- CMD [ARGS]  run a command in a workspace; -t gives it a terminal
  ssh [--user NAME] NAME [-- SSH-ARGS]  log into a workspace with the system ssh
  ssh-config [NAME...]    print ~/.ssh/config stanzas for workspaces (all of them when none is named)
  forward [-R] [--user NAME] NAME SPEC... [-- SSH-ARGS]  forward laptop ports to the guest (SPEC is PORT or LOCAL:REMOTE); -R forwards guest ports to the laptop
  context add NAME URL [--socket PATH] [--user NAME]  store a remote host, URL is ssh://[user@]host[:port]
  context use NAME        make NAME the current context
  context rm NAME         forget NAME
  context ls              list contexts as NAME SSH SOCKET USER; * marks the current one
  dial-stdio              relay stdio to the daemon socket; used by remote contexts, not meant to be run by hand
  dial-guest NAME         relay stdio to the workspace's sshd; the ProxyCommand of hvm ssh, not meant to be run by hand
`

// exitError carries an exit status for run: Code is returned, and Err, when
// set, is printed first as "hvm: <err>".
type exitError struct {
	Code int
	Err  error
}

// Error returns Err's message, or the exit status when Err is nil.
func (e *exitError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("exit status %d", e.Code)
}

// errUsage reports a command line that does not parse; run prints the usage
// and returns 2 for it.
var errUsage = errors.New("usage")

// command runs one subcommand with its arguments after the subcommand name.
type command func(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error

// commands maps each subcommand name to its implementation.
var commands = map[string]command{
	"apply":      apply,
	"create":     create,
	"rebuild":    rebuild,
	"resize":     resize,
	"secrets":    secretsCmd,
	"ls":         ls,
	"inspect":    inspect,
	"start":      start,
	"suspend":    suspend,
	"snapshot":   snapshot,
	"clone":      clone,
	"restore":    restore,
	"stop":       stop,
	"reclaim":    reclaim,
	"rm":         rm,
	"logs":       logs,
	"version":    showVersion,
	"exec":       exec,
	"dial-guest": dialGuest,
	"ssh":        sshCmd,
	"ssh-config": sshConfig,
	"forward":    forward,
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, os.Getenv)
	cancel()
	os.Exit(code)
}

// run executes the command line args and returns the exit status: 0 on
// success, 1 when the command fails, 2 on a usage error, or the status an
// *exitError carries. getenv reads the environment. dial-stdio, context
// and secrets --check run without resolving an endpoint; every other
// command resolves one first.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	fs := newFlagSet("hvm", stderr)
	socket := fs.String("socket", "", "hvmd API socket on this machine (default $HVM_SOCKET; with neither, the context decides)")
	ctxName := fs.String("context", "", "context to use (default $HVM_CONTEXT, then the current context)")
	owner := fs.String("owner", "", "act on the workspaces of this uid (root only)")
	showVersion := fs.Bool("version", false, "print hvm's version and exit")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *showVersion {
		fmt.Fprintf(stdout, "hvm %s\n", version)
		return 0
	}
	if fs.NArg() == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	// dial-stdio, context and secrets --check come before any context
	// resolution: dial-stdio runs on the remote host and ignores --context,
	// context must work when $HVM_CONTEXT names a bad context, and secrets
	// --check reports on this machine alone, never contacting hvmd.
	if fs.Arg(0) == "dial-stdio" {
		// A context's ssh runs `hvm dial-stdio --socket PATH`: --socket after
		// the verb wins over the global one.
		dfs := newFlagSet("dial-stdio", stderr)
		dfs.StringVar(socket, "socket", *socket, "hvmd API socket on this machine")
		if err := dfs.Parse(fs.Args()[1:]); err != nil {
			return 2
		}
		if dfs.NArg() > 0 {
			fmt.Fprint(stderr, usage)
			return 2
		}
		if *socket == "" {
			*socket = getenv("HVM_SOCKET")
		}
		if *socket == "" {
			*socket = defaultSocket
		}
		err := dialStdio(ctx, *socket, os.Stdin, stdout)
		switch {
		case err == nil:
			return 0
		case ctx.Err() != nil:
			return 130 // interrupted
		default:
			fmt.Fprintf(stderr, "hvm: %v\n", err)
			return 1
		}
	}
	if fs.Arg(0) == "context" {
		path, err := contexts.Path(getenv)
		if err == nil {
			err = contextCmd(fs.Args()[1:], path, stdout, stderr)
		}
		return exitCode(err, stderr)
	}
	cmd, ok := commands[fs.Arg(0)]
	if !ok {
		fmt.Fprint(stderr, usage)
		return 2
	}
	if fs.Arg(0) == "secrets" {
		if handled, err := checkCmd(ctx, fs.Args()[1:], getenv, stdout, stderr); handled {
			return exitCode(err, stderr)
		}
	}
	// dial-guest runs as ssh's ProxyCommand on every hvm ssh, hvm forward
	// and ssh <alias>, so it leaves the contexts file's warning to the other
	// commands instead of repeating it on each connection.
	warn := stderr
	if fs.Arg(0) == "dial-guest" {
		warn = io.Discard
	}
	ep, err := resolve(*socket, *ctxName, getenv, stderr, warn)
	if err != nil {
		return exitCode(err, stderr)
	}
	defer ep.client.Close()
	ep.owner = *owner
	ep.client.Owner = *owner
	return exitCode(sshError(cmd(ctx, ep, fs.Args()[1:], stdout, stderr)), stderr)
}

// exitCode returns the exit status for a command's error, printing it to
// stderr as "hvm: <err>" when it carries a message: 0 for nil, 2 for
// errUsage, an *exitError's Code, and 1 for any other error.
func exitCode(err error, stderr io.Writer) int {
	var ee *exitError
	if errors.As(err, &ee) {
		if ee.Err != nil {
			fmt.Fprintf(stderr, "hvm: %v\n", ee.Err)
		}
		return ee.Code
	}
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errUsage):
		return 2
	default:
		fmt.Fprintf(stderr, "hvm: %v\n", err)
		return 1
	}
}

// newFlagSet returns a FlagSet that reports parse errors and the usage to
// stderr instead of exiting.
func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	return fs
}
