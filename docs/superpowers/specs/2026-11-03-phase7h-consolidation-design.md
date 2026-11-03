# HVM phase 7h: consolidation after 7g

Date: 2026-11-03. Status: approved by Dmitry in conversation; the plan follows.

## Goal

Close what the 7a to 7g reviews parked and the small deferrals the roadmap
carries, before 7f opens new CLI surface. Three small features: an
environment and a working directory for hook commands, `hooks.env` and
`hooks.workdir`; a passphrase for an `ssh_key` secret, resolved and used
on the laptop; and an `hvm apply` secrets step that clears a workspace's
stored secrets when the YAML stops declaring any. One rule for the
`secrets_pending` flag that closes three 7d minors at once. And the fixes:
a `--drop-data` rebuild clearing `data_create_pending`, a refused delivery
recording the agent's protocol, a pointer for `SpecUpdate.AgentProtocol`,
the `hvmLineRE` tidy, tests that pin the Setup frame under its bound and
`storage.WriteFile`'s two edge cases, and the doc comments 7g left ragged.
The hook environment rides on a bump to protocol 11.

## Decisions carried in

- The hook environment goes over the wire in the exec request, not as a
  prefix on the command, at the price of protocol 11 and one rebuild of
  every workspace. The marker line keeps showing the command as the YAML
  wrote it, quoting stays the agent's problem, and the agent applies the
  same expansion and reserved names it applies to the workspace's `env`.
- `hooks.env` and `hooks.workdir` apply to every command of every hook and
  to nothing else; there is no per-hook form and `hvm exec` gains no flag.
  They live in the `hooks` JSON column, so no migration.
- The passphrase never leaves the laptop: the CLI decrypts the key and
  sends it unencrypted, as 7e requires, so hvmd, the store and the agent
  change nothing for it.
- `secrets_pending` means a delivery whose `on_secrets` has still to
  succeed. A start delivers the rows, so once its other hooks are done it
  runs `on_secrets` for a set flag and clears it. That replaces the second
  apply, the rebuild special case and the stopped-workspace wording the 7d
  review listed.
- The Setup frame's 2 MiB bound is unreachable by construction: secrets
  total 1 MiB, 1.4 MiB as base64 in JSON, the YAML's `env` at most 64
  entries of 4096 bytes, the image's `ENV` at most 64 KiB. A test pins the
  arithmetic in place of a check in hvmd, and the README limitation goes.
  Amended in 7h: the premise was wrong, since nothing bounds the number of
  secrets and JSON escaping can make a path or an env value up to six times
  its length, so hvmd measures the `Setup` as the wire encodes it before
  `hvm secrets`, `hvm create`, `hvm rebuild` or `hvm resize` stores secrets
  or environment and refuses one over the bound with
  `invalid request: secrets and environment do not fit the setup frame of 2 MiB`,
  create and rebuild after the build, the README limitation giving way to
  that error.
- Out, by choice: a per-user secrets file under `~/.config/hvm/secrets/`
  and `WORKDIR` for `hvm ssh`, both as the 7g spec left them; the
  Dockerfile's second read on `hvm apply`, which is the pack streaming the
  context.

## Hook environment and working directory (`api`, `spec`, `agent/wire`, `agent`, `manager`)

### The YAML keys

`hooks` gains `env`, a mapping from name to string, and `workdir`, a
string. `api.Hooks` gains `Env map[string]string` with tag
`json:"env,omitempty" yaml:"env"` and `Workdir string` with
`json:"workdir,omitempty" yaml:"workdir"`; `IsZero` counts them.
`spec.validateHooks` checks `hooks.env` with the rules of the top-level
`env`, `MaxEnvEntries`, `MaxEnvValue`, a shell variable name,
`EnvReservedNames` refused, each error as the top level's with the prefix
`hooks.env.NAME:` in place of `env.NAME:`, and `hooks.workdir` with
`CheckWorkdir`, the error prefixed `hooks.workdir:`. `hooksEqual` compares
them, so a change plans `resize: hooks` and `Resize` writes them with the
rest of the hooks. Snapshots, clone and restore carry them in `hooks`.

```yaml
hooks:
  workdir: ~/app
  env:
    POETRY_VIRTUALENVS_IN_PROJECT: "1"
    PATH: $HOME/.local/bin:$PATH
  on_data_create:
    - git clone git@github.com:acme/app .
    - poetry install
```

### Protocol 11

`wire.Protocol` becomes 11. `ExecRequest` gains `Env []string` with tag
`json:"env,omitempty"`, each entry `NAME=value`. `runHook` sends
`Dir: w.Hooks.Workdir` and `Env: envEntries(w.Hooks.Env)`, the entries in
name order as `Setup` sends the workspace's. `hvm exec` sends neither.
Every row's `agent_protocol` of 10 makes `hvm apply` plan
`rebuild: agent outdated`, as 7g's bump did.

### What the agent does

`ExecRunner.Start` resolves a leading `~/` in `req.Dir` against the
user's home, which serves `hvm exec --workdir ~/x` as well, and keeps the
rule that a `Dir` which is not a directory fails the command: the agent
refuses the exec before it runs, so the hook fails with `runHook`'s guest
error, `on_create 1/2: guest unreachable: <message>` wrapping `ErrGuest`,
the message the agent's `dir /x: stat /x: no such file or directory`, the pending
flag kept. The environment order becomes the base,
the entries of `/etc/hvm/env`, the exported secrets, the request's `Env`,
`HVM_HOOK`, then `TERM` under a pty. Each `Env` entry's value is expanded
as `MergeEnv` expands the YAML's, `$NAME` and `${NAME}` against the
environment built so far, the earlier request entries included, an unknown
name giving `""` and `~` kept; an entry without `=` or with a name that is
not a shell variable name is refused with `exec: bad env entry NAME`
before anything runs, as hvmd never sends one. A bare `argv[0]` is looked
up along the `PATH` that results, so `PATH: $HOME/.local/bin:$PATH` in
`hooks.env` finds a tool a hook installed. Amended in 7h: the refusal is
the agent's bare `bad env entry "X"`, as its `dir must be absolute: "x"`
is, without an `exec:` or `bad exec request:` prefix.

## Key passphrase (`spec`, `secrets`, `internal/sshkey`, `cmd/hvm`)

`spec.Source` gains `Passphrase *Source` with tag `yaml:"passphrase"`, a
source of the same four kinds, `value` allowed only in `hvm.secrets.yaml`
as for the secret itself. It is allowed on a secret flagged `ssh_key` and
refused elsewhere with `secrets[i].passphrase: needs ssh_key`; a nested
passphrase is refused with `secrets[i].passphrase: passphrase is not
allowed here`; its kinds are checked as the secret's are, with
`secrets[i].passphrase:` as the prefix. `kinds` ignores it. An override in
`hvm.secrets.yaml` replaces the declaration's source and passphrase
together; `CheckOverrides` applies the same rules to the override.

```yaml
# hvm.secrets.yaml
GIT_SSH_KEY:
  file: ~/.ssh/id_ed25519
  passphrase:
    env: ID_ED25519_PASS
```

`secrets.Resolve` resolves a passphrase as it resolves a value, under
`MaxValue`, and fails the secret on its error as `secret NAME:
passphrase: <error>`, an optional secret skipped as for its own source.
With both in hand it calls `sshkey.Decrypt(key, passphrase []byte,
comment string) ([]byte, error)`: when `ssh.ParseRawPrivateKey` already
accepts the key, it is returned as it is and the passphrase is unused;
otherwise `ssh.ParseRawPrivateKeyWithPassphrase` parses it, an
`x509.IncorrectPasswordError` giving `ErrWrongPassphrase`, `wrong
passphrase`, and any other error `ErrNotKey`; the key is re-encoded with
`ssh.MarshalPrivateKey` as an unencrypted OpenSSH key carrying `comment`,
the secret's name, which the in-guest keyring shows anyway. `Check` then
sees an unencrypted key and nothing downstream changes. `Report` resolves
the passphrase too: `Status` gains `Passphrase string`, the passphrase's
source string or `""`, and `Err` is the passphrase's resolve error
prefixed `passphrase: ` or `ErrWrongPassphrase`. `hvm secrets --check`
prints the SOURCE column as `file /home/me/.ssh/id_ed25519 + passphrase
env ID_ED25519_PASS` and the STATUS column `wrong passphrase` for the
mismatch, never a value. Amended in 7h: the re-encoding is deterministic,
the two random check values of the OpenSSH block replaced with the first
four bytes of the public key's sha256, so the same key and passphrase give
the same bytes, `hvm secrets` reports `unchanged` and `hvm apply` plans no
`build secret changed` for a mounted key; a passphrase read from a `file`
loses one trailing newline and an empty one is refused as
`passphrase: value is empty`.

## Empty secrets step (`manager`, `cmd/hvm`)

`Plan` adds the step `secrets` with reason `none declared, N stored`, N
the count of the workspace's stored rows, when no rebuild is planned,
`req.Spec.Secrets` is empty and N is not zero; the `N declared` reason is
unchanged. The CLI's secrets step sends the list it resolved, empty
included, so `SetSecrets` replaces the rows with none and a running
workspace's delivery carries no secrets: the agent removes the files under
`/run/hvm/secrets`, the recorded copies, the env file and the keys, as it
does for a dropped secret today, and `on_secrets` runs. `hvm secrets` by
hand with a YAML that declares none does the same, printing `secrets of
demo updated`; with nothing stored it prints `unchanged`. `hvm inspect`
then lists no secrets. Amended in 7h: with N zero the step is still
planned, as `none declared, delivery pending`, when the row's
`secrets_pending` flag is set, so a clear whose delivery or `on_secrets`
failed is retried by the next apply.

## The pending secrets flag (`manager`, `store`)

`Start`, after `runHooks` returns nil on a boot or a resume, runs
`on_secrets` through `runHook` when the row's `secrets_pending` is set and
clears the flag once every command exited 0; the marker lines follow the
other hooks' on the start route. A failed or interrupted `on_secrets` ends
the start as any hook does, `hvm: on_secrets 1/1 failed: exit status 1;
workspace is running`, the flag kept, so `hvm apply` or the next start
tries again; a `HookError` from it reads as a hook's does, without the
`; secrets delivered` suffix `SetSecrets` adds. `Rebuild` leaves the flag
as it was: the start after it delivers the rows and runs the hook once.
`SetSecrets` on a stopped or suspended workspace with the flag set keeps
printing `updated` for an equal set, now with a README sentence saying
the next start runs `on_secrets`. `SetSecrets` whose delivery fails with a
`*guest.ProtocolError` records the agent's protocol with
`SetAgentProtocol` before returning the delivery error, as a refused start
does, so the next plan gives `rebuild: agent outdated` without a stop and
a refused start first.

## Small fixes (`manager`, `store`, `image`, `storage`)

- `Rebuild` with `drop` writes `DataCreatePending` false in the same spec
  update that removes the disk, so `hvm inspect` never shows a pending
  data hook for a workspace without a data disk.
- `store.SpecUpdate.AgentProtocol` becomes `*int`: nil leaves the column,
  a pointer writes it, zero included. `Rebuild` writes `wire.Protocol`,
  `Restore` the snapshot's value, `Resize` and the rest nil.
- `hvmLineRE` captures `([^\r\n]*)`, `hvmLine` drops the `TrimRight` and
  reports no match when the capture is empty, so `hvm: ` with nothing
  after it falls back to the full text; a test pins the no-trailing-newline
  case the 6b reviewer asked for.
- `manager` gets `TestSetupFitsTheFrame`: a Setup built by `setupFromRows`
  from a row with 64 `env` entries of `MaxEnvValue` bytes under 64-byte
  names, `image_env` of `image.MaxImageEnv` bytes, a workdir of
  `MaxWorkdir` bytes, and secrets totalling `secrets.MaxTotal` bytes under
  `MaxSecretName` names with paths, encoded as the wire encodes it, is
  under `wire.MaxPayload`. The README's known limitation goes. Amended in
  7h: the test became a boundary test of `checkSetupFrame`, the check hvmd
  makes in `SetSecrets`, `Create`, `Rebuild` and `Resize`, as the
  amendment of "Decisions carried in" says.
- `storage.WriteFile` gets two tests: a stale `<rel>.tmp` is replaced and
  the file written; a directory at `rel` fails with the rename's error and
  leaves no `.tmp`. Its doc comment says both.
- The doc comments over 80 columns in the files 7g touched, `agent`,
  `image`, `manager`, `spec`, `store`, `storage`, are reflowed, and the
  ragged paragraphs in `manager` with them; no code changes in that task.

## Error handling

| Where | Condition | Behaviour |
|---|---|---|
| CLI, hvmd | `hooks.env` or `hooks.workdir` breaks the `env` or `workdir` rules | the top-level error with the `hooks.` prefix, exit 1, nothing sent |
| agent | a hook's `Dir` is not a directory | the exec is refused; the hook fails with the guest error carrying `dir X: <error>`, pending flag kept |
| agent | a request `Env` entry without `=` or with a bad name | refused as `exec: bad env entry NAME`; hvmd never sends one. Amended in 7h: the text is `bad env entry "X"` |
| CLI | `passphrase` on a secret without `ssh_key`, nested, or with two kinds | `secrets[i].passphrase: ...`, exit 1, nothing sent |
| CLI | the passphrase's source does not resolve | `secret NAME: passphrase: <error>`; an optional secret is skipped |
| CLI | wrong passphrase | `secret NAME: wrong passphrase`; `--check` shows it as the status |
| CLI | an unencrypted key with a passphrase given | accepted as it is |
| hvmd | a start's `on_secrets` for a pending set fails | the start fails as any hook failure, flag kept |
| hvmd | a delivery refused by an old agent | the protocol is recorded; the existing error text |

## Security notes

The passphrase is a secret in its own right: it is resolved on the laptop
only, used once to decrypt the key in memory, never written, logged,
reported by `--check` or sent to hvmd. The decrypted key travels as every
`ssh_key` secret does since 7e. `hooks.env` is not for secrets, as `env`
is not: `hvm inspect` shows it and a snapshot copies it; the README says
so.

## Testing

Unit tests, no root, KVM or Docker, all paths under `t.TempDir()`:

- `spec`: `hooks.env` and `hooks.workdir` acceptance and every refusal
  with the `hooks.` prefixes; `passphrase` accepted on an `ssh_key`
  secret in both files, refused without the flag, nested, with two kinds
  and with `value` in `hvm.yaml`; `CheckOverrides` on an override with a
  passphrase.
- `api`: `Hooks.IsZero` with only `Env` or only `Workdir`.
- `agent/wire`: `Protocol` 11, `ExecRequest.Env` round trip, omitted when
  empty.
- `agent`: the environment order with a file entry, a secret, a request
  entry and `HVM_HOOK` of one name; a request entry expanding `$PATH`
  from the file and `$A` from an earlier request entry; the bad-entry
  refusals; `~/` in `Dir` resolved, a missing `Dir` still an error.
- `internal/sshkey`: `Decrypt` on an encrypted ed25519 key with the right
  and the wrong passphrase, on an unencrypted key with a passphrase, on a
  token; the output parses with `ParsePrivate` and carries the comment.
- `secrets`: `Resolve` with a passphrase from `env` and from `file`, a
  wrong one, an unresolvable one on a required and on an optional secret;
  `Report`'s `Passphrase` and `Err`.
- `manager`, with `guesttest`: the exec request a hook sends with `Dir`
  and `Env` in name order; `Plan`'s `none declared, N stored` with rows,
  without rows and under a rebuild; `SetSecrets` with an empty list
  replacing rows and delivering an empty Setup; `on_secrets` run at a boot
  and at a resume for a set flag, cleared on success, kept on failure,
  not run when clear; a rebuild leaving the flag; the protocol recorded on
  a refused delivery; `drop` clearing `data_create_pending`;
  `TestSetupFitsTheFrame`; `AgentProtocol` nil in a resize's update.
- `store`: `UpdateSpec` with `AgentProtocol` nil and with a pointer to 0.
- `image`: the `hvmLine` cases: a capture with `\r`, an empty capture, a
  tail without a trailing newline.
- `storage`: the two `WriteFile` cases.
- `cmd/hvm`: `--check` output with a passphrase source and with `wrong
  passphrase`; the plan output with the new reason; `hvm inspect` printing
  `hooks.env` and `hooks.workdir`.

## Documentation

README: the Workspace files section lists `hooks.env` and
`hooks.workdir`; the Hooks section says what they do, the order of the
hook's environment, that `on_secrets` runs at a start for a pending set,
and that `updated` on a stopped workspace means the next start runs it;
the Secrets section documents `passphrase` with the example, the `--check`
column and the never-leaves-the-laptop rule; the Apply section's reason
list gains `none declared, N stored`; the known limitations lose the Setup
frame item and the passphrase item and gain that `hooks.env` is shown by
`hvm inspect`. CLAUDE.md's guest-session paragraph names protocol 11 and
the hook environment. `skills/hvm/SKILL.md` and `reference.md` follow: the
keys, the passphrase, the new reason, the new errors. The 7a spec gets
`Amended in 7h:` sentences on `hooks.env`, `hooks.workdir` and `on_secrets`
at a start; the 7b spec on the empty secrets step; the 7d spec on the
flag's rule, the recorded protocol and the pointer; the 7e spec on the
passphrase; the 7g spec on `--drop-data` and the frame bound. The roadmap
gets the 7h row before 7f and a section with the scope and what stays
deferred. Smoke checks are appended from 97: `hooks.workdir` and
`hooks.env` seen by a hook after `hvm apply` plans `resize: hooks`, a
missing `hooks.workdir` failing the hook with the flag kept, a passphrase
key through `--check` and a delivery with the key listed in the guest's
agent and a wrong passphrase refused, the empty secrets step clearing
`/run/hvm/secrets`, a failed `on_secrets` run again at the next start and
the flag cleared, `--drop-data` leaving `data_create_pending` false, and
`hvm inspect` showing `"agent_protocol": 11`.

## Execution

Branch `phase7h-consolidation` off `main` in the main checkout, one plan,
subagent-driven as 7a to 7g were; no tag until Dmitry asks.

## Out of scope

- A per-user secrets file under `~/.config/hvm/secrets/`; `WORKDIR` for
  `hvm ssh`; a per-hook `env` or `workdir`; an `--env` flag on `hvm exec`.
- A passphrase prompt, or a passphrase kept by hvmd.
- 7f: `hvm validate`, `hvm init`, presets, a Dockerfile lint, the laptop's
  agent relayed into `hvm exec` and hooks, one lock across every `hvm
  apply` step.
- The large deferrals: `hvm cp`, persisted paths, the Windows context
  client, the OpenAPI document, a cache for build steps that mount a
  secret, ssh mounts fed from the in-guest keyring.
