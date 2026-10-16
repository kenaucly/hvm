package image

// rhel is the family of RHEL, CentOS Stream, Fedora, AlmaLinux and Rocky
// images and of those whose os-release ID_LIKE names one of them, such as
// Amazon Linux: dnf or, on minimal images, microdnf packages, the sshd unit,
// and the RSA and ECDSA sshd-keygen instances masked so that first boot does
// not regenerate the host keys the common steps delete.
var rhel = Family{
	Name: "rhel",
	IDs:  []string{"rhel", "centos", "fedora", "almalinux", "rocky"},
	Install: `if command -v dnf >/dev/null 2>&1; then pm=dnf; else pm=microdnf; fi \
 && $pm install -y systemd systemd-udev dbus iproute iputils ca-certificates openssh-server \
 && $pm clean all`,
	SSHUnit: "sshd",
	Extras:  "systemctl mask sshd-keygen@rsa.service sshd-keygen@ecdsa.service",
}
