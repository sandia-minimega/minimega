---
description: Launch Linux guests in Firecracker microVMs, configure disks, networks, and cc over vsock, save and clone VMs, and run many VMs on one host.
status: new
---

# Firecracker VMs

minimega can launch Linux guests as `firecracker` type VMs, which run in
[Firecracker](https://firecracker-microvm.github.io/) microVMs instead of
QEMU. Firecracker boots a Linux kernel directly and gives the guest a handful
of virtio devices and little else, so VMs boot quickly and use little memory.
Each Firecracker process also runs under the Firecracker jailer, in its own
chroot, cgroup, and network namespace, and as its own unprivileged user. That
makes Firecracker VMs a good fit for experiments with lots of small Linux
nodes, and for guests that run code you don't trust.

Firecracker VMs attach to the same Open vSwitch VLANs as the other VM types, so
one experiment can mix them. `vm launch`, `vm start`, `vm stop`, `vm kill`,
`vm flush`, and `vm info` work the same way, as do tags, namespaces, and the
scheduler. The main differences from KVM VMs: you supply the guest kernel,
there is a serial console but no VNC, and cc runs over vsock.

## A quick example

A Firecracker VM needs a guest kernel and, usually, a disk. Say we have a
kernel `vmlinux` and a root filesystem image `rootfs.ext4` in the files
directory, on a host that meets the [host requirements](#host-requirements):

```minimega
clear vm config
vm config kernel vmlinux
vm config disks rootfs.ext4
vm config memory 256
vm config net LAN

vm launch firecracker fc[1-100]
vm start all
```

This launches 100 VMs from one image. As with KVM VMs in snapshot mode, the
image itself is never written, and each VM gets a copy-on-write copy of it.
`vm launch` leaves the VMs in `BUILDING`, and `vm start` boots them.

There is no BIOS and no boot loader. Firecracker loads the kernel itself, so a
boot loader in the image is never used, and the kernel or its initrd needs the
virtio drivers. `rootfs.ext4` is a bare filesystem with no partition table, so
minimega makes it the root device, but an image with partitions needs a `root=`
argument (see [Kernel and boot arguments](#kernel-and-boot-arguments)).

If you don't have a kernel and an image at hand, the
[minimal guest](https://github.com/sandia-minimega/minimega/blob/master/misc/firecracker/guest/README.md)
in `misc/firecracker/guest` builds both: a small kernel, and a BusyBox root
image with miniccc.

## Host requirements

On top of the usual minimega dependencies, a host that runs Firecracker VMs
needs:

- x86_64 Linux with `/dev/kvm`. The Firecracker project tests its releases on
  the host kernels 5.10, 6.1, and 6.18.
- The `firecracker` and `jailer` binaries, v1.17.0 or later and both the same
  version. Use the static binaries from a
  [Firecracker release](https://github.com/firecracker-microvm/firecracker/releases).
- `losetup`, `dmsetup`, `/dev/loop-control`, and `/dev/mapper/control`, for
  device-mapper snapshots and for `vm config inject`.
- `setfacl`, for disks with `vm config snapshot false`.

minimega runs the jailer as root, so the group and other users must not be able
to write to the binaries, the Firecracker directory, any of their parent
directories, or `/var/run/netns`. A launch fails if they can.

The minimega Docker image already includes Firecracker and the jailer. The
[Docker guide](https://github.com/sandia-minimega/minimega/blob/master/docker/README.md#firecracker-vms)
has the build arguments that set the version.

minimega logs what it finds on the host at startup and when you run `check`,
including a `firecracker host tuning` warning for each host setting that slows
down a host with many VMs. The
[Host settings](https://github.com/sandia-minimega/minimega/blob/master/docker/README.md#host-settings)
section of the Docker guide has the fixes. Firecracker is optional, so these
checks only warn, and they only look at `firecracker` and `jailer` in `$PATH`.
`vm launch` checks the binaries that `vm config firecracker-path` and
`vm config jailer-path` name, and fails if something is wrong.

### The Firecracker directory

Firecracker VMs keep their files under `-firecracker-dir`, which is
`/var/lib/minimega/firecracker` by default:

| Directory | Contents |
|---|---|
| `cache` | The image cache: a raw copy of each disk image, kernel, and initrd. |
| `vm/<ID>` | The instance directory of each VM. The usual `<base>/<ID>` is a link to it. |
| `jail` | The jail of each VM. minimega builds it at launch and removes it when the Firecracker process exits. |

The filesystem decides how minimega makes the VM disks: reflink copies where
the filesystem has reflink (XFS, btrfs), and device-mapper snapshots where it
doesn't (ext4). The directory must be on one filesystem, and not on a `nodev`
or `noexec` mount, because the jailer creates device nodes in the jail and runs
Firecracker from there. Keep the path short, too: a Unix socket path in a jail
must be shorter than 108 bytes, and a longer one fails the launch.

### Startup flags

| Flag | Environment variable | Default | Use |
|---|---|---|---|
| `-firecracker-dir` | `MM_FIRECRACKER_DIR` | `/var/lib/minimega/firecracker` | The Firecracker directory. |
| `-firecracker-uid-base` | `MM_FIRECRACKER_UID_BASE` | `2000000000` | The first uid and gid of the Firecracker processes. Each one runs as the base plus its VM ID. |
| `-firecracker-launch-parallel` | `MM_FIRECRACKER_LAUNCH_PARALLEL` | `0` | How many VMs `vm launch` works on at the same time. `0` is the number of CPUs. |
| `-firecracker-start-parallel` | `MM_FIRECRACKER_START_PARALLEL` | `0` | How many VMs `vm start` boots at the same time. `0` is the number of CPUs. |

The Firecracker processes use the 65536 IDs from the uid base up, and VMs
restored from the same save share a gid from the 65536 below it. minimega warns
at startup if `/etc/passwd` or `/etc/group` has an ID in either range.

Two minimega instances on one host each need their own `-firecracker-dir` and
`-firecracker-uid-base`. Otherwise VMs with the same ID get the same jail and
uid, and each instance kills the Firecracker VMs of the other when it starts.

## Configuration

Firecracker VMs use the common `vm config` fields, plus `kernel`, `initrd`,
`append`, and `disks` from the KVM fields. `vcpus` can be 1 to 32. The
[VM config reference](vm-config-reference.md#firecracker) lists the fields that
are only for Firecracker VMs.

### Disks

`vm config disks` takes the same images as for KVM VMs. Firecracker only reads
raw images, so minimega converts anything else.

With `snapshot true` (the default), every VM gets its own disk and the image is
never written. The first launch puts a raw copy of the image in the cache.
Each VM then gets a reflink copy of it, or a device-mapper snapshot where there
is no reflink, so a VM only uses disk space for what its guest writes. A host
that can do neither makes a full sparse copy for each VM. An image with a
backing file, like the ones `disk snapshot` makes, also works but launches
slower, because minimega merges it with its backing file for every VM.

If you change an image, the next launch caches it again as a new entry.
`disk cache` lists the entries, and `disk cache clear` removes the ones that no
VM is using.

With `snapshot false`, the VM writes to the image itself, which must be raw. As
with KVM VMs, no other VM can then use that image.

The cache mode `unsafe` selects Firecracker's `Unsafe` cache type, and any
other mode selects `Writeback`.

### A shared read-only root image

For many identical VMs, the cheapest disk is one that they all share. Add `ro`
to the diskspec:

```minimega
vm config disks rootfs.squashfs,ro
vm config firecracker-scratch 64M
```

All the VMs then read the same cached file. There is no copy, loop device, or
device-mapper target for each VM, and the host page cache holds the image only
once. The image can't have a backing file, and `snapshot` doesn't apply to it.
For guests that need somewhere to write, `firecracker-scratch` adds an empty
writable disk after the other disks. It is a sparse file, so it only uses the
blocks that the guest writes. The minimal guest boots this way.

### Injecting files

`vm config inject` copies files into the first disk of each VM at launch, or
deletes files from it. It changes the VM's own disk, never the image:

```minimega
vm config inject 1 miniccc:/usr/local/bin/miniccc
vm config inject delete 1 /etc/motd
```

The number is the partition. Use 0 for a disk that has a filesystem and no
partition table. Injecting needs `snapshot true` and a first disk without `ro`.

### Kernel and boot arguments

`vm config append` is the kernel command line. minimega adds `console=ttyS0`,
`reboot=k`, and `panic=1` unless you set them yourself. A `reboot=` value other
than `k` fails the launch, because `reboot=k` is what makes a guest reboot stop
the VM.

Without a `root=` argument, the first disk is the root device, which is what
you want for a bare filesystem image. For an image with a partition table, set
`root=` yourself, for example `root=/dev/vda1`. minimega then adds `rw` unless
you gave `ro` or `rw`.

The command line must be shorter than 2048 bytes, and Firecracker uses about 30
of them for each device.

The guest kernel needs these options, built in or as modules in the initrd:

| For | Kernel options |
|---|---|
| All VMs | `CONFIG_ACPI`, `CONFIG_PCI`, `CONFIG_KVM_GUEST`, `CONFIG_VIRTIO_MMIO`, `CONFIG_VIRTIO_BLK`, `CONFIG_VIRTIO_NET`, the 8250 serial console, and the driver of the root filesystem |
| cc | `CONFIG_VIRTIO_VSOCKETS` |
| `firecracker-entropy` | `CONFIG_HW_RANDOM_VIRTIO` |
| `vm shutdown` | `CONFIG_SERIO_I8042` and `CONFIG_KEYBOARD_ATKBD` |
| `firecracker-pci` | `CONFIG_PCI_MSI`, `CONFIG_PCI_MMCONFIG`, and `CONFIG_VIRTIO_PCI` |

A distribution kernel builds some of these as modules, so boot it with its
initrd (`vm config initrd`). The minimal guest has a configuration fragment for
a small kernel that needs no initrd.

### Device limit

A Firecracker VM can have at most 17 devices. Every disk (`ro` disks and the
scratch disk included) and every NIC counts as one, and so do the vsock device
(`backchannel`) and the entropy device (`firecracker-entropy`), which are both
on by default. `vm config firecracker-pci true` raises the limit to 31, but the
guest kernel must then support PCI. When a VM needs too many, `vm launch` fails
and shows the count:

```text
VM web1 needs 19 devices (2 disks, 15 NICs, vsock, entropy); the limit is 17 without firecracker-pci
```

### Ignored and unsupported settings

`vm config` keeps its values across launches, so settings for another VM type
are often still there when you launch Firecracker VMs. Start with
`clear vm config`.

`vm launch` fails for these:

- `cdrom`, `serial-ports`, and `virtio-ports`
- `state` (use `firecracker-snapshot` instead)
- bonds, and a NIC with QinQ
- no kernel, or fewer than 1 or more than 32 vCPUs
- white space in `firecracker-path`, `jailer-path`, or `firecracker-snapshot`

minimega ignores the other KVM fields (`qemu`, `cpu`, `machine`, `vga`,
`qemu-append`, and so on), a disk interface or NIC driver other than virtio,
the container and Android settings, and `optimize hugepages`. It logs a warning
for each one that is not at its default.

## VM lifecycle

Firecracker VMs follow the usual [VM lifecycle](vm-lifecycle.md), with a few
differences.

A guest reboot stops the VM: the Firecracker process exits and the VM goes to
`QUIT`. `vm start` then boots it again from the same disk, with whatever the
guest wrote to it. Firecracker has no ACPI power-off, so what a power-off in
the guest does is up to the guest kernel and its init.

A guest kernel panic puts the VM in `ERROR`, with `guest kernel panic` in the
`error` tag. So does a Firecracker process that exits with an error, and the
tag then has the exit status and the last lines of the Firecracker log.

`vm flush` removes everything the VM had on the host, its disks included, and
leaves the image cache. In `vm info`, Firecracker VMs have values in the
`append`, `disks`, `kernel`, `initrd`, and `pid` columns, and `vnc_port` is
empty.

### Shut down, reset, and export disks

`vm shutdown <vm target>` sends Ctrl-Alt-Del to the guest of each running VM.
A guest normally reboots in response, which puts the VM in `QUIT`. The guest
kernel needs the i8042 and AT keyboard drivers, and the Firecracker CI kernels
don't have them. `vm shutdown` also works for KVM VMs, where it sends an ACPI
power button event.

`vm reset-disk <vm target>` builds the disks of a VM in `QUIT` or `ERROR`
again, the way `vm launch` did: the guest's changes are gone, the injects are
applied again, and the scratch disk is empty. The VM must have `snapshot true`.

`vm export-disk <vm name> <dst> [raw,qcow2]` writes the first disk of a
`RUNNING`, `PAUSED`, or `QUIT` VM to a new image file, qcow2 by default. A
running VM is paused only while minimega takes a copy-on-write copy of the
disk, so the image is crash-consistent. If the disk is not a device-mapper
snapshot and the Firecracker directory has no reflink, there is no such copy,
and minimega refuses to export a running VM: `vm stop` or `vm kill` it first.
The export finishes in the background, and `vm export-disk` with no arguments
shows its progress, like `vm save` does.

### Console and logs

A Firecracker VM has one serial port, its console, which you can read but not
type into. The output goes to `console.log` in the instance directory, and
`vm serial <vm name>` returns the last 64 KiB of it. The `bytes` argument of
`vm serial` sets a different size.

`console.log` stops at 16 MiB. Each launch starts a new one and keeps the old
one as `console.log.1`. `firecracker.log` (the log of the Firecracker process,
at most 4 MiB) and `jailer.log` are in the same directory.

## Command and control over vsock

A Firecracker VM has no virtio-serial port, so cc uses vsock instead, a channel
between the host and the guest that stays off the experiment network. With
`vm config backchannel true`, the default, minimega adds a vsock device to the
VM. Start miniccc in the guest with:

```bash
miniccc -family vsock -port 9002
```

minimega knows which VM is at the other end, so it gives miniccc the UUID of
the VM, and a guest can't connect as another VM. The guest opens the
connection, and miniccc reconnects by itself after a reboot, a restore, a
memory dump, or a save. `vm config vsock-cid` sets the CID of the guest, but
each VM has its own vsock device, so all VMs can use the same CID.

Firecracker VMs get the `strict` cc policy by default, and the other VM types
get `legacy`. With `strict`, minimega refuses tunnel requests from the guest,
except for a reverse tunnel that you made for that VM with `cc rtunnel`. The
tunnels that you make with `cc tunnel` still work. `vm config cc-policy` sets
the policy (see
[Tunnel requests from the guest](cc.md#tunnel-requests-from-the-guest)). The
[client limits](cc.md#client-limits) of cc also apply.

## Memory dumps

`vm memory-dump <vm name> <file> [elf,raw]` writes the guest memory of a
running or paused VM to a file. `elf`, the default, is an ELF core file with
one `PT_LOAD` segment for each range of guest physical memory, and no notes
with the CPU registers. `raw` is for Firecracker VMs only. It is the memory
file of a Firecracker snapshot, and minimega also writes `<file>.json` with the
address, size, and file offset of each memory region.

A running VM is paused while Firecracker writes out its memory, which takes
longer the more memory it has. An `elf` dump also needs disk space for two
copies of the guest memory for a short time.

The dump resets the guest's vsock connections, so any cc command, file
transfer, or tunnel in progress fails, and miniccc then reconnects.
`vm memory-dump` with no arguments shows the progress of the dumps.

## Save and restore

`vm save <vm name> <filename>` saves a running or paused VM: minimega pauses
it, Firecracker writes a full snapshot, and minimega copies the writable disks.
As with a KVM VM, the VM stays `PAUSED` until you `vm start` it. The files are
not the same as for a KVM save, though:

- `<filename>.state`: the Firecracker state file.
- `<filename>.mem`: the guest memory, as large as the memory of the VM.
- `<filename>.hdd`: the first disk, as a raw image. Other writable disks go to
  `<filename>.hdd<N>`, and the scratch disk to `<filename>.scratch`. Disks with
  `ro` are not copied.
- `<filename>.json`: a description of the saved VM, which a restore checks the
  configuration and the host against. minimega writes it last.

`vm save` returns before the files are complete, so wait until `vm save` with
no arguments shows `completed`. Like a memory dump, a save resets the guest's
vsock connections, and `vm info` blocks while the snapshot is taken.

To restore the VM, give a new VM the same configuration, with the saved disks
in place of the originals, and set `vm config firecracker-snapshot`. For a VM
that was saved to `day1`:

```minimega
clear vm config
vm config kernel vmlinux
vm config disks day1.hdd
vm config memory 256
vm config net LAN
vm config firecracker-snapshot day1

vm launch firecracker fc0
vm start fc0
```

`vm launch` loads the snapshot, and `vm start` resumes the guest. The launch
first checks the configuration and the host against `<filename>.json`, and
fails if they differ. A wrong disk path only logs a warning, though, so take
care with `vm config disks`: keep the disks in the same order, leave each `ro`
disk as it was, and replace each writable disk with its file from the save.
Keep `vm config kernel` set too, because after a guest reboot `vm start` boots
the VM from its disk with that kernel and does not load the snapshot again. The
restored VM gets the MACs of the saved VM, unless it is a [clone](#clones).

`ns save` saves every running or paused Firecracker VM this way, waits for the
files, and writes a launch script that restores them. Firecracker VMs in other
states are saved as configuration only.

A save has some limits:

- It only loads on the same kind of host: the same architecture, CPU model, and
  host kernel. The Firecracker binary must also be able to read its snapshot
  format, which usually changes with a Firecracker upgrade.
- `vm config inject` can't be used with a restore.
- Don't change or remove the files while a restored VM exists, because the VM
  uses `<filename>.mem` for as long as it lives. Saving to the same name again
  is safe: it replaces the files and does not write into them.
- The guest's TCP sessions with other nodes break, and its clock is behind
  until something sets it, for example NTP.
- Every restore of a save has the same MACs, IP addresses, hostname, and
  secrets in memory, and so does the saved VM if you start it again. Don't run
  two of them on one VLAN. Use clones instead.

### Clones

A clone is a VM that restores a save and then gets its own MACs and hostname,
so you can start many VMs from one saved VM. Set
`vm config firecracker-clone true` along with `vm config firecracker-snapshot`.
For example, save `src`:

```minimega
vm save src base
```

When `vm save` shows `completed`, start 100 clones of it:

```minimega
vm kill src

clear vm config
vm config kernel vmlinux
vm config disks rootfs.squashfs,ro
vm config memory 64
vm config net LAN
vm config firecracker-snapshot base
vm config firecracker-clone true

vm launch firecracker clone[1-100]
vm start all
```

minimega gives each clone its identity through cc. `vm launch` creates the NICs
disconnected, so a clone that still has the MACs and the hostname of `src`
isn't on a VLAN yet. After `vm start`, once miniccc in the clone connects,
minimega runs a command in the guest that sets the configured MAC on each NIC
(a random one here, because `vm config net` gives none) and sets the VM name as
the hostname. Then it connects each NIC to its VLAN. If `udhcpc` runs in the
guest, minimega also runs it once on each NIC, to get a lease for the new MAC.

The `clone_identity` tag shows how that went: `pending`, then `ok` or an error
message. minimega waits up to 120 seconds for miniccc, and then up to 120
seconds for the command. After an error, the NICs stay disconnected. Fix the
guest and connect them with `vm net connect`, or `vm kill` and `vm start` the
clone, which boots it from its disk with the configured MACs and connects the
NICs. `vm save` and `ns save` refuse a clone until its `clone_identity` is
`ok`, or until you `vm kill` and `vm start` it, even if you connected the NICs
by hand.

A clone needs:

- `vm config backchannel true`, and miniccc in the guest
- `sh`, `ip`, `hostname`, and `/sys/class/net` in the guest, which the minimal
  guest has
- a VM name of 64 bytes or less (the hostname is its first 63 bytes)
- a saved VM without static IP addresses, because each clone keeps them. Use
  `udhcpc`, or set the addresses through cc.

Clones share memory on the host: Firecracker maps `<filename>.mem` as private
memory, so the pages that a clone doesn't change are in the host page cache
only once. Clones also share the secrets in the memory of the saved VM,
although Linux 5.18 and later guests use VMGenID to reseed their random number
generator after a restore.

While VMs use a save, `<filename>.state` and `<filename>.mem` belong to
`root:<gid>` with mode `0640`, where `<gid>` is the gid that those VMs share.
They go back to `root:root` and `0600` when the last of the VMs is flushed.

## Unsupported features

Firecracker VMs have no graphics device, so there is no VNC and no
`vm screenshot`. `vm cdrom`, `vm hotplug`, `vm qmp`, and `vm net bond` don't
work either, and neither does `vm net add`, because a VM gets all its NICs at
launch. These commands return an error when you name a Firecracker VM, and
skip the Firecracker VMs when the target is a wildcard. `vm net connect` and
`vm net disconnect` work as usual.

`optimize ksm` has no effect on Firecracker VMs.

## Restarts, nuke, and clusters

Firecracker VMs don't survive a restart of minimega. At each start, minimega
kills and removes the Firecracker VMs that an earlier process with the same
`-base` or `-firecracker-dir` left, and keeps the image cache. It does this
before it accepts commands and before `-recover` runs, so `-recover` can't
bring them back. For the same reason, don't use `-force` while a minimega
process with the same `-base` runs: the new process kills the Firecracker VMs
of the old one.

Under the systemd service, the VMs are in the cgroup of the service and stop
with it, even after a minimega crash. A minimega that you started by hand
leaves its VMs running after a crash, until its next start.

`nuke` kills the Firecracker VMs of this minimega instance and removes
everything they had on the host, except the image cache.

In a cluster, each host that can get a Firecracker VM needs the Firecracker and
jailer binaries. The scheduler doesn't know which hosts have them.

## Many VMs on one host

`vm launch` and `vm start` work on Firecracker VMs in parallel, limited by
`-firecracker-launch-parallel` and `-firecracker-start-parallel` (the number of
CPUs by default). A start limit far above the number of CPUs doesn't boot the
VMs faster: the guests that boot use the host CPUs, so each boot request only
gets slower, and a request times out after 60 seconds.

After each `vm launch` of Firecracker VMs, minimega logs one line:

```text
minifire: <N> microVMs lit in <time> (disk p50/p95 <t>/<t>, network p50/p95 <t>/<t>, vmm p50/p95 <t>/<t>; waits p95 <t>)
```

The line gives the time for the whole batch, and the median and 95th
percentile times of the three launch stages: the disks, the network, and the
jail with its Firecracker process. `waits` is the time that launches waited
for a stage. At the debug level, minimega also logs the times of each VM.

For a host with many VMs:

- Boot the VMs from a
  [shared read-only root image](#a-shared-read-only-root-image) if you can.
- Apply the
  [host settings](https://github.com/sandia-minimega/minimega/blob/master/docker/README.md#host-settings)
  from the Docker guide.
- Set the open file limit of minimega to 100000 or more.
- Make sure that the host has memory for all the guests, plus a little for
  each Firecracker process.
- On ext4, expect one loop device for each cached image and one more for each
  VM disk.

With nested KVM on Intel CPUs, many Firecracker VMs that boot at the same time
can fail with `KVM_EXIT_FAIL_ENTRY`. The
[Firecracker functional tests](https://github.com/sandia-minimega/minimega/blob/master/tests/firecracker/README.md)
have a launch rate check that you can run on your own host.

## What happens at launch

`vm launch` makes the disks, then creates a network namespace for the VM, with
a veth pair for each NIC. The host end gets a minimega tap name and goes on the
OVS bridge as an access port of the VLAN, so packet capture, QoS, and tap
statistics work as they do for containers. The other end goes into the
namespace, where a tc redirect connects it to a tap for Firecracker. minimega
holds the namespaces open without a name, so `ip netns list` doesn't show them.

Then minimega builds the jail, puts the disks, the kernel, and the initrd into
it, and runs the jailer. The jailer makes the chroot, enters the network
namespace and the cgroup, drops to the uid of the VM, and runs Firecracker.
minimega configures the VM through the API socket of Firecracker and leaves it
in `BUILDING`.

## See also

- [VM types](vmtypes.md)
- [VM lifecycle](vm-lifecycle.md)
- [VM config reference](vm-config-reference.md#firecracker) for every
  Firecracker field
- [Command and Control (cc)](cc.md)
- [Saving and restoring experiments](save-restore.md)
- [Running in Docker](docker.md)
- References:
    - [`vm launch`](../reference/minimega.md#vm-launch)
    - [`vm save`](../reference/minimega.md#vm-save)
    - [`vm reset-disk`](../reference/minimega.md#vm-reset-disk)
    - [`vm export-disk`](../reference/minimega.md#vm-export-disk)
    - [`vm memory-dump`](../reference/minimega.md#vm-memory-dump)
    - [`vm config inject`](../reference/minimega.md#vm-config-inject)
    - [`disk`](../reference/minimega.md#disk)
