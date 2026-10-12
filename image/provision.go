// Package image builds a workspace Dockerfile into a bootable rootfs tarball.
package image

import (
	_ "embed"
	"strings"
)

//go:embed assets/autologin.conf
var autologinConf []byte

const provisionTemplate = `FROM {{baseRef}}
RUN . /etc/os-release && case " $ID $ID_LIKE " in *" debian "*|*" ubuntu "*) ;; *) echo "hvm: phase 1 supports Debian/Ubuntu images only (found $ID)" >&2; exit 1;; esac \
 && apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends systemd systemd-sysv udev dbus iproute2 iputils-ping ca-certificates \
 && rm -rf /var/lib/apt/lists/* \
 && systemctl enable systemd-networkd \
 && mkdir -p /etc/systemd/system/serial-getty@ttyS0.service.d
COPY autologin.conf /etc/systemd/system/serial-getty@ttyS0.service.d/autologin.conf
`

// ProvisionDockerfile returns the Dockerfile that layers HVM's boot
// requirements (systemd, networkd, serial autologin) on top of baseRef.
func ProvisionDockerfile(baseRef string) string {
	return strings.Replace(provisionTemplate, "{{baseRef}}", baseRef, 1)
}
