package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/guest"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm"
)

// Exec starts req in ownerUID's running workspace name and returns the guest
// side of the session: a stream of wire frames on which the caller sends
// Stdin/StdinEOF and receives Stdout/Stderr/Exit/Error, and which the caller
// closes. Closing it also gives back the owner's place under Quota.Execs.
// An empty argv or a request whose JSON exceeds wire.MaxPayload fails with
// ErrInvalid, before any dial; an owner already at Quota.Execs open sessions
// with ErrQuota, before any dial; a workspace that is not running with
// ErrState, even while another action holds it (so an exec during a start
// reports "workspace is starting"); one whose row says running while another
// action holds it with ErrBusy; dial, hello and protocol failures with
// ErrGuest.
//
// The workspace lock is held only while its state is checked, not for the
// session, so a Stop can proceed while an exec runs.
func (m *Manager) Exec(ctx context.Context, ownerUID int, name string, req wire.ExecRequest) (io.ReadWriteCloser, error) {
	if len(req.Argv) == 0 {
		return nil, fmt.Errorf("%w: exec: argv must not be empty", ErrInvalid)
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("exec: encode request: %w", err)
	}
	if len(body) > wire.MaxPayload {
		return nil, fmt.Errorf("%w: exec: request over %d bytes", ErrInvalid, wire.MaxPayload)
	}
	if err := m.claimExec(ownerUID); err != nil {
		return nil, err
	}
	conn, err := m.openExec(ctx, ownerUID, name, body)
	if err != nil {
		m.releaseExec(ownerUID)
		return nil, err
	}
	return &execStream{ReadWriteCloser: conn, release: func() { m.releaseExec(ownerUID) }}, nil
}

// openExec dials the agent of ownerUID's running workspace name, says hello
// and sends the Exec frame carrying body, returning the connection.
func (m *Manager) openExec(ctx context.Context, ownerUID int, name string, body []byte) (io.ReadWriteCloser, error) {
	w, err := m.runningWorkspace(ctx, ownerUID, name)
	if err != nil {
		return nil, err
	}
	jc := m.jailConfig(w)
	jail, err := vmm.JailFor(jc)
	if err != nil {
		return nil, fmt.Errorf("exec: %w", err)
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
	if err := wire.NewEncoder(conn).Write(wire.Frame{Type: wire.TypeExec, Payload: body}); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: %w", ErrGuest, err)
	}
	return conn, nil
}

// claimExec counts one more open exec for ownerUID, failing with
// "quota exceeded: execs: <n> open" (n = already open) when one more would
// pass cfg.Quota.Execs; 0 is no limit.
func (m *Manager) claimExec(ownerUID int) error {
	m.execMu.Lock()
	defer m.execMu.Unlock()
	n := m.execs[ownerUID]
	if limit := m.cfg.Quota.Execs; limit > 0 && n+1 > limit {
		return fmt.Errorf("%w: execs: %d open", ErrQuota, n)
	}
	m.execs[ownerUID] = n + 1
	return nil
}

// releaseExec gives back a slot claimExec took.
func (m *Manager) releaseExec(ownerUID int) {
	m.execMu.Lock()
	defer m.execMu.Unlock()
	if m.execs[ownerUID]--; m.execs[ownerUID] <= 0 {
		delete(m.execs, ownerUID)
	}
}

// execStream is what Exec returns: the guest connection, whose Close also
// releases the owner's slot. Both happen once; a second Close returns nil.
type execStream struct {
	io.ReadWriteCloser
	release func()
	once    sync.Once
}

// Close closes the guest connection and releases the owner's slot, the
// first time; later calls return nil.
func (s *execStream) Close() error {
	var err error
	s.once.Do(func() {
		err = s.ReadWriteCloser.Close()
		s.release()
	})
	return err
}

// runningWorkspace returns ownerUID's workspace name under the workspace lock,
// failing with ErrState unless it is running. When another action holds the
// lock it reads the row without it: a row that is not running fails with
// ErrState for its state, one that is with the lock's ErrBusy.
func (m *Manager) runningWorkspace(ctx context.Context, ownerUID int, name string) (store.Workspace, error) {
	unlock, err := m.lock(ownerUID, name)
	if errors.Is(err, ErrBusy) {
		w, gerr := m.st.Get(ctx, ownerUID, name)
		if gerr != nil {
			return store.Workspace{}, gerr
		}
		if w.State != store.StateRunning {
			return store.Workspace{}, stateError(w.State)
		}
		return store.Workspace{}, err
	}
	if err != nil {
		return store.Workspace{}, err
	}
	defer unlock()
	w, err := m.st.Get(ctx, ownerUID, name)
	if err != nil {
		return store.Workspace{}, err
	}
	if w.State != store.StateRunning {
		return store.Workspace{}, stateError(w.State)
	}
	return w, nil
}
