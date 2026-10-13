package main

import (
	"errors"
	"fmt"
	"io"

	"github.com/kenaucly/hvm/client"
	"github.com/kenaucly/hvm/contexts"
	"github.com/kenaucly/hvm/tunnel"
)

// endpoint picks the daemon from the flags and the environment: a socket
// (--socket, then $HVM_SOCKET) means the local daemon and never reads the
// contexts file; otherwise --context, then $HVM_CONTEXT, then the file's
// current context, then "default". A socket and a context together is errUsage
// after printing "hvm: --socket and --context are exclusive".
//
// "default" is the local daemon at defaultSocket; any other context is
// reached through ssh, whose stderr is stderr, by a Client marked Remote.
// Without a config directory there is no contexts file, so no current
// context: "default" again.
func endpoint(socket, ctxName string, getenv func(string) string, stderr io.Writer) (*client.Client, error) {
	if socket == "" {
		socket = getenv("HVM_SOCKET")
	}
	if ctxName == "" {
		ctxName = getenv("HVM_CONTEXT")
	}
	switch {
	case socket != "" && ctxName != "":
		fmt.Fprintln(stderr, "hvm: --socket and --context are exclusive")
		fmt.Fprint(stderr, usage)
		return nil, errUsage
	case socket != "":
		return client.New(socket), nil
	case ctxName == contexts.Default:
		return client.New(defaultSocket), nil
	}
	path, err := contexts.Path(getenv)
	if err != nil {
		if ctxName == "" {
			return client.New(defaultSocket), nil
		}
		return nil, err
	}
	s, err := contexts.Load(path)
	if err != nil {
		return nil, err
	}
	if ctxName == "" {
		ctxName = s.Current()
	}
	if ctxName == contexts.Default {
		return client.New(defaultSocket), nil
	}
	c, err := s.Get(ctxName)
	if err != nil {
		return nil, err
	}
	cl := client.NewDialer(tunnel.Dialer{Dest: c.SSH, Socket: c.Socket, Stderr: stderr}.Dial)
	cl.Remote = true
	return cl, nil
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
