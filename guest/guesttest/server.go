// Package guesttest fakes Firecracker's vsock Unix socket for tests of
// hvmd's side of the guest link: a Server answers the CONNECT handshake and
// hands each connection to a handler that plays the guest agent.
package guesttest

import (
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/kenaucly/hvm/agent/wire"
)

// maxConnectLine bounds the CONNECT line the Server reads.
const maxConnectLine = 64

// Server is a fake of Firecracker's vsock Unix socket for tests: it answers
// "CONNECT <port>\n" with "OK 4000\n" and hands the connection to its
// handler.
type Server struct {
	Socket string // path of the Unix socket, under t.TempDir()

	h  func(port uint32, conn net.Conn)
	ln net.Listener
	wg sync.WaitGroup

	mu       sync.Mutex
	accepted int
	closed   bool
	conns    map[net.Conn]struct{}
}

// Listen starts a Server that serves each connection with h after the
// handshake, closing the connection when h returns. nil h closes at once (a
// port nobody listens on: no OK is sent, the connection is just closed). The
// Server is closed by t.Cleanup, which also closes the connections still
// open and waits for their handlers to return.
func Listen(t testing.TB, h func(port uint32, conn net.Conn)) *Server {
	t.Helper()
	s := &Server{
		Socket: filepath.Join(t.TempDir(), "v.sock"),
		h:      h,
		conns:  map[net.Conn]struct{}{},
	}
	ln, err := net.Listen("unix", s.Socket)
	if err != nil {
		t.Fatalf("guesttest: listen: %v", err)
	}
	s.ln = ln
	s.wg.Add(1)
	go s.accept()
	t.Cleanup(s.close)
	return s
}

// Refusing returns a Server that closes every connection without answering,
// like Firecracker with no guest listener.
func Refusing(t testing.TB) *Server {
	t.Helper()
	return Listen(t, nil)
}

// Agent returns a handler that writes hello then runs serve (which may be
// nil: wait for the peer to close), for a Server standing in for hvm-agent.
func Agent(hello wire.Hello, serve func(conn net.Conn)) func(port uint32, conn net.Conn) {
	return func(_ uint32, conn net.Conn) {
		if err := wire.NewEncoder(conn).WriteJSON(wire.TypeHello, hello); err != nil {
			return
		}
		if serve == nil {
			_, _ = io.Copy(io.Discard, conn)
			return
		}
		serve(conn)
	}
}

// HoldOpen is a serve func for Agent: it reads the frame after Hello,
// answers a Connect with Connected, then reads until the peer closes. It
// stands in for an agent whose sessions never end and lets a start's
// sshd probe succeed.
func HoldOpen(conn net.Conn) {
	f, err := wire.NewDecoder(conn).Read()
	if err != nil {
		return
	}
	if f.Type == wire.TypeConnect {
		if err := wire.NewEncoder(conn).Write(wire.Frame{Type: wire.TypeConnected}); err != nil {
			return
		}
	}
	_, _ = io.Copy(io.Discard, conn)
}

// Connections returns how many connections the Server has accepted so far.
func (s *Server) Connections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.accepted
}

// accept serves connections until the listener is closed.
func (s *Server) accept() {
	defer s.wg.Done()
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.accepted++
		if s.closed {
			s.mu.Unlock()
			_ = c.Close()
			continue
		}
		s.conns[c] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go s.serve(c)
	}
}

// serve runs the handshake on c and then the handler, and closes c.
func (s *Server) serve(c net.Conn) {
	defer s.wg.Done()
	defer func() {
		_ = c.Close()
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
	}()
	if s.h == nil {
		return
	}
	port, ok := readConnect(c)
	if !ok {
		return
	}
	if _, err := io.WriteString(c, "OK 4000\n"); err != nil {
		return
	}
	s.h(port, c)
}

// readConnect reads "CONNECT <port>\n" from c one byte at a time, so nothing
// past the line is consumed before the handler gets c.
func readConnect(c net.Conn) (uint32, bool) {
	var line []byte
	b := make([]byte, 1)
	for len(line) < maxConnectLine {
		if _, err := c.Read(b); err != nil {
			return 0, false
		}
		if b[0] == '\n' {
			rest, ok := strings.CutPrefix(string(line), "CONNECT ")
			if !ok {
				return 0, false
			}
			port, err := strconv.ParseUint(rest, 10, 32)
			if err != nil {
				return 0, false
			}
			return uint32(port), true
		}
		line = append(line, b[0])
	}
	return 0, false
}

// close stops the listener, closes the open connections and waits for every
// handler to return.
func (s *Server) close() {
	_ = s.ln.Close()
	s.mu.Lock()
	s.closed = true
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
}
