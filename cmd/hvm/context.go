package main

import (
	"errors"
	"fmt"
	"io"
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

// contextAdd stores NAME URL [--socket PATH].
func contextAdd(args []string, path string, stderr io.Writer) error {
	fs := newFlagSet("context", stderr)
	socket := fs.String("socket", contexts.DefaultSocket, "hvmd's socket on the host")
	pos, err := parseArgs(fs, args, 2, stderr)
	if err != nil {
		return err
	}
	u, err := contexts.ParseURL(pos[1])
	if err != nil {
		return &exitError{Code: 2, Err: err}
	}
	s, err := contexts.Load(path)
	if err != nil {
		return err
	}
	if err := s.Add(pos[0], contexts.Context{SSH: u, Socket: *socket}); err != nil {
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
// the current context's name.
func contextLs(args []string, path string, stdout, stderr io.Writer) error {
	if _, err := parseArgs(newFlagSet("context", stderr), args, 0, stderr); err != nil {
		return err
	}
	s, err := contexts.Load(path)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(stdout, 0, 8, 2, ' ', 0)
	// Rows end without a tab, so the last column is not padded.
	fmt.Fprintln(tw, "NAME\tSSH\tSOCKET")
	current := s.Current() // may name a context no longer stored: no row is starred then
	for _, name := range s.Names() {
		ssh, socket := "-", contexts.DefaultSocket
		if name != contexts.Default {
			c, err := s.Get(name)
			if err != nil {
				return err
			}
			ssh, socket = c.SSH.String(), c.Socket
		}
		if name == current {
			name += "*"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", name, ssh, socket)
	}
	return tw.Flush()
}
