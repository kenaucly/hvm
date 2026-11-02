package manager

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/guest"
	"github.com/kenaucly/hvm/secrets"
	"github.com/kenaucly/hvm/storage"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm"
)

// SetSecrets replaces ownerUID's workspace name's secrets and, when it
// runs, delivers them at once. A list secrets.Check refuses fails with
// ErrInvalid before anything else; another action on the workspace with
// ErrBusy. Delivery sends the Setup a start would send, once, under
// guest.Setup's reply timeout, and runs to the end even if ctx is
// cancelled. The Setup is built from the rows just written, in name order
// as a start reads them, so only the guest can fail a delivery. The store
// is the truth: a failed delivery leaves the new rows in place, for the
// next start to deliver, and fails with ErrGuest as "secrets stored;
// delivery failed: <message>; they apply at the next start", or, for an
// agent of another protocol, as "secrets stored; the guest agent is too old
// to take them; stop the workspace and run hvm rebuild".
//
// After a delivery to a running workspace, still under its lock, the
// workspace's on_secrets hook runs as runHook runs it, taking ctx, its marker
// lines and output going to log; a stopped or suspended workspace stores and
// runs nothing. A *HookError is returned as "<error>; secrets delivered", an
// interrupted or unreachable hook's error as runHook words it, each with the
// workspace.
//
// The bool reports an unchanged set: when the rows of list, in name order,
// equal the stored ones by secretsEqual, whatever the workspace's state,
// SetSecrets stores, delivers and runs nothing and returns the workspace.
func (m *Manager) SetSecrets(ctx context.Context, ownerUID int, name string, list []api.Secret, log io.Writer) (api.Workspace, bool, error) {
	rows, err := secretRows(list)
	if err != nil {
		return api.Workspace{}, false, err
	}
	slices.SortFunc(rows, func(a, b store.Secret) int { return strings.Compare(a.Name, b.Name) })
	unlock, err := m.lock(ownerUID, name)
	if err != nil {
		return api.Workspace{}, false, err
	}
	defer unlock()
	w, err := m.st.Get(ctx, ownerUID, name)
	if err != nil {
		return api.Workspace{}, false, err
	}
	stored, err := m.st.Secrets(ctx, w.ID)
	if err != nil {
		return api.Workspace{}, false, fmt.Errorf("secrets: %w", err)
	}
	slices.SortFunc(stored, func(a, b store.Secret) int { return strings.Compare(a.Name, b.Name) })
	if secretsEqual(rows, stored) {
		return m.toAPI(ctx, w), true, nil
	}
	// Detach from the request: once the rows are replaced, a client that
	// goes away must not cut the delivery short.
	bg := context.WithoutCancel(ctx)
	if err := m.st.ReplaceSecrets(bg, w.ID, rows); err != nil {
		return api.Workspace{}, false, err
	}
	if w.State == store.StateRunning {
		if err := m.deliver(bg, w, setupFromRows(w, rows)); err != nil {
			msg := err.Error()
			var se *guest.SetupError
			if errors.As(err, &se) {
				msg = se.Message
			}
			return api.Workspace{}, false, &deliveryError{msg: msg, old: errors.Is(err, guest.ErrProtocol)}
		}
	}
	var herr error
	if w.State == store.StateRunning {
		herr = m.runHook(ctx, w, hookOnSecrets, w.Hooks.OnSecrets, log)
	}
	w, err = m.st.GetByID(bg, w.ID)
	if err != nil {
		return api.Workspace{}, false, errors.Join(herr, err)
	}
	var he *HookError
	if errors.As(herr, &he) {
		return m.toAPI(bg, w), false, fmt.Errorf("%w; secrets delivered", herr)
	}
	return m.toAPI(bg, w), false, herr
}

// secretsEqual reports whether the secret rows a and b, each in name order,
// are the same set: the same names with the same value bytes, a nil and an
// empty value alike, export flag, ssh_key flag, path, owner and mode.
func secretsEqual(a, b []store.Secret) bool {
	return slices.EqualFunc(a, b, func(x, y store.Secret) bool {
		return x.Name == y.Name && bytes.Equal(x.Value, y.Value) && x.Export == y.Export &&
			x.SSHKey == y.SSHKey && x.Path == y.Path && x.Owner == y.Owner && x.Mode == y.Mode
	})
}

// deliveryError is SetSecrets' error when the rows were replaced but the
// running guest did not take them; it reads as the spec words it and wraps
// ErrGuest, so hvmd answers 502. old marks an agent of another protocol,
// which no later start feeds either: the workspace needs a rebuild.
type deliveryError struct {
	msg string
	old bool
}

func (e *deliveryError) Error() string {
	if e.old {
		return "secrets stored; the guest agent is too old to take them; stop the workspace and run hvm rebuild"
	}
	return "secrets stored; delivery failed: " + e.msg + "; they apply at the next start"
}

func (e *deliveryError) Unwrap() error { return ErrGuest }

// deliver sends running workspace w the Setup req, once.
func (m *Manager) deliver(ctx context.Context, w store.Workspace, req wire.Setup) error {
	jc := m.jailConfig(w)
	jail, err := vmm.JailFor(jc)
	if err != nil {
		return err
	}
	path, owner := m.cfg.VsockSocket(jail, jc.UID)
	return guest.Setup(ctx, path, owner, req)
}

// setupRequest reads workspace w's secrets and builds the Setup a start
// sends from them with setupFromRows.
func (m *Manager) setupRequest(ctx context.Context, w store.Workspace) (wire.Setup, error) {
	rows, err := m.st.Secrets(ctx, w.ID)
	if err != nil {
		return wire.Setup{}, fmt.Errorf("secrets: %w", err)
	}
	return setupFromRows(w, rows), nil
}

// setupFromRows builds the Setup for workspace w with secret rows rows, in
// their order: the data mount, the secrets with their copies' paths, owners
// and modes, the default user and the identity. A stored mode that does not
// parse as octal, which secrets.Check keeps out, is logged and sent as 0,
// the agent's default.
func setupFromRows(w store.Workspace, rows []store.Secret) wire.Setup {
	req := wire.Setup{User: w.DefaultUser, Identity: identityOf(w)}
	if hasData(w) {
		req.Mounts = []wire.Mount{{Label: storage.DataLabel, Path: w.DataMount}}
	}
	for _, s := range rows {
		var mode uint64
		if s.Mode != "" {
			var err error
			if mode, err = strconv.ParseUint(s.Mode, 8, 32); err != nil {
				slog.Error("secret mode does not parse", "workspace", w.ID, "secret", s.Name, "mode", s.Mode, "err", err)
				mode = 0
			}
		}
		req.Secrets = append(req.Secrets, wire.Secret{Name: s.Name, Export: s.Export, SSHKey: s.SSHKey, Value: s.Value, Path: s.Path, Owner: s.Owner, Mode: uint32(mode)})
	}
	return req
}

// identityOf returns the identity workspace w's guest carries, the one
// Finalize baked into its root disk: its name and its DNS servers. The
// address is on the kernel command line, not in the identity.
func identityOf(w store.Workspace) wire.Identity {
	return wire.Identity{Hostname: w.Name, DNS: w.DNS}
}

// secretRows checks list with secrets.Check, wrapping its error in
// ErrInvalid, and converts it to store rows.
func secretRows(list []api.Secret) ([]store.Secret, error) {
	if err := secrets.Check(list); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	rows := make([]store.Secret, len(list))
	for i, s := range list {
		rows[i] = store.Secret{Name: s.Name, Export: s.Export, SSHKey: s.SSHKey, Value: s.Value, Path: s.Path, Owner: s.Owner, Mode: s.Mode}
	}
	return rows, nil
}

// secretInfos returns workspace id's secrets as the API reports them,
// without values, in name order; always a non-nil slice.
func (m *Manager) secretInfos(ctx context.Context, id string) ([]api.SecretInfo, error) {
	rows, err := m.st.Secrets(ctx, id)
	if err != nil {
		return []api.SecretInfo{}, err
	}
	out := make([]api.SecretInfo, len(rows))
	for i, s := range rows {
		out[i] = api.SecretInfo{Name: s.Name, Export: s.Export, SSHKey: s.SSHKey, Path: s.Path, Owner: s.Owner, Mode: s.Mode}
	}
	return out, nil
}
