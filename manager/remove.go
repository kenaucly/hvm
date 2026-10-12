package manager

import (
	"context"
	"log/slog"
	"os"

	"github.com/kenaucly/hvm/store"
)

// Remove deletes ownerUID's stopped workspace called name: its directory,
// its user image and its record. A workspace in any other state fails with
// ErrState; force is reserved for stopping it first. Failing to remove the
// image is logged and otherwise ignored.
func (m *Manager) Remove(ctx context.Context, ownerUID int, name string, force bool) error {
	unlock, err := m.lock(ownerUID, name)
	if err != nil {
		return err
	}
	defer unlock()
	w, err := m.st.Get(ctx, ownerUID, name)
	if err != nil {
		return err
	}
	if w.State != store.StateStopped {
		return stateError(w.State)
	}
	// Directory first: a crash in between leaves a record pointing at
	// nothing rather than a directory no record accounts for.
	if err := os.RemoveAll(m.dir(w.ID)); err != nil {
		return err
	}
	if err := m.cfg.NewRunner(nil).Run(ctx, "docker", "rmi", w.ImageTag+":user"); err != nil {
		slog.Warn("remove workspace image", "workspace", w.ID, "image", w.ImageTag+":user", "err", err)
	}
	return m.st.Delete(ctx, w.ID)
}
