package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
)

// forwardSpec is one parsed SPEC: Local is its first port and Remote its
// second. Without -R, laptop 127.0.0.1:Local reaches guest 127.0.0.1:Remote;
// under -R, guest 127.0.0.1:Local reaches laptop 127.0.0.1:Remote.
type forwardSpec struct{ Local, Remote int }

// parseForwardSpec parses "PORT" or "LOCAL:REMOTE"; PORT stands for
// PORT:PORT. Each port is decimal digits without a sign or a leading zero,
// and must be 1 to 65535.
func parseForwardSpec(s string) (forwardSpec, error) {
	local, remote, found := strings.Cut(s, ":")
	if !found {
		remote = local
	}
	if !isPort(local) || !isPort(remote) {
		return forwardSpec{}, fmt.Errorf("bad forward spec %q; want PORT or LOCAL:REMOTE", s)
	}
	l, lerr := strconv.Atoi(local)
	r, rerr := strconv.Atoi(remote)
	if lerr != nil || rerr != nil || l < 1 || l > 65535 || r < 1 || r > 65535 {
		return forwardSpec{}, errors.New("port must be 1 to 65535")
	}
	return forwardSpec{Local: l, Remote: r}, nil
}

// isPort reports whether s is written as a port: ASCII digits, not starting
// with 0 unless it is "0", which the range check then refuses.
func isPort(s string) bool {
	if s == "" || (s[0] == '0' && len(s) > 1) {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// forwardOption is the ssh -L or -R value for f: the first port listens on
// loopback, on the laptop for -L and in the guest for -R, and connects to
// the second on the other side's loopback.
func forwardOption(f forwardSpec) string {
	return fmt.Sprintf("127.0.0.1:%d:127.0.0.1:%d", f.Local, f.Remote)
}

// forward forwards loopback ports between the laptop and the running
// workspace NAME, one per SPEC, by replacing hvm with ssh -N through the same
// ProxyCommand, keys and login user as hvm ssh; -R reverses every SPEC.
// Arguments after -- are passed to ssh after the host.
func forward(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	var extra []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, extra = args[:i], args[i+1:]
	}
	fs := newFlagSet("forward", stderr)
	reverse := fs.Bool("R", false, "forward guest ports to the laptop")
	user := fs.String("user", "", "log in as this user (default the context's user, then the workspace's)")
	pos, err := parseArgs(fs, args, -1, stderr)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		fmt.Fprint(stderr, usage)
		return errUsage
	}
	name := pos[0]
	specs := make([]forwardSpec, 0, len(pos)-1)
	for _, s := range pos[1:] {
		f, err := parseForwardSpec(s)
		if err != nil {
			return err
		}
		specs = append(specs, f)
	}
	ssh, opts, alias, err := sshLogin(ctx, ep, name, *user)
	if err != nil {
		return err
	}
	opt := "-L"
	if *reverse {
		opt = "-R"
	}
	argv := append([]string{"ssh", "-N", "-o", "ExitOnForwardFailure=yes"}, opts...)
	for _, f := range specs {
		argv = append(argv, opt, forwardOption(f))
	}
	argv = append(append(argv, alias), extra...)
	for _, f := range specs {
		if *reverse {
			fmt.Fprintf(stderr, "forwarding %s:%d to 127.0.0.1:%d\n", name, f.Local, f.Remote)
		} else {
			fmt.Fprintf(stderr, "forwarding 127.0.0.1:%d to %s:%d\n", f.Local, name, f.Remote)
		}
	}
	// A context's tunnel must not outlive hvm as ssh's orphan.
	ep.client.Close()
	if err := execve(ssh, argv, os.Environ()); err != nil {
		return fmt.Errorf("exec ssh: %w", err)
	}
	return nil
}
