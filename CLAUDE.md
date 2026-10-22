# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

HVM boots a plain Dockerfile as a long-lived, jailed Firecracker microVM workspace on a shared multi-user Linux host. Three Go binaries from one module (`github.com/kenaucly/hvm`, Go 1.24, pure Go, no cgo): `hvmd` (root daemon under systemd), `hvm` (CLI, also cross-built for laptops) and `hvm-agent` (static, baked into every workspace image). The README is the user manual; `docs/SMOKE-CHECKS.md` is the numbered smoke-check list; `docs/INSTALL.md` is the install manual; `docs/ROADMAP.md` tracks phases; `skills/hvm/` is the Claude Code skill for agents that drive `hvm`, kept in step with the CLI. Never state the next phase from memory, read the roadmap.

## Commands

```sh
go build ./... && go vet ./... && test -z "$(gofmt -l .)"   # what CI runs first
go test -race ./...                       # full suite; runs without root, KVM or Docker (such tests skip)
go test -race -short ./...                # skips TestRelease, which cross-builds seven binaries
go test ./manager -run TestStart -v       # one test
go test ./scripts                         # the shell-script tests; add -count=1 to run them again unchanged
sh scripts/release.sh vtest               # pack a release into dist/ (DIST=... to redirect)
sudo scripts/install.sh                   # build from source and (re)start hvmd on this host
sudo scripts/fetch-firecracker.sh && sudo scripts/fetch-kernel.sh   # Firecracker v1.17.0 and the guest kernel
```

Tests that need root, `mkfs.ext4`, a pty, `setsid`, vsock or `bash` skip themselves with a message; `go test ./scripts` runs the shell tests through a Go harness; the tests stat the scripts, and `TestRelease` the sources it packs, so an edit invalidates the Go test cache, and `-count=1` is only for running them again unchanged, as when chasing a flake. `scripts/install-release.sh` (shipped in the release archive as `install.sh`) modifies `/opt`, `/etc` and systemd: only ever run it with `--check` in development.

End-to-end checks are the numbered smoke checks in `docs/SMOKE-CHECKS.md`, run on a KVM host with Docker after `sudo scripts/install.sh`; `hvm create -f examples/ubuntu/hvm.yaml` is the standard workspace. A release is cut by pushing a `v*` tag: `.github/workflows/release.yml` runs the checks, `scripts/release.sh` and `gh release create`.

## Architecture

**Request path.** `cmd/hvm` parses the command line and talks to hvmd over HTTP on a Unix socket through `client`; `api` holds the JSON types and paths both sides share. `daemon` is the HTTP server: it reads the caller's uid from `SO_PEERCRED`, so every request is authorised by uid and users see only their own workspaces (root may pass `?owner=`). `manager` is the orchestration core behind the routes; it owns a per-workspace try-lock, the per-user quotas and the session cap, and holds the workspace rows in `store` (SQLite, with numbered migrations).

**Create.** `buildctx` packs the Docker build context on the CLI and unpacks it in hvmd; `image` adds a provisioning layer to the user's Dockerfile (the agent, openssh-server listening on loopback only, the owner's key and the workspace's host key, the image's `USER` resolved to a name, the `profile.d` snippet that exports secrets to login shells) and builds with `docker buildx`; the family, debian or rhel, is detected from the image's `/etc/os-release` by `image.Detect` before the provisioning layer builds; `storage` turns the flattened image into an ext4 root disk and, when `hvm.yaml` has a `data` key, a `data.ext4` seeded from the image; `storage.Finalize` writes the guest's identity into `/etc` from `storage.IdentityFiles`, which the agent shares to write the same files at every start. Keys come from `internal/sshkey`. Secrets are resolved on the CLI by `secrets` from `hvm.yaml` and `hvm.secrets.yaml`, parsed by `spec`, and stored by hvmd in `store`; the secrets file never enters the build context.

**Start.** `vmm` lays out a jailer chroot per workspace and drives Firecracker through `vmm/fcapi`; `vmunit` runs each VM as a transient systemd unit outside hvmd's cgroup, which is why restarting hvmd leaves VMs running and `manager.Reconcile` re-adopts them at startup; `network` assigns `172.16.0.0/16` /30s, creates tap devices and the `ip hvm` nftables table that isolates guests from each other and from the host. `hvm start` returns once the guest agent answers over vsock and the guest's sshd accepts a connection, within one 30 s budget, and the hooks have run after it. `hvm suspend` (`manager.Suspend`) freezes the guest's data mount, pauses the VM, writes a full snapshot, kills the unit and keeps the files under `vms/<id>/snapshot/`, leaving the row `suspended`; `Start` on a suspended row takes the resume branch instead of a boot, loading the snapshot and thawing the guest before `Setup` and the sshd probe under the same budget, and `hvm stop` on one discards the snapshot. `hvm snapshot take` (`manager.TakeSnapshot`) copies a workspace's disks and host key through `internal/fscopy` to `snapshots/<id>/`, its spec and secrets to `store`, pausing a running VM behind a `Freeze` for the copy; `hvm clone` (`manager.Clone`) makes a stopped workspace from a snapshot and `hvm restore` (`manager.Restore`) replaces a stopped workspace's disks and host key pair with a snapshot's, neither booting anything.

**Guest sessions.** `agent/wire` is the frame protocol (protocol 8) between hvmd and `hvm-agent`; `guest` is hvmd's side of the vsock link; `agent` runs the sessions inside the guest: exec with or without a pty, stdin credits, `Connect` sessions that pipe bytes to a loopback port, `Setup`, which writes the workspace's identity, its hostname and DNS, into `/etc`, mounts the data disk and writes the workspace's secrets under `/run/hvm` at every start, a copy of each secret that has a `path` at that path, recording the copies it wrote in `/var/lib/hvm/paths` so a dropped one is removed at the next `Setup`, and `Freeze` and `Thaw`, which flush the guest's filesystems and freeze its data mount before a suspend and thaw it on resume, `Thaw` carrying the host's time so the agent steps the guest clock forward. `Start` runs the hooks of `hvm.yaml` after the sshd probe, with the workspace `running` and its lock held, through `guest.Exec`, an in-process exec client, streaming their output on the start route; `SetSecrets` runs `on_secrets` the same way after a delivery. `hvm exec` upgrades an HTTP connection to an exec session; `hvm ssh` runs the system `ssh` with `hvm dial-guest` as its `ProxyCommand`, which upgrades to a connect session to the guest's sshd on port 22. Pre-existing workspaces built by an older agent are refused at start; they are rebuilt with `hvm rebuild`.

**Remote contexts.** `contexts` stores named hosts in `~/.config/hvm/contexts.yaml`; `tunnel` reaches a remote hvmd by running `hvm dial-stdio` on the host over the system `ssh`, one ssh session per command. `hvm ssh` and `hvm forward` hand over to the system `ssh` themselves, with `hvm dial-guest` as the `ProxyCommand`, so through a context each opens its own ssh session to the host through `tunnel`, from that `ProxyCommand`. The CLI's `endpoint` resolution picks `--socket`, `--context`, their environment variables or the current context; an explicit flag beats the other's variable.

**Host commands.** `internal/run` is the single seam through which HVM executes host commands (`docker`, `nft`, `ip`, `systemctl`, `mkfs`, `tar`). Tests inject `run.Fake` with scripted outputs; `vmm/fcapi/fcapitest` fakes the Firecracker API and `guest/guesttest` fakes the agent's vsock socket, so `manager` tests exercise the whole start path without a VM.

## Conventions

- Error messages and log lines are lower-case, carry no parentheses and no em-dashes; the CLI prints them as `hvm: <message>` and exits 1 (2 for usage, 125 when the guest refuses or the connection is lost, 130 silently on interrupt). Prose in docs and comments has no em-dashes either.
- Shell scripts are POSIX sh with `set -eu`; GNU tar and coreutils are assumed on the host.
- Work is phased: a spec in `docs/superpowers/specs/`, a plan in `docs/superpowers/plans/`, then implementation on a branch off `main` and a fast-forward merge back. A behaviour that changes after a spec shipped is recorded in that spec as an `Amended in <phase>:` sentence rather than by rewriting it. The smoke checks in `docs/SMOKE-CHECKS.md`, the README's known limitations and `skills/hvm/` are updated in the same change as the behaviour; smoke checks are only ever appended, since the roadmap cites them by number.
- Guest images are Debian or RHEL family; the guest's address comes from the kernel command line, not a network manager; uids and gids 10000 to 26383 are reserved for VMs.
