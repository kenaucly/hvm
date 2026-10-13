package agent

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nopCloser is a stdin that takes every write.
type nopCloser struct{ bytes.Buffer }

func (*nopCloser) Close() error { return nil }

func TestStdinQueueGrantsUntilStopped(t *testing.T) {
	var out bytes.Buffer
	q := newStdinQueue(&nopCloser{}, wire.NewEncoder(&out))
	q.credit(wire.CreditStep)
	assert.NotZero(t, out.Len(), "a full step written is granted")

	out.Reset()
	q.stopCredits()
	q.credit(wire.CreditStep)
	assert.Zero(t, out.Len(), "no Credit goes out once credits are stopped")
}

func TestStdinQueueRejectsPastWindow(t *testing.T) {
	q := newStdinQueue(&nopCloser{}, wire.NewEncoder(io.Discard))
	require.NoError(t, q.push(make([]byte, wire.StdinWindow)))
	assert.ErrorIs(t, q.push([]byte("y")), errWindowExceeded)

	queued := 0
	for _, c := range q.chunks {
		queued += len(c)
	}
	assert.LessOrEqual(t, queued, wire.StdinWindow, "the byte past the window was queued")
}

func TestConnectErrorWithoutSyscallError(t *testing.T) {
	assert.Equal(t, "connect 127.0.0.1:22: i/o timeout", connectError("127.0.0.1:22", errors.New("i/o timeout")))
}
