package agent

import (
	"testing"
	"time"
)

// SetTimings replaces requestTimeout and killDelay until t ends.
func SetTimings(t testing.TB, request, kill time.Duration) {
	oldRequest, oldKill := requestTimeout, killDelay
	requestTimeout, killDelay = request, kill
	t.Cleanup(func() { requestTimeout, killDelay = oldRequest, oldKill })
}

// SetConnectTimeout replaces connectTimeout until t ends.
func SetConnectTimeout(t testing.TB, d time.Duration) {
	old := connectTimeout
	connectTimeout = d
	t.Cleanup(func() { connectTimeout = old })
}
