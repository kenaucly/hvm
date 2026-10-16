# HVM phase 2a: hvmd core

2026-10-12. Implements step 2 of the "Suggested build order" in `2026-10-12-hvm-architecture.md`, minus the guest agent and `exec`, which are phase 2b.

## Goal

A root daemon `hvmd` on one Linux host that owns workspace state in SQLite, builds workspaces from an uploaded Dockerfile and context, runs each VM as its own transient systemd unit, and re-adopts running VMs after it restarts. A local CLI `hvm` drives it over a Unix socket. The caller's uid is read from the socket and every workspace has an owner.

Done when, on a KVM host with Docker: `hvm create -f examples/ubuntu/hvm.yaml` builds and registers a workspace; `hvm start demo` boots it and `hvm logs demo` shows the systemd boot; the host reaches the guest's HTTP service at its `/30` address; `systemctl restart hvmd` leaves the VM running and `hvm ls` still shows it `running`; a `reboot` issued inside the guest is observed by hvmd as a clean exit; `hvm stop demo` and `hvm rm demo` leave no tap, jail, unit, image or directory behind.

## Decisions carried in

From the architecture doc: shared multi-user hosts, Go, long-lived workspaces, jailer for every VM, hvmd is the only thing that talks to VMs, Unix socket only, `/v1` API. Chosen for 2a during design:

- **Console to a file, read-only.** Firecracker's stdout goes to `console.log`; `hvm logs` reads it. No interactive shell until the agent in 2b.
- **The CLI uploads a tar of the build context.** The create request carries the context, so the same API works over SSH in phase 3 and hvmd never reads a user-named path.
- **Owner recorded and enforced from day one.** `SO_PEERCRED` uid per connection; users see and act on their own workspaces; uid 0 sees everything.
- **SQLite** via `modernc.org/sqlite` (pure Go, no cgo).
- **Transient systemd units via `systemd-run`**, all systemd interaction as argv through `run.Runner`. No D-Bus library, no unit files per VM.
- **Hand-written Go client.** The OpenAPI document waits for phase 3, when the API gets an external audience.

Out of scope: guest agent, `exec`, port forwarding, SSH transport and contexts, data disk, rebuild, secrets, snapshots, resource limits per user, host reboot persistence of running VMs (after a reboot every workspace is `stopped`). Amended in 5a: a suspended workspace stays suspended across a reboot.

## Components

Existing packages are unchanged unless listed: `spec`, `image`, `storage`, `network`, `vmm/fcapi`, `vmm/fcapi/fcapitest`.

| Package | Job | Depends on |
| --- | --- | --- |
| `internal/run` | Adds `Output(ctx, name, args...) ([]byte, error)` to `Runner`. `Exec` implements it with `exec.CommandContext(...).Output()` and the same stderr-tail error. `Exec` gains `Stderr io.Writer`: the child's stderr is copied there when set (Docker writes build progress to stderr) and its tail still goes into the error. `Fake` gains `Outputs map[string]string`, matched by prefix like `Fail`; a call with no match returns empty output. | stdlib |
| `vmm` | Keeps the jail layout, `DefaultBootArgs`, exported `Configure(ctx, api, cfg)`. `JailerCommand` becomes `JailerArgs(cfg) ([]string, error)` returning the full argv starting with the jailer binary, since `systemd-run` wraps it. `JailFor(cfg)` returns the jail layout without touching disk, so the manager can clean up a jail it did not prepare in this process. `Jail` gains `LogPath`; `PrepareJail` also creates an empty `firecracker.log` in the jail root owned by the VM uid, mode 0600. The child-process `Machine` (`Start`, `Wait`, `Stop`, reaper, pipes) and its tests are deleted. | `vmm/fcapi` |
| `vmm/fcapi` | Adds `GetInstanceInfo(ctx) (InstanceInfo, error)` for `GET /` (`state` is `Not started`, `Running` or `Paused`). | stdlib |
| `api` | Request and response types and path constants shared by daemon and client. No logic. | stdlib |
| `store` | SQLite open, migrations, typed queries. | `modernc.org/sqlite` |
| `vmunit` | Transient unit launch and observation through `run.Runner`. | `internal/run` |
| `buildctx` | Safe extraction of an uploaded context tar into a directory, and on the CLI side creation of the tar honouring `.dockerignore`. | stdlib |
| `manager` | Workspace orchestration: create, start, stop, remove, logs, reconcile, watcher. Per-workspace locking. | `store`, `vmunit`, `vmm`, `image`, `storage`, `network`, `buildctx` |
| `daemon` | HTTP server on the Unix socket, `SO_PEERCRED` middleware, routes to the manager, error mapping. | `manager`, `api`, `golang.org/x/sys/unix` |
| `client` | Go client over the Unix socket. | `api` |
| `cmd/hvmd`, `cmd/hvm` | Binaries. | above |

`cmd/hvm-spike`, its README sections and the `vmm.Machine` path are removed in the same change that makes `hvm start` work; the README is rewritten for hvmd.

Runtime dependencies allowed: `gopkg.in/yaml.v3`, `golang.org/x/term`, `golang.org/x/sys`, `modernc.org/sqlite`. testify in tests only.

## Data model

Table `workspaces`:

| column | type | notes |
| --- | --- | --- |
| `id` | TEXT primary key | 12 lowercase hex chars from 6 random bytes. Unit `hvm-vm-<id>.service`, jail ID `<id>`, directory `vms/<id>` |
| `name` | TEXT | validated by `spec` (`^[a-z][a-z0-9-]{0,30}$`) |
| `owner_uid` | INTEGER | from `SO_PEERCRED` at create; `UNIQUE(owner_uid, name)` |
| `idx` | INTEGER unique | network index 0..16383; smallest free at create. Tap `hvm<idx>`, addresses from `network.PlanFor(idx)`, jail uid and gid `10000+idx` |
| `state` | TEXT | `stopped`, `starting`, `running`, `stopping` |
| `last_error` | TEXT | empty on success; why a start failed or how a VM died |
| `vcpus`, `memory_mib`, `disk_gib` | INTEGER | from the create spec |
| `dns` | TEXT | JSON array of strings |
| `image_tag` | TEXT | `hvm/<owner_uid>/<name>`; the build stage tags `<image_tag>:user` |
| `firecracker_version` | TEXT | output of `firecracker --version` at hvmd start, recorded at create |
| `kernel_path` | TEXT | hvmd's `--kernel` at create |
| `created_at`, `updated_at` | TEXT | RFC 3339 UTC |

Table `schema_version(version INTEGER)` with one row; migrations run in order at open. Pragmas: `journal_mode=WAL`, `busy_timeout=5000`, `foreign_keys=ON`. hvmd is the only process that opens the file.

The Dockerfile and context are not stored. Rebuild (phase 4) re-uploads them.

Filesystem, under `--data-dir` (default `/var/lib/hvm`):

- `hvm.db`
- `vms/<id>/rootfs.ext4` (0600), `console.log` (0600, written by the unit), `firecracker.log` (copied out of the jail at stop), `build/` (exists only during create)
- `--socket` default `/run/hvm/hvmd.sock`, mode 0666, directory `/run/hvm` 0755
- Jails under `vmm.DefaultChrootBase` (`/srv/jailer/firecracker/<id>/root/`) while running. Amended in 5a: the root and data disks are only ever hard-linked into the jail; a jail on another filesystem than the data directory is refused at start with `prepare jail: rootfs.ext4: jail and disks on different filesystems; put --jailer-dir on the filesystem of --data-dir`, and hvmd's `--jailer-dir` names the chroot base.

## Lifecycle

Every transition below is one SQLite transaction, performed under the workspace's manager lock. The manager reads the row inside the lock; it never trusts in-memory state after startup.

### Create

`POST /v1/workspaces`, multipart with a `spec` part (JSON, see API) and a `context` part (tar).

1. Validate the spec with `spec.Validate` rules. Reject a duplicate `(owner_uid, name)` with 409.
2. In one transaction: generate `id`, pick the smallest free `idx`, insert the row as `stopped` with `last_error` empty. If no index is free, 409.
3. Extract the tar into `vms/<id>/build/context/` with `buildctx.Extract`: regular files, directories and symlinks only; every path cleaned and required to stay under the directory; symlink targets are stored verbatim but never followed during extraction (writes go through `os.OpenRoot`); hard links, devices and absolute or `..` paths are rejected; total extracted size capped by `--max-context` (default 1 GiB).
4. Run the phase 1 pipeline: `image.DockerBuildx{WorkDir: vms/<id>/build}.Build` with `Dockerfile` resolved inside the context, then `storage.ExtractTar` into `build/root`, `storage.Finalize` with `GuestIdentity{Hostname: name, Addr, Gateway from PlanFor(idx), DNS}`, `storage.MakeExt4` into `vms/<id>/rootfs.ext4` at `disk_gib << 30`. Amended in 5b: `Finalize` renders the identity files through `storage.IdentityFiles`, which the agent shares to write them again from `Setup` at every start, so a cloned disk takes its own workspace's name and address; see 2026-10-15-phase5b-labelled-snapshots-design.md. Amended in 6a: `GuestIdentity` carries hostname and DNS only; the address and gateway go on the kernel command line as `ip=`, see 2026-10-16-phase6a-provisioning-families-design.md.
5. Remove `build/`. Set `updated_at`.

The response streams NDJSON: `{"log": "<line>"}` for each line of build output (the runner's stdout is tee'd to the response), then exactly one of `{"workspace": {...}}` or `{"error": "..."}`. On any failure the directory and the row are removed, so a failed create leaves nothing. The lock is held for the whole build.

### Start

Precondition `stopped`, else 409. State becomes `starting`, `last_error` cleared. Then in order:

1. `vmm.PrepareJail` (kernel, rootfs, empty `firecracker.log`).
2. `network.Setup(plan, uid)`, `network.EnsureNAT`, `network.AllowForwardThroughDocker`.
3. `vmunit.Launch`, which runs exactly:

   ```
   systemd-run --unit=hvm-vm-<id> --quiet
     --property=StandardInput=null
     --property=StandardOutput=append:<data-dir>/vms/<id>/console.log
     --property=StandardError=inherit
     --property=UMask=0077
     --property=Description=HVM workspace <name> (<id>)
     <jailer argv from vmm.JailerArgs> --log-path /firecracker.log --level Warning
   ```

   The jailer argv is phase 1's, ending in `-- --api-sock /run/firecracker.socket`; the two log flags follow it and are relative to the jail root. `console.log` is created by systemd as root 0600 because `--property=UMask=0077` is also set. No `--collect`: a failed unit must stay loaded so its `Result` and exit status can be read; `reset-failed` in the stop cleanup unloads it. `StandardError=inherit` duplicates stdout, so jailer errors also land in `console.log`.
4. Wait for the API socket at the jail's `SocketPath` with `fcapi.WaitReady` (5 s). While waiting, if `vmunit.GetStatus` reports the unit inactive, fail immediately with the unit's `Result`.
5. `vmm.Configure` (the five calls from phase 1: machine config, boot source with `DefaultBootArgs`, root drive, `eth0` with the plan's MAC and tap, `InstanceStart`).
6. State `running`.

Any failure runs the cleanup half of stop (below), sets `stopped` and `last_error` to the failing stage and error, and returns 500 with that message. A failure at or after step 3 first sends `systemctl kill --signal=KILL` to the unit, since the VM process may still be alive.

### Stop

Precondition `running` or `starting` (the latter only from reconcile), else if `stopped` return the workspace unchanged with 200. `grace` from the request, default 10 s, parsed as a Go duration. State `stopping`.

1. `SendCtrlAltDel` over the API socket; its error is ignored.
2. Poll `vmunit.GetStatus` every 200 ms until `ActiveState` is `inactive` or `failed`, or grace expires; on expiry `systemctl kill --signal=KILL hvm-vm-<id>.service` and poll again up to 5 s.
3. Cleanup: copy the jail's `firecracker.log` to `vms/<id>/firecracker.log` (best effort), `vmm.RemoveJail`, `network.Teardown`, `systemctl reset-failed hvm-vm-<id>.service` ignoring errors.
4. State `stopped`. `last_error` is empty when the unit ended with exit status 0, otherwise `"<Result>, exit status <N>"`.

### Remove

Precondition `stopped`, else 409 unless `force=1`, in which case stop runs first. Deletes `vms/<id>`, runs `docker rmi <image_tag>:user` with failure logged, not fatal, and deletes the row.

### Reconcile

Runs at hvmd startup before the socket is opened, for every row whose state is not `stopped`, under the workspace lock:

| finding | action |
| --- | --- |
| unit active and `GetInstanceInfo` says `Running` | state `running`; tap, jail and nft are left as they are |
| unit active but instance `Not started` (hvmd died between launch and configure) | `systemctl kill --signal=KILL`, cleanup, `stopped`, `last_error` "interrupted before configure" |
| unit active but socket does not answer within 2 s | same as above with `last_error` "api socket unreachable" |
| unit inactive but still loaded | cleanup, `stopped`, `last_error` from the unit's `Result` and exit status as in stop step 4 |
| unit not loaded (`LoadState=not-found`) | cleanup, `stopped`, `last_error` "unit not found after restart" |

A `starting` row is killed and cleaned up whatever the instance reports (see the resolved questions). A `stopping` row whose VM is still `Running` is adopted as `running`; the user stops it again.

After a host reboot every unit is gone, so every non-stopped row becomes `stopped`. `EnsureNAT` and `ip_forward` are re-applied on the next start.

### Watcher

Every `--poll-interval` (default 2 s) hvmd calls `vmunit.GetStatus` for each `running` row. When a unit has become inactive on its own, the manager takes the lock, re-reads the row, and if still `running` performs the stop cleanup and sets `stopped` with `last_error` as in stop step 4. A guest that runs `reboot` or `poweroff` ends the Firecracker process (boot args carry `reboot=k`), which is a clean exit.

### hvmd shutdown

On SIGTERM or SIGINT hvmd stops accepting connections, waits up to 10 s for in-flight requests (a create in progress fails with "daemon shutting down" and is cleaned up), waits for the watcher to finish any reap in progress, closes the database and exits. It never touches VMs.

## Supporting packages

### `vmunit`

```go
type Spec struct { Unit, Description, ConsoleLog string; Argv []string }
func Launch(ctx, r run.Runner, s Spec) error                 // systemd-run as above
type Status struct { Loaded, Active bool; ActiveState, SubState, Result string; MainPID, ExitStatus int }
func GetStatus(ctx, r run.Runner, unit string) (Status, error) // systemctl show -p LoadState -p ActiveState -p SubState -p MainPID -p ExecMainStatus -p Result <unit>
func Kill(ctx, r run.Runner, unit string) error               // systemctl kill --signal=KILL <unit>
func ResetFailed(ctx, r run.Runner, unit string) error
```

`GetStatus` parses `key=value` lines; an unknown unit reports `inactive` with `LoadState=not-found` (`Status.Loaded` false) and is not an error. `Active` is true for `ActiveState` of `active` or `activating`.

### `buildctx`

```go
func Extract(tarStream io.Reader, dir string, maxBytes int64) error
func Pack(contextDir string, w io.Writer) error // CLI side; honours .dockerignore patterns via a small matcher (Docker's syntax subset: *, **, ?, !, leading /)
```

### `store`

```go
func Open(path string) (*Store, error)
func (s *Store) Create(ctx, w Workspace) (Workspace, error)   // allocates idx, rejects duplicate name
func (s *Store) Get(ctx, ownerUID int, name string) (Workspace, error)
func (s *Store) GetByID(ctx, id string) (Workspace, error)
func (s *Store) List(ctx, ownerUID int, all bool) ([]Workspace, error)
func (s *Store) SetState(ctx, id, state, lastError string) error
func (s *Store) Delete(ctx, id string) error
func (s *Store) NotStopped(ctx) ([]Workspace, error)
```

Not found returns `store.ErrNotFound`; a duplicate name returns `store.ErrExists`; no free index returns `store.ErrNoIndex`.

### `manager`

```go
type Config struct {
    DataDir, Kernel, Firecracker, Jailer, FirecrackerVersion string
    ChrootBase   string // default vmm.DefaultChrootBase; tests use a temp dir
    MaxContext   int64
    PollInterval time.Duration
    NewRunner    func(stdout io.Writer) run.Runner // production: run.Exec{Stdout: w, Stderr: w}; build output is tee'd to the create response
    APISocket    func(j *vmm.Jail) string          // production: j.SocketPath; tests point it at an fcapitest recorder
}
func New(cfg Config, st *store.Store) *Manager
func (m *Manager) Create(ctx, ownerUID int, spec api.CreateSpec, context io.Reader, log io.Writer) (api.Workspace, error)
func (m *Manager) Start(ctx, ownerUID int, name string) (api.Workspace, error)
func (m *Manager) Stop(ctx, ownerUID int, name string, grace time.Duration) (api.Workspace, error)
func (m *Manager) Remove(ctx, ownerUID int, name string, force bool) error
func (m *Manager) Get / List
func (m *Manager) Logs(ctx, ownerUID int, name string, follow bool, w io.Writer) error
func (m *Manager) Reconcile(ctx) error
func (m *Manager) Watch(ctx)   // blocks until ctx is done
```

Owner resolution: a non-root caller's `ownerUID` is their uid; root passes `?owner=` or defaults to 0. `Logs` streams `console.log` from the start; with `follow` it polls the file every 250 ms and ends when the client disconnects or the workspace is `stopped` and no bytes remain. Errors: `manager.ErrBusy` (another action holds the lock), `manager.ErrState` (wrong state, message names current state), `manager.ErrInvalid` (spec validation or a bad context tar), plus store errors.

### `daemon`

`http.Server` on a Unix listener. `ConnContext` reads `SO_PEERCRED` with `unix.GetsockoptUcred` and stores the uid in the context; handlers refuse connections where that failed. Routes:

| Method and path | Body or query | Response |
| --- | --- | --- |
| `GET /v1/version` | | `{"hvmd": "...", "firecracker": "...", "kernel": "..."}` |
| `GET /v1/workspaces` | `?owner=` (root only) | `[Workspace]`; root without `owner` gets everyone's |
| `POST /v1/workspaces` | multipart `spec` + `context` | `application/x-ndjson` stream |
| `GET /v1/workspaces/{name}` | `?owner=` | `Workspace` |
| `POST /v1/workspaces/{name}/start` | `?owner=` | `Workspace` |
| `POST /v1/workspaces/{name}/stop` | `?owner=&grace=10s` | `Workspace` |
| `DELETE /v1/workspaces/{name}` | `?owner=&force=1` | 204 |
| `GET /v1/workspaces/{name}/logs` | `?owner=&follow=1` | `text/plain` stream |

`api.CreateSpec`: `{"name", "dockerfile": "<path relative to context>", "resources": {"vcpus", "memory_mib", "disk_gib"}, "network": {"dns": [...]}}`, defaults as in `spec`. `api.Workspace`: every column plus `"address": "172.16.x.y/30"`, `"gateway"`, `"unit"`.

Errors are `{"error": "..."}`: 400 bad input (`ErrInvalid`, bad query values, malformed multipart), 403 non-root using `owner`, 404 `ErrNotFound`, 409 `ErrExists`, `ErrState`, `ErrBusy`, `ErrNoIndex`, 500 otherwise. A streaming response that fails after headers were sent ends with the NDJSON error line.

### `client` and `cmd/hvm`

`client.New(socketPath)` with one method per route; `Create` takes the spec, a context reader and a log writer. `cmd/hvm` subcommands: `create -f hvm.yaml`, `ls`, `inspect NAME`, `start NAME`, `stop NAME [--grace 10s]`, `rm NAME [--force]`, `logs NAME [-f]`, `version`; global `--socket` (env `HVM_SOCKET`) and `--owner UID` for root. `create` uses `spec.Load` for defaults and validation, then `buildctx.Pack` on `build.context`, sending `build.dockerfile` relative to it. `ls` prints a table: NAME, STATE, ADDRESS, VCPUS, MEMORY, DISK, and OWNER when the caller is root. Exit code 1 with the server's error message on failure.

### `cmd/hvmd`

Flags: `--socket`, `--data-dir`, `--kernel` (default `/opt/hvm/vmlinux`), `--firecracker`, `--jailer` (defaults under `/opt/hvm/bin`), `--poll-interval`, `--max-context`. Startup: check root, create directories, record `firecracker --version`, open the store, reconcile, open the socket, start the watcher, serve. `contrib/hvmd.service` (`Type=notify`: hvmd sends `READY=1` on `NOTIFY_SOCKET` once the socket is listening, so `systemctl restart hvmd && hvm ls` cannot race the socket; `TimeoutStartSec=10min` because reconcile runs before the socket opens; `Restart=on-failure`, `RuntimeDirectory=hvm`, `ExecStart=/opt/hvm/bin/hvmd`) and `scripts/install.sh` that builds, copies `hvmd` and `hvm` to `/opt/hvm/bin`, links `hvm` into `/usr/local/bin`, installs and enables the unit.

### Example

`examples/ubuntu/Dockerfile.hvm` adds `python3` and a `hello.service` systemd unit that serves `/srv/hello` on port 8080 with `python3 -m http.server`, enabled in the image, so the done criterion's `curl` has something to reach.

## Security notes

- The socket is world-writable by design: any local user may create workspaces and sees only their own. Root sees all.
- The uploaded context is untrusted: `buildctx.Extract` never follows symlinks, rejects escaping paths and caps size. The Dockerfile itself runs in Docker as today.
- `console.log` and `rootfs.ext4` are 0600 root, so other users cannot read a workspace's console or disk.
- Phase 1's hardening stays: `Finalize` through `os.OpenRoot`, validated jail IDs, jailed Firecracker with a unique uid per VM.
- Added after the final review (2026-10-13): the `ip hvm` table carries a network policy (no guest-to-guest traffic, nothing new forwarded into a guest, no guest-to-host connections, host-to-guest for root and the owner only via an `owners` set of `ifname . uid`), optional per-user quotas on workspaces, vCPUs, memory and disk checked at create, daemon read-header and idle timeouts, `console.log` rotated to `console.log.1` at each start, a 10 s deadline on the configure stage, and `Start`/`Remove` refusing a workspace whose unit outlived its kill.

## Testing

- `internal/run`: `Output` on `Exec` and `Fake`.
- `vmm`: `JailerArgs` argv, `PrepareJail` creating `firecracker.log`, `Configure` order via `fcapitest`.
- `store`: real SQLite in a temp file; migrations from empty; smallest-free index with gaps; duplicate name; owner filtering and `all`; state transitions.
- `vmunit`: exact argv for `Launch`, `Kill`, `ResetFailed`; `GetStatus` parsing for active, inactive, failed and unknown units via `Fake.Outputs`.
- `buildctx`: round trip; `.dockerignore`; rejection of `..`, absolute paths, hard links, devices; symlink not followed on extract; size cap.
- `manager`: `run.Fake` for every host command via `Config.NewRunner`, `fcapitest` for the API via `Config.APISocket` (one recorder per test), temp data dir. Cases: create success and failure cleanup; start happy path and failure at each stage with cleanup; stop within grace and after kill; remove and force; reconcile for all four findings; watcher noticing an exit with status 0 and non-zero; `ErrBusy` on concurrent actions.
- `daemon`: `httptest` over a Unix socket with a fake manager; `SO_PEERCRED` uid propagation; root `owner` handling; error mapping; NDJSON and log streaming.
- `client` and `cmd/hvm`: against a stub server; `ls` formatting.
- End to end on the KVM host: the done criterion, scripted through the CLI.

## Open questions resolved here

- Host reboot: no automatic restart of workspaces in 2a. hvmd marks them `stopped`; the user starts them again.
- `starting` rows found at reconcile are never adopted, even if the VM happens to be running, because configure may be incomplete. They are killed and marked `stopped` with a reason.
- Stale `hvm-build/...` images from phase 1 are not migrated; the spike's `/var/lib/hvm-spike` can be deleted by hand.
