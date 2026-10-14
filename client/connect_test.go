package client

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"testing"

	"github.com/kenaucly/hvm/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// connectHandler returns a handler that decodes the connect request, hijacks
// the connection, writes the 101 and runs h on the raw connection with the
// requested port, closing the connection when h returns.
func connectHandler(t *testing.T, h func(port int, conn net.Conn)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req api.ConnectRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		_, err = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: " + api.ConnectUpgrade + "\r\nConnection: Upgrade\r\n\r\n")
		require.NoError(t, err)
		require.NoError(t, rw.Flush())
		h(req.Port, bufConn{Conn: conn, r: rw.Reader})
	}
}

func TestConnectRoundTrip(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle("POST /v1/workspaces/{name}/connect", connectHandler(t, func(port int, conn net.Conn) {
		assert.Equal(t, 22, port)
		b := make([]byte, 4)
		_, err := io.ReadFull(conn, b)
		assert.NoError(t, err)
		_, err = conn.Write(bytes.ToUpper(b))
		assert.NoError(t, err)
	}))
	c := stub(t, mux)
	s, err := c.Connect(ctx, "demo", 22)
	require.NoError(t, err)
	defer s.Close()
	_, err = s.Write([]byte("ping"))
	require.NoError(t, err)
	b := make([]byte, 4)
	_, err = io.ReadFull(s, b)
	require.NoError(t, err)
	assert.Equal(t, "PING", string(b))
	_, err = s.Read(b)
	assert.ErrorIs(t, err, io.EOF, "the stream ends when the server closes")
}

func TestConnectSendsUpgradeHeadersAndOwner(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/{name}/connect", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Upgrade", r.Header.Get("Connection"))
		assert.Equal(t, "hvm-connect/1", r.Header.Get("Upgrade"))
		assert.Equal(t, "1000", r.URL.Query().Get("owner"))
		body, _ := io.ReadAll(r.Body)
		assert.JSONEq(t, `{"port":22}`, string(body))
		http.Error(w, `{"error":"port 22 only"}`, 400)
	})
	c := stub(t, mux)
	c.Owner = "1000"
	_, err := c.Connect(ctx, "demo", 22)
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, 400, e.Status)
	assert.EqualError(t, err, "port 22 only")
}

func TestConnectWrongUpgradeToken(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/{name}/connect", func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		require.NoError(t, err)
		defer conn.Close()
		rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: hvm-exec/2\r\nConnection: Upgrade\r\n\r\n")
		rw.Flush()
	})
	_, err := stub(t, mux).Connect(ctx, "demo", 22)
	assert.EqualError(t, err, `connect: upgraded to "hvm-exec/2", want "hvm-connect/1"`)
}

func TestSSHKey(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/ssh-key", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "1000", r.URL.Query().Get("owner"))
		json.NewEncoder(w).Encode(api.SSHKey{Private: "PEM", Public: "ssh-ed25519 AAAA\n"})
	})
	c := stub(t, mux)
	c.Owner = "1000"
	key, err := c.SSHKey(ctx)
	require.NoError(t, err)
	assert.Equal(t, api.SSHKey{Private: "PEM", Public: "ssh-ed25519 AAAA\n"}, key)
}
