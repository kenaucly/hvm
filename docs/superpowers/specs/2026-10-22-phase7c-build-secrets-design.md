# HVM phase 7c: build secrets and agent forwarding by default

2026-10-22. The third and last of the phases cut from the feedback of AI agents that drove `hvm` (7a: hooks and runtime extras, shipped in v0.4.0; 7b: `hvm apply`, shipped in v0.5.0). Builds on `2026-10-14-phase4b2-runtime-design.md` (secrets, their sources and the `spec` part of the create and rebuild upload), `2026-10-22-phase7b-apply-design.md` (the plan route, the context digest and its path through the store) and `2026-10-13-phase4a-interactive-shell-design.md` (`hvm ssh`, `sshArgs` and the `ssh-config` stanza). It records where it departs from the 4b-2 and 7a specs.

## Goal

A Dockerfile reads a secret during the build, through BuildKit's secret mount, without the value entering the image, the build cache, the context tarball or the Dockerfile, and `hvm apply` rebuilds when a secret the Dockerfile reads changes; and the ssh agent of the machine running `hvm` is available in the guest from `hvm ssh` without `-- -A`. Done when, on a KVM host with Docker: a Dockerfile with `RUN --mount=type=secret,id=GITHUB_TOKEN ...` builds through `hvm create` with the token the YAML declares and the flattened image holds no copy of its value; a mount of an optional secret that did not resolve leaves the step without the file, since BuildKit's mounts are `required=false` by default, and fails the build with `secret NAME: not found` when the mount says `required=true`; `hvm apply` after a value change plans `rebuild: build secret changed` and the rebuilt image sees the new value, while a change to a secret the Dockerfile does not read plans the `secrets` step alone; and `hvm ssh demo -- ssh-add -l` lists the laptop's keys while `hvm ssh demo -- -a ssh-add -l` does not.

## Decisions carried in

Decided during design on 2026-10-22:

- No new YAML key. Every secret `hvm.yaml` declares is available to the user's Dockerfile build under its name, because the Dockerfile has to opt in by name with `RUN --mount=type=secret,id=NAME`, and BuildKit copies an unmounted secret nowhere. One list, one resolver, `hvm secrets --check` unchanged.
- The values reach `docker buildx build` as `--secret id=NAME,src=FILE`, each file written for the build's duration under the build's root-only work directory, since the host command seam takes no environment and the env form would need one.
- Only the user's Dockerfile build gets the secrets; the provisioning build gets none.
- A build secret is also a runtime secret, stored and delivered as today. A build-only secret, kept out of the store and the guest, was left out: it would make `hvm apply` carry values on every run to detect a change.
- `hvm apply` plans a rebuild when a secret the Dockerfile mounts changed, not when any secret changed and not never: the CLI scans the Dockerfile for the mounted ids and digests those secrets' values, hvmd stores its own computation of the same digest beside the context digest, and a difference is the rebuild reason `build secret changed`.
- BuildKit keys a `RUN` step by its command and its inputs, not by a mounted secret's content; verified on buildx 0.13 with Docker 26, where a second build with another value reported the step `CACHED` and kept the old value, and where the cache, which is one per Docker daemon and so shared by every owner on the host, served the newest result for the key. A cached step produced with one owner's token would be served to another owner building the same Dockerfile, so a step that mounts a secret never runs from the cache: hvmd passes `--no-cache-filter=STAGE` for every named stage that mounts a secret, verified to rerun that stage while the stages before it stay `CACHED`, and `--no-cache` when a stage without a name mounts one. Amended in 7c: the per-stage filter shipped unsafe, since BuildKit serves a COPY --from of a rerun stage from the cache keyed by the step's definition, so a mount anywhere makes the whole user build run with --no-cache and the stage filter was removed from image.Build. The README shows the pattern: a named stage for the steps that need a secret, the rest cached as today. Amended in 7c: with the whole user build run with --no-cache, the README keeps the named stage so that the stage that handles the secret is left behind and only what it copies out reaches the image, and no longer says the rest stays cached.
- Agent forwarding is on by default everywhere `sshArgs` reaches: `hvm ssh`, `hvm forward`, where it is inert since `ssh -N` opens no session, and the stanza `hvm ssh-config` prints, so an editor session has the keys too. `hvm ssh NAME -- -a` turns it off for one session, since OpenSSH's `-a` beats an earlier or later `-o ForwardAgent=yes`, verified on OpenSSH 10.0, while a later `-o ForwardAgent=no` does not; an editor removes the line from the stanza. `hvm exec` and hooks still get no agent, as ruled in 7a.

Out of scope, deferred or discarded: ssh mounts in the build (`--mount=type=ssh`); a build-only secret; agent forwarding into `hvm exec` and hooks; a `--no-agent` flag, since `-- -a` does it; a cache for the steps that mount a secret; a Dockerfile lint, `hvm validate`, `hvm init` and presets; the 7b leftovers, a `delivered` flag for a retry of `hvm secrets` and the orphan `data.ext4`, which stay on the roadmap.

## Dockerfile scan and digest (`image`)

`image` imports nothing outside the standard library and `internal`, so the CLI shares these two functions with hvmd.

`SecretMounts(dockerfile []byte) Mounts`, `Mounts{IDs, Stages []string; Unnamed bool}`, reports the secrets the Dockerfile mounts: `IDs` sorted and unique, `Stages` the names, sorted and unique, of the stages with a mount that `FROM ... AS name` named, and `Unnamed` whether a stage without a name has one. It joins backslash continuations, skips comment lines, tracks the current stage at every `FROM`, and for every instruction whose keyword is `RUN`, case-insensitive, reads each `--mount=` flag before the command: a mount with `type=secret` contributes its `id=` value, or without one the base name of its `target=` or `dst=` value, as BuildKit defaults the id; a secret mount with neither is skipped, since BuildKit refuses it. Other mount types, `--mount` flags elsewhere, heredoc bodies and the command itself are not read. A quoted or escaped value is taken as written, which is what BuildKit's flag parser does. Amended in 7c: BuildKit strips one pair of matching quotes around a flag value, and names a secret by src or source as well as id, and a target by destination as well as target or dst; the scan does the same, and a secret mount whose id it cannot read still marks its stage.

`SecretsDigest(mounted []string, values map[string][]byte) string` returns `sha256:` and 64 hex digits over, for each name in `mounted` that has a value, in order, `<name>\x00<value>\n`, and the empty string when no mounted name has a value. The empty digest is what a row built before 7c holds, and what a Dockerfile without a mount gets, so neither plans a rebuild on its own.

## Build (`image`, `manager`)

`BuildRequest` gains `Secrets []BuildSecret`, `BuildSecret{Name string; Value []byte}`, `NoCacheStages []string` and `NoCache bool`. `Build` writes each secret to `<WorkDir>/secrets/<name>`, the directory 0700 and each file 0600, appends `--secret id=<name>,src=<file>` for each, in the request's order, then `--no-cache-filter=<stage>` for each stage in order, or `--no-cache` alone when set, to the user build only, and removes the directory before returning, on failure too. Amended in 7c: the per-stage filter shipped unsafe, since BuildKit serves a COPY --from of a rerun stage from the cache keyed by the step's definition, so `NoCacheStages` and the --no-cache-filter flag were removed from image.Build, which passes --no-cache when `NoCache` is set. The provisioning build is unchanged.

`m.build`, shared by `Create` and `Rebuild`, reads the extracted Dockerfile, computes `SecretMounts` and `SecretsDigest` over the spec's secrets, passes every secret, the mounts' `Stages` as `NoCacheStages` and their `Unnamed` as `NoCache`, and returns the digest with the context digest. Amended in 7c: the per-stage filter shipped unsafe, since BuildKit serves a COPY --from of a rerun stage from the cache keyed by the step's definition, so a mount anywhere makes the whole user build run with --no-cache, `NoCache` set when `Unnamed` is or `Stages` is non-empty. `Create` writes both after the commit in the spec update that carries the default user; the rebuild write-back carries both in its `SpecUpdate`. A build that fails stores neither.

## API (`api`), client (`client`), CLI (`cmd/hvm`) and store (`store`)

- `api.PlanRequest` gains `BuildSecretsDigest string` with the JSON tag `build_secrets_digest`. `api.Workspace` and `api.Snapshot` do not gain it; `hvm inspect` does not show it.
- `store`: migration 9 adds `build_secrets_digest TEXT NOT NULL DEFAULT ''` to `workspaces` and `snapshots`. `Workspace`, `Snapshot` and `SpecUpdate` gain `BuildSecretsDigest`; `Create` and the rebuild write-back set it, `TakeSnapshot` copies the source's, `Clone` and `Restore` copy the snapshot's into the workspace row, each beside `ContextDigest`.
- `cmd/hvm apply`: after resolving the secrets and before the plan request it reads the Dockerfile the spec names, under the context, and sets `BuildSecretsDigest` from `SecretMounts` and `SecretsDigest` over the resolved list; a Dockerfile it cannot read fails as `create` fails on it today. The plan's `rebuild: build secret changed` line prints as every other reason.
- `sshArgs` gains `-o ForwardAgent=yes` after `IdentityFile`, and `stanza` the line `ForwardAgent yes` in the same place, eight lines now; their doc comments list it.

## hvmd (`manager`)

`Plan` gains one rebuild reason, `build secret changed`, checked after `image unknown` and `build context changed` and before the data disk reasons, when the row's digest differs from the request's. A rebuild for any reason reruns every step that mounts a secret, so a changed value is picked up whatever the reason. The secrets step is planned as in 7b, so a YAML that declares secrets still plans `secrets: N declared` when no rebuild is planned.

`SetSecrets` is unchanged: it stores the new value, and the row keeps the digest of the values the image was built with, so a later `hvm apply` plans the rebuild.

## Error handling

| Where | Condition | Message |
| --- | --- | --- |
| hvmd | the Dockerfile mounts a secret that was not sent, as an optional one that did not resolve | the step runs without the file, since a mount is `required=false` by default, verified on buildx 0.13; with `required=true` the build fails as any build fails, `build user image: ...`, BuildKit's `secret NAME: not found` in the streamed log |
| hvmd | a secret file cannot be written | `write build secret NAME: <error>`, the build not started |
| CLI | `apply` cannot read the Dockerfile | the message `create` prints for a missing Dockerfile today, nothing sent |
| CLI | `hvm ssh` with no agent running | nothing; ssh forwards nothing and says nothing |

The 4b-2 spec's out-of-scope list gets an `Amended in 7c:` sentence for build-time secrets, and the 7a spec's sentence on agent forwarding one for the default.

## Security notes

- A value a Dockerfile mounts is readable by every `RUN` after the mount only through the mount, a tmpfs BuildKit removes after the step; nothing from it reaches a layer unless the Dockerfile copies it out, which the README warns against as it warns against `ARG`.
- The secret files under the work directory are root-only, exist for the build's duration and are removed on every return from `Build`; hvmd's store already holds the same values in plaintext, so this adds no exposure class.
- The build-secrets digest is a plain SHA-256 over the mounted names and values; it rests in the store beside the values themselves, and the plan route sends it from the CLI that resolved the values, so it reveals nothing the sender did not already have.
- A step that mounts a secret never runs from the cache, so no owner is served a step another owner's secret produced, and a workspace built with an old token is never served a cached step on the rebuild that rotates it; a Dockerfile that mounts no secret builds as today. BuildKit's cache would otherwise serve them, since a mounted secret's content is no part of its key.
- Forwarding by default means any process in the guest, including code an agent runs there, can sign with the keys of the machine running `hvm` while a session is open; the README's ssh section and known limitations say so, with `-- -a` as the way out. The agent socket is never written to the guest's disk.

## Testing

- `image`: `SecretMounts` on a Dockerfile with an `id=`, a `target=` only, a `dst=` only, a continuation line, a comment, a lower-case `run`, a cache mount, a mount with neither id nor target, and two mounts of one id, in that order sorted; `SecretsDigest` changes with a value, a name and the mounted set, ignores an unmounted secret and a mounted name without a value, and is `""` when nothing is mounted; `SecretMounts` reports the named stages with a mount, one without a name, and a mount in a stage that is only `FROM`ed by name; `Build` with a fake runner passes `--secret id=NAME,src=<WorkDir>/secrets/NAME` for each secret, `--no-cache-filter=STAGE` per stage and `--no-cache` when asked to the first build only, the files holding the values during the build and gone after it, after a failed build too, and fails with `write build secret` before any command when the directory cannot be made. Amended in 7c: with the stage filter removed from image.Build, the `Build` test keeps the --no-cache case and the case without cache flags.
- `store`: migration 9 on a schema 8 file; the digest round-trips through create, update, snapshot, clone and restore.
- `manager`: create and rebuild store the digest the Dockerfile and secrets give, a failed build leaves the old one, a Dockerfile with a mount in a named stage passes `--no-cache-filter` for it, one with a mount in an unnamed stage passes `--no-cache`, and one without a mount passes neither; `Plan` cases for `build secret changed` on its own, after `build context changed`, the empty digest on both sides, and a changed unmounted secret planning `secrets` alone. Amended in 7c: a mount in a named stage passes --no-cache and no --no-cache-filter, since the per-stage filter shipped unsafe, BuildKit serving a COPY --from of a rerun stage from the cache keyed by the step's definition, and a mount anywhere makes the whole user build run with --no-cache.
- `cmd/hvm`: `apply` sends the digest of the mounted secrets' values in the plan request and `""` for a Dockerfile without a mount, and prints the new reason; `sshArgs` and `stanza` carry the forwarding option in the right place, in the existing tests of their shape.
- Smoke checks 69 onwards, as the Goal lists them, and check 57 corrected in place to the new default, as check 30 was in 7a.

## Documentation

README: a "Build secrets" subsection under secrets with the Dockerfile mount, `required=true` for a secret the step cannot do without, the cache rule with the named-stage pattern and the warning against copying a value into a layer; the apply section's reason list gains `build secret changed`; the ssh section says the agent is forwarded by default and `-- -a` turns it off; the known limitations drop the `-- -A` sentence and gain the forwarding warning. `docs/SMOKE-CHECKS.md` appended from 69, check 57 corrected. `skills/hvm/SKILL.md`: the "Use the laptop's ssh keys" row becomes the default with `-- -a` to opt out, and a "Secret the Dockerfile needs" row; `reference.md` gains the mount line and the reason. `examples/ubuntu/Dockerfile.hvm` and `examples/almalinux/Dockerfile.hvm` show a commented mount. `CLAUDE.md`: the create paragraph says the user build gets the secrets as BuildKit secrets, and the remote-contexts paragraph that `hvm ssh` forwards the agent by default. `docs/ROADMAP.md`: 7c done, with the row and section.

## Execution

One plan, one branch `phase7c-build-secrets` off `main`, fast-forward merged. No tag until asked.
