package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kenaucly/hvm/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// connectCall is what connectStub saw of a connect request: the workspace's
// name, the owner query and the requested port.
type connectCall struct {
	name, owner string
	port        int
}

// connectStub starts a stub hvmd whose POST /v1/workspaces/{name}/connect
// records the request in rec, hijacks the connection, writes the 101 with
// api.ConnectUpgrade and runs h on the raw connection, which it closes when h
// returns; it returns the socket's path.
func connectStub(t *testing.T, rec *connectCall, h func(conn net.Conn)) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/{name}/connect", func(w http.ResponseWriter, r *http.Request) {
		var req api.ConnectRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		*rec = connectCall{name: r.PathValue("name"), owner: r.URL.Query().Get("owner"), port: req.Port}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		_, err = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: " + api.ConnectUpgrade + "\r\nConnection: Upgrade\r\n\r\n")
		if !assert.NoError(t, err) || !assert.NoError(t, rw.Flush()) {
			return
		}
		h(bufConn{Conn: conn, r: rw.Reader})
	})
	return stubServer(t, mux)
}

func TestDialGuestRelays(t *testing.T) {
	var rec connectCall
	sock := connectStub(t, &rec, func(conn net.Conn) {
		b := make([]byte, 5)
		io.ReadFull(conn, b)
		conn.Write(bytes.ToUpper(b))
	})
	fakeStdin(t, strings.NewReader("hello"), false)
	var out, errb bytes.Buffer
	code := run(ctx, []string{"--socket", sock, "--owner", "1000", "dial-guest", "demo"}, &out, &errb, noEnv)
	assert.Equal(t, 0, code, errb.String())
	assert.Equal(t, "HELLO", out.String())
	assert.Empty(t, errb.String())
	assert.Equal(t, connectCall{name: "demo", owner: "1000", port: 22}, rec)
}

func TestDialGuestEndsWhenGuestCloses(t *testing.T) {
	sock := connectStub(t, &connectCall{}, func(conn net.Conn) { conn.Write([]byte("bye")) })
	pr, pw := io.Pipe()
	t.Cleanup(func() { pw.Close() })
	fakeStdin(t, pr, false) // stdin never ends
	var out, errb bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- run(ctx, []string{"--socket", sock, "dial-guest", "demo"}, &out, &errb, noEnv) }()
	select {
	case code := <-done:
		assert.Equal(t, 0, code)
	case <-time.After(2 * time.Second):
		t.Fatal("dial-guest did not exit after the guest closed")
	}
	assert.Equal(t, "bye", out.String())
}

func TestDialGuestErrorBeforeUpgrade(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/{name}/connect", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(409)
		io.WriteString(w, `{"error":"wrong workspace state: workspace is stopped"}`)
	})
	var out, errb bytes.Buffer
	code := run(ctx, []string{"--socket", stubServer(t, mux), "dial-guest", "demo"}, &out, &errb, noEnv)
	assert.Equal(t, 1, code)
	assert.Equal(t, "hvm: wrong workspace state: workspace is stopped\n", errb.String())
	assert.Empty(t, out.String())
}

func TestDialGuestUsage(t *testing.T) {
	var out, errb bytes.Buffer
	assert.Equal(t, 2, run(ctx, []string{"dial-guest"}, &out, &errb, noEnv))
	assert.Equal(t, 2, run(ctx, []string{"dial-guest", "a", "b"}, &out, &errb, noEnv))
	assert.Contains(t, errb.String(), usage)
	assert.Empty(t, out.String())
	assert.Contains(t, usage, "\n  dial-guest NAME         relay stdio to the workspace's sshd; the ProxyCommand of hvm ssh, not meant to be run by hand\n")
}

func TestDialGuestThroughContext(t *testing.T) {
	sock := connectStub(t, &connectCall{}, func(conn net.Conn) {
		b := make([]byte, 2)
		io.ReadFull(conn, b)
		conn.Write(b)
	})
	fakeSSH(t, "relay", sock)
	getenv, path := remoteEnv(t, map[string]string{"HVM_CONTEXT": "box"})
	writeContexts(t, path, "default")
	fakeStdin(t, strings.NewReader("ok"), false)
	code, out, errb := runHVM(getenv, "dial-guest", "demo")
	assert.Equal(t, 0, code, errb)
	assert.Equal(t, "ok", out, "$HVM_CONTEXT picks the tunnel, unlike dial-stdio")
}

func TestDialGuestSilencesUnknownContextFields(t *testing.T) {
	sock := connectStub(t, &connectCall{}, func(conn net.Conn) {
		b := make([]byte, 2)
		io.ReadFull(conn, b)
		conn.Write(b)
	})
	fakeSSH(t, "relay", sock)
	getenv, path := remoteEnv(t, nil)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("current: box\ntheme: dark\n"+
		"contexts:\n  box:\n    ssh: ssh://me@localhost\n    socket: /run/hvm/hvmd.sock\n    color: red\n"), 0o600))
	fakeStdin(t, strings.NewReader("ok"), false)
	code, out, errb := runHVM(getenv, "dial-guest", "demo")
	assert.Equal(t, 0, code, errb)
	assert.Equal(t, "ok", out)
	assert.Empty(t, errb, "the ProxyCommand child does not repeat the warning hvm ssh printed")
}

func TestDialGuestInterrupted(t *testing.T) {
	sock := connectStub(t, &connectCall{}, func(conn net.Conn) {
		io.Copy(io.Discard, conn) // silent until the client closes the stream
	})
	pr, pw := io.Pipe()
	t.Cleanup(func() { pw.Close() })
	fakeStdin(t, pr, false) // stdin never ends
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	time.AfterFunc(100*time.Millisecond, cancel)
	var out, errb bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- run(cctx, []string{"--socket", sock, "dial-guest", "demo"}, &out, &errb, noEnv) }()
	select {
	case code := <-done:
		assert.Equal(t, 130, code)
		assert.Empty(t, errb.String())
		assert.Empty(t, out.String())
	case <-time.After(2 * time.Second):
		t.Fatal("dial-guest did not exit after ctx was cancelled")
	}
}
