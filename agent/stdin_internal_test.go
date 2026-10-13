package agent

import (
	"bytes"
	"testing"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/stretchr/testify/assert"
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
