# Release Packaging Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A `v*` tag pushed to GitHub produces a release whose host archive installs HVM on a fresh linux/amd64 server with `tar xzf` and `sudo ./install.sh`, and whose client archives give a laptop its `hvm`.

**Architecture:** `scripts/release.sh` cross-builds the static binaries and packs six assets into `dist/`; `scripts/install-release.sh` ships inside the host archive as `install.sh`, checks the host, copies the binaries and unit, fetches Firecracker and the kernel when missing and restarts hvmd. Two GitHub Actions workflows run the checks on every push and, on a tag, run the packer and `gh release create`. Both binaries gain `--version` so the installer and the packer's test can read what they installed.

**Tech Stack:** POSIX sh, GNU tar, `sha256sum`, Go 1.24 cross-compilation (`CGO_ENABLED=0`), GitHub Actions (`actions/checkout`, `actions/setup-go`, the runner's `gh`), testify for the Go tests.

**Spec:** `docs/superpowers/specs/2026-10-14-release-packaging-design.md`.

## Global Constraints

- Scripts are POSIX sh with `set -eu`, like `scripts/install.sh`; no bashisms. GNU tar is assumed (the README already requires it).
- Every binary in a release is built with `CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=VERSION"`.
- The six assets of a release are exactly `hvm-VERSION-linux-amd64.tar.gz`, `hvm-cli-VERSION-darwin-arm64.tar.gz`, `hvm-cli-VERSION-darwin-amd64.tar.gz`, `hvm-cli-VERSION-linux-amd64.tar.gz`, `hvm-cli-VERSION-linux-arm64.tar.gz` and `SHA256SUMS`.
- The host archive unpacks into one directory `hvm-VERSION/` holding `bin/hvmd`, `bin/hvm`, `bin/hvm-agent`, `hvmd.service`, `fetch-firecracker.sh`, `fetch-kernel.sh`, `install.sh`, `INSTALL.md`; binaries and scripts 0755, the rest 0644, all owned by uid 0 gid 0 in the tar. A client archive holds exactly one top-level file `hvm`, 0755.
- Installer messages start with `install: `, packer messages with `release: `; lower-case, no parentheses, no em-dashes anywhere in prose or messages.
- Workflows use no third-party actions beyond `actions/checkout@v4` and `actions/setup-go@v5`.
- `scripts/install.sh` (source build) is not changed.
- All Go tests run without root, KVM or Docker and pass with `-race`. The packer test skips under `-short`. Every commit carries the two trailers the session uses.

## Review Focus

1. `hvm --version` with anything else on the line (`hvm --version ls`, `hvm --socket /nowhere --version`) prints the version and exits 0 without resolving a context or opening a socket. Test in Task 1.
2. `hvmd --version` beside a flag that would be rejected (`--poll-interval 0s`) still prints the version and exits 0: the version check precedes validation. Test in Task 1.
3. `release.sh` given a version with a slash, a space or empty (`v0.1/x`, `""`) refuses with `release: bad version "v0.1/x"` and exit 1 before building anything. Test in Task 3.
4. `install.sh` invoked by an absolute path from another directory finds its own files; the preflight test runs it that way. Test in Task 2.
5. `SHA256SUMS` carries relative names, so `sha256sum -c SHA256SUMS` passes in the download directory; the test checks it from inside `dist/`. Test in Task 3.

---

### Task 1: `--version` for hvm and hvmd

**Files:**
- Modify: `cmd/hvm/main.go` (`usage`, `run`)
- Modify: `cmd/hvmd/main.go` (`config`, `parseFlags`, `main`)
- Test: `cmd/hvm/main_test.go`, `cmd/hvmd/main_test.go`

**Interfaces:**
- Produces: `hvm --version` prints `hvm <version>\n` to stdout, exit 0. `hvmd --version` prints `hvmd <version>\n` to stdout, exit 0. `config.showVersion bool` set by `parseFlags`. Tasks 2 and 3 run both.

- [ ] **Step 1: Write the failing hvm tests** in `cmd/hvm/main_test.go`:

```go
func TestVersionFlag(t *testing.T) {
	for _, args := range [][]string{
		{"--version"},
		{"--version", "ls"},
		{"--socket", "/nowhere", "--version"},
		{"--context", "nosuch", "--version"},
	} {
		var out, errb bytes.Buffer
		assert.Equal(t, 0, run(ctx, args, &out, &errb, noEnv), "%q", args)
		assert.Equal(t, "hvm dev\n", out.String(), "%q", args)
		assert.Empty(t, errb.String(), "%q", args)
	}
}
```

and extend `TestUsage`'s final assertion block with
`assert.Contains(t, usage, "\n       hvm --version\n")`.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./cmd/hvm -run 'TestVersionFlag|TestUsage' -v`
Expected: FAIL, `--version` is an unknown flag (exit 2) and the usage line is missing.

- [ ] **Step 3: Implement in `cmd/hvm/main.go`**

Change the first line of `usage` to two lines:

```
usage: hvm [--socket PATH | --context NAME] [--owner UID] <command> [args]
       hvm --version
```

In `run`, add `showVersion := fs.Bool("version", false, "print hvm's version and exit")` beside the other global flags; right after `fs.Parse` succeeds and before the `NArg` check, `if *showVersion { fmt.Fprintf(stdout, "hvm %s\n", version); return 0 }`.

- [ ] **Step 4: Write the failing hvmd test** in `cmd/hvmd/main_test.go`:

```go
func TestParseFlagsVersion(t *testing.T) {
	for _, args := range [][]string{
		{"--version"},
		{"--version", "--poll-interval", "0s"}, // version wins over validation
		{"--version", "extra"},
	} {
		c, err := parseFlags(args)
		require.NoError(t, err, "%q", args)
		assert.True(t, c.showVersion, "%q", args)
	}
	c, err := parseFlags(nil)
	require.NoError(t, err)
	assert.False(t, c.showVersion)
}
```

- [ ] **Step 5: Run it to verify it fails**

Run: `go test ./cmd/hvmd -run TestParseFlagsVersion -v`
Expected: FAIL, `c.showVersion undefined`.

- [ ] **Step 6: Implement in `cmd/hvmd/main.go`**

Add `showVersion bool` to `config`; in `parseFlags`, `fs.BoolVar(&c.showVersion, "version", false, "print hvmd's version and exit")`, and right after `fs.Parse` succeeds, `if c.showVersion { return c, nil }` before the validation `switch`. In `main`, after the `flag.ErrHelp` and error checks: `if c.showVersion { fmt.Printf("hvmd %s\n", version); os.Exit(0) }`.

- [ ] **Step 7: Run the package tests**

Run: `go test -race ./cmd/hvm ./cmd/hvmd && go vet ./cmd/... && gofmt -l cmd`
Expected: PASS, nothing listed.

- [ ] **Step 8: Commit**

```bash
git add cmd/hvm/main.go cmd/hvm/main_test.go cmd/hvmd/main.go cmd/hvmd/main_test.go
git commit -m "feat(cli): --version for hvm and hvmd"
```

---

### Task 2: the release installer

**Files:**
- Create: `scripts/install-release.sh`, `scripts/install_release_test.sh`, `scripts/scripts_test.go`

**Interfaces:**
- Consumes: `hvmd --version` (Task 1).
- Produces: `scripts/install-release.sh [--check]`, shipped by Task 3 as `install.sh` beside `bin/`, `hvmd.service` and the two fetch scripts; `--check` runs the preflight only and exits 0 silently or 1 with the report. `scripts/scripts_test.go` with `runScript(t, name)` is the Go harness every shell test hangs on.

- [ ] **Step 1: Write the test** `scripts/install_release_test.sh`, `set -eu`, with `fail() { echo "install_release_test: $*" >&2; exit 1; }`. It builds a fake `PATH` directory under `mktemp -d` and never touches `/opt`, `/etc` or systemd:

1. *Everything wrong.* `bin1/` holds executable stubs `id` (prints `1000`) and `uname` (prints `aarch64`) and nothing else. Run `PATH="$bin1" /bin/sh "$script" --check` from a different directory (`cd "$tmp"`), `$script` being the installer's absolute path and `/bin/sh` spelled out so the narrowed PATH is never searched for the shell; every stub starts with `#!/bin/sh` and is 0755. Expect exit 1 and stderr exactly, in this order:

```
install: run as root
install: this archive is for x86_64, host is aarch64
install: /dev/kvm not found; enable KVM
install: systemd is required
install: docker with buildx is required
install: missing: nft ip mke2fs tar curl
```

   with the `/dev/kvm` line expected only when `[ ! -e /dev/kvm ]` in the test's own environment.

2. *Everything right.* `bin2/` holds stubs `id` (prints `0`), `uname` (prints `x86_64`), `systemctl`, `docker` (exits 0 for `buildx version`, 1 otherwise), `nft`, `ip`, `mke2fs`, `tar`, `curl`, all exit 0. Expect `--check` to exit 0 with empty stdout and stderr. Skip this case with a message when `/dev/kvm` is absent.

3. *One tool missing.* `bin2` without `mke2fs`: exit 1, stderr exactly `install: missing: mke2fs`.

4. *Docker without buildx.* `bin2` with a `docker` that exits 1 for `buildx version`: exit 1, stderr exactly `install: docker with buildx is required`.

- [ ] **Step 2: Write the harness** `scripts/scripts_test.go`:

```go
//go:build linux

// Package scripts_test runs the shell tests of the release scripts under go test.
package scripts_test

import (
	"os/exec"
	"testing"
)

// runScript runs scripts/NAME from the repository root and fails with its output.
func runScript(t *testing.T, name string) {
	t.Helper()
	cmd := exec.Command("sh", "scripts/"+name)
	cmd.Dir = ".."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", name, err, out)
	}
}

func TestInstallReleasePreflight(t *testing.T) { runScript(t, "install_release_test.sh") }
```

- [ ] **Step 3: Run it to verify it fails**

Run: `go test ./scripts -run TestInstallReleasePreflight -v`
Expected: FAIL, `install-release.sh: No such file`.

- [ ] **Step 4: Implement `scripts/install-release.sh`**

Header comment: what it is, that it ships as `install.sh` in the release archive, and that `scripts/install.sh` is the source-build installer. `set -eu`; first `case $0 in */*) cd "${0%/*}";; esac` (a parameter expansion, not `dirname`, which is an external command the preflight test's narrowed PATH does not provide; a bare `sh install.sh` is already in the directory). Accept `--check` as the only argument; anything else prints `usage: install.sh [--check]` to stderr, exit 2.

Preflight collects messages into one variable and prints them all at the end, in the spec's order, then exits 1 if any:

| Check | Message |
| --- | --- |
| `[ "$(id -u)" = 0 ]` | `install: run as root` |
| `[ "$(uname -m)" = x86_64 ]` | `install: this archive is for x86_64, host is ARCH` |
| `[ -e /dev/kvm ]` | `install: /dev/kvm not found; enable KVM` |
| `command -v systemctl` | `install: systemd is required` |
| `command -v docker && docker buildx version >/dev/null 2>&1` | `install: docker with buildx is required` |
| each of `nft ip mke2fs tar curl` on PATH | `install: missing: A B` listing the absent ones, space-separated, in that order |

With `--check`, exit 0 here. Otherwise the steps of the spec's "The release installer" section, in order: `install -m 0755` of `bin/hvmd`, `bin/hvm-agent`, `bin/hvm` into `/opt/hvm/bin` (`mkdir -p` first); `ln -sf`; `install -m 0644 hvmd.service /etc/systemd/system/hvmd.service`; Firecracker: if `/opt/hvm/bin/firecracker` and `/opt/hvm/bin/jailer` both exist, print `install: keeping /opt/hvm/bin/firecracker; run ./fetch-firecracker.sh to refresh`, else `sh ./fetch-firecracker.sh`; kernel: if `/opt/hvm/vmlinux` exists, print `install: keeping /opt/hvm/vmlinux; run ./fetch-kernel.sh to refresh`, else `sh ./fetch-kernel.sh`; `systemctl daemon-reload`, `systemctl enable hvmd`, `systemctl restart hvmd`; finally `echo "hvmd $(/opt/hvm/bin/hvmd --version | cut -d' ' -f2) installed"`.

- [ ] **Step 5: Run the test**

Run: `go test ./scripts -v && sh -n scripts/install-release.sh && go vet ./scripts`
Expected: `TestInstallReleasePreflight` PASS; `sh -n` and vet silent.

- [ ] **Step 6: Commit**

```bash
git add scripts/install-release.sh scripts/install_release_test.sh scripts/scripts_test.go
git commit -m "build: release installer with preflight"
```

---

### Task 3: the packer

**Files:**
- Create: `scripts/release.sh`, `scripts/release_test.sh`
- Modify: `scripts/scripts_test.go` (add `TestRelease`), `.gitignore` (add `/dist/`)

**Interfaces:**
- Consumes: `hvm --version` and `hvmd --version` from Task 1; `scripts/install-release.sh` and the `runScript` harness from Task 2.
- Produces: `scripts/release.sh [VERSION]`, env `DIST` (default `dist`) for the output directory; exit 0 with the five archive paths on stdout, one per line. Task 4's workflow calls it.

- [ ] **Step 1: Write the test** `scripts/release_test.sh`, run from the repository root by the harness below, `set -eu`, using a `DIST` under `mktemp -d` removed on exit, `fail() { echo "release_test: $*" >&2; exit 1; }`. It asserts, in order:

1. `scripts/release.sh 'v0.1/x'` exits 1 with stderr exactly `release: bad version "v0.1/x"` and creates nothing in `$DIST`; `scripts/release.sh ''` exits 1 with `release: bad version ""`.
2. `scripts/release.sh vtest` exits 0 and its stdout is the five archive paths, in the order of the Global Constraints list, each prefixed `$DIST/`.
3. `ls "$DIST"` is exactly the five archives and `SHA256SUMS` (no `build/`, no `hvm-vtest/`).
4. `tar tzf "$DIST/hvm-vtest-linux-amd64.tar.gz" | sort` equals

```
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
```

5. `tar tvzf` of the host archive: every line has owner `0/0`; the `bin/*`, `*.sh` lines start with `-rwxr-xr-x`, `INSTALL.md` and `hvmd.service` with `-rw-r--r--`.
6. For each of the four client archives, `tar tzf` prints exactly `hvm`, and `tar tvzf` shows `-rwxr-xr-x` and `0/0`.
7. `(cd "$DIST" && sha256sum -c --quiet SHA256SUMS)` passes, and `SHA256SUMS` has five lines whose names contain no `/`.
8. After extracting the host archive and the linux-amd64 client archive into a temp dir: `hvm-vtest/bin/hvm --version` prints `hvm vtest`, `hvm-vtest/bin/hvmd --version` prints `hvmd vtest`, the extracted client `hvm --version` prints `hvm vtest`, and `cmp hvm-vtest/bin/hvm hvm` (the host and client linux-amd64 `hvm` are the same build).
9. `file hvm-vtest/bin/hvmd` contains `statically linked` (skip this line if `file` is not on PATH).

- [ ] **Step 2: Add the harness test** to `scripts/scripts_test.go`:

```go
func TestRelease(t *testing.T) {
	if testing.Short() {
		t.Skip("cross-builds seven binaries")
	}
	runScript(t, "release_test.sh")
}
```

- [ ] **Step 3: Run it to verify it fails**

Run: `go test ./scripts -run TestRelease -v`
Expected: FAIL, `scripts/release.sh: No such file`.

- [ ] **Step 4: Implement `scripts/release.sh`**

Header comment in the style of `scripts/install.sh`. Behaviour:

- `version=${1:-$(git describe --always --dirty)}`; reject it unless it matches `^[A-Za-z0-9._-]+$` (use `case` or `expr`), with `release: bad version "$version"` on stderr and exit 1. `dist=${DIST:-dist}`; `mkdir -p "$dist"`.
- Build matrix, in this order, each with the Global Constraints flags into `$dist/build/$os-$arch/$name`: linux/amd64 `hvmd`, `hvm-agent`, `hvm`; then `hvm` for darwin/arm64, darwin/amd64, linux/arm64.
- Assemble `$dist/hvm-$version/` with `install -m 0755` for the three binaries (into `bin/`), `fetch-firecracker.sh`, `fetch-kernel.sh` and `scripts/install-release.sh` as `install.sh`; `install -m 0644` for `contrib/hvmd.service` as `hvmd.service` and `docs/INSTALL.md`.
- Pack: `tar -C "$dist" --owner=0 --group=0 --numeric-owner -czf "$dist/hvm-$version-linux-amd64.tar.gz" "hvm-$version"`; for each client, `tar -C "$dist/build/$os-$arch" --owner=0 --group=0 --numeric-owner -czf "$dist/hvm-cli-$version-$os-$arch.tar.gz" hvm`.
- `(cd "$dist" && sha256sum hvm-*.tar.gz > SHA256SUMS)`; `rm -rf "$dist/build" "$dist/hvm-$version"`; print the five archive paths.

Add `/dist/` to `.gitignore`.

- [ ] **Step 5: Run the tests**

Run: `go test ./scripts -v && sh -n scripts/release.sh && git status --short dist`
Expected: both tests PASS; `sh -n` silent; `dist` not listed as untracked after a run with the default `DIST`.

- [ ] **Step 6: Commit**

```bash
git add scripts/release.sh scripts/release_test.sh scripts/scripts_test.go .gitignore
git commit -m "build: release packer"
```

---

### Task 4: GitHub workflows

**Files:**
- Create: `.github/workflows/ci.yml`, `.github/workflows/release.yml`

**Interfaces:**
- Consumes: `scripts/release.sh VERSION` (Task 3), writing `dist/`.
- Produces: a release named after the tag carrying the six assets.

- [ ] **Step 1: Write `.github/workflows/ci.yml`**

```yaml
name: ci
on:
  push:
    branches: [main]
  pull_request:
jobs:
  check:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod
      - run: test -z "$(gofmt -l .)"
      - run: go vet ./...
      - run: go test -race ./...
```

- [ ] **Step 2: Write `.github/workflows/release.yml`**

```yaml
name: release
on:
  push:
    tags: ['v*']
permissions:
  contents: write
jobs:
  release:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
        with:
          fetch-depth: 0
      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod
      - run: test -z "$(gofmt -l .)"
      - run: go vet ./...
      - run: go test -race ./...
      - run: scripts/release.sh "$GITHUB_REF_NAME"
      - run: >-
          gh release create "$GITHUB_REF_NAME" dist/*.tar.gz dist/SHA256SUMS
          --title "$GITHUB_REF_NAME" --notes "See INSTALL.md in the host archive."
        env:
          GH_TOKEN: ${{ github.token }}
```

- [ ] **Step 3: Verify the YAML parses and the scripts it calls exist**

Run: `python3 -c 'import yaml,sys; [yaml.safe_load(open(f)) for f in sys.argv[1:]]' .github/workflows/ci.yml .github/workflows/release.yml && test -x scripts/release.sh` (if PyYAML is missing, `python3 -c 'import yaml'` fails: fall back to `ruby -ryaml -e 'ARGV.each{|f| YAML.load_file f}'`, and if neither is present, say so in the report and check the indentation by eye).
Expected: exit 0. Note for the report that `gofmt -l .` in the `test -z` step must stay quoted exactly as written, since a file list with newlines is the failure signal.

- [ ] **Step 4: Commit**

```bash
git add .github/workflows/ci.yml .github/workflows/release.yml
git commit -m "ci: checks on push, release on tag"
```

---

### Task 5: documentation

**Files:**
- Modify: `docs/INSTALL.md`, `README.md`

**Interfaces:**
- Consumes: the asset names, archive layout and installer behaviour from Tasks 2 and 3 (`--check`, the `keeping` lines, the final line); nothing produced.

- [ ] **Step 1: Restructure `docs/INSTALL.md`**

- Section 2 "Get the source" and section 3 "Install Firecracker and the guest kernel" become steps of the source path: rename section 2 to "2. Get the source (source build only)" and section 3 to "3. Install Firecracker and the guest kernel (source build only)", each opening with one sentence saying the release installer does this itself.
- Section 4 splits into "4a. Install from a release" and "4b. Build and install from source". 4a: download `hvm-vX.Y.Z-linux-amd64.tar.gz` and `SHA256SUMS` from the repository's Releases page on GitHub (the repository is private, so the browser or a token is the way in; the server itself needs no GitHub access), `sha256sum -c --ignore-missing SHA256SUMS`, `scp` to the server, then

```sh
tar xzf hvm-vX.Y.Z-linux-amd64.tar.gz
cd hvm-vX.Y.Z
sudo ./install.sh --check     # reports every missing prerequisite at once, changes nothing
sudo ./install.sh
```

  with what the installer does (the spec's step list in prose), the "keeping" rule for an existing kernel and Firecracker, and the final `hvmd vX.Y.Z installed` line. The existing "Verify" block and the paragraph about the socket and the two start-time refusals move below both 4a and 4b, since they apply to either. 4b is the current section 4 text.
- Section 7 "The hvm command on a laptop": first option is the `hvm-cli-vX.Y.Z-<os>-<arch>.tar.gz` asset, `tar xzf hvm-cli-vX.Y.Z-darwin-arm64.tar.gz -C ~/bin` (or any PATH directory), `hvm --version` to check; the cross-build becomes the second option. Keep the rule that the client must be rebuilt, or re-downloaded, after a host upgrade.
- Section 8 "Upgrading": from a release, unpack the new archive and run its `install.sh`; the kernel and Firecracker are kept, refresh them with the two fetch scripts from the archive when wanted. Keep the source path and the pre-4a-2 workspace warning.
- Section 10: add the preflight failure `install: docker with buildx is required` with the hint that root's Docker must work, replacing the first bullet's Docker advice where it overlaps.
- Replace the opening line "This manual covers the version at commit `7fff135`" with "This manual covers the first released version"; a release is the version now.

- [ ] **Step 2: Update `README.md`**

In the "Install hvmd" section, before the `sudo scripts/install.sh` block, add one paragraph: releases on the repository's Releases page carry a host archive whose `install.sh` does everything below without a Go toolchain, and client archives for laptops; `docs/INSTALL.md` has the steps. Add `hvm --version` to the CLI list after `hvm version`, with the comment `# the client's own version, no daemon needed`. Add a sentence to the `hvmd` flags paragraph: `--version` prints `hvmd <version>` and exits.

- [ ] **Step 3: Check the prose rules and the manual's commands**

Run: `grep -n '—' docs/INSTALL.md README.md; grep -c 'hvm-cli-vX.Y.Z' docs/INSTALL.md`
Expected: no em-dashes; the asset name appears at least twice (laptop section, assets mention).

- [ ] **Step 4: Commit**

```bash
git add docs/INSTALL.md README.md
git commit -m "docs: install from a release"
```

---

## Manual verification (controller, after the final review)

On this host, from the branch:

1. `DIST=/tmp/claude-0/-root-Projects-hvm/a7faa1a9-44e2-4914-8ca7-4957792dc5e9/scratchpad/dist sh scripts/release.sh v0.0.0-rc1`, unpack the host archive into the scratchpad, `sudo ./install.sh --check` prints nothing and exits 0.
2. `sudo ./install.sh`: prints the two `keeping` lines (Firecracker and the kernel are already installed here) and `hvmd v0.0.0-rc1 installed`; `hvm version` shows `hvm v0.0.0-rc1` and `hvmd v0.0.0-rc1`; `systemctl is-active hvmd` is `active`.
3. `hvm ls` still lists `demo` as running (the restart adopted it); `hvm ssh demo -- id` works.
4. Re-run `sudo ./install.sh`: same two `keeping` lines, no change to `/opt/hvm/vmlinux`'s mtime.
5. Reinstall the source build afterwards with `sudo scripts/install.sh` so the host runs the branch's `git describe` version again, or leave the rc build; either is fine, say which.
6. After the merge to `main` and Dmitry's "push": `git tag v0.1.0 && git push origin main v0.1.0`, then watch the `release` workflow on GitHub and confirm the release carries the six assets and `SHA256SUMS` lists five lines. The CI workflow on the push to `main` must be green too.
