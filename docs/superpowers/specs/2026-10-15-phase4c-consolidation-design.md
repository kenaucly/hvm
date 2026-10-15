# HVM phase 4c: consolidation after the runtime

2026-10-15. Closes every follow-up the reviews of phases 3, 4a-1, 4a-2, release packaging, 4b-1 and 4b-2 parked, and two gaps found while triaging them, before phase 5 builds on durable workspaces. Builds on `2026-10-14-phase4b1-durable-disks-design.md` and `2026-10-14-phase4b2-runtime-design.md`; no new features, no wire protocol change: the agent stays at protocol 4, so a workspace built by v0.2.0 starts without a rebuild.

## Goal

Every parked item still open at `ea36ab6` is fixed with a test, written down as a known limitation, or closed in the roadmap's 4c section with its reason. Done when: build, vet and gofmt are clean, `go test -race ./...` and the script tests pass, and the em-dash grep is clean; `TestExecLostConnectionExits125` and `TestServeConnectCancelCloses` each pass 500 runs under `-race`; CI is green with no Node 20 annotation; and on the development host, after `sudo scripts/install.sh`, the README's smoke checks pass, the four new ones below included, with the v0.2.0 `demo` workspace starting unrebuilt.

## Decisions carried in

Decided during design on 2026-10-15:

- **Everything still open is in scope**, test polish and doc nits included; each lands in the task that already opens its file.
- **Start, Rebuild and Resize release or refuse a stuck workspace first.** Rebuild and Resize today only check that the row is `stopped`, so a workspace recorded stopped with last error `still active after kill` can have its disks rebuilt or grown while its Firecracker may still write them. All three call `releaseStuck` right after the state check, before any other check or side effect.
- **A rebuild with a data disk treats the new image's mount path as create does.** It runs the mount-path check against the new image and empties the mount directory in the new root disk, so a rebuilt root disk is the same as a created one: no hidden copy under the mount, nothing counted twice against `disk_gib`, and a bad mount path refused before any disk is made.
- **The agent's env file parser skips what it cannot parse.** A line root broke by hand in `/run/hvm/env` costs that one variable and a warning in the agent's journal, not every `hvm exec`.
- **`contexts.yaml` is read leniently and written strictly.** An unknown field is ignored with one warning, so an older hvm keeps working with a file a newer one wrote; a command that would rewrite such a file refuses, so the older hvm never drops the field. `hvm.yaml` stays strict: a typo there must fail.
- **The interrupt grace applies only where it helps.** The 250 ms wait after a lost stream exists for a Ctrl-C that also kills the ssh child; it applies through a remote context without a tty, and nowhere else.
- **`known_hosts` keeps its layout** and is rewritten under an `flock` rather than split into one file per alias.
- **CI stays on `ubuntu-latest`.** The suite does not depend on the distribution (root, KVM and Docker tests skip on CI), so pinning would only add a later chore.

Out of scope: everything in `docs/ROADMAP.md` phase 5; the N+1 queries of `hvm ls` (one host key read and one secrets query per row, ruled acceptable in 4b-2); 2 MiB frames of every type from both peers (ruled in 4b-2); the old image left untagged after a rebuild (a documented limitation).

## Changes by package

### `manager`

**Stuck gate.** `Start`, `Rebuild` and `Resize` call `releaseStuck(ctx, w)` immediately after `w.State != store.StateStopped` is checked and before anything else; Start's host-key check moves after it. A unit still active fails with `ErrStuck` wrapped as `start: `, `rebuild: ` or `resize: ` and touches nothing; a unit gone is cleaned up, its last error cleared, and the action goes on with the returned row. `Start`'s doc comment and the 4b-1 spec's Start paragraph gain the order (`Amended in 4c:`).

**Rebuild and the mount path.** When the workspace has a data disk, `build` runs `storage.PrepareSeed(root, work/seed, w.DataMount, owner)` whether or not it seeds. With seeding the result feeds `makeDataDisk` as today; without, `work/seed` is removed. Either way the new root disk's mount directory is empty, and a mount path that is a symlink or a file in the new image fails with `ErrInvalid`, `data mount /home is not a directory in the image`, before `mkfs.ext4` runs. The 4b-1 spec's rebuild paragraph gains the sentence (`Amended in 4c:`).

**The user lookup.** `storage.LookupUser` runs only when the mount path is absent from the image and a data disk is seeded, the one case that needs an owner for an empty disk; a rebuild that keeps its data disk discards the seed, so its owner is a constant and a default user missing from the new image's passwd does not fail it; `PrepareSeed` takes a func returning the owner instead of a string so the lookup happens there. A default user missing from passwd wraps `ErrInvalid` (400), not a bare error (500).

**Rebuild preflights the data file.** Before the build, when the workspace keeps its data disk, Rebuild stats `data.ext4` and refuses a requested `size_gib` below the file's size with `ErrInvalid`, `data.ext4 is 20 GiB on disk; refusing to shrink it to 15 GiB; set size_gib to at least 20` (Grow's message and the remedy), so a row lagging the file after an interrupted resize can no longer commit a new root disk and then fail. A missing `data.ext4` keeps today's repair path (seed again).

**Quota re-check.** The row is the reservation, so the check and the `UpdateSpec` that writes it must not be split by another reservation. Rebuild calls `checkQuota` a second time after the build and before `commit`, under `createMu` held through `UpdateSpec`; a create or another rebuild that grew the owner's total meanwhile is caught, and nothing is committed. Rebuild's first check stays where it is, so a request plainly over quota fails before the build. Resize has no build to wait for, so its single check moves under `createMu` before the first Grow, held through `UpdateSpec`, and nothing is grown past the quota. The lock is never held across a build; it is held across the commit's renames and the `e2fsck -f` and `resize2fs` of each data or root disk grown, which can take minutes for a large disk, and every create's quota check, any user's, waits for them. Rebuild's first check runs before the build outside the lock, its second under it. The README keeps this as a known limitation, and the roadmap's 4c section records the follow-up: reserve the new sizes with `UpdateSpec` under the lock, grow outside it, and restore the old sizes under the lock if a grow fails. Amended in the 4c follow-up: Rebuild holds `createMu` through its second check, `commit` and `UpdateSpec`, and Resize through its check and `UpdateSpec`; both grow outside it, and a failed grow writes back, under the lock, a spec matching what is on disk, a root disk grown before the failure keeping its new size. Whether a disk must grow is read from its filesystem's superblock, not from the row, so a resize cut off after the reserving `UpdateSpec` is completed by running it again. A disk file larger than the request, as a failed or cut-off grow leaves it, is refused by Resize as by Rebuild: `ErrInvalid` with the remedy, `set size_gib to at least N` or `set disk_gib to at least N`.

**A missing data disk.** Resize and Start stat `data.ext4` when the row has a data disk and fail with `ErrState` wrapped as `wrong workspace state: data disk is missing; run hvm rebuild` instead of a raw `stat` or `prepare jail: place data disk in jail:` error.

**Commit.** A `commit` that fails part-way removes `<dir>/build` before returning, so the next build does not find a stale tree. The doc comment above Rebuild's `WithoutCancel` drops the claim about never leaving the new disks with the old row, which the preflight now covers for the one case that could.

**Secrets delivery.** `SetSecrets` wraps a delivery failure in `deliveryError` only when it came from the guest (a dial, protocol or `SetupError`). The Setup request is built from the rows just written rather than read back from the store, so delivery fails only on the guest. A guest whose `Hello` fails with `guest.ErrProtocol` gives `secrets stored; the guest agent is too old to take them; stop the workspace and run hvm rebuild` (502), since the "next start" of today's message is refused for such a workspace. Rebuild's doc comment says that `UpdateSpec` and `ReplaceSecrets` are not one transaction and a rerun repairs a failure between them.

**Tidy.** One `applyUpdate(w store.Workspace, u store.SpecUpdate) store.Workspace` replaces the duplicated five-field copy in `resize.go` and `rebuild.go`. Long doc comment lines in `start.go` and `rebuild.go` are reflowed.

### `storage`

`PrepareSeed`'s doc says `seedDir` must not exist, and it uses `os.Mkdir` for the absent case, so a non-empty leftover fails instead of being seeded from. Grow's `e2fsck` error drops its own `e2fsck <path>:` prefix, since `run` already names the command. `RootOptions` becomes an unexported value behind a `RootExt4Options()` function so no caller can change it.

### `spec`

`/var/run` and `/var/lock` join the exact paths a data disk cannot be mounted on: both are symlinks to `/run` on Debian and Ubuntu, so a mount there lands on the tmpfs the agent needs. They are matched as exact paths and prefixes like the others; `/var`, `/var/lib/docker` and every other `/var` path stay allowed. `knownKeys` replaces the inline unknown-key loops of `resources` and `data`. A missing `HOME` while expanding `~` is joined with the other validation errors instead of returned alone. `spec/secrets.go` uses `slices.Sort` and drops `sort`. `CheckSecretName(i int, name string) error` and `MaxSecretName = 64` are exported, and `secrets.Check` calls them instead of restating the rules.

### `secrets`

`file` and `command` sources read through `io.LimitReader` of `MaxValue+1` bytes, so an oversized source fails `Check`'s per-value limit without being read whole. The total-size message rounds up to one decimal, so a total just over the limit never prints `1.0 MiB in all is over the 1 MiB limit`.

### `agent`

**Env file.** `ParseEnvFile(r io.Reader) (vars []string, bad []int, err error)`: an entry it cannot parse is skipped from its line to the next line starting with `export `, and its line number is appended to `bad`; an unterminated value ends the parse, keeping the entries before it. `err` is only a read error or a file over 2 MiB (read through a `LimitReader` of 2 MiB plus one byte). `readEnvFile` logs `slog.Warn("env file", "path", path, "line", n)` once per bad line and injects the rest.

**Secrets writer.** With an empty set, `WriteSecrets` neither creates nor chowns `/run/hvm/secrets` but still sweeps it when an earlier set in the same boot left files there. Its doc comment says a failure partway leaves a mixed set until the next Setup.

**Setup.** Before mounting, each mount is checked: the path absolute, clean and not `/`, the label matching `[A-Za-z0-9_-]{1,16}`; a bad one is answered with an `Error` frame `bad setup request: ...`. `Serve` with a nil `Mounter` answers a Setup with mounts by `Error` `no mounter` instead of panicking.

**Mount detection.** `mountedFrom` counts a mountinfo line only when its root field (the fourth) is `/`, so a bind mount of a subdirectory at the path is not taken for the data disk.

**Tidy.** `readInput` takes the encoder as a parameter instead of reaching into `in.enc`. `replaceFile`'s doc comment is reflowed. The `killDelay` and `terminate` docs say a pty session gets SIGHUP where they say SIGTERM. The Credit write that can stall while the host does not read stays as documented in 4a-1 (shutdown bounds it).

### `cmd/hvm-agent`

At shutdown a session ending with `context.Canceled` or a closed connection is logged at debug, not one warning per open session.

### `image`

`userName` accepts getent's first field only when it matches `[A-Za-z_][A-Za-z0-9._-]*\$?` and is at most 32 bytes; otherwise it keeps the numeric uid, which the provisioning stage's own getent check then judges.

### `buildctx` and the secrets file

`Pack(contextDir string, w io.Writer, exclude []string)` takes the paths to keep out as given (any spelling) and compares each walked regular file with them by `os.SameFile` instead of by relative path. A secrets file spelled in another case on a case-insensitive filesystem, or hard-linked into the context, is therefore never packed, whatever `.dockerignore` says. A path in `exclude` that does not exist is skipped.

### `contexts`

`Load` decodes strictly first; on an unknown-field error it decodes again leniently and records the unknown field names in the store, as sorted dotted paths (`theme`, `contexts.box.color`). Reading commands, every command that picks an endpoint and `hvm context ls`, print one line, `hvm: contexts file PATH: ignoring unknown fields: contexts.box.color, theme`, to stderr and go on; `hvm dial-guest` does not, since as ssh's ProxyCommand it runs on every `hvm ssh`, `hvm forward` and `ssh <alias>` and would repeat the line on each connection. `Save` (behind `Add`, `Remove` and `Use`) on a store that recorded unknown fields refuses with `contexts file PATH: fields this hvm does not know: contexts.box.color, theme; upgrade hvm to change contexts`, so `hvm context add`, `use` and `rm` from an older hvm never drop them. A typo in a context entry therefore loads with the warning instead of failing.

### `internal/shellquote`

`Quote` also writes each backslash as `'\\'` (close, escaped backslash, reopen), which both a POSIX shell and fish read as one backslash. The remote socket path in the tunnel command and the paths in `ProxyCommand` use it, so a fish login shell and a backslash in a path no longer break either.

### `cmd/hvm`

**ssh options.** Every path written into an ssh option (`ProxyCommand`, `IdentityFile`, `UserKnownHostsFile`) has `%` doubled, since ssh expands `%` tokens there, and `IdentityFile` and `UserKnownHostsFile` are double-quoted when they contain a space, since ssh splits those on whitespace. `hvm ssh` and `hvm forward` pass the key as `-o IdentityFile=PATH` instead of `-i PATH`, since OpenSSH checks a `-i` value verbatim yet still expands `%` tokens in it, so no escape fits it. `hvm ssh`, `hvm forward` and `hvm ssh-config` share one helper.

**known_hosts.** `writeKnownHost` takes an exclusive `flock` on `known_hosts.lock` in the same directory around its read, rewrite and rename, so two `hvm ssh` started together keep both entries. The layout under `~/.config/hvm/ssh` is unchanged; the lock file is left in place.

**Endpoint.** A relative `--socket` or `$HVM_SOCKET` is made absolute in endpoint resolution, so the `ProxyCommand` that `hvm ssh` and `ssh-config` pin works from any directory.

**Interrupt grace.** `interrupted(ctx)` waits `interruptGrace` only when the endpoint is remote and the session has no tty; otherwise it reports only whether ctx is already cancelled. Local `hvm logs -f` reports a connect error at once, and `hvm exec -t`, whose Ctrl-C reaches the guest as a byte, stops paying 250 ms.

**forward.** `parseForwardSpec` accepts each port as digits only before `Atoi`, so `+8080` and `08080` fail with the existing `bad forward spec` message. `forwardOption` drops its unused `reverse` parameter.

**resize.** `hvm resize` gets its own flag set without `--secrets`, so passing it is a usage error (exit 2), and it never reads `hvm.secrets.yaml`. It builds the CreateSpec without resolving the build context or Dockerfile it does not send, so a missing Dockerfile no longer fails a resize. `TestResizeIgnoresSecrets` becomes a test of the usage error.

**Tidy.** `os.Getuid` becomes a package variable so the OWNER column test is meaningful as root. Over-long doc lines are reflowed.

### `daemon` and `store`

No behaviour change. Tests: an over-limit body on the secrets route answers 400; the delivery-error test builds the bare message; exact messages are pinned with `Equal` where `Contains` stood. `store`'s doc on `Secret` says an empty value reads back nil, so callers compare `len(Value)`.

### `scripts` and CI

`release.sh` checks that `go.mod`'s module line is `module github.com/kenaucly/hvm`, not only that the file exists. `TestRelease` stats the Go sources, `go.mod`, `go.sum`, `contrib/hvmd.service` and `docs/INSTALL.md` so the local test cache sees changes to them. Both workflows move to `actions/checkout@v5` and `actions/setup-go@v6`.

### Docs

README: `###` headings for port forwarding and secrets; the env file's reader stated exactly ("root or a member of the env file's group"); the host section's image bullet with the profile snippet as its own clause; the env file's skip-and-warn behaviour and the contexts warning in the user text; over-long lines and the `vms/<id>` bullet reflowed; the four new smoke checks. Specs: `Amended in 4c:` sentences in the 4b-1 spec (stuck gate order, rebuild mount path, data file preflight, quota re-check, missing data disk message, `/var/run` and `/var/lock`, Grow's `e2fsck` error), the 4b-2 spec (delivery to an old agent, env file parsing, resize without `--secrets`) and the 4a spec (escaped ssh options, `IdentityFile` for `-i`, `known_hosts` lock, absolute socket); the 4b-1 error row names `hvm ssh-config` and `hvm forward`; the 4b-2 error table notes once that `Load` and `LoadSecrets` rows carry the path; backticks on `hvm exec --user nobody`. INSTALL lines reflowed. CLAUDE.md: `hvm ssh` and `hvm forward` each open their own ssh session to the host through `tunnel`; the script tests stat the scripts, so edits invalidate the test cache, and `-count=1` is for repeated runs. ROADMAP: a 4c row and section, with the items closed without a change and why.

## Error handling

| Case | Result |
| --- | --- |
| Rebuild, Resize or Start on a stuck workspace whose unit is active | `<action>: <unit>: unit still active after kill`, nothing touched |
| The same once the unit is gone | jail and tap released, last error cleared, action goes on |
| Rebuild, new image's mount path is a symlink or a file | 400 `invalid request: data mount /home is not a directory in the image`, before mkfs |
| Rebuild asks for a data size below `data.ext4` on disk | 400 `invalid request: data.ext4 is 20 GiB on disk; refusing to shrink it to 15 GiB; set size_gib to at least 20`, before the build |
| Rebuild or Resize, quota taken by another workspace during the build | 403 `quota exceeded: ...`, row and disks unchanged |
| Create, or rebuild that seeds a data disk, default user missing and mount path absent | 400 `invalid request: default user "dev" not found in the image` |
| Resize or Start, row has a data disk, `data.ext4` missing | 409 `wrong workspace state: data disk is missing; run hvm rebuild` |
| `hvm secrets` on a running protocol 3 workspace | 502 `secrets stored; the guest agent is too old to take them; stop the workspace and run hvm rebuild` |
| `hvm secrets`, store error before delivery | 500 with that error when writing the rows fails; the request is then built from the rows just written, so delivery fails only on the guest |
| `/run/hvm/env` has a broken line | exec gets the other variables; agent journal `env file path=/run/hvm/env line=N` |
| Setup with a bad label or path | `Error` frame `bad setup request: ...` |
| `contexts.yaml` with unknown fields, reading command | stderr `hvm: contexts file PATH: ignoring unknown fields: a, b`, except from `hvm dial-guest`; command runs |
| The same, `hvm context add`, `use` or `rm` | exit 1 `hvm: contexts file PATH: fields this hvm does not know: a, b; upgrade hvm to change contexts` |
| `hvm forward demo +8080` | exit 1 `hvm: bad forward spec "+8080"; want PORT or LOCAL:REMOTE` |
| `hvm resize --secrets f` | exit 2, usage |

## Testing

All without root, KVM or Docker, with `-race`:

- `manager`: for each of Start, Rebuild and Resize, a stuck row with an active unit (`run.Fake` answering `ActiveState=active`) returns `ErrStuck` with no build, no Grow and no `SetState`; with the unit gone the action completes and the last error is cleared; Start on a stuck keyless workspace reports the stuck unit, not the host key. Rebuild with a symlinked mount path in the new image returns `ErrInvalid` before `mkfs.ext4`; a rebuild that does not seed leaves the new root's mount directory empty; a requested data size below the file's size fails before `buildx` runs; a quota taken during the build (a create racing the build in the fake) fails the second check and leaves the row. A missing user with an absent mount path is `ErrInvalid`; with a present one no lookup runs. Resize and Start with `data.ext4` removed give the rebuild hint. Delivery to a fake guest answering protocol 3 gives the old-agent message; the delivered Setup is the one `setupFromRows` builds from the rows just written. A commit failing at the second rename leaves no `build/`. Resize name mismatch and busy; a Grow failure after commit in Rebuild; a late build failure after the `:user` retag keeps the old image. `seqRunner.onRun` documented as not calling back.
- `storage`: setgid and sticky bits restored on the seeded mount point; a leftover `seedDir` fails; Grow's e2fsck error names the command once.
- `spec`: `/var/run`, `/var/run/x`, `/var/lock` refused, `/var/lib/docker` and `/usrx` accepted; `size_gib: -1`; `mount: ""` takes `/home`; missing `HOME` joined with another error; two undeclared secret names sorted.
- `secrets`: a `file` source over the limit fails without reading past `MaxValue+1`; the total rounds up; the stdin test checks `/proc/self/fd/0` is `/dev/null`.
- `agent`: `ParseEnvFile` with a broken line between two good ones returns both good ones and the broken line's number, a multi-line value before it numbered correctly, an unterminated value ends the parse; a 2 MiB plus one byte file fails; an empty set sweeps an earlier set's files without creating the directory; a bad label, a relative path and `/` are refused; nil `Mounter` answers `no mounter`; a mountinfo line with root `/sub` is not a match; the real label scan against a fake `/sys/block` and `/dev` tree; `secret NAME: write:` with no temporary file left; the real `(*os.File).Chown` default (root only, skipped otherwise); pty tests kill their children in `t.Cleanup`; `needPty` opens a real pair; `TestStatfsTmpfs` skips unless `/dev/shm` is a tmpfs.
- `cmd/hvm-agent`: shutdown with two open sessions logs no warning.
- `image`: getent output `x y:...`, `../a:...` and a 33-byte name keep the uid; `dev:x:1000:...` gives `dev`.
- `buildctx`: an exclude path hard-linked into the context is not packed; an exclude that does not exist is ignored.
- `contexts`: an unknown field loads with the names recorded; `Save` refuses then; a known-only file saves.
- `internal/shellquote`: `a\b` and `a\` round-trip through `sh -c` (and `fish -c` when installed, else skip).
- `cmd/hvm`: `%` and a space in the config dir and the socket path give `%%` and quoted options in `hvm ssh` args and `ssh-config`; a relative `--socket` is pinned absolute; two goroutines writing different aliases keep both lines; `forward` refuses `+8080` and `08080`, and `5432:15432` pins the `-R` stderr line; `resize --secrets` exits 2; `resize` with the Dockerfile removed succeeds; MakeRaw failing exits 1 with `hvm: terminal raw mode: ...`; a rebuild hitting a 4xx exits 1; the OWNER column with `getuid` faked to 1000; local `logs -f` connect errors arrive without the grace; the secrets flag test split into subtests and `resolvedSecrets` made a func.
- `client`: Credit after a non-nil stdin hit EOF; cancel while `sendStdin` waits for credit; `writeBuildBody`'s doc comment reflowed.
- `daemon`: an over-limit secrets body is 400; exact messages with `Equal`.
- `store`: `UpdateSpec` leaves name, state, idx and image tag untouched; `TestSecretsRoundTrip` split into subtests.
- `vmm`: the data disk copy fallback when the link fails; a missing data path gives `place data disk in jail:`; the no-data-disk assertion on a fresh chroot base. Amended in 5a: the disks are only ever hard-linked into the jail and a jail on another filesystem is refused at start, so the copy fallback test became the refusal tests.
- Flakes: `TestExecLostConnectionExits125`'s stub reads to `StdinEOF` before closing, so Linux never resets the socket with unread data; `expectEOF` in `agent/connect_test.go` treats `io.ErrClosedPipe` from `SetReadDeadline` as the end it waits for. Each passes `-count=500 -race`.
- `scripts`: the module-line guard refuses a `go.mod` naming another module.

Manual, on the development host after `sudo scripts/install.sh`: the README's smoke checks, the v0.2.0 `demo` starting without a rebuild, and four new checks:

1. `hvm rebuild` of a data-disk workspace from a Dockerfile that makes `/home` a symlink fails with `data mount /home is not a directory in the image`, the workspace's disks keep their modification times, and it still starts.
2. After `hvm rebuild` of a data-disk workspace, `umount /home` in the guest shows an empty `/home`.
3. As root in the guest, append `garbage` to `/run/hvm/env`; `hvm exec demo -- printenv GITHUB_TOKEN` still prints the value, and `journalctl -u hvm-agent` shows `env file` with the line number.
4. `hvm ssh a -- true & hvm ssh b -- true; wait` with two workspaces both succeed, and `~/.config/hvm/ssh/known_hosts` holds both host keys.
