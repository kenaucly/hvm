package manager

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/kenaucly/hvm/store"
)

// Remove deletes ownerUID's stopped or suspended workspace called name: its
// directory, a suspended one's snapshot with it, its user image and its
// record. A workspace in any other state fails with ErrState unless force is
// set, in which case it is stopped first, as by Stop with the default grace
// period; if that stop fails, for instance with ErrStuck, its error is
// returned and nothing is removed. A stopped workspace whose unit outlived
// its kill (see Stop) fails with ErrStuck while that unit is still active,
// force or not, since its jail and tap are in use. Failing to remove the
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
	if w.State != store.StateStopped && w.State != store.StateSuspended {
		if !force {
			return stateError(w.State)
		}
		if _, err := m.stop(ctx, w, 0); err != nil {
			return err
		}
	}
	if w, err = m.releaseStuck(ctx, w); err != nil {
		return fmt.Errorf("remove: %w", err)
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
