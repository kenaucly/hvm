#!/bin/sh
# Installs Firecracker and the jailer v1.17.0 into /opt/hvm/bin, after
# checking the release tarball against the SHA-256 published beside it.
set -eu

VERSION=v1.17.0
ARCH=$(uname -m)
DEST=/opt/hvm/bin
TGZ=firecracker-$VERSION-$ARCH.tgz
URL=https://github.com/firecracker-microvm/firecracker/releases/download/$VERSION/$TGZ

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

curl -fsSL -o "$tmp/$TGZ" "$URL"
curl -fsSL -o "$tmp/$TGZ.sha256.txt" "$URL.sha256.txt"
# The published file is "<sha256>  <tarball name>", which is sha256sum -c input.
(cd "$tmp" && sha256sum -c --quiet "$TGZ.sha256.txt")
tar -xzf "$tmp/$TGZ" -C "$tmp"
dir=$tmp/release-$VERSION-$ARCH
mkdir -p "$DEST"
install -m 0755 "$dir/firecracker-$VERSION-$ARCH" "$DEST/firecracker"
install -m 0755 "$dir/jailer-$VERSION-$ARCH" "$DEST/jailer"
# Not piped: under set -e without pipefail a failing binary would go unnoticed.
version=$("$DEST/firecracker" --version)
printf '%s\n' "$version" | head -1
