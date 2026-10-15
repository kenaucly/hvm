package fcapitest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// The states GET / reports.
const (
	notStarted = "Not started"
	running    = "Running"
	paused     = "Paused"
)

// The states PATCH /vm asks for, as fcapi.StatePaused and fcapi.StateResumed
// name them; fcapitest cannot import fcapi, whose tests import fcapitest.
const (
	patchPaused  = "Paused"
	patchResumed = "Resumed"
)

// NewMachine starts a Server that follows Firecracker's state model: a
// microVM starts in "Not started", InstanceStart makes it Running, PATCH /vm
// pauses and resumes it, a snapshot is taken only while it is Paused and
// loaded only into a fresh, unconfigured one. A call the state does not allow
// answers 400 with a fault message, GET / reports the state, GET /version
// answers 200, and anything else answers 204. The server is closed when the
// test ends.
func NewMachine(t testing.TB) *Server {
	t.Helper()
	s := start(t, machine)
	s.mu.Lock()
	s.state = notStarted
	s.mu.Unlock()
	return s
}

// State returns the state of a Server from NewMachine: "Not started",
// "Running" or "Paused".
func (s *Server) State() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// Configured reports whether a PUT to /machine-config, /boot-source,
// /drives/, /network-interfaces/ or /vsock reached a Server from NewMachine.
func (s *Server) Configured() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.configured
}

// Refuse makes every later request whose Line equals line answer status and
// body instead, leaving the machine's state alone, so a test scripts one
// failure.
func (s *Server) Refuse(line string, status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refused == nil {
		s.refused = make(map[string]answer)
	}
	s.refused[line] = answer{status: status, body: body}
}

// machine answers one request as Firecracker would in s's state.
func machine(s *Server, w http.ResponseWriter, r *http.Request, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch line := r.Method + " " + r.URL.Path; {
	case line == "GET /":
		info, _ := json.Marshal(map[string]string{"id": "x", "state": s.state, "vmm_version": "1.17.0"})
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(info)
	case line == "GET /version":
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"firecracker_version":"1.17.0"}`)
	case line == "PUT /actions":
		var a struct {
			ActionType string `json:"action_type"`
		}
		_ = json.Unmarshal([]byte(body), &a)
		if a.ActionType == "InstanceStart" {
			if s.state != notStarted {
				fault(w, "instance is already started")
				return
			}
			s.state = running
		}
		w.WriteHeader(http.StatusNoContent)
	case line == "PATCH /vm":
		var v struct {
			State string `json:"state"`
		}
		_ = json.Unmarshal([]byte(body), &v)
		switch {
		case v.State == patchPaused && s.state == running:
			s.state = paused
		case v.State == patchResumed && s.state == paused:
			s.state = running
		default:
			fault(w, fmt.Sprintf("cannot apply state %q to a microvm in state %q", v.State, s.state))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case line == "PUT /snapshot/create":
		if s.state != paused {
			fault(w, "the microvm is not paused")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case line == "PUT /snapshot/load":
		if s.state != notStarted || s.configured {
			fault(w, "loading a snapshot is allowed only before the microvm is configured or started")
			return
		}
		var l struct {
			ResumeVM bool `json:"resume_vm"`
		}
		_ = json.Unmarshal([]byte(body), &l)
		s.state = paused
		if l.ResumeVM {
			s.state = running
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		if r.Method == http.MethodPut && configures(r.URL.Path) {
			s.configured = true
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// configures reports whether a PUT to path configures a fresh microVM.
func configures(path string) bool {
	switch {
	case path == "/machine-config", path == "/boot-source", path == "/vsock":
		return true
	case strings.HasPrefix(path, "/drives/"), strings.HasPrefix(path, "/network-interfaces/"):
		return true
	}
	return false
}

// fault answers 400 with a Firecracker fault message.
func fault(w http.ResponseWriter, why string) {
	b, _ := json.Marshal(map[string]string{"fault_message": why})
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write(b)
}
