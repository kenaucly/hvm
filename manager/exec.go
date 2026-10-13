package manager

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/guest"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm"
)

// Exec starts req in ownerUID's running workspace name and returns the guest
// side of the session: a stream of wire frames on which the caller sends
// Stdin/StdinEOF and receives Stdout/Stderr/Exit/Error, and which the caller
// closes. A workspace that is not running fails with ErrState; an empty argv
// or a request whose JSON exceeds wire.MaxPayload with ErrInvalid, before
// any dial; dial, hello and protocol failures with ErrGuest.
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

// runningWorkspace returns ownerUID's workspace name under the workspace lock,
// failing with ErrState unless it is running.
func (m *Manager) runningWorkspace(ctx context.Context, ownerUID int, name string) (store.Workspace, error) {
	unlock, err := m.lock(ownerUID, name)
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
