package run

import (
	"testing"
	"time"
)

// ShortenWaitDelay sets Exec's wait delay to d until t ends.
func ShortenWaitDelay(t testing.TB, d time.Duration) {
	was := waitDelay
	waitDelay = d
	t.Cleanup(func() { waitDelay = was })
}
