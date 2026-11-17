# Smoke checks

The end-to-end checks of HVM, run by hand on a KVM host with Docker after
`sudo scripts/install.sh`, from the repository root. Each one names what
it expects; a phase adds its checks here in the same change as the
behaviour, and `docs/ROADMAP.md` cites them by number, so the numbering
never changes. The README is the user manual.

1. `GITHUB_TOKEN=x hvm create -f examples/ubuntu/hvm.yaml` bakes the agent
   in: the build log shows `COPY hvm-agent` and
   `RUN systemctl enable hvm-agent`.
2. `hvm start demo` returns once the agent has answered and the guest's sshd
   accepts a connection through it, within 30 s; if it never does, the start
   fails with the reason in `last_error`
   (`hvm inspect demo`) and the boot in `console.log`.
3. `hvm exec demo -- id` prints `uid=0(root) gid=0(root) groups=0(root)`.
4. `hvm exec demo -- sh -c 'exit 3'` exits 3.
5. `hvm exec demo -- cat < README.md | cmp - README.md` passes.
6. `hvm exec --user nobody demo -- id` runs as `uid=65534(nobody)`.
7. Killing the CLI during `hvm exec demo -- sleep 300` leaves no `sleep` in
   the guest: `hvm exec demo -- pgrep sleep` exits 1 within 6 s.
8. After `sudo systemctl restart hvmd`, `hvm exec demo -- id` works again and
   the workspace is still `running`.
9. `hvm stop demo` during `hvm exec demo -- sleep 300` ends the exec with
   `hvm: connection to guest lost` and exit code 125.
10. Open 32 execs,
    `for i in $(seq 32); do hvm exec demo -- sleep 300 & done; sleep 2`; a
    33rd, `hvm exec demo -- id`, fails with
    `hvm: quota exceeded: sessions: 32 open` and exit 1; `kill $(jobs -p)`, and
    after a few seconds `hvm exec demo -- id` works again.
11. `hvm stop demo; hvm start demo & sleep 0.5; hvm exec demo -- id` fails
    with `hvm: wrong workspace state: workspace is starting` and exit 1;
    `wait` and the start succeeds.
12. `hvm exec demo -- sh -c 'setsid sleep 300 & wait' &` then `kill -INT %1`
    (in an interactive shell, or after `set -m`, since `%1` needs job
    control); within 12 s
    `hvm exec demo -- journalctl -u hvm-agent --no-pager | tail -3` shows the
    session ending with `peer closed before the command exited`,
    `hvm exec demo -- id` works, and `hvm exec demo -- pgrep -x sleep` exits
    0: the escaped `sleep` lives, the session does not.
13. `hvm context add here ssh://USER@HOST && hvm context use here`, then
    checks 1 to 6 run unchanged through the tunnel and `hvm ls` lists USER's
    workspaces only. On the host itself, as root: a user `hvmtest`
    (`useradd -m`) with root's public key in its `~/.ssh/authorized_keys`
    (0700/0600) and `localhost` in root's `known_hosts`, the context at
    `ssh://hvmtest@localhost`; check 7 with `kill -INT %1` (job control, as in
    check 12) exits 130 silently; `hvm --socket /run/hvm/hvmd.sock ls` shows
    `demo` owned by hvmtest's uid. `hvm rm --force demo`,
    `hvm context rm here` and `userdel -r hvmtest` undo it.
14. `hvm exec -t demo -- bash` gives a prompt; `stty size` matches the window
    and follows a resize; Ctrl-C at `sleep 100` returns to the prompt;
    `exit 3` exits `hvm` with 3.
15. `hvm ssh demo` logs in as root for the example without prompts; `exit`
    ends it with 0; `hvm ssh demo -- id` prints the id. A workspace whose
    Dockerfile has `RUN useradd -m dev` and `USER dev` logs in as `dev`, and
    so does one with `RUN useradd -m -u 1001 dev` and `USER 1001`; one with
    `USER 1001` and no such user fails the create with
    `hvm: build provisioning layer: default user "1001" does not exist in the image`
    as its last line.
16. `hvm ssh-config demo >> ~/.ssh/config`, then `ssh demo.default.hvm id`
    works and an editor's remote-SSH to `demo.default.hvm` opens.
17. Through a context from another user or host, checks 14 and 15 again.
18. `hvm stop demo` during `hvm exec demo -- sleep 300` prints
    `connection to guest lost`, exit 125, in 10 of 10 runs.
19. Killing the CLI during `hvm exec -t demo -- bash` with `sleep 100` running
    at its prompt leaves neither `bash` nor `sleep` in the guest:
    `hvm exec demo -- pgrep -x sleep` exits 1 within 3 s.
20. `rm -rf /tmp/hvm-data && cp -r examples/ubuntu /tmp/hvm-data`,
    `cd /tmp/hvm-data`, `hvm rm --force demo` if it exists, and uncomment
    the `data` block of `hvm.yaml` with `size_gib: 2`; then
    `GITHUB_TOKEN=x hvm create -f hvm.yaml`, `hvm start demo`,
    `hvm exec demo -- touch /home/kept`, `hvm stop demo`, add
    `RUN apt-get update && apt-get install -y sl` to `Dockerfile.hvm`,
    `GITHUB_TOKEN=x hvm rebuild -f hvm.yaml` streams the build,
    `hvm start demo`, and
    `hvm exec demo -- ls /home/kept /usr/games/sl` prints both.
21. Change `size_gib` to 3, `hvm stop demo`, `hvm resize -f hvm.yaml` returns
    in seconds, `hvm start demo`, and `hvm exec demo -- df -h /home` shows
    about 3G.
22. `hvm forward demo 12222:22 & sleep 2`, then
    `bash -c 'exec 3<>/dev/tcp/127.0.0.1/12222; head -c 7 <&3'` prints
    `SSH-2.0`, then `kill %1`; and, with an sshd on the laptop,
    `hvm forward -R demo 12223:22 & sleep 2`, then
    `hvm exec demo -- bash -c 'exec 3<>/dev/tcp/127.0.0.1/12223; head -c 7 <&3'`
    prints `SSH-2.0`, then `kill %1`.
23. `hvm exec demo -- cat /run/hvm/secrets/GITHUB_TOKEN` prints `x`, and so
    do `hvm ssh demo -- 'bash -lc "echo \$GITHUB_TOKEN"'` and
    `hvm exec demo -- sh -c 'echo $GITHUB_TOKEN'`;
    `hvm exec demo -- stat -c %a:%U /run/hvm/secrets/GITHUB_TOKEN` prints
    `400:root` and `hvm exec demo -- stat -c %a:%U:%G /run/hvm/env` prints
    `440:root:root`, since the example sets no `USER`, while
    `hvm exec --user nobody demo -- sh -c 'echo $GITHUB_TOKEN'` prints an
    empty line.
24. From the repository root,
    `GITHUB_TOKEN=y hvm secrets -f examples/ubuntu/hvm.yaml` prints
    `secrets of demo updated` and `delivered`, and the `cat` of check 23 now
    prints `y`.
25. With `GITHUB_TOKEN` unset in the shell, `hvm stop demo; hvm start demo`,
    and the `cat` of check 23 still prints `y`.
26. In `/tmp/hvm-data` from check 20, `hvm stop demo`, then
    `sudo ls -l --time-style=full-iso /var/lib/hvm/vms/<id>/` with the `id`
    of `hvm inspect demo`; append `RUN rm -rf /home && ln -s /srv /home` to
    `Dockerfile.hvm`, and `GITHUB_TOKEN=x hvm rebuild -f hvm.yaml` streams the
    build, then fails with
    `hvm: invalid request: data mount /home is not a directory in the image`
    and exit 1; the same `ls` shows `rootfs.ext4` and `data.ext4` with their
    times unchanged, and `hvm start demo` still starts the workspace.
27. `hvm stop demo`, delete the line check 26 added to `Dockerfile.hvm`,
    `GITHUB_TOKEN=x hvm rebuild -f hvm.yaml` and `hvm start demo`; then
    `hvm exec demo -- unshare -m sh -c 'umount /home && ls -A /home'` prints
    nothing and exits 0: the rebuilt root disk has an empty `/home` under the
    data disk, while `hvm exec demo -- ls /home` still lists `kept`.
28. `hvm exec demo -- sh -c 'echo garbage >> /run/hvm/env'`, as root since
    the example sets no `USER`; `hvm exec demo -- printenv GITHUB_TOKEN`
    still prints `x`, and
    `hvm exec demo -- journalctl -u hvm-agent --no-pager | grep 'env file'`
    shows `msg="env file" path=/run/hvm/env line=2`.
    `GITHUB_TOKEN=x hvm secrets -f hvm.yaml` writes the file afresh.
29. From the repository root, a second workspace:
    `rm -rf /tmp/hvm-b && cp -r examples/ubuntu /tmp/hvm-b`,
    change `name: demo` to `name: demo2` in `/tmp/hvm-b/hvm.yaml`,
    `GITHUB_TOKEN=x hvm create -f /tmp/hvm-b/hvm.yaml` and
    `hvm start demo2`. Then `rm ~/.config/hvm/ssh/known_hosts`, and
    `hvm ssh demo -- true </dev/null & hvm ssh demo2 -- true; echo $?; wait $!; echo $?`
    prints 0 twice, both sessions exiting 0, with no host key warning, and
    `~/.config/hvm/ssh/known_hosts` holds two lines, for `demo.default.hvm`
    and `demo2.default.hvm`. Repeat it a few times; `hvm rm --force demo2`
    undoes it.
30. `hvm exec demo -- sh -c 'sleep 600 </dev/null >/dev/null 2>&1 & echo $! > /tmp/pid'`,
    `hvm suspend demo` returns with `hvm ls` showing `suspended`,
    `systemctl list-units 'hvm-vm-*'` showing none, and
    `/var/lib/hvm/vms/<id>/snapshot/memory` as large as the VM's memory.
    `hvm start demo` returns in under 2 s;
    `hvm exec demo -- sh -c 'kill -0 $(cat /tmp/pid)'` exits 0,
    `hvm exec demo -- curl -sS -m 5 -o /dev/null http://archive.ubuntu.com/`
    right after exits 0, the guest reaching the internet through its gateway
    at once, and `hvm exec demo -- date` is within a few seconds of the host's
    whatever the host's clocksource, the agent stepping the guest clock
    forward at resume as check 56 shows.
31. `hvm exec demo -- sh -c 'echo kept > /home/ubuntu/kept; sync'` with a data
    disk from check 20, `hvm suspend demo`, `hvm stop demo` prints nothing,
    `hvm ls` shows `stopped` and the `snapshot/` directory is gone;
    `hvm start demo` boots and `hvm exec demo -- cat /home/ubuntu/kept` prints
    `kept`.
32. In `/tmp/hvm-data` from check 20, `hvm suspend demo`, then
    `GITHUB_TOKEN=x hvm rebuild -f hvm.yaml` and
    `GITHUB_TOKEN=x hvm resize -f hvm.yaml` both print
    `hvm: wrong workspace state: workspace is suspended; run hvm stop first`;
    `hvm exec demo -- id` prints
    `hvm: wrong workspace state: workspace is suspended`.
33. `hvm stop demo; hvm start demo`, so `demo` is running again after
    check 32. With hvmd restarted with `--max-snapshot-gib 1` and the
    example's 2048 MiB, `hvm suspend demo` prints
    `hvm: quota exceeded: snapshot_gib: 0 in use, 2 requested, limit 1` and
    the workspace stays `running`; `--max-disk-gib 1` alone, with no snapshot
    flag, gives the same.
34. With hvmd restarted with its usual flags and the workspace running,
    `hvm suspend demo`, then, with the `sqlite3` CLI installed,
    `sudo sqlite3 /var/lib/hvm/hvm.db "update workspaces set snapshot_kernel='0.0.0'"`,
    then `hvm start demo` prints
    `hvm: wrong workspace state: snapshot was taken with firecracker <version>
    on kernel 0.0.0; run hvm stop, then hvm start` and `hvm ls` still shows
    `suspended`; `hvm stop demo` then `hvm start demo` boots.
35. A workspace left from v0.2.0: `hvm start` prints
    `hvm: agent: protocol 4 not supported; run hvm rebuild` and one
    `GITHUB_TOKEN=x hvm rebuild -f hvm.yaml` makes it start.
36. In `/tmp/hvm-data` from check 20, with `demo` running on its 10 GiB root
    disk and the 3 GiB data disk of check 21,
    `hvm exec demo -- sh -c 'sleep 600 </dev/null >/dev/null 2>&1 & echo $! > /tmp/pid'`,
    then `hvm snapshot take demo clean` returns within a few seconds with
    `hvm snapshot ls` showing `clean demo 13 GiB ... ready` and
    `/var/lib/hvm/snapshots/<id>/rootfs.ext4` present;
    `hvm exec demo -- sh -c 'kill -0 $(cat /tmp/pid)'` exits 0 and `hvm ls`
    shows `running`.
37. `hvm clone clean demo2` prints nothing and `hvm ls` shows `demo2`
    `stopped` on the next free /30, `172.16.0.6/30` when `demo` is the only
    other workspace; `hvm start demo2` boots;
    `hvm ssh demo2 -- hostname` prints `demo2`,
    `hvm ssh demo2 -- ip -4 addr show eth0` shows that address, and
    `hvm exec demo2 -- cat /home/ubuntu/kept`, the file `demo` got in
    check 31, prints `kept`;
    `hvm exec demo2 -- cat /run/hvm/secrets/GITHUB_TOKEN` prints `x`.
38. `hvm exec demo -- rm /home/ubuntu/kept`, then
    `hvm restore demo clean` prints
    `hvm: wrong workspace state: workspace is running; run hvm stop first`;
    `hvm stop demo`, `hvm restore demo clean`, `hvm start demo`, and
    `hvm exec demo -- cat /home/ubuntu/kept` prints `kept`.
39. `hvm rm demo2 --force`; `hvm snapshot ls` still lists `clean`;
    `hvm clone clean demo2` works again.
40. `hvm snapshot rm clean` prints nothing; `hvm snapshot ls` prints its
    header only; `hvm clone clean demo3` prints
    `hvm: snapshot clean not found`.
41. With hvmd restarted with `--max-snapshot-gib 5`,
    `hvm snapshot take demo clean` prints
    `hvm: quota exceeded: snapshot_gib: 0 in use, 13 requested, limit 5` and
    nothing is under `/var/lib/hvm/snapshots/`; restart hvmd with its usual
    flags afterwards.
42. A workspace left from 6a: `hvm start` prints
    `hvm: agent: protocol 6 not supported; run hvm rebuild` and one
    `GITHUB_TOKEN=x hvm rebuild -f hvm.yaml` makes it start.
43. From the repository root,
    `GITHUB_TOKEN=x hvm create -f examples/almalinux/hvm.yaml` builds
    `FROM almalinux:9`, the build log showing `family: rhel`, and `hvm ls`
    shows `alma stopped`.
44. `hvm start alma` returns within 30 s;
    `hvm exec alma -- cat /etc/os-release` names AlmaLinux, as in
    `NAME="AlmaLinux"`, and `hvm exec alma -- cat /proc/cmdline` shows
    `selinux=0 ip=<address>::<gateway>:255.255.255.252::eth0:off`, with
    the address `hvm ls` shows for `alma` without its `/30`.
45. `hvm ssh alma -- true` exits 0 without prompts or a host key warning.
46. On the host, `curl -sS http://<address>:8080/` with `alma`'s address
    prints `hello from hvm`, the example's hello service.
47. `hvm exec alma -- sh -c 'sleep 600 </dev/null >/dev/null 2>&1 & echo $! > /tmp/pid'`,
    `hvm suspend alma` returns with `hvm ls` showing `alma suspended`;
    `hvm start alma` returns and
    `hvm exec alma -- sh -c 'kill -0 $(cat /tmp/pid)'` exits 0.
48. `hvm snapshot take alma clean`, `hvm clone clean alma2` and
    `hvm start alma2` boot a clone: `hvm exec alma2 -- hostname` prints
    `alma2` and `hvm exec alma2 -- ip -4 addr show eth0` shows the address
    `hvm ls` gives `alma2`, its own, and not `alma`'s. `hvm rm --force alma2`
    and `hvm snapshot rm clean` undo it.
49. In an empty directory, a `Dockerfile.hvm` holding `FROM alpine` and an
    `hvm.yaml` holding `name: alp`: `hvm create -f hvm.yaml` builds the
    Dockerfile, then prints
    `hvm: invalid request: unsupported base image: alpine; supported families: debian, rhel`
    and exits 1; `hvm ls` lists no `alp` and `docker image ls` shows no
    `hvm/<uid>/alp` image.
50. In `/tmp/hvm-data` from check 20, `hvm stop demo`, then `hvm resize`
    with no `-f` prints `resized demo (<id>)`; in an empty directory,
    `hvm resize` prints
    `hvm: no -f given and no hvm.yaml in the current directory` and exits 2.
51. In `/tmp/hvm-data` from check 20, `hvm stop demo`, add to `hvm.yaml`
    `hooks: {on_create: [echo created > ~/hooks], on_start: [echo started >> ~/hooks]}`,
    then `GITHUB_TOKEN=x hvm rebuild -f hvm.yaml` and `hvm start demo`, whose
    output shows `hvm: on_create 1/1: echo created > ~/hooks` and then
    `hvm: on_start 1/1: echo started >> ~/hooks`, and which exits 0;
    `hvm exec demo -- cat /root/hooks` prints `created` and `started`. After
    `hvm stop demo; hvm start demo`, which shows the `on_start` line only,
    `hvm exec demo -- wc -l /root/hooks` prints `3 /root/hooks`: `on_create`
    did not run again, which would have left 2 lines. The file is under
    `/root` rather than `/tmp`, which a boot may clear.
52. `hvm stop demo`, change `on_create` to `[exit 3]`,
    `GITHUB_TOKEN=x hvm rebuild -f hvm.yaml`, and `hvm start demo` prints
    `hvm: on_create 1/1: exit 3`, then
    `hvm: on_create 1/1 failed: exit status 3; workspace is running` on
    stderr, and exits 1; `hvm ls` shows `demo running`, `hvm inspect demo`
    shows `"create_pending": true` and an empty `last_error`, and
    `hvm exec demo -- id` works. `hvm stop demo`, put back the `on_create` of
    check 51, `hvm resize -f hvm.yaml`, and `hvm start demo` runs both
    hooks, exits 0, and `hvm inspect demo` shows `"create_pending": false`.
53. Add `on_secrets: [cat /run/hvm/secrets/GITHUB_TOKEN > /tmp/seen]` to the
    hooks, `hvm stop demo`, `hvm resize -f hvm.yaml`, `hvm start demo`; then
    `GITHUB_TOKEN=z hvm secrets -f hvm.yaml` prints
    `hvm: on_secrets 1/1: cat /run/hvm/secrets/GITHUB_TOKEN > /tmp/seen`
    before `secrets of demo updated` and `delivered`, and
    `hvm exec demo -- cat /tmp/seen` prints `z`.
54. Add `path: ~/.ssh/id_test` and `mode: "0400"` to the `GITHUB_TOKEN`
    entry of `hvm.yaml`; `GITHUB_TOKEN=x hvm secrets -f hvm.yaml`, and
    `hvm exec demo -- stat -c %a:%U /root/.ssh/id_test` prints `400:root`,
    the example setting no `USER`, and
    `hvm exec demo -- cat /root/.ssh/id_test` prints `x`. Remove the two
    lines, `GITHUB_TOKEN=x hvm secrets -f hvm.yaml`, and
    `hvm exec demo -- test -e /root/.ssh/id_test` exits 1 while
    `/run/hvm/secrets/GITHUB_TOKEN` still holds `x`. Put the lines back and
    run the same `hvm secrets` to write the copy again, `hvm stop demo`,
    remove them, `GITHUB_TOKEN=x hvm secrets -f hvm.yaml` on the stopped
    workspace, `hvm start demo`, and the `test -e` exits 1 again: the
    agent's list of copies, `/var/lib/hvm/paths` in the guest, outlives
    the stop.
55. `env -u GITHUB_TOKEN hvm secrets --check -f hvm.yaml` prints a
    `NAME SOURCE STATUS` table whose one row is `GITHUB_TOKEN`, source
    `env GITHUB_TOKEN`, status `missing: variable GITHUB_TOKEN is not set`,
    with no value and no `hvm:` line, and exits 1; with `GITHUB_TOKEN=x`
    the status is `ok` and the exit 0.
    `hvm --socket /nonexistent secrets --check -f hvm.yaml` changes
    neither, as the check sends nothing to hvmd.
56. Note the host's clocksource,
    `cat /sys/devices/system/clocksource/clocksource0/current_clocksource`.
    `hvm suspend demo`, `sleep 70`, `hvm start demo`, then
    `hvm exec demo -- date +%s` is within 5 s of the host's `date +%s`,
    whatever the clocksource: the agent compares the guest clock with the
    host's time at every resume and steps it forward when it is behind. On
    a host whose clocksource is not `tsc`,
    `hvm exec demo -- journalctl -u hvm-agent --no-pager | grep 'clock stepped'`
    shows `clock stepped forward by 1m10s` or about that; on `tsc`,
    Firecracker has already moved the clock and the line may be missing.
57. With an ssh agent holding a key where `hvm` runs, `ssh-add -l` listing
    it, `hvm ssh demo -- ssh-add -l` lists the same key, and
    `hvm ssh demo -- -a ssh-add -l` prints
    `Could not open a connection to your authentication agent.` and exits
    2.
58. `hvm exec demo -- sh -c 'apt-get update && apt-get install -y rsync'`,
    then from the repository root `hvm ssh-config demo > /tmp/demo.ssh` and
    `rsync -a -e "ssh -F /tmp/demo.ssh" examples/ demo.default.hvm:/tmp/ex`
    exits 0, and `hvm exec demo -- ls /tmp/ex/ubuntu` lists `Dockerfile.hvm`,
    `hello.service`, `hvm.secrets.yaml` and `hvm.yaml`;
    `scp -F /tmp/demo.ssh README.md demo.default.hvm:/tmp/` copies one file
    the same way.
59. A workspace left from 6b, such as `demo` before the upgrade:
    `hvm start demo` prints
    `hvm: agent: protocol 7 not supported; run hvm rebuild` and one
    `GITHUB_TOKEN=x hvm rebuild -f hvm.yaml` makes it start.
60. From the repository root, `hvm rm --force demo` if it exists, then
    `rm -rf /tmp/hvm-apply && cp -r examples/ubuntu /tmp/hvm-apply`,
    `cd /tmp/hvm-apply`, `export GITHUB_TOKEN=x` and
    `printf 'data: {size_gib: 2}\nhooks: {on_create: [echo created], on_secrets: [echo rotated]}\n' >> hvm.yaml`.
    `hvm apply -f hvm.yaml` prints `plan for demo:`,
    `  create: no such workspace` and `  start`, then `apply: create`, the
    build, `created demo (<id>)`, `apply: start`,
    `hvm: on_create 1/1: echo created`, `created`, `started demo` and
    `applied demo`, and exits 0; `hvm ls` shows `demo running` with DISK
    `10+2 GiB`, and `hvm inspect demo` shows a `context_digest` of
    `sha256:` and 64 hex digits.
61. A second `hvm apply --dry-run -f hvm.yaml` prints `plan for demo:` and
    `  secrets: 1 declared` alone and exits 0: the example declares a
    secret, and the plan lists the secrets step on every apply, which
    sends it, since the plan never sees a value. `hvm apply -f hvm.yaml`
    then prints the same plan, `apply: secrets`,
    `secrets of demo unchanged` and `applied demo`, with no hook output,
    and exits 0.
62. `sed -i 's/memory_mib: 2048/memory_mib: 3072/' hvm.yaml`, then
    `hvm apply -f hvm.yaml` prints `plan for demo:`,
    `  stop: workspace is running`, `  resize: memory_mib 2048 to 3072`,
    `  secrets: 1 declared` and `  start`, then `apply: stop`,
    `stopped demo`, `apply: resize`, `resized demo (<id>)`,
    `apply: secrets`, `secrets of demo unchanged`, `apply: start`,
    `started demo` and `applied demo`, with no build and no hook output,
    and exits 0; `hvm inspect demo` shows `"memory_mib": 3072` and
    `hvm ls` shows `demo running`.
63. `touch Dockerfile.hvm hello.service`, and
    `hvm apply --dry-run -f hvm.yaml` prints the plan of check 61,
    `  secrets: 1 declared` alone, with no rebuild line.
    `echo '# apply' >> Dockerfile.hvm`, and the same command prints
    `plan for demo:`, `  stop: workspace is running`,
    `  rebuild: build context changed` and `  start`, and exits 0 with the
    workspace still `running`.
64. `hvm apply -f hvm.yaml` runs the plan of check 63: `apply: stop`,
    `stopped demo`, `apply: rebuild`, the build, `rebuilt demo (<id>)`,
    `apply: start`, `hvm: on_create 1/1: echo created` and `created` again,
    since the root disk is new, `started demo` and `applied demo`, exit 0;
    `hvm inspect demo` shows a `context_digest` other than check 60's, and
    a second `hvm apply --dry-run -f hvm.yaml` plans `  secrets: 1 declared`
    alone again.
65. `hvm exec demo -- touch /home/kept`, then `sed -i '/^data:/d' hvm.yaml`,
    and `hvm apply -f hvm.yaml` prints `plan for demo:`,
    `  stop: workspace is running`,
    `  rebuild: data disk dropped; /home will be lost` and `  start`, then
    `hvm: data disk would be dropped; run with --drop-data to lose /home`
    on stderr, and exits 1 with no `apply:` line; `hvm ls` still shows
    `demo running` with `10+2 GiB`, and `hvm exec demo -- ls /home/kept`
    still lists the file. `hvm apply --dry-run -f hvm.yaml` prints the same
    plan and exits 0.
66. `hvm apply --drop-data -f hvm.yaml` prints the plan of check 65, then
    `apply: stop`, `stopped demo`, `apply: rebuild`, the build,
    `rebuilt demo (<id>)`, `apply: start`, the `on_create` lines,
    `started demo` and `applied demo`, and exits 0; `hvm ls` shows
    `demo running` with DISK `10 GiB`,
    `hvm exec demo -- mountpoint /home` prints `/home is not a mountpoint`
    and exits 32, `hvm exec demo -- ls /home/kept` fails, and
    `sudo ls /var/lib/hvm/vms/<id>/` with the `id` of `hvm inspect demo`
    lists no `data.ext4`.
67. `echo 'data: {size_gib: 2}' >> hvm.yaml`, then
    `hvm stop demo && hvm rebuild -f hvm.yaml` streams the build and prints
    `rebuilt demo (<id>)`, and `hvm ls` shows `demo stopped` with
    `10+2 GiB`: the rebuild seeded a new data disk.
    `sed -i '/^data:/d' hvm.yaml`, then
    `hvm stop demo && hvm rebuild -f hvm.yaml` prints
    `hvm: invalid request: hvm.yaml has no data disk but the workspace has one; run hvm rebuild --drop-data to lose /home, or hvm apply --dry-run to see the plan`
    and exits 1, `hvm ls` unchanged, and `hvm resize -f hvm.yaml` is
    refused with the same message. `hvm rebuild --drop-data -f hvm.yaml`
    streams the build, prints `rebuilt demo (<id>)`, and `hvm ls` shows
    `demo stopped` with `10 GiB`.
68. `hvm start demo`, then `GITHUB_TOKEN=y hvm secrets -f hvm.yaml` prints
    `hvm: on_secrets 1/1: echo rotated` and `rotated`, then
    `secrets of demo updated` and `delivered`, and exits 0; the same
    command again prints `secrets of demo unchanged` alone, without
    `delivered` and without the hook's lines, and exits 0, and
    `hvm exec demo -- cat /run/hvm/secrets/GITHUB_TOKEN` prints `y`.
69. From the repository root, `hvm rm --force demo` if it exists,
    `rm -rf /tmp/hvm-build && cp -r examples/ubuntu /tmp/hvm-build && cd /tmp/hvm-build`,
    then put a stage in front of the Dockerfile with
    `printf 'FROM ubuntu:24.04 AS tokens\nRUN --mount=type=secret,id=GITHUB_TOKEN,required=true wc -c < /run/secrets/GITHUB_TOKEN > /token-length\n' | cat - Dockerfile.hvm > D && mv D Dockerfile.hvm`
    and `echo 'COPY --from=tokens /token-length /token-length' >> Dockerfile.hvm`.
    `GITHUB_TOKEN=hvm-token-7c hvm create -f hvm.yaml` streams the build,
    in which the `tokens` stage's `RUN` line shows no `CACHED`, and prints
    `created demo (<id>)`; `hvm start demo`, then
    `hvm exec demo -- cat /token-length` prints `12`, and
    `hvm exec demo -- grep -rlF hvm-token-7c /etc /usr /srv /root /home /var /opt`
    prints nothing and exits 1.
70. `hvm stop demo && GITHUB_TOKEN=hvm-token-7c hvm rebuild -f hvm.yaml`
    streams a build in which the `tokens` stage's `RUN` and the
    `COPY --from=tokens` step both run again rather than printing `CACHED`,
    and prints `rebuilt demo (<id>)`; `hvm start demo`.
71. `GITHUB_TOKEN=hvm-token-7c hvm apply --dry-run -f hvm.yaml` prints
    `plan for demo:` and `  secrets: 1 declared` alone.
    `GITHUB_TOKEN=hvm-token-7c-rotated hvm apply --dry-run -f hvm.yaml`
    prints `  stop: workspace is running`, `  rebuild: build secret changed`
    and `  start`. `GITHUB_TOKEN=hvm-token-7c-rotated hvm apply -f hvm.yaml`
    runs it, prints `applied demo` and exits 0, and
    `hvm exec demo -- cat /token-length` prints `20`.
72. `printf '  - name: OTHER\n    export: true\n' >> hvm.yaml`, then
    `OTHER=1 GITHUB_TOKEN=hvm-token-7c-rotated hvm apply -f hvm.yaml` plans
    and runs `  secrets: 2 declared` alone, and
    `OTHER=2 GITHUB_TOKEN=hvm-token-7c-rotated hvm apply --dry-run -f hvm.yaml`
    plans `  secrets: 2 declared` alone again: a secret the Dockerfile does
    not mount never plans a rebuild.
73. `printf '  - name: MISSING\n    optional: true\n' >> hvm.yaml` and
    `sed -i 's|^RUN --mount=type=secret,id=GITHUB_TOKEN|RUN --mount=type=secret,id=MISSING test ! -e /run/secrets/MISSING\nRUN --mount=type=secret,id=GITHUB_TOKEN|' Dockerfile.hvm`,
    GNU sed turning the `\n` into a line break, then
    `OTHER=2 GITHUB_TOKEN=hvm-token-7c-rotated hvm apply -f hvm.yaml` prints
    `secret MISSING: not set, skipped`, plans
    `rebuild: build context changed`, and the build passes, the `test` step
    running without the file;
    `sed -i 's|id=MISSING test|id=MISSING,required=true test|' Dockerfile.hvm`
    and the same apply fails with `secret MISSING: not found` in the build
    output and `apply stopped at rebuild`, exit 1, the workspace stopped.
74. `hvm start demo`, which boots the disks the failed rebuild of check 73
    kept. With an ssh agent holding a key where `hvm` runs,
    `hvm ssh demo -- ssh-add -l` lists the same key,
    `hvm ssh demo -- -a ssh-add -l` prints
    `Could not open a connection to your authentication agent.` and exits
    2, and `hvm ssh-config demo` prints a `    ForwardAgent yes` line after
    `IdentityFile`.
75. From the repository root, `hvm rm --force demo` if it exists,
    `rm -rf /tmp/hvm-build && cp -r examples/ubuntu /tmp/hvm-build && cd /tmp/hvm-build`,
    `rm -f /tmp/hvm-agent-key* && ssh-keygen -q -t ed25519 -N '' -f /tmp/hvm-agent-key`,
    then
    `printf '  - name: git_ssh_key\n    ssh_key: true\n    file: /tmp/hvm-agent-key\n' >> hvm.yaml`.
    `GITHUB_TOKEN=x hvm create -f hvm.yaml && hvm start demo`;
    `hvm exec demo -- ssh-add -l` prints one line whose `SHA256:`
    fingerprint equals the one `ssh-keygen -lf /tmp/hvm-agent-key.pub`
    prints and which ends in `git_ssh_key (ED25519)`;
    `hvm exec demo -- sh -c 'echo $SSH_AUTH_SOCK'` prints
    `/run/hvm/ssh/agent.sock`;
    `hvm exec demo -- stat -c '%a %U' /run/hvm/ssh /run/hvm/ssh/agent.sock`
    prints `700 root` and `600 root`;
    `hvm exec demo -- grep -rlF "$(sed -n 5p /tmp/hvm-agent-key)" /etc /usr /srv /root /home /var /opt`,
    the line of the key that holds its private half, prints nothing and
    exits 1; `hvm inspect demo` shows `"ssh_key": true` on `git_ssh_key`
    and none on `GITHUB_TOKEN`.
76. With an ssh agent holding a key where `hvm` runs,
    `hvm ssh demo -- 'bash -l -c "echo \$SSH_AUTH_SOCK; echo \$SSH_AUTH_SOCK_FORWARDED"'`
    prints `/run/hvm/ssh/agent.sock` and a `/tmp/ssh-` path;
    `hvm ssh demo -- 'bash -l -c "ssh-add -l"'` lists `git_ssh_key` alone;
    `hvm ssh demo -- 'bash -l -c "SSH_AUTH_SOCK=\$SSH_AUTH_SOCK_FORWARDED ssh-add -l"'`
    lists the laptop's key; `hvm ssh demo -- ssh-add -l`, a non-login
    shell, lists the laptop's key.
77. With an ssh agent holding a key where `hvm` runs,
    `hvm exec demo -- sh -c 'apt-get update -qq && apt-get install -y -qq tmux >/dev/null'`,
    then
    `hvm ssh demo -- 'bash -l -c "tmux new -d -s keep \"while sleep 2; do ssh-add -l >> /tmp/keep.log 2>&1; done\""'`
    and
    `hvm ssh demo -- 'tmux new -d -s fwd "while sleep 2; do ssh-add -l >> /tmp/fwd.log 2>&1; done"'`;
    both ssh sessions have ended. After `sleep 6`,
    `hvm exec demo -- tail -n 1 /tmp/keep.log` prints the `git_ssh_key`
    line and `hvm exec demo -- tail -n 1 /tmp/fwd.log` prints
    `Error connecting to agent: No such file or directory`: the process
    started from a login shell kept its keys when its ssh session died,
    the one on the forwarded socket did not, sshd having removed the
    socket. `hvm exec demo -- tmux kill-server`.
78. `ssh-keygen -q -t ed25519 -N '' -f /tmp/hvm-agent-key2 && sed -i 's|/tmp/hvm-agent-key$|/tmp/hvm-agent-key2|' hvm.yaml`,
    then `GITHUB_TOKEN=x hvm secrets -f hvm.yaml` prints
    `secrets of demo updated` and `delivered`, and
    `hvm exec demo -- ssh-add -l` lists the fingerprint
    `ssh-keygen -lf /tmp/hvm-agent-key2.pub` prints, alone.
    `ssh-keygen -q -t ed25519 -N pass -f /tmp/hvm-agent-key3 && sed -i 's|/tmp/hvm-agent-key2$|/tmp/hvm-agent-key3|' hvm.yaml`:
    `GITHUB_TOKEN=x hvm secrets -f hvm.yaml` fails with
    `hvm: secret git_ssh_key: key has a passphrase; give it as passphrase beside the source, or decrypt a copy with ssh-keygen -p`,
    exit 1, and `GITHUB_TOKEN=x hvm secrets --check -f hvm.yaml` prints
    that text after `missing: ` in the `STATUS` column of `git_ssh_key`,
    exit 1;
    `echo nope > /tmp/hvm-agent-key4 && sed -i 's|/tmp/hvm-agent-key3$|/tmp/hvm-agent-key4|' hvm.yaml`
    fails the same two commands with `not an openssh private key` in
    place of the passphrase text; `hvm exec demo -- ssh-add -l` still
    lists key2. `sed -i 's|/tmp/hvm-agent-key4$|/tmp/hvm-agent-key2|' hvm.yaml`.
79. `hvm suspend demo && hvm start demo`, then
    `hvm exec demo -- ssh-add -l` lists key2 and
    `hvm exec demo -- sh -c 'echo $SSH_AUTH_SOCK'` prints
    `/run/hvm/ssh/agent.sock`.
80. `sed -i '/^    ssh_key: true$/d' hvm.yaml`, then
    `GITHUB_TOKEN=x hvm secrets -f hvm.yaml` prints
    `secrets of demo updated` and `delivered`;
    `hvm exec demo -- ssh-add -l` prints
    `Could not open a connection to your authentication agent.` and exits
    2; `hvm exec demo -- test ! -e /run/hvm/ssh` succeeds;
    `hvm exec demo -- cat /run/hvm/secrets/git_ssh_key | cmp - /tmp/hvm-agent-key2`
    passes; with an ssh agent holding a key where `hvm` runs,
    `hvm ssh demo -- 'bash -l -c "ssh-add -l; echo \${SSH_AUTH_SOCK_FORWARDED-unset}"'`
    lists the laptop's key and prints `unset`.
81. From the repository root, `hvm rm --force demo` if it exists,
    `rm -rf /tmp/hvm-build && cp -r examples/ubuntu /tmp/hvm-build && cd /tmp/hvm-build`,
    then
    `printf 'FROM ubuntu:24.04 AS builder\nRUN echo built > /built\nFROM ubuntu:24.04 AS tokens\nRUN --mount=type=secret,id=GITHUB_TOKEN,required=true wc -c < /run/secrets/GITHUB_TOKEN > /token-length\n' | cat - Dockerfile.hvm > D && mv D Dockerfile.hvm`,
    `sed -i 's/^FROM ubuntu:24.04$/FROM ubuntu:24.04 AS final/' Dockerfile.hvm`
    and
    `printf 'COPY --from=builder /built /built\nCOPY --from=tokens /token-length /token-length\n' >> Dockerfile.hvm`.
    `GITHUB_TOKEN=hvm-token-7d hvm create -f hvm.yaml` streams the build
    and prints `created demo (<id>)`; `hvm start demo` and
    `hvm exec demo -- cat /token-length` prints `12`.
    `hvm stop demo && GITHUB_TOKEN=hvm-token-7d hvm rebuild -f hvm.yaml`
    streams a build in which the `builder` stage's `RUN echo built` prints
    `CACHED` while the `tokens` stage's `RUN` and the `final` stage's
    steps run again, and prints `rebuilt demo (<id>)`.
    `GITHUB_TOKEN=hvm-token-7d-rotated hvm apply -f hvm.yaml` plans
    `rebuild: build secret changed` and `start` on the stopped workspace,
    and `hvm exec demo -- cat /token-length` prints `20`;
    `GITHUB_TOKEN=hvm-token-7d hvm apply -f hvm.yaml`, the workspace now
    running, plans `stop: workspace is running`,
    `rebuild: build secret changed` and `start`, and the file prints `12`
    again.
82. `rm -f /tmp/hvm-deploy-key* && ssh-keygen -q -t ed25519 -N '' -f /tmp/hvm-deploy-key`,
    `printf '  - name: DEPLOY_KEY\n    file: /tmp/hvm-deploy-key\n' >> hvm.yaml`,
    `sed -i 's|^RUN --mount=type=secret,id=GITHUB_TOKEN,required=true \(.*\)$|RUN --mount=type=secret,id=GITHUB_TOKEN,required=true \1\nRUN apt-get update \&\& apt-get install -y --no-install-recommends openssh-client\nRUN --mount=type=ssh,id=DEPLOY_KEY,required=true ssh-add -l > /deploy-fingerprint|' Dockerfile.hvm`
    and
    `echo 'COPY --from=tokens /deploy-fingerprint /deploy-fingerprint' >> Dockerfile.hvm`.
    `GITHUB_TOKEN=hvm-token-7d hvm apply -f hvm.yaml` plans
    `stop: workspace is running`, `rebuild: build context changed` and
    `start`, the build passes, and
    `hvm exec demo -- cat /deploy-fingerprint` prints one line whose
    `SHA256:` fingerprint equals the one
    `ssh-keygen -lf /tmp/hvm-deploy-key.pub` prints;
    `hvm exec demo -- grep -rlF "$(sed -n 5p /tmp/hvm-deploy-key)" /etc /usr /srv /root /home /var /opt`,
    the line of the key that holds its private half, since line 2 of
    every ed25519 key is the same, prints nothing and exits 1;
    `hvm exec demo -- cat /run/hvm/secrets/DEPLOY_KEY` prints the key,
    since the entry is not yet `build_only`.
83. `sed -i 's|^    file: /tmp/hvm-deploy-key$|    file: /tmp/hvm-deploy-key\n    build_only: true|' hvm.yaml`,
    GNU sed turning the `\n` into a line break.
    `GITHUB_TOKEN=hvm-token-7d hvm apply -f hvm.yaml` plans and runs
    `secrets: 1 declared` alone, printing `secrets of demo updated` and
    `delivered`; `hvm exec demo -- test -e /run/hvm/secrets/DEPLOY_KEY`
    exits 1 and `hvm inspect demo` lists `GITHUB_TOKEN` alone under
    `secrets`.
    `rm -f /tmp/hvm-deploy-key* && ssh-keygen -q -t ed25519 -N '' -f /tmp/hvm-deploy-key`,
    then `GITHUB_TOKEN=hvm-token-7d hvm apply --dry-run -f hvm.yaml` plans
    `stop: workspace is running`, `rebuild: build secret changed` and
    `start`, and `GITHUB_TOKEN=hvm-token-7d hvm apply -f hvm.yaml` runs
    it, `hvm exec demo -- cat /deploy-fingerprint` then printing the new
    key's fingerprint. `GITHUB_TOKEN=hvm-token-7d hvm secrets --check -f hvm.yaml`
    lists both names as `ok`.
84. `printf 'hooks:\n  timeout: 2s\n  on_start:\n    - sleep 30\n' >> hvm.yaml`,
    then `GITHUB_TOKEN=hvm-token-7d hvm apply --no-start -f hvm.yaml`
    plans `stop: workspace is running`, `resize: hooks` and
    `secrets: 1 declared` and runs them, the secrets step printing
    `secrets of demo unchanged`.
    `hvm start demo` prints `hvm: on_start 1/1: sleep 30`, then
    `hvm: on_start 1/1: timed out after 2s; workspace is running` on
    stderr and exits 1 within a few seconds; `hvm ls` shows
    `demo running`; `hvm inspect demo` shows `"timeout": "2s"` under
    `hooks`.
85. `sed -i 's|^  on_start:$|  on_secrets:|; s|^    - sleep 30$|    - test -f /tmp/ok|; /^  timeout: 2s$/d' hvm.yaml`,
    then `GITHUB_TOKEN=hvm-token-7d hvm apply -f hvm.yaml` plans
    `stop: workspace is running`, `resize: hooks`, `secrets: 1 declared`
    and `start` and runs them, the secrets step printing
    `secrets of demo unchanged`.
    `GITHUB_TOKEN=hvm-token-7d-rotated hvm secrets -f hvm.yaml` prints
    `hvm: on_secrets 1/1: test -f /tmp/ok` and
    `hvm: on_secrets 1/1 failed: exit status 1; secrets delivered`, exit
    1. `hvm exec demo -- touch /tmp/ok`, then the same
    `GITHUB_TOKEN=hvm-token-7d-rotated hvm secrets -f hvm.yaml` prints the
    marker line, `secrets of demo updated` and `delivered`, exit 0,
    instead of `unchanged`; a third run prints
    `secrets of demo unchanged`.
86. `hvm stop demo`,
    `ID=$(hvm inspect demo | sed -n 's/.*"id": "\([0-9a-f]*\)".*/\1/p')`,
    `sudo touch /var/lib/hvm/vms/$ID/data.ext4`, then
    `GITHUB_TOKEN=hvm-token-7d-rotated hvm apply -f hvm.yaml` plans
    `rebuild: build secret changed` and `start`, the plan naming no data
    disk; after it `sudo test ! -e /var/lib/hvm/vms/$ID/data.ext4`
    succeeds and
    `journalctl -u hvmd --since '-5 min' | grep 'removed orphan data disk'`
    shows one line with `workspace=$ID`.
87. `GITHUB_TOKEN=x hvm --context nosuch secrets --check -f hvm.yaml`
    prints the `NAME SOURCE STATUS` table with both names `ok` and exits
    0, and `HVM_CONTEXT=nosuch GITHUB_TOKEN=x hvm secrets --check -f hvm.yaml`
    does the same, while `hvm --context nosuch ls` exits 1 with an error
    naming `nosuch`.
88. `hvm inspect demo` shows `"agent_protocol": 9`.
    `sed -i 's|^RUN --mount=type=secret,id=GITHUB_TOKEN,required=true |RUN --mount="type=secret,id=GITHUB_TOKEN,required=true" |' Dockerfile.hvm`,
    then `GITHUB_TOKEN=hvm-token-7d hvm apply -f hvm.yaml` plans
    `stop: workspace is running`, `rebuild: build context changed` and
    `start`, and `hvm exec demo -- cat /token-length` prints `12`;
    `GITHUB_TOKEN=hvm-token-7d-rotated hvm apply --dry-run -f hvm.yaml`
    plans `stop: workspace is running`, `rebuild: build secret changed`
    and `start`, so the quoted mount was read,
    and `GITHUB_TOKEN=hvm-token-7d-rotated hvm apply -f hvm.yaml` leaves
    `/token-length` at `20`.
89. After `sudo scripts/install.sh`, in `/tmp/hvm-build` with `demo`
    running as check 88 left it, its default user root and its YAML
    declaring one runtime secret, so every plan below without a rebuild
    also lists `secrets: 1 declared`, and every `hvm apply` and
    `hvm rebuild` below runs with `GITHUB_TOKEN=hvm-token-7d-rotated` in
    front of it, written here once and implied after.
    `hvm inspect demo` shows `"agent_protocol": 9`;
    `GITHUB_TOKEN=hvm-token-7d-rotated hvm apply --dry-run -f hvm.yaml`
    plans `stop: workspace is running`, `rebuild: agent outdated` and
    `start`; the same `hvm apply -f hvm.yaml` runs them and
    `hvm inspect demo` shows `"agent_protocol": 10`.
90. `printf '  on_data_create:\n    - date > ~/made\n' >> hvm.yaml` joins the
    `hooks:` block check 85 left at the end of the file, then
    `printf 'data:\n  mount: /home\n' >> hvm.yaml`; `hvm apply -f hvm.yaml`
    plans `stop: workspace is running`, `rebuild: hvm.yaml adds a data disk`
    and `start`, prints `hvm: on_data_create 1/1: date > ~/made` after
    `apply: start`, and `hvm exec demo -- cat /root/made` prints a date;
    `hvm inspect demo` shows `"data_create_pending": false`.
91. `sed -i 's|date > ~/made|false|' hvm.yaml`, then `hvm apply -f hvm.yaml`
    plans `stop: workspace is running`, `resize: hooks`, `secrets: 1 declared`
    and `start`, prints no `on_data_create` marker, since the disk exists,
    and `hvm exec demo -- cat /root/made` still prints the date.
92. `cp hvm.yaml nodata.yaml && sed -i '/^data:$/,/^  mount: \/home$/d; /^  on_data_create:$/,/^    - false$/d' nodata.yaml`,
    `hvm stop demo`, `hvm rebuild --drop-data -f nodata.yaml`, then
    `hvm apply -f hvm.yaml` plans `rebuild: build context changed`, since
    each YAML is packed into the build context the other one names, and
    `start`, and fails at the start with
    `hvm: on_data_create 1/1 failed: exit status 1; workspace is running`,
    then `hvm: apply stopped at start; run hvm apply again to continue`,
    exit 1; `hvm inspect demo` shows `"data_create_pending": true`;
    `hvm apply --dry-run -f hvm.yaml` plans `stop: on_data_create pending`,
    `secrets: 1 declared` and `start`;
    `sed -i 's|    - false|    - date > ~/made|' hvm.yaml` and
    `hvm apply -f hvm.yaml` plans `stop: workspace is running`,
    `resize: hooks`, `secrets: 1 declared` and `start`, the resize
    giving the stop its reason, prints the marker line,
    `hvm exec demo -- cat /root/made` prints a date newer than check 90's
    and `hvm inspect demo` shows `"data_create_pending": false`.
93. `printf 'RUN mkdir -p /opt/tools /srv/app && printf "#!/bin/sh\\necho tool ok\\n" > /opt/tools/tool && chmod 0755 /opt/tools/tool\nENV PATH=/opt/tools:$PATH TOOLS=/opt/tools\nWORKDIR /srv/app\n' >> Dockerfile.hvm`,
    then `hvm apply -f hvm.yaml` plans `stop: workspace is running`,
    `rebuild: build context changed` and `start`; `hvm exec demo -- tool`
    prints `tool ok`, `hvm exec demo -- pwd` prints `/srv/app`,
    `hvm exec demo -- sh -c 'echo $TOOLS'` prints `/opt/tools`,
    `hvm ssh demo -- pwd` prints `/root` and
    `hvm ssh demo -- 'bash -l -c "echo \$TOOLS"'`, a login shell, prints
    `/opt/tools`; `hvm inspect demo` shows `"image_workdir": "/srv/app"`
    and `"TOOLS=/opt/tools"` under `image_env`.
94. `printf 'env:\n  PATH: $HOME/.local/bin:$PATH\n  GREETING: hi $USER\nworkdir: ~/\n' >> hvm.yaml`,
    then `hvm apply -f hvm.yaml` plans `stop: workspace is running`,
    `resize: env, workdir`, `secrets: 1 declared` and `start`;
    `hvm exec demo -- sh -c 'echo $GREETING'` prints `hi root`,
    `hvm exec demo -- sh -c 'echo $PATH'` starts with
    `/root/.local/bin:/opt/tools:`, `hvm exec demo -- pwd` prints
    `/root` in place of the image's `/srv/app`, `hvm exec demo -- tool`
    still prints `tool ok`,
    `hvm exec demo -- cat /etc/hvm/env` shows `export GREETING='hi root'`
    and `hvm exec demo -- cat /etc/hvm/workdir` prints `~/`;
    `hvm inspect demo` shows `"workdir": "~/"`.
95. `sed -i 's|^workdir: ~/$|workdir: /nowhere|' hvm.yaml`, then
    `hvm apply -f hvm.yaml` plans `stop: workspace is running`,
    `resize: workdir`, `secrets: 1 declared` and `start`;
    `hvm exec demo -- pwd` prints `/root` and
    `hvm exec demo -- journalctl -u hvm-agent --since '-2 min' | grep workdir`
    shows a `level=WARN msg=workdir path=/nowhere` line for each exec
    since the start;
    `printf 'name: demo\nenv:\n  HOME: /x\n' > /tmp/hvm-bad.yaml`, outside
    the build context, and `hvm apply --dry-run -f /tmp/hvm-bad.yaml`
    exits 1 with `hvm: /tmp/hvm-bad.yaml: env.HOME: name is reserved`.
96. `sed -i '/^network:$/,/^    # - 9.9.9.9$/d' hvm.yaml`, then
    `hvm apply --dry-run -f hvm.yaml` plans `secrets: 1 declared` alone,
    since hvmd's default is the `1.1.1.1` the row holds;
    `sudo mkdir -p /etc/systemd/system/hvmd.service.d && printf '[Service]\nExecStart=\nExecStart=/opt/hvm/bin/hvmd --default-dns 9.9.9.9,1.1.1.1\n' | sudo tee /etc/systemd/system/hvmd.service.d/dns.conf && sudo systemctl daemon-reload && sudo systemctl restart hvmd`,
    then `hvm apply -f hvm.yaml` plans `stop: workspace is running`,
    `resize: dns`, `secrets: 1 declared` and `start` and runs them, and
    `hvm exec demo -- cat /etc/resolv.conf` prints `nameserver 9.9.9.9`
    then `nameserver 1.1.1.1`; `printf 'network:\n  dns: [1.1.1.1]\n' >> hvm.yaml`
    and `hvm apply -f hvm.yaml` plans `resize: dns` again with its stop,
    secrets and start, after which `hvm exec demo -- cat /etc/resolv.conf`
    prints `nameserver 1.1.1.1` alone;
    `sudo rm /etc/systemd/system/hvmd.service.d/dns.conf && sudo systemctl daemon-reload && sudo systemctl restart hvmd`,
    and `hvm apply --dry-run -f hvm.yaml` plans `secrets: 1 declared` alone.
97. After `sudo scripts/install.sh`, in `/tmp/hvm-build` with `demo`
    running as check 96 left it: its YAML's `hooks:` block holds
    `on_secrets` from check 85, `- test -f /tmp/ok`, and `on_data_create`
    from check 90, `- date > ~/made`, its top-level `workdir` is the
    `/nowhere` of check 95 and its `env` the `GREETING: hi $USER` and
    `PATH` of check 94; every `hvm apply` and `hvm rebuild` below runs with
    check 89's `GITHUB_TOKEN=hvm-token-7d-rotated` in front of it.
    `hvm inspect demo` shows `"agent_protocol": 10`; `hvm apply -f hvm.yaml`
    plans `stop: workspace is running`, `rebuild: agent outdated` and
    `start` and runs them. Then
    `sed -i 's|^hooks:$|hooks:\n  workdir: ~/\n  env:\n    HOOK_TAG: tag-$GREETING\n  on_start:\n    - pwd; echo $HOOK_TAG; echo $PATH|' hvm.yaml`,
    GNU sed turning each `\n` into a line break, and `hvm apply -f hvm.yaml`
    plans `stop: workspace is running`, `resize: hooks`,
    `secrets: 1 declared` and `start`; after `apply: start` it prints
    `hvm: on_start 1/1: pwd; echo $HOOK_TAG; echo $PATH`, then `/root`,
    `tag-hi root` and a `PATH` that starts with `/root/.local/bin:`.
    `hvm inspect demo` shows `"workdir": "~/"` and
    `"HOOK_TAG": "tag-$GREETING"` under `hooks`, and
    `hvm exec demo -- sh -c 'echo ${HOOK_TAG-unset}'` prints `unset`, the
    hook environment reaching hooks only.
98. `sed -i 's|^  workdir: ~/$|  workdir: /nowhere|' hvm.yaml`, then
    `hvm apply -f hvm.yaml` plans `stop: workspace is running`,
    `resize: hooks`, `secrets: 1 declared` and `start`; after the
    `on_start` marker the start fails with
    `hvm: on_start 1/1: guest unreachable: dir /nowhere: stat /nowhere: no such file or directory`,
    then `hvm: apply stopped at start; run hvm apply again to continue`,
    exit 1, where the top-level `workdir: /nowhere` falls back to the
    home; `hvm ls` shows `demo running`.
    `sed -i 's|^  workdir: /nowhere$|  workdir: ~/|' hvm.yaml` and
    `hvm apply -f hvm.yaml` plans the same four steps and prints `/root`
    after the marker again.
99. `rm -f /tmp/hvm-pass-key* && ssh-keygen -q -t ed25519 -N secret -f /tmp/hvm-pass-key -C pass`,
    `sed -i 's|^hooks:$|  - name: pass_key\n    ssh_key: true\nhooks:|' hvm.yaml`,
    which ends the `secrets` list with it, and
    `printf 'pass_key:\n  file: /tmp/hvm-pass-key\n  passphrase:\n    env: HVM_PASS\n' >> hvm.secrets.yaml`.
    `GITHUB_TOKEN=hvm-token-7d-rotated HVM_PASS=secret hvm secrets --check -f hvm.yaml`
    prints the `pass_key` row with SOURCE
    `file /tmp/hvm-pass-key + passphrase env HVM_PASS` and STATUS `ok`,
    exit 0, and the same command piped to `grep -cw secret` prints `0`;
    with `HVM_PASS=wrong` the row's STATUS is `missing: wrong passphrase`,
    exit 1, and
    `GITHUB_TOKEN=hvm-token-7d-rotated HVM_PASS=wrong hvm secrets -f hvm.yaml`
    fails with `hvm: secret pass_key: wrong passphrase`, exit 1.
    `hvm exec demo -- touch /tmp/ok`, for check 85's `on_secrets`, then
    `GITHUB_TOKEN=hvm-token-7d-rotated HVM_PASS=secret hvm apply -f hvm.yaml`
    plans `secrets: 2 declared` alone and prints
    `hvm: on_secrets 1/1: test -f /tmp/ok`, `secrets of demo updated` and
    `delivered`; `hvm exec demo -- ssh-add -l` lists one `ED25519` key
    named `pass_key` with the fingerprint
    `ssh-keygen -lf /tmp/hvm-pass-key.pub` prints, and
    `GITHUB_TOKEN=hvm-token-7d-rotated HVM_PASS=secret hvm secrets -f hvm.yaml`
    prints `secrets of demo unchanged`, the decrypted key being the same
    bytes as before. From here on `HVM_PASS=secret` goes in front of every
    `hvm apply`, `hvm rebuild` and `hvm secrets` with check 89's token,
    both implied.
100. `cp hvm.yaml /tmp/hvm-keep.yaml && cp hvm.secrets.yaml /tmp/hvm-keep.secrets.yaml`,
    outside the build context, then
    `sed -i '/^  - name: pass_key$/,/^    ssh_key: true$/d; s|^    export: true$|    build_only: true|' hvm.yaml`,
    which drops `pass_key` and makes `GITHUB_TOKEN` build-only, since the
    Dockerfile mounts it and dropping it would plan
    `rebuild: build secret changed`, and
    `sed -i '/^pass_key:$/,$d' hvm.secrets.yaml`. `hvm apply --dry-run -f hvm.yaml`
    plans `secrets: none declared, 2 stored` alone; `hvm apply -f hvm.yaml`
    prints `hvm: on_secrets 1/1: test -f /tmp/ok`,
    `secrets of demo updated` and `delivered`;
    `hvm exec demo -- sh -c 'ls /run/hvm/secrets 2>/dev/null | wc -l'`
    prints `0`, `hvm exec demo -- sh -c 'echo ${GITHUB_TOKEN-unset}'`
    prints `unset`, `hvm exec demo -- ssh-add -l` exits 2 and
    `hvm inspect demo` shows `"secrets": []`; a second
    `hvm apply -f hvm.yaml` plans `no changes for demo`.
    `cp /tmp/hvm-keep.yaml hvm.yaml && cp /tmp/hvm-keep.secrets.yaml hvm.secrets.yaml`,
    and `hvm apply -f hvm.yaml` plans `secrets: 2 declared` alone, prints
    the marker, `secrets of demo updated` and `delivered`, and
    `hvm exec demo -- ssh-add -l` lists `pass_key` again.
101. `sed -i 's|^    - test -f /tmp/ok$|    - false|' hvm.yaml`, then
    `hvm apply -f hvm.yaml` plans `stop: workspace is running`,
    `resize: hooks`, `secrets: 2 declared` and `start`, the secrets step
    printing `secrets of demo unchanged` and the start running no
    `on_secrets`.
    `rm -f /tmp/hvm-pass-key* && ssh-keygen -q -t ed25519 -N secret -f /tmp/hvm-pass-key -C pass`
    rotates the key; `hvm secrets -f hvm.yaml` prints
    `hvm: on_secrets 1/1: false` and fails with
    `hvm: on_secrets 1/1 failed: exit status 1; secrets delivered`, exit
    1. `hvm stop demo`, then `hvm secrets -f hvm.yaml` prints
    `secrets of demo updated` without `delivered`, the set unchanged but
    its hook still owed, and `hvm start demo` prints the `on_start` marker
    and its output, then `hvm: on_secrets 1/1: false`, and fails with
    `hvm: on_secrets 1/1 failed: exit status 1; workspace is running`,
    exit 1, `hvm ls` showing `demo running`.
    `sed -i 's|^    - false$|    - true|' hvm.yaml`, then
    `hvm apply -f hvm.yaml` plans `stop: workspace is running`,
    `resize: hooks`, `secrets: 2 declared` and `start`, the secrets step
    printing `secrets of demo updated`, and the start prints
    `hvm: on_secrets 1/1: true` after the `on_start` marker and its
    output, then `applied demo`; `hvm secrets -f hvm.yaml` then prints
    `secrets of demo unchanged`, the start having cleared the record.
102. `cp hvm.yaml nodata.yaml && sed -i '/^data:$/{N;d}; /^  on_data_create:$/{N;d}' nodata.yaml`,
    a YAML without `data` and the hook, packed into `hvm.yaml`'s build
    context and the other way round, as check 92 notes.
    `hvm apply --drop-data --no-start -f nodata.yaml` plans
    `stop: workspace is running` and `rebuild: build context changed` and
    runs them; `hvm inspect demo` shows `"data_mount": ""` and
    `"data_create_pending": false`. `hvm apply --no-start -f hvm.yaml`
    plans `rebuild: build context changed` alone, making a fresh data
    disk, and `hvm inspect demo` shows `"data_create_pending": true`;
    `hvm apply --drop-data --no-start -f nodata.yaml` plans
    `rebuild: build context changed` alone, and `hvm inspect demo` shows
    `"data_create_pending": false`, the dropped disk taking its pending
    hook with it. `hvm apply -f hvm.yaml` plans
    `rebuild: build context changed` and `start`, prints
    `hvm: on_data_create 1/1: date > ~/made` after `apply: start`, and
    `hvm inspect demo` shows `"data_create_pending": false`.
103. `hvm exec --workdir '~/' demo -- pwd` prints `/root`, the quotes
    keeping the local shell from expanding the `~`, and
    `hvm exec --workdir '~/nope' demo -- pwd` fails with
    `hvm: dir /root/nope: stat /root/nope: no such file or directory`,
    exit 125.
104. `hvm inspect demo` shows `"agent_protocol": 11`, recorded by the
    rebuild check 97's first apply made and by every rebuild since.
105. After `sudo scripts/install.sh`, in `/tmp/hvm-build` with `demo`
    running as check 104 left it, its default user root and its memory
    2048 MiB, booted before the install: `hvm inspect demo` ends with a
    `memory` object holding `host_mib` and `"balloon": false` alone, and
    `hvm reclaim demo` fails with
    `hvm: wrong workspace state: no balloon device: stop and start demo`,
    exit 1. `hvm stop demo; hvm start demo`, then `hvm inspect demo` shows
    a `memory` object with `"balloon": true`, the four `guest_` figures
    and a `host_mib` below 2048, and
    `hvm exec demo -- sh -c 'dmesg | grep -c "Free page reporting enabled"'`
    prints `1`.
106. Note `host_mib` in `hvm inspect demo`, then
    `hvm exec demo -- dd if=/dev/zero of=/dev/shm/x bs=1M count=800 status=none`,
    and `hvm inspect demo` shows `host_mib` about 800 higher;
    `hvm exec demo -- rm /dev/shm/x`, and within 15 s, no command given,
    `hvm inspect demo` shows `host_mib` back within 100 of the first
    reading.
107. `hvm exec demo -- sh -c 'dd if=/dev/zero of=/var/tmp/big bs=1M count=1200 status=none && cat /var/tmp/big >/dev/null'`,
    then `hvm inspect demo` shows `guest_cache_mib` of at least 1000;
    `hvm reclaim demo` prints `reclaimed N MiB from demo` with N of at
    least 700, exit 0; `hvm inspect demo` then shows `host_mib` lower by
    about N and `guest_total_mib` as before; a second `hvm reclaim demo`
    prints `nothing to reclaim from demo`, exit 0.
108. Check 107's first command fills the cache again and `hvm inspect demo`
    gives the `host_mib` before, then
    `sudo mkdir -p /etc/systemd/system/hvmd.service.d && printf '[Service]\nExecStart=\nExecStart=/opt/hvm/bin/hvmd --reclaim-below-mib 1000000\n' | sudo tee /etc/systemd/system/hvmd.service.d/reclaim.conf && sudo systemctl daemon-reload && sudo systemctl restart hvmd`;
    within 15 s, no command given, `journalctl -u hvmd -n 20 --no-pager`
    shows `msg="memory reclaim" below_mib=1000000` and a
    `msg="reclaimed memory"` line with `name=demo` and its `freed_mib`, and
    `hvm inspect demo` shows `host_mib` down from before by about that many
    MiB.
    `sudo rm /etc/systemd/system/hvmd.service.d/reclaim.conf && sudo systemctl daemon-reload && sudo systemctl restart hvmd`,
    after which `journalctl -u hvmd -n 20 --no-pager` shows
    `msg="memory reclaim"` with a `below_mib` of 15% of the host's memory.
109. `hvm suspend demo && hvm start demo`, the start resuming it;
    `hvm inspect demo` shows `"balloon": true`, the snapshot having
    carried the device; check 107's first command fills the cache again,
    and `hvm reclaim demo` prints `reclaimed N MiB from demo`, exit 0.
    `hvm exec demo -- rm /var/tmp/big`.
110. `hvm stop demo`, then `hvm reclaim demo` fails with
    `hvm: wrong workspace state: workspace is stopped`, exit 1;
    `hvm start demo`.
111. From the repository root, `export GITHUB_TOKEN=x`, then
    `hvm create -f examples/ubuntu/hvm.yaml --name demo-2` prints
    `created demo-2 (<id>)`, and `hvm ls` lists `demo` and `demo-2`;
    `hvm start demo-2`, then
    `hvm exec demo-2 -- sh -c 'hostname; echo $HVM_WORKSPACE'` prints
    `demo-2` twice.
    `rm -rf /tmp/hvm-name && cp -r examples/ubuntu /tmp/hvm-name && sed -i '/^name:/d' /tmp/hvm-name/hvm.yaml`,
    then `hvm apply --dry-run -f /tmp/hvm-name/hvm.yaml` fails with
    `hvm: /tmp/hvm-name/hvm.yaml: name: must match ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$, got ""`,
    exit 1, and `hvm apply --dry-run -f /tmp/hvm-name/hvm.yaml --name demo-2`
    prints `plan for demo-2:` and `  secrets: 1 declared` alone, exit 0:
    the copy's build context has the digest `demo-2` was built from.
    `hvm resize -f /tmp/hvm-name/hvm.yaml --name Demo` fails with
    `hvm: --name: must match ^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$, got "Demo"`,
    exit 2, as does `hvm apply -f /tmp/hvm-name/hvm.yaml --name ""` with
    `got ""`. `hvm rm --force demo-2`, after which `hvm ls` lists `demo`
    alone and `hvm inspect demo` shows it untouched, `running`.
112. From the repository root, `export GITHUB_TOKEN=x`, then
    `hvm apply --dry-run -f examples/ubuntu/hvm.yaml --name demo-2`, with
    no workspace `demo-2`, prints `plan for demo-2:`,
    `  create: no such workspace` and `  start`, exit 0, and names `demo`
    nowhere, though the YAML says `name: demo`.
    `hvm apply -f examples/ubuntu/hvm.yaml --name demo-2` prints the same
    plan, `apply: create`, the build, `created demo-2 (<id>)`,
    `apply: start`, `started demo-2` and `applied demo-2`, exit 0;
    `hvm ls` lists `demo` and `demo-2`, both `running`. A second
    `hvm apply --dry-run -f examples/ubuntu/hvm.yaml --name demo-2` prints
    `plan for demo-2:` and `  secrets: 1 declared` alone.
    `hvm rm --force demo-2`, after which `hvm ls` lists `demo` alone,
    `running`.
