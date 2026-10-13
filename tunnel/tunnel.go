// Package tunnel reaches hvmd on a remote host through the system ssh: the
// remote `hvm dial-stdio` relays the process's stdio to the daemon socket,
// and Dial returns that stdio as a net.Conn.
package tunnel

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
)

// Dialer runs the system ssh to reach hvmd on a remote host.
type Dialer struct {
	SSH    string   // the ssh binary; "" means "ssh" on PATH
	Dest   *url.URL // ssh://[user@]host[:port]
	Socket string   // the remote hvmd socket
	Stderr io.Writer
}

// Dial starts `ssh -T [-p PORT] [-l USER] -- HOST hvm dial-stdio --socket SOCKET`,
// SOCKET single-quoted, and returns a net.Conn over its stdio. ctx bounds the
// start only.
func (d Dialer) Dial(ctx context.Context) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ssh := d.SSH
	if ssh == "" {
		var err error
		if ssh, err = exec.LookPath("ssh"); err != nil {
			return nil, err
		}
	}
	cmd := exec.Command(ssh, d.args()...)
	cmd.Stderr = d.Stderr
	// Both pipes come from os.Pipe: the conn owns its ends, which Wait
	// leaves open, and they support deadlines.
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	cmd.Stdin = inR
	cmd.Stdout = outW
	err = cmd.Start()
	inR.Close()
	outW.Close()
	if err != nil {
		inW.Close()
		outR.Close()
		return nil, err
	}
	return newConn(cmd, outR, inW, d.Dest), nil
}

// args returns ssh's arguments. A port never travels in the host argument.
// ssh joins the remote command with spaces for the login shell to split
// again, so the socket path goes single-quoted.
func (d Dialer) args() []string {
	args := []string{"-T"}
	if p := d.Dest.Port(); p != "" {
		args = append(args, "-p", p)
	}
	if u := d.Dest.User; u != nil && u.Username() != "" {
		args = append(args, "-l", u.Username())
	}
	return append(args, "--", d.Dest.Hostname(), "hvm", "dial-stdio", "--socket", shellQuote(d.Socket))
}

// shellQuote returns s single-quoted for a POSIX shell or fish: each
// embedded single quote ends the quoting, is escaped as \' and restarts it.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ExitError reports an ssh process that exited with a non-zero status.
type ExitError struct {
	Host string // Dest.Hostname()
	Code int    // the exit status, or -1 when a signal ended the process
}

// Error returns "ssh exited with status N".
func (e *ExitError) Error() string {
	return fmt.Sprintf("ssh exited with status %d", e.Code)
}
