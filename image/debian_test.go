package image_test

import (
	"testing"

	"github.com/kenaucly/hvm/image"
	"github.com/stretchr/testify/assert"
)

// TestDebianDockerfile pins that the debian rendering carries nothing of
// the rhel family: no dnf, no sshd unit, no masked keygen instances.
func TestDebianDockerfile(t *testing.T) {
	df := image.ProvisionDockerfile(image.Debian(), "hvm-build/demo:user", "")
	assert.NotContains(t, df, "dnf")
	assert.NotContains(t, df, "microdnf")
	assert.NotContains(t, df, "sshd.socket")
	assert.NotContains(t, df, "systemctl mask")
}
