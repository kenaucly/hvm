package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"syscall"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
)

// maxExecRequest caps the body of an exec, connect or resize request in
// bytes: the frame limit, the most the manager sends the guest as one frame.
const maxExecRequest = wire.MaxPayload

// errDst marks a copyFrames failure to write to its destination, as opposed
// to one reading from its source.
var errDst = errors.New("write")

// exec starts a command in a running workspace and relays its session. The
// body is a wire.ExecRequest and the request must ask for "Upgrade:
// hvm-exec/2". Errors before the upgrade are plain error responses; once the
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
	var req wire.ExecRequest
	if err := readRequest(r.Body, "exec request", &req); err != nil {
		writeError(w, r, err)
		return
	}
	name := r.PathValue("name")
	guest, err := s.m.Exec(r.Context(), owner, name, req)
	if err != nil {
		writeError(w, r, err)
		return
	}
	conn, clientR, ok := upgrade(w, r, api.ExecUpgrade, guest, "exec", name, owner)
	if !ok {
		return
	}
	relay(conn, clientR, guest, name, owner)
}

// upgrade hijacks the connection of w and answers it with 101 Switching
// Protocols to token, and returns the connection and the reader to read the
// client through, which may hold bytes the client sent right after its
// request. If it fails it closes guest and returns false: a failed hijack is
// answered with an error response, a failure after it closes the connection
// and is logged at debug level under op.
func upgrade(w http.ResponseWriter, r *http.Request, token string, guest io.Closer, op, name string, owner int) (net.Conn, io.Reader, bool) {
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		_ = guest.Close()
		writeError(w, r, fmt.Errorf("%s: hijack: %w", op, err))
		return nil, nil, false
	}
	// The read-header deadline may still be set on the connection.
	err = conn.SetDeadline(time.Time{})
	if err == nil {
		_, err = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: " + token + "\r\nConnection: Upgrade\r\n\r\n")
	}
	if err == nil {
		err = rw.Flush()
	}
	if err != nil {
		_ = conn.Close()
		_ = guest.Close()
		slog.Debug(op+": upgrade failed", "workspace", name, "owner", owner, "err", err)
		return nil, nil, false
	}
	return conn, rw.Reader, true
}

// readRequest decodes into v a request body of at most maxExecRequest bytes;
// what names the body in its errors.
func readRequest(body io.Reader, what string, v any) error {
	return readRequestMax(body, what, maxExecRequest, v)
}

// readRequestMax is readRequest with a limit of limit bytes.
func readRequestMax(body io.Reader, what string, limit int, v any) error {
	b, err := io.ReadAll(io.LimitReader(body, int64(limit)+1))
	if err != nil {
		return fmt.Errorf("%w: %s: %w", errBadRequest, what, err)
	}
	if len(b) > limit {
		return fmt.Errorf("%w: %s: over %d bytes", errBadRequest, what, limit)
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%w: %s: %w", errBadRequest, what, err)
	}
	return nil
}

// relay copies frames from the client, read through clientR (the hijacked
// reader, which may hold bytes the client sent right after its request), to
// guest, and from guest to client. When the client's side ends, or the guest
// to client direction does, it closes both connections and waits for the
// other direction. A failed write toward the guest stops only the client to
// guest direction: the guest may have exited and closed its connection with
// its last frames, Exit among them, still to be read, so relay waits for the
// guest to client direction to end on its own before closing both. It then
// logs why the session ended: a guest-side failure at warning level, a
// client-side one, or a guest-side reset after the guest's Exit was forwarded
// or while draining, at debug level, a clean end at a frame boundary not at
// all.
func relay(client net.Conn, clientR io.Reader, guest io.ReadWriteCloser, name string, owner int) {
	type result struct {
		fromGuest bool // the direction reading from the guest
		exited    bool // an Exit frame was forwarded
		err       error
	}
	done := make(chan result, 2)
	go func() {
		exited, err := copyFrames(guest, clientR)
		done <- result{fromGuest: false, exited: exited, err: err}
	}()
	go func() {
		exited, err := copyFrames(client, guest)
		done <- result{fromGuest: true, exited: exited, err: err}
	}()
	end := <-done
	drained := !end.fromGuest && errors.Is(end.err, errDst)
	if drained {
		// Drain the guest; the session ends however that direction does.
		end = <-done
		_ = client.Close()
		_ = guest.Close()
	} else {
		_ = client.Close()
		_ = guest.Close()
		<-done
	}

	if errors.Is(end.err, io.EOF) {
		return
	}
	// A read error belongs to the source's side, a write error to the
	// destination's.
	guestSide := end.fromGuest != errors.Is(end.err, errDst)
	switch {
	case guestSide && errors.Is(end.err, syscall.ECONNRESET) && (end.exited || drained):
		// A guest that resets after its Exit, or while being drained after
		// a failed write, ended a healthy session: a command that exited
		// with input unread can leave the stream ending with a reset rather
		// than EOF.
		slog.Debug("exec: guest stream ended", "workspace", name, "owner", owner, "err", end.err)
	case guestSide:
		slog.Warn("exec: guest stream ended", "workspace", name, "owner", owner, "err", end.err)
	default:
		slog.Debug("exec: client stream ended", "workspace", name, "owner", owner, "err", end.err)
	}
}

// copyFrames decodes frames from src and encodes them to dst until either
// fails, and returns whether an Exit frame was forwarded before it ended, and
// why it ended: a read error as the decoder gives it (io.EOF at a frame
// boundary, wire.ErrFrameTooLarge for an oversized length), a write error
// wrapped in errDst. Re-encoding rather than copying bytes means a frame with
// an oversized length is never forwarded or buffered.
func copyFrames(dst io.Writer, src io.Reader) (exited bool, err error) {
	dec, enc := wire.NewDecoder(src), wire.NewEncoder(dst)
	for {
		f, err := dec.Read()
		if err != nil {
			return exited, err
		}
		if err := enc.Write(f); err != nil {
			return exited, fmt.Errorf("%w: %w", errDst, err)
		}
		if f.Type == wire.TypeExit {
			exited = true
		}
	}
}
