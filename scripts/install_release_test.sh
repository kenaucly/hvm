#!/bin/sh
# Tests the preflight of install-release.sh with --check against fake PATH
# directories of stub commands. It never touches /opt, /etc or systemd.
set -eu

fail() { echo "install_release_test: $*" >&2; exit 1; }

case $0 in */*) cd "${0%/*}";; esac
script=$(pwd)/install-release.sh
[ -f "$script" ] || fail "$script: No such file"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# stub DIR NAME BODY writes an executable DIR/NAME running BODY.
stub() {
	printf '#!/bin/sh\n%s\n' "$3" >"$1/$2"
	chmod 0755 "$1/$2"
}

# check NAME BINDIR WANTRC WANTERR runs the preflight with PATH=BINDIR from
# $tmp and expects exit status WANTRC, empty stdout and stderr WANTERR,
# with backslash escapes as printf %b reads them.
check() {
	rc=0
	(cd "$tmp" && PATH="$2" /bin/sh "$script" --check) >"$tmp/out" 2>"$tmp/err" || rc=$?
	printf '%b' "$4" >"$tmp/want"
	[ "$rc" = "$3" ] || fail "$1: exit $rc, want $3; stderr:
$(cat "$tmp/err")"
	[ ! -s "$tmp/out" ] || fail "$1: unexpected stdout:
$(cat "$tmp/out")"
	cmp -s "$tmp/err" "$tmp/want" || fail "$1: stderr:
$(cat "$tmp/err")
want:
$(cat "$tmp/want")"
}

bin1=$tmp/bin1
mkdir "$bin1"
stub "$bin1" id 'echo 1000'
stub "$bin1" uname 'echo aarch64'
kvm=
[ -e /dev/kvm ] || kvm='install: /dev/kvm not found; enable KVM\n'
check 'everything wrong' "$bin1" 1 "install: run as root\ninstall: this archive is for x86_64, host is aarch64\n${kvm}install: systemd is required\ninstall: docker with buildx is required\ninstall: missing: nft ip mke2fs tar curl\n"

bin2=$tmp/bin2
mkdir "$bin2"
stub "$bin2" id 'echo 0'
stub "$bin2" uname 'echo x86_64'
stub "$bin2" docker '[ "$*" = "buildx version" ]'
for t in systemctl nft ip mke2fs tar curl; do
	stub "$bin2" "$t" 'exit 0'
done
if [ -e /dev/kvm ]; then
	check 'everything right' "$bin2" 0 ''
else
	echo "install_release_test: skipping everything right: /dev/kvm absent"
fi

rm "$bin2/mke2fs"
check 'one tool missing' "$bin2" 1 "${kvm}install: missing: mke2fs\n"
stub "$bin2" mke2fs 'exit 0'

stub "$bin2" docker 'exit 1'
check 'docker without buildx' "$bin2" 1 "${kvm}install: docker with buildx is required\n"
