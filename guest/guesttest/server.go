// Package guesttest fakes Firecracker's vsock Unix socket for tests of
// hvmd's side of the guest link: a Server answers the CONNECT handshake and
// hands each connection to a handler that plays the guest agent.
package guesttest

import (
	"encoding/json"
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
	requests []wire.Type
	setups   []wire.Setup
	freezes  []wire.Freeze
	thaws    []wire.Thaw
}

// Listen starts a Server that serves each connection with h after the
// handshake, closing the connection when h returns. nil h closes at once (a
// port nobody listens on: no OK is sent, the connection is just closed). The
// Server is closed by t.Cleanup, which also closes the connections still
// open and waits for their handlers to return.
func Listen(t testing.TB, h func(port uint32, conn net.Conn)) *Server {
	t.Helper()
	return listen(t, &Server{}, h)
}

// listen is Listen on s, so that h may refer to s.
func listen(t testing.TB, s *Server, h func(port uint32, conn net.Conn)) *Server {
	t.Helper()
	s.Socket = filepath.Join(t.TempDir(), "v.sock")
	s.h = h
	s.conns = map[net.Conn]struct{}{}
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
// answers a Setup, a Freeze or a Thaw with Done and a Connect with
// Connected, then reads until the peer closes. It stands in for an agent
// whose sessions never end and lets a start's setup and sshd probe succeed.
func HoldOpen(conn net.Conn) {
	f, err := wire.NewDecoder(conn).Read()
	if err != nil {
		return
	}
	if !answer(conn, f, nil) {
		return
	}
	_, _ = io.Copy(io.Discard, conn)
}

// Mounting returns a Server standing in for an agent that greets with
// hello, records the request after it, answers a Setup, a Freeze or a Thaw
// with Done and a Connect with Connected, then reads until the peer closes.
func Mounting(t testing.TB, hello wire.Hello) *Server {
	t.Helper()
	return mounting(t, hello, nil)
}

// FailingSetup is Mounting whose Setup answer is Error{msg}.
func FailingSetup(t testing.TB, hello wire.Hello, msg string) *Server {
	t.Helper()
	return mounting(t, hello, map[wire.Type]wire.Frame{wire.TypeSetup: errorFrame(t, msg)})
}

// FailingFreeze is Mounting whose Freeze answer is Error{msg}.
func FailingFreeze(t testing.TB, hello wire.Hello, msg string) *Server {
	t.Helper()
	return mounting(t, hello, map[wire.Type]wire.Frame{wire.TypeFreeze: errorFrame(t, msg)})
}

// FailingThaw is Mounting whose Thaw answer is Error{msg}.
func FailingThaw(t testing.TB, hello wire.Hello, msg string) *Server {
	t.Helper()
	return mounting(t, hello, map[wire.Type]wire.Frame{wire.TypeThaw: errorFrame(t, msg)})
}

// errorFrame returns an Error frame carrying msg.
func errorFrame(t testing.TB, msg string) wire.Frame {
	t.Helper()
	payload, err := json.Marshal(wire.Error{Message: msg})
	if err != nil {
		t.Fatalf("guesttest: %v", err)
	}
	return wire.Frame{Type: wire.TypeError, Payload: payload}
}

// mounting returns a Server whose agent records the type of each request,
// and the payload of each Setup, Freeze and Thaw, and answers it as answer
// does with replies.
func mounting(t testing.TB, hello wire.Hello, replies map[wire.Type]wire.Frame) *Server {
	t.Helper()
	s := &Server{}
	return listen(t, s, Agent(hello, func(conn net.Conn) {
		f, err := wire.NewDecoder(conn).Read()
		if err != nil {
			return
		}
		s.record(f)
		if !answer(conn, f, replies) {
			return
		}
		_, _ = io.Copy(io.Discard, conn)
	}))
}

// record notes the request f: its type and, for a Setup, a Freeze or a
// Thaw whose payload decodes, the payload.
func (s *Server) record(f wire.Frame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, f.Type)
	switch f.Type {
	case wire.TypeSetup:
		var req wire.Setup
		if f.Unmarshal(&req) == nil {
			s.setups = append(s.setups, req)
		}
	case wire.TypeFreeze:
		var req wire.Freeze
		if f.Unmarshal(&req) == nil {
			s.freezes = append(s.freezes, req)
		}
	case wire.TypeThaw:
		var req wire.Thaw
		if f.Unmarshal(&req) == nil {
			s.thaws = append(s.thaws, req)
		}
	}
}

// answer writes the reply to the request f on conn: replies[f.Type] when
// there is one, else Done to a Setup, a Freeze or a Thaw, Connected to a
// Connect and nothing to anything else. It reports whether the write, if
// any, succeeded.
func answer(conn net.Conn, f wire.Frame, replies map[wire.Type]wire.Frame) bool {
	reply, ok := replies[f.Type]
	if !ok {
		switch f.Type {
		case wire.TypeSetup, wire.TypeFreeze, wire.TypeThaw:
			reply = wire.Frame{Type: wire.TypeDone}
		case wire.TypeConnect:
			reply = wire.Frame{Type: wire.TypeConnected}
		default:
			return true
		}
	}
	return wire.NewEncoder(conn).Write(reply) == nil
}

// Requests returns the type of every request received so far, in order.
func (s *Server) Requests() []wire.Type {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]wire.Type(nil), s.requests...)
}

// Freezes returns every Freeze request received so far, in order.
func (s *Server) Freezes() []wire.Freeze {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]wire.Freeze(nil), s.freezes...)
}

// Thaws returns every Thaw request received so far, in order.
func (s *Server) Thaws() []wire.Thaw {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]wire.Thaw(nil), s.thaws...)
}

// Setups returns every Setup request received so far, in order.
func (s *Server) Setups() []wire.Setup {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]wire.Setup(nil), s.setups...)
}

// Mounts returns every mount a Setup asked for so far, in order: the mounts
// of Setups, flattened.
func (s *Server) Mounts() []wire.Mount {
	s.mu.Lock()
	defer s.mu.Unlock()
	var mounts []wire.Mount
	for _, req := range s.setups {
		mounts = append(mounts, req.Mounts...)
	}
	return mounts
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
