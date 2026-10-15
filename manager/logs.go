package manager

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/kenaucly/hvm/store"
)

// logPoll is how often a followed console log is checked for new bytes.
const logPoll = 250 * time.Millisecond

// Logs writes the console log of ownerUID's workspace called name to w from
// the start; the log is the latest boot's, and a workspace that has never
// booted has an empty log. With follow
// it then polls the log every 250 ms for new bytes, and returns nil once the
// workspace is stopped or suspended and no bytes remain, or when ctx is
// done. After each write it flushes w if w is an http.Flusher.
func (m *Manager) Logs(ctx context.Context, ownerUID int, name string, follow bool, w io.Writer) error {
	ws, err := m.Get(ctx, ownerUID, name)
	if err != nil {
		return err
	}
	path := filepath.Join(m.dir(ws.ID), "console.log")
	t := &tail{path: path, w: w, buf: make([]byte, 32<<10)}
	defer t.close()
	if _, err := t.copy(); err != nil || !follow {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(logPoll):
		}
		// Read the state before the log: bytes written before the unit
		// stopped are then always copied before Logs ends.
		row, err := m.st.GetByID(ctx, ws.ID)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		n, err := t.copy()
		if err != nil {
			return err
		}
		if n == 0 && (row.State == store.StateStopped || row.State == store.StateSuspended) {
			return nil
		}
	}
}

// tail copies a file to a writer as it grows. The file may not exist yet.
type tail struct {
	path string
	w    io.Writer
	buf  []byte
	f    *os.File // nil until path has been opened
}

// copy opens the file if it is not open yet and copies the bytes added since
// the last call, returning how many. A missing file copies nothing.
func (t *tail) copy() (int64, error) {
	if t.f == nil {
		f, err := os.Open(t.path)
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		t.f = f
	}
	var total int64
	for {
		n, err := t.f.Read(t.buf)
		if n > 0 {
			if _, werr := t.w.Write(t.buf[:n]); werr != nil {
				return total, werr
			}
			if fl, ok := t.w.(http.Flusher); ok {
				fl.Flush()
			}
			total += int64(n)
		}
		if errors.Is(err, io.EOF) {
			return total, nil
		}
		if err != nil {
			return total, err
		}
	}
}

// close closes the file if it was opened.
func (t *tail) close() {
	if t.f != nil {
		t.f.Close()
	}
}
