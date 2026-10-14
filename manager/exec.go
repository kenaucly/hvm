package manager

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"sync"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/guest"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm"
)

// Exec starts req in ownerUID's running workspace name and returns the guest
// side of the session: a stream of wire frames on which the caller sends
// Stdin/StdinEOF and receives Stdout/Stderr/Exit/Error, and which the caller
// closes. Closing it also gives back the owner's place under Quota.Sessions.
// An empty req.User runs as the workspace's default user.
// An empty argv or a request whose JSON exceeds wire.MaxPayload fails with
// ErrInvalid, before any dial; an owner already at Quota.Sessions open sessions
// with ErrQuota, before any dial; a workspace that is not running with
// ErrState, even while another action holds it (so an exec during a start
// reports "workspace is starting"); one whose row says running while another
// action holds it with ErrBusy; dial, hello and protocol failures with
// ErrGuest.
//
// Exec never takes the workspace lock, it only checks whether an action
// holds it, so execs cannot collide with each other and a Stop can proceed
// while an exec runs.
func (m *Manager) Exec(ctx context.Context, ownerUID int, name string, req wire.ExecRequest) (io.ReadWriteCloser, error) {
	if len(req.Argv) == 0 {
		return nil, fmt.Errorf("%w: exec: argv must not be empty", ErrInvalid)
	}
	w, err := m.runningWorkspace(ctx, ownerUID, name)
	if err != nil {
		return nil, err
	}
	if req.User == "" {
		req.User = w.DefaultUser
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("exec: encode request: %w", err)
	}
	if len(body) > wire.MaxPayload {
		return nil, fmt.Errorf("%w: exec: request over %d bytes", ErrInvalid, wire.MaxPayload)
	}
	if err := m.claimSession(ownerUID); err != nil {
		return nil, err
	}
	conn, err := m.openSession(ctx, w)
	if err != nil {
		m.releaseSession(ownerUID)
		return nil, err
	}
	if err := wire.NewEncoder(conn).Write(wire.Frame{Type: wire.TypeExec, Payload: body}); err != nil {
		_ = conn.Close()
		m.releaseSession(ownerUID)
		return nil, fmt.Errorf("%w: %w", ErrGuest, err)
	}
	return &session{ReadWriteCloser: conn, release: func() { m.releaseSession(ownerUID) }}, nil
}

// openSession dials w's agent and says hello, returning the connection.
// Dial and hello failures are ErrGuest.
func (m *Manager) openSession(ctx context.Context, w store.Workspace) (net.Conn, error) {
	jc := m.jailConfig(w)
	jail, err := vmm.JailFor(jc)
	if err != nil {
		return nil, fmt.Errorf("session: %w", err)
	}
	path, owner := m.cfg.VsockSocket(jail, jc.UID)
	conn, err := guest.Dial(ctx, path, owner, wire.Port)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrGuest, err)
	}
	if _, err := guest.Hello(ctx, conn); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: %w", ErrGuest, err)
	}
	return conn, nil
}

// claimSession counts one more open session for ownerUID, failing with
// "quota exceeded: sessions: <n> open" (n = already open) when one more
// would pass cfg.Quota.Sessions; 0 is no limit.
func (m *Manager) claimSession(ownerUID int) error {
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	n := m.sessions[ownerUID]
	if limit := m.cfg.Quota.Sessions; limit > 0 && n+1 > limit {
		return fmt.Errorf("%w: sessions: %d open", ErrQuota, n)
	}
	m.sessions[ownerUID] = n + 1
	return nil
}

// releaseSession gives back a slot claimSession took.
func (m *Manager) releaseSession(ownerUID int) {
	m.sessionMu.Lock()
	defer m.sessionMu.Unlock()
	if m.sessions[ownerUID]--; m.sessions[ownerUID] <= 0 {
		delete(m.sessions, ownerUID)
	}
}

// session is what Exec and Connect return: the guest connection, whose
// Close also releases the owner's slot. Both happen once; a second Close
// returns nil.
type session struct {
	io.ReadWriteCloser
	release func()
	once    sync.Once
}

// Close closes the guest connection and releases the owner's slot, the
// first time; later calls return nil.
func (s *session) Close() error {
	var err error
	s.once.Do(func() {
		err = s.ReadWriteCloser.Close()
		s.release()
	})
	return err
}

// runningWorkspace returns ownerUID's workspace name, failing with ErrState
// unless it is running. It does not take the workspace lock: it checks
// whether an action holds it, then reads the row. A row that is not running
// fails with ErrState for its state, even while an action holds the lock; a
// running row an action holds fails with ErrBusy, as lock would.
func (m *Manager) runningWorkspace(ctx context.Context, ownerUID int, name string) (store.Workspace, error) {
	held := m.held(ownerUID, name)
	w, err := m.st.Get(ctx, ownerUID, name)
	if err != nil {
		return store.Workspace{}, err
	}
	if w.State != store.StateRunning {
		return store.Workspace{}, stateError(w.State)
	}
	if held {
		return store.Workspace{}, fmt.Errorf("%w: %s", ErrBusy, name)
	}
	return w, nil
}
