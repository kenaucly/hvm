package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
)

// maxExecRequest caps the body of an exec request in bytes.
const maxExecRequest = 1 << 20

// errDst marks a copyFrames failure to write to its destination, as opposed
// to one reading from its source.
var errDst = errors.New("write")

// exec starts a command in a running workspace and relays its session. The
// body is a wire.ExecRequest and the request must ask for "Upgrade:
// hvm-exec/1". Errors before the upgrade are plain error responses; once the
// manager has returned the guest stream, the connection is hijacked, answered
// with 101 Switching Protocols, and wire frames are copied both ways until
// either side ends, after which both are closed. A hijacked connection is
// outside the server's timeouts and its shutdown: it lasts until the session
// ends or hvmd exits.
func (s *Server) exec(w http.ResponseWriter, r *http.Request, uid int) {
	owner, _, err := resolveOwner(uid, r.URL.Query())
	if err != nil {
		writeError(w, r, err)
		return
	}
	if r.Header.Get("Upgrade") != api.ExecUpgrade {
		writeError(w, r, fmt.Errorf("%w: want Upgrade: %s", errBadRequest, api.ExecUpgrade))
		return
	}
	req, err := readExecRequest(r.Body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	name := r.PathValue("name")
	guest, err := s.m.Exec(r.Context(), owner, name, req)
	if err != nil {
		writeError(w, r, err)
		return
	}
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		_ = guest.Close()
		writeError(w, r, fmt.Errorf("exec: hijack: %w", err))
		return
	}
	// The read-header deadline may still be set on the connection.
	err = conn.SetDeadline(time.Time{})
	if err == nil {
		_, err = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: " + api.ExecUpgrade + "\r\nConnection: Upgrade\r\n\r\n")
	}
	if err == nil {
		err = rw.Flush()
	}
	if err != nil {
		_ = conn.Close()
		_ = guest.Close()
		slog.Debug("exec: upgrade failed", "workspace", name, "owner", owner, "err", err)
		return
	}
	relay(conn, rw.Reader, guest, name, owner)
}

// readExecRequest decodes an exec request body of at most maxExecRequest
// bytes.
func readExecRequest(body io.Reader) (wire.ExecRequest, error) {
	var req wire.ExecRequest
	b, err := io.ReadAll(io.LimitReader(body, maxExecRequest+1))
	if err != nil {
		return req, fmt.Errorf("%w: exec request: %w", errBadRequest, err)
	}
	if len(b) > maxExecRequest {
		return req, fmt.Errorf("%w: exec request: over %d bytes", errBadRequest, maxExecRequest)
	}
	if err := json.Unmarshal(b, &req); err != nil {
		return req, fmt.Errorf("%w: exec request: %w", errBadRequest, err)
	}
	return req, nil
}

// relay copies frames from the client, read through clientR (the hijacked
// reader, which may hold bytes the client sent right after its request), to
// guest, and from guest to client, until either direction ends. It then
// closes both connections, waits for the other direction, and logs why the
// session ended: a guest-side failure at warning level, a client-side one at
// debug level, a clean end at a frame boundary not at all.
func relay(client net.Conn, clientR io.Reader, guest io.ReadWriteCloser, name string, owner int) {
	type result struct {
		fromGuest bool // the direction reading from the guest
		err       error
	}
	done := make(chan result, 2)
	go func() { done <- result{fromGuest: false, err: copyFrames(guest, clientR)} }()
	go func() { done <- result{fromGuest: true, err: copyFrames(client, guest)} }()
	first := <-done
	_ = client.Close()
	_ = guest.Close()
	<-done

	if errors.Is(first.err, io.EOF) {
		return
	}
	// A read error belongs to the source's side, a write error to the
	// destination's.
	guestSide := first.fromGuest != errors.Is(first.err, errDst)
	if guestSide {
		slog.Warn("exec: guest stream ended", "workspace", name, "owner", owner, "err", first.err)
	} else {
		slog.Debug("exec: client stream ended", "workspace", name, "owner", owner, "err", first.err)
	}
}

// copyFrames decodes frames from src and encodes them to dst until either
// fails, and returns that error: a read error as the decoder gives it (io.EOF
// at a frame boundary, wire.ErrFrameTooLarge for an oversized length), a write
// error wrapped in errDst. Re-encoding rather than copying bytes means a frame
// with an oversized length is never forwarded or buffered.
func copyFrames(dst io.Writer, src io.Reader) error {
	dec, enc := wire.NewDecoder(src), wire.NewEncoder(dst)
	for {
		f, err := dec.Read()
		if err != nil {
			return err
		}
		if err := enc.Write(f); err != nil {
			return fmt.Errorf("%w: %w", errDst, err)
		}
	}
}
