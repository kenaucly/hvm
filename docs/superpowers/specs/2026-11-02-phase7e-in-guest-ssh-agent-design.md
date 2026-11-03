# HVM phase 7e: in-guest ssh agent

2026-11-02. Cut from a daily pain: a Claude session started inside a workspace over `hvm ssh` inherits the forwarded agent socket of that one ssh session, and when the laptop sleeps the session dies, sshd removes the socket, and the running process stays keyless until it is restarted, since a new login gets a new socket path. Builds on `2026-10-14-phase4b2-runtime-design.md` (secrets, their sources, the store rows and the delivery at every start), `2026-10-21-phase7a-hooks-and-runtime-extras-design.md` (`path` copies, the agent's `Setup` at every start and protocol 8) and `2026-10-22-phase7c-build-secrets-design.md` (agent forwarding by default). Ordered before 7d, `2026-10-22-phase7d-consolidation-design.md`, which is designed and not yet implemented; it records where it departs from the 7a, 7c and 7d specs.

## Goal

A workspace holds the ssh keys it needs in an agent of its own, so `git` and `ssh` in the guest sign with them whether or not a laptop is attached, and a long-running process keeps them across a sleep, a lost session and a resume; the keys never rest on the guest's disk and cannot be read out through the agent, only used. Done when, on a KVM host with Docker: `hvm create` with a secret flagged `ssh_key: true` makes `hvm exec demo -- ssh-add -l` list the key under the secret's name; `hvm ssh demo` with the laptop's agent forwarded gives a login shell whose `SSH_AUTH_SOCK` is `/run/hvm/ssh/agent.sock` and whose `SSH_AUTH_SOCK_FORWARDED` is the forwarded socket; a `tmux` session started over `hvm ssh` that logs `ssh-add -l` in a loop keeps logging the key after the ssh session is killed; `hvm secrets` with another key swaps it; `hvm suspend` then `hvm start` keep it; and dropping the flag removes the socket, so a new login sees the forwarded agent under `SSH_AUTH_SOCK` again.

## Decisions carried in

Decided during design on 2026-11-02:

- The key may leave the laptop: it is a secret like every other, resolved on the machine running `hvm`, stored in hvmd's root-only database and delivered at every start, so a start after a host reboot or from another machine needs no laptop. A user whose keys must stay in the laptop's agent keeps forwarding and gets no help from this phase.
- The agent is an in-memory keyring inside `hvm-agent`, `golang.org/x/crypto/ssh/agent`, already a dependency, not the guest's `ssh-agent` binary: nothing to install in the image, no child process to supervise across a failed delivery or a resume, and one error vocabulary. The agent protocol has no key export, so a process in the guest can sign with the key, not copy it.
- The in-guest agent wins. A login shell, `hvm exec` and the hooks see the in-guest socket whenever a key is loaded, so whatever they start outlives the laptop; the forwarded socket of an `hvm ssh` login stays reachable as `SSH_AUTH_SOCK_FORWARDED` for the rare command that needs a laptop-only key. OpenSSH cannot chain agents, and the other order, forwarded first, would leave a Claude session started from a login on the dying socket, which is the bug.
- One boolean on the secret entry, `ssh_key`, in `hvm.yaml` only, like `optional`; `agent: true` was rejected as it collides with `hvm-agent` in every sentence of the docs. No new command and no new flag: `hvm ssh` keeps forwarding by default, and precedence is settled in the guest.
- A passphrase-protected key is refused, not prompted for: the value must be an unencrypted OpenSSH private key, and the README points at a `command:` source that decrypts, or `ssh-keygen -p` on a copy. Certificates are out of scope. Amended in 7h: a `passphrase` source beside the key's, resolved on the laptop only, decrypts the key there, so the value sent is still an unencrypted key and hvmd, the store and the agent change nothing; see 2026-11-03-phase7h-consolidation-design.md.
- The socket exists exactly while at least one key is loaded, so a workspace without a key is untouched: no empty agent shadows a forwarded one.
- The 7d spec's 7e, agent forwarding into `hvm exec` and hooks through a relay session in the wire protocol, moves to a later phase: this phase gives exec and hooks an agent for the keys the workspace holds, which is what the feedback asked for, and the relay would not survive a sleeping laptop either. The 7d spec gets an `Amended in 7e:` sentence; 7d keeps its own scope and ships after this phase.

Out of scope, deferred or discarded: a relayed laptop agent into `hvm exec` and hooks; a passphrase or a `passphrase:` secret for an encrypted key; ssh certificates; key lifetimes and confirmation, which OpenSSH's own agent has and nothing here needs; an agent socket a user chooses; feeding 7d's ssh mounts from this keyring rather than from the secret's value, since the build runs on the host, where the keyring does not.

## YAML (`spec`), resolver (`secrets`) and API (`api`)

- `spec.Secret` gains `SSHKey bool` with the YAML key `ssh_key`, read by `UnmarshalYAML` and listed among the known keys. It combines freely with `export`, `path`, `owner` and `mode`: the secret is still the file `/run/hvm/secrets/NAME`, and a user who also wants the key file has it through `path`. `ReservedNames` gains `SSH_AUTH_SOCK` and `SSH_AUTH_SOCK_FORWARDED`, so no exported secret clobbers them.
- `api.Secret` and `api.SecretInfo` gain `SSHKey bool` with the JSON tag `ssh_key`, omitted when false. `secrets.Resolve` copies the flag from the declaration.
- `secrets.Check`, which the CLI and hvmd both call, parses every flagged value with `ssh.ParseRawPrivateKey`: an error that is `*ssh.PassphraseMissingError` gives `secret NAME: key has a passphrase; decrypt it with a command source or ssh-keygen -p on a copy`, any other `secret NAME: not an openssh private key`. `hvm create`, `hvm rebuild`, `hvm secrets` and `hvm apply` therefore fail before sending anything, and `hvm secrets --check` reports the same text after `missing:` in its STATUS column, since the check already resolves every source; its exit status is 1 then, as for a missing required secret. Amended in 7h: the passphrase text reads `secret NAME: key has a passphrase; give it as passphrase beside the source, or decrypt a copy with ssh-keygen -p`, and a `passphrase` that does not decrypt the key gives `secret NAME: wrong passphrase`.
- `hvm inspect`, which prints the workspace as JSON, shows the flag as `ssh_key` on each secret, after `export`.

## Store (`store`) and hvmd (`manager`)

- Migration 10 adds `ssh_key INTEGER NOT NULL DEFAULT 0` to `secrets` and `snapshot_secrets`. `store.Secret` gains `SSHKey bool`; `ReplaceSecrets`, `Secrets`, `TakeSnapshot`, `Clone` and `Restore` carry it as they carry `export`, so a snapshot's clone and a restore deliver the same keys. Amended in 7e: hvm restore keeps the workspace's own secrets, as the 5b spec says, so a flagged row survives a restore while a clone takes the snapshot's keys.
- `secretsEqual` compares the flag, so flipping it alone is a changed set that `hvm secrets` stores and delivers, and the same set with it unchanged still prints `secrets of demo unchanged`.
- `setupFromRows` in `manager` copies the flag into `wire.Secret`. Nothing else in hvmd changes: the keys ride on the `Setup` that already runs at every start, every resume and every delivery, and `on_secrets` runs after a delivery as today, now with the agent in its environment.
- A flagged secret is also a build secret as every secret is, `--secret id=NAME` for the user's Dockerfile build; nothing in `image` changes.

## Wire (`agent/wire`) and agent (`agent`)

- `wire.Secret` gains `SSHKey bool` with the JSON tag `ssh_key`; `Protocol` becomes 9. No new frame type. A workspace built before this phase is refused at start with the existing message and rebuilt with `hvm rebuild`, which also bakes the profile snippet below.
- `agent/sshagent.go` adds `Keyring`, wrapping `agent.NewKeyring()`: `Load(keys []LoadedKey, uid, gid int) error`, `LoadedKey{Name string; Key any}`, and `Close() error`. `Load` replaces the keyring's contents, `RemoveAll` then one `Add` per key with the secret's name as the comment, so `ssh-add -l` in the guest names them; with at least one key it makes sure the listener is up, `/run/hvm/ssh` 0700 and `agent.sock` 0600, both owned by uid and gid, the socket bound through a fresh path renamed into place so a stale socket from a crashed agent never blocks the bind; with none it closes the listener and removes the socket and the directory. Amended in 7d: `Load` with the listener up checks the socket with `Lstat` and rebinds it through `up` when it is gone, not a socket, or the owner changed, so the directory is root's whenever root touches a path inside it; an intact socket for the same owner is left alone. Each accepted connection is served by `agent.ServeAgent` in its own goroutine, so a protocol error on one never touches another; `Close` stops the listener and the goroutines end with their connections. The keyring honours what the protocol allows, so `ssh-add -D` or `ssh-add` of another key by the user change it until the next `Setup` replaces it. Amended in 7e: Load builds a fresh keyring and swaps it in once every key is added, so a lock or a failed Add never touches the set being served, and connections opened before a Load keep the ring they connected to, emptied by the Load that replaced it, so they never sign with a dropped key or see a later set; a ring a client locked keeps its keys behind the lock.
- `RunSecrets` gains `Keys *Keyring`, nil meaning a package-level keyring made on first use, so tests that pass `RunSecrets{}` and a set without a flagged secret touch no socket. `WriteSecrets` parses every flagged value with `ssh.ParseRawPrivateKey` before it writes anything, so a refused set writes nothing, as the existing rule says, failing with the resolver's two messages prefixed as every setup error is, `agent: setup failed: secret git_ssh_key: not an openssh private key`; then writes the files, the env file, the sweep and the copies as today, and loads the keyring last. A listener that cannot come up fails the setup with `ssh agent: <error>` and leaves a mixed set until the next `Setup`, as a failed copy does.
- The env file gains, after the exported secrets' lines, `export SSH_AUTH_SOCK='/run/hvm/ssh/agent.sock'` when a key is loaded, and is written for that line alone when nothing is exported; without a key and without an exported secret it is removed as today. `hvm exec` as root or the default user and every hook therefore see the agent through the file they already read, and `hvm exec --user nobody` sees nothing and could not connect anyway.
- `image/assets/hvm-secrets.sh` becomes:

```sh
# hvm: exported secrets, written by hvm-agent at every start
if [ -r /run/hvm/env ]; then
  _hvm_sock=${SSH_AUTH_SOCK:-}
  . /run/hvm/env
  if [ -n "$_hvm_sock" ] && [ "$_hvm_sock" != "${SSH_AUTH_SOCK:-}" ]; then
    export SSH_AUTH_SOCK_FORWARDED=$_hvm_sock
  fi
  unset _hvm_sock
fi
```

  A login with a forwarded agent and a loaded key sees the in-guest socket, with the forwarded one under `SSH_AUTH_SOCK_FORWARDED`, for `SSH_AUTH_SOCK=$SSH_AUTH_SOCK_FORWARDED git push` when a laptop-only key is wanted. Without a loaded key the env file sets no socket, the forwarded one is untouched and the extra variable is not set. A non-login shell, `hvm ssh demo -- cmd` among them, keeps the forwarded socket sshd gave it, as it sees no exported secret either, and gets the in-guest agent through `bash -l` or by sourcing `/run/hvm/env`, the rule the README already states for secrets.
- Suspend, resume and stop: the keyring is agent memory, which the suspend snapshot captures and the resume restores, and the resume's `Setup` reloads it anyway; `hvm stop` discards it with the VM. A stale connection from before the suspend is just a closed connection to its client.

## Error handling

| Where | Condition | Message |
| --- | --- | --- |
| CLI, hvmd | a flagged value is not a key | `secret NAME: not an openssh private key`, nothing sent or stored |
| CLI, hvmd | a flagged value is an encrypted key | `secret NAME: key has a passphrase; decrypt it with a command source or ssh-keygen -p on a copy`, nothing sent or stored. Amended in 7h: `secret NAME: key has a passphrase; give it as passphrase beside the source, or decrypt a copy with ssh-keygen -p`, unless a `passphrase` decrypts it on the laptop |
| CLI | `hvm secrets --check` on either | STATUS `missing: <the message after the name>`, exit 1 |
| guest | a flagged value the agent cannot parse, after a stored one somehow bypassed the check | `agent: setup failed: secret NAME: not an openssh private key`, nothing written |
| guest | the socket cannot be made | `agent: setup failed: ssh agent: <error>`, files written, keyring unchanged, retried at the next setup |
| guest | `ssh-add -l` with no key loaded | OpenSSH's own `Could not open a connection to your authentication agent.`, since the socket is gone and `SSH_AUTH_SOCK` is not set |

The 7a spec's out-of-scope sentence on agent forwarding into `hvm exec` and hooks, the 7c spec's sentence that `hvm exec` and hooks still get no agent, and the 7d spec's 7e paragraph in its documentation section and its out-of-scope list each get an `Amended in 7e:` sentence.

## Security notes

- The key's bytes rest in hvmd's database, root-only, as every secret's do; in the guest they are in the agent process's memory and in the file `/run/hvm/secrets/NAME` on the tmpfs, as today, never on the root or data disk unless the entry also gives a `path`. A suspend snapshot on the host holds the guest's memory and so the key, as it already holds the secrets tmpfs; the README says so.
- Any process in the guest running as the default user or as root can sign with the key while the workspace runs, code an AI agent runs there included; that is the point, and it is the same exposure a forwarded agent has, minus the sleep. The socket's 0600 and the directory's 0700 keep other guest users out. The protocol has no export, so the key leaves the agent only as signatures; the file under `/run/hvm/secrets` is readable by the owner as every secret is, and a user who wants only the agent's exposure should not add a `path`.
- Reserving `SSH_AUTH_SOCK` and `SSH_AUTH_SOCK_FORWARDED` as secret names keeps an exported secret from pointing a login shell at another socket.
- The resolver's parse runs on the machine running `hvm` over a value it already holds, and sends nothing new; hvmd's parse is the same function over the same bytes.

## Testing

- `spec`: `ssh_key: true` parses, an unknown key is still refused, the two new reserved names are refused as secret names.
- `secrets`: `Check` accepts an ed25519 and an RSA key, refuses a token with `not an openssh private key` and a passphrase-protected key with the passphrase message, and `Report` shows either after `missing:`.
- `api`, `store`: migration 10 on a schema 9 file; the flag round-trips through replace, read, snapshot, clone and restore.
- `manager`: `secretsEqual` counts the flag; a start through the `guesttest` fake carries `SSHKey` in its `Setup`; `SetSecrets` with a flipped flag alone is a changed set.
- `agent`: `Keyring` over a real unix socket, skipping where one cannot be bound as the pty and vsock tests skip: two keys load and `List` through `agent.NewClient` names them by comment; `Sign` verifies against the public key; a replacement set drops the old key; an empty set removes the socket and the directory; the directory and socket carry the owner and modes, with the chown faked as the secrets tests fake it; a stale socket file at the path is replaced. `WriteSecrets` with a bad value writes nothing; with a key the env file carries the `SSH_AUTH_SOCK` line after the exported lines, alone when nothing is exported, and not at all without a key; `Protocol` is 9.
- `image`: the snippet, run under `sh` with a fake env file in a temp directory, skipping without `sh`: a forwarded socket and an env line give both variables; no env line leaves `SSH_AUTH_SOCK` alone and the other unset; an env line and no forwarded socket give the first alone.
- Smoke checks 75 onwards, as the Goal lists them: create with the flag and `ssh-add -l`; the two variables in an `hvm ssh` login; the `tmux` loop surviving a killed ssh session; a rotation; suspend and resume; dropping the flag.

## Documentation

README: a `ssh_key` paragraph in Secrets with the example entry, the precedence rule, the non-login shell rule, the passphrase refusal and the `path` trade-off; the ssh section tells the sleeping-laptop story and points at the flag; known limitations gain the passphrase and certificate limits and the key bytes in a suspend snapshot, and the protocol sentence says 9. `docs/SMOKE-CHECKS.md` appended from 75. `skills/hvm/SKILL.md`: the secrets schema gains the flag's comment line, a "Keys that survive a laptop sleep" row, and the "Use the laptop's ssh keys" row says hooks and `hvm exec` get the in-guest agent when the workspace holds a key; `reference.md` gains the flag and the two variables. `examples/ubuntu/hvm.yaml` shows a commented flagged entry. `CLAUDE.md`: the guest sessions paragraph says protocol 9, that `Setup` loads flagged secrets into the agent's keyring on `/run/hvm/ssh/agent.sock`, and that hooks and `hvm exec` get that agent while the laptop's stays forwarded by `hvm ssh`. `docs/ROADMAP.md`: the 7e row and section before 7d's, the 7c section's deferred list pointing at this phase for exec and hooks.

## Execution

One plan, one branch `phase7e-ssh-agent` off `main`, subagent-driven as 7a to 7c were, fast-forward merged. 7d follows. No tag until asked.
