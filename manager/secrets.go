package manager

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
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
// ErrBusy. A changed set whose Setup does not fit one wire frame, as
// checkSetupFrame measures it, fails with ErrInvalid before anything is
// stored or delivered. Delivery sends the Setup a start would send, once,
// under guest.Setup's reply timeout, and runs to the end even if ctx is
// cancelled. The Setup is built from the rows just written, in name order
// as a start reads them, so only the guest can fail a delivery. The store
// is the truth: a failed delivery leaves the new rows in place, for the
// next start to deliver, and fails with ErrGuest as "secrets stored;
// delivery failed: <message>; they apply at the next start", or, for an
// agent of another protocol, as "secrets stored; the guest agent is too old
// to take them; stop the workspace and run hvm rebuild", the protocol the
// agent announced recorded on the row first, as a start records it.
//
// After a delivery to a running workspace, still under its lock, the
// workspace's on_secrets hook runs as runHook runs it, taking ctx, its marker
// lines and output going to log; a stopped or suspended workspace stores and
// runs nothing. A *HookError is returned as "<error>; secrets delivered", an
// interrupted or unreachable hook's error as runHook words it, each with the
// workspace.
//
// Build-only secrets in list are checked with the rest and then dropped, as
// secretRows drops them: they are neither stored nor delivered.
//
// The workspace's SecretsPending flag records a delivery to a running
// workspace that has still to succeed: it is set before the rows are
// replaced and cleared once the delivery and the on_secrets hook both
// succeeded, so a failed write of the rows, a failed delivery, a failed
// hook or an interruption leaves it set. A
// stopped or suspended workspace keeps the flag as it is; the next start
// delivers the rows and, once its other hooks succeeded, runs on_secrets
// and clears the flag when that succeeds too.
//
// The bool reports an unchanged set: when the flag is clear and the rows of
// list, in name order, equal the stored ones by secretsEqual, whatever the
// workspace's state, SetSecrets stores, delivers and runs nothing and
// returns the workspace. With the flag set, the same set is stored,
// delivered and its hook run as a changed one would be.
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
	if !w.SecretsPending && secretsEqual(rows, stored) {
		return m.toAPI(ctx, w), true, nil
	}
	if err := checkSetupFrame(w, rows); err != nil {
		return api.Workspace{}, false, err
	}
	// Detach from the request: once the rows are replaced, a client that
	// goes away must not cut the delivery short.
	bg := context.WithoutCancel(ctx)
	if w.State == store.StateRunning {
		// Set before the rows are replaced and cleared only once the
		// delivery and the hook both succeeded, so no failure in between
		// leaves new rows undelivered behind a clear flag.
		if err := m.st.SetSecretsPending(bg, w.ID, true); err != nil {
			return api.Workspace{}, false, err
		}
	}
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
			derr := error(&deliveryError{msg: msg, old: errors.Is(err, guest.ErrProtocol)})
			// An agent too old to talk to records its protocol, as a
			// start's does, so hvm apply plans the rebuild that fixes it.
			var pe *guest.ProtocolError
			if errors.As(err, &pe) {
				if rerr := m.st.SetAgentProtocol(bg, w.ID, pe.Protocol); rerr != nil {
					derr = errors.Join(derr, rerr)
				}
			}
			return api.Workspace{}, false, derr
		}
	}
	var herr error
	if w.State == store.StateRunning {
		herr = m.runHook(ctx, w, hookOnSecrets, w.Hooks.OnSecrets, log)
		if herr == nil {
			if err := m.st.SetSecretsPending(bg, w.ID, false); err != nil {
				return api.Workspace{}, false, err
			}
		}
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
// and modes, the default user, the identity, the image's ENV as stored, the
// env key as envEntries gives it and the workdir key, else the image's
// WORKDIR. A stored mode that does not parse as octal, which secrets.Check
// keeps out, is logged and sent as 0, the agent's default.
func setupFromRows(w store.Workspace, rows []store.Secret) wire.Setup {
	req := wire.Setup{User: w.DefaultUser, Identity: identityOf(w),
		ImageEnv: w.ImageEnv, Env: envEntries(w.Env), Workdir: w.Workdir}
	if req.Workdir == "" {
		req.Workdir = w.ImageWorkdir
	}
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

// checkSetupFrame fails with ErrInvalid when the Setup a start would send
// workspace w with rows does not fit one wire frame: when the encoder
// refuses its payload with wire.ErrFrameTooLarge, the agent's decoder's own
// rule. hvmd measures the encoded frame rather than counting: nothing bounds
// the number of secrets, and JSON escaping can make a path or an env value up
// to six times its length, so no sum of the limits keeps a Setup under
// wire.MaxPayload.
func checkSetupFrame(w store.Workspace, rows []store.Secret) error {
	var buf bytes.Buffer
	err := wire.NewEncoder(&buf).WriteJSON(wire.TypeSetup, setupFromRows(w, rows))
	if errors.Is(err, wire.ErrFrameTooLarge) {
		return fmt.Errorf("%w: secrets and environment do not fit the setup frame of 2 MiB", ErrInvalid)
	}
	return err
}

// envEntries returns env as NAME=value entries sorted by name, nil when env
// is empty.
func envEntries(env map[string]string) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(env)) {
		out = append(out, name+"="+env[name])
	}
	return out
}

// identityOf returns the identity workspace w's guest carries, the one
// Finalize baked into its root disk: its name and its DNS servers. The
// address is on the kernel command line, not in the identity.
func identityOf(w store.Workspace) wire.Identity {
	return wire.Identity{Hostname: w.Name, DNS: w.DNS}
}

// secretRows checks the whole of list with secrets.Check, wrapping its error
// in ErrInvalid, and converts the entries that are not build-only to store
// rows, in order: a build-only secret reaches the build and nothing else.
func secretRows(list []api.Secret) ([]store.Secret, error) {
	if err := secrets.Check(list); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	rows := make([]store.Secret, 0, len(list))
	for _, s := range list {
		if s.BuildOnly {
			continue
		}
		rows = append(rows, store.Secret{Name: s.Name, Export: s.Export, SSHKey: s.SSHKey, Value: s.Value, Path: s.Path, Owner: s.Owner, Mode: s.Mode})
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
