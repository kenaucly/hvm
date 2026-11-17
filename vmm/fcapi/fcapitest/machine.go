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
// loaded only into a fresh, unconfigured one. A balloon is installed only
// before the start, and PATCH /balloon and GET /balloon/statistics need one.
// A call the state does not allow answers 400 with a fault message, GET /
// reports the state, GET /version answers 200, and anything else answers
// 204. The server is closed when the test ends.
func NewMachine(t testing.TB) *Server {
	t.Helper()
	return start(t, machine, notStarted)
}

// State returns the state of a Server from NewMachine: "Not started",
// "Running" or "Paused".
func (s *Server) State() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// Configured reports whether a PUT to /machine-config, /boot-source,
// /drives/, /network-interfaces/, /vsock or /balloon reached a Server from
// NewMachine.
func (s *Server) Configured() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.configured
}

// SetGuestMemory sets the guest's memory figures, in MiB, that GET
// /balloon/statistics reports in bytes on a Server from NewMachine; they are
// all 0 until set.
func (s *Server) SetGuestMemory(totalMiB, freeMiB, availableMiB, cachesMiB int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.guest = guestMemory{totalMiB: totalMiB, freeMiB: freeMiB, availableMiB: availableMiB, cachesMiB: cachesMiB}
}

// StallBalloon makes the balloon of a Server from NewMachine stop growing at
// maxMiB, as a guest that cannot give up more memory would: its actual size
// is its target or maxMiB, whichever is lower.
func (s *Server) StallBalloon(maxMiB int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stalled = true
	s.stallMiB = maxMiB
}

// BalloonTarget returns the target size of the balloon of a Server from
// NewMachine and whether a PUT /balloon installed one.
func (s *Server) BalloonTarget() (mib int, installed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.balloonTarget, s.balloon
}

// Refuse makes every later request whose Line equals line answer status and
// body instead, leaving the machine's state alone, so a test scripts one
// failure. A status of 0 removes the refusal, so line is answered as usual
// again.
func (s *Server) Refuse(line string, status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if status == 0 {
		delete(s.refused, line)
		return
	}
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
	case line == "PUT /balloon":
		if s.state != notStarted {
			fault(w, "the balloon device can be installed only before the microvm starts")
			return
		}
		s.balloon, s.balloonTarget, s.configured = true, balloonAmount(body), true
		w.WriteHeader(http.StatusNoContent)
	case line == "PATCH /balloon":
		if !s.balloon {
			fault(w, "no balloon device is installed")
			return
		}
		s.balloonTarget = balloonAmount(body)
		w.WriteHeader(http.StatusNoContent)
	case line == "GET /balloon/statistics":
		if !s.balloon {
			fault(w, "no balloon device is installed")
			return
		}
		actual := s.balloonTarget
		if s.stalled && s.stallMiB < actual {
			actual = s.stallMiB
		}
		st, _ := json.Marshal(map[string]int64{
			"target_mib":       int64(s.balloonTarget),
			"actual_mib":       int64(actual),
			"free_memory":      int64(s.guest.freeMiB) << 20,
			"total_memory":     int64(s.guest.totalMiB) << 20,
			"available_memory": int64(s.guest.availableMiB) << 20,
			"disk_caches":      int64(s.guest.cachesMiB) << 20,
		})
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(st)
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

// balloonAmount reads amount_mib from the body of PUT or PATCH /balloon, 0
// when it is missing or the body is not JSON.
func balloonAmount(body string) int {
	var b struct {
		AmountMiB int `json:"amount_mib"`
	}
	_ = json.Unmarshal([]byte(body), &b)
	return b.AmountMiB
}

// fault answers 400 with a Firecracker fault message.
func fault(w http.ResponseWriter, why string) {
	b, _ := json.Marshal(map[string]string{"fault_message": why})
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write(b)
}
