---
description: Configure and launch each type of VM that minimega supports, which are KVM virtual machines, containers, Android VMs, and Firecracker microVMs.
---

# VM types

minimega launches four kinds of virtual machine through one `vm config` /
`vm launch` API: QEMU/KVM virtual machines (`kvm`), lightweight full-system
Linux containers (`container`), Android emulator instances (`android`), and
Firecracker microVMs (`firecracker`). Bare-metal firmware guests are a variant
of the `kvm` type. An experiment can mix them.

All types share the configure, launch, start model that
[VM lifecycle](vm-lifecycle.md) describes.

## A quick example

A KVM VM needs at least a disk image (or a kernel and initrd):

```minimega title="example1.mm"
--8<-- "articles/vmtypes/example1.mm"
```

[Download this example](vmtypes/example1.mm){ download="example1.mm" }

The script configures the disk once and launches eleven VMs from it.

## Common configuration

Some fields apply to every VM type: `memory`, `vcpus`, `networks`, `bonds`,
`snapshot`, `uuid`, `backchannel`, `cc-policy`, `tags`, and the scheduler hints
`schedule`, `colocate`, and `coschedule`. The rest are type specific, and
minimega ignores fields that do not apply to the type that you launch. A
Firecracker launch is stricter: it does not support `bonds`, and it fails for
[some KVM fields](firecracker.md#ignored-and-unsupported-settings).

| Type | Fields you will usually set | Details |
|---|---|---|
| `kvm` | One of `disks`, `kernel`/`initrd`/`append`, or `cdrom`. Also `cpu`, `machine`, `vga`, `serial-ports`, `virtio-ports`, `state` | [KVM virtual machines](#kvm-virtual-machines) |
| `kvm` (bare metal) | `baremetal true`, `baremetal-network-driver`, `kernel`, `qemu`, `machine`, `cpu`, `serial-ports`, `backchannel false` | [Bare-metal firmware](#bare-metal-firmware) |
| `container` | `filesystem` (required), `init`, `preinit`, `hostname`, `fifos`, `volume` | [Containers](#containers) |
| `android` | `android-avd` (required), `android-sdk`, `android-emulator`, `android-adb`, `android-avd-dir` | [Android virtual machines](#android-virtual-machines) |
| `firecracker` | `kernel` (required), `disks`, `initrd`, `append`, `firecracker-scratch`, `firecracker-snapshot`, `inject` | [Firecracker microVMs](#firecracker-microvms) |

The [VM config reference](vm-config-reference.md) lists every field
with its type and default.

## KVM virtual machines

`kvm` VMs are QEMU processes. minimega translates the configuration into a QEMU
command line, attaches the network taps to Open vSwitch, and manages QEMU
through its QMP socket.

minimega requires QEMU 1.6 or newer (`check` verifies the installed version).
The QEMU binary defaults to `kvm`. To use another binary, set `vm config qemu`,
for example to `qemu-system-arm` for non-x86 firmware.

### Boot media and disks

A KVM VM boots from one of:

| Boot from | Fields |
|---|---|
| One or more disks | `vm config disks <path>[,<interface>[,<cache>]] ...` |
| A kernel and initrd, which take precedence over disks | `vm config kernel`, `vm config initrd`, and kernel parameters in `vm config append` |
| A CD-ROM image, which becomes the boot device | `vm config cdrom` |

With snapshot mode on (the default), every disk of a VM gets a qcow2 overlay,
so any number of VMs can share one image, and a flush discards the writes. With
`vm config snapshot false`, the VM writes to the image itself, and only one VM
can use it.

To build or change images, see [Disk images and the disk API](disk-images.md),
[Creating VMs from install media](newvm.md), and
[Windows guests](windows.md).

### CPU, machine, and devices

These fields set the virtual hardware of a KVM VM:

| Field | Purpose |
|---|---|
| `cpu`, `machine` | CPU model (default `host`) and machine type that minimega passes to QEMU. Both accept only values that the configured QEMU binary reports (`qemu -cpu help`, `qemu -M help`), and the prompt tab-completes them. |
| `sockets`, `cores`, `threads` | Topology of the `vcpus` that you allocate. |
| `vga` | Display adapter (default `std`). |
| `usb-use-xhci` | An xHCI USB controller instead of an EHCI one (default `true`). It also decides whether `vm hotplug` can attach USB 3.0 drives. |
| `serial-ports <n>` | Serial ports, which appear as `/dev/ttyS<n>` in a Linux guest and as Unix sockets `serial<n>` in the instance directory. `vm serial <name>` reads a bounded snapshot from one. |
| `virtio-ports <n or names>` | Virtio-serial ports, which appear as `/dev/virtio-ports/<name>` in the guest. |
| `backchannel` | The virtio-serial port of the miniccc backchannel (default `true`). See [Command and Control (cc)](cc.md). |
| `qemu-append` | Raw arguments to append to the QEMU command line, for anything that the configuration does not cover. |
| `qemu-override <match> <replacement>` | Rewrites parts of the generated command line before QEMU starts. |

minimega passes no `-rtc` option to QEMU, so the hardware clock of a guest uses
the QEMU default. If a guest needs another clock, add an `-rtc` option with
`vm config qemu-append`.

### What happens at launch

minimega creates the instance directory, the snapshot overlays, and the network
taps. Then it starts QEMU and connects to its QMP socket. If the connection
fails, the VM enters `ERROR` with the output of QEMU in the `error` tag.
Otherwise, the VM stays in `BUILDING` until you `vm start` it.

### QMP access

`vm qmp <name> '<json>'` sends any QMP command to a VM's monitor and returns the
JSON reply. Use it for the rare case where you need something that QEMU offers
and minimega does not expose:

```minimega
minimega$ vm qmp web1 '{ "execute": "query-status" }'
{"return":{"running":true,"singlestep":false,"status":"running"}}
```

!!! warning
    The QMP command `block-commit` writes into the backing image and bypasses
    minimega, so it can corrupt other VMs and snapshots that use the image. To
    persist the writes of a VM in snapshot mode, use `vm save` or the `disk`
    API (see [Disk images and the disk API](disk-images.md)).

The [QEMU QMP reference](https://www.qemu.org/docs/master/interop/qemu-qmp-ref.html)
documents the available commands.

### Trusted Platform Module

You can give a KVM VM a virtual TPM through a socket that
[swtpm](https://github.com/stefanberger/swtpm) provides. Start one swtpm
instance for each VM, with its own state directory and socket, and point the VM
at the socket:

```bash
mkdir -p /var/lib/swtpm/web1
swtpm socket --tpm2 --tpmstate dir=/var/lib/swtpm/web1 \
    --ctrl type=unixio,path=/var/lib/swtpm/web1/swtpm-sock
```

```minimega
vm config tpm-socket /var/lib/swtpm/web1/swtpm-sock
vm launch kvm web1
```

For a TPM 1.2 device, omit `--tpm2`. A software TPM does not give the
guarantees of a hardware module. The
[QEMU TPM documentation](https://www.qemu.org/docs/master/specs/tpm.html)
describes the device in detail.

### Copy and paste

By default, text that you paste into the clipboard of the VNC client is typed
into the guest as keystrokes, and nothing can be copied out. With

```minimega
vm config bidirectional-copy-paste true
```

the clipboard is shared in both directions through a SPICE vdagent channel.
This needs:

- QEMU 6.1 or newer built with the `qemu-vdagent` character device
  (`kvm -chardev help` lists `qemu-vdagent`).
- The SPICE guest agent inside the VM: the `spice-vdagent` package on Linux,
  or the [Windows vdagent](https://www.spice-space.org/download.html) on
  Windows.

See also [VNC](vnc.md).

### Bare-metal firmware

`vm config baremetal true` turns a KVM VM into a minimal QEMU machine for
firmware and RTOS images whose board has no PC hardware. It removes the VNC
display, VGA, USB, CD-ROM, keyboard, RTC, PCI bridge, and virtio backchannel
devices that minimega normally adds. QMP lifecycle control, PID tracking, kernel
loading, serial sockets, and tap networking remain available.

A bare-metal VM must set `vm config kernel` and `vm config backchannel false`,
and it must request any serial ports explicitly. At launch, minimega rejects a
configuration that uses disks, a CD-ROM, saved state, a TPM socket,
virtio-serial ports, or bidirectional copy and paste.

A networked bare-metal VM must name the NIC model of the board with
`vm config baremetal-network-driver` before the model appears in the netspec.
Both the selected machine and the firmware must implement that driver.

This example uses an Arm Cortex-M3 image built for the MPS2 AN385 board of QEMU:

```minimega
vm config qemu /usr/bin/qemu-system-arm
vm config machine mps2-an385
vm config cpu cortex-m3
vm config memory 16
vm config vcpus 1
vm config kernel /absolute/path/RTOSDemo.out
vm config baremetal true
vm config baremetal-network-driver lan9118
vm config backchannel false
vm config serial-ports 1
vm config net 378,52:54:00:12:34:ad,lan9118
vm launch kvm freertos-mps2
vm start freertos-mps2
vm serial freertos-mps2
```

The firmware's first UART is `serial0` in the instance directory, and
`vm serial` reads from it. QEMU's own stdout and stderr go to `qemu.log` in the
instance directory. Firmware that uses Arm semihosting can enable it with:

```minimega
vm config qemu-append -semihosting -semihosting-config enable=on,target=native
```

## Containers

`container` VMs are full-system Linux containers that are built into minimega,
not an external runtime. Each container gets its own PID, network, mount, and
IPC namespaces, a chroot into a root filesystem, cgroup limits, and a reduced
set of root capabilities.

A container needs at least a root filesystem (`vm config filesystem`) with the
usual top-level directories (for example `/dev`, `/proc`, and `/sys`). It also
needs an executable in the filesystem to run as PID 1 (`vm config init`,
default `/init`, which can be a shell script).

The repository ships two ways to build suitable filesystems: busybox-based
ones from `misc/uminiccc/build.bash` and `misc/uminirouter/build.bash`, and
vmbetter configurations `misc/vmbetter_configs/miniccc_container.conf` and
`misc/vmbetter_configs/minirouter_container.conf` (see
[Building images with vmbetter](vmbetter.md)).

### Host requirements

- A kernel with overlayfs, which minimega uses for snapshot mode. Linux 3.18 or
  newer has it built in.
- cgroup v1 or cgroup v2. minimega supports cgroup v1 and cgroup v2, and uses
  the one that is mounted at the path of the `-cgroup` flag (`/sys/fs/cgroup`
  by default). For the packaged service, `MM_CGROUP` in
  `/etc/minimega/minimega.conf` sets the path.

#### cgroup v2

Current linux distributions mount cgroup v2 (the unified hierarchy) by
default. minimega creates a `minimega` cgroup, and one cgroup for each
container in it. It sets `memory.max` and `cpu.max` from the `memory` and
`vcpus` of the container, pauses the container with `cgroup.freeze`, and
attaches an eBPF program to the cgroup that permits the same devices as the
`devices` subsystem of cgroup v1 does.

The `minimega` cgroup is in the cgroup of minimega itself when systemd
delegated that cgroup to minimega, and in the `-cgroup` path otherwise. The
cgroup of [Firecracker VMs](firecracker.md), `minimega-fc-<instance>`, is next to
it.

- **systemd.** `misc/daemon/minimega.service`, which the deb and rpm packages
  install, sets `Delegate=yes`, and systemd 244 or newer marks the cgroup of
  such a service with the `trusted.delegate` extended attribute. minimega then
  moves its own processes to a child cgroup `init` and creates the `minimega`
  cgroup next to it, for example
  `/sys/fs/cgroup/system.slice/minimega.service/minimega/<vm id>`. The
  containers are part of the service, and systemd stops them with it, also
  after minimega crashed (`KillMode=control-group`), as on cgroup v1.
  minimega looks for the attribute on its own cgroup. When its own cgroup is
  `init`, minimega also looks on the parent, if the parent enables the `cpu`
  and `memory` controllers for its children. Thus a minimega that starts again
  in `init`, for example after a crash, uses the same `minimega` cgroup, and
  the `nuke` command finds the old containers. With `DelegateSubgroup=` set to
  a name other than `init`, systemd starts minimega in a child of the
  delegated cgroup, so minimega uses the `-cgroup` path.
- **Docker.** The minimega Docker image moves the processes of its Docker
  container to a child cgroup `init` when it starts and sets `-cgroup` to the
  cgroup of the Docker container: the root of its cgroup namespace, or its
  cgroup on the host with `--cgroupns host`. The containers stop with the
  Docker container.

On cgroup v2, minimega requires:

- linux 5.2 or newer
- the `cpu` and `memory` controllers in `cgroup.controllers` of the cgroup that
  holds the `minimega` cgroup
- no processes in that cgroup, unless it is the root cgroup or delegated to
  minimega. cgroup v2 does not give controllers to the children of a cgroup that
  holds processes.

minimega started on the host outside of a delegated cgroup, for example from a
shell, uses the `-cgroup` path, and the default works because minimega runs in
the root cgroup namespace there.

minimega enables the `cpu` and `memory` controllers for the children of the
cgroup that holds the `minimega` cgroup if they are not enabled there, and does
not disable them again.

minimega kills its containers when it exits. In the `-cgroup` path, the cgroup
of a container is not below the cgroup of minimega, so after a crash the
containers keep running until the `nuke` command kills them, and minimega does
not launch a container whose cgroup still has processes.

#### cgroup v1

minimega uses the controllers `freezer`, `memory`, `devices`, and `cpu`, each
mounted as its own hierarchy under the `-cgroup` path. Many Linux distributions
disable the `memory` controller. To enable it:

=== "Debian and Ubuntu"

    On Debian and Ubuntu:

    1. Add `cgroup_enable=memory` to `GRUB_CMDLINE_LINUX_DEFAULT` in
       `/etc/default/grub`.
    2. Run `update-grub`.
    3. Reboot.

=== "RHEL, Rocky, Alma and Fedora"

    On RHEL-family systems:

    1. Run `grubby --update-kernel=ALL --args="cgroup_enable=memory"`.
    2. Reboot.

### Container fields

| Field | Purpose |
|---|---|
| `filesystem` | Path to the root filesystem. Required. |
| `init` | Program and arguments to exec as PID 1, relative to the filesystem root. Default `/init`. |
| `preinit` | Program run as root *before* isolation is applied (after namespaces and mounts, before cgroups, capabilities, and the chroot). Use it for one-off privileged setup such as enabling IP forwarding. It must exit before the container can start. |
| `hostname` | Hostname set before `init` runs. Defaults to the VM name. |
| `fifos` | Number of named pipes shared with the host: `fifo<n>` in the instance directory, `/dev/fifos/fifo<n>` inside. |
| `volume <target> <source>` | Bind-mount a host directory into the container. Repeat for several volumes. The same target overwrites an earlier one. |
| `snapshot` | With the default `true`, the filesystem is mounted through an overlay and changes are discarded. With `false`, the container writes to the filesystem directly, and no other container can use it. |

`networks` uses the same netspec as KVM, but minimega ignores the device driver
field, because containers get `veth` pairs.

### What happens at launch

minimega starts a shim (a copy of itself) in fresh namespaces. The shim sets up
the container and then waits, frozen through its cgroup, with the VM in
`BUILDING`. `vm start` thaws the cgroup, and the shim execs `init`. `vm stop`
freezes the whole container again.

Each container exposes a console on a local TCP port (the `console_port` column
of `vm info`), which miniweb uses for its browser terminal. A miniccc client
inside a container talks to minimega over a Unix socket (`cc` in the container's
root). See [Command and Control (cc)](cc.md).

### Running many containers

Every container is a process tree on the host, so a host reaches its limits on
open files and processes long before memory runs out. The packaged systemd unit
(`misc/daemon/minimega.service`) raises both:

```text
LimitNOFILE=1024000
LimitNPROC=4096000
```

If you start minimega by hand, raise them in the shell first
(`ulimit -n 1024000 -u 4096000`). Hosts that run hundreds of containers can also
need more inotify instances, for example
`sysctl -w fs.inotify.max_user_instances=8192`.

## Android virtual machines

`android` VMs run the official Android emulator under KVM. An Android VM needs
`vm config android-avd` (an AVD created with `avdmanager` or Android Studio) and
the `emulator` and `adb` binaries. minimega finds them on the `PATH`, unless
you set `android-emulator` or `android-adb`.

A host can run at most 64 Android VMs at once, and `vm save` does not support
them. [Android VMs](android.md) describes port assignment, the web console, and
troubleshooting.

## Firecracker microVMs

`firecracker` VMs are Linux guests that run in
[Firecracker](https://firecracker-microvm.github.io/) under its jailer. Use
them for many small Linux nodes, or for guests that run code that you do not
trust. The host needs the `firecracker` and `jailer` binaries.

A Firecracker VM needs a guest kernel (`vm config kernel`), and usually a disk.
It also uses `disks`, `initrd`, and `append` of the KVM fields:

```minimega
clear vm config
vm config kernel vmlinux
vm config disk rootfs.ext4
vm config net LAN
vm launch firecracker fc0
vm start fc0
```

These fields apply only to Firecracker VMs:

| Field | Purpose |
|---|---|
| `firecracker-path`, `jailer-path` | Firecracker and jailer binaries. Both must have the same version. |
| `firecracker-pci` | The PCI transport for the devices, which raises the device limit from 17 to 31. |
| `firecracker-entropy` | A virtio entropy device (default `true`). |
| `firecracker-scratch` | An empty writable disk of this size. |
| `vsock-cid` | The guest CID of the vsock device that miniccc uses. |
| `firecracker-snapshot`, `firecracker-clone` | A save from `vm save` to restore, and whether the VM is a clone with its own MAC addresses and host name. |
| `inject` | Files to copy into the first disk, or to remove from it, at launch. |

A Firecracker VM has no VNC console, CD-ROM, or hotplug, and it gets all of its
interfaces at launch. [Firecracker VMs](firecracker.md) describes the host
requirements, disks, boot arguments, and limits.

## See also

- [VM lifecycle](vm-lifecycle.md)
- [VM config reference](vm-config-reference.md)
- [Android VMs](android.md)
- [Firecracker VMs](firecracker.md)
- [Disk images and the disk API](disk-images.md)
- [Creating VMs from install media](newvm.md)
- [Building images with vmbetter](vmbetter.md)
- [Windows guests](windows.md)
- [Saving and restoring experiments](save-restore.md)
- References:
    - [`vm launch`](../reference/minimega.md#vm-launch)
    - [`vm qmp`](../reference/minimega.md#vm-qmp)
    - [`vm serial`](../reference/minimega.md#vm-serial)
    - [`vm config baremetal`](../reference/minimega.md#vm-config-baremetal)
    - [`vm config tpm-socket`](../reference/minimega.md#vm-config-tpm-socket)
    - [`vm config bidirectional-copy-paste`](../reference/minimega.md#vm-config-bidirectional-copy-paste)
    - [`vm config filesystem`](../reference/minimega.md#vm-config-filesystem)
