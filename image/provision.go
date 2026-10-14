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

const provisionTemplate = `FROM {{baseRef}}
USER root
RUN . /etc/os-release && case " $ID $ID_LIKE " in *" debian "*|*" ubuntu "*) ;; *) echo "hvm: phase 1 supports Debian/Ubuntu images only (found $ID)" >&2; exit 1;; esac \
 && apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends systemd systemd-sysv udev dbus iproute2 iputils-ping ca-certificates openssh-server \
 && rm -rf /var/lib/apt/lists/* \
 && { grep -q '^Include /etc/ssh/sshd_config.d/' /etc/ssh/sshd_config || { echo 'hvm: sshd_config lacks Include /etc/ssh/sshd_config.d' >&2; exit 1; }; } \
 && systemctl enable systemd-networkd \
 && (systemctl disable ssh.socket 2>/dev/null || true) && systemctl enable ssh \
 && rm -f /etc/ssh/ssh_host_* \
 && mkdir -p /etc/ssh/sshd_config.d /etc/ssh/authorized_keys.d && chmod 0755 /etc/ssh/authorized_keys.d \
 && mkdir -p /etc/systemd/system/serial-getty@ttyS0.service.d
COPY autologin.conf /etc/systemd/system/serial-getty@ttyS0.service.d/autologin.conf
COPY hvm.conf /etc/ssh/sshd_config.d/hvm.conf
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
// requirements on baseRef, with the owner's key authorized for root and,
// when defaultUser is neither empty nor root, for defaultUser.
//
// The provisioning steps run as root whatever USER the base image sets.
// The requirements are systemd, networkd, serial autologin, sshd with the
// hvm.conf drop-in and the guest's host key, the profile.d snippet that
// exports the secrets in /run/hvm/env to login shells, and the hvm-agent
// guest agent and its unit. An sshd_config that does not include
// /etc/ssh/sshd_config.d, where the drop-in goes, fails the build. defaultUser may be a name or a uid; getent resolves it at
// build time, and one with no passwd entry fails the build. One that
// resolves to root, such as "0", gets no extra file: root's is already in
// place, and install refuses to copy a file onto itself.
func ProvisionDockerfile(baseRef, defaultUser string) string {
	userLine := ""
	if defaultUser != "" && defaultUser != "root" {
		userLine = "RUN u=$(getent passwd " + shellquote.Quote(defaultUser) + ") || { echo " +
			shellquote.Quote(`hvm: default user "`+defaultUser+`" does not exist in the image`) +
			` >&2; exit 1; }; n=${u%%:*}; [ "$n" = root ] || install -m 0644 /etc/ssh/authorized_keys.d/root "/etc/ssh/authorized_keys.d/$n"` + "\n"
	}
	return strings.NewReplacer("{{baseRef}}", baseRef, "{{userLine}}", userLine).Replace(provisionTemplate)
}
