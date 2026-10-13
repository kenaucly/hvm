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
