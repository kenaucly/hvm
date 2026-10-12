#!/bin/sh
# Installs Firecracker and the jailer v1.17.0 into /opt/hvm/bin.
set -eu

VERSION=v1.17.0
ARCH=$(uname -m)
DEST=/opt/hvm/bin
URL=https://github.com/firecracker-microvm/firecracker/releases/download/$VERSION/firecracker-$VERSION-$ARCH.tgz

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

curl -fsSL -o "$tmp/fc.tgz" "$URL"
tar -xzf "$tmp/fc.tgz" -C "$tmp"
dir=$tmp/release-$VERSION-$ARCH
mkdir -p "$DEST"
install -m 0755 "$dir/firecracker-$VERSION-$ARCH" "$DEST/firecracker"
install -m 0755 "$dir/jailer-$VERSION-$ARCH" "$DEST/jailer"
# Not piped: under set -e without pipefail a failing binary would go unnoticed.
version=$("$DEST/firecracker" --version)
printf '%s\n' "$version" | head -1
