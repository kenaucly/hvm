package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// postExec posts body to target with the exec upgrade headers, each
// overridden by headers (an empty value removes the header), and returns the
// response.
func postExec(t *testing.T, c *http.Client, target string, body io.Reader, headers map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://hvmd"+target, body)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "hvm-exec/2")
	for k, v := range headers {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := c.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// upgradeExec sends the exec request for name through c with the upgrade
// headers and returns the response; on 101 its Body is the raw stream.
func upgradeExec(t *testing.T, c *http.Client, name string, req wire.ExecRequest, headers map[string]string) *http.Response {
	t.Helper()
	js, err := json.Marshal(req)
	require.NoError(t, err)
	return postExec(t, c, "/v1/workspaces/"+name+"/exec", bytes.NewReader(js), headers)
}

// execCall records the arguments a fakeManager's Exec was called with.
type execCall = struct {
	owner int
	name  string
	req   wire.ExecRequest
}

// pipeExec returns a fakeManager whose Exec records its arguments and hands
// the daemon one end of a net.Pipe, returning the other to the test.
func pipeExec(t *testing.T) (*fakeManager, <-chan net.Conn, *execCall) {
	guestCh := make(chan net.Conn, 1)
	rec := &execCall{}
	fm := &fakeManager{exec: func(owner int, name string, req wire.ExecRequest) (io.ReadWriteCloser, error) {
		rec.owner, rec.name, rec.req = owner, name, req
		daemonEnd, testEnd := net.Pipe()
		t.Cleanup(func() { testEnd.Close() })
		guestCh <- testEnd
		return daemonEnd, nil
	}}
	return fm, guestCh, rec
}

// errWithin runs f and returns its error, failing the test if f takes over
// 2 s.
func errWithin(t *testing.T, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("did not return within 2s")
		return nil
	}
}

// upgraded starts an exec of cat in "demo" and returns the client's stream
// and the guest end.
func upgraded(t *testing.T) (io.ReadWriteCloser, net.Conn) {
	t.Helper()
	fm, guestCh, _ := pipeExec(t)
	resp := upgradeExec(t, serve(t, fm), "demo", wire.ExecRequest{Argv: []string{"cat"}}, nil)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	stream, ok := resp.Body.(io.ReadWriteCloser)
	require.True(t, ok)
	return stream, <-guestCh
}

func TestExecRoundTrip(t *testing.T) {
	fm, guestCh, rec := pipeExec(t)
	resp := upgradeExec(t, serve(t, fm), "demo", wire.ExecRequest{Argv: []string{"cat"}, User: "nobody"}, nil)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	assert.Equal(t, "hvm-exec/2", resp.Header.Get("Upgrade"))
	stream, ok := resp.Body.(io.ReadWriteCloser)
	require.True(t, ok)
	guest := <-guestCh
	assert.Equal(t, "demo", rec.name)
	assert.Equal(t, []string{"cat"}, rec.req.Argv)
	assert.Equal(t, "nobody", rec.req.User)
	cenc, cdec := wire.NewEncoder(stream), wire.NewDecoder(stream)
	genc, gdec := wire.NewEncoder(guest), wire.NewDecoder(guest)

	require.NoError(t, cenc.Write(wire.Frame{Type: wire.TypeStdin, Payload: []byte("abc")}))
	require.NoError(t, cenc.Write(wire.Frame{Type: wire.TypeStdinEOF}))
	f, err := gdec.Read()
	require.NoError(t, err)
	assert.Equal(t, wire.TypeStdin, f.Type)
	assert.Equal(t, "abc", string(f.Payload))
	f, err = gdec.Read()
	require.NoError(t, err)
	assert.Equal(t, wire.TypeStdinEOF, f.Type)

	require.NoError(t, genc.Write(wire.Frame{Type: wire.TypeStdout, Payload: []byte("out")}))
	require.NoError(t, genc.Write(wire.Frame{Type: wire.TypeStderr, Payload: []byte("err")}))
	require.NoError(t, genc.WriteJSON(wire.TypeExit, wire.Exit{Code: 3}))
	require.NoError(t, guest.Close())
	want := []wire.Frame{
		{Type: wire.TypeStdout, Payload: []byte("out")},
		{Type: wire.TypeStderr, Payload: []byte("err")},
		{Type: wire.TypeExit, Payload: []byte(`{"code":3}`)},
	}
	for _, w := range want {
		f, err := cdec.Read()
		require.NoError(t, err)
		assert.Equal(t, w.Type, f.Type)
		assert.Equal(t, string(w.Payload), string(f.Payload))
	}
	err = errWithin(t, func() error { _, err := cdec.Read(); return err })
	assert.ErrorIs(t, err, io.EOF, "the client stream ends when the guest side does")
}

func TestExecClientDisconnectClosesGuest(t *testing.T) {
	stream, guest := upgraded(t)
	require.NoError(t, stream.Close())
	err := errWithin(t, func() error { _, err := guest.Read(make([]byte, 1)); return err })
	assert.Error(t, err)
}

// lockedBuffer is a bytes.Buffer safe for concurrent use.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLog sends the default slog logger's output, at every level, to the
// returned buffer for the rest of the test.
func captureLog(t *testing.T) *lockedBuffer {
	var b lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&b, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &b
}

func TestExecOversizedGuestFrameEndsStream(t *testing.T) {
	logs := captureLog(t)
	stream, guest := upgraded(t)
	_, err := guest.Write([]byte{5, 0, 32, 0, 1}) // Stdout of 2 MiB plus one byte, one over MaxPayload
	require.NoError(t, err)
	err = errWithin(t, func() error { _, err := wire.NewDecoder(stream).Read(); return err })
	assert.ErrorIs(t, err, io.EOF, "the client sees the stream end, not a frame")
	err = errWithin(t, func() error { _, err := guest.Read(make([]byte, 1)); return err })
	assert.Error(t, err, "the guest end is closed")
	assert.Eventually(t, func() bool {
		return strings.Contains(logs.String(), `level=WARN msg="exec: guest stream ended" workspace=demo`)
	}, 2*time.Second, 10*time.Millisecond, "the oversized guest frame is logged at warning level")
}

func TestExecOversizedClientFrameEndsStream(t *testing.T) {
	stream, guest := upgraded(t)
	_, err := stream.Write([]byte{3, 0, 32, 0, 1}) // Stdin of 2 MiB plus one byte, one over MaxPayload
	require.NoError(t, err)
	err = errWithin(t, func() error { _, err := guest.Read(make([]byte, 1)); return err })
	assert.Error(t, err, "the guest end is closed without receiving the frame")
}

func TestExecErrorsBeforeUpgrade(t *testing.T) {
	failWith := func(err error) func(int, string, wire.ExecRequest) (io.ReadWriteCloser, error) {
		return func(int, string, wire.ExecRequest) (io.ReadWriteCloser, error) { return nil, err }
	}
	for _, tc := range []struct {
		name    string
		headers map[string]string
		body    string // "" sends a valid request
		exec    func(int, string, wire.ExecRequest) (io.ReadWriteCloser, error)
		status  int
		msg     string // a substring of the error message
	}{
		{name: "missing upgrade", headers: map[string]string{"Upgrade": ""}, status: 400, msg: "want Upgrade: hvm-exec/2"},
		{name: "wrong upgrade", headers: map[string]string{"Upgrade": "websocket"}, status: 400, msg: "want Upgrade: hvm-exec/2"},
		{name: "bad json", body: "{", status: 400, msg: "exec request: "},
		{name: "body over limit", body: `{"argv":["` + strings.Repeat("a", maxExecRequest) + `"]}`, status: 400, msg: "exec request: "},
		{
			// A body between 1 MiB and the frame limit passes the daemon, so
			// the manager's own check against wire.MaxPayload is reachable.
			name:   "body under the frame limit",
			body:   `{"argv":["` + strings.Repeat("a", 3<<19) + `"]}`,
			exec:   failWith(fmt.Errorf("%w: exec: request over %d bytes", manager.ErrInvalid, wire.MaxPayload)),
			status: 400, msg: "exec: request over",
		},
		{
			name:   "not running",
			exec:   failWith(fmt.Errorf("%w: workspace is stopped", manager.ErrState)),
			status: 409, msg: "wrong workspace state: workspace is stopped",
		},
		{name: "guest unreachable", exec: failWith(fmt.Errorf("%w: dial: refused", manager.ErrGuest)), status: 502, msg: "guest unreachable: dial: refused"},
		{name: "unknown workspace", exec: failWith(store.ErrNotFound), status: 404, msg: store.ErrNotFound.Error()},
		{name: "invalid", exec: failWith(fmt.Errorf("%w: exec: argv must not be empty", manager.ErrInvalid)), status: 400, msg: "argv must not be empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := serve(t, &fakeManager{exec: tc.exec})
			var resp *http.Response
			if tc.body == "" {
				resp = upgradeExec(t, c, "demo", wire.ExecRequest{Argv: []string{"true"}}, tc.headers)
			} else {
				resp = postExec(t, c, "/v1/workspaces/demo/exec", strings.NewReader(tc.body), tc.headers)
			}
			assert.Equal(t, tc.status, resp.StatusCode)
			assert.Contains(t, decodeError(t, resp), tc.msg)
		})
	}
}

func TestExecOwnerQuery(t *testing.T) {
	recorder := func(got *int) *fakeManager {
		return &fakeManager{exec: func(owner int, _ string, _ wire.ExecRequest) (io.ReadWriteCloser, error) {
			*got = owner
			return nil, store.ErrNotFound
		}}
	}
	t.Run("root passes owner", func(t *testing.T) {
		if os.Getuid() != 0 {
			t.Skip("needs root")
		}
		got := -1
		js, err := json.Marshal(wire.ExecRequest{Argv: []string{"id"}})
		require.NoError(t, err)
		resp := postExec(t, serve(t, recorder(&got)), "/v1/workspaces/demo/exec?owner=1000", bytes.NewReader(js), nil)
		assert.Equal(t, 404, resp.StatusCode)
		assert.Equal(t, 1000, got)
	})
	t.Run("caller without owner", func(t *testing.T) {
		got := -1
		resp := upgradeExec(t, serve(t, recorder(&got)), "demo", wire.ExecRequest{Argv: []string{"id"}}, nil)
		assert.Equal(t, 404, resp.StatusCode)
		assert.Equal(t, os.Getuid(), got)
	})
}

func TestExecFrameSentWithRequestReachesGuest(t *testing.T) {
	fm, guestCh, _ := pipeExec(t)
	c := serve(t, fm)
	conn, err := c.Transport.(*http.Transport).DialContext(context.Background(), "unix", "")
	require.NoError(t, err)
	defer conn.Close()
	body := `{"argv":["cat"]}`
	var frame bytes.Buffer
	require.NoError(t, wire.NewEncoder(&frame).Write(wire.Frame{Type: wire.TypeStdin, Payload: []byte("early")}))
	// The request and a first frame in one write, so the frame may arrive in
	// the server's read buffer along with the request.
	_, err = fmt.Fprintf(conn, "POST /v1/workspaces/demo/exec HTTP/1.1\r\nHost: hvmd\r\nConnection: Upgrade\r\nUpgrade: hvm-exec/2\r\n"+
		"Content-Type: application/json\r\nContent-Length: %d\r\n\r\n%s%s", len(body), body, frame.Bytes())
	require.NoError(t, err)
	guest := <-guestCh
	var f wire.Frame
	err = errWithin(t, func() (err error) { f, err = wire.NewDecoder(guest).Read(); return err })
	require.NoError(t, err)
	assert.Equal(t, wire.TypeStdin, f.Type)
	assert.Equal(t, "early", string(f.Payload))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	assert.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
}

// writeFailingGuest is a guest end whose writes fail, as when the agent has
// closed its connection after Exit, while its reads still deliver what the
// test writes to w.
type writeFailingGuest struct {
	r           *io.PipeReader
	w           *io.PipeWriter
	writeFailed chan struct{}
	failOnce    sync.Once
	closed      chan struct{}
	closeOnce   sync.Once
}

func newWriteFailingGuest() *writeFailingGuest {
	r, w := io.Pipe()
	return &writeFailingGuest{r: r, w: w, writeFailed: make(chan struct{}), closed: make(chan struct{})}
}

func (g *writeFailingGuest) Read(p []byte) (int, error) { return g.r.Read(p) }

func (g *writeFailingGuest) Write([]byte) (int, error) {
	g.failOnce.Do(func() { close(g.writeFailed) })
	return 0, errors.New("broken pipe")
}

func (g *writeFailingGuest) Close() error {
	g.closeOnce.Do(func() { close(g.closed) })
	return g.r.Close()
}

func TestExecFailedWriteToGuestStillDeliversExit(t *testing.T) {
	logs := captureLog(t)
	guest := newWriteFailingGuest()
	t.Cleanup(func() { guest.w.Close() })
	fm := &fakeManager{exec: func(int, string, wire.ExecRequest) (io.ReadWriteCloser, error) { return guest, nil }}
	resp := upgradeExec(t, serve(t, fm), "demo", wire.ExecRequest{Argv: []string{"head", "-1"}}, nil)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	stream, ok := resp.Body.(io.ReadWriteCloser)
	require.True(t, ok)

	// The client is still sending input after the command has exited.
	require.NoError(t, wire.NewEncoder(stream).Write(wire.Frame{Type: wire.TypeStdin, Payload: []byte("y\n")}))
	select {
	case <-guest.writeFailed:
	case <-time.After(2 * time.Second):
		t.Fatal("the stdin frame never reached the guest")
	}
	select {
	case <-guest.closed:
		t.Fatal("the guest was closed before its output was drained")
	case <-time.After(100 * time.Millisecond):
	}

	genc := wire.NewEncoder(guest.w)
	require.NoError(t, genc.Write(wire.Frame{Type: wire.TypeStdout, Payload: []byte("y\n")}))
	require.NoError(t, genc.WriteJSON(wire.TypeExit, wire.Exit{Code: 0}))
	require.NoError(t, guest.w.Close())

	cdec := wire.NewDecoder(stream)
	for _, want := range []wire.Type{wire.TypeStdout, wire.TypeExit} {
		var f wire.Frame
		err := errWithin(t, func() (err error) { f, err = cdec.Read(); return err })
		require.NoError(t, err)
		assert.Equal(t, want, f.Type)
	}
	err := errWithin(t, func() error { _, err := cdec.Read(); return err })
	assert.ErrorIs(t, err, io.EOF)
	select {
	case <-guest.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the guest was not closed after its stream ended")
	}
	assert.Never(t, func() bool { return strings.Contains(logs.String(), "level=WARN") },
		200*time.Millisecond, 10*time.Millisecond, "a failed write toward a guest that ended cleanly is not a warning")
}

func TestExecResetAfterFailedWriteToGuestIsNotAWarning(t *testing.T) {
	logs := captureLog(t)
	guest := newWriteFailingGuest()
	t.Cleanup(func() { guest.w.Close() })
	fm := &fakeManager{exec: func(int, string, wire.ExecRequest) (io.ReadWriteCloser, error) { return guest, nil }}
	resp := upgradeExec(t, serve(t, fm), "demo", wire.ExecRequest{Argv: []string{"true"}}, nil)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	stream, ok := resp.Body.(io.ReadWriteCloser)
	require.True(t, ok)

	require.NoError(t, wire.NewEncoder(stream).Write(wire.Frame{Type: wire.TypeStdin, Payload: []byte("unread")}))
	select {
	case <-guest.writeFailed:
	case <-time.After(2 * time.Second):
		t.Fatal("the stdin frame never reached the guest")
	}
	// The command exited with input still unread: on a real Unix socket the
	// guest side then ends with a reset rather than EOF. The Exit reaching
	// the client first keeps the reset after the failed write.
	require.NoError(t, wire.NewEncoder(guest.w).WriteJSON(wire.TypeExit, wire.Exit{Code: 0}))
	var f wire.Frame
	err := errWithin(t, func() (err error) { f, err = wire.NewDecoder(stream).Read(); return err })
	require.NoError(t, err)
	assert.Equal(t, wire.TypeExit, f.Type)
	require.NoError(t, guest.w.CloseWithError(&net.OpError{Op: "read", Net: "unix", Err: os.NewSyscallError("read", syscall.ECONNRESET)}))

	assert.Eventually(t, func() bool { return strings.Contains(logs.String(), `level=DEBUG msg="exec: guest stream ended"`) },
		2*time.Second, 10*time.Millisecond)
	assert.NotContains(t, logs.String(), "level=WARN")
}

func TestExecResetAfterExitIsNotAWarning(t *testing.T) {
	logs := captureLog(t)
	guest := newWriteFailingGuest() // nothing is written toward it here
	t.Cleanup(func() { guest.w.Close() })
	fm := &fakeManager{exec: func(int, string, wire.ExecRequest) (io.ReadWriteCloser, error) { return guest, nil }}
	resp := upgradeExec(t, serve(t, fm), "demo", wire.ExecRequest{Argv: []string{"true"}}, nil)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	stream, ok := resp.Body.(io.ReadWriteCloser)
	require.True(t, ok)

	// The agent sent Exit and then reset its connection: a healthy session,
	// whether or not the relay ever failed a write toward the guest.
	require.NoError(t, wire.NewEncoder(guest.w).WriteJSON(wire.TypeExit, wire.Exit{Code: 0}))
	var f wire.Frame
	err := errWithin(t, func() (err error) { f, err = wire.NewDecoder(stream).Read(); return err })
	require.NoError(t, err)
	assert.Equal(t, wire.TypeExit, f.Type)
	require.NoError(t, guest.w.CloseWithError(&net.OpError{Op: "read", Net: "unix", Err: os.NewSyscallError("read", syscall.ECONNRESET)}))

	assert.Eventually(t, func() bool { return strings.Contains(logs.String(), `level=DEBUG msg="exec: guest stream ended"`) },
		2*time.Second, 10*time.Millisecond)
	assert.NotContains(t, logs.String(), "level=WARN")
}

func TestExecResetBeforeExitIsAWarning(t *testing.T) {
	logs := captureLog(t)
	guest := newWriteFailingGuest() // nothing is written toward it here
	t.Cleanup(func() { guest.w.Close() })
	fm := &fakeManager{exec: func(int, string, wire.ExecRequest) (io.ReadWriteCloser, error) { return guest, nil }}
	resp := upgradeExec(t, serve(t, fm), "demo", wire.ExecRequest{Argv: []string{"true"}}, nil)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	stream, ok := resp.Body.(io.ReadWriteCloser)
	require.True(t, ok)

	// The agent died mid-command: output, then a reset with no Exit.
	require.NoError(t, wire.NewEncoder(guest.w).Write(wire.Frame{Type: wire.TypeStdout, Payload: []byte("partial")}))
	var f wire.Frame
	err := errWithin(t, func() (err error) { f, err = wire.NewDecoder(stream).Read(); return err })
	require.NoError(t, err)
	assert.Equal(t, wire.TypeStdout, f.Type)
	assert.Equal(t, "partial", string(f.Payload))
	require.NoError(t, guest.w.CloseWithError(&net.OpError{Op: "read", Net: "unix", Err: os.NewSyscallError("read", syscall.ECONNRESET)}))

	assert.Eventually(t, func() bool { return strings.Contains(logs.String(), `level=WARN msg="exec: guest stream ended"`) },
		2*time.Second, 10*time.Millisecond)
}

// TestMaxExecRequestIsTheFrameLimit pins the daemon's cap on an exec body to
// the frame limit the manager checks the request against.
func TestMaxExecRequestIsTheFrameLimit(t *testing.T) {
	assert.Equal(t, wire.MaxPayload, maxExecRequest)
}
