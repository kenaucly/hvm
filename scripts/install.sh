#!/bin/sh
# Builds hvmd, hvm and hvm-agent (static, baked into every workspace image)
# into /opt/hvm/bin, links hvm into /usr/local/bin and installs, enables and
# (re)starts the hvmd systemd unit. Run it as root from the repository root;
# running it again upgrades in place. All three binaries are built first and
# installed only if all three builds succeed; hvm-agent is installed before
# hvmd restarts, because hvmd refuses to start without it.
set -eu

version=$(git describe --always --dirty)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
go build -ldflags "-X main.version=$version" -o "$tmp/hvmd" ./cmd/hvmd
CGO_ENABLED=0 go build -ldflags "-X main.version=$version" -o "$tmp/hvm-agent" ./cmd/hvm-agent
go build -ldflags "-X main.version=$version" -o "$tmp/hvm" ./cmd/hvm
mkdir -p /opt/hvm/bin
install -m 0755 "$tmp/hvmd" /opt/hvm/bin/hvmd
install -m 0755 "$tmp/hvm-agent" /opt/hvm/bin/hvm-agent
install -m 0755 "$tmp/hvm" /opt/hvm/bin/hvm
ln -sf /opt/hvm/bin/hvm /usr/local/bin/hvm
install -m 0644 contrib/hvmd.service /etc/systemd/system/hvmd.service
systemctl daemon-reload
systemctl enable hvmd
systemctl restart hvmd
echo "hvmd $version installed"
