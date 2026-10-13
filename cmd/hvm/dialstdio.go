package main

import (
	"context"
	"io"
	"net"
)

// dialStdio connects to socket and relays stdio until the daemon closes the
// connection, a write to out fails or ctx is done (which closes the
// connection, so the relay returns an error); dial errors read
// "dial unix PATH: ...".
func dialStdio(ctx context.Context, socket string, in io.Reader, out io.Writer) error {
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	return relay(conn, in, out)
}

// relay copies in to conn, half-closing conn when in ends, and conn to out;
// it returns when conn's read side ends (nil) or a write to out fails.
//
// It does not wait for the in-to-conn copier, which may be blocked reading
// in: once relay's caller closes conn, the copier's next write or CloseWrite
// returns net.ErrClosed and the goroutine ends.
func relay(conn *net.UnixConn, in io.Reader, out io.Writer) error {
	go func() {
		io.Copy(conn, in)
		conn.CloseWrite()
	}()
	_, err := io.Copy(out, conn)
	return err
}
