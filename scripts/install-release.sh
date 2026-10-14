#!/bin/sh
# Installs HVM from an unpacked release archive, in which this script ships
# as install.sh beside bin/, hvmd.service, fetch-firecracker.sh and
# fetch-kernel.sh; scripts/install.sh is the installer for a source build.
# Run it as root from any directory; running it again upgrades in place.
# A preflight reports every host problem at once before anything changes,
# and --check runs only the preflight. Firecracker and the guest kernel are
# fetched only when missing, so an upgrade keeps them.
set -eu

# Until the install steps, only builtins, id and uname are used.
case $0 in */*) cd "${0%/*}";; esac

check=
if [ $# -eq 1 ] && [ "$1" = --check ]; then
	check=1
elif [ $# -ne 0 ]; then
	echo 'usage: install.sh [--check]' >&2
	exit 2
fi

errs=
fail() {
	errs="${errs}install: $*
"
}

[ "$(id -u)" = 0 ] || fail 'run as root'
arch=$(uname -m)
[ "$arch" = x86_64 ] || fail "this archive is for x86_64, host is $arch"
[ -e /dev/kvm ] || fail '/dev/kvm not found; enable KVM'
command -v systemctl >/dev/null 2>&1 || fail 'systemd is required'
command -v docker >/dev/null 2>&1 && docker buildx version >/dev/null 2>&1 ||
	fail 'docker with buildx is required'
missing=
for t in nft ip mke2fs tar curl; do
	command -v "$t" >/dev/null 2>&1 || missing="$missing $t"
done
[ -z "$missing" ] || fail "missing:$missing"
if [ -n "$errs" ]; then
	printf '%s' "$errs" >&2
	exit 1
fi
[ -z "$check" ] || exit 0

# hvm-agent is installed before hvmd restarts, because hvmd refuses to start
# without it.
mkdir -p /opt/hvm/bin
install -m 0755 bin/hvmd /opt/hvm/bin/hvmd
install -m 0755 bin/hvm-agent /opt/hvm/bin/hvm-agent
install -m 0755 bin/hvm /opt/hvm/bin/hvm
ln -sf /opt/hvm/bin/hvm /usr/local/bin/hvm
install -m 0644 hvmd.service /etc/systemd/system/hvmd.service
if [ -e /opt/hvm/bin/firecracker ] && [ -e /opt/hvm/bin/jailer ]; then
	echo 'install: keeping /opt/hvm/bin/firecracker; run ./fetch-firecracker.sh to refresh'
else
	sh ./fetch-firecracker.sh
fi
if [ -e /opt/hvm/vmlinux ]; then
	echo 'install: keeping /opt/hvm/vmlinux; run ./fetch-kernel.sh to refresh'
else
	sh ./fetch-kernel.sh
fi
systemctl daemon-reload
systemctl enable hvmd
systemctl restart hvmd
echo "hvmd $(/opt/hvm/bin/hvmd --version | cut -d' ' -f2) installed"
