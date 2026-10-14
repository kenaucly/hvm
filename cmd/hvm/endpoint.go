package main

import (
	"errors"
	"fmt"
	"io"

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

// resolve picks the daemon from the flags and the environment: a socket
// (--socket, then $HVM_SOCKET) means the local daemon and never reads the
// contexts file; otherwise --context, then $HVM_CONTEXT, then the file's
// current context, then "default". A socket and a context together is errUsage
// after printing "hvm: --socket and --context are exclusive".
//
// "default" is the local daemon at defaultSocket, its user the file's
// default entry's when the file loads; a file that fails to load does not
// fail an explicit "default". Any other context is reached through ssh, whose
// stderr is stderr, by a Client marked Remote. Without a config directory
// there is no contexts file, so no current context: "default" again. resolve
// fills every field but owner.
func resolve(socket, ctxName string, getenv func(string) string, stderr io.Writer) (*endpoint, error) {
	if socket == "" {
		socket = getenv("HVM_SOCKET")
	}
	if ctxName == "" {
		ctxName = getenv("HVM_CONTEXT")
	}
	local := func(user string) *endpoint {
		return &endpoint{client: client.New(defaultSocket), name: contexts.Default, user: user, getenv: getenv}
	}
	switch {
	case socket != "" && ctxName != "":
		fmt.Fprintln(stderr, "hvm: --socket and --context are exclusive")
		fmt.Fprint(stderr, usage)
		return nil, errUsage
	case socket != "":
		return &endpoint{client: client.New(socket), name: contexts.Default, socket: socket, getenv: getenv}, nil
	}
	path, err := contexts.Path(getenv)
	if err != nil {
		if ctxName == "" || ctxName == contexts.Default {
			return local(""), nil
		}
		return nil, err
	}
	s, err := contexts.Load(path)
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
