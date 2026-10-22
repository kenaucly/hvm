# HVM phase 6b: consolidation after provisioning families

2026-10-16. Closes the follow-ups the reviews and the smoke run of phase 6a parked, and takes the protocol bump that 6a deferred. Builds on `2026-10-16-phase6a-provisioning-families-design.md` (families, the address from the kernel command line, `wire.Identity` keeping two fields the agent no longer reads) and `2026-10-15-phase5b-labelled-snapshots-design.md` (the identity on the wire, the rebuild rule for an older agent).

## Goal

Every item the 6a reviews deferred is fixed with a test or closed in the roadmap with its reason, the wire carries nothing the agent ignores, and the two warts the smoke run noticed are gone. Done when, on a KVM host with Docker: build, vet and gofmt are clean and `go test -race ./...` passes; `hvm start` of `demo` and `alma` as 6a built them prints `hvm: agent: protocol 6 not supported; run hvm rebuild` and one `hvm rebuild -f` each makes them start; `hvm create` of an image with `USER 1001` and no such user ends with `hvm: build provisioning layer: default user "1001" does not exist in the image` as its last line; `/proc/cmdline` in a rebuilt guest names `pci=off`, `root=/dev/vda` and `rw` once each; and the README smoke checks pass, the new check 42 among them.

## Decisions carried in

Decided during design on 2026-10-16:

- **Protocol 7, now.** 6a parked dropping `Address` and `Gateway` from `wire.Identity` for the next bump that had a reason; the decision is that an honest wire type is reason enough while the only workspaces are the project's own. Every workspace built under 6a needs one `hvm rebuild`; its data disk is kept, as always.
- **The `hvm:` line wins over the tail.** A failed provisioning build names the `hvm:` line the stage printed, not the last 4 KiB of buildx output in which it is buried. The user's own stage is left alone: its failures are Docker's and the streamed log ends with Docker's `ERROR:` line.
- **The redundant kernel arguments go only if a boot proves them redundant.** Firecracker appends `root=/dev/vda rw` for the drive marked root and, it appears, `pci=off`; the spike decides which of ours to drop, and the observable command line stays the same either way.
- **Only polish otherwise.** No new feature, no new flag, nothing from the roadmap's "5: later" bucket.

Out of scope: egress policies, `devcontainer.json`, prebuilt bases, multi-host; the `curl-minimal` note in the alma example; new smoke checks beyond moving today's check 42 forward one protocol.

## Changes by package

### `agent/wire`, `Protocol = 7`

`Identity` is `{Hostname string; DNS []string}`. `Protocol` is 7; the doc comment on it lists 7 as "identity without address and gateway". Nothing else on the wire changes. Amended in 7a: protocol 8 adds a secret's path, owner and mode, the host's time in `Thaw` and the hook name in `ExecRequest`, so a workspace built under 6b is refused with `agent: protocol 7 not supported; run hvm rebuild`; see 2026-10-21-phase7a-hooks-and-runtime-extras-design.md.

### hvmd: `manager`, `guest`

`identityOf` in `manager/secrets.go` and any other `wire.Identity` literal fill `Hostname` and `DNS` only; the compiler finds them. The refusal of an older agent is the existing one with the new number: `agent: protocol 6 not supported; run hvm rebuild` at start, `guest unreachable: protocol 6 not supported; run hvm rebuild` from exec, ssh and forward into a guest left running across the upgrade, `freeze: protocol 6 not supported; run hvm rebuild` from suspend and snapshot take of one. A clone or restore of a 6a snapshot carries the old agent and meets the same start message, as the 5b spec documents.

### `image`: the provisioning stage's error

`DockerBuildx.Build` wraps a failed provisioning build as today, `build provisioning layer: <runner error>`, unless the runner error's text holds a line beginning `hvm: `, in which case the error reads `build provisioning layer: <that line without its hvm: prefix>` and still wraps the runner's error, so `errors.Is` and `errors.As` chains hold. The first such line is taken; the stage prints at most one before exiting. Amended in 6b: the line is the timestamped one buildx streamed, `#<step> <seconds> hvm: ...` in the log or `<seconds> hvm: ...` in the failure summary, since the Dockerfile's own `echo 'hvm: ...'` source is echoed without a timestamp in the step header and in the summary and would otherwise be taken first. The two lines the stage can print are `hvm: sshd_config lacks Include /etc/ssh/sshd_config.d` and `hvm: default user "<u>" does not exist in the image`, so the CLI ends with `hvm: build provisioning layer: sshd_config lacks Include /etc/ssh/sshd_config.d` or `hvm: build provisioning layer: default user "1001" does not exist in the image`. The user-image stage keeps `build user image: <runner error>`.

`Detect` returns a `Family` whose `IDs` is a copy, so a caller holding the result cannot change the package table.

### `vmm`: the command line

A spike on the host first: start `demo` with `BootArgs` rendering `console=ttyS0 reboot=k panic=1 selinux=0 ip=...` and read `/proc/cmdline`. If it shows `pci=off` and `root=/dev/vda rw` once each, both leave `BootArgs`; if it shows `root=/dev/vda rw` but no `pci=off`, only `root=/dev/vda rw` leaves and `pci=off` stays; if it shows neither, nothing changes and the roadmap records that Firecracker v1.17.0 does not add them, with the duplicate attributed to its root-drive handling for the record. `TestBootArgs` and the `TestStartHappyPath` boot-args assertion follow. The `Sprintf` is split so no line passes about 100 columns.

### Tests, no behaviour change

- `image/family_test.go`: `ID=ubuntu`, `ID_LIKE=rhel` detects debian; `ID=x`, `ID_LIKE="rhel debian"` detects rhel and `ID_LIKE="debian rhel"` detects debian; a caller appending to the returned `IDs` leaves a second `Detect` unchanged.
- `image/provision_test.go`: the bare `NotContains(df, "case")` becomes `case "` and `os-release`; `image/rhel_test.go` asserts the `ok` of its `strings.Cut`.
- `agent/identity_test.go`: `TestOSIdentifierRetriesOwedWork` is renamed `TestOSIdentifierSetsStaleKernelHostname`; the sethostname failure case asserts `Hostname()` still returns the old name after the failure, then, with the seam no longer failing, that a second `Apply` calls `sethostname` once more, rewrites no file, and `Hostname()` returns the new name.
- `manager/create_test.go`: `TestCreateUnsupportedImageIsInvalid` uses `require` on its first check and asserts `vms/` is empty; `TestCreateOSReleaseReadFailureRemovesImage` fails the `cat` and asserts `docker rmi hvm/1000/demo:user` ran and the row is gone; `TestCreateProvisioningFailureNamesHVMLine` fails the provisioning build with a tail holding `hvm: default user "1001" does not exist in the image` among buildx lines and asserts the error text.

## Error handling

- `build provisioning layer: default user "<u>" does not exist in the image` and `build provisioning layer: sshd_config lacks Include /etc/ssh/sshd_config.d`: a plain build failure, not `ErrInvalid`, as today; the CLI exits 1.
- `agent: protocol 6 not supported; run hvm rebuild`, `guest unreachable: protocol 6 not supported; run hvm rebuild`, `freeze: protocol 6 not supported; run hvm rebuild`: the existing texts with the new number.
- Nothing else changes.

## Security notes

None of the changes touches authorisation, the jail, the network policy or what the user's image can do; the `hvm:` line is read from the runner's error text that hvmd already produced, never executed.

## Testing

Unit tests as listed by package. On the host: the spike for the command line before the `vmm` change lands; then `sudo scripts/install.sh`, `hvm start demo` and `hvm start alma` refused with `protocol 6`, `GITHUB_TOKEN=x hvm rebuild -f examples/ubuntu/hvm.yaml` and `hvm rebuild -f examples/almalinux/hvm.yaml` then start; `cat /proc/cmdline` once each; a `USER 1001` create's last line; README smoke checks 1 to 50 with 35 skipped as before and 42 run. Amended in 6b: check 50, a 5b workspace starting without a rebuild, was removed as false under protocol 7, so the list runs 1 to 49.

## Documentation

- README: the known-limitations protocol entry says 7 is current and names `protocol 6` in its three messages; check 42 becomes "A workspace left from 6a: `hvm start` prints `hvm: agent: protocol 6 not supported; run hvm rebuild` and one `hvm rebuild -f hvm.yaml` makes it start"; check 15's last sentence names the new last line; "the 8 releases" becomes "the release 8 images" in README and INSTALL; the limitations family entry names the family list once.
- CLAUDE.md: protocol 7; the Create paragraph names family detection outside the list of what the layer adds.
- Roadmap: a row and a `### 6b: consolidation` section listing each item and its outcome, the spike's finding among them; the 6a section's "RHEL 8 is refused" sentence takes the release-8 wording; the deferred line in 6a is closed with "done in 6b".
- Amendments: the 6a spec, `Amended in 6b:` on the wire-protocol decision and on the command line; the 5b spec, `Amended in 6b:` on the identity's fields.

## Execution

A plan in `docs/superpowers/plans/`, branch `phase6b-consolidation` off `main`, fast-forwarded back. Order: the spike, then `vmm`; the provisioning error and the `image` tests; the agent and manager tests; the wire bump with hvmd and the agent in one commit; docs; the host checks.
