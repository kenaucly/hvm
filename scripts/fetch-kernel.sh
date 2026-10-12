#!/bin/sh
# Installs the newest Firecracker CI guest kernel to /opt/hvm/vmlinux.
# The firecracker-ci/v1.N/ prefixes stop at 5.10 and 6.1, so this picks the
# newest dated build prefix (firecracker-ci/<YYYYMMDD>-<sha>-<n>/) instead.
set -eu

BUCKET=https://s3.amazonaws.com/spec.ccfc.min
ARCH=$(uname -m)
DEST=/opt/hvm/vmlinux
MIN=6.18

prefix=$(curl -fsSL "$BUCKET/?prefix=firecracker-ci/&delimiter=/&list-type=2" \
	| grep -o '<Prefix>firecracker-ci/[0-9]\{8\}-[0-9a-f]*-[0-9]*/</Prefix>' \
	| sed -e 's|<Prefix>||' -e 's|</Prefix>||' \
	| sort -V | tail -1)
[ -n "$prefix" ] || { echo "fetch-kernel: no dated firecracker-ci prefix found" >&2; exit 1; }

key=$(curl -fsSL "$BUCKET/?prefix=${prefix}$ARCH/vmlinux-&list-type=2" \
	| grep -o "<Key>${prefix}$ARCH/vmlinux-[0-9]*\.[0-9]*\.[0-9]*</Key>" \
	| sed -e 's|<Key>||' -e 's|</Key>||' \
	| sort -V | tail -1)
[ -n "$key" ] || { echo "fetch-kernel: no $ARCH kernel under $prefix" >&2; exit 1; }

version=${key##*/vmlinux-}
echo "kernel $version from $key"
if [ "$(printf '%s\n%s\n' "$MIN" "$version" | sort -V | head -1)" != "$MIN" ]; then
	echo "fetch-kernel: kernel $version is older than $MIN" >&2
	exit 1
fi

mkdir -p "$(dirname "$DEST")"
tmp=$(mktemp "$DEST.XXXXXX")
trap 'rm -f "$tmp"' EXIT
curl -fsSL -o "$tmp" "$BUCKET/$key"
chmod 0644 "$tmp"
mv "$tmp" "$DEST"
trap - EXIT
