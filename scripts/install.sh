#!/bin/sh
# Builds hvmd and hvm into /opt/hvm/bin, links hvm into /usr/local/bin and
# installs, enables and (re)starts the hvmd systemd unit. Run it as root from
# the repository root; running it again upgrades in place.
set -eu

version=$(git describe --always --dirty)
mkdir -p /opt/hvm/bin
go build -ldflags "-X main.version=$version" -o /opt/hvm/bin/hvmd ./cmd/hvmd
go build -ldflags "-X main.version=$version" -o /opt/hvm/bin/hvm ./cmd/hvm
ln -sf /opt/hvm/bin/hvm /usr/local/bin/hvm
install -m 0644 contrib/hvmd.service /etc/systemd/system/hvmd.service
systemctl daemon-reload
systemctl enable hvmd
systemctl restart hvmd
echo "hvmd $version installed"
