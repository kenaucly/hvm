package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
)

// connectTimeout bounds the dial of a Connect session's guest port.
var connectTimeout = 5 * time.Second

// serveConnect runs a Connect session on conn once Serve has read the
// Connect frame: it dials port on the guest's loopback within
// connectTimeout, answers Connected or Error, then relays raw bytes both
// ways until either side closes. Each direction closes both ends when it
// ends, so the other one ends too. It returns nil after a relay that ended
// and after a request it answered with an Error frame, and ctx.Err() when
// ctx ended the session. The decoder reads exactly one frame at a time and
// buffers nothing, so the relay starts with the first byte after Connect.
func serveConnect(ctx context.Context, conn io.ReadWriteCloser, enc *wire.Encoder, dec *wire.Decoder, port int, closeConn func()) error {
	if port < 1 || port > 65535 {
		return sendError(enc, "port must be 1 to 65535")
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	d := net.Dialer{Timeout: connectTimeout}
	tcp, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return sendError(enc, connectError(addr, err))
	}
	if err := enc.Write(wire.Frame{Type: wire.TypeConnected}); err != nil {
		tcp.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("write connected: %w", err)
	}

	closeBoth := func() {
		closeConn()
		tcp.Close()
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer closeBoth()
		_, _ = io.Copy(tcp, conn)
	}()
	go func() {
		defer wg.Done()
		defer closeBoth()
		_, _ = io.Copy(conn, tcp)
	}()
	wg.Wait()
	return ctx.Err()
}

// connectError is the Error message for a failed dial of addr: the cause
// inside the dial's *net.OpError, and inside that the system call's error
// when there is one, as in "connect 127.0.0.1:22: connection refused" or
// "connect 127.0.0.1:22: i/o timeout", else err's own text.
func connectError(addr string, err error) string {
	var op *net.OpError
	if errors.As(err, &op) {
		err = op.Err
	}
	var se *os.SyscallError
	if errors.As(err, &se) {
		err = se.Err
	}
	return fmt.Sprintf("connect %s: %s", addr, err)
}
