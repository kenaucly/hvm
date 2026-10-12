#!/bin/sh
# Builds hvmd and hvm into /opt/hvm/bin, links hvm into /usr/local/bin and
# installs, enables and (re)starts the hvmd systemd unit. Run it as root from
# the repository root; running it again upgrades in place. Both binaries are
# built first and installed only if both builds succeed.
set -eu

version=$(git describe --always --dirty)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
go build -ldflags "-X main.version=$version" -o "$tmp/hvmd" ./cmd/hvmd
go build -ldflags "-X main.version=$version" -o "$tmp/hvm" ./cmd/hvm
mkdir -p /opt/hvm/bin
install -m 0755 "$tmp/hvmd" /opt/hvm/bin/hvmd
install -m 0755 "$tmp/hvm" /opt/hvm/bin/hvm
ln -sf /opt/hvm/bin/hvm /usr/local/bin/hvm
install -m 0644 contrib/hvmd.service /etc/systemd/system/hvmd.service
systemctl daemon-reload
systemctl enable hvmd
systemctl restart hvmd
echo "hvmd $version installed"
