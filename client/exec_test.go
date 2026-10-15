package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bufConn is a hijacked connection read through the server's buffered
// reader, which may already hold bytes the client sent after its request.
type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (c bufConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// execHandler returns a handler that decodes the exec request, hijacks the
// connection, writes the 101 and runs h on the raw connection, which it
// closes when h returns.
func execHandler(t *testing.T, h func(req wire.ExecRequest, conn net.Conn)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req wire.ExecRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		_, err = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: " + api.ExecUpgrade + "\r\nConnection: Upgrade\r\n\r\n")
		require.NoError(t, err)
		require.NoError(t, rw.Flush())
		h(req, bufConn{Conn: conn, r: rw.Reader})
	}
}

// execStub returns a stub whose exec handler hijacks, writes the 101, and
// runs h on the raw connection with the decoded request.
func execStub(t *testing.T, h func(req wire.ExecRequest, conn net.Conn)) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("POST /v1/workspaces/{name}/exec", execHandler(t, h))
	return stub(t, mux)
}

// readUntilEOF reads frames from conn up to and including StdinEOF and
// returns the concatenated Stdin payloads.
func readUntilEOF(t *testing.T, conn net.Conn) string {
	t.Helper()
	dec := wire.NewDecoder(conn)
	var in bytes.Buffer
	for {
		f, err := dec.Read()
		if !assert.NoError(t, err) {
			return in.String()
		}
		if f.Type == wire.TypeStdinEOF {
			return in.String()
		}
		assert.Equal(t, wire.TypeStdin, f.Type)
		in.Write(f.Payload)
	}
}

func TestExecRoundTrip(t *testing.T) {
	c := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
		assert.Equal(t, []string{"cat"}, req.Argv)
		assert.Equal(t, "bob", req.User)
		assert.Equal(t, "/tmp", req.Dir)
		dec, enc := wire.NewDecoder(conn), wire.NewEncoder(conn)
		require.NoError(t, enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: wire.StdinWindow}))
		f, _ := dec.Read()
		assert.Equal(t, wire.TypeStdin, f.Type)
		assert.Equal(t, "abc", string(f.Payload))
		f, _ = dec.Read()
		assert.Equal(t, wire.TypeStdinEOF, f.Type)
		enc.Write(wire.Frame{Type: wire.TypeStdout, Payload: []byte("out")})
		enc.Write(wire.Frame{Type: wire.TypeStderr, Payload: []byte("err")})
		enc.WriteJSON(wire.TypeExit, wire.Exit{Code: 3})
	})
	var out, errb bytes.Buffer
	code, err := c.Exec(ctx, "demo", wire.ExecRequest{Argv: []string{"cat"}, User: "bob", Dir: "/tmp"}, strings.NewReader("abc"), &out, &errb)
	require.NoError(t, err)
	assert.Equal(t, 3, code)
	assert.Equal(t, "out", out.String())
	assert.Equal(t, "err", errb.String())
}

func TestExecNilStdinSendsEOFAtOnce(t *testing.T) {
	c := execStub(t, func(_ wire.ExecRequest, conn net.Conn) {
		f, err := wire.NewDecoder(conn).Read()
		require.NoError(t, err)
		assert.Equal(t, wire.TypeStdinEOF, f.Type)
		assert.Empty(t, f.Payload)
		wire.NewEncoder(conn).WriteJSON(wire.TypeExit, wire.Exit{Code: 0})
	})
	code, err := c.Exec(ctx, "demo", wire.ExecRequest{Argv: []string{"true"}}, nil, io.Discard, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 0, code)
}

func TestExecChunksLargeStdin(t *testing.T) {
	input := bytes.Repeat([]byte("0123456789abcdef"), (3*wire.ChunkSize)/16)
	input = append(input, 'z')
	require.Len(t, input, 3*wire.ChunkSize+1)
	var got bytes.Buffer
	frames := 0
	c := execStub(t, func(_ wire.ExecRequest, conn net.Conn) {
		require.NoError(t, wire.NewEncoder(conn).WriteJSON(wire.TypeCredit, wire.Credit{Bytes: wire.StdinWindow}))
		dec := wire.NewDecoder(conn)
		for {
			f, err := dec.Read()
			require.NoError(t, err)
			if f.Type == wire.TypeStdinEOF {
				break
			}
			require.Equal(t, wire.TypeStdin, f.Type)
			assert.LessOrEqual(t, len(f.Payload), wire.ChunkSize)
			got.Write(f.Payload)
			frames++
		}
		wire.NewEncoder(conn).WriteJSON(wire.TypeExit, wire.Exit{Code: 0})
	})
	code, err := c.Exec(ctx, "demo", wire.ExecRequest{Argv: []string{"cat"}}, bytes.NewReader(input), io.Discard, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, input, got.Bytes())
	assert.GreaterOrEqual(t, frames, 4)
}

func TestExecErrorFrame(t *testing.T) {
	c := execStub(t, func(_ wire.ExecRequest, conn net.Conn) {
		readUntilEOF(t, conn)
		wire.NewEncoder(conn).WriteJSON(wire.TypeError, wire.Error{Message: `unknown user "bob"`})
	})
	code, err := c.Exec(ctx, "demo", wire.ExecRequest{Argv: []string{"id"}, User: "bob"}, nil, io.Discard, io.Discard)
	var e *ExecError
	require.ErrorAs(t, err, &e)
	assert.Equal(t, `unknown user "bob"`, e.Message)
	assert.EqualError(t, err, `unknown user "bob"`)
	assert.Equal(t, 0, code)
}

func TestExecConnectionLost(t *testing.T) {
	c := execStub(t, func(_ wire.ExecRequest, conn net.Conn) {
		readUntilEOF(t, conn)
		wire.NewEncoder(conn).Write(wire.Frame{Type: wire.TypeStdout, Payload: []byte("partial")})
	})
	var out bytes.Buffer
	_, err := c.Exec(ctx, "demo", wire.ExecRequest{Argv: []string{"sleep", "1"}}, nil, &out, io.Discard)
	assert.ErrorIs(t, err, ErrConnectionLost)
	assert.EqualError(t, err, "connection to guest lost")
	assert.Equal(t, "partial", out.String())
}

func TestExecConnectionLostMidFrame(t *testing.T) {
	c := execStub(t, func(_ wire.ExecRequest, conn net.Conn) {
		readUntilEOF(t, conn)
		conn.Write([]byte{byte(wire.TypeStdout), 0, 0, 0, 9, 'x'})
	})
	_, err := c.Exec(ctx, "demo", wire.ExecRequest{Argv: []string{"true"}}, nil, io.Discard, io.Discard)
	assert.ErrorIs(t, err, ErrConnectionLost)
	assert.EqualError(t, err, "connection to guest lost")
}

func TestExecOversizedFrameIsConnectionLost(t *testing.T) {
	c := execStub(t, func(_ wire.ExecRequest, conn net.Conn) {
		readUntilEOF(t, conn)
		conn.Write([]byte{byte(wire.TypeStdout), 0xff, 0xff, 0xff, 0xff})
	})
	_, err := c.Exec(ctx, "demo", wire.ExecRequest{Argv: []string{"true"}}, nil, io.Discard, io.Discard)
	assert.ErrorIs(t, err, ErrConnectionLost)
	assert.ErrorContains(t, err, "connection to guest lost: frame payload over 2 MiB")
}

func TestExecMalformedExitIsError(t *testing.T) {
	c := execStub(t, func(_ wire.ExecRequest, conn net.Conn) {
		readUntilEOF(t, conn)
		wire.NewEncoder(conn).Write(wire.Frame{Type: wire.TypeExit, Payload: []byte("{")})
	})
	_, err := c.Exec(ctx, "demo", wire.ExecRequest{Argv: []string{"true"}}, nil, io.Discard, io.Discard)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrProtocol)
	assert.ErrorContains(t, err, "exec: protocol error: malformed exit frame: ")
	assert.NotErrorIs(t, err, ErrConnectionLost)
}

func TestExecMalformedErrorFrame(t *testing.T) {
	c := execStub(t, func(_ wire.ExecRequest, conn net.Conn) {
		readUntilEOF(t, conn)
		wire.NewEncoder(conn).Write(wire.Frame{Type: wire.TypeError, Payload: []byte("{")})
	})
	_, err := c.Exec(ctx, "demo", wire.ExecRequest{Argv: []string{"true"}}, nil, io.Discard, io.Discard)
	assert.ErrorIs(t, err, ErrProtocol)
	assert.ErrorContains(t, err, "exec: protocol error: malformed error frame: ")
	var e *ExecError
	assert.False(t, errors.As(err, &e))
}

func TestExecUnexpectedFrame(t *testing.T) {
	c := execStub(t, func(_ wire.ExecRequest, conn net.Conn) {
		readUntilEOF(t, conn)
		wire.NewEncoder(conn).WriteJSON(wire.TypeHello, wire.Hello{Protocol: 1})
	})
	_, err := c.Exec(ctx, "demo", wire.ExecRequest{Argv: []string{"true"}}, nil, io.Discard, io.Discard)
	assert.ErrorIs(t, err, ErrProtocol)
	assert.EqualError(t, err, "exec: protocol error: unexpected frame hello")
}

// failWriter fails every write.
type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestExecWriteErrors(t *testing.T) {
	for _, tc := range []struct {
		typ  wire.Type
		want string
	}{
		{wire.TypeStdout, "exec: write stdout: disk full"},
		{wire.TypeStderr, "exec: write stderr: disk full"},
	} {
		t.Run(tc.typ.String(), func(t *testing.T) {
			c := execStub(t, func(_ wire.ExecRequest, conn net.Conn) {
				readUntilEOF(t, conn)
				wire.NewEncoder(conn).Write(wire.Frame{Type: tc.typ, Payload: []byte("x")})
				io.Copy(io.Discard, conn)
			})
			_, err := c.Exec(ctx, "demo", wire.ExecRequest{Argv: []string{"true"}}, nil, failWriter{}, failWriter{})
			assert.EqualError(t, err, tc.want)
		})
	}
}

func TestExecNonUpgradeStatus(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/{name}/exec", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(api.ErrorResponse{Error: "wrong workspace state: workspace is stopped"})
	})
	_, err := stub(t, mux).Exec(ctx, "demo", wire.ExecRequest{Argv: []string{"true"}}, nil, io.Discard, io.Discard)
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, 409, e.Status)
	assert.EqualError(t, err, "wrong workspace state: workspace is stopped")
}

func TestExecUnexpectedSuccessStatus(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/{name}/exec", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("{}"))
	})
	_, err := stub(t, mux).Exec(ctx, "demo", wire.ExecRequest{Argv: []string{"true"}}, nil, io.Discard, io.Discard)
	assert.EqualError(t, err, "exec: unexpected status 200")
}

func TestExecWrongUpgradeToken(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/{name}/exec", func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		require.NoError(t, err)
		defer conn.Close()
		rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		rw.Flush()
	})
	_, err := stub(t, mux).Exec(ctx, "demo", wire.ExecRequest{Argv: []string{"true"}}, nil, io.Discard, io.Discard)
	assert.EqualError(t, err, `exec: upgraded to "websocket", want "hvm-exec/2"`)
}

func TestExecSendsUpgradeHeadersAndOwner(t *testing.T) {
	mux := http.NewServeMux()
	upgrade := execHandler(t, func(_ wire.ExecRequest, conn net.Conn) {
		readUntilEOF(t, conn)
		wire.NewEncoder(conn).WriteJSON(wire.TypeExit, wire.Exit{Code: 0})
	})
	mux.HandleFunc("POST /v1/workspaces/{name}/exec", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, api.ExecUpgrade, r.Header.Get("Upgrade"))
		assert.Contains(t, r.Header.Get("Connection"), "Upgrade")
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		assert.Equal(t, "1000", r.URL.Query().Get("owner"))
		assert.Equal(t, "/v1/workspaces/de%20mo/exec", r.URL.EscapedPath())
		assert.Equal(t, "de mo", r.PathValue("name"))
		upgrade(w, r)
	})
	c := stub(t, mux)
	c.Owner = "1000"
	code, err := c.Exec(ctx, "de mo", wire.ExecRequest{Argv: []string{"true"}}, nil, io.Discard, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 0, code)
}

func TestExecCancelledContext(t *testing.T) {
	c := execStub(t, func(_ wire.ExecRequest, conn net.Conn) {
		// Never answer; end when the client closes its side.
		io.Copy(io.Discard, conn)
	})
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := c.Exec(cctx, "demo", wire.ExecRequest{Argv: []string{"sleep", "100"}}, nil, io.Discard, io.Discard)
		done <- err
	}()
	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
		assert.Less(t, time.Since(start), time.Second)
	case <-time.After(time.Second):
		t.Fatal("Exec did not return after the context was cancelled")
	}
}

// blockingReader is a stdin that never returns from Read until closed.
type blockingReader struct{ done chan struct{} }

func (b blockingReader) Read([]byte) (int, error) {
	<-b.done
	return 0, io.EOF
}

func TestExecDoesNotWaitForStdin(t *testing.T) {
	c := execStub(t, func(_ wire.ExecRequest, conn net.Conn) {
		wire.NewEncoder(conn).WriteJSON(wire.TypeExit, wire.Exit{Code: 7})
	})
	stdin := blockingReader{done: make(chan struct{})}
	defer close(stdin.done)
	done := make(chan struct{})
	var code int
	var err error
	go func() {
		code, err = c.Exec(ctx, "demo", wire.ExecRequest{Argv: []string{"true"}}, stdin, io.Discard, io.Discard)
		close(done)
	}()
	select {
	case <-done:
		require.NoError(t, err)
		assert.Equal(t, 7, code)
	case <-time.After(5 * time.Second):
		t.Fatal("Exec waited for a stdin read that never returns")
	}
}

// readFrames decodes frames from dec in a goroutine and delivers them on the
// returned channel, which is closed when dec fails.
func readFrames(dec *wire.Decoder) <-chan wire.Frame {
	frames := make(chan wire.Frame)
	go func() {
		defer close(frames)
		for {
			f, err := dec.Read()
			if err != nil {
				return
			}
			frames <- f
		}
	}()
	return frames
}

// readStdinBytesUntilQuiet sums the Stdin payloads from frames until none
// arrives for quiet, and returns the sum.
func readStdinBytesUntilQuiet(t *testing.T, frames <-chan wire.Frame, quiet time.Duration) int {
	t.Helper()
	n := 0
	for {
		select {
		case f, ok := <-frames:
			if !assert.True(t, ok, "stream ended") {
				return n
			}
			assert.Equal(t, wire.TypeStdin, f.Type)
			n += len(f.Payload)
		case <-time.After(quiet):
			return n
		}
	}
}

func TestExecHonoursCredits(t *testing.T) {
	// The fake agent grants 256 KiB, reads Stdin frames, then grants 64 KiB
	// more after a pause.
	got := make(chan int, 2) // bytes received before and after the second credit
	c := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
		enc, frames := wire.NewEncoder(conn), readFrames(wire.NewDecoder(conn))
		require.NoError(t, enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: wire.StdinWindow}))
		got <- readStdinBytesUntilQuiet(t, frames, 200*time.Millisecond)
		require.NoError(t, enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: wire.CreditStep}))
		got <- readStdinBytesUntilQuiet(t, frames, 200*time.Millisecond)
		require.NoError(t, enc.WriteJSON(wire.TypeExit, wire.Exit{Code: 0}))
	})
	stdin := bytes.NewReader(make([]byte, wire.StdinWindow+wire.CreditStep+1))
	code, err := c.Exec(ctx, "ws", wire.ExecRequest{Argv: []string{"cat"}}, stdin, io.Discard, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, wire.StdinWindow, <-got)
	assert.Equal(t, wire.CreditStep, <-got)
}

// With stdin nil the host sends StdinEOF at once, before any credit, and the
// window granted after it is ignored.
func TestExecCreditWithNilStdinIsIgnored(t *testing.T) {
	c := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
		enc := wire.NewEncoder(conn)
		assert.Empty(t, readUntilEOF(t, conn)) // StdinEOF at once
		require.NoError(t, enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: wire.StdinWindow}))
		require.NoError(t, enc.WriteJSON(wire.TypeExit, wire.Exit{Code: 0}))
	})
	code, err := c.Exec(ctx, "ws", wire.ExecRequest{Argv: []string{"id"}}, nil, io.Discard, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 0, code)
}

func TestExecMalformedCreditIsProtocolError(t *testing.T) {
	for _, payload := range []string{"{", `{"bytes":-1}`} {
		t.Run(payload, func(t *testing.T) {
			c := execStub(t, func(_ wire.ExecRequest, conn net.Conn) {
				wire.NewEncoder(conn).Write(wire.Frame{Type: wire.TypeCredit, Payload: []byte(payload)})
				io.Copy(io.Discard, conn)
			})
			_, err := c.Exec(ctx, "demo", wire.ExecRequest{Argv: []string{"true"}}, strings.NewReader("x"), io.Discard, io.Discard)
			assert.ErrorIs(t, err, ErrProtocol)
			assert.ErrorContains(t, err, "exec: protocol error: malformed credit frame")
		})
	}
}

// Credit beyond the window is a protocol error, not an overflow: the agent
// never has more than wire.StdinWindow outstanding, so a grant that would
// take the window past it ends the session with ErrProtocol.
func TestExecCreditOverWindowIsProtocolError(t *testing.T) {
	for name, credits := range map[string][]int{
		"max int after window": {wire.StdinWindow, math.MaxInt},
		"two windows":          {wire.StdinWindow, wire.StdinWindow},
	} {
		t.Run(name, func(t *testing.T) {
			c := execStub(t, func(_ wire.ExecRequest, conn net.Conn) {
				enc := wire.NewEncoder(conn)
				for _, n := range credits {
					enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: n})
				}
				io.Copy(io.Discard, conn)
			})
			_, err := c.Exec(ctx, "demo", wire.ExecRequest{Argv: []string{"true"}}, strings.NewReader("x"), io.Discard, io.Discard)
			assert.ErrorIs(t, err, ErrProtocol)
			assert.ErrorContains(t, err, "exec: protocol error: malformed credit frame: credit")
			assert.ErrorContains(t, err, "over window")
		})
	}
}

// Without credit no Stdin frame is sent, and a session that ends while the
// stdin sender waits for credit unblocks it: Exec returns and the stub sees
// the stream close with no Stdin frame.
func TestExecEndsWhileWaitingForCredit(t *testing.T) {
	c := execStub(t, func(_ wire.ExecRequest, conn net.Conn) {
		time.Sleep(100 * time.Millisecond) // time for a Stdin frame to arrive, were one sent
		wire.NewEncoder(conn).WriteJSON(wire.TypeExit, wire.Exit{Code: 4})
		f, err := wire.NewDecoder(conn).Read()
		assert.Error(t, err, "unexpected frame %v", f.Type)
	})
	code, err := c.Exec(ctx, "demo", wire.ExecRequest{Argv: []string{"true"}}, strings.NewReader("never sent"), io.Discard, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 4, code)
}

// A Credit that arrives after stdin has ended is no error and sends nothing:
// the stub sees no frame after StdinEOF.
func TestExecCreditAfterStdinEOF(t *testing.T) {
	c := execStub(t, func(_ wire.ExecRequest, conn net.Conn) {
		enc := wire.NewEncoder(conn)
		require.NoError(t, enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: wire.CreditStep}))
		assert.Equal(t, "in", readUntilEOF(t, conn))
		require.NoError(t, enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: wire.CreditStep}))
		require.NoError(t, enc.WriteJSON(wire.TypeExit, wire.Exit{Code: 0}))
		f, err := wire.NewDecoder(conn).Read()
		assert.Error(t, err, "unexpected frame %v after StdinEOF", f.Type)
	})
	code, err := c.Exec(ctx, "demo", wire.ExecRequest{Argv: []string{"cat"}}, strings.NewReader("in"), io.Discard, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 0, code)
}

// A cancel while the stdin sender waits for credit that never comes ends
// Exec with the context's error.
func TestExecCancelWhileWaitingForCredit(t *testing.T) {
	c := execStub(t, func(_ wire.ExecRequest, conn net.Conn) {
		io.Copy(io.Discard, conn) // no credit; until the client closes the stream
	})
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	time.AfterFunc(100*time.Millisecond, cancel)
	done := make(chan error, 1)
	go func() {
		_, err := c.Exec(cctx, "demo", wire.ExecRequest{Argv: []string{"cat"}}, strings.NewReader("never sent"), io.Discard, io.Discard)
		done <- err
	}()
	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("Exec did not return after the context was cancelled")
	}
}

// fakeTTY is a terminal whose Read yields its input once, then blocks until
// close; Write collects the output.
type fakeTTY struct {
	mu     sync.Mutex
	in     []byte
	out    bytes.Buffer
	closed chan struct{}
	once   sync.Once
}

func newFakeTTY(input string) *fakeTTY {
	return &fakeTTY{in: []byte(input), closed: make(chan struct{})}
}

func (f *fakeTTY) Read(p []byte) (int, error) {
	f.mu.Lock()
	if len(f.in) > 0 {
		n := copy(p, f.in)
		f.in = f.in[n:]
		f.mu.Unlock()
		return n, nil
	}
	f.mu.Unlock()
	<-f.closed
	return 0, io.EOF
}

func (f *fakeTTY) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.out.Write(p)
}

func (f *fakeTTY) written() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.out.String()
}

func (f *fakeTTY) close() { f.once.Do(func() { close(f.closed) }) }

func TestExecTTYSendsPtyResizeAndOutput(t *testing.T) {
	var seen wire.ExecRequest
	c := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
		seen = req
		enc, dec := wire.NewEncoder(conn), wire.NewDecoder(conn)
		require.NoError(t, enc.WriteJSON(wire.TypeCredit, wire.Credit{Bytes: wire.StdinWindow}))
		f, err := dec.Read()
		require.NoError(t, err)
		require.Equal(t, wire.TypeResize, f.Type)
		var s wire.Size
		require.NoError(t, f.Unmarshal(&s))
		assert.Equal(t, wire.Size{Rows: 50, Cols: 132}, s)
		require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeStdout, Payload: []byte("$ ")}))
		f, err = dec.Read()
		require.NoError(t, err)
		assert.Equal(t, wire.TypeStdin, f.Type)
		assert.Equal(t, "ls\r", string(f.Payload))
		require.NoError(t, enc.WriteJSON(wire.TypeExit, wire.Exit{Code: 3}))
	})
	tty := newFakeTTY("ls\r")
	defer tty.close()
	resize := make(chan wire.Size, 1)
	resize <- wire.Size{Rows: 50, Cols: 132}
	code, err := c.ExecTTY(ctx, "ws", wire.ExecRequest{Argv: []string{"sh"}, Term: "xterm", Rows: 24, Cols: 80}, tty, resize)
	require.NoError(t, err)
	assert.Equal(t, 3, code)
	assert.True(t, seen.Pty)
	assert.Equal(t, "xterm", seen.Term)
	assert.Equal(t, uint16(24), seen.Rows)
	assert.Equal(t, "$ ", tty.written())
}

// A resize sent while the session runs reaches the agent as a Resize frame;
// a nil resize channel is allowed.
func TestExecTTYResizeDuringSession(t *testing.T) {
	c := execStub(t, func(req wire.ExecRequest, conn net.Conn) {
		enc, dec := wire.NewEncoder(conn), wire.NewDecoder(conn)
		require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeStdout, Payload: []byte("ready")}))
		f, err := dec.Read()
		require.NoError(t, err)
		require.Equal(t, wire.TypeResize, f.Type)
		var s wire.Size
		require.NoError(t, f.Unmarshal(&s))
		assert.Equal(t, wire.Size{Rows: 10, Cols: 20}, s)
		require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeStderr, Payload: []byte("!")}))
		require.NoError(t, enc.WriteJSON(wire.TypeExit, wire.Exit{Code: 0}))
	})
	resize := make(chan wire.Size)
	tty := &signalTTY{fakeTTY: newFakeTTY(""), ready: make(chan struct{})}
	defer tty.close()
	go func() {
		<-tty.ready
		resize <- wire.Size{Rows: 10, Cols: 20}
	}()
	code, err := c.ExecTTY(ctx, "ws", wire.ExecRequest{Argv: []string{"sh"}}, tty, resize)
	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, "ready!", tty.written())

	c = execStub(t, func(req wire.ExecRequest, conn net.Conn) {
		assert.True(t, req.Pty)
		require.NoError(t, wire.NewEncoder(conn).WriteJSON(wire.TypeExit, wire.Exit{Code: 1}))
	})
	code, err = c.ExecTTY(ctx, "ws", wire.ExecRequest{Argv: []string{"sh"}}, tty, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, code)
}

// signalTTY closes ready on its first write.
type signalTTY struct {
	*fakeTTY
	ready chan struct{}
	once  sync.Once
}

func (s *signalTTY) Write(p []byte) (int, error) {
	defer s.once.Do(func() { close(s.ready) })
	return s.fakeTTY.Write(p)
}

func TestExecTTYConnectionLost(t *testing.T) {
	c := execStub(t, func(req wire.ExecRequest, conn net.Conn) {})
	tty := newFakeTTY("")
	defer tty.close()
	_, err := c.ExecTTY(ctx, "ws", wire.ExecRequest{Argv: []string{"sh"}}, tty, nil)
	assert.ErrorIs(t, err, ErrConnectionLost)
}
