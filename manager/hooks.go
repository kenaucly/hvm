package manager

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/guest"
	"github.com/kenaucly/hvm/store"
	"github.com/kenaucly/hvm/vmm"
)

// The hooks a workspace runs, by the names the agent exports as HVM_HOOK.
const (
	hookOnCreate     = "on_create"
	hookOnDataCreate = "on_data_create"
	hookOnStart      = "on_start"
	hookOnSecrets    = "on_secrets"
)

// HookError reports that command Index of the Count commands of Hook exited
// with Code, not 0: "on_create 2/2 failed: exit status 1", or, with
// TimedOut, ran longer than Timeout, the hooks' declared limit, and was
// ended: "on_create 2/2: timed out after 10m". It wraps ErrHook.
type HookError struct {
	Hook         string
	Index, Count int
	Code         int
	TimedOut     bool
	Timeout      string
}

func (e *HookError) Error() string {
	if e.TimedOut {
		return fmt.Sprintf("%s %d/%d: timed out after %s", e.Hook, e.Index, e.Count, e.Timeout)
	}
	return fmt.Sprintf("%s %d/%d failed: exit status %d", e.Hook, e.Index, e.Count, e.Code)
}

func (e *HookError) Unwrap() error { return ErrHook }

// hookInterrupted is runHook's error when ctx ended during a command:
// "on_create 2/2 interrupted", wrapping ctx's error.
type hookInterrupted struct {
	step string
	err  error
}

func (e *hookInterrupted) Error() string { return e.step + " interrupted" }

func (e *hookInterrupted) Unwrap() error { return e.err }

// runHooks runs the hooks a start of w runs once the guest's sshd answered:
// on_create when w's row says it is pending, then, once every on_create
// command exited 0, the row's create_pending cleared; then on_data_create
// when the row says it is pending, then, once every on_data_create command
// exited 0, the row's data_create_pending cleared; then on_start unless the
// start resumed w from a snapshot. A failed or interrupted hook ends the
// sequence with runHook's error, its pending flag left as it was. A pending
// on_secrets is not among them: Start runs it after them, once they all
// succeeded.
func (m *Manager) runHooks(ctx context.Context, w store.Workspace, log io.Writer, resumed bool) error {
	// One writer for every hook, so each first marker knows where the
	// previous hook's output ended.
	log = trackLines(log)
	if w.CreatePending {
		if err := m.runHook(ctx, w, hookOnCreate, w.Hooks.OnCreate, log); err != nil {
			return err
		}
		if err := m.st.SetCreatePending(context.WithoutCancel(ctx), w.ID, false); err != nil {
			return err
		}
	}
	if w.DataCreatePending {
		if err := m.runHook(ctx, w, hookOnDataCreate, w.Hooks.OnDataCreate, log); err != nil {
			return err
		}
		if err := m.st.SetDataCreatePending(context.WithoutCancel(ctx), w.ID, false); err != nil {
			return err
		}
	}
	if resumed {
		return nil
	}
	return m.runHook(ctx, w, hookOnStart, w.Hooks.OnStart, log)
}

// runHook runs cmds, the commands of hook, on_create, on_data_create,
// on_start or on_secrets, in running workspace w's guest one after the
// other, each as /bin/sh -c CMD as w's default user in hooks.workdir, or
// the workspace's working directory, else its home, when that is empty,
// with hooks.env in name order on top of the workspace's environment and
// HVM_HOOK set to hook. Before each command it writes
// the marker line "hvm: <hook> <i>/<n>: <cmd>" to log, on a line of its own
// even after output without a final newline, and the command's stdout and
// stderr go to log as they arrive; a nil log discards it all. The first
// command that exits other than 0 ends the hook with a *HookError. When w's
// hooks declare a timeout, each command runs under it, an empty or
// unparsable one meaning no limit, and a command still running when it
// expires has its connection closed, which terminates it in the guest, and
// ends the hook with a *HookError that has TimedOut set. When ctx ends during
// a command, its connection is closed the same way and the error is
// "<hook> <i>/<n> interrupted" wrapping ctx's error, even under a timeout;
// any other failure to run it is "<hook> <i>/<n>: guest unreachable:
// <message>" wrapping ErrGuest.
func (m *Manager) runHook(ctx context.Context, w store.Workspace, hook string, cmds []string, log io.Writer) error {
	if len(cmds) == 0 {
		return nil
	}
	out := trackLines(log)
	jc := m.jailConfig(w)
	jail, err := vmm.JailFor(jc)
	if err != nil {
		return fmt.Errorf("%s 1/%d: %w: %w", hook, len(cmds), ErrGuest, err)
	}
	path, owner := m.cfg.VsockSocket(jail, jc.UID)
	// spec validated the timeout; an unparsable one is no limit.
	limit, err := time.ParseDuration(w.Hooks.Timeout)
	if err != nil {
		limit = 0
	}
	for i, cmd := range cmds {
		step := fmt.Sprintf("%s %d/%d", hook, i+1, len(cmds))
		if !out.atStart {
			if _, err := io.WriteString(out, "\n"); err != nil {
				return fmt.Errorf("%s: %w", step, err)
			}
		}
		if _, err := fmt.Fprintf(out, "hvm: %s: %s\n", step, cmd); err != nil {
			return fmt.Errorf("%s: %w", step, err)
		}
		req := wire.ExecRequest{Argv: []string{"/bin/sh", "-c", cmd}, User: w.DefaultUser,
			Dir: w.Hooks.Workdir, Env: envEntries(w.Hooks.Env), Hook: hook}
		cctx, cancel := ctx, context.CancelFunc(func() {})
		if limit > 0 {
			cctx, cancel = context.WithTimeout(ctx, limit)
		}
		code, err := guest.Exec(cctx, path, owner, req, out, out)
		cancel()
		switch {
		case err != nil && ctx.Err() != nil:
			return &hookInterrupted{step: step, err: ctx.Err()}
		case err != nil && errors.Is(cctx.Err(), context.DeadlineExceeded):
			return &HookError{Hook: hook, Index: i + 1, Count: len(cmds), TimedOut: true, Timeout: w.Hooks.Timeout}
		case err != nil:
			return fmt.Errorf("%s: %w: %w", step, ErrGuest, err)
		case code != 0:
			return &HookError{Hook: hook, Index: i + 1, Count: len(cmds), Code: code}
		}
	}
	return nil
}

// lineEnd is a writer that passes its writes on to w and remembers whether
// the last byte written was a newline, or nothing was written yet.
type lineEnd struct {
	w       io.Writer
	atStart bool
}

// trackLines returns log as a *lineEnd: log itself when it is one, else a
// new one on log, or on io.Discard when log is nil.
func trackLines(log io.Writer) *lineEnd {
	if l, ok := log.(*lineEnd); ok {
		return l
	}
	if log == nil {
		log = io.Discard
	}
	return &lineEnd{w: log, atStart: true}
}

func (l *lineEnd) Write(p []byte) (int, error) {
	n, err := l.w.Write(p)
	if n > 0 {
		l.atStart = p[n-1] == '\n'
	}
	return n, err
}

// hooksEqual reports whether a and b hold the same timeout, the same
// commands in each of the four lists, the same environment and the same
// working directory, an empty list or map being the same as none.
func hooksEqual(a, b api.Hooks) bool {
	return a.Timeout == b.Timeout && slices.Equal(a.OnCreate, b.OnCreate) &&
		slices.Equal(a.OnDataCreate, b.OnDataCreate) && slices.Equal(a.OnStart, b.OnStart) &&
		slices.Equal(a.OnSecrets, b.OnSecrets) && maps.Equal(a.Env, b.Env) && a.Workdir == b.Workdir
}
