package agent_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kenaucly/hvm/agent"
	"github.com/kenaucly/hvm/agent/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeProcess is a Process the test drives: what Serve writes to Stdin()
// lands in stdinR; outW and errW are the write ends Serve reads from;
// finish ends the output and releases Wait with a code; Wait closes the
// outputs too, as os/exec does, and waitWithPipesOpen records whether they
// were still open then; signals records Signal calls in order and onSignal,
// when set, reacts to each; resized is the size of the last Resize.
type fakeProcess struct {
	stdinR *io.PipeReader
	stdinW *io.PipeWriter
	outR   *io.PipeReader
	outW   *io.PipeWriter
	errR   *io.PipeReader
	errW   *io.PipeWriter
	exit   chan int
	// waitErr, when set, is what Wait returns as its error.
	waitErr error
	// finished is set by finish; waitWithPipesOpen by Wait when it was
	// called before finish had closed the outputs.
	finished          atomic.Bool
	waitWithPipesOpen atomic.Bool

	mu       sync.Mutex
	signals  []syscall.Signal
	onSignal func(syscall.Signal)
	resized  wire.Size
}

func newFakeProcess() *fakeProcess {
	p := &fakeProcess{exit: make(chan int, 1)}
	p.stdinR, p.stdinW = io.Pipe()
	p.outR, p.outW = io.Pipe()
	p.errR, p.errW = io.Pipe()
	return p
}

func (p *fakeProcess) Stdin() io.WriteCloser { return p.stdinW }
func (p *fakeProcess) Stdout() io.Reader     { return p.outR }
func (p *fakeProcess) Stderr() io.Reader     { return p.errR }

func (p *fakeProcess) Wait() (int, error) {
	code := <-p.exit
	p.waitWithPipesOpen.Store(!p.finished.Load())
	p.outW.Close()
	p.errW.Close()
	return code, p.waitErr
}

func (p *fakeProcess) Signal(sig syscall.Signal) error {
	p.mu.Lock()
	p.signals = append(p.signals, sig)
	hook := p.onSignal
	p.mu.Unlock()
	if hook != nil {
		hook(sig)
	}
	return nil
}

func (p *fakeProcess) Resize(rows, cols uint16) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resized = wire.Size{Rows: rows, Cols: cols}
	return nil
}

// lastResize returns the size of the last Resize, zero before any.
func (p *fakeProcess) lastResize() wire.Size {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.resized
}

// finish closes both outputs, as a dying process does, and lets Wait
// return code.
func (p *fakeProcess) finish(code int) {
	p.finished.Store(true)
	p.outW.Close()
	p.errW.Close()
	p.exit <- code
}

// recorded returns the signals delivered so far.
func (p *fakeProcess) recorded() []syscall.Signal {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]syscall.Signal(nil), p.signals...)
}

// fakeRunner records the request and returns proc, or startErr when set.
// started is closed when Start is called.
type fakeRunner struct {
	req      wire.ExecRequest
	proc     *fakeProcess
	startErr error
	started  chan struct{}
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{proc: newFakeProcess(), started: make(chan struct{})}
}

func (r *fakeRunner) Start(_ context.Context, req wire.ExecRequest) (agent.Process, error) {
	r.req = req
	close(r.started)
	if r.startErr != nil {
		return nil, r.startErr
	}
	return r.proc, nil
}

// wasStarted reports whether Start was called.
func (r *fakeRunner) wasStarted() bool {
	select {
	case <-r.started:
		return true
	default:
		return false
	}
}

// session starts Serve on one end of a net.Pipe, reads and checks the Hello,
// and returns the host end with an encoder and decoder on it plus the Serve
// result channel.
func session(t *testing.T, r *fakeRunner) (net.Conn, *wire.Encoder, *wire.Decoder, <-chan error) {
	t.Helper()
	return sessionContext(t, context.Background(), r)
}

// sessionContext is session with Serve running under ctx.
func sessionContext(t *testing.T, ctx context.Context, r *fakeRunner) (net.Conn, *wire.Encoder, *wire.Decoder, <-chan error) {
	t.Helper()
	return serveSession(t, ctx, r, &fakeMounter{}, &fakeSecrets{})
}

// serveSession is sessionContext with any Runner, nil included, the
// Mounter m and the SecretWriter sw.
func serveSession(t *testing.T, ctx context.Context, r agent.Runner, m agent.Mounter, sw agent.SecretWriter) (net.Conn, *wire.Encoder, *wire.Decoder, <-chan error) {
	t.Helper()
	return serveFreezer(t, ctx, r, m, sw, nil)
}

// serveFreezer is serveSession with the Freezer fz, nil included.
func serveFreezer(t *testing.T, ctx context.Context, r agent.Runner, m agent.Mounter, sw agent.SecretWriter, fz agent.Freezer) (net.Conn, *wire.Encoder, *wire.Decoder, <-chan error) {
	t.Helper()
	return serveIdentifier(t, ctx, r, m, sw, fz, nil)
}

// serveIdentifier is serveFreezer with the Identifier idf, nil included.
func serveIdentifier(t *testing.T, ctx context.Context, r agent.Runner, m agent.Mounter, sw agent.SecretWriter, fz agent.Freezer, idf agent.Identifier) (net.Conn, *wire.Encoder, *wire.Decoder, <-chan error) {
	t.Helper()
	return serveEnvironment(t, ctx, r, m, sw, fz, idf, nil)
}

// serveEnvironment is serveIdentifier with the Environment env, nil
// included.
func serveEnvironment(t *testing.T, ctx context.Context, r agent.Runner, m agent.Mounter, sw agent.SecretWriter, fz agent.Freezer, idf agent.Identifier, env agent.Environment) (net.Conn, *wire.Encoder, *wire.Decoder, <-chan error) {
	t.Helper()
	host, guest := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- agent.Serve(ctx, guest, r, m, sw, fz, idf, env, "test") }()
	t.Cleanup(func() { host.Close() })

	enc, dec := wire.NewEncoder(host), wire.NewDecoder(host)
	f, err := dec.Read()
	require.NoError(t, err)
	require.Equal(t, wire.TypeHello, f.Type)
	var hello wire.Hello
	require.NoError(t, f.Unmarshal(&hello))
	assert.Equal(t, wire.Protocol, hello.Protocol)
	assert.Equal(t, 11, hello.Protocol)
	assert.Equal(t, "test", hello.Version)
	return host, enc, dec, done
}

// sendExec sends an Exec frame for req.
func sendExec(t *testing.T, enc *wire.Encoder, req wire.ExecRequest) {
	t.Helper()
	require.NoError(t, enc.WriteJSON(wire.TypeExec, req))
}

// waitDone returns Serve's result, failing the test after 2 s.
func waitDone(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return")
		return nil
	}
}

// waitStarted waits for the runner's Start, failing the test after 2 s.
func waitStarted(t *testing.T, r *fakeRunner) {
	t.Helper()
	select {
	case <-r.started:
	case <-time.After(2 * time.Second):
		t.Fatal("Start was not called")
	}
}

// readFrame reads one frame, failing the test on error.
func readFrame(t *testing.T, dec *wire.Decoder) wire.Frame {
	t.Helper()
	f, err := dec.Read()
	require.NoError(t, err)
	return f
}

// readFrameSkippingCredit reads frames until one is not Credit and returns
// it, failing the test on error.
func readFrameSkippingCredit(t *testing.T, dec *wire.Decoder) wire.Frame {
	t.Helper()
	for {
		f := readFrame(t, dec)
		if f.Type != wire.TypeCredit {
			return f
		}
	}
}

// readCredit reads the next frame, requires it to be Credit and returns the
// bytes it grants.
func readCredit(t *testing.T, dec *wire.Decoder) int {
	t.Helper()
	f := readFrame(t, dec)
	require.Equal(t, wire.TypeCredit, f.Type, "payload %q", f.Payload)
	var c wire.Credit
	require.NoError(t, f.Unmarshal(&c))
	return c.Bytes
}

// expectExit reads the next frame and checks it is Exit with code, then
// checks the connection ends.
func expectExit(t *testing.T, dec *wire.Decoder, code int) {
	t.Helper()
	f := readFrame(t, dec)
	require.Equal(t, wire.TypeExit, f.Type, "payload %q", f.Payload)
	var exit wire.Exit
	require.NoError(t, f.Unmarshal(&exit))
	assert.Equal(t, code, exit.Code)
	_, err := dec.Read()
	assert.ErrorIs(t, err, io.EOF)
}

// expectError reads the next frame and checks it is Error with message,
// then checks the connection ends.
func expectError(t *testing.T, dec *wire.Decoder, message string) {
	t.Helper()
	f := readFrame(t, dec)
	require.Equal(t, wire.TypeError, f.Type, "payload %q", f.Payload)
	var e wire.Error
	require.NoError(t, f.Unmarshal(&e))
	assert.Equal(t, message, e.Message)
	_, err := dec.Read()
	assert.ErrorIs(t, err, io.EOF)
}

// waitSignals polls until p has recorded want, failing the test after 1 s.
func waitSignals(t *testing.T, p *fakeProcess, want []syscall.Signal) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if got := p.recorded(); len(got) >= len(want) {
			assert.Equal(t, want, got)
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("signals: got %v, want %v", p.recorded(), want)
}

func TestServeHelloThenExitCode(t *testing.T) {
	r := newFakeRunner()
	_, enc, dec, done := session(t, r)
	sendExec(t, enc, wire.ExecRequest{Argv: []string{"sh", "-c", "exit 3"}})
	waitStarted(t, r)

	go func() {
		_, _ = r.proc.outW.Write([]byte("out"))
		_, _ = r.proc.errW.Write([]byte("err"))
		r.proc.finish(3)
	}()

	got := map[wire.Type]string{}
	for range 2 {
		f := readFrameSkippingCredit(t, dec)
		got[f.Type] += string(f.Payload)
	}
	assert.Equal(t, map[wire.Type]string{wire.TypeStdout: "out", wire.TypeStderr: "err"}, got)
	expectExit(t, dec, 3)
	assert.Equal(t, []string{"sh", "-c", "exit 3"}, r.req.Argv)
	assert.NoError(t, waitDone(t, done))
}

func TestServeStdinPumpedAndClosedOnEOF(t *testing.T) {
	r := newFakeRunner()
	_, enc, dec, done := session(t, r)
	sendExec(t, enc, wire.ExecRequest{Argv: []string{"cat"}})
	readCredit(t, dec)
	waitStarted(t, r)

	stdin := make(chan []byte, 1)
	go func() {
		b, err := io.ReadAll(r.proc.stdinR)
		assert.NoError(t, err)
		stdin <- b
	}()
	require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeStdin, Payload: []byte("ab")}))
	require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeStdin, Payload: []byte("c")}))
	require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeStdinEOF}))
	select {
	case b := <-stdin:
		assert.Equal(t, "abc", string(b))
	case <-time.After(2 * time.Second):
		t.Fatal("stdin was not closed")
	}

	go r.proc.finish(0)
	expectExit(t, dec, 0)
	assert.NoError(t, waitDone(t, done))
}

func TestServeInterleavesStdoutAndStderr(t *testing.T) {
	r := newFakeRunner()
	_, enc, dec, done := session(t, r)
	sendExec(t, enc, wire.ExecRequest{Argv: []string{"x"}})
	waitStarted(t, r)

	go func() {
		_, _ = r.proc.outW.Write([]byte("1"))
		time.Sleep(20 * time.Millisecond)
		_, _ = r.proc.errW.Write([]byte("2"))
		time.Sleep(20 * time.Millisecond)
		_, _ = r.proc.outW.Write([]byte("3"))
		r.proc.finish(0)
	}()

	want := []wire.Frame{
		{Type: wire.TypeStdout, Payload: []byte("1")},
		{Type: wire.TypeStderr, Payload: []byte("2")},
		{Type: wire.TypeStdout, Payload: []byte("3")},
	}
	for _, w := range want {
		assert.Equal(t, w, readFrameSkippingCredit(t, dec))
	}
	expectExit(t, dec, 0)
	assert.NoError(t, waitDone(t, done))
}

func TestServeSignalDeathIs128PlusSignal(t *testing.T) {
	r := newFakeRunner()
	_, enc, dec, done := session(t, r)
	sendExec(t, enc, wire.ExecRequest{Argv: []string{"sleep", "100"}})
	readCredit(t, dec)
	waitStarted(t, r)

	go r.proc.finish(137)
	expectExit(t, dec, 137)
	assert.NoError(t, waitDone(t, done))
}

func TestServeStartErrorIsErrorFrame(t *testing.T) {
	r := newFakeRunner()
	r.startErr = errors.New(`unknown user "bob"`)
	_, enc, dec, done := session(t, r)
	sendExec(t, enc, wire.ExecRequest{Argv: []string{"id"}, User: "bob"})

	expectError(t, dec, `unknown user "bob"`)
	assert.NoError(t, waitDone(t, done))
}

func TestServeEmptyArgvIsError(t *testing.T) {
	r := newFakeRunner()
	_, enc, dec, done := session(t, r)
	sendExec(t, enc, wire.ExecRequest{Argv: nil})

	expectError(t, dec, "argv must not be empty")
	assert.NoError(t, waitDone(t, done))
	assert.False(t, r.wasStarted())
}

func TestServeRelativeDirIsError(t *testing.T) {
	for _, dir := range []string{"src", "~", "~dev/src"} {
		r := newFakeRunner()
		_, enc, dec, done := session(t, r)
		sendExec(t, enc, wire.ExecRequest{Argv: []string{"ls"}, Dir: dir})

		expectError(t, dec, fmt.Sprintf("dir must be absolute: %q", dir))
		assert.NoError(t, waitDone(t, done))
		assert.False(t, r.wasStarted(), dir)
	}
}

// TestServeRefusesBadEnvEntry pins a request env entry without = or with a
// name that is no variable name refused before anything runs, and a Dir
// starting with ~/ accepted.
func TestServeRefusesBadEnvEntry(t *testing.T) {
	for _, tc := range []struct {
		env  []string
		want string
	}{
		{[]string{"NOEQ"}, `bad env entry "NOEQ"`},
		{[]string{"A=1", "1A=x"}, `bad env entry "1A"`},
		{[]string{"=x"}, `bad env entry ""`},
	} {
		r := newFakeRunner()
		_, enc, dec, done := session(t, r)
		sendExec(t, enc, wire.ExecRequest{Argv: []string{"id"}, Env: tc.env})
		expectError(t, dec, tc.want)
		assert.NoError(t, waitDone(t, done))
		assert.False(t, r.wasStarted(), tc.env)
	}

	r := newFakeRunner()
	_, enc, dec, done := session(t, r)
	sendExec(t, enc, wire.ExecRequest{Argv: []string{"id"}, Dir: "~/x", Env: []string{"A=$HOME"}})
	waitStarted(t, r)
	assert.Equal(t, "~/x", r.req.Dir)
	assert.Equal(t, []string{"A=$HOME"}, r.req.Env)
	readCredit(t, dec)
	r.proc.finish(0)
	expectExit(t, dec, 0)
	assert.NoError(t, waitDone(t, done))
}

func TestServeExecRefusesUnknownHook(t *testing.T) {
	for _, hook := range []string{"on_stop", "ON_START", " on_start"} {
		r := newFakeRunner()
		_, enc, dec, done := session(t, r)
		sendExec(t, enc, wire.ExecRequest{Argv: []string{"id"}, Hook: hook})
		expectError(t, dec, fmt.Sprintf("hook %q: unknown name", hook))
		assert.NoError(t, waitDone(t, done))
		assert.False(t, r.wasStarted(), hook)
	}
	for _, hook := range []string{"on_create", "on_start", "on_secrets", "on_data_create"} {
		r := newFakeRunner()
		_, enc, dec, done := session(t, r)
		sendExec(t, enc, wire.ExecRequest{Argv: []string{"id"}, Hook: hook})
		waitStarted(t, r)
		assert.Equal(t, hook, r.req.Hook)
		readCredit(t, dec)
		r.proc.finish(0)
		expectExit(t, dec, 0)
		assert.NoError(t, waitDone(t, done))
	}
}

func TestServeDisconnectTerminatesThenKills(t *testing.T) {
	agent.SetTimings(t, time.Second, 50*time.Millisecond)
	r := newFakeRunner()
	host, enc, _, done := session(t, r)
	sendExec(t, enc, wire.ExecRequest{Argv: []string{"sleep", "100"}})
	waitStarted(t, r)

	require.NoError(t, host.Close())
	waitSignals(t, r.proc, []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL})
	select {
	case err := <-done:
		t.Fatalf("Serve returned before the process exited: %v", err)
	default:
	}

	r.proc.finish(143)
	err := waitDone(t, done)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "peer closed before the command exited")
}

func TestServeDisconnectKillTimerStopsWhenProcessExits(t *testing.T) {
	agent.SetTimings(t, time.Second, 200*time.Millisecond)
	r := newFakeRunner()
	r.proc.onSignal = func(sig syscall.Signal) {
		if sig == syscall.SIGTERM {
			r.proc.finish(143)
		}
	}
	host, enc, _, done := session(t, r)
	sendExec(t, enc, wire.ExecRequest{Argv: []string{"sleep", "100"}})
	waitStarted(t, r)

	require.NoError(t, host.Close())
	assert.Error(t, waitDone(t, done))
	time.Sleep(400 * time.Millisecond)
	assert.Equal(t, []syscall.Signal{syscall.SIGTERM}, r.proc.recorded())
}

func TestServeDisconnectReapsWhenPipesStayOpen(t *testing.T) {
	agent.SetTimings(t, time.Second, 50*time.Millisecond)
	r := newFakeRunner()
	// The leader dies on SIGKILL, but an escaped child keeps the pipes: the
	// fake delivers the exit code without closing outW/errW.
	r.proc.onSignal = func(sig syscall.Signal) {
		if sig == syscall.SIGKILL {
			r.proc.exit <- 137
		}
	}
	host, enc, _, done := session(t, r)
	sendExec(t, enc, wire.ExecRequest{Argv: []string{"sh", "-c", "setsid sleep 300 & wait"}})
	waitStarted(t, r)

	start := time.Now()
	require.NoError(t, host.Close())
	err := waitDone(t, done) // waitDone's 2 s bound is 40 killDelays
	assert.Less(t, time.Since(start), 4*50*time.Millisecond)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "peer closed before the command exited")
	assert.Equal(t, []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL}, r.proc.recorded())
	assert.True(t, r.proc.waitWithPipesOpen.Load(), "Wait was called with the output pipes still open")
}

func TestServeDisconnectExitBeforeReapEndsAtOnce(t *testing.T) {
	agent.SetTimings(t, time.Second, 300*time.Millisecond)
	r := newFakeRunner()
	r.proc.onSignal = func(sig syscall.Signal) {
		if sig == syscall.SIGKILL {
			r.proc.finish(137) // a normal death: pipes close, then the code
		}
	}
	host, enc, _, done := session(t, r)
	sendExec(t, enc, wire.ExecRequest{Argv: []string{"sleep", "100"}})
	waitStarted(t, r)
	start := time.Now()
	require.NoError(t, host.Close())
	assert.Error(t, waitDone(t, done))
	assert.Less(t, time.Since(start), 500*time.Millisecond, "ended at the SIGKILL, not at the reap timer")
	assert.False(t, r.proc.waitWithPipesOpen.Load())
	time.Sleep(400 * time.Millisecond) // past where the reap timer would have fired: nothing panics
}

func TestServeRequestTimeout(t *testing.T) {
	agent.SetTimings(t, 100*time.Millisecond, time.Second)
	r := newFakeRunner()
	_, _, dec, done := session(t, r)

	read := make(chan error, 1)
	go func() {
		_, err := dec.Read()
		read <- err
	}()
	select {
	case err := <-read:
		assert.ErrorIs(t, err, io.EOF)
	case <-time.After(time.Second):
		t.Fatal("connection not closed after the request timeout")
	}
	err := waitDone(t, done)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "request")
	assert.False(t, r.wasStarted())
}

func TestServeProbeIsNotAnError(t *testing.T) {
	r := newFakeRunner()
	host, _, _, done := session(t, r)

	require.NoError(t, host.Close())
	assert.NoError(t, waitDone(t, done))
	assert.False(t, r.wasStarted())
}

func TestServeNonExecFirstFrameIsError(t *testing.T) {
	r := newFakeRunner()
	_, enc, dec, done := session(t, r)
	require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeStdin, Payload: []byte("x")}))

	expectError(t, dec, "expected exec, connect, setup, freeze or thaw, got stdin")
	assert.Error(t, waitDone(t, done))
	assert.False(t, r.wasStarted())
}

func TestServeBadExecPayloadIsError(t *testing.T) {
	r := newFakeRunner()
	_, enc, dec, done := session(t, r)
	require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeExec, Payload: []byte("{")}))

	f := readFrame(t, dec)
	require.Equal(t, wire.TypeError, f.Type)
	var e wire.Error
	require.NoError(t, f.Unmarshal(&e))
	assert.Contains(t, e.Message, "bad exec request: ")
	assert.Error(t, waitDone(t, done))
	assert.False(t, r.wasStarted())
}

func TestServeIgnoresStdinAfterEOF(t *testing.T) {
	r := newFakeRunner()
	_, enc, dec, done := session(t, r)
	sendExec(t, enc, wire.ExecRequest{Argv: []string{"true"}})
	readCredit(t, dec)
	waitStarted(t, r)

	stdin := make(chan []byte, 1)
	go func() {
		b, err := io.ReadAll(r.proc.stdinR)
		assert.NoError(t, err)
		stdin <- b
	}()
	require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeStdinEOF}))
	require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeStdin, Payload: []byte("late")}))
	select {
	case b := <-stdin:
		assert.Empty(t, b)
	case <-time.After(2 * time.Second):
		t.Fatal("stdin was not closed")
	}

	go r.proc.finish(0)
	expectExit(t, dec, 0)
	assert.NoError(t, waitDone(t, done))
}

func TestServeOutputChunksFitChunkSize(t *testing.T) {
	r := newFakeRunner()
	_, enc, dec, done := session(t, r)
	sendExec(t, enc, wire.ExecRequest{Argv: []string{"yes"}})
	waitStarted(t, r)

	input := make([]byte, 3*wire.ChunkSize)
	for i := range input {
		input[i] = byte(i % 251)
	}
	go func() {
		_, _ = r.proc.outW.Write(input)
		r.proc.finish(0)
	}()

	var got bytes.Buffer
	for got.Len() < len(input) {
		f := readFrameSkippingCredit(t, dec)
		require.Equal(t, wire.TypeStdout, f.Type)
		require.LessOrEqual(t, len(f.Payload), wire.ChunkSize)
		got.Write(f.Payload)
	}
	assert.Equal(t, input, got.Bytes())
	expectExit(t, dec, 0)
	assert.NoError(t, waitDone(t, done))
}

func TestServeWaitErrorIsErrorFrame(t *testing.T) {
	r := newFakeRunner()
	r.proc.waitErr = errors.New("wait: no child processes")
	_, enc, dec, done := session(t, r)
	sendExec(t, enc, wire.ExecRequest{Argv: []string{"true"}})
	readCredit(t, dec)
	waitStarted(t, r)

	go r.proc.finish(0)
	expectError(t, dec, "wait: no child processes")
	assert.Error(t, waitDone(t, done))
}

func TestServeUnexpectedFrameMidSessionIsDisconnect(t *testing.T) {
	agent.SetTimings(t, time.Second, 50*time.Millisecond)
	r := newFakeRunner()
	r.proc.onSignal = func(sig syscall.Signal) {
		if sig == syscall.SIGTERM {
			r.proc.finish(143)
		}
	}
	_, enc, dec, done := session(t, r)
	sendExec(t, enc, wire.ExecRequest{Argv: []string{"yes"}})
	readCredit(t, dec)
	waitStarted(t, r)
	// The command keeps writing while the host, which no longer reads,
	// sends a frame that has no place in a running session.
	go func() { _, _ = r.proc.outW.Write([]byte("y\n")) }()
	require.NoError(t, enc.WriteJSON(wire.TypeExec, wire.ExecRequest{Argv: []string{"id"}}))

	err := waitDone(t, done)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "peer closed before the command exited")
	assert.Equal(t, []syscall.Signal{syscall.SIGTERM}, r.proc.recorded())
}

func TestServeDisconnectWhileStdinBlockedTerminates(t *testing.T) {
	agent.SetTimings(t, time.Second, 200*time.Millisecond)
	r := newFakeRunner()
	r.proc.onSignal = func(sig syscall.Signal) {
		if sig == syscall.SIGTERM {
			r.proc.finish(143)
		}
	}
	host, enc, dec, done := session(t, r)
	sendExec(t, enc, wire.ExecRequest{Argv: []string{"sleep", "300"}})
	readCredit(t, dec)
	waitStarted(t, r)

	// The command never reads its stdin, so a write to it blocks; the
	// agent must keep taking frames anyway, a whole window of them, and
	// still see the disconnect.
	sent := make(chan error, 1)
	go func() {
		chunk := bytes.Repeat([]byte("y\n"), wire.ChunkSize/2)
		for range wire.StdinWindow / wire.ChunkSize {
			if err := enc.Write(wire.Frame{Type: wire.TypeStdin, Payload: chunk}); err != nil {
				sent <- err
				return
			}
		}
		sent <- nil
	}()
	select {
	case err := <-sent:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Error("the agent stopped reading frames while stdin was blocked")
	}

	require.NoError(t, host.Close())
	waitSignals(t, r.proc, []syscall.Signal{syscall.SIGTERM})
	err := waitDone(t, done)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "peer closed before the command exited")
}

func TestServeCancelWhileStdinBlockedTerminates(t *testing.T) {
	agent.SetTimings(t, time.Second, 200*time.Millisecond)
	r := newFakeRunner()
	r.proc.onSignal = func(sig syscall.Signal) {
		if sig == syscall.SIGTERM {
			r.proc.finish(143)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, enc, dec, done := sessionContext(t, ctx, r)
	sendExec(t, enc, wire.ExecRequest{Argv: []string{"sleep", "300"}})
	readCredit(t, dec)
	waitStarted(t, r)
	sent := make(chan error, 1)
	go func() {
		err := enc.Write(wire.Frame{Type: wire.TypeStdin, Payload: []byte("never read")})
		if err == nil {
			err = enc.Write(wire.Frame{Type: wire.TypeStdin, Payload: []byte("queued")})
		}
		sent <- err
	}()
	select {
	case err := <-sent:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Error("the agent stopped reading frames while stdin was blocked")
	}

	// hvm-agent's SIGTERM cancels ctx; the session must end even though
	// a write to the command's stdin is pending.
	cancel()
	waitSignals(t, r.proc, []syscall.Signal{syscall.SIGTERM})
	err := waitDone(t, done)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "peer closed before the command exited")
}

func TestServeCancelClosesWithoutExit(t *testing.T) {
	agent.SetTimings(t, time.Second, 50*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	r := newFakeRunner()
	conn, enc, dec, done := sessionContext(t, ctx, r)
	sendExec(t, enc, wire.ExecRequest{Argv: []string{"sleep"}})
	readCredit(t, dec)
	waitStarted(t, r)
	p := r.proc
	cancel()
	waitSignals(t, p, []syscall.Signal{syscall.SIGTERM})
	p.finish(143) // the command dies of the SIGTERM the agent sent, as sleep would
	_, err := dec.Read()
	assert.True(t, errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF), "the stream ends with no Exit frame, got %v", err)
	assert.ErrorIs(t, waitDone(t, done), context.Canceled)
	_ = conn
}

func TestServeGrantsInitialWindow(t *testing.T) {
	r := newFakeRunner()
	_, enc, dec, done := session(t, r)
	sendExec(t, enc, wire.ExecRequest{Argv: []string{"cat"}})
	assert.Equal(t, wire.StdinWindow, readCredit(t, dec))

	waitStarted(t, r)
	go r.proc.finish(0)
	expectExit(t, dec, 0)
	assert.NoError(t, waitDone(t, done))
}

func TestServeGrantsMoreAfterConsumption(t *testing.T) {
	r := newFakeRunner()
	_, enc, dec, done := session(t, r)
	sendExec(t, enc, wire.ExecRequest{Argv: []string{"cat"}})
	readCredit(t, dec)
	waitStarted(t, r)
	p := r.proc
	chunk := bytes.Repeat([]byte("x"), wire.ChunkSize)
	// 64 KiB in one frame; the fake's stdin must be drained for write to proceed.
	go func() { _, _ = io.CopyN(io.Discard, p.stdinR, int64(wire.CreditStep)) }()
	require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeStdin, Payload: chunk}))
	assert.Equal(t, wire.CreditStep, readCredit(t, dec))

	go p.finish(0)
	expectExit(t, dec, 0)
	assert.NoError(t, waitDone(t, done))
}

func TestServeWindowExceededIsError(t *testing.T) {
	r := newFakeRunner()
	_, enc, dec, done := session(t, r)
	sendExec(t, enc, wire.ExecRequest{Argv: []string{"cat"}})
	readCredit(t, dec)
	waitStarted(t, r)
	p := r.proc
	chunk := bytes.Repeat([]byte("x"), wire.ChunkSize)
	for i := 0; i < wire.StdinWindow/wire.ChunkSize; i++ {
		require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeStdin, Payload: chunk}))
	}
	require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeStdin, Payload: []byte("y")})) // 256 KiB + 1
	expectError(t, dec, "stdin window exceeded")
	waitSignals(t, p, []syscall.Signal{syscall.SIGTERM})
	p.finish(143)
	// The byte past the window is never queued for the command; the fake's
	// unbuffered stdin cannot show that, so TestStdinQueueRejectsPastWindow
	// checks it on the queue itself.
	assert.Contains(t, waitDone(t, done).Error(), "peer closed before the command exited")
}

func TestServeForwardsResize(t *testing.T) {
	r := newFakeRunner()
	_, enc, dec, done := session(t, r)
	sendExec(t, enc, wire.ExecRequest{Argv: []string{"sh"}, Pty: true})
	readCredit(t, dec)
	waitStarted(t, r)
	p := r.proc
	require.NoError(t, enc.WriteJSON(wire.TypeResize, wire.Size{Rows: 50, Cols: 132}))
	assert.Eventually(t, func() bool { return p.lastResize() == wire.Size{Rows: 50, Cols: 132} }, time.Second, 10*time.Millisecond)

	// End the session here: one left to the disconnect path would still
	// be reading killDelay while a later test sets it.
	go p.finish(0)
	expectExit(t, dec, 0)
	assert.NoError(t, waitDone(t, done))
}

// fakeMounter records each Mount as "label path" and fails them all with
// err when it is set.
type fakeMounter struct {
	calls []string
	err   error
}

func (m *fakeMounter) Mount(label, path string) error {
	m.calls = append(m.calls, label+" "+path)
	return m.err
}

// fakeSecrets records each WriteSecrets call, with the mounts the mounter
// had made by then, and fails them all with err when it is set.
type fakeSecrets struct {
	mnt   *fakeMounter
	calls []secretsCall
	err   error
}

type secretsCall struct {
	user         string
	secrets      []wire.Secret
	mountsBefore []string
}

func (s *fakeSecrets) WriteSecrets(user string, secrets []wire.Secret) error {
	c := secretsCall{user: user, secrets: secrets}
	if s.mnt != nil {
		c.mountsBefore = append([]string(nil), s.mnt.calls...)
	}
	s.calls = append(s.calls, c)
	return s.err
}

func TestServeSetupMountsAndAnswersDone(t *testing.T) {
	m := &fakeMounter{}
	host, enc, dec, done := serveSession(t, context.Background(), nil, m, &fakeSecrets{})
	mounts := []wire.Mount{{Label: "hvm-data", Path: "/home"}, {Label: "hvm-work", Path: "/work"}}
	require.NoError(t, enc.WriteJSON(wire.TypeSetup, wire.Setup{Mounts: mounts}))

	f := readFrame(t, dec)
	assert.Equal(t, wire.TypeDone, f.Type)
	assert.Empty(t, f.Payload)
	assert.Equal(t, []string{"hvm-data /home", "hvm-work /work"}, m.calls)
	_, err := dec.Read()
	assert.ErrorIs(t, err, io.EOF, "the session ends after Done")
	host.Close()
	assert.NoError(t, waitDone(t, done))
}

func TestServeSetupReportsMountError(t *testing.T) {
	m := &fakeMounter{err: errors.New("mount /home: no such device")}
	sw := &fakeSecrets{mnt: m}
	_, enc, dec, done := serveSession(t, context.Background(), nil, m, sw)
	mounts := []wire.Mount{{Label: "hvm-data", Path: "/home"}, {Label: "hvm-work", Path: "/work"}}
	require.NoError(t, enc.WriteJSON(wire.TypeSetup, wire.Setup{Mounts: mounts}))

	expectError(t, dec, "mount /home: no such device")
	assert.NoError(t, waitDone(t, done))
	assert.Equal(t, []string{"hvm-data /home"}, m.calls, "stops at the first failure")
	assert.Empty(t, sw.calls, "no secret is written after a failed mount")
}

func TestServeSetupWritesSecretsAfterMounts(t *testing.T) {
	m := &fakeMounter{}
	sw := &fakeSecrets{mnt: m}
	host, enc, dec, done := serveSession(t, context.Background(), nil, m, sw)
	secrets := []wire.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}
	require.NoError(t, enc.WriteJSON(wire.TypeSetup, wire.Setup{
		Mounts:  []wire.Mount{{Label: "hvm-data", Path: "/home"}},
		Secrets: secrets,
		User:    "dev",
	}))

	f := readFrame(t, dec)
	assert.Equal(t, wire.TypeDone, f.Type)
	assert.Equal(t, []secretsCall{{user: "dev", secrets: secrets, mountsBefore: []string{"hvm-data /home"}}}, sw.calls)
	host.Close()
	assert.NoError(t, waitDone(t, done))

	m = &fakeMounter{}
	sw = &fakeSecrets{mnt: m, err: errors.New("secret TOKEN: write: no space left on device")}
	_, enc, dec, done = serveSession(t, context.Background(), nil, m, sw)
	require.NoError(t, enc.WriteJSON(wire.TypeSetup, wire.Setup{
		Mounts:  []wire.Mount{{Label: "hvm-data", Path: "/home"}},
		Secrets: secrets,
		User:    "dev",
	}))
	expectError(t, dec, "secret TOKEN: write: no space left on device")
	assert.NoError(t, waitDone(t, done))
	assert.Len(t, sw.calls, 1)
}

func TestServeBadSetupPayloadIsError(t *testing.T) {
	m := &fakeMounter{}
	_, enc, dec, done := serveSession(t, context.Background(), nil, m, &fakeSecrets{})
	require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeSetup, Payload: []byte("{")}))

	f := readFrame(t, dec)
	require.Equal(t, wire.TypeError, f.Type)
	var e wire.Error
	require.NoError(t, f.Unmarshal(&e))
	assert.Contains(t, e.Message, "bad setup request: ")
	assert.Error(t, waitDone(t, done))
	assert.Empty(t, m.calls)
}

func TestServeSetupRefusesBadMount(t *testing.T) {
	for _, mount := range []wire.Mount{
		{Label: "bad label", Path: "/home"},
		{Label: "", Path: "/home"},
		{Label: "seventeen-chars-x", Path: "/home"},
		{Label: "hvm-data", Path: "rel/x"},
		{Label: "hvm-data", Path: "/"},
		{Label: "hvm-data", Path: "/home/../etc"},
		{Label: "hvm-data", Path: "/home/"},
	} {
		m := &fakeMounter{}
		sw := &fakeSecrets{}
		_, enc, dec, done := serveSession(t, context.Background(), nil, m, sw)
		// A good mount first: nothing is mounted unless every mount is good.
		mounts := []wire.Mount{{Label: "hvm-work", Path: "/work"}, mount}
		require.NoError(t, enc.WriteJSON(wire.TypeSetup, wire.Setup{Mounts: mounts}))

		f := readFrame(t, dec)
		require.Equal(t, wire.TypeError, f.Type, "%+v: payload %q", mount, f.Payload)
		var e wire.Error
		require.NoError(t, f.Unmarshal(&e))
		assert.True(t, strings.HasPrefix(e.Message, "bad setup request: "), e.Message)
		assert.NoError(t, waitDone(t, done))
		assert.Empty(t, m.calls, "%+v", mount)
		assert.Empty(t, sw.calls, "%+v", mount)
	}
}

func TestServeSetupNilMounter(t *testing.T) {
	sw := &fakeSecrets{}
	_, enc, dec, done := serveSession(t, context.Background(), nil, nil, sw)
	require.NoError(t, enc.WriteJSON(wire.TypeSetup, wire.Setup{Mounts: []wire.Mount{{Label: "hvm-data", Path: "/home"}}}))
	expectError(t, dec, "no mounter")
	assert.NoError(t, waitDone(t, done))
	assert.Empty(t, sw.calls)

	_, enc, dec, done = serveSession(t, context.Background(), nil, nil, sw)
	require.NoError(t, enc.WriteJSON(wire.TypeSetup, wire.Setup{User: "dev"}))
	f := readFrame(t, dec)
	assert.Equal(t, wire.TypeDone, f.Type, "payload %q", f.Payload)
	assert.NoError(t, waitDone(t, done))
	assert.Len(t, sw.calls, 1)
}

// fakeIdentifier records each Apply as "identity <hostname>" in the call log
// of mnt, so a test sees it beside the mounts, and fails them all with err
// when it is set. Hostname returns name.
type fakeIdentifier struct {
	mnt  *fakeMounter
	name string
	err  error
}

func (i *fakeIdentifier) Apply(id wire.Identity) error {
	i.mnt.calls = append(i.mnt.calls, "identity "+id.Hostname)
	return i.err
}

func (i *fakeIdentifier) Hostname() string { return i.name }

// demo2 is the identity of a workspace demo2 at index 1.
var demo2 = wire.Identity{Hostname: "demo2", DNS: []string{"1.1.1.1"}}

func TestServeSetupAppliesIdentityBeforeMounts(t *testing.T) {
	m := &fakeMounter{}
	sw := &fakeSecrets{mnt: m}
	host, enc, dec, done := serveIdentifier(t, context.Background(), nil, m, sw, nil, &fakeIdentifier{mnt: m})
	require.NoError(t, enc.WriteJSON(wire.TypeSetup, wire.Setup{
		Mounts:   []wire.Mount{{Label: "hvm-data", Path: "/home"}},
		User:     "dev",
		Identity: demo2,
	}))

	f := readFrame(t, dec)
	assert.Equal(t, wire.TypeDone, f.Type, "payload %q", f.Payload)
	assert.Equal(t, []string{"identity demo2", "hvm-data /home"}, m.calls)
	assert.Equal(t, []secretsCall{{user: "dev", mountsBefore: []string{"identity demo2", "hvm-data /home"}}}, sw.calls)
	host.Close()
	assert.NoError(t, waitDone(t, done))
}

func TestServeSetupIdentityErrorIsErrorFrame(t *testing.T) {
	m := &fakeMounter{}
	sw := &fakeSecrets{mnt: m}
	idf := &fakeIdentifier{mnt: m, err: errors.New("identity: write /etc/hostname: read-only file system")}
	_, enc, dec, done := serveIdentifier(t, context.Background(), nil, m, sw, nil, idf)
	require.NoError(t, enc.WriteJSON(wire.TypeSetup, wire.Setup{
		Mounts:   []wire.Mount{{Label: "hvm-data", Path: "/home"}},
		Identity: demo2,
	}))

	expectError(t, dec, "identity: write /etc/hostname: read-only file system")
	assert.NoError(t, waitDone(t, done))
	assert.Equal(t, []string{"identity demo2"}, m.calls, "nothing is mounted after a failed identity")
	assert.Empty(t, sw.calls, "no secret is written after a failed identity")
}

func TestServeSetupNilIdentifier(t *testing.T) {
	m := &fakeMounter{}
	sw := &fakeSecrets{}
	_, enc, dec, done := serveIdentifier(t, context.Background(), nil, m, sw, nil, nil)
	require.NoError(t, enc.WriteJSON(wire.TypeSetup, wire.Setup{
		Mounts:   []wire.Mount{{Label: "hvm-data", Path: "/home"}},
		Identity: demo2,
	}))
	expectError(t, dec, "no identifier")
	assert.NoError(t, waitDone(t, done))
	assert.Empty(t, m.calls)
	assert.Empty(t, sw.calls)

	// A zero identity is not applied, so no Identifier is needed.
	host, enc, dec, done := serveIdentifier(t, context.Background(), nil, m, sw, nil, nil)
	require.NoError(t, enc.WriteJSON(wire.TypeSetup, wire.Setup{Mounts: []wire.Mount{{Label: "hvm-data", Path: "/home"}}}))
	f := readFrame(t, dec)
	assert.Equal(t, wire.TypeDone, f.Type, "payload %q", f.Payload)
	assert.Equal(t, []string{"hvm-data /home"}, m.calls)
	host.Close()
	assert.NoError(t, waitDone(t, done))
}

// fakeFreezer records each Freeze and Thaw as "freeze <paths>" or
// "thaw <paths>", and the now of each Thaw, and fails them all with err
// when it is set.
type fakeFreezer struct {
	calls []string
	nows  []int64
	err   error
}

func (z *fakeFreezer) Freeze(paths []string) error {
	z.calls = append(z.calls, "freeze "+strings.Join(paths, " "))
	return z.err
}

func (z *fakeFreezer) Thaw(paths []string, now int64) error {
	z.calls = append(z.calls, "thaw "+strings.Join(paths, " "))
	z.nows = append(z.nows, now)
	return z.err
}

func TestServeFreezeAnswersDone(t *testing.T) {
	z := &fakeFreezer{}
	host, enc, dec, done := serveFreezer(t, context.Background(), nil, nil, nil, z)
	require.NoError(t, enc.WriteJSON(wire.TypeFreeze, wire.Freeze{Paths: []string{"/home"}}))

	f := readFrame(t, dec)
	assert.Equal(t, wire.TypeDone, f.Type, "payload %q", f.Payload)
	assert.Empty(t, f.Payload)
	assert.Equal(t, []string{"freeze /home"}, z.calls)
	_, err := dec.Read()
	assert.ErrorIs(t, err, io.EOF, "the session ends after Done")
	host.Close()
	assert.NoError(t, waitDone(t, done))
}

func TestServeThawAnswersDone(t *testing.T) {
	z := &fakeFreezer{}
	host, enc, dec, done := serveFreezer(t, context.Background(), nil, nil, nil, z)
	require.NoError(t, enc.WriteJSON(wire.TypeThaw, wire.Thaw{Paths: []string{"/home", "/data"}}))

	f := readFrame(t, dec)
	assert.Equal(t, wire.TypeDone, f.Type, "payload %q", f.Payload)
	assert.Equal(t, []string{"thaw /home /data"}, z.calls)
	_, err := dec.Read()
	assert.ErrorIs(t, err, io.EOF, "the session ends after Done")
	host.Close()
	assert.NoError(t, waitDone(t, done))
}

func TestServeThawPassesNow(t *testing.T) {
	z := &fakeFreezer{}
	host, enc, dec, done := serveFreezer(t, context.Background(), nil, nil, nil, z)
	require.NoError(t, enc.WriteJSON(wire.TypeThaw, wire.Thaw{Paths: []string{"/home"}, Now: 1234567890}))

	f := readFrame(t, dec)
	assert.Equal(t, wire.TypeDone, f.Type, "payload %q", f.Payload)
	assert.Equal(t, []string{"thaw /home"}, z.calls)
	assert.Equal(t, []int64{1234567890}, z.nows)
	host.Close()
	assert.NoError(t, waitDone(t, done))
}

func TestServeFreezeErrorIsErrorFrame(t *testing.T) {
	z := &fakeFreezer{err: errors.New("freeze /home: device or resource busy")}
	_, enc, dec, done := serveFreezer(t, context.Background(), nil, nil, nil, z)
	require.NoError(t, enc.WriteJSON(wire.TypeFreeze, wire.Freeze{Paths: []string{"/home"}}))

	expectError(t, dec, "freeze /home: device or resource busy")
	assert.NoError(t, waitDone(t, done))
	assert.Equal(t, []string{"freeze /home"}, z.calls)
}

func TestServeFreezeRefusesBadPath(t *testing.T) {
	for _, tc := range []struct {
		typ  wire.Type
		path string
		want string
	}{
		{wire.TypeFreeze, "home", `bad freeze request: path "home": want an absolute clean path`},
		{wire.TypeFreeze, "/home/", `bad freeze request: path "/home/": want an absolute clean path`},
		{wire.TypeFreeze, "/home/../etc", `bad freeze request: path "/home/../etc": want an absolute clean path`},
		{wire.TypeFreeze, "", `bad freeze request: path "": want an absolute clean path`},
		{wire.TypeThaw, "home", `bad thaw request: path "home": want an absolute clean path`},
	} {
		z := &fakeFreezer{}
		_, enc, dec, done := serveFreezer(t, context.Background(), nil, nil, nil, z)
		// A good path first: nothing is frozen unless every path is good.
		require.NoError(t, enc.WriteJSON(tc.typ, freezePayload(tc.typ, []string{"/work", tc.path})))

		expectError(t, dec, tc.want)
		assert.NoError(t, waitDone(t, done))
		assert.Empty(t, z.calls, "%s %q", tc.typ, tc.path)
	}
}

func TestServeFreezeNilFreezer(t *testing.T) {
	for _, tc := range []struct {
		typ   wire.Type
		paths []string
	}{
		{wire.TypeFreeze, []string{"/home"}},
		{wire.TypeFreeze, nil},
		{wire.TypeThaw, []string{"/home"}},
		{wire.TypeThaw, nil},
	} {
		_, enc, dec, done := serveFreezer(t, context.Background(), nil, nil, nil, nil)
		require.NoError(t, enc.WriteJSON(tc.typ, freezePayload(tc.typ, tc.paths)))
		expectError(t, dec, "no freezer")
		assert.NoError(t, waitDone(t, done))
	}
}

// freezePayload returns the payload of a frame of type typ, TypeFreeze or
// TypeThaw, for paths.
func freezePayload(typ wire.Type, paths []string) any {
	if typ == wire.TypeThaw {
		return wire.Thaw{Paths: paths}
	}
	return wire.Freeze{Paths: paths}
}

func TestServeBadFreezePayloadIsError(t *testing.T) {
	z := &fakeFreezer{}
	_, enc, dec, done := serveFreezer(t, context.Background(), nil, nil, nil, z)
	require.NoError(t, enc.Write(wire.Frame{Type: wire.TypeFreeze, Payload: []byte("{")}))

	f := readFrame(t, dec)
	require.Equal(t, wire.TypeError, f.Type)
	var e wire.Error
	require.NoError(t, f.Unmarshal(&e))
	assert.Contains(t, e.Message, "bad freeze request: ")
	assert.Error(t, waitDone(t, done))
	assert.Empty(t, z.calls)
}

// fakeEnvironment records each Write as "environment" in the call log of
// mnt, so a test sees it beside the identity and the mounts, and its
// arguments in calls; it fails with err when it is set.
type fakeEnvironment struct {
	mnt   *fakeMounter
	calls []environmentCall
	err   error
}

// environmentCall is the arguments of one Write.
type environmentCall struct {
	user          string
	imageEnv, env []string
	workdir       string
}

func (e *fakeEnvironment) Write(user string, imageEnv, env []string, workdir string) error {
	e.mnt.calls = append(e.mnt.calls, "environment")
	e.calls = append(e.calls, environmentCall{user: user, imageEnv: imageEnv, env: env, workdir: workdir})
	return e.err
}

func TestServeSetupWritesEnvironment(t *testing.T) {
	m := &fakeMounter{}
	sw := &fakeSecrets{mnt: m}
	env := &fakeEnvironment{mnt: m}
	host, enc, dec, done := serveEnvironment(t, context.Background(), nil, m, sw, nil, &fakeIdentifier{mnt: m}, env)
	require.NoError(t, enc.WriteJSON(wire.TypeSetup, wire.Setup{
		Mounts:   []wire.Mount{{Label: "hvm-data", Path: "/home"}},
		User:     "dev",
		Identity: demo2,
		ImageEnv: []string{"PATH=/opt/bin"},
		Env:      []string{"A=1"},
		Workdir:  "~/app",
	}))

	f := readFrame(t, dec)
	assert.Equal(t, wire.TypeDone, f.Type, "payload %q", f.Payload)
	assert.Equal(t, []environmentCall{{user: "dev", imageEnv: []string{"PATH=/opt/bin"}, env: []string{"A=1"}, workdir: "~/app"}}, env.calls)
	assert.Equal(t, []string{"identity demo2", "environment", "hvm-data /home"}, m.calls, "after the identity, before the mounts")
	host.Close()
	assert.NoError(t, waitDone(t, done))

	// Review Focus 6: an empty environment is written too, so the files go.
	m = &fakeMounter{}
	env = &fakeEnvironment{mnt: m}
	host, enc, dec, done = serveEnvironment(t, context.Background(), nil, m, &fakeSecrets{}, nil, nil, env)
	require.NoError(t, enc.WriteJSON(wire.TypeSetup, wire.Setup{User: "dev"}))
	f = readFrame(t, dec)
	assert.Equal(t, wire.TypeDone, f.Type, "payload %q", f.Payload)
	assert.Equal(t, []environmentCall{{user: "dev"}}, env.calls)
	host.Close()
	assert.NoError(t, waitDone(t, done))
}

func TestServeSetupEnvironmentErrorIsErrorFrame(t *testing.T) {
	m := &fakeMounter{}
	sw := &fakeSecrets{mnt: m}
	env := &fakeEnvironment{mnt: m, err: errors.New("env file: read-only file system")}
	_, enc, dec, done := serveEnvironment(t, context.Background(), nil, m, sw, nil, nil, env)
	require.NoError(t, enc.WriteJSON(wire.TypeSetup, wire.Setup{
		Mounts: []wire.Mount{{Label: "hvm-data", Path: "/home"}},
		Env:    []string{"A=1"},
	}))
	expectError(t, dec, "env file: read-only file system")
	assert.NoError(t, waitDone(t, done))
	assert.Equal(t, []string{"environment"}, m.calls, "nothing is mounted after a failed environment")
	assert.Empty(t, sw.calls)
}

func TestServeSetupWithoutEnvironment(t *testing.T) {
	m := &fakeMounter{}
	host, enc, dec, done := serveEnvironment(t, context.Background(), nil, m, &fakeSecrets{}, nil, nil, nil)
	require.NoError(t, enc.WriteJSON(wire.TypeSetup, wire.Setup{Mounts: []wire.Mount{{Label: "hvm-data", Path: "/home"}}}))
	f := readFrame(t, dec)
	assert.Equal(t, wire.TypeDone, f.Type, "payload %q", f.Payload)
	host.Close()
	assert.NoError(t, waitDone(t, done))

	for _, req := range []wire.Setup{
		{ImageEnv: []string{"A=1"}},
		{Env: []string{"A=1"}},
		{Workdir: "/srv"},
	} {
		m := &fakeMounter{}
		sw := &fakeSecrets{}
		req.Mounts = []wire.Mount{{Label: "hvm-data", Path: "/home"}}
		_, enc, dec, done := serveEnvironment(t, context.Background(), nil, m, sw, nil, nil, nil)
		require.NoError(t, enc.WriteJSON(wire.TypeSetup, req))
		expectError(t, dec, "no environment")
		assert.NoError(t, waitDone(t, done))
		assert.Empty(t, m.calls, "%+v", req)
		assert.Empty(t, sw.calls, "%+v", req)
	}
}
