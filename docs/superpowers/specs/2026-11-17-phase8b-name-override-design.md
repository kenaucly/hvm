# HVM phase 8b: a name given on the command line

Date: 2026-11-17. Status: approved by Dmitry in conversation; the plan follows.

## Goal

One `hvm.yaml` describes one workspace, because the workspace's name is a
key of the file. Dmitry wants several workspaces from a single manifest:
the same Dockerfile, resources, hooks and secrets, under different names.
Today that takes a copy of the YAML per workspace, kept in step by hand.

This phase lets the command line give the name, so `hvm apply --name web-2`
brings a second workspace in line with the manifest that also describes
`web-1`.

## Goals, non-goals, anti-goals

Goals:

- Every command that takes the workspace's name from the YAML takes
  `--name NAME` instead: `create`, `apply`, `rebuild`, `resize` and
  `secrets`. A workspace made with the flag can be rebuilt, resized and
  given secrets with it afterwards.
- A manifest written for this use may leave `name` out.

Non-goals:

- A `count` or `replicas` key, or one command that makes several
  workspaces.
- Values that differ per workspace inside one manifest, such as a
  templated `env` entry. The guest already has `HVM_WORKSPACE` and its
  hostname to tell itself apart.
- hvmd remembering which manifest a workspace came from.

Anti-goals:

- A way to give the name that is not on the command line in front of the
  reader. A `rebuild` or an `apply --drop-data` aimed at the wrong
  workspace loses data, so there is no environment variable.
- A flag that is silently ignored. `--name "$N"` with `N` unset must not
  fall back to the YAML's name.

## Constraints

- The five commands load the YAML through `spec.Load`, which validates
  the name with the rest of the file, and send `cs.Name` or `ws.Name` to
  hvmd. Nothing else on the CLI reads the name.
- hvmd takes the name from the request. The hostname, `HVM_WORKSPACE`
  and every printed line come from the workspace's row, so they follow
  the flag with no change on hvmd.
- The `hvm.yaml` that `-f` names is left out of the build context, so its
  digest is the same for every name, and each workspace's row holds its
  own digest: two workspaces of one manifest plan their changes
  independently.
- No change to hvmd, the agent, `wire.Protocol`, `api` or the store.

## Approaches

A. A `--name NAME` flag on the five commands. Chosen: it is explicit at
   every call, composes with `-f` and `--secrets`, and is one flag added
   where `-f` is already parsed.

B. A positional name, `hvm apply web-2`. Rejected: these commands take
   no positional arguments today, and a stray word would become a
   workspace name where it is now a usage error.

C. An environment variable, `HVM_NAME`. Rejected: it redirects a
   destructive `rebuild` from outside the command line; see the
   anti-goals.

## Design

`--name NAME` is accepted by `hvm create`, `hvm apply`, `hvm rebuild`,
`hvm resize` and `hvm secrets`, `hvm secrets --check` included. When it
is given, NAME replaces the YAML's `name` before the file is validated:
the file's own `name` is not looked at, and may be missing. Without the
flag nothing changes, and a file without `name` fails as it does today.

The CLI checks NAME before it reads the file, against the pattern the
YAML's name must match, `spec.NamePattern`. A NAME that does not match,
the empty string included, is a command-line mistake: the command prints
`hvm: --name: must match ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$, got "NAME"`
and exits 2, having read and sent nothing. The flag counts as given
whenever it appears on the command line, whatever its value.

`spec` gains `LoadAs(path, name string)`, which loads as `Load` does with
a non-empty `name` taking the place of the document's; `Load(path)` is
`LoadAs(path, "")`.

`hvm secrets --check --name NAME` contacts no hvmd and prints no name;
the flag there only lets a manifest without `name` load.

The secrets file is found as before, `--secrets FILE` or the
`hvm.secrets.yaml` beside the YAML, so the workspaces of one manifest
share one secrets file unless each call names its own.

## What the owner sees

```
$ hvm apply --name web-1
$ hvm apply --name web-2
$ hvm ls
NAME   STATE    ...
web-1  running
web-2  running
$ hvm rebuild --name web-2      # after hvm stop web-2
$ hvm secrets --name web-2
```

Every later command on such a workspace that reads the YAML needs the
flag again. Without it the command acts on the workspace the YAML names,
or fails on a YAML with no `name` as
`hvm.yaml: name: must match ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$, got ""`.
A manifest meant for several workspaces is therefore best written
without `name`, so that a forgotten flag fails instead of acting on one
of them. The README says so.

## Docs and checks

- The usage text of the five commands gains `[--name NAME]`.
- `README.md`: the command list, a paragraph in "Workspace files" on
  several workspaces from one manifest with the advice above, and a line
  in "Apply".
- `skills/hvm/SKILL.md` and `skills/hvm/reference.md`: the flag, the
  advice, and the `--name` error.
- `docs/ROADMAP.md`: an 8b row and section. `CLAUDE.md`: a clause where
  the request path is described.
- `docs/SMOKE-CHECKS.md`, appended as check 111: a second workspace made
  from `examples/ubuntu/hvm.yaml` with `--name`, both listed, its
  hostname and `HVM_WORKSPACE` its own, a dry-run apply with the flag
  planning for it and not for `demo`, a copy of the YAML without `name`
  failing without the flag and planning with it, a bad `--name` and an
  empty one refused with exit 2, then the second workspace removed.

## Left to the builder

Where the flag is declared and checked in `cmd/hvm`, the tests' shape,
and the wording of the docs.
