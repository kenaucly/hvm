# HVM phase 2c: consolidation after `hvm exec`

2026-10-13. Closes the follow-ups the phase 2b final review parked (listed in `docs/ROADMAP.md`, section 2c) before anything builds on exec. Builds on `2026-10-13-phase2b-guest-agent-exec-design.md`; no new features, no wire protocol change.

## Goal

Every item parked by the 2b review is either fixed with a unit test or written down as a limitation, so phase 3 or 4a starts from a clean base. Done when: the suite is green with the race detector; `scripts/install.sh` on the development host passes the README's smoke checks; an owner's 33rd open exec is refused with `quota exceeded` while another owner's execs still run; `hvm exec` during `hvm start` reports `workspace is starting`; and `hvm exec demo -- sh -c 'setsid sleep 300 &'` followed by Ctrl-C leaves the agent with no session open (a second `hvm exec demo -- id` works, and the agent's journal shows the session ended) while the escaped `sleep` is still in the guest.

## Decisions carried in

Decided during design on 2026-10-13:

- **Flow control for stdin waits for phase 4a.** The agent keeps queuing stdin without limit when the command does not read it; the queue lives inside the owner's own VM. Credit-based flow control needs a new frame type and a protocol bump, and 4a's PTY work bumps the protocol anyway, so one bump covers both. 2c documents the limit. Shipped in 4a-1 as the credit window.
- **A per-owner cap on open execs, default 32.** Shape of the existing quotas (`hvmd --max-*`, `manager.Quota`, `ErrQuota` as 403), but with a built-in default, because the point of the cap is protection without operator action. 0 means unlimited.
- **`Exec` during a start reports the state**, not the lock. The spec table's `409 workspace is starting` stands; the code meets it.
- **An escaped child is reaped, not documented.** On the disconnect path the agent stops waiting for the output pipes after the kill and reaps the leader; `os/exec`'s `Wait` then closes the agent's ends of the pipes, so a child that left the process group and kept stdout gets SIGPIPE on its next write.

Out of scope: everything in `docs/ROADMAP.md` phases 3 to 5, surfacing the agent's version, failing a pre-2b workspace fast at start (rebuild in 4b covers it), per-workspace exec caps.

## Changes by package

### `manager`

`Quota` gains `Execs int`: the most exec sessions one owner may have open at once, across all their workspaces. `Exec` claims a slot for `ownerUID` after the argv and size checks and before the state check; a breach returns `fmt.Errorf("%w: execs: %d open", ErrQuota, n)`, so the client sees `quota exceeded: execs: 32 open` with status 403 as for the other quotas. The slot is released exactly once when the stream `Exec` returns is closed: `Exec` wraps the guest conn in a small `io.ReadWriteCloser` whose `Close` closes the conn and releases the slot (a `sync.Once` guards against a double close). Every failure after the slot is taken releases it before returning. The counter is an in-memory `map[int]int` guarded by a mutex of its own (not the per-workspace locks); hvmd restarts drop every exec, so nothing is persisted. `New` leaves `Quota.Execs` as given; the default of 32 lives in hvmd's flag.

`Exec` never takes the workspace lock. It checks under the manager's mutex whether an action holds the lock, reads the row with `m.st.Get` without it, and decides: a row that is not `running` fails with `stateError(w.State)` (`ErrState`, 409, `workspace is starting`); a `running` row while an action holds the lock (a `Stop` in flight, or a `Start` that has just flipped the state) fails with `ErrBusy`; otherwise the exec proceeds. Taking the lock only to read the row made two execs arriving together collide with `ErrBusy`. The unlocked read is a snapshot: a state that changes between the read and the dial is caught by the dial (`ErrGuest`) or by the agent, as today.

### `agent`

Today the waiter goroutine waits for both output copiers, then calls `Wait`, then closes `exited`; `terminate` (disconnect path) signals SIGTERM, SIGKILL after `killDelay`, and waits for `exited`. New: `terminate` also starts a second `killDelay` timer after the SIGKILL; when it fires and `exited` is still open, it closes a `reap` channel. The waiter waits for either both copiers done or `reap`, then calls `Wait`. With `os/exec`, `Wait` returns once the leader (killed) is reaped and closes the parent's ends of the stdout and stderr pipes, so the copiers end with a read error and the session's goroutines are collected; an escaped child holding the pipe gets `EPIPE` on its next write. The normal path is unchanged: without a disconnect, `reap` never closes and `Exit` still follows the last byte of output. The `Process` interface is unchanged; its doc gains the sentence that `Wait` may be called while the output pipes are still open on the disconnect path, and that it must then close them. `ExecRunner`'s `Wait` already does (it is `cmd.Wait`). The test fake's `Wait` closes its output pipe writers.

The stdin queue stays unbounded; its doc comment and the README say so.

### `cmd/hvm-agent`

In the accept loop, an error that is `EMFILE` or `ENFILE` is not fatal: log `slog.Warn("accept", "err", err)`, sleep 100 ms, continue. Every other error keeps today's behaviour (cancel, close, wait for sessions, exit 1 so systemd restarts the agent). The listener's `Accept` surfaces the raw `syscall.Errno` so `errors.Is` works.

### `guest`

`Dial` registers the cancel `AfterFunc` after `conn.SetDeadline(deadline(ctx, replyTimeout))`, not before, so a cancel landing between the connect and the deadline cannot be overwritten by the deadline. `Hello` already has this order.

### `daemon`

The relay's guest-to-client copier records when it has forwarded an `Exit` frame. A guest-side read error that is `ECONNRESET` after an `Exit` was forwarded is logged at debug, whether or not the drain branch was taken; every other guest-side error stays a warning. The client never sees a difference: the stream ends after `Exit` either way.

### `image` and the 2b spec

`image/assets/hvm-agent.service` gains `StartLimitIntervalSec=0` in `[Unit]`, so repeated quick failures (five in ten seconds under systemd's default) cannot leave the unit failed for good; with `Restart=always` and `RestartSec=1` the agent then retries forever, which is what a readiness probe wants. The unit text in `2026-10-13-phase2b-guest-agent-exec-design.md` and the byte-for-byte test in `image/builder_test.go` are updated in the same commit. Existing workspaces keep their old unit until rebuilt (4b); the README's limitation already covers "a workspace keeps the agent it was built with".

### `cmd/hvmd` and docs

Flag `--max-execs` (default 32, "exec sessions one user may have open (0: unlimited)"), validated non-negative with the other quotas, passed as `Quota.Execs`. README: the flag in the hvmd flags list; a Known limitations bullet for the unbounded stdin queue ("input piped into a command that never reads it is buffered in the guest until the command exits or the connection drops; flow control arrives with the PTY work"); the smoke checks gain the cap, the 409-during-start and the escaped-child checks from the Goal. Renamed `--max-sessions` in 4a-1.

## Error handling

| Case | Result |
| --- | --- |
| 33rd open exec for one owner (cap 32) | 403 `quota exceeded: execs: 32 open`, before any dial |
| Exec while the workspace is `starting` or `stopping` | 409 `workspace is starting` / `workspace is stopping` |
| Exec while a Stop holds the lock and the row still says `running` | 409 `workspace busy: NAME` (unchanged) |
| Accept fails with `EMFILE`/`ENFILE` in the agent | warning, 100 ms pause, retry; sessions untouched |
| Disconnect with an escaped child holding stdout | SIGTERM, SIGKILL after 5 s, leader reaped 5 s later, session gone; the child lives until its next write |
| Guest resets the connection after `Exit` | debug log, stream ends normally for the client |

## Testing

All without root, KVM or vsock, with `-race`:

- `manager`: the 33rd `Exec` for owner 1000 fails with `ErrQuota` and makes no connection (`guesttest.Server.Connections()` unchanged); closing one stream frees a slot; owner 1001 is unaffected by owner 1000's 32; a failed dial releases the slot; `Quota.Execs == 0` is unlimited; `Exec` during a `Start` whose agent answers late returns `ErrState` with `workspace is starting`; `Exec` while `Stop` holds the lock on a `running` row returns `ErrBusy`; 32 `Exec`s started at once into one running workspace all succeed.
- `agent`: `SetTimings(t, time.Second, 50*time.Millisecond)`; a fake process that never closes its output pipes and never exits on SIGTERM/SIGKILL; after the host closes, `Serve` returns within four `killDelay`s, the fake saw `[SIGTERM, SIGKILL]`, and `Wait` was called while its pipes were open. The existing tests pin that the normal path still writes `Exit` after the last output.
- `agent/exec.go`: `sh -c 'setsid sleep 30 & echo started'`, read `started`, `Signal(SIGKILL)`, then `Wait` returns 137 and the `Stdout()` read ends with an error within 2 s even though the escaped `sleep` holds the pipe.
- `cmd/hvm-agent`: a listener whose first `Accept` returns `EMFILE` and whose second returns a real connection; the loop serves the second connection and logged one warning.
- `guest`: `TestDialCancelBetweenConnectAndReply`: the fake answers nothing; ctx is cancelled 50 ms after `Dial` starts; `Dial` returns `context.Canceled` within 500 ms (today it may take 5 s).
- `daemon`: the guest end writes `Exit` and then resets (a `net.Pipe` cannot reset, so the fake guest's `Read` returns `syscall.ECONNRESET` after `Exit`); the client receives `Exit`; the captured log holds no `WARN` line.
- `image`: the unit text with `StartLimitIntervalSec=0`.
- `cmd/hvmd`: `--max-execs` default 32, `--max-execs -1` rejected.

Manual, on the development host after `scripts/install.sh`: the README smoke checks, then the three new ones from the Goal.
