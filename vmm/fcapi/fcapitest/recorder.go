// Package fcapitest provides a fake Firecracker API server for tests. It
// listens on a Unix socket, records each request it receives, and answers
// with a fixed status and body, through a handler of the test's own, or as a
// machine that follows Firecracker's states.
package fcapitest

import (
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
)

// Request is one request the Server received.
type Request struct {
	Method string
	Path   string
	Body   string
}

// Line returns the request as "METHOD /path", e.g. "PUT /drives/rootfs".
func (r Request) Line() string { return r.Method + " " + r.Path }

// Server is a recording fake of the Firecracker API.
type Server struct {
	// Socket is the path of the Unix socket the server listens on.
	Socket string

	t       testing.TB
	mu      sync.Mutex
	reqs    []Request
	refused map[string]answer // by request line, see Refuse
	hooks   map[string]func() // by request line, see Hook

	// The machine's state, kept only by a Server from NewMachine.
	state      string
	configured bool

	// The balloon of a Server from NewMachine, see PUT /balloon,
	// StallBalloon and SetGuestMemory.
	balloon       bool
	balloonTarget int
	stalled       bool
	stallMiB      int
	guest         guestMemory
}

// guestMemory is the guest's memory figures a balloon reports, in MiB.
type guestMemory struct {
	totalMiB, freeMiB, availableMiB, cachesMiB int
}

// answer is a status and body a Server sends in place of its handler's.
type answer struct {
	status int
	body   string
}

// NewRecorder starts a Server that answers every request with status and an
// empty body. The server is closed when the test ends.
func NewRecorder(t testing.TB, status int) *Server {
	t.Helper()
	return NewRecorderBody(t, status, "")
}

// NewRecorderBody starts a Server that answers every request with status and
// body. The server is closed when the test ends.
func NewRecorderBody(t testing.TB, status int, body string) *Server {
	t.Helper()
	return NewRecorderFunc(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
}

// NewRecorderFunc starts a Server that records each request, then lets h
// answer it; a handler that writes nothing answers 200 with an empty body.
// The request body h sees has already been read. The server is closed when
// the test ends.
func NewRecorderFunc(t testing.TB, h http.HandlerFunc) *Server {
	t.Helper()
	return start(t, func(_ *Server, w http.ResponseWriter, r *http.Request, _ string) { h(w, r) }, "")
}

// start starts a Server in the given state that records each request and
// answers it as Refuse says or, for any other request, through h, which
// receives the request body already read.
func start(t testing.TB, h func(s *Server, w http.ResponseWriter, r *http.Request, body string), state string) *Server {
	t.Helper()
	s := &Server{Socket: filepath.Join(t.TempDir(), "fc.sock"), t: t, state: state}
	ln, err := net.Listen("unix", s.Socket)
	if err != nil {
		t.Fatalf("fcapitest: listen on %s: %v", s.Socket, err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		req := Request{Method: r.Method, Path: r.URL.Path, Body: string(b)}
		s.mu.Lock()
		s.reqs = append(s.reqs, req)
		a, refused := s.refused[req.Line()]
		hook := s.hooks[req.Line()]
		s.mu.Unlock()
		reply := func(w http.ResponseWriter) {
			if refused {
				w.WriteHeader(a.status)
				_, _ = io.WriteString(w, a.body)
				return
			}
			h(s, w, r, req.Body)
		}
		if hook == nil {
			reply(w)
			return
		}
		// Answer into a buffer, so that the hook runs once the answer,
		// and any change of state, is made and before the client sees it.
		buf := httptest.NewRecorder()
		reply(buf)
		hook()
		maps.Copy(w.Header(), buf.Header())
		w.WriteHeader(buf.Code)
		_, _ = w.Write(buf.Body.Bytes())
	}))
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return s
}

// Hook makes every later request whose Line equals line call fn after it is
// answered, as Refuse says or as usual, including any change to a machine's
// state, and before the answer is sent, so a test can act at the moment the
// request is handled or hold its answer back. fn runs outside the server's
// lock. A nil fn removes the hook.
func (s *Server) Hook(line string, fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if fn == nil {
		delete(s.hooks, line)
		return
	}
	if s.hooks == nil {
		s.hooks = make(map[string]func())
	}
	s.hooks[line] = fn
}

// Lines returns every recorded request as "METHOD /path", in arrival order.
func (s *Server) Lines() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	lines := make([]string, len(s.reqs))
	for i, r := range s.reqs {
		lines[i] = r.Line()
	}
	return lines
}

// At returns the i-th recorded request, failing the test if there is none.
func (s *Server) At(i int) Request {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if i < 0 || i >= len(s.reqs) {
		s.t.Fatalf("fcapitest: no request %d (recorded %d)", i, len(s.reqs))
	}
	return s.reqs[i]
}

// Last returns the most recent request, failing the test if there is none.
func (s *Server) Last() Request {
	s.t.Helper()
	s.mu.Lock()
	n := len(s.reqs)
	s.mu.Unlock()
	return s.At(n - 1)
}
