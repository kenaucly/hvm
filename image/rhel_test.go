package image_test

import (
	"strings"
	"testing"

	"github.com/kenaucly/hvm/image"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRHELDockerfile pins the rhel rendering of the first RUN, its extras
// spliced after the common steps, and that everything from the autologin
// drop-in on is the debian rendering's.
func TestRHELDockerfile(t *testing.T) {
	df := image.ProvisionDockerfile(image.RHEL(), "hvm-build/demo:user", "")
	const copyLine = "COPY autologin.conf"
	head, tail, ok := strings.Cut(df, copyLine)
	require.True(t, ok, "rendering has %q", copyLine)
	pos := 0
	for _, want := range []string{
		"RUN if command -v dnf >/dev/null 2>&1; then pm=dnf; else pm=microdnf; fi \\\n",
		" && $pm clean all \\\n",
		" && { grep -q '^Include /etc/ssh/sshd_config.d/' /etc/ssh/sshd_config || { echo 'hvm: sshd_config lacks Include /etc/ssh/sshd_config.d' >&2; exit 1; }; } \\\n",
		" && (systemctl disable sshd.socket 2>/dev/null || true) && systemctl enable sshd \\\n",
		" && mkdir -p /etc/systemd/system/serial-getty@ttyS0.service.d \\\n" +
			" && systemctl mask sshd-keygen@rsa.service sshd-keygen@ecdsa.service\n",
	} {
		i := strings.Index(head[pos:], want)
		if !assert.GreaterOrEqual(t, i, 0, "first RUN has %q after offset %d", want, pos) {
			continue
		}
		pos += i + len(want)
	}
	assert.Equal(t, len(head), pos, "the masked keygen line closes the first RUN")
	assert.Contains(t, df, " && systemctl mask sshd-keygen@rsa.service sshd-keygen@ecdsa.service\n"+copyLine)
	assert.NotContains(t, df, "apt-get")
	_, debianTail, ok := strings.Cut(image.ProvisionDockerfile(image.Debian(), "hvm-build/demo:user", ""), copyLine)
	assert.True(t, ok, "the debian rendering has the COPY line")
	assert.Equal(t, debianTail, tail)
}
