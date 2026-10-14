package manager

import (
	"context"
	"fmt"
	"io"

	"github.com/kenaucly/hvm/guest"
)

// sshPort is the one guest port Connect opens.
const sshPort = 22

// Connect opens a byte pipe to port 22 of ownerUID's running workspace
// name and returns it; closing it gives back the session slot. Any other
// port is ErrPort before any dial; quota, state and dial failures as Exec;
// an agent that refuses or answers wrongly is ErrGuest with its message.
//
// Like Exec, Connect never takes the workspace lock, and a connect session
// takes a place under Quota.Sessions as an exec does.
func (m *Manager) Connect(ctx context.Context, ownerUID int, name string, port int) (io.ReadWriteCloser, error) {
	if port != sshPort {
		return nil, ErrPort
	}
	w, err := m.runningWorkspace(ctx, ownerUID, name)
	if err != nil {
		return nil, err
	}
	if err := m.claimSession(ownerUID); err != nil {
		return nil, err
	}
	conn, err := m.openSession(ctx, w)
	if err != nil {
		m.releaseSession(ownerUID)
		return nil, err
	}
	if err := guest.Connect(ctx, conn, port); err != nil {
		_ = conn.Close()
		m.releaseSession(ownerUID)
		// A refusal is the agent's *guest.ConnectError, as in "guest
		// unreachable: connect 127.0.0.1:22: connection refused".
		return nil, fmt.Errorf("%w: %w", ErrGuest, err)
	}
	return &session{ReadWriteCloser: conn, release: func() { m.releaseSession(ownerUID) }}, nil
}
