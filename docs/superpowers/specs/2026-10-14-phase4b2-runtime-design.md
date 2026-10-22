# HVM phase 4b-2: runtime

2026-10-14. The second half of phase 4b of `docs/ROADMAP.md`: port forwarding and runtime secrets. Builds on `2026-10-14-phase4b1-durable-disks-design.md` (`Setup` at every start, `hvm rebuild` as the way a new agent reaches an existing workspace, protocol 3), `2026-10-13-phase4a-interactive-shell-design.md` (`hvm ssh` through a `ProxyCommand`, the default login user, the guest sshd drop-in) and `2026-10-13-phase3-remote-contexts-design.md` (one ssh session per CLI command). It records where it departs from `2026-10-12-hvm-architecture.md`.

## Goal

Working in a workspace daily is pleasant. Done when, on a KVM host with Docker: `hvm forward demo 8080:3000` opens a service running in the guest in the laptop's browser and `hvm forward -R demo 5432` lets the guest reach a database on the laptop; a workspace whose `hvm.yaml` declares `GITHUB_TOKEN` and `npmrc` boots with the token exported in every login shell and `hvm exec`, and the file under `/run/hvm/secrets/npmrc`, after `hvm start` from any machine, after a host reboot, and with nothing of either on the root disk; `hvm secrets -f hvm.yaml` replaces a rotated token in a running workspace without a restart; and a workspace built under 4b-1 starts again after one `hvm rebuild`.

## Decisions carried in

Decided during design on 2026-10-14:

- **Port forwarding rides ssh, not the agent.** `hvm ssh demo -- -N -L 12222:127.0.0.1:22 -R 12223:127.0.0.1:22` already forwards both ways with no new code: the guest sshd drop-in leaves TCP forwarding allowed, and the reverse direction rides the ssh connection, so the nftables rule that stops guests reaching the host does not apply. 4b-2 adds a thin `hvm forward` over it and documents it. The roadmap's yamux note is moot: a forward is one ssh session, as `hvm ssh` is.
- **hvmd keeps the secret values.** A guest reboot, a host reboot or a start from another machine must boot with the full set and no laptop involved, so the laptop is only where values are typed in. `hvm start` never resolves anything. This departs from the architecture spec's picture of delivery at boot from the laptop side; its two rules stand: secrets are never written to the root disk, and `hvm.yaml` never carries an inline value.
- **Two files on the laptop.** `hvm.yaml` declares the names a workspace needs and stays shareable; a machine-specific `hvm.secrets.yaml`, kept out of git, says where each value comes from and is the only place an inline value is allowed.
- **Sources are env, file and command.** The command source is the password-manager hook: HVM runs a laptop command and takes its output, and knows no manager by name.
- **Secrets are files on a tmpfs, plus the environment for those that ask.** One file per secret under `/run/hvm/secrets`, owned by the default user, and `export: true` adds the secret to login shells and `hvm exec`.
- **Delivery rides `Setup`.** The request `hvm start` already sends at every boot carries the secret set too, so protocol 4 changes one message and adds no stage. `hvm secrets` re-sends the same request to a running workspace.
- **Rotation is explicit.** Values change only through `hvm create`, `hvm rebuild` and `hvm secrets`. Nothing updates because a laptop happened to have a newer value.

Out of scope: forwarding through the agent, yamux inside `dial-stdio`, a guest without sshd, build-time secrets (BuildKit's `--mount=type=secret`), a target path for a secret file (a Dockerfile symlink into `/run/hvm/secrets` does it), encryption of the store at rest, re-resolving secrets without the YAML, per-secret ownership, secrets for more than one guest user. Amended in 7a: a target path for a secret file and per-secret ownership are no longer out of scope: a secret's `path`, `owner` and `mode` make the agent write a copy of the value at that path, with that owner and mode, at every `Setup`, beside the canonical file under `/run/hvm/secrets`, which stays; see 2026-10-21-phase7a-hooks-and-runtime-extras-design.md. Amended in 7c: build-time secrets are no longer out of scope: every declared secret is passed to the user's Dockerfile build as a BuildKit secret under its name, read by a step through `RUN --mount=type=secret,id=NAME`, and a step that mounts one never runs from the cache; see 2026-10-22-phase7c-build-secrets-design.md.

## `hvm forward` (`cmd/hvm`)

`hvm forward [-R] [--user NAME] NAME SPEC... [-- SSH-ARGS]` runs the system ssh with `-N -o ExitOnForwardFailure=yes` and the same `ProxyCommand`, identity, `known_hosts` file, alias and login user as `hvm ssh`, then replaces itself with ssh through the same `execve`, so Ctrl-C and the exit status are ssh's. The prerequisites and the errors are `hvm ssh`'s: the workspace must be running (`workspace is stopped`) and have a host key (`workspace demo has no host key; run hvm rebuild`); `--user` picks the login user as it does there.

- A SPEC is `PORT` or `LOCAL:REMOTE`. `8080` forwards laptop `127.0.0.1:8080` to guest `127.0.0.1:8080`; `8080:3000` to guest port 3000. Both ports are checked as 1 to 65535 before ssh runs, with `port must be 1 to 65535`; anything else, such as `a:b` or `1:2:3`, is `bad forward spec "1:2:3"; want PORT or LOCAL:REMOTE`. At least one SPEC is required (usage error).
- `-R` reverses every SPEC of the command: `hvm forward -R demo 5432` makes guest `127.0.0.1:5432` reach laptop `127.0.0.1:5432`, and `5432:15432` makes guest 5432 reach laptop 15432. One command is one direction; run two for both.
- Each SPEC becomes `-L 127.0.0.1:LOCAL:127.0.0.1:REMOTE` or `-R 127.0.0.1:REMOTE:127.0.0.1:LOCAL`. Amended in 4b-2: a SPEC is listen-port:target-port in both directions, so the option string is the same with and without `-R`; under `-R` the guest listens on the first port and reaches the laptop's second. Arguments after `--` go to ssh unchanged, after the alias, as with `hvm ssh`, so a bind address or a Unix socket forward stays available through ssh's own `-L` and `-R`.
- Before handing over, hvm prints one line per SPEC on stderr, `forwarding 127.0.0.1:8080 to demo:3000` or `forwarding demo:5432 to 127.0.0.1:5432`, and nothing else. A port already in use is ssh's error and a non-zero exit, which `ExitOnForwardFailure` guarantees.
- A forward holds one connect session under the per-owner cap, as an `hvm ssh` does, and one ssh session on a remote context. The guest sshd drop-in is unchanged: `AllowTcpForwarding` stays at its default `yes`, `GatewayPorts` at `no`, so a reverse forward listens on the guest's loopback only.

The `hvm ssh-config` stanzas already give an editor's remote-SSH the same forwarding; the README says so.

## `hvm.yaml` and `hvm.secrets.yaml` (`spec`, `secrets`)

`hvm.yaml` gains a `secrets` list; the key absent or null means none, as `data` does.

```yaml
secrets:
  - name: GITHUB_TOKEN
    export: true
  - name: npmrc
  - name: OPENAI_API_KEY
    export: true
    command: op read op://dev/openai/credential   # a source here is a team default
```

`hvm.secrets.yaml`, by default next to `hvm.yaml` and named by `--secrets FILE` on `create`, `rebuild` and `secrets`, is a mapping from secret name to one source:

```yaml
GITHUB_TOKEN:
  env: GH_TOKEN_WORK
npmrc:
  file: ~/.npmrc
DEPLOY_KEY:
  value: |
    -----BEGIN OPENSSH PRIVATE KEY-----
    ...
```

Rules, checked at load with strict field names as the rest of the YAML:

- `name` matches `[A-Za-z_][A-Za-z0-9_]*`, is at most 64 bytes and unique in the list: `secrets[1].name: "my-token" is not a valid name; use letters, digits and _`, `secrets[2].name: GITHUB_TOKEN is declared twice`. Amended in 4b-2: the names `PATH`, `HOME`, `USER`, `LANG`, `TERM` and `HVM_WORKSPACE` are reserved, since the agent sets them for every exec; an exported value may not contain a NUL byte, since a shell cannot export one.
- A source is exactly one of `env`, `file`, `command` or, in `hvm.secrets.yaml` only, `value`: `secret npmrc: one of env, file, command is required`, `secret npmrc: env and file given; use one`, `hvm.yaml: secret DEPLOY_KEY: value is not allowed here; put it in hvm.secrets.yaml`. `env` names a variable under the same character rules. `file` expands a leading `~` to the home directory and resolves a relative path against the directory of the file that names it. `command` is a non-empty string. Amended in 4b-2: an `env` source must name a valid variable; `hvm.yaml` reports `secrets[0].env: "a b" is not a valid variable name; use letters, digits and _`, the secrets file `secret npmrc: env "a b" is not a valid variable name; use letters, digits and _`; a name over 64 bytes is `secrets[0].name: NAME is longer than 64 bytes`; the two-sources message carries no `secrets[i]` prefix in either file. Amended in 4b-2: an `hvm.yaml` entry with no source is valid and resolves from the variable of its own name, so no required-source message exists for that file; an empty `hvm.secrets.yaml` entry reads `secret npmrc: one of env, file, command, value is required`; `Load` and `LoadSecrets` prefix every message with the path of the file they read, so the `hvm.yaml:` and `hvm.secrets.yaml:` literals in this section stand for that path, except in the undeclared-name message, which names `hvm.secrets.yaml` and `hvm.yaml` literally.
- `export` is a boolean, default false, and lives in `hvm.yaml` only: whether a secret is a variable inside the guest is a property of the workspace, not of the machine that supplies the value. `hvm.secrets.yaml` entries carry a source and nothing else.
- An entry in `hvm.secrets.yaml` whose name `hvm.yaml` does not declare is an error, so a typo cannot drop a secret silently: `hvm.secrets.yaml: secret DEPLOY_KEY is not declared in hvm.yaml`.

Resolution, per declared name, first match wins: the `hvm.secrets.yaml` entry, then the source in `hvm.yaml`, then the laptop variable with the secret's own name. An entry replaces the whole source for its name, whatever kind either side uses, so an `hvm.yaml` `command` is overridden by a secrets-file `command`, `env` or `value` alike, and nothing merges fields across the two files. A missing `hvm.secrets.yaml` is fine as long as every name resolves.

- `env`: the variable's value; unset or empty fails with `secret GITHUB_TOKEN: variable GH_TOKEN_WORK is not set`.
- `file`: the file's bytes; `secret npmrc: open /home/me/.npmrc: no such file or directory`.
- `command`: run as `sh -c COMMAND` on the laptop with stdin from `/dev/null`, stderr passed through, and the YAML's directory as the working directory; stdout minus one trailing newline is the value. Failures: `secret OPENAI_API_KEY: command exited with status 1`, `secret OPENAI_API_KEY: command printed nothing`. Amended in 4b-2: a command that cannot be started or that a signal killed is reported as `secret X: command: <error>`.
- `value`: the string as given.
- A value is at most 64 KiB and a workspace's set at most 1 MiB in values: `secret DEPLOY_KEY: 70 KiB is over the 64 KiB limit`, `secrets: 1.2 MiB in all is over the 1 MiB limit`. hvmd checks the same limits again.

The `spec` package parses the `secrets` list of `hvm.yaml` (`spec.Secret{Name, Export, Source}` with `spec.Source{Env, File, Command, Value string}`, exactly one set) and loads `hvm.secrets.yaml` into `map[string]spec.Source`. A new CLI-side package `secrets` owns resolution: `secrets.Resolve(decls []spec.Secret, overrides map[string]spec.Source, env func(string) string, run func(cmd, dir string) ([]byte, error)) ([]api.Secret, error)`, shared by `create`, `rebuild` and `secrets`, and tested with fakes for the environment and the command runner. The README tells users to add `hvm.secrets.yaml` to `.gitignore`; `examples/ubuntu` ships an `hvm.secrets.yaml` with the token read from `GITHUB_TOKEN` and a `.gitignore` naming it.

## API (`api`) and store (`store`)

`api.CreateSpec` gains `Secrets []api.Secret`, with `Name string`, `Export bool` and `Value []byte`, base64 in JSON as Go encodes it. `api.Workspace` gains `Secrets []api.SecretInfo`, `Name` and `Export` only, so `hvm inspect` shows what a workspace carries. No path returns a value: not `GET`, not the list, not an error message, and the daemon's request log never logs a body. Sources are a laptop concern and are not sent or stored.

`PUT /v1/workspaces/{name}/secrets` takes JSON `{"secrets": [api.Secret...]}` and returns the workspace; `?owner=` works as on every route. `client.SetSecrets(ctx, name, secrets)` calls it.

Store migration 4 adds a `secrets` table: `workspace_id` referencing `workspaces(id)` with `ON DELETE CASCADE`, `name`, `export` as an integer, `value` as a blob, primary key `(workspace_id, name)`. `Store.ReplaceSecrets(ctx, id, secrets)` deletes and inserts the workspace's rows in one transaction, so a reader never sees a half-rotated set, and bumps `updated_at`; `Store.Secrets(ctx, id)` returns them in name order. `Create` writes them in the transaction that inserts the workspace row.

## Wire protocol (`agent/wire`), `Protocol = 4`

`wire.Setup` becomes

```go
type Setup struct {
	Mounts  []Mount  `json:"mounts"`
	Secrets []Secret `json:"secrets"`
	User    string   `json:"user"` // the default login user; "" means root
}

type Secret struct {
	Name   string `json:"name"`
	Export bool   `json:"export"`
	Value  []byte `json:"value"`
}
```

and its meaning becomes "make the guest match this": mount what is not mounted, write exactly this secret set. The reply is `Done` or `Error` as before, and a repeated `Setup` is still answered with `Done`. No frame type is added or removed. `wire.Protocol` is 4; the compatibility story is 4b-1's unchanged: hvmd refuses an agent announcing another protocol at `hvm start` (`agent: protocol 3 not supported; run hvm rebuild`), `exec` and `ssh` (`guest unreachable: protocol 3 not supported; run hvm rebuild`), and `hvm rebuild` bakes the new agent. Amended in 4b-2: protocol 4 also raises the frame limit, `wire.MaxPayload`, to 2 MiB so a `Setup` carrying a full secret set fits one frame; `Stdin`, `Stdout` and `Stderr` stay in 64 KiB chunks, `wire.ChunkSize`. Amended in 5a: protocol 5 adds Freeze and Thaw; see 2026-10-15-phase5a-snapshots-design.md. Amended in 5b: protocol 6 adds `Identity` to `Setup`, the hostname, address, gateway and DNS the agent writes into `/etc` and applies at every start; see 2026-10-15-phase5b-labelled-snapshots-design.md. Amended in 7a: protocol 8 adds `Path`, `Owner` and `Mode` to `wire.Secret`, `Now` to `Thaw` and `Hook` to `ExecRequest`, refused below 8 with the same messages; see 2026-10-21-phase7a-hooks-and-runtime-extras-design.md.

## The agent (`agent`, `cmd/hvm-agent`)

`Serve` gains a `Secrets` writer beside the `Mounter`; its `Setup` handler runs the mounts first, then the secrets, under the one mutex that already serialises mounts, and answers `Done` only when both are in place.

- `/run/hvm` is created root-owned with mode 0755, and `/run/hvm/secrets` under it with mode 0700, owned by the request's user, resolved through the guest's passwd file by the agent's existing `lookupUser`; `""` is root. An unknown user is `user dev: unknown user`.
- Before the first write the agent checks with `statfs` that `/run` is a tmpfs, which it is under systemd on every image HVM boots; otherwise `setup failed: /run is not a tmpfs` and nothing is written, so a secret never reaches the root disk even on an odd image.
- Each secret is written to a temporary file in the directory, mode 0400, owned by the user, and renamed to `/run/hvm/secrets/NAME`, so a rotated value is replaced without a window where it is missing or half-written. Any file in the directory the set does not name is removed. An empty set empties the directory and removes the env file.
- Exported secrets also go to `/run/hvm/env`, mode 0400, same owner, written the same way: one `export NAME='value'` line each, with every `'` in the value written as `'\''`, so a multi-line key exports correctly. No exported secret, no file. Amended in 4b-2: `/run/hvm/env` is root-owned, group the default user's gid, mode 0440, so the user can read and source it but cannot change what root login shells and `hvm exec` trust; the secret files stay user-owned 0400.
- Errors name the secret and the step: `secret npmrc: write: no space left on device`.
- `hvm exec` sees exported secrets: when the agent runs a command it reads `/run/hvm/env` back, parses its own format, and appends the variables to the fixed environment it builds today. Reading the file rather than remembering the set means an agent restarted by systemd mid-life exports correctly. A missing file is no variables. Amended in 4b-2: the agent injects the env file only into an exec running as root or as a user in the file's group, mirroring its 0440 mode; `hvm exec --user nobody` sees no secret. Amended in 4c: an entry the agent cannot parse, such as a line root broke by hand, no longer fails the exec: it is skipped up to the next line starting with `export `, logged in the agent's journal as `env file path=/run/hvm/env line=N`, N being the entry's first line, and the command gets the other variables; an unterminated value ends the parse, keeping the entries before it, and a file over 2 MiB is still an error.

The provisioning layer adds `/etc/profile.d/hvm-secrets.sh`, which sources `/run/hvm/env` when it is readable, so every login shell of the default user or root sees the variables: `hvm ssh`, an editor's remote terminal, a console login.

## hvmd (`manager`, `daemon`, `guest`)

- `Start` loads the workspace's rows and puts them, with the default user, in the `Setup` it already sends; there is no new stage and no new timeout. The stage named `data disk` in the deadline message becomes `setup`, as in `setup did not answer within 30s`; an agent error reads `agent: setup failed: <message>` as today.
- `Manager.SetSecrets(ctx, owner, name, secrets) (api.Workspace, error)` takes the workspace lock as `Start` and `Stop` do, so it never interleaves with a boot and a concurrent start makes it fail with the existing busy error; checks the size limits (`ErrInvalid`, 400); replaces the rows; then, if the workspace is running, sends the same `Setup` a start would send, mounts included, under the usual reply timeout, and returns the workspace. A delivery failure after the rows are replaced is `secrets stored; delivery failed: <message>; they apply at the next start` (`ErrGuest`, 502), since the store is the truth and the next boot delivers it. A stopped workspace just stores. Amended in 4c: a running workspace whose agent fails `Hello` on the protocol gets `secrets stored; the guest agent is too old to take them; stop the workspace and run hvm rebuild` (502) instead, since its next start is refused; and the `Setup` delivered is built from the rows just written rather than read back, so a delivery can fail only on the guest, not on a store read. Amended in 4b-2: the daemon accepts a 2 MiB body on the secrets route and a 2 MiB spec part on create and rebuild, since a 1 MiB set is about 1.4 MiB as base64 JSON.
- `Create` stores the request's secrets with the row. `Rebuild` replaces them from the spec it was given, because it re-resolves the whole YAML anyway. `Resize` leaves them alone; the README says resize changes sizes, DNS and the mount, and secrets change through `hvm secrets` and `hvm rebuild`. Amended in 4c: `hvm resize` takes no `--secrets`, so passing it is a usage error (exit 2), and it reads neither a secrets file nor the build context and Dockerfile it does not send.
- `guest.Setup` gains the secrets and the user as parameters; `guesttest` records the `Setup` it received so manager tests can assert on it.

## CLI (`cmd/hvm`, `client`)

- `hvm secrets -f hvm.yaml [--secrets FILE]`: the name comes from the YAML as with `resize`; the CLI loads both files, resolves, calls `PUT .../secrets`, and prints `secrets of demo updated` and, when the workspace was running, `delivered` on the next line. The resolve errors above are printed as `hvm: <message>` and exit 1 before anything is sent.
- `hvm create -f hvm.yaml [--secrets FILE]` and `hvm rebuild -f hvm.yaml [--secrets FILE]` resolve before the build context is packed, so a missing variable fails fast. `loadBuildSpec` gains the resolved list. Amended in 4b-2: create and rebuild never pack the secrets file into the build context, whether it is the default `hvm.secrets.yaml` next to `hvm.yaml` or the `--secrets` file, when it lies under `build.context`; `.dockerignore` is not needed for it.
- `hvm inspect` shows `secrets` as the API returns it. `hvm ls` shows nothing about secrets.
- `hvm forward` as above. The usage text gains both commands.

## Error handling

| Where | Condition | Message |
| --- | --- | --- |
| CLI | bad forward spec | `bad forward spec "1:2:3"; want PORT or LOCAL:REMOTE` |
| CLI | port out of range | `port must be 1 to 65535` |
| CLI | forward of a stopped or keyless workspace | `hvm ssh`'s messages |
| CLI | invalid name | `secrets[1].name: "my-token" is not a valid name; use letters, digits and _` |
| CLI | duplicate name | `secrets[2].name: GITHUB_TOKEN is declared twice` |
| CLI | name too long | Amended in 4b-2: `secrets[0].name: NAME is longer than 64 bytes` |
| CLI | invalid env variable in hvm.yaml | Amended in 4b-2: `secrets[0].env: "a b" is not a valid variable name; use letters, digits and _` |
| CLI | invalid env variable in hvm.secrets.yaml | Amended in 4b-2: `secret npmrc: env "a b" is not a valid variable name; use letters, digits and _` |
| CLI | no source in hvm.secrets.yaml | Amended in 4b-2: `<path>: secret npmrc: one of env, file, command, value is required` |
| CLI | two sources | `secret npmrc: env and file given; use one` |
| CLI | inline value in hvm.yaml | Amended in 4b-2: `<path>: secret DEPLOY_KEY: value is not allowed here; put it in hvm.secrets.yaml` |
| CLI | undeclared override | `hvm.secrets.yaml: secret DEPLOY_KEY is not declared in hvm.yaml` |
| CLI | unset variable | `secret GITHUB_TOKEN: variable GH_TOKEN_WORK is not set` |
| CLI | unreadable file | `secret npmrc: open /home/me/.npmrc: no such file or directory` |
| CLI | command failed or silent | `secret OPENAI_API_KEY: command exited with status 1`, `secret OPENAI_API_KEY: command printed nothing` |
| CLI and hvmd | over the limits | `secret DEPLOY_KEY: 70 KiB is over the 64 KiB limit`, `secrets: 1.2 MiB in all is over the 1 MiB limit` (400 from hvmd) |
| hvmd | old agent | `agent: protocol 3 not supported; run hvm rebuild` (start), `guest unreachable: protocol 3 not supported; run hvm rebuild` (exec, ssh, forward) |
| hvmd | agent refused the set | `agent: setup failed: secret npmrc: write: no space left on device`, `agent: setup failed: user dev: unknown user`, `agent: setup failed: /run is not a tmpfs` |
| hvmd | stored but not delivered | `secrets stored; delivery failed: <message>; they apply at the next start` (502); Amended in 4c: to an older agent, `secrets stored; the guest agent is too old to take them; stop the workspace and run hvm rebuild` (502) |
| hvmd | workspace busy | the existing lock error (409) |

Amended in 4c: every CLI row whose message comes from `Load` or `LoadSecrets`, the name, `env`, source and inline value rows, carries the path of the file read as a prefix, as the two rows marked `<path>:` show; the other such rows leave it out for brevity. The undeclared override and the resolve rows have no such prefix.

## Testing

- `cmd/hvm`: `forward` builds the exact ssh argument list for `PORT`, `LOCAL:REMOTE`, `-R`, several specs and `--` passthrough, with `execve` recorded as `ssh_test.go` does; the spec and range errors; the stopped and keyless refusals.
- `spec` and `secrets`: every rule and message above, the precedence across the two files with a fake environment and a fake command runner, `~` and relative path resolution, the trailing-newline rule, the undeclared override, both limits.
- `store`: migration 4 on a version 3 database, `ReplaceSecrets` replacing and emptying, the cascade on delete.
- `agent`: against a temporary directory standing in for `/run/hvm` and a faked tmpfs check: ownership and modes, replacement through rename, removal of stale files, the env file's quoting of a value with quotes and newlines, the empty set, the unknown user, and `exec` picking the variables up from the file. The protocol bump test moves to 4.
- `manager`: through `guesttest`, a start's `Setup` carries the rows and the default user; `SetSecrets` on a stopped workspace stores only, on a running one stores and delivers, fails with the lock error during a start, and reports a delivery failure with the rows replaced; `Rebuild` replaces, `Resize` keeps; the limits as 400.
- `daemon`: the route's authorisation, owner query and body validation, and that no response or log line contains a value.
- `image`: the provisioning Dockerfile contains the profile snippet.
- README smoke checks: a local forward and a reverse forward verified with the `/dev/tcp` banner trick against sshd on each side; a workspace created with an env secret and a file secret, both read back with `hvm exec` and the token seen in `hvm ssh demo -- 'bash -lc "echo \$GITHUB_TOKEN"'`; `hvm secrets` rotating the token in the running workspace; a 4b-1 workspace refused at start and starting after `hvm rebuild`.

## Security notes

- Values rest in plaintext in hvmd's SQLite file, which is root-owned and readable by nobody else. Encrypting them with a key next to the database would protect nothing from root, who can read the guest's memory anyway, and root is the only reader. Other users on the host see only names and export flags, through routes that already filter by owner.
- Inside the guest, secrets live on a tmpfs, owned by the default user with mode 0400, so another guest user cannot read them and a root disk image never contains them. A guest `reboot` or `hvm stop` discards the tmpfs; the next start delivers again from the store. Amended in 4b-2: a default user whose primary group is shared, such as `users`, lets the other members of that group read `/run/hvm/env`; Debian and Ubuntu give each user a group of its own.
- A non-login shell does not source profile.d, so `ssh demo.ctx.hvm cmd` and a service's shell see the variables only through `bash -l` or by sourcing `/run/hvm/env`; a shell already open keeps the values it exported at login until the next login, while the files change at once. Shells that do not read profile.d, such as fish, source the file in their own config. The README states all three.
- `hvm forward -R` lets the guest reach a laptop port on purpose; the host itself stays unreachable from guests as before, since the forward is the laptop's ssh listening inside the guest.
- The command source runs arbitrary laptop commands from a YAML the user wrote or cloned; the README says to read a cloned `hvm.yaml` before running it, as one would a Makefile.

## Execution

One plan, since the two halves are small and forwarding has no dependency on secrets. Task order: `hvm forward` with its docs; the `spec` and `secrets` packages; the API types and the client call; store migration 4; protocol 4 in `agent/wire`, the agent's secrets writer and the exec environment, and `guest.Setup`, in one task so no commit has hvmd and the agent disagreeing; `Start`, `Create`, `Rebuild` and `SetSecrets` in the manager with the daemon route; the `hvm secrets` command and the `--secrets` flag; docs and the roadmap. Plain branch `phase4b2-runtime` off `main`, fast-forward merge back, as 4b-1.

Documentation in the same change as the behaviour: the README's "Port forwarding" section replaces the two known limitations, a "Secrets" section covers the two files, the precedence, the `.gitignore` advice and the shell limits, the usage list gains both commands, the smoke checks above are added; `CLAUDE.md`'s guest-sessions paragraph says protocol 4 and that `Setup` also delivers secrets; `docs/INSTALL.md`'s intro stops saying "phase 4a complete"; `docs/ROADMAP.md` marks 4b-2 done and replaces the yamux note with one sentence on forwarding riding ssh; the 4a spec's "4b's port forwarding uses the same session kind" gets an `Amended in 4b-2:` sentence pointing here.
