package agent

import (
	"io"
	"testing"
	"time"
)

// SetTimings replaces requestTimeout and killDelay until t ends.
func SetTimings(t testing.TB, request, kill time.Duration) {
	oldRequest, oldKill := requestTimeout, killDelay
	requestTimeout, killDelay = request, kill
	t.Cleanup(func() { requestTimeout, killDelay = oldRequest, oldKill })
}

// NewLabelMounter returns a LabelMounter using resolve, mountinfo and mount
// in place of the real ones.
func NewLabelMounter(resolve func(label string) (string, error), mountinfo func() (io.ReadCloser, error), mount func(dev, path string) error) LabelMounter {
	return LabelMounter{resolve: resolve, mountinfo: mountinfo, mount: mount}
}
