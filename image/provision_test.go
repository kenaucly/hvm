package image_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kenaucly/hvm/image"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProvisionDockerfileRunsAsRoot(t *testing.T) {
	df := image.ProvisionDockerfile(image.Debian(), "hvm-build/demo:user", "")
	assert.True(t, strings.HasPrefix(df, "FROM hvm-build/demo:user\nUSER root\nRUN "), "provisioning runs as root whatever USER the base sets")
	assert.NotContains(t, df, "case \"")
	assert.NotContains(t, df, "os-release")
	assert.NotContains(t, df, "networkd")
}

func TestProvisionDockerfileInstallsSSHD(t *testing.T) {
	df := image.ProvisionDockerfile(image.Debian(), "hvm-build/demo:user", "")
	assert.Contains(t, df, "RUN apt-get update \\\n"+
		" && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends systemd systemd-sysv udev dbus iproute2 iputils-ping ca-certificates openssh-server \\\n"+
		" && rm -rf /var/lib/apt/lists/* \\\n"+
		" && { grep -q '^Include /etc/ssh/sshd_config.d/' /etc/ssh/sshd_config || { echo 'hvm: sshd_config lacks Include /etc/ssh/sshd_config.d' >&2; exit 1; }; } \\\n"+
		" && (systemctl disable ssh.socket 2>/dev/null || true) && systemctl enable ssh \\\n"+
		" && rm -f /etc/ssh/ssh_host_* \\\n"+
		" && mkdir -p /etc/ssh/sshd_config.d /etc/ssh/authorized_keys.d && chmod 0755 /etc/ssh/authorized_keys.d \\\n"+
		" && mkdir -p /etc/systemd/system/serial-getty@ttyS0.service.d\n"+
		"COPY autologin.conf")
	assert.Contains(t, df, " && (systemctl disable ssh.socket 2>/dev/null || true) && systemctl enable ssh \\\n && rm -f /etc/ssh/ssh_host_* \\\n")
	assert.Contains(t, df, "COPY hvm.conf /etc/ssh/sshd_config.d/hvm.conf\nCOPY hvm-env.sh /etc/profile.d/hvm-env.sh\nCOPY hvm-secrets.sh /etc/profile.d/hvm-secrets.sh\nCOPY ssh_host_ed25519_key /etc/ssh/ssh_host_ed25519_key\nCOPY ssh_host_ed25519_key.pub /etc/ssh/ssh_host_ed25519_key.pub\nCOPY authorized_key /etc/ssh/authorized_keys.d/root\nRUN chmod 0600 /etc/ssh/ssh_host_ed25519_key && chmod 0644 /etc/ssh/ssh_host_ed25519_key.pub /etc/ssh/authorized_keys.d/root\n")
	assert.True(t, strings.HasSuffix(df, "COPY hvm-agent /usr/local/sbin/hvm-agent\nCOPY hvm-agent.service /etc/systemd/system/hvm-agent.service\nRUN systemctl enable hvm-agent\n"))
	assert.NotContains(t, df, "getent")
	assert.Equal(t, df, image.ProvisionDockerfile(image.Debian(), "hvm-build/demo:user", "root"), "root needs no extra file")
}

func TestProvisionDockerfileInstallsSecretsSnippet(t *testing.T) {
	df := image.ProvisionDockerfile(image.Debian(), "hvm-build/demo:user", "")
	assert.Contains(t, df, "COPY hvm.conf /etc/ssh/sshd_config.d/hvm.conf\nCOPY hvm-env.sh /etc/profile.d/hvm-env.sh\nCOPY hvm-secrets.sh /etc/profile.d/hvm-secrets.sh\n")
}

func TestEnvProfile(t *testing.T) {
	assert.Equal(t, "# hvm: the image's ENV and the workspace's env, written by hvm-agent at every start\nif [ -r /etc/hvm/env ]; then\n  . /etc/hvm/env\nfi\n", string(image.EnvProfile))
}

func TestSecretsProfileSocketPrecedence(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("needs sh")
	}
	const inGuest = "export SSH_AUTH_SOCK='/run/hvm/ssh/agent.sock'\n"
	cases := []struct {
		name      string
		env       string
		forwarded string
		want      string
	}{
		{"in-guest wins over forwarded", inGuest, "/tmp-fwd/agent.1", "/run/hvm/ssh/agent.sock|/tmp-fwd/agent.1"},
		{"in-guest without forwarded", inGuest, "", "/run/hvm/ssh/agent.sock|unset"},
		{"no key keeps forwarded", "export TOKEN='t'\n", "/tmp-fwd/agent.1", "/tmp-fwd/agent.1|unset"},
		{"no env file keeps forwarded", "", "/tmp-fwd/agent.1", "/tmp-fwd/agent.1|unset"},
		{"same path is not forwarded", inGuest, "/run/hvm/ssh/agent.sock", "/run/hvm/ssh/agent.sock|unset"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			envPath := filepath.Join(dir, "env")
			if c.env != "" {
				require.NoError(t, os.WriteFile(envPath, []byte(c.env), 0o600))
			}
			script := filepath.Join(dir, "hvm-secrets.sh")
			require.NoError(t, os.WriteFile(script, []byte(strings.ReplaceAll(string(image.SecretsProfile), "/run/hvm/env", envPath)), 0o644))
			env := []string{"PATH=" + os.Getenv("PATH")}
			if c.forwarded != "" {
				env = append(env, "SSH_AUTH_SOCK="+c.forwarded)
			}
			run := func(body string) string {
				cmd := exec.Command("sh", "-c", ". "+script+"; "+body)
				cmd.Env = env
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, string(out))
				return string(out)
			}
			assert.Equal(t, c.want, run(`printf "%s|%s" "${SSH_AUTH_SOCK-unset}" "${SSH_AUTH_SOCK_FORWARDED-unset}"`))
			assert.Equal(t, "unset", run(`printf "%s" "${_hvm_sock-unset}"`), "the snippet leaves no _hvm_sock behind")
		})
	}
	// The snippet's variables are exported, so a child process sees both.
	t.Run("exported to children", func(t *testing.T) {
		if _, err := exec.LookPath("printenv"); err != nil {
			t.Skip("needs printenv")
		}
		dir := t.TempDir()
		envPath := filepath.Join(dir, "env")
		require.NoError(t, os.WriteFile(envPath, []byte(cases[0].env), 0o600))
		script := filepath.Join(dir, "hvm-secrets.sh")
		require.NoError(t, os.WriteFile(script, []byte(strings.ReplaceAll(string(image.SecretsProfile), "/run/hvm/env", envPath)), 0o644))
		cmd := exec.Command("sh", "-c", ". "+script+"; printenv SSH_AUTH_SOCK SSH_AUTH_SOCK_FORWARDED")
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "SSH_AUTH_SOCK=/tmp-fwd/agent.1"}
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		assert.Equal(t, "/run/hvm/ssh/agent.sock\n/tmp-fwd/agent.1\n", string(out))
	})
}

func TestProvisionDockerfileAuthorizesDefaultUser(t *testing.T) {
	df := image.ProvisionDockerfile(image.Debian(), "hvm-build/demo:user", "vscode")
	assert.Contains(t, df, "/etc/ssh/authorized_keys.d/root\nRUN u=$(getent passwd 'vscode') || { echo 'hvm: default user \"vscode\" does not exist in the image' >&2; exit 1; }; n=${u%%:*}; [ \"$n\" = root ] || install -m 0644 /etc/ssh/authorized_keys.d/root \"/etc/ssh/authorized_keys.d/$n\"\nCOPY hvm-agent")
	df = image.ProvisionDockerfile(image.Debian(), "hvm-build/demo:user", "1001")
	assert.Contains(t, df, "getent passwd '1001'")
	assert.Contains(t, df, `default user "1001" does not exist in the image`)
}

// TestProvisionDockerfileSkipsRootAlias pins the guard that keeps a uid-0
// default user such as "0" from copying root's file onto itself, which
// GNU install refuses.
func TestProvisionDockerfileSkipsRootAlias(t *testing.T) {
	df := image.ProvisionDockerfile(image.Debian(), "hvm-build/demo:user", "0")
	assert.Contains(t, df, "RUN u=$(getent passwd '0') || { echo 'hvm: default user \"0\" does not exist in the image' >&2; exit 1; }; n=${u%%:*}; [ \"$n\" = root ] || install -m 0644 /etc/ssh/authorized_keys.d/root \"/etc/ssh/authorized_keys.d/$n\"\n")
}
