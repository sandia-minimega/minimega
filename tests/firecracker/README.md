# Firecracker functional tests

These scripts boot real Firecracker VMs through minimega and check the VM
lifecycle, the network, cc over vsock, the disk paths, save and restore, and
that nothing is left behind on the host.

The [Firecracker workflow](../../.github/workflows/firecracker.yml) runs them
on a hosted x86_64 Ubuntu 24.04 runner, once with the Firecracker directory on
XFS, where each VM gets a reflink copy of the cached disk, and once on ext4,
where each VM gets a device-mapper snapshot. It installs Firecracker v1.17.0,
downloads a guest kernel and an Ubuntu root filesystem from the Firecracker CI
artifact bucket, and builds the
[minimal guest](../../misc/firecracker/guest/README.md). Every run uploads the
minimega log, the VM logs, and the state of the host as an artifact.

## What smoke.sh checks

`smoke.sh` runs against a running minimega and prints the number of each check
as it goes.

| Check | What it covers |
|---|---|
| 1 | `check` reports the Firecracker and jailer versions and the filesystem of the Firecracker directory. |
| 2-4 | Three VMs boot from a qcow2 image, answer ping, and connect to cc over vsock. `cc exec`, `cc send`, and `cc recv` work. |
| 5-7 | Stop and resume, kill and relaunch, and the console logs. |
| 8 | The three VMs share one cached image, as reflink copies on XFS or device-mapper snapshots on ext4. |
| 9 | `snapshot false` refuses an image that another VM uses, and a qcow2 image. |
| 10 | `vm config firecracker-inject` into a partitioned raw image, `vm memory-dump`, and `vm save` followed by a restore with `vm config firecracker-restore`. |
| 11-12 | `vm info` still answers during a launch of 20 VMs. After `vm kill all` and `vm flush`, no host objects are left. |
| 13 | The `minifire` command. |
| 14 | Ten VMs boot from one read-only squashfs image through hard links, half of them with a `firecracker-scratch` disk. |
| 15 | The [launch rate](#launch-rate) of `RATE_VMS` VMs. |
| 16 | Five clones of one saved VM get their own MAC, hostname, and uid, and share the memory file of the snapshot. |
| 17 | After a `SIGKILL`, a minimega started with `-force` cleans up what the old Firecracker VMs left and leaves other instance directories alone. |
| 18 | `nuke` removes the Firecracker host objects, also the ones that belong to no VM, and keeps the image cache. |

### Launch rate

Check 15 launches `RATE_VMS` VMs (default 100) from the minimal guest with a
read-only root, 64 MiB of memory, and no NIC, so it measures the disk, jail,
and boot steps without the network setup. Every VM must print `init: ready` on
its console within 240 seconds. The check prints the
`minifire: N microVMs lit in ...` line from the minimega log, which has the
time of each launch stage, and the launch rate in VMs per second. Then it does
the same with 20 VMs that have one NIC each, to set up many taps and OVS ports
at once.

The workflow sets `RATE_VMS` to 25. GitHub Actions can run the job on Azure or
on AWS ([changelog](https://github.blog/changelog/2026-10-28-github-actions-adds-multi-cloud-compute-to-improve-reliability/)),
and on the AWS-hosted runners, which use nested KVM on Intel CPUs, many VMs
booting at once can fail with `KVM_EXIT_FAIL_ENTRY`. 100 VMs pass on the
Azure-hosted runners.

## What service.sh checks

`service.sh` starts minimega as a transient systemd unit with the same
`Delegate=yes`, `KillMode=control-group`, and `TimeoutStopSec=5` as
[`misc/daemon/minimega.service`](../../misc/daemon/minimega.service). It
checks that the Firecracker processes run in cgroups below the unit, that
systemd stops them when minimega gets a `SIGKILL` and when the unit stops, and
that the next minimega cleans up what the killed one left.

## Run the tests on a Linux host

Use a Linux host with KVM that you don't mind changing. The tests run as root
and create taps, network namespaces, loop devices, and device-mapper targets.

1. Install the packages:

   ```bash
   sudo apt-get install build-essential dnsmasq iproute2 isc-dhcp-client libpcap-dev \
     ntfs-3g openssh-client openvswitch-switch qemu-kvm qemu-utils squashfs-tools \
     e2fsprogs xfsprogs acl dmsetup fdisk iputils-ping binutils
   ```

2. Install `firecracker` and `jailer` v1.17.0 in `/usr/local/bin`, owned by
   `root` with mode `0755`.

3. Make a work directory, and put the guest kernel in it as `vmlinux` and the
   squashfs root filesystem as `rootfs.squashfs`. The workflow file has the
   URLs and the SHA-256 sums.

4. Build minimega and miniccc from the repository root:

   ```bash
   source scripts/env.bash
   go build -o bin/minimega ./cmd/minimega
   CGO_ENABLED=0 go build -o bin/miniccc ./cmd/miniccc
   ```

5. Build the guest images. `prepare-guest.sh` adds miniccc, and a systemd
   unit that starts it over vsock, to the root filesystem:

   ```bash
   sudo MINICCC="$PWD/bin/miniccc" tests/firecracker/prepare-guest.sh <workdir>
   misc/firecracker/guest/build-rootfs.sh <workdir>/minimal --miniccc bin/miniccc
   ```

6. Make the Firecracker directory, `/var/lib/mmfc`. Neither it nor its parent
   directories can be writable by the group or by others, and it can't be on a
   `nodev` or `noexec` mount.

7. Start minimega:

   ```bash
   sudo bin/minimega -nostdin -base /tmp/mm -firecracker-dir /var/lib/mmfc \
     -level debug -logfile /tmp/mm.log &
   ```

8. Run the checks, with `FS` set to the filesystem of `/var/lib/mmfc` (`xfs`
   or `ext4`):

   ```bash
   sudo FS=ext4 tests/firecracker/smoke.sh <workdir>
   ```

9. Run the systemd service checks. They need systemd and cgroup v2, and
   minimega must not be running, which is the case after `smoke.sh`:

   ```bash
   sudo tests/firecracker/service.sh <workdir>
   ```

Run `smoke.sh` against a minimega that has no other VMs. It uses VLAN `LAN`,
the host tap `mmfc_host`, addresses in `172.16.0.0/28` and `172.16.1.0/26`,
and a few files in the minimega files directory, which it removes again.
Checks 17 and 18 restart minimega and then stop it with `nuke`, which also
removes the base directory, so start minimega again before the next run. To
use other paths, set `MM`, `MM_BASE`, `MM_LOG`, `MM_FILES`, `FC_DIR`, and
`MINIMAL`.
