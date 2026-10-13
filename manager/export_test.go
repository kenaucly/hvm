package manager

import (
	"testing"
	"time"
)

// ShortenStopTimings sets Stop's default grace and the wait for a killed unit
// to d until t ends.
func ShortenStopTimings(t testing.TB, d time.Duration) {
	grace, kill := defaultStopGrace, killWait
	defaultStopGrace, killWait = d, d
	t.Cleanup(func() { defaultStopGrace, killWait = grace, kill })
}

// ShortenConfigureTimeout sets the deadline of a boot's configure stage to d
// until t ends.
func ShortenConfigureTimeout(t testing.TB, d time.Duration) {
	was := configureTimeout
	configureTimeout = d
	t.Cleanup(func() { configureTimeout = was })
}

// ShortenAgentTimeout sets the wait for a booted guest's agent to d until t
// ends.
func ShortenAgentTimeout(t testing.TB, d time.Duration) {
	was := agentReadyTimeout
	agentReadyTimeout = d
	t.Cleanup(func() { agentReadyTimeout = was })
}

// Lock takes ownerUID's workspace lock as an action does.
func Lock(m *Manager, ownerUID int, name string) (unlock func(), err error) {
	return m.lock(ownerUID, name)
}
