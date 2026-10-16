package image

// debian is the family of Debian and Ubuntu images and of those whose
// os-release ID_LIKE names either, such as Linux Mint: apt packages and
// the ssh unit.
var debian = Family{
	Name: "debian",
	IDs:  []string{"debian", "ubuntu"},
	Install: `apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends systemd systemd-sysv udev dbus iproute2 iputils-ping ca-certificates openssh-server \
 && rm -rf /var/lib/apt/lists/*`,
	SSHUnit: "ssh",
	Extras:  "",
}
