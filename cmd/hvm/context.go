package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/kenaucly/hvm/contexts"
)

// contextCmd runs `hvm context VERB ...` against the contexts file at path.
// Validation errors and ErrExists come back as an *exitError with code 2;
// ErrNotFound and file errors come back as is.
func contextCmd(args []string, path string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return errUsage
	}
	verb, args := args[0], args[1:]
	switch verb {
	case "add":
		return contextAdd(args, path, stderr)
	case "use":
		return contextEdit(args, path, stderr, (*contexts.Store).Use)
	case "rm":
		return contextEdit(args, path, stderr, (*contexts.Store).Remove)
	case "ls":
		return contextLs(args, path, stdout, stderr)
	default:
		fmt.Fprint(stderr, usage)
		return errUsage
	}
}

// contextAdd stores NAME URL [--socket PATH] [--user NAME]. A user with
// whitespace or a control character, which hvm ssh would refuse, exits 2.
func contextAdd(args []string, path string, stderr io.Writer) error {
	fs := newFlagSet("context", stderr)
	socket := fs.String("socket", contexts.DefaultSocket, "hvmd's socket on the host")
	user := fs.String("user", "", "the guest user hvm ssh logs in as")
	pos, err := parseArgs(fs, args, 2, stderr)
	if err != nil {
		return err
	}
	u, err := contexts.ParseURL(pos[1])
	if err != nil {
		return &exitError{Code: 2, Err: err}
	}
	if !validUser(*user) {
		return &exitError{Code: 2, Err: fmt.Errorf("invalid user %q", *user)}
	}
	s, err := contexts.Load(path)
	if err != nil {
		return err
	}
	if err := s.Add(pos[0], contexts.Context{SSH: u, Socket: *socket, User: *user}); err != nil {
		return &exitError{Code: 2, Err: err}
	}
	return s.Save()
}

// contextEdit applies op to the store with the one NAME of args and saves
// it; op's ErrNotFound exits 1, its other errors exit 2.
func contextEdit(args []string, path string, stderr io.Writer, op func(*contexts.Store, string) error) error {
	pos, err := parseArgs(newFlagSet("context", stderr), args, 1, stderr)
	if err != nil {
		return err
	}
	s, err := contexts.Load(path)
	if err != nil {
		return err
	}
	if err := op(s, pos[0]); err != nil {
		if errors.Is(err, contexts.ErrNotFound) {
			return err
		}
		return &exitError{Code: 2, Err: err}
	}
	return s.Save()
}

// contextLs writes the contexts as a table, default first, with a * after
// the current context's name; a row without a user ends after its socket.
func contextLs(args []string, path string, stdout, stderr io.Writer) error {
	if _, err := parseArgs(newFlagSet("context", stderr), args, 0, stderr); err != nil {
		return err
	}
	s, err := loadContexts(path, stderr)
	if err != nil {
		return err
	}
	var b bytes.Buffer
	tw := tabwriter.NewWriter(&b, 0, 8, 2, ' ', 0)
	// Every row has a USER cell, empty when unset, so the column stays
	// aligned; the padding an empty one leaves is trimmed below.
	fmt.Fprintln(tw, "NAME\tSSH\tSOCKET\tUSER")
	current := s.Current() // may name a context no longer stored: no row is starred then
	for _, name := range s.Names() {
		ssh, socket, user := "-", contexts.DefaultSocket, s.DefaultUser()
		if name != contexts.Default {
			c, err := s.Get(name)
			if err != nil {
				return err
			}
			ssh, socket, user = c.SSH.String(), c.Socket, c.User
		}
		if name == current {
			name += "*"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", name, ssh, socket, user)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	lines := strings.Split(b.String(), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " ")
	}
	_, err = io.WriteString(stdout, strings.Join(lines, "\n"))
	return err
}
