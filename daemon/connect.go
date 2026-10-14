package daemon

import (
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"

	"github.com/kenaucly/hvm/api"
)

// connect opens a byte pipe to a port of a running workspace, which must be
// 22, and relays it. The body is an api.ConnectRequest and the request must
// ask for "Upgrade: hvm-connect/1". Errors before the upgrade are plain error
// responses; once the manager has returned the guest stream, the connection
// is hijacked, answered with 101 Switching Protocols, and bytes are copied
// both ways until either side ends, after which both are closed. Like an
// exec session, a hijacked connection is outside the server's timeouts and
// its shutdown.
func (s *Server) connect(w http.ResponseWriter, r *http.Request, uid int) {
	owner, _, err := resolveOwner(uid, r.URL.Query())
	if err != nil {
		writeError(w, r, err)
		return
	}
	if r.Header.Get("Upgrade") != api.ConnectUpgrade {
		writeError(w, r, fmt.Errorf("%w: want Upgrade: %s", errBadRequest, api.ConnectUpgrade))
		return
	}
	var req api.ConnectRequest
	if err := readRequest(r.Body, "connect request", &req); err != nil {
		writeError(w, r, err)
		return
	}
	name := r.PathValue("name")
	guest, err := s.m.Connect(r.Context(), owner, name, req.Port)
	if err != nil {
		writeError(w, r, err)
		return
	}
	conn, clientR, ok := upgrade(w, r, api.ConnectUpgrade, guest, "connect", name, owner)
	if !ok {
		return
	}
	relayBytes(conn, clientR, guest, name, owner)
}

// relayBytes copies bytes from the client, read through clientR (the hijacked
// reader, which may hold bytes the client sent right after its request), to
// guest, and from guest to client. When either direction ends it closes both
// connections and waits for the other, then logs at debug level why the
// session ended unless it was a clean EOF.
func relayBytes(client net.Conn, clientR io.Reader, guest io.ReadWriteCloser, name string, owner int) {
	done := make(chan error, 2)
	go func() {
		// Hide clientR's WriteTo: a bufio.Reader writes its buffer even
		// when empty, and an empty write reaches the guest as an empty read
		// on a pipe that keeps write boundaries.
		_, err := io.Copy(guest, struct{ io.Reader }{clientR})
		done <- err
	}()
	go func() {
		_, err := io.Copy(client, guest)
		done <- err
	}()
	err := <-done
	_ = client.Close()
	_ = guest.Close()
	<-done
	if err != nil {
		slog.Debug("connect: stream ended", "workspace", name, "owner", owner, "err", err)
	}
}
