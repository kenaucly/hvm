package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"testing"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// postConnect posts {"port":port} with the connect upgrade headers, each
// overridden by headers as postExec does, and returns the response; on 101
// its Body is the raw stream.
func postConnect(t *testing.T, c *http.Client, name string, port int, headers map[string]string) *http.Response {
	t.Helper()
	js, err := json.Marshal(api.ConnectRequest{Port: port})
	require.NoError(t, err)
	h := map[string]string{"Upgrade": "hvm-connect/1"}
	for k, v := range headers {
		h[k] = v
	}
	return postExec(t, c, "/v1/workspaces/"+name+"/connect", bytes.NewReader(js), h)
}

func TestConnectRoundTrip(t *testing.T) {
	guestCh := make(chan net.Conn, 1)
	var got struct {
		owner, port int
		name        string
	}
	fm := &fakeManager{connect: func(owner int, name string, port int) (io.ReadWriteCloser, error) {
		got.owner, got.name, got.port = owner, name, port
		daemonEnd, testEnd := net.Pipe()
		t.Cleanup(func() { testEnd.Close() })
		guestCh <- testEnd
		return daemonEnd, nil
	}}
	resp := postConnect(t, serve(t, fm), "demo", 22, nil)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	assert.Equal(t, "hvm-connect/1", resp.Header.Get("Upgrade"))
	assert.Equal(t, 22, got.port)
	assert.Equal(t, "demo", got.name)
	assert.Equal(t, os.Getuid(), got.owner)
	stream, ok := resp.Body.(io.ReadWriteCloser)
	require.True(t, ok)
	guest := <-guestCh
	_, err := stream.Write([]byte("SSH-2.0-client\r\n"))
	require.NoError(t, err)
	b := make([]byte, 16)
	_, err = io.ReadFull(guest, b)
	require.NoError(t, err)
	assert.Equal(t, "SSH-2.0-client\r\n", string(b))
	_, err = guest.Write([]byte("SSH-2.0-OpenSSH\r\n"))
	require.NoError(t, err)
	b = make([]byte, 17)
	_, err = io.ReadFull(stream, b)
	require.NoError(t, err)
	assert.Equal(t, "SSH-2.0-OpenSSH\r\n", string(b))
	require.NoError(t, guest.Close())
	err = errWithin(t, func() error { _, err := stream.Read(make([]byte, 1)); return err })
	assert.ErrorIs(t, err, io.EOF, "the client stream ends when the guest side does")
}

func TestConnectClientCloseClosesGuest(t *testing.T) {
	guestCh := make(chan net.Conn, 1)
	fm := &fakeManager{connect: func(int, string, int) (io.ReadWriteCloser, error) {
		daemonEnd, testEnd := net.Pipe()
		t.Cleanup(func() { testEnd.Close() })
		guestCh <- testEnd
		return daemonEnd, nil
	}}
	resp := postConnect(t, serve(t, fm), "demo", 22, nil)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	stream, ok := resp.Body.(io.ReadWriteCloser)
	require.True(t, ok)
	guest := <-guestCh
	require.NoError(t, stream.Close())
	err := errWithin(t, func() error { _, err := guest.Read(make([]byte, 1)); return err })
	assert.Error(t, err)
}

func TestConnectErrorsBeforeUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers map[string]string
		port    int
		err     error
		status  int
		msg     string
	}{
		{"port", nil, 23, manager.ErrPort, 400, "port 22 only"},
		{"upgrade", map[string]string{"Upgrade": "hvm-exec/2"}, 22, nil, 400, "bad request: want Upgrade: hvm-connect/1"},
		{"not found", nil, 22, store.ErrNotFound, 404, "workspace not found"},
		{"state", nil, 22, fmt.Errorf("%w: workspace is stopped", manager.ErrState), 409, "wrong workspace state: workspace is stopped"},
		{"guest", nil, 22, fmt.Errorf("%w: connect 127.0.0.1:22: connection refused", manager.ErrGuest), 502, "guest unreachable: connect 127.0.0.1:22: connection refused"},
		{"quota", nil, 22, fmt.Errorf("%w: sessions: 32 open", manager.ErrQuota), 403, "quota exceeded: sessions: 32 open"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fm := &fakeManager{connect: func(int, string, int) (io.ReadWriteCloser, error) { return nil, tc.err }}
			resp := postConnect(t, serve(t, fm), "demo", tc.port, tc.headers)
			assert.Equal(t, tc.status, resp.StatusCode)
			assert.Equal(t, tc.msg, decodeError(t, resp))
		})
	}
}

func TestSSHKey(t *testing.T) {
	fm := &fakeManager{sshKey: func(owner int) (api.SSHKey, error) {
		return api.SSHKey{Private: "PEM " + strconv.Itoa(owner), Public: "ssh-ed25519 AAAA hvm owner " + strconv.Itoa(owner) + "\n"}, nil
	}}
	c := serve(t, fm)
	resp, err := c.Get("http://hvmd/v1/ssh-key")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, 200, resp.StatusCode)
	var key api.SSHKey
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&key))
	me := os.Getuid()
	assert.Equal(t, api.SSHKey{Private: "PEM " + strconv.Itoa(me), Public: "ssh-ed25519 AAAA hvm owner " + strconv.Itoa(me) + "\n"}, key)
	resp, err = c.Get("http://hvmd/v1/ssh-key?owner=1000")
	require.NoError(t, err)
	defer resp.Body.Close()
	if me == 0 {
		assert.Equal(t, 200, resp.StatusCode)
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&key))
		assert.Equal(t, "PEM 1000", key.Private)
	} else {
		assert.Equal(t, 403, resp.StatusCode)
	}
}
