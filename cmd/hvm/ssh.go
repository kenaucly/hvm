package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"slices"
	"syscall"

	"github.com/kenaucly/hvm/api"
)

// execve replaces hvm with another program; a var so tests can record the
// call instead.
var execve = syscall.Exec

// executable returns the absolute path of the running hvm, which the
// ProxyCommand runs; a var so tests can replace it.
var executable = os.Executable

// sshLabel names ep in hvm's ssh files: the context's name, with "_UID"
// appended under --owner, so another owner's key and host names never mix
// with the caller's own. Context names cannot contain "_", so no context's
// label is another's under --owner. It is the directory of the identity and
// the middle of the alias.
func sshLabel(ep *endpoint) string {
	if ep.owner != "" {
		return ep.name + "_" + ep.owner
	}
	return ep.name
}

// sshAlias is the ssh host name of workspace name on ep:
// NAME.<label>.hvm, the key of its known_hosts line.
func sshAlias(ep *endpoint, name string) string {
	return name + "." + sshLabel(ep) + ".hvm"
}

// errNoHostKey reports a workspace created before hvm gave workspaces an
// sshd host key.
func errNoHostKey(name string) error {
	return fmt.Errorf("workspace %s has no host key; run hvm rebuild", name)
}

// sshCmd logs into the running workspace NAME with the system ssh: it writes
// the owner's key and the workspace's host key where ssh reads them and
// replaces hvm with ssh, whose ProxyCommand is hvm dial-guest. The login user
// is --user, else the context's user, else the workspace's default user.
// Arguments after -- are passed to ssh after the host.
func sshCmd(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	var extra []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, extra = args[:i], args[i+1:]
	}
	fs := newFlagSet("ssh", stderr)
	user := fs.String("user", "", "log in as this user (default the context's user, then the workspace's)")
	pos, err := parseArgs(fs, args, 1, stderr)
	if err != nil {
		return err
	}
	ssh, opts, alias, err := sshLogin(ctx, ep, pos[0], *user)
	if err != nil {
		return err
	}
	argv := append(append([]string{"ssh"}, opts...), alias)
	argv = append(argv, extra...)
	// A context's tunnel must not outlive hvm as ssh's orphan.
	ep.client.Close()
	if err := execve(ssh, argv, os.Environ()); err != nil {
		return fmt.Errorf("exec ssh: %w", err)
	}
	return nil
}

// sshLogin does what sshCmd does up to the argv: checks the workspace,
// resolves the login user, finds ssh and hvm, writes the key files, and
// returns the ssh path, the option list from sshArgs, and the alias. The
// login user is user, else the context's user, else the workspace's default
// user.
func sshLogin(ctx context.Context, ep *endpoint, name, user string) (ssh string, opts []string, alias string, err error) {
	ws, err := ep.client.Get(ctx, name)
	if err != nil {
		return "", nil, "", err
	}
	if ws.State != "running" {
		return "", nil, "", fmt.Errorf("workspace is %s", ws.State)
	}
	if ws.HostKey == "" {
		return "", nil, "", errNoHostKey(name)
	}
	login, err := loginUser(ws, cmp.Or(user, ep.user))
	if err != nil {
		return "", nil, "", err
	}
	ssh, err = osexec.LookPath("ssh")
	if err != nil {
		return "", nil, "", errors.New("ssh not found in PATH")
	}
	hvm, err := executable()
	if err != nil {
		return "", nil, "", err
	}
	dir, err := sshDir(ep.getenv)
	if err != nil {
		return "", nil, "", err
	}
	identity, err := ensureIdentity(dir, sshLabel(ep), func() (api.SSHKey, error) { return ep.client.SSHKey(ctx) })
	if err != nil {
		return "", nil, "", err
	}
	alias = sshAlias(ep, name)
	known, err := writeKnownHost(dir, alias, ws.HostKey)
	if err != nil {
		return "", nil, "", err
	}
	return ssh, sshArgs(proxyCommand(hvm, ep, name), alias, known, identity, login), alias, nil
}

// sshConfig prints a ~/.ssh/config stanza for each named workspace, or for
// every workspace when none is named, separated by blank lines, writing the
// owner's key and the host keys the stanzas name. A workspace without a host
// key, or with a default user or host key loginUser refuses, is reported on
// stderr and skipped, and makes the command exit 1 once the others are
// printed; an invalid context user fails the command at once.
func sshConfig(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	names, err := parseArgs(newFlagSet("ssh-config", stderr), args, -1, stderr)
	if err != nil {
		return err
	}
	// An invalid context user fails the command before anything is listed;
	// an empty workspace leaves only the user to check.
	if _, err := loginUser(api.Workspace{}, ep.user); err != nil {
		return err
	}
	var list []api.Workspace
	if len(names) == 0 {
		if list, err = ep.client.List(ctx); err != nil {
			return err
		}
	}
	for _, name := range names {
		ws, err := ep.client.Get(ctx, name)
		if err != nil {
			return err
		}
		list = append(list, ws)
	}
	hvm, err := executable()
	if err != nil {
		return err
	}
	dir, err := sshDir(ep.getenv)
	if err != nil {
		return err
	}
	var identity string
	skipped, printed := false, 0
	for _, ws := range list {
		if ws.HostKey == "" {
			fmt.Fprintf(stderr, "hvm: %v\n", errNoHostKey(ws.Name))
			skipped = true
			continue
		}
		user, err := loginUser(ws, ep.user)
		if err != nil {
			fmt.Fprintf(stderr, "hvm: %v\n", err)
			skipped = true
			continue
		}
		if identity == "" {
			if identity, err = ensureIdentity(dir, sshLabel(ep), func() (api.SSHKey, error) { return ep.client.SSHKey(ctx) }); err != nil {
				return err
			}
		}
		alias := sshAlias(ep, ws.Name)
		known, err := writeKnownHost(dir, alias, ws.HostKey)
		if err != nil {
			return err
		}
		if printed > 0 {
			fmt.Fprintln(stdout)
		}
		fmt.Fprint(stdout, stanza(proxyCommand(hvm, ep, ws.Name), alias, known, identity, user))
		printed++
	}
	if skipped {
		return &exitError{Code: 1}
	}
	return nil
}
