# HVM

HVM boots a Dockerfile as a Firecracker microVM workspace. Phase 1 is a spike,
`hvm-spike up`, that builds the Dockerfile, turns it into an ext4 root disk and
boots it under the Firecracker jailer with the VM's serial console on your
terminal.

## Requirements

A Linux x86_64 host with `/dev/kvm`, cgroup v2, root access, Docker with
buildx, nftables, iproute2, GNU `tar`, `mke2fs` and Go 1.24, plus `iptables`
where Docker is installed (guest traffic is let through its DOCKER-USER
chain). Phase 1 boots Debian and Ubuntu images only.

## Install Firecracker and the guest kernel

```sh
sudo scripts/fetch-firecracker.sh   # firecracker and jailer v1.17.0 -> /opt/hvm/bin
sudo scripts/fetch-kernel.sh        # newest Firecracker CI kernel (>= 6.18) -> /opt/hvm/vmlinux
```

Both scripts are safe to re-run.

## Build and run

```sh
go build -o hvm-spike ./cmd/hvm-spike
sudo ./hvm-spike up -f examples/ubuntu/hvm.yaml \
  --kernel /opt/hvm/vmlinux \
  --firecracker /opt/hvm/bin/firecracker \
  --jailer /opt/hvm/bin/jailer
```

Optional flags: `--workdir` (default `/var/lib/hvm-spike`) holds the build and
the root disk; `--index` (default 0) selects the tap device `hvm<index>`, the
`index`-th /30 of `172.16.0.0/16` and the VM's uid and gid `10000+index`.

You land in a root shell on the guest's serial console. At index 0 the guest
is `172.16.0.2/30` with the host at `172.16.0.1`; it reaches the internet
through NAT.

**Ctrl-] stops the VM.** Every other key, Ctrl-C included, goes to the guest.
`reboot` inside the guest, SIGINT, SIGTERM or SIGHUP (closing the terminal) to
`hvm-spike` also stop it. On exit the spike removes the tap device and the
jail, restores the terminal and prints the build, disk and boot-to-exit times
to stderr.

## What `up` leaves on the host

The tap device and the jail go when the spike exits; these stay, and the next
`up` reuses or replaces them:

- `net.ipv4.ip_forward=1`.
- The nftables table `ip hvm`, which masquerades `172.16.0.0/16`.
- With Docker present, two rules at the top of `DOCKER-USER`:
  `-i hvm+ -j ACCEPT` and
  `-o hvm+ -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT`.
- The Docker image `hvm-build/<name>:user`.
- `/var/lib/hvm-spike/<name>/rootfs.ext4` and `/var/lib/hvm-spike/<name>/provision/`
  (under `--workdir` when given).

File capabilities survive the trip into the guest: `security.capability` on
`/usr/bin/ping` was checked with `debugfs` to survive BuildKit's tar export,
`tar -x` and `mkfs.ext4 -d`.

## Measured boot time

On the development KVM host (Firecracker v1.17.0, kernel 6.18.51, 2 vCPUs,
2 GiB, `FROM ubuntu:24.04`):

| Phase | Time |
| --- | --- |
| Build, first run / cached | 26.1 s / 2.0 s |
| Root disk (extract, finalize, mkfs) | 1.4 s |
| `vmm.Start` to root prompt | 2.5–2.7 s |
| Guest `systemd-analyze` | 0.93 s kernel + 0.98 s userspace = 1.91 s |
| Ctrl-] to spike exit | 0.5–0.7 s |

## Known limitations

- One VM per index, run as root, in the foreground; nothing supervises it. If
  `hvm-spike` is killed with SIGKILL, its Firecracker keeps running (the
  jailer execs into Firecracker as the spike's child). The next `up` with the
  same name and index still boots without manual cleanup, but the old VM
  lingers until `sudo pkill -x firecracker`. Phase 2's hvmd will own VM
  processes as systemd units.
- Firecracker runs in the cgroup of the shell that started the spike; the
  jailer creates no cgroup of its own and sets no resource limits.
- After a VM exits on its own (`reboot` in the guest), the console reader
  stays blocked in its read and would swallow one keystroke; the spike exits
  right away, so this only matters to callers of the `vmm` package.
- Every `up` rebuilds the image and the disk; nothing is kept between runs.
- Debian and Ubuntu images only: other distributions fail the build with
  `hvm: phase 1 supports Debian/Ubuntu images only (found <id>)`.
