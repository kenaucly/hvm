package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kenaucly/hvm/agent"
	"github.com/kenaucly/hvm/agent/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// scriptedAcceptor answers Accept from a script, then blocks until Close and
// answers os.ErrClosed as the real listener does.
type scriptedAcceptor struct {
	script []func() (*os.File, error)
	closed chan struct{}
	once   sync.Once
}

func (a *scriptedAcceptor) Accept() (*os.File, error) {
	if len(a.script) > 0 {
		next := a.script[0]
		a.script = a.script[1:]
		return next()
	}
	<-a.closed
	return nil, fmt.Errorf("accept: %w", os.ErrClosed)
}

func (a *scriptedAcceptor) Close() error {
	a.once.Do(func() { close(a.closed) })
	return nil
}

// socketpair returns the two ends of a non-blocking AF_UNIX stream pair as files.
func socketpair(t *testing.T) (a, b *os.File) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	require.NoError(t, err)
	a, b = os.NewFile(uintptr(fds[0]), "a"), os.NewFile(uintptr(fds[1]), "b")
	t.Cleanup(func() { a.Close(); b.Close() })
	return a, b
}

func TestServeRetriesWhenOutOfDescriptors(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	agentEnd, testEnd := socketpair(t)
	l := &scriptedAcceptor{closed: make(chan struct{}), script: []func() (*os.File, error){
		func() (*os.File, error) { return nil, unix.EMFILE },
		func() (*os.File, error) { return nil, unix.ENFILE },
		func() (*os.File, error) { return agentEnd, nil },
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		// No Identifier and no Environment: a Setup in these tests is
		// refused, never written to the host's /etc.
		done <- serve(ctx, l, agent.ExecRunner{Hostname: "ws"}, agent.LabelMounter{}, agent.RunSecrets{}, agent.FSFreezer{}, nil, nil, log)
	}()

	dec := wire.NewDecoder(testEnd)
	f, err := dec.Read() // the third accept was served: its Hello arrives
	require.NoError(t, err)
	assert.Equal(t, wire.TypeHello, f.Type)
	// A probe: the session reads EOF, ends with nil and closes its end. The
	// EOF back says it has, so cancel cannot turn it into a session warning.
	rc, err := testEnd.SyscallConn()
	require.NoError(t, err)
	require.NoError(t, rc.Control(func(fd uintptr) { err = unix.Shutdown(int(fd), unix.SHUT_WR) }))
	require.NoError(t, err)
	_, err = dec.Read()
	require.ErrorIs(t, err, io.EOF)
	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("serve did not return after cancel")
	}
	assert.Equal(t, 2, strings.Count(logs.String(), "level=WARN"), logs.String())
	assert.Contains(t, logs.String(), "msg=accept")
	assert.Contains(t, logs.String(), "too many open files")
}

func TestServeStopsOnOtherAcceptErrors(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	l := &scriptedAcceptor{closed: make(chan struct{}), script: []func() (*os.File, error){
		func() (*os.File, error) { return nil, errors.New("boom") },
	}}
	done := make(chan error, 1)
	go func() {
		done <- serve(context.Background(), l, agent.ExecRunner{Hostname: "ws"}, agent.LabelMounter{}, agent.RunSecrets{}, agent.FSFreezer{}, nil, nil, log)
	}()

	select {
	case err := <-done:
		assert.ErrorContains(t, err, "boom")
	case <-time.After(2 * time.Second):
		t.Fatal("serve did not return after a failed accept")
	}
	select {
	case <-l.closed:
	default:
		t.Error("serve returned without closing the listener")
	}
	assert.NotContains(t, logs.String(), "level=WARN", logs.String())
}

func TestShutdownLogsNoWarnPerSession(t *testing.T) {
	var logs syncBuffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	agentA, testA := socketpair(t)
	agentB, testB := socketpair(t)
	l := &scriptedAcceptor{closed: make(chan struct{}), script: []func() (*os.File, error){
		func() (*os.File, error) { return agentA, nil },
		func() (*os.File, error) { return agentB, nil },
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, l, agent.ExecRunner{Hostname: "ws"}, agent.LabelMounter{}, agent.RunSecrets{}, agent.FSFreezer{}, nil, nil, log)
	}()

	// Both sessions are open, waiting for their request.
	for _, end := range []*os.File{testA, testB} {
		f, err := wire.NewDecoder(end).Read()
		require.NoError(t, err)
		require.Equal(t, wire.TypeHello, f.Type)
	}
	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("serve did not return after cancel")
	}
	assert.NotContains(t, logs.String(), "level=WARN", logs.String())
	assert.Contains(t, logs.String(), "msg=stopped")
}

// syncBuffer is a bytes.Buffer safe for the concurrent writes of sessions.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
