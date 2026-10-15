#!/bin/sh
# Packs an HVM release into DIST, default dist: the host archive
# hvm-VERSION-linux-amd64.tar.gz with hvmd, hvm, hvm-agent, the unit, the
# fetch scripts, install.sh and INSTALL.md under hvm-VERSION/, one
# hvm-cli-VERSION-OS-ARCH.tar.gz holding a bare hvm per client platform, and
# SHA256SUMS over the five archives. Every binary is a static cross-build.
# Run it from the repository root; VERSION defaults to git describe. It
# prints the five archive paths, one per line.
set -eu

version=${1-$(git describe --always --dirty)}
case $version in
'' | *[!A-Za-z0-9._-]*)
	echo "release: bad version \"$version\"" >&2
	exit 1
	;;
esac
grep -qx 'module github.com/kenaucly/hvm' go.mod 2>/dev/null || { echo 'release: run from the repository root' >&2; exit 1; }
dist=${DIST:-dist}
mkdir -p "$dist"
stage=$dist/hvm-$version
rm -rf "$dist/build" "$stage"

# build OS ARCH NAME cross-builds ./cmd/NAME into $dist/build/OS-ARCH/NAME.
build() {
	CGO_ENABLED=0 GOOS=$1 GOARCH=$2 go build -trimpath \
		-ldflags "-s -w -X main.version=$version" \
		-o "$dist/build/$1-$2/$3" "./cmd/$3"
}
build linux amd64 hvmd
build linux amd64 hvm-agent
build linux amd64 hvm
build darwin arm64 hvm
build darwin amd64 hvm
build linux arm64 hvm

install -d -m 0755 "$stage" "$stage/bin"
for name in hvmd hvm-agent hvm; do
	install -m 0755 "$dist/build/linux-amd64/$name" "$stage/bin/$name"
done
install -m 0755 scripts/fetch-firecracker.sh "$stage/fetch-firecracker.sh"
install -m 0755 scripts/fetch-kernel.sh "$stage/fetch-kernel.sh"
install -m 0755 scripts/install-release.sh "$stage/install.sh"
install -m 0644 contrib/hvmd.service "$stage/hvmd.service"
install -m 0644 docs/INSTALL.md "$stage/INSTALL.md"

host=hvm-$version-linux-amd64.tar.gz
tar -C "$dist" --owner=0 --group=0 --numeric-owner -czf "$dist/$host" "hvm-$version"
archives=$host
for platform in darwin-arm64 darwin-amd64 linux-amd64 linux-arm64; do
	client=hvm-cli-$version-$platform.tar.gz
	tar -C "$dist/build/$platform" --owner=0 --group=0 --numeric-owner -czf "$dist/$client" hvm
	archives="$archives $client"
done

# archives is a list of plain file names, split on purpose.
(cd "$dist" && sha256sum $archives >SHA256SUMS)
rm -rf "$dist/build" "$stage"
for a in $archives; do
	echo "$dist/$a"
done
