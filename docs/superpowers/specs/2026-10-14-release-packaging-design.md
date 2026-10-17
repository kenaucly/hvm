# Release packaging design

Status: draft for review. Decided in brainstorming on 2026-10-14.

## Goal

A tag pushed to GitHub produces a release whose host archive installs HVM on
a fresh Linux server without a Go toolchain or a clone, and whose client
archives give a laptop its `hvm` binary. The repository stays private, so
nothing on the server talks to GitHub: the user downloads the archive
through the Releases page, copies it to the server, unpacks it and runs the
installer inside.

Out of scope: a network installer (`curl | sh`), bundling Firecracker and
the kernel in the archive (they are fetched at install time, as today),
hosts other than linux/amd64, package formats (deb, rpm, Homebrew), signing,
and changelogs.

## Trigger and versioning

- Pushing a tag matching `v*` (`v0.1.0`) runs the release workflow. Nothing
  else cuts a release.
- The version string is the tag name, passed as `-X main.version=` to all
  three binaries, so `hvm version` prints `hvm v0.1.0` and `hvmd v0.1.0`.
  Source builds keep `git describe --always --dirty`, which also yields the
  tag on a tagged checkout.
- The workflow runs `gofmt -l` (must print nothing), `go vet ./...` and
  `go test -race ./...` before building; any failure aborts the release and
  nothing is uploaded.
- A second workflow runs the same three checks on every push to `main` and
  on pull requests. The repository has no CI today; this is the smallest
  one that keeps releases honest.

## Assets

Every release carries exactly these files:

| Asset | Contents |
| --- | --- |
| `hvm-vX.Y.Z-linux-amd64.tar.gz` | the host archive (below) |
| `hvm-cli-vX.Y.Z-darwin-arm64.tar.gz` | `hvm` only |
| `hvm-cli-vX.Y.Z-darwin-amd64.tar.gz` | `hvm` only |
| `hvm-cli-vX.Y.Z-linux-amd64.tar.gz` | `hvm` only |
| `hvm-cli-vX.Y.Z-linux-arm64.tar.gz` | `hvm` only |
| `SHA256SUMS` | `sha256sum` lines for the five archives |

Amended after v0.3.1: a sixth asset, `hvm-skill-vX.Y.Z.tar.gz`, holds the
Claude Code skill `skills/hvm/` as `hvm/SKILL.md` and `hvm/reference.md`,
so `tar xzf ... -C ~/.claude/skills` installs it; the host archive carries
the same two files under `skills/hvm/`, and `SHA256SUMS` covers six
archives. `scripts/release.sh` prints six paths.

All binaries are built with `CGO_ENABLED=0`, `-trimpath` and
`-ldflags "-s -w -X main.version=vX.Y.Z"`. The client archives unpack to a
single file `hvm` at the top level, with no directory, so
`tar xzf hvm-cli-...tar.gz -C ~/bin` is the whole laptop install.

## Host archive

`hvm-vX.Y.Z-linux-amd64.tar.gz` unpacks into one directory `hvm-vX.Y.Z/`:

```
hvm-vX.Y.Z/
  bin/hvmd
  bin/hvm
  bin/hvm-agent
  hvmd.service          contrib/hvmd.service, unchanged
  fetch-firecracker.sh  scripts/fetch-firecracker.sh, unchanged
  fetch-kernel.sh       scripts/fetch-kernel.sh, unchanged
  install.sh            scripts/install-release.sh, renamed
  skills/hvm/           SKILL.md and reference.md, amended after v0.3.1
  INSTALL.md            docs/INSTALL.md
```

Binaries are 0755, scripts 0755, the rest 0644; owner root in the tar
header so an unpack as root does not inherit a build user's uid.

## The release installer

`scripts/install-release.sh` (shipped as `install.sh`) runs from the
unpacked directory, which it locates from its own path, so it works from any
current directory. It is POSIX sh with `set -eu`, like the existing scripts.

Preflight, before changing anything. Each failure is one line to stderr
beginning `install: ` and exit 1; all failures are reported together, not
one at a time:

- running as root (`id -u` is 0): `install: run as root`
- `uname -m` is `x86_64`: `install: this archive is for x86_64, host is ARCH`
- `/dev/kvm` exists: `install: /dev/kvm not found; enable KVM`
- `systemctl` on PATH: `install: systemd is required`
- `docker` on PATH and `docker buildx version` succeeds:
  `install: docker with buildx is required`
- `nft`, `ip`, `mke2fs`, `tar`, `curl` on PATH: `install: missing: nft mke2fs`
  (one line listing all that are missing)

`iptables` is not required; hvmd uses it only where Docker's
`DOCKER-USER` chain exists.

Then, in order:

1. `install -m 0755 bin/hvmd bin/hvm-agent bin/hvm` into `/opt/hvm/bin`
   (created 0755 if missing), `hvm-agent` before the unit restarts, as
   `scripts/install.sh` does and for the same reason.
2. `ln -sf /opt/hvm/bin/hvm /usr/local/bin/hvm`.
3. `install -m 0644 hvmd.service /etc/systemd/system/hvmd.service`.
4. If `/opt/hvm/bin/firecracker` or `/opt/hvm/bin/jailer` is missing, run
   `./fetch-firecracker.sh`. If `/opt/hvm/vmlinux` is missing, run
   `./fetch-kernel.sh`. Otherwise print
   `install: keeping /opt/hvm/vmlinux; run ./fetch-kernel.sh to refresh`
   and likewise for Firecracker. An upgrade therefore never changes the
   kernel or Firecracker on its own.
5. `systemctl daemon-reload`, `systemctl enable hvmd`,
   `systemctl restart hvmd`.
6. Print `hvmd vX.Y.Z installed`, taking the version from
   `/opt/hvm/bin/hvmd --version`, so the line reports what was installed,
   not what the script thinks it shipped.

Running it again is an upgrade: binaries and unit are replaced, kernel and
Firecracker kept, hvmd restarted. Running workspaces are untouched, as
documented in the manual.

The source-build `scripts/install.sh` stays unchanged for development.

## `--version` flags

Neither binary can report its version without a daemon today: `hvmd` has no
such flag and `hvm version` asks hvmd. Both gain `--version`, which prints
`hvmd vX.Y.Z` or `hvm vX.Y.Z` to stdout and exits 0 before anything else is
parsed or opened. `hvm-agent` is left alone; it has no user. The release
installer and the packer's test use these; a laptop user with no context
configured gets a working `hvm --version` as a side effect.

## The packer

`scripts/release.sh [VERSION]` builds and packs everything into `dist/`
(added to `.gitignore`), from the repository root:

- `VERSION` defaults to `git describe --always --dirty`; the workflow passes
  the tag.
- Builds the five `hvm` binaries and `hvmd` and `hvm-agent` for linux/amd64
  with the flags above, into `dist/build/<os>-<arch>/`.
- Assembles the host directory `dist/hvm-VERSION/` as laid out above and
  packs it with `tar --owner=0 --group=0 --numeric-owner`; packs each client
  archive the same way.
- Writes `dist/SHA256SUMS` from the five archives, relative names only, and
  removes `dist/build/` and `dist/hvm-VERSION/`.
- Prints the five archive paths. Exit 1 on any failure; nothing partial is
  cleaned up, so a failed run can be inspected.

It uses only `go`, `tar`, `sha256sum` and POSIX sh, so it runs identically on
the GitHub runner and on a developer's machine.

## Workflows

`.github/workflows/ci.yml`: on push to `main` and on `pull_request`, one
job on `ubuntu-latest` with `actions/checkout` and `actions/setup-go`
reading the Go version from `go.mod`, running the three checks.

`.github/workflows/release.yml`: on `push` of tags `v*`, one job on
`ubuntu-latest` with `permissions: contents: write`. Steps: checkout with
full history (so `git describe` and the tag resolve), setup-go, the three
checks, `scripts/release.sh "$GITHUB_REF_NAME"`, then
`gh release create "$GITHUB_REF_NAME" dist/*.tar.gz dist/SHA256SUMS --title
"$GITHUB_REF_NAME" --notes "See INSTALL.md in the host archive."` with the
runner's `GITHUB_TOKEN`. `gh` is preinstalled on the runner; no third-party
actions beyond checkout and setup-go. A release that already exists makes
the step fail, which is the intended guard against re-pushing a tag.

## Documentation

`docs/INSTALL.md` gets a section "4a. Install from a release" before the
source build, which becomes "4b. Build and install from source": download
`hvm-vX.Y.Z-linux-amd64.tar.gz` from the repository's Releases page, verify
against `SHA256SUMS`, `scp` it to the server, `tar xzf`, `cd hvm-vX.Y.Z`,
`sudo ./install.sh`. Steps 2 and 3 (clone, fetch scripts) are marked as the
source path only, since the release installer fetches Firecracker and the
kernel itself. The laptop section lists the `hvm-cli` assets as the first
option and keeps the cross-build as the second. The upgrade section says to
unpack the new archive and run its installer. The README's install section
gains one sentence pointing at the Releases page and the manual.

## Testing

- `scripts/release_test.sh` (run by `go test` through a small
  `scripts/scripts_test.go` with `//go:build linux`, so it is part of
  `go test ./...`): runs `release.sh vtest` into a temp directory and
  asserts the five archive names and `SHA256SUMS` exist, `tar tzf` of the
  host archive matches the layout above exactly, each client archive holds
  exactly `hvm`, `sha256sum -c SHA256SUMS` passes, and the linux/amd64
  client `hvm --version` prints `hvm vtest`. The test skips under
  `-short`, since it cross-builds seven binaries (about 30 s cold, a few
  seconds cached).
- The installer's preflight is tested the same way with `PATH` narrowed and
  a fake `id`, asserting the exact messages, the combined report and the
  exit code, without running the install steps (a `--check` flag that stops
  after preflight, also useful by hand).
- The install steps are verified on this host from a locally packed archive:
  `hvm version` reports the version, the kernel-kept message appears on a
  second run, and `hvm create`/`start`/`ssh` on the ubuntu example work.
- The workflows are verified by pushing `v0.1.0` after Dmitry says so, and
  checking the release carries the six assets.

## Decisions and their costs

- Fetch rather than bundle the kernel and Firecracker (Dmitry's choice):
  smaller archive, server needs outbound HTTPS to GitHub and S3 at first
  install. The installer's keep-if-present rule removes the "moving kernel"
  problem for upgrades but not for first installs.
- A shell packer in CI rather than goreleaser: no new tool and a local dry
  run, at the cost of writing the matrix by hand.
- `gh release create` rather than a release action: one fewer third-party
  dependency; the notes are a fixed sentence rather than a changelog.
- `-s -w` strips the release binaries; source builds keep symbols. A panic
  trace still names functions and files.
