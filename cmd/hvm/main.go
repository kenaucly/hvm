// Command hvm is the command-line client of hvmd: it creates, lists, starts,
// stops and removes workspaces through the daemon's API socket.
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

	"github.com/kenaucly/hvm/client"
)

// version is the CLI's version, set at link time with -X main.version=.
var version = "dev"

// defaultSocket is hvmd's API socket when neither --socket nor $HVM_SOCKET
// names one.
const defaultSocket = "/run/hvm/hvmd.sock"

// usage is printed on a usage error.
const usage = `usage: hvm [--socket PATH] [--owner UID] <command> [args]

commands:
  create -f hvm.yaml      build and register a workspace
  ls                      list workspaces
  inspect NAME            show one workspace as JSON
  start NAME              boot a workspace
  stop NAME [--grace 10s] shut a workspace down
  rm NAME [--force]       remove a workspace
  logs NAME [-f]          print the console log
  version                 show daemon and CLI versions
`

// errUsage reports a command line that does not parse; run prints the usage
// and returns 2 for it.
var errUsage = errors.New("usage")

// command runs one subcommand with its arguments after the subcommand name.
type command func(ctx context.Context, c *client.Client, args []string, stdout, stderr io.Writer) error

// commands maps each subcommand name to its implementation.
var commands = map[string]command{
	"create":  create,
	"ls":      ls,
	"inspect": inspect,
	"start":   start,
	"stop":    stop,
	"rm":      rm,
	"logs":    logs,
	"version": showVersion,
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, os.Getenv)
	cancel()
	os.Exit(code)
}

// run executes the command line args and returns the exit status: 0 on
// success, 1 when the command fails, 2 on a usage error. getenv reads the
// environment.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	fs := newFlagSet("hvm", stderr)
	socket := fs.String("socket", "", "hvmd API socket (default $HVM_SOCKET, then "+defaultSocket+")")
	owner := fs.String("owner", "", "act on the workspaces of this uid (root only)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	cmd, ok := commands[fs.Arg(0)]
	if !ok {
		fmt.Fprint(stderr, usage)
		return 2
	}
	if *socket == "" {
		*socket = getenv("HVM_SOCKET")
	}
	if *socket == "" {
		*socket = defaultSocket
	}
	c := client.New(*socket)
	c.Owner = *owner

	err := cmd(ctx, c, fs.Args()[1:], stdout, stderr)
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
