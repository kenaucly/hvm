package image_test

import (
	"strings"
	"testing"

	"github.com/kenaucly/hvm/image"
	"github.com/stretchr/testify/assert"
)

func TestProvisionDockerfileGuardsDistro(t *testing.T) {
	df := image.ProvisionDockerfile("hvm-build/demo:user")
	assert.True(t, strings.HasPrefix(df, "FROM hvm-build/demo:user\n"))
	assert.Contains(t, df, `hvm: phase 1 supports Debian/Ubuntu images only (found $ID)`)
	assert.Contains(t, df, "systemctl enable systemd-networkd")
}

func TestProvisionDockerfileInstallsAgent(t *testing.T) {
	df := image.ProvisionDockerfile("hvm-build/demo:user")
	assert.True(t, strings.HasSuffix(df, "COPY hvm-agent /usr/local/sbin/hvm-agent\nCOPY hvm-agent.service /etc/systemd/system/hvm-agent.service\nRUN systemctl enable hvm-agent\n"))
}
