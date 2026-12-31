---
description: Configure a Windows guest, install the virtio drivers, run miniccc as a service, copy files into the image, and prepare it for cloning.
status: new
---

# Windows guests

Windows runs under minimega like any other KVM guest. Three things need
attention that Linux images handle on their own:

- installing the virtio drivers, which give the guest a fast serial channel,
  disk, and network
- running miniccc as a Windows service
- getting files into an NTFS image

The installation itself works as
[Creating VMs from install media](newvm.md) describes, with the configuration
below. You also need a `miniccc.exe` built from the same minimega release as
your server. A source build with `scripts/build.bash` produces
`bin/miniccc.exe`.

!!! note "Verified on an older release"
    The driver, service, and injection steps on this page were originally
    verified on Windows 7. The mechanisms are the same on Windows 10 and 11, but
    the steps were not re-run on a current Windows image yet. If you find a
    difference, please report it.

## Configuring the VM

This configuration installs a Windows 10 or 11 guest into a new image.

!!! warning "`disk create` overwrites the image"
    If you already have an installed image, leave out `disk create`, which
    overwrites `win-base.qc2`, and `vm config cdrom`, which starts the
    installer.

```minimega
disk create qcow2 win-base.qc2 64G
vm config disks win-base.qc2
vm config cdrom windows.iso
vm config snapshot false
vm config memory 4096
vm config vcpus 2
vm config machine q35
vm config vga std
vm config usb-use-xhci true
vm launch kvm win
vm start win
```

- `vm config machine` selects the QEMU machine type, which minimega leaves at
  QEMU's default. `q35` is the modern PCI Express chipset and the usual choice
  for current Windows releases. Run `qemu-system-x86_64 -M help` for the list.
- `vm config vga` defaults to `std`, which works with the Windows installer
  and the built-in display driver. `cirrus` is the fallback for very old
  installers.
- `vm config usb-use-xhci` defaults to `true`, which gives the guest an xHCI
  (USB 3.0) controller. Windows 8 and later support it natively. For an EHCI
  controller on older releases, set it to `false`.
- `vm config bidirectional-copy-paste true` shares the clipboard between your
  VNC viewer and the guest. It requires QEMU 6.1 or newer on the host, built
  with the `qemu-vdagent` chardev, and the SPICE guest agent in the VM. The
  virtio-win guest tools below install this agent. Without this setting,
  pasting into the guest still works in one direction.
- The Windows 11 installer checks for a TPM and UEFI firmware. For the TPM, run
  a TPM emulator such as `swtpm` on the host and point `vm config tpm-socket`
  at its socket. minimega does not select firmware, so pass an OVMF image
  through `vm config qemu-append`, for example
  `vm config qemu-append -bios /usr/share/ovmf/OVMF.fd` on Debian with the
  `ovmf` package installed.

For the installation, leave the disk on the default `ide` interface and the
network on the default `e1000` driver, because Windows has drivers for both.
minimega attaches only one CD at a time, so Windows cannot load the virtio
drivers during setup. If you want the extra performance, switch to `virtio`
after you install the drivers.

## Installing the virtio drivers

miniccc talks to minimega over a virtio-serial port, which Windows does not
know about until you install the driver. The Fedora project publishes the
drivers as the
[virtio-win ISO](https://fedorapeople.org/groups/virt/virtio-win/direct-downloads/stable-virtio/virtio-win.iso),
with older builds in the
[archive](https://fedorapeople.org/groups/virt/virtio-win/direct-downloads/archive-virtio/).
Put the ISO in the files directory. After Windows is installed, replace the
installation ISO with it:

```minimega
vm cdrom change win /tmp/minimega/files/virtio-win.iso
```

Inside the guest, run `virtio-win-guest-tools.exe` from the CD. It installs the
SPICE guest agent and every virtio driver in one pass: `vioserial` for the
serial port, `viostor` for a virtio disk, and `NetKVM` for a virtio NIC.

To install only the serial driver:

1. Open Device Manager.
2. Find the device listed as **PCI Simple Communications Controller**.
3. Choose *Update driver*.
4. Browse the CD. The ISO is organized as
   `<driver>\<Windows version>\<architecture>`, so the serial driver for 64-bit
   Windows 11 is under `vioserial\w11\amd64`.

When you are done, eject the CD:

```minimega
vm cdrom eject win
```

## Running miniccc as a service

On Windows, miniccc registers itself as a service. Copy `miniccc.exe` into the
guest (the [next section](#injecting-files-into-the-image) shows how to do this
without a network). Then run these commands from a command prompt that you open
as administrator:

```text
mkdir C:\miniccc
C:\miniccc\miniccc.exe -install auto-start -logfile C:\miniccc\miniccc.log -level info
sc start miniccc
```

`-install` creates a service named `miniccc` (display name "minimega Agent")
and registers an event log source. The service runs
`miniccc.exe -serial \\.\Global\cc` with the `-logfile` and `-level` that you
gave at install time, and it restarts five seconds after a failure.
`auto-start` starts the service at boot. `manual-start` (or any other value)
registers the service without starting it automatically.

`\\.\Global\cc` is the Windows name of the virtio-serial port that minimega
creates for the VM's backchannel (`vm config backchannel`, on by default). On
Linux, the same port is `/dev/virtio-ports/cc`.

The installed service always uses the serial port. To connect over TCP with
`-parent` instead, register the service yourself with
[`sc create`](https://learn.microsoft.com/en-us/windows-server/administration/windows-commands/sc-create)
and the command line that you want.

Files sent with `cc send` go under the `-path` of miniccc, which defaults to
`/tmp/miniccc` and resolves to `\tmp\miniccc` on the system drive. To change
it, pass `-path C:\miniccc` in the service command line.

`miniccc.exe -pipe <name>` connects a program in the guest to a
[pipe](plumbing.md) through the running miniccc. Give it the same `-path`, and
run it on the system drive. It needs the UNIX sockets of Windows 10 version
1803 or later. On older versions, miniccc logs a warning and runs without
`-pipe`. Any local user of the guest can use `-pipe` and set VM tags through
the same socket.

The older approach of starting a batch file from Task Scheduler still works,
but `-install` supersedes it and also gives you automatic restarts.

One behavior is specific to the Windows client. Some events drop the serial
connection, for example a restart of minimega or a save and restore of the VM.
Windows then returns *Access denied* on any attempt to reopen the port from the
same process. miniccc therefore exits, and the recovery action of the service
starts a fresh copy. If you ran `miniccc.exe` interactively, you must restart
it by hand.

While minimega is unreachable at start-up, miniccc retries every 15 seconds.
After two hours, a service on the serial port exits and its recovery action
restarts it. Every other miniccc keeps retrying once a minute.

miniccc reports the VM's SMBIOS UUID, which QEMU takes from `vm config uuid`.
If you do not set it, the value is random for each launch, so cloned images do
not collide in `cc clients`. Sysprep does not affect the UUID.

Once the service is running, the usual `cc` commands work. Filter on the OS
and run commands through `cmd`:

```minimega
cc filter os=windows
cc exec cmd /c "ver"
cc mount win /tmp/minimega/winmnt
```

`cc mount` serves the guest's filesystem over the command and control
connection. On Windows, it exposes the system drive, so the mount point shows
items such as `Windows` and `Users` at its root. Unlike `disk inject`,
`cc mount` needs nothing on the host that understands NTFS.

## Injecting files into the image

!!! warning "Shut down the VM first"
    `disk inject` writes to the image from the host, so the VM must not be
    running.

`disk inject` mounts a partition of the image on the host and copies files in.
This is the simplest way to place `miniccc.exe` before the first boot. Windows creates more than one partition, so you must say which one
holds the system volume. On a BIOS/MBR installation, the system volume is
normally partition 2, because partition 1 is the small system-reserved volume.
On a UEFI/GPT installation, it is normally partition 3.

Destination paths are relative to the root of that partition, use forward
slashes, and cannot contain a colon:

```minimega
disk inject win-base.qc2:2 files /tmp/minimega/files/miniccc.exe:miniccc/miniccc.exe
```

If you are unsure of the layout, attach the image with `qemu-nbd` and list it
with `fdisk -l /dev/nbd0`, as [Disk images and the disk API](disk-images.md)
describes.

Writing to NTFS needs `ntfs-3g` on the host, and the minimega packages depend
on it (from EPEL on RHEL-family systems). If the kernel mount fails,
`disk inject` falls back to `ntfs-3g`.

Windows leaves the filesystem marked dirty after hibernation. If Fast Startup
is enabled, it does the same after a normal shutdown. `ntfs-3g` then refuses to
mount the filesystem read-write. Before you inject, disable Fast Startup in the
power options, or shut down with `shutdown /s /t 0` from an administrator
prompt.

## Networking notes

The `net.ifnames` discussion for Linux guests does not apply, because Windows
names adapters in detection order (for example `Ethernet` and `Ethernet 2`),
regardless of the PCI slot. The default `e1000` NIC needs no extra driver, but
a `virtio` NIC (`vm config net 100,virtio-net-pci`) needs the `NetKVM` driver
from the virtio-win ISO. DHCP from a host `dnsmasq` works as for any other
guest. See [Host networking](networking.md).

## Preparing an image for cloning

Before you turn an installed image into a base for many VMs, run Sysprep with
the *generalize* option
([Microsoft's instructions](https://learn.microsoft.com/en-us/windows-hardware/manufacture/desktop/sysprep--generalize--a-windows-installation)).
Clones then do not share a machine identity. Shut down cleanly, and then launch
with the default `vm config snapshot true`. With this setting, you can boot as
many copies as you need without modifying the image.

## Common problems

| Symptom | Likely cause |
|---|---|
| The service starts but `cc clients` never lists the VM | The `vioserial` driver is not installed, or a service you registered yourself with `sc create` omits `-serial \\.\Global\cc` (`-install` always passes it). Read `C:\miniccc\miniccc.log`. |
| Commands run but responses are wrong or missing | `miniccc.exe` is from a different minimega release than the server. minimega logs `mismatched miniccc version` at connect time. |
| `disk inject` fails with a mount error | Wrong partition number, `ntfs-3g` missing, or a dirty NTFS volume from Fast Startup or hibernation. |
| The guest shows a blank or garbled display | Try `vm config vga cirrus` for the installer. Then return to `std` after the display driver is installed. |
| `cc exec` reports the executable is not found | Wrap the command in `cmd /c` so that the shell resolves it. |
| A restored VM's service is stopped | This is expected. When the serial port drops, the service exits, and Windows restarts it after five seconds. |

## See also

- [Creating VMs from install media](newvm.md)
- [Disk images and the disk API](disk-images.md)
- [Command and Control (cc)](cc.md)
- [VNC](vnc.md) and [miniweb](miniweb.md) for the console
- References:
    - [`vm config machine`](../reference/minimega.md#vm-config-machine)
    - [`vm config vga`](../reference/minimega.md#vm-config-vga)
    - [`vm config usb-use-xhci`](../reference/minimega.md#vm-config-usb-use-xhci)
    - [`vm config bidirectional-copy-paste`](../reference/minimega.md#vm-config-bidirectional-copy-paste)
    - [`vm config tpm-socket`](../reference/minimega.md#vm-config-tpm-socket)
    - [`vm cdrom`](../reference/minimega.md#vm-cdrom)
