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
