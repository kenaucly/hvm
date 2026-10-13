package tunnel

import (
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"sync"
	"time"
)

// exitWait is how long the conn gives the ssh process to exit: after a Read
// reaches EOF or a Write fails, before reporting its status, and after Close
// closes its stdin, before killing it.
const exitWait = time.Second

// conn is a net.Conn over the stdio of a running ssh process.
type conn struct {
	cmd  *exec.Cmd
	r    *os.File // the read end of the process's stdout
	w    *os.File // the write end of the process's stdin
	host string   // Dest.Hostname(), for ExitError
	addr addr

	done chan struct{} // closed once the process is reaped
	code int           // the exit status, set before done is closed

	closeOnce sync.Once
}

// newConn returns the conn over cmd, already started, reading r and writing
// w, and reaps cmd in the background.
func newConn(cmd *exec.Cmd, r, w *os.File, dest *url.URL) *conn {
	c := &conn{cmd: cmd, r: r, w: w, host: dest.Hostname(), addr: addr(dest.Host), done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		c.code = cmd.ProcessState.ExitCode()
		close(c.done)
	}()
	return c
}

// Read reads the process's stdout. At EOF it waits up to exitWait for the
// process to exit and returns an *ExitError when its status is not zero.
func (c *conn) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if errors.Is(err, io.EOF) {
		err = c.exitError(err)
	}
	return n, err
}

// Write writes to the process's stdin. On failure it waits up to exitWait
// for the process to exit and returns an *ExitError when its status is not
// zero.
func (c *conn) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if err != nil {
		err = c.exitError(err)
	}
	return n, err
}

// exitError waits up to exitWait for the process to exit and returns an
// *ExitError when its status is not zero, else err.
func (c *conn) exitError(err error) error {
	select {
	case <-c.done:
	case <-time.After(exitWait):
		return err
	}
	if c.code != 0 {
		return &ExitError{Host: c.host, Code: c.code}
	}
	return err
}

// Close closes the process's stdin, gives it exitWait to exit, kills it if
// it has not, and closes its stdout. It always returns nil, and is safe to
// call more than once.
func (c *conn) Close() error {
	c.closeOnce.Do(func() {
		_ = c.w.Close()
		select {
		case <-c.done:
		case <-time.After(exitWait):
			_ = c.cmd.Process.Kill()
			<-c.done
		}
		_ = c.r.Close()
	})
	return nil
}

// LocalAddr returns the destination's address: ssh hides the local one.
func (c *conn) LocalAddr() net.Addr { return c.addr }

// RemoteAddr returns the destination's address.
func (c *conn) RemoteAddr() net.Addr { return c.addr }

// SetDeadline sets the read and write deadlines of the pipes.
func (c *conn) SetDeadline(t time.Time) error {
	return errors.Join(c.r.SetDeadline(t), c.w.SetDeadline(t))
}

// SetReadDeadline sets the deadline of the stdout pipe.
func (c *conn) SetReadDeadline(t time.Time) error { return c.r.SetReadDeadline(t) }

// SetWriteDeadline sets the deadline of the stdin pipe.
func (c *conn) SetWriteDeadline(t time.Time) error { return c.w.SetWriteDeadline(t) }

// addr is the address of a conn: the host[:port] of the ssh URL.
type addr string

// Network returns "ssh".
func (addr) Network() string { return "ssh" }

// String returns the host[:port].
func (a addr) String() string { return string(a) }
