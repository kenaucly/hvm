// Package image builds a workspace Dockerfile into a bootable rootfs tarball.
package image

import (
	_ "embed"
	"strings"

	"github.com/kenaucly/hvm/internal/shellquote"
)

//go:embed assets/autologin.conf
var autologinConf []byte

//go:embed assets/hvm-agent.service
var agentUnit []byte

//go:embed assets/hvm.conf
var sshdConf []byte

//go:embed assets/hvm-secrets.sh
var secretsProfile []byte

//go:embed assets/hvm-env.sh
var envProfile []byte

const provisionTemplate = `FROM {{baseRef}}
USER root
RUN {{install}} \
 && { grep -q '^Include /etc/ssh/sshd_config.d/' /etc/ssh/sshd_config || { echo 'hvm: sshd_config lacks Include /etc/ssh/sshd_config.d' >&2; exit 1; }; } \
 && (systemctl disable {{sshUnit}}.socket 2>/dev/null || true) && systemctl enable {{sshUnit}} \
 && rm -f /etc/ssh/ssh_host_* \
 && mkdir -p /etc/ssh/sshd_config.d /etc/ssh/authorized_keys.d && chmod 0755 /etc/ssh/authorized_keys.d \
 && mkdir -p /etc/systemd/system/serial-getty@ttyS0.service.d{{extras}}
COPY autologin.conf /etc/systemd/system/serial-getty@ttyS0.service.d/autologin.conf
COPY hvm.conf /etc/ssh/sshd_config.d/hvm.conf
COPY hvm-env.sh /etc/profile.d/hvm-env.sh
COPY hvm-secrets.sh /etc/profile.d/hvm-secrets.sh
COPY ssh_host_ed25519_key /etc/ssh/ssh_host_ed25519_key
COPY ssh_host_ed25519_key.pub /etc/ssh/ssh_host_ed25519_key.pub
COPY authorized_key /etc/ssh/authorized_keys.d/root
RUN chmod 0600 /etc/ssh/ssh_host_ed25519_key && chmod 0644 /etc/ssh/ssh_host_ed25519_key.pub /etc/ssh/authorized_keys.d/root
{{userLine}}COPY hvm-agent /usr/local/sbin/hvm-agent
COPY hvm-agent.service /etc/systemd/system/hvm-agent.service
RUN systemctl enable hvm-agent
`

// ProvisionDockerfile returns the Dockerfile that layers HVM's boot
// requirements on baseRef for the family f, with the owner's key authorized
// for root and, when defaultUser is neither empty nor root, for defaultUser.
//
// The provisioning steps run as root whatever USER the base image sets.
// The first RUN is f's Install, the common steps with f's SSHUnit, then f's
// Extras when set. The requirements are systemd, serial autologin, sshd with
// the hvm.conf drop-in and the guest's host key, the profile.d snippets that
// source the image's ENV and the workspace's env from /etc/hvm/env and
// export the secrets in /run/hvm/env to login shells, and the hvm-agent
// guest agent and its unit; the guest's address comes from the kernel
// command line, so nothing configures the network. An sshd_config that does
// not include /etc/ssh/sshd_config.d, where the drop-in goes, fails the
// build. defaultUser may be a name or a uid; getent resolves it at build
// time, and one with no passwd entry fails the build. One that resolves to
// root, such as "0", gets no extra file: root's is already in place, and
// install refuses to copy a file onto itself.
func ProvisionDockerfile(f Family, baseRef, defaultUser string) string {
	userLine := ""
	if defaultUser != "" && defaultUser != "root" {
		userLine = "RUN u=$(getent passwd " + shellquote.Quote(defaultUser) + ") || { echo " +
			shellquote.Quote(`hvm: default user "`+defaultUser+`" does not exist in the image`) +
			` >&2; exit 1; }; n=${u%%:*}; [ "$n" = root ] || install -m 0644 /etc/ssh/authorized_keys.d/root "/etc/ssh/authorized_keys.d/$n"` + "\n"
	}
	extras := ""
	if f.Extras != "" {
		extras = " \\\n && " + f.Extras
	}
	return strings.NewReplacer(
		"{{baseRef}}", baseRef,
		"{{install}}", f.Install,
		"{{sshUnit}}", f.SSHUnit,
		"{{extras}}", extras,
		"{{userLine}}", userLine,
	).Replace(provisionTemplate)
}
