package main

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/kenaucly/hvm/client"
	"github.com/kenaucly/hvm/contexts"
	"github.com/kenaucly/hvm/tunnel"
)

// endpoint is the daemon a command talks to and how it was chosen.
type endpoint struct {
	client *client.Client
	name   string              // the context's name; contexts.Default for the local daemon
	socket string              // the socket path when --socket or $HVM_SOCKET chose it, else ""
	user   string              // the context's user, "" when unset
	owner  string              // the --owner value, "" when unset; run sets it and client.Owner
	getenv func(string) string // the environment run was given
}

// resolve picks the daemon from the flags and the environment. A flag
// wins over both variables, so --context ignores $HVM_SOCKET and --socket
// ignores $HVM_CONTEXT; with neither flag, $HVM_SOCKET and $HVM_CONTEXT are
// read. A socket, made absolute, means the local daemon and never reads the
// contexts file; otherwise the context, then the file's current context,
// then "default". Both flags, or both variables without a flag, is errUsage
// after printing "hvm: --socket and --context are exclusive".
//
// "default" is the local daemon at defaultSocket, its user the file's
// default entry's when the file loads; a file that fails to load does not
// fail an explicit "default". Any other context is reached through ssh, whose
// stderr is stderr, by a Client marked Remote. Without a config directory
// there is no contexts file, so no current context: "default" again. The
// contexts file's unknown-fields warning goes to warn, every other message to
// stderr. resolve fills every field but owner.
func resolve(socket, ctxName string, getenv func(string) string, stderr, warn io.Writer) (*endpoint, error) {
	switch {
	case socket != "" && ctxName != "":
		return nil, exclusive(stderr)
	case socket != "" || ctxName != "":
		// A flag beats the other's environment variable.
	default:
		socket, ctxName = getenv("HVM_SOCKET"), getenv("HVM_CONTEXT")
		if socket != "" && ctxName != "" {
			return nil, exclusive(stderr)
		}
	}
	local := func(user string) *endpoint {
		return &endpoint{client: client.New(defaultSocket), name: contexts.Default, user: user, getenv: getenv}
	}
	if socket != "" {
		// The ProxyCommand that ssh and ssh-config pin must work from any
		// directory.
		abs, err := filepath.Abs(socket)
		if err != nil {
			return nil, fmt.Errorf("socket %s: %w", socket, err)
		}
		socket = abs
		return &endpoint{client: client.New(socket), name: contexts.Default, socket: socket, getenv: getenv}, nil
	}
	path, err := contexts.Path(getenv)
	if err != nil {
		if ctxName == "" || ctxName == contexts.Default {
			return local(""), nil
		}
		return nil, err
	}
	s, err := loadContexts(path, warn)
	if err != nil {
		if ctxName == contexts.Default {
			return local(""), nil
		}
		return nil, err
	}
	if ctxName == "" {
		ctxName = s.Current()
	}
	if ctxName == contexts.Default {
		return local(s.DefaultUser()), nil
	}
	c, err := s.Get(ctxName)
	if err != nil {
		return nil, err
	}
	cl := client.NewDialer(tunnel.Dialer{Dest: c.SSH, Socket: c.Socket, Stderr: stderr}.Dial)
	cl.Remote = true
	return &endpoint{client: cl, name: ctxName, user: c.User, getenv: getenv}, nil
}

// loadContexts loads the contexts file at path and warns on stderr, as
// "hvm: contexts file PATH: ignoring unknown fields: a, b", when it holds
// fields this hvm does not know.
func loadContexts(path string, stderr io.Writer) (*contexts.Store, error) {
	s, err := contexts.Load(path)
	if err == nil && len(s.Unknown()) > 0 {
		fmt.Fprintf(stderr, "hvm: contexts file %s: ignoring unknown fields: %s\n", path, strings.Join(s.Unknown(), ", "))
	}
	return s, err
}

// exclusive prints that a socket and a context were both given, then the
// usage, and returns errUsage.
func exclusive(stderr io.Writer) error {
	fmt.Fprintln(stderr, "hvm: --socket and --context are exclusive")
	fmt.Fprint(stderr, usage)
	return errUsage
}

// sshError maps an ssh failure under a command's error to exit 1 with a
// message naming the host: status 127 (no hvm on the host) reads "hvm is not
// installed on HOST", any other "connect to HOST: ssh exited with status N".
// An *exitError, such as exec's 125 or 130, is returned unchanged.
func sshError(err error) error {
	var ee *exitError
	var xe *tunnel.ExitError
	switch {
	case errors.As(err, &ee) || !errors.As(err, &xe):
		return err
	case xe.Code == 127:
		return &exitError{Code: 1, Err: fmt.Errorf("hvm is not installed on %s", xe.Host)}
	default:
		return &exitError{Code: 1, Err: fmt.Errorf("connect to %s: %w", xe.Host, xe)}
	}
}
