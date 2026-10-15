// Package guest is hvmd's side of the vsock link to a workspace's guest
// agent. Firecracker exposes the guest's vsock as a Unix socket inside the
// jail: hvmd connects to it, writes "CONNECT <port>\n", and once Firecracker
// answers "OK <host port>\n" the connection is a byte stream to the agent,
// which greets with a Hello frame.
//
// The jail root belongs to the VM's uid, so whatever runs as that uid could
// replace the socket path with a symlink to, say, hvmd's own API socket and
// have hvmd talk to it. Dial therefore opens the path with O_PATH|O_NOFOLLOW,
// checks on that descriptor that it is a socket owned by the VM's uid, and
// connects through /proc/self/fd/<fd>, so the inode checked is the inode
// connected to.
package guest

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kenaucly/hvm/agent/wire"
)

// replyTimeout bounds the wait for Firecracker's CONNECT reply, for the
// agent's Hello and for its answer to a Connect, a Setup or a Thaw.
const replyTimeout = 5 * time.Second

// freezeTimeout bounds the wait for the agent's answer to a Freeze, whose
// sync(2) flushes every dirty page in the guest and can take far longer than
// replyTimeout on a host whose disks are busy.
const freezeTimeout = 60 * time.Second

// ErrProtocol is matched (errors.Is) by a Hello whose protocol is not
// wire.Protocol.
var ErrProtocol = errors.New("protocol not supported")

// ProtocolError is the error Hello returns for an agent announcing a protocol
// other than wire.Protocol.
type ProtocolError struct{ Protocol int }

// Error returns "protocol <p> not supported; run hvm rebuild".
func (e *ProtocolError) Error() string {
	return fmt.Sprintf("protocol %d not supported; run hvm rebuild", e.Protocol)
}

// Is reports whether target is ErrProtocol.
func (e *ProtocolError) Is(target error) bool {
	return target == ErrProtocol
}

// ErrRefused reports a CONNECT that Firecracker did not answer with OK (no
// listener in the guest, or the VM is gone).
var ErrRefused = errors.New("vsock connection refused")

// Dial connects to guest port port through Firecracker's vsock Unix socket at
// socketPath, which must be a socket owned by uid. The CONNECT reply is
// awaited for at most 5 s, until ctx's deadline if that is earlier, or until
// ctx is cancelled, which fails with ctx's error. The returned conn has no
// deadline set.
func Dial(ctx context.Context, socketPath string, uid int, port uint32) (net.Conn, error) {
	conn, err := connect(ctx, socketPath, uid)
	if err != nil {
		return nil, err
	}
	refused := func(err error) error {
		_ = conn.Close()
		switch {
		case err == nil, errors.Is(err, io.EOF):
			return fmt.Errorf("vsock connect port %d: %w", port, ErrRefused)
		case errors.Is(err, os.ErrDeadlineExceeded) && ctx.Err() != nil:
			return fmt.Errorf("vsock: no reply: %w", ctx.Err())
		case errors.Is(err, os.ErrDeadlineExceeded):
			return fmt.Errorf("vsock: no reply within 5s: %w", err)
		default:
			return fmt.Errorf("vsock connect port %d: %w: %v", port, ErrRefused, err)
		}
	}
	if err := conn.SetDeadline(deadline(ctx, replyTimeout)); err != nil {
		return nil, refused(err)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()
	if _, err := fmt.Fprintf(conn, "CONNECT %d\n", port); err != nil {
		return nil, refused(err)
	}
	br := bufio.NewReader(conn)
	line, err := br.ReadSlice('\n') // bounded by the reader's buffer
	if err != nil {
		return nil, refused(err)
	}
	if !okReply(string(line)) {
		return nil, refused(nil)
	}
	// Once stop reports the AfterFunc will not run, clearing the deadline
	// cannot be undone by it; if it already ran, ctx is done.
	if !stop() {
		_ = conn.Close()
		return nil, fmt.Errorf("vsock connect port %d: %w", port, ctx.Err())
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, refused(err)
	}
	return &bufferedConn{Conn: conn, r: br}, nil
}

// connect checks that socketPath is a socket owned by uid, without following
// a symlink, and connects to that very inode.
func connect(ctx context.Context, socketPath string, uid int) (net.Conn, error) {
	fd, err := unix.Open(socketPath, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ELOOP) {
		return nil, fmt.Errorf("vsock %s: is a symlink", socketPath)
	}
	if err != nil {
		return nil, fmt.Errorf("vsock %s: %w", socketPath, err)
	}
	defer unix.Close(fd)

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, fmt.Errorf("vsock %s: %w", socketPath, err)
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFSOCK:
	case unix.S_IFLNK: // O_PATH|O_NOFOLLOW opens the link itself, no ELOOP
		return nil, fmt.Errorf("vsock %s: is a symlink", socketPath)
	default:
		return nil, fmt.Errorf("vsock %s: not a socket", socketPath)
	}
	if int(st.Uid) != uid {
		return nil, fmt.Errorf("vsock %s: owned by uid %d, want %d", socketPath, st.Uid, uid)
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", fmt.Sprintf("/proc/self/fd/%d", fd))
	if err != nil {
		return nil, fmt.Errorf("vsock %s: %w", socketPath, err)
	}
	return conn, nil
}

// okReply reports whether line is exactly "OK <digits>\n".
func okReply(line string) bool {
	rest, ok := strings.CutPrefix(line, "OK ")
	if !ok {
		return false
	}
	digits, ok := strings.CutSuffix(rest, "\n")
	if !ok || digits == "" {
		return false
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// Hello reads the agent's Hello frame from conn, under a 5 s deadline or
// ctx's if earlier, and checks its protocol; ctx's cancellation ends the wait
// with ctx's error. A protocol other than wire.Protocol is a *ProtocolError.
func Hello(ctx context.Context, conn net.Conn) (wire.Hello, error) {
	if err := conn.SetReadDeadline(deadline(ctx, replyTimeout)); err != nil {
		return wire.Hello{}, fmt.Errorf("hello: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetReadDeadline(time.Now()) })
	defer stop()
	f, err := wire.NewDecoder(conn).Read()
	if errors.Is(err, os.ErrDeadlineExceeded) && ctx.Err() != nil {
		return wire.Hello{}, fmt.Errorf("hello: %w", ctx.Err())
	}
	if err != nil {
		return wire.Hello{}, fmt.Errorf("hello: %w", err)
	}
	// As in Dial: past stop, the AfterFunc cannot reset the cleared deadline.
	if !stop() {
		return wire.Hello{}, fmt.Errorf("hello: %w", ctx.Err())
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		return wire.Hello{}, fmt.Errorf("hello: %w", err)
	}
	if f.Type != wire.TypeHello {
		return wire.Hello{}, fmt.Errorf("hello: expected hello, got %s", f.Type)
	}
	var h wire.Hello
	if err := f.Unmarshal(&h); err != nil {
		return wire.Hello{}, fmt.Errorf("hello: %w", err)
	}
	if h.Protocol != wire.Protocol {
		return wire.Hello{}, &ProtocolError{Protocol: h.Protocol}
	}
	return h, nil
}

// Probe is Dial, Hello, Close on wire.Port: it reports whether the agent
// answers with the protocol hvmd speaks.
func Probe(ctx context.Context, socketPath string, uid int) error {
	conn, err := Dial(ctx, socketPath, uid, wire.Port)
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = Hello(ctx, conn)
	return err
}

// ConnectError is the agent's Error answer to a Connect, as in
// "connect 127.0.0.1:22: connection refused".
type ConnectError struct{ Message string }

// Error returns the agent's message.
func (e *ConnectError) Error() string { return e.Message }

// Connect sends Connect{port} on conn, past its Hello, and waits under
// replyTimeout, or ctx's deadline if earlier, for the answer: nil on
// Connected, after which conn is a raw byte pipe; a *ConnectError on
// Error; "connect: expected connected, got <type>" on anything else.
// ctx's cancellation ends the wait with ctx's error. The answer is read
// frame by frame off conn itself, so on Connected nothing past it has been
// consumed, and conn is left with no deadline set.
func Connect(ctx context.Context, conn net.Conn, port int) error {
	if err := conn.SetDeadline(deadline(ctx, replyTimeout)); err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()
	f, err := connectExchange(conn, port)
	if errors.Is(err, os.ErrDeadlineExceeded) && ctx.Err() != nil {
		return fmt.Errorf("connect: %w", ctx.Err())
	}
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	// As in Dial: past stop, the AfterFunc cannot reset the cleared deadline.
	if !stop() {
		return fmt.Errorf("connect: %w", ctx.Err())
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	switch f.Type {
	case wire.TypeConnected:
		return nil
	case wire.TypeError:
		var e wire.Error
		if err := f.Unmarshal(&e); err != nil {
			return fmt.Errorf("connect: %w", err)
		}
		return &ConnectError{Message: e.Message}
	default:
		return fmt.Errorf("connect: expected connected, got %s", f.Type)
	}
}

// connectExchange writes the Connect frame for port on conn and reads the
// answer with an unbuffered decoder.
func connectExchange(conn net.Conn, port int) (wire.Frame, error) {
	if err := wire.NewEncoder(conn).WriteJSON(wire.TypeConnect, wire.Connect{Port: port}); err != nil {
		return wire.Frame{}, err
	}
	return wire.NewDecoder(conn).Read()
}

// ProbeConnect is Dial, Hello, Connect, Close: it reports whether the
// guest accepts connections on port.
func ProbeConnect(ctx context.Context, socketPath string, uid int, port int) error {
	conn, err := Dial(ctx, socketPath, uid, wire.Port)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := Hello(ctx, conn); err != nil {
		return err
	}
	return Connect(ctx, conn, port)
}

// SetupError is the agent's Error answer to a Setup.
type SetupError struct{ Message string }

// Error returns the agent's message, as in "mount /home: no such device".
func (e *SetupError) Error() string { return e.Message }

// Setup is Dial, Hello, Setup, Close: it sends req, asking the agent to
// mount its mounts in order and write its secrets for its user, and waits
// under replyTimeout, or ctx's deadline if earlier, for the
// answer: nil on Done, a *SetupError on Error, "setup: expected done, got
// <type>" on anything else. ctx's cancellation ends the wait with ctx's
// error.
func Setup(ctx context.Context, socketPath string, uid int, req wire.Setup) error {
	msg, refused, err := dialRequest(ctx, socketPath, uid, wire.TypeSetup, req, "setup", replyTimeout)
	if refused {
		return &SetupError{Message: msg}
	}
	return err
}

// FreezeError is the agent's Error answer to a Freeze.
type FreezeError struct{ Message string }

// Error returns the agent's message, as in "freeze /home: <errno text>".
func (e *FreezeError) Error() string { return e.Message }

// Freeze is Dial, Hello, Freeze, Close: it sends req, asking the agent to
// sync every filesystem and freeze the ones at its paths in order, and waits
// under freezeTimeout, 60 s rather than the 5 s of the other requests, or
// ctx's deadline if earlier, for the answer: nil on Done, a *FreezeError on
// Error, "freeze: expected done, got <type>" on anything else. ctx's
// cancellation ends the wait with ctx's error. The Dial and the Hello keep
// their 5 s.
func Freeze(ctx context.Context, socketPath string, uid int, req wire.Freeze) error {
	msg, refused, err := dialRequest(ctx, socketPath, uid, wire.TypeFreeze, req, "freeze", freezeTimeout)
	if refused {
		return &FreezeError{Message: msg}
	}
	return err
}

// ThawError is the agent's Error answer to a Thaw.
type ThawError struct{ Message string }

// Error returns the agent's message, as in "thaw /home: <errno text>".
func (e *ThawError) Error() string { return e.Message }

// Thaw is Dial, Hello, Thaw, Close: it sends req, asking the agent to thaw
// the filesystems at its paths in order, and waits under replyTimeout, or
// ctx's deadline if earlier, for the answer: nil on Done, a *ThawError on
// Error, "thaw: expected done, got <type>" on anything else. ctx's
// cancellation ends the wait with ctx's error.
func Thaw(ctx context.Context, socketPath string, uid int, req wire.Thaw) error {
	msg, refused, err := dialRequest(ctx, socketPath, uid, wire.TypeThaw, req, "thaw", replyTimeout)
	if refused {
		return &ThawError{Message: msg}
	}
	return err
}

// dialRequest is Dial, Hello, oneRequest under budget, Close. refused
// reports an Error answer, which carries msg; Done is "", false and nil; any
// other outcome is an error: Dial's and Hello's as they are, the others
// prefixed with what.
func dialRequest(ctx context.Context, socketPath string, uid int, typ wire.Type, req any, what string, budget time.Duration) (msg string, refused bool, err error) {
	conn, err := Dial(ctx, socketPath, uid, wire.Port)
	if err != nil {
		return "", false, err
	}
	defer conn.Close()
	if _, err := Hello(ctx, conn); err != nil {
		return "", false, err
	}
	f, err := oneRequest(ctx, conn, typ, req, what, budget)
	if err != nil || f.Type == wire.TypeDone {
		return "", false, err
	}
	var e wire.Error
	if err := f.Unmarshal(&e); err != nil {
		return "", false, fmt.Errorf("%s: %w", what, err)
	}
	return e.Message, true, nil
}

// oneRequest sends req as a frame of type typ on conn, past its Hello, and
// waits under budget, or ctx's deadline if earlier, for the answer,
// which it returns when it is Done or Error. Any other answer is "<what>:
// expected done, got <type>", and a failure to send or read is prefixed with
// what too. ctx's cancellation ends the wait with ctx's error.
func oneRequest(ctx context.Context, conn net.Conn, typ wire.Type, req any, what string, budget time.Duration) (wire.Frame, error) {
	if err := conn.SetDeadline(deadline(ctx, budget)); err != nil {
		return wire.Frame{}, fmt.Errorf("%s: %w", what, err)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()
	f, err := exchange(conn, typ, req)
	if errors.Is(err, os.ErrDeadlineExceeded) && ctx.Err() != nil {
		return wire.Frame{}, fmt.Errorf("%s: %w", what, ctx.Err())
	}
	if err != nil {
		return wire.Frame{}, fmt.Errorf("%s: %w", what, err)
	}
	if f.Type != wire.TypeDone && f.Type != wire.TypeError {
		return wire.Frame{}, fmt.Errorf("%s: expected done, got %s", what, f.Type)
	}
	return f, nil
}

// exchange writes a frame of type typ carrying req on conn and reads the
// answer.
func exchange(conn net.Conn, typ wire.Type, req any) (wire.Frame, error) {
	if err := wire.NewEncoder(conn).WriteJSON(typ, req); err != nil {
		return wire.Frame{}, err
	}
	return wire.NewDecoder(conn).Read()
}

// deadline returns now + d, or ctx's deadline if that is earlier.
func deadline(ctx context.Context, d time.Duration) time.Time {
	t := time.Now().Add(d)
	if dl, ok := ctx.Deadline(); ok && dl.Before(t) {
		return dl
	}
	return t
}

// bufferedConn is a net.Conn whose reads first drain the bytes its
// bufio.Reader took in during the CONNECT exchange: the agent's Hello may
// already be there.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

// Read returns buffered bytes while there are any, then reads from the
// connection.
func (c *bufferedConn) Read(p []byte) (int, error) {
	if c.r.Buffered() > 0 {
		return c.r.Read(p)
	}
	return c.Conn.Read(p)
}
