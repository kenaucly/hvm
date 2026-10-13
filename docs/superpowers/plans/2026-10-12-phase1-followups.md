# HVM phase 1 follow-ups

Findings deferred during the phase 1 review loop, plus the final reviewer's notes for phase 2. Phase 1 itself is complete: see `README.md` and the plan in `2026-10-12-phase1-boot-a-dockerfile.md`.

## Rulings made during execution

- Ruling 1: Task 5 creates the exported recorder in vmm/fcapi/fcapitest from the start (NewRecorder(t, status) / NewRecorderBody(t, status, body), fields Socket, methods Last(), At(i), Lines(); Line() = "METHOD /path", Body string) and Task 5 tests use it — avoids the Task 7 move. Why: same end state, no churn. Cost if wrong: none.
- Ruling 2: `ctx` in test snippets is `context.Background()` declared once per test package. Cost if wrong: none.
- Ruling 3: plan's int Resources fields mean an explicit `vcpus: 0` is indistinguishable from absent and takes the default; accepted as plan-mandated, revisit with pointer fields in phase 2 if it matters. Cost if wrong: a user typing 0 gets 2 silently. Minor (deferred): unknown-key error names the leaf key only (yaml.v3 message).
- Ruling 4: fix wave = issues 1, 2, 4, 5, 6, 10, 11 (plus doc lines from Task 6 triage). Issue 3 (separate VMM log writer) deferred to phase 2 as an API design item — why: shape decision belongs with hvmd's console streaming; cost if wrong: hvmd phase touches Start's signature. Issues 7, 8, 12-15 deferred to phase 2. Trailer rewrite (9) done by controller at finish via rebase, no content change.

## Deferred to phase 2 (final review, Fable 5.1)

- `vmm.Start` writes Firecracker's own log lines and the guest serial console to one writer. hvmd needs a separate log writer (or `--log-path`) before it streams consoles to clients. API shape decision, deferred deliberately.
- The stdin copier goroutine in `vmm.Start` stays blocked in `console.Read` after the VM exits and swallows one byte. hvmd must pass `nil`, an `*os.File` or a pty, or the API needs a way to end the copier.
- `Machine.Stop` returns nil whether the guest shut down or was SIGKILLed after grace; consider a sentinel so hvmd can log forced kills.
- `spec` name pattern allows a trailing hyphen (`demo-`), which is not a valid DNS label.
- `/etc/hosts` written by `storage.Finalize` lacks `::1 localhost`.
- `run.Exec` error format leaves a trailing `: ` when stderr is empty.
- Fake-jailer tests in `vmm` depend on `t.TempDir()` plus test name staying under the 108-byte Unix socket path limit; use a short `os.MkdirTemp` base if CI ever fails.
- `JailConfig.ChrootBase` is not validated (for example `/`).
- `scripts/fetch-firecracker.sh` does not verify the release checksum; do this before any host that is not a dev box.
- Orphaned Firecracker after `kill -9` of the spike must be killed by hand; hvmd owns VM processes as systemd units.
- `vmm.Machine` is built around being the jailer's parent (`cmd.Wait`). "VMs survive an hvmd restart" needs a constructor that adopts a running VM (pid or cgroup plus socket path) without a child process.
- Jail IDs should be hvmd-generated (`<uid>-<name>` or a ULID, under the jailer's 64-char limit).
- Record per-VM Firecracker version and kernel in the state store from day one.
- Decide `hvm-build/<name>:user` image retention when the image cache is designed.
- `spec.Load`: with int fields an explicit `vcpus: 0` takes the default; revisit with pointer fields if it matters. Multi-document YAML silently ignores later documents.

## Smaller deferred items by package

- Task 1: no accept-side boundary tests (31-char name, 32 vcpus, 256 MiB, 1024 GiB); rejection cases assert only Error not field; absolute-path branches of resolve untested; multi-document YAML silently ignores later docs.
- Task 2: stderr-tail test bound is loose (4096+100); Fake "first matching prefix" comment vs map order; Fake.Calls not goroutine-safe (doc it); stderr tail may split a UTF-8 rune; user-stage-failure test does not assert no provision dir; `<Tag>:user` image left in the daemon after build.
- Task 3: Finalize follows symlinked parent dirs (etc/, etc/systemd/network) so a hostile image could make root write outside rootDir — cheap Lstat hardening worth doing before merge; MakeExt4 should O_TRUNC an existing outPath so a stale image is actually sparse; ExtractTar lives in finalize.go (extract.go cleaner); no validation of zero-value Addr/Gateway/Hostname; Real test checks e2fsck only, not content.
- Task 4: no test for Setup failing partway or for an -I failure propagating; offset() doc says n<65536 but unenforced (unexported); EnsureNAT treats any `nft list` failure as table-missing (per spec).
- Task 5: Last() on empty recorder reports "no request -1"; Client has no CloseIdleConnections; unbounded io.ReadAll of responses; coverage gaps (WaitReady retry-then-200, ctx cancel mid-request, IsReadOnly true, JSON body without fault_message, DeadlineExceeded assertion); ctx shadowing in one test.
- Task 6: RemoveAll(Dir) has no guard against empty ID / empty FirecrackerBin collapsing Dir to the chroot base (worth a cheap reject before merge); partial PrepareJail failure leaves half-built Dir (self-healing, undocumented); hard-linked rootfs chown changes source owner (doc it); two tautological constant assertions; non-EXDEV link error path untested. Reviewer read the prompt's constraint summary rather than the brief file; the summary covered the brief fully.
- Task 7: fake-jailer tests depend on test name + TMPDIR length vs 108-byte unix socket limit (use a short MkdirTemp base); `within` helper may log after t.Fatalf on failure; typed-nil *os.File console gives the child no fd 0 (pre-existing). Note for Task 8: after VM exit the leftover copier swallows one keystroke.

## Verified facts worth keeping

- `security.capability` on `/usr/bin/ping` survives BuildKit tar export, `tar -x` and `mkfs.ext4 -d` (checked with `debugfs`), which answers the spec's open xattr question.
- The jailer with `--cgroup-version 2` and no `--cgroup` settings creates no cgroup of its own; Firecracker stays in the invoking session scope.
- Firecracker appends `pci=off root=/dev/vda rw` to the kernel command line itself, so those appear twice. Harmless.
- `mkfs.ext4 -d` accepts a tar archive directly from e2fsprogs 1.47.1 on, which could remove the root-only extraction step once `Finalize` no longer needs to edit the tree.

## Status on 2026-10-13

Resolved by phase 2a replacing the spike with hvmd: the single log writer, the stdin copier, the `Machine.Stop` sentinel, orphaned Firecracker processes, adopting a running VM, hvmd-generated jail IDs, recording the Firecracker version and kernel, the `RemoveJail` guard, the `Finalize` symlink hardening (`os.Root`), the stale ext4 image and the `run.Exec` trailing `: `.

Resolved in the hygiene commit after 2a: the name pattern no longer accepts a trailing hyphen, multi-document YAML is rejected, `/etc/hosts` has `::1 localhost`, `fetch-firecracker.sh` verifies the published SHA-256, the Firecracker API client bounds response bodies at 1 MiB and keeps no idle connections, and a failed `create` removes the `<tag>:user` image it may have built.

Still open, deliberately: `vcpus: 0` takes the default (int fields), `JailConfig.ChrootBase` is not validated, image retention for a successful workspace is decided by `Remove` only, and the per-package test-coverage minors.
