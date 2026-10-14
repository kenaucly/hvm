package image_test

import (
	"strings"
	"testing"

	"github.com/kenaucly/hvm/image"
	"github.com/stretchr/testify/assert"
)

func TestProvisionDockerfileGuardsDistro(t *testing.T) {
	df := image.ProvisionDockerfile("hvm-build/demo:user", "")
	assert.True(t, strings.HasPrefix(df, "FROM hvm-build/demo:user\nUSER root\nRUN "), "provisioning runs as root whatever USER the base sets")
	assert.Contains(t, df, `hvm: phase 1 supports Debian/Ubuntu images only (found $ID)`)
	assert.Contains(t, df, "systemctl enable systemd-networkd")
}

func TestProvisionDockerfileInstallsSSHD(t *testing.T) {
	df := image.ProvisionDockerfile("hvm-build/demo:user", "")
	assert.Contains(t, df, "ca-certificates openssh-server \\\n && rm -rf /var/lib/apt/lists/* \\\n && { grep -q '^Include /etc/ssh/sshd_config.d/' /etc/ssh/sshd_config || { echo 'hvm: sshd_config lacks Include /etc/ssh/sshd_config.d' >&2; exit 1; }; } \\\n && systemctl enable systemd-networkd \\\n")
	assert.Contains(t, df, " && (systemctl disable ssh.socket 2>/dev/null || true) && systemctl enable ssh \\\n && rm -f /etc/ssh/ssh_host_* \\\n")
	assert.Contains(t, df, "COPY hvm.conf /etc/ssh/sshd_config.d/hvm.conf\nCOPY hvm-secrets.sh /etc/profile.d/hvm-secrets.sh\nCOPY ssh_host_ed25519_key /etc/ssh/ssh_host_ed25519_key\nCOPY ssh_host_ed25519_key.pub /etc/ssh/ssh_host_ed25519_key.pub\nCOPY authorized_key /etc/ssh/authorized_keys.d/root\nRUN chmod 0600 /etc/ssh/ssh_host_ed25519_key && chmod 0644 /etc/ssh/ssh_host_ed25519_key.pub /etc/ssh/authorized_keys.d/root\n")
	assert.True(t, strings.HasSuffix(df, "COPY hvm-agent /usr/local/sbin/hvm-agent\nCOPY hvm-agent.service /etc/systemd/system/hvm-agent.service\nRUN systemctl enable hvm-agent\n"))
	assert.NotContains(t, df, "getent")
	assert.Equal(t, df, image.ProvisionDockerfile("hvm-build/demo:user", "root"), "root needs no extra file")
}

func TestProvisionDockerfileInstallsSecretsSnippet(t *testing.T) {
	df := image.ProvisionDockerfile("hvm-build/demo:user", "")
	assert.Contains(t, df, "COPY hvm.conf /etc/ssh/sshd_config.d/hvm.conf\nCOPY hvm-secrets.sh /etc/profile.d/hvm-secrets.sh\n")
}

func TestProvisionDockerfileAuthorizesDefaultUser(t *testing.T) {
	df := image.ProvisionDockerfile("hvm-build/demo:user", "vscode")
	assert.Contains(t, df, "/etc/ssh/authorized_keys.d/root\nRUN u=$(getent passwd 'vscode') || { echo 'hvm: default user \"vscode\" does not exist in the image' >&2; exit 1; }; n=${u%%:*}; [ \"$n\" = root ] || install -m 0644 /etc/ssh/authorized_keys.d/root \"/etc/ssh/authorized_keys.d/$n\"\nCOPY hvm-agent")
	df = image.ProvisionDockerfile("hvm-build/demo:user", "1001")
	assert.Contains(t, df, "getent passwd '1001'")
	assert.Contains(t, df, `default user "1001" does not exist in the image`)
}

// TestProvisionDockerfileSkipsRootAlias pins the guard that keeps a uid-0
// default user such as "0" from copying root's file onto itself, which
// GNU install refuses.
func TestProvisionDockerfileSkipsRootAlias(t *testing.T) {
	df := image.ProvisionDockerfile("hvm-build/demo:user", "0")
	assert.Contains(t, df, "RUN u=$(getent passwd '0') || { echo 'hvm: default user \"0\" does not exist in the image' >&2; exit 1; }; n=${u%%:*}; [ \"$n\" = root ] || install -m 0644 /etc/ssh/authorized_keys.d/root \"/etc/ssh/authorized_keys.d/$n\"\n")
}
