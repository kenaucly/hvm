#!/bin/sh
# Tests release.sh: it refuses a bad version or a run from outside the
# repository root, another module's root included, before building anything,
# then packs a vtest release into a temporary DIST and checks the archive
# names, their contents, modes and owners, the skill archive, SHA256SUMS and
# the built binaries.
set -eu
LC_ALL=C
export LC_ALL

fail() { echo "release_test: $*" >&2; exit 1; }

cd "$(dirname "$0")/.."
[ -f scripts/release.sh ] || fail "scripts/release.sh: No such file"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
DIST=$tmp/dist
export DIST

# refuse VERSION expects release.sh VERSION to exit 1, print nothing on
# stdout, print release: bad version "VERSION" on stderr and leave no DIST.
refuse() {
	rc=0
	sh scripts/release.sh "$1" >"$tmp/out" 2>"$tmp/err" || rc=$?
	[ "$rc" = 1 ] || fail "version \"$1\": exit $rc, want 1"
	[ ! -s "$tmp/out" ] || fail "version \"$1\": unexpected stdout:
$(cat "$tmp/out")"
	printf 'release: bad version "%s"\n' "$1" >"$tmp/want"
	cmp -s "$tmp/err" "$tmp/want" || fail "version \"$1\": stderr:
$(cat "$tmp/err")
want:
$(cat "$tmp/want")"
	[ ! -e "$DIST" ] || fail "version \"$1\": created $DIST"
}

# 1. Bad versions are refused before anything is created.
refuse 'v0.1/x'
refuse 'v0.1 x'
refuse ''

# 2. Run from outside the repository root, release.sh exits 1 with
# release: run from the repository root on stderr and creates nothing.
repo=$(pwd)
away=$tmp/away
mkdir "$away"
rc=0
(cd "$away" && sh "$repo/scripts/release.sh" vtest) >"$tmp/out" 2>"$tmp/err" || rc=$?
[ "$rc" = 1 ] || fail "outside the repository root: exit $rc, want 1"
[ ! -s "$tmp/out" ] || fail "outside the repository root: unexpected stdout:
$(cat "$tmp/out")"
echo 'release: run from the repository root' >"$tmp/want"
cmp -s "$tmp/err" "$tmp/want" || fail "outside the repository root: stderr:
$(cat "$tmp/err")
want:
$(cat "$tmp/want")"
[ -z "$(ls -A "$away")" ] || fail "outside the repository root: created $(ls -A "$away")"
[ ! -e "$DIST" ] || fail "outside the repository root: created $DIST"

# 2b. Run from another module's root, release.sh refuses the same way.
other=$tmp/other
mkdir "$other"
echo 'module example.com/other' >"$other/go.mod"
rc=0
(cd "$other" && sh "$repo/scripts/release.sh" vtest) >"$tmp/out" 2>"$tmp/err" || rc=$?
[ "$rc" = 1 ] || fail "another module's root: exit $rc, want 1"
[ ! -s "$tmp/out" ] || fail "another module's root: unexpected stdout:
$(cat "$tmp/out")"
cmp -s "$tmp/err" "$tmp/want" || fail "another module's root: stderr:
$(cat "$tmp/err")
want:
$(cat "$tmp/want")"
[ "$(ls -A "$other")" = go.mod ] || fail "another module's root: created $(ls -A "$other")"
[ ! -e "$DIST" ] || fail "another module's root: created $DIST"

# 3. A good version prints the six archive paths in release order.
sh scripts/release.sh vtest >"$tmp/out" 2>"$tmp/err" || fail "release.sh vtest failed:
$(cat "$tmp/err")"
host=hvm-vtest-linux-amd64.tar.gz
clients='hvm-cli-vtest-darwin-arm64.tar.gz hvm-cli-vtest-darwin-amd64.tar.gz hvm-cli-vtest-linux-amd64.tar.gz hvm-cli-vtest-linux-arm64.tar.gz'
skill=hvm-skill-vtest.tar.gz
: >"$tmp/want"
for a in $host $clients $skill; do
	echo "$DIST/$a" >>"$tmp/want"
done
cmp -s "$tmp/out" "$tmp/want" || fail "stdout:
$(cat "$tmp/out")
want:
$(cat "$tmp/want")"

# 4. DIST holds exactly the six archives and SHA256SUMS.
ls "$DIST" >"$tmp/ls"
{ for a in $host $clients $skill SHA256SUMS; do echo "$a"; done; } | sort >"$tmp/want"
cmp -s "$tmp/ls" "$tmp/want" || fail "ls DIST:
$(cat "$tmp/ls")
want:
$(cat "$tmp/want")"

# 5. The host archive unpacks into hvm-vtest/ with exactly these entries.
tar tzf "$DIST/$host" | sort >"$tmp/list"
cat >"$tmp/want" <<'LIST'
hvm-vtest/
hvm-vtest/INSTALL.md
hvm-vtest/bin/
hvm-vtest/bin/hvm
hvm-vtest/bin/hvm-agent
hvm-vtest/bin/hvmd
hvm-vtest/fetch-firecracker.sh
hvm-vtest/fetch-kernel.sh
hvm-vtest/hvmd.service
hvm-vtest/install.sh
hvm-vtest/skills/
hvm-vtest/skills/hvm/
hvm-vtest/skills/hvm/SKILL.md
hvm-vtest/skills/hvm/reference.md
LIST
cmp -s "$tmp/list" "$tmp/want" || fail "host archive entries:
$(cat "$tmp/list")
want:
$(cat "$tmp/want")"

# 6. Host archive owners and modes.
tar tvzf "$DIST/$host" >"$tmp/tv"
while read -r mode owner _ _ _ name; do
	[ "$owner" = 0/0 ] || fail "host archive: $name owned by $owner, want 0/0"
	case $name in
	*/bin/?* | *.sh) want=-rwxr-xr-x ;;
	*/INSTALL.md | */hvmd.service | */skills/hvm/*.md) want=-rw-r--r-- ;;
	hvm-vtest/ | hvm-vtest/bin/ | hvm-vtest/skills/ | hvm-vtest/skills/hvm/) want=drwxr-xr-x ;;
	*) continue ;;
	esac
	[ "$mode" = "$want" ] || fail "host archive: $name mode $mode, want $want"
done <"$tmp/tv"

# 7. Each client archive holds exactly hvm, 0755, owned by 0/0.
for a in $clients; do
	list=$(tar tzf "$DIST/$a")
	[ "$list" = hvm ] || fail "$a entries:
$list
want: hvm"
	set -- $(tar tvzf "$DIST/$a")
	[ "$1" = -rwxr-xr-x ] || fail "$a: hvm mode $1, want -rwxr-xr-x"
	[ "$2" = 0/0 ] || fail "$a: hvm owned by $2, want 0/0"
done

# 7b. The skill archive unpacks to hvm/ holding the two skill files, 0644,
# directory 0755, owned by 0/0, and the files are the repository's.
tar tzf "$DIST/$skill" | sort >"$tmp/list"
cat >"$tmp/want" <<'LIST'
hvm/
hvm/SKILL.md
hvm/reference.md
LIST
cmp -s "$tmp/list" "$tmp/want" || fail "skill archive entries:
$(cat "$tmp/list")
want:
$(cat "$tmp/want")"
tar tvzf "$DIST/$skill" >"$tmp/tv"
while read -r mode owner _ _ _ name; do
	[ "$owner" = 0/0 ] || fail "skill archive: $name owned by $owner, want 0/0"
	case $name in
	hvm/) want=drwxr-xr-x ;;
	*) want=-rw-r--r-- ;;
	esac
	[ "$mode" = "$want" ] || fail "skill archive: $name mode $mode, want $want"
done <"$tmp/tv"
s=$tmp/s
mkdir "$s"
tar -C "$s" -xzf "$DIST/$skill"
cmp -s "$s/hvm/SKILL.md" skills/hvm/SKILL.md || fail "skill archive: SKILL.md differs from skills/hvm/SKILL.md"
cmp -s "$s/hvm/reference.md" skills/hvm/reference.md || fail "skill archive: reference.md differs from skills/hvm/reference.md"

# 8. SHA256SUMS verifies from inside DIST and names six bare files.
(cd "$DIST" && sha256sum -c --quiet SHA256SUMS) || fail "SHA256SUMS does not verify"
n=$(wc -l <"$DIST/SHA256SUMS")
[ "$n" -eq 6 ] || fail "SHA256SUMS has $n lines, want 6"
! grep -q / "$DIST/SHA256SUMS" || fail "SHA256SUMS names a path:
$(cat "$DIST/SHA256SUMS")"

# 9. The binaries carry the version, and host and client hvm are one build.
x=$tmp/x
mkdir "$x"
tar -C "$x" -xzf "$DIST/$host"
tar -C "$x" -xzf "$DIST/hvm-cli-vtest-linux-amd64.tar.gz"
out=$("$x/hvm-vtest/bin/hvm" --version)
[ "$out" = 'hvm vtest' ] || fail "host hvm --version: $out, want hvm vtest"
out=$("$x/hvm-vtest/bin/hvmd" --version)
[ "$out" = 'hvmd vtest' ] || fail "hvmd --version: $out, want hvmd vtest"
out=$("$x/hvm" --version)
[ "$out" = 'hvm vtest' ] || fail "client hvm --version: $out, want hvm vtest"
cmp -s "$x/hvm-vtest/bin/hvm" "$x/hvm" || fail "host and client linux-amd64 hvm differ"

# 10. hvmd is static.
if command -v file >/dev/null; then
	case $(file "$x/hvm-vtest/bin/hvmd") in
	*'statically linked'*) ;;
	*) fail "hvmd is not statically linked: $(file "$x/hvm-vtest/bin/hvmd")" ;;
	esac
fi
