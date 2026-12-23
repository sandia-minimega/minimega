---
description: Install an operating system from an ISO into a VM disk image, add miniccc, and prepare the image as a reusable base for many VMs.
---

# Creating VMs from install media

The minimal images from [vmbetter](vmbetter.md) do not provide a full
distribution, vendor software, or a desktop. When you need one of these, install
the operating system from an ISO into a disk image. The image then serves as a
reusable base for many VMs, and you can also add miniccc to it. For
Windows-specific driver and service steps, continue with
[Windows guests](windows.md).

You need a running minimega (see [Installation](installing.md)), an install
ISO in minimega's files directory (`/tmp/minimega/files` by default), and a
way to see the console. Use [miniweb](miniweb.md) or a [VNC](vnc.md) client.

## Create the disk and boot the installer

Create an empty qcow2 image, and attach it and the ISO. Turn snapshot mode off,
so that the installer writes to the image and not to a temporary overlay:

```minimega
disk create qcow2 debian-base.qc2 20G
vm config disks debian-base.qc2
vm config cdrom debian-13.iso
vm config snapshot false
vm launch kvm installer
vm start installer
```

The qcow2 file starts small and grows as the guest writes, and `20G` is only
the size that the guest sees. When `vm config cdrom` is set, the CD is the boot
device, so the installer starts first. If the installer needs more than the
defaults (2048 MB and one vCPU), adjust `vm config memory` and
`vm config vcpus`.

Open the VM's console in miniweb and complete the installation as you do on
hardware. If the installer needs network access to fetch packages, launch the
VM with `vm config net 100`. Then give VLAN 100 a tap, DHCP, and NAT, as
[Host networking](networking.md) describes.

When the installer asks to reboot, eject the ISO so that the guest boots from
disk:

```minimega
vm cdrom eject installer
```

You can also shut down the VM and launch it again without the `cdrom` setting.

## Add miniccc

Most experiments want miniccc in the image, so that the
[command and control](cc.md) API works. The simplest way is to shut down the
VM and use `disk inject` to put the binary and a service unit in the disk
image. This method needs no network and no console:

```text title="miniccc.service"
[Unit]
Description=miniccc

[Service]
ExecStart=/usr/local/bin/miniccc -v=false -serial /dev/virtio-ports/cc -logfile /var/log/miniccc.log
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
```

```minimega
disk inject debian-base.qc2 files /opt/minimega/bin/miniccc:/usr/local/bin/miniccc /tmp/minimega/files/miniccc.service:/etc/systemd/system/miniccc.service
```

After you enable the unit, it starts miniccc whenever the VM starts. If miniccc
exits with an error,
systemd starts it again after 5 seconds.

systemd enables a unit through a symlink in
`/etc/systemd/system/multi-user.target.wants/`. To enable the unit, use one of
these methods:

- Boot the VM once more with `snapshot false` and run
  `systemctl enable miniccc`.
- Inject the symlink. Create it on the host with
  `ln -s /etc/systemd/system/miniccc.service /tmp/miniccc.link`, and add
  `/tmp/miniccc.link:/etc/systemd/system/multi-user.target.wants/miniccc.service`
  to the `files` list.

If the image has only one partition, `disk inject` picks the first partition.
Otherwise, name the partition with a suffix such as `debian-base.qc2:2`. The
full rules are in [Disk images and the disk API](disk-images.md).

To copy files into a running guest instead, use one of these methods:

- Attach a USB disk with `vm hotplug add <vm> /tmp/minimega/files/usb.img`. The
  hotplug path is not relative to the files directory. To build the disk,
  create it with `disk create raw usb.img 64M`, format it on the host with
  `mkfs.vfat /tmp/minimega/files/usb.img`, and put the files on it with
  `disk inject usb.img:none files ...`.
- If the VM has an interface, fetch the files from a web server on the host
  tap, or copy them with `scp`.
- If you are building an image and not installing one, use the
  [vmbetter](vmbetter.md) overlays.

!!! note
    Use the `miniccc` from the same minimega release as the server. Mismatched
    versions log a warning at connect time and can misbehave.

## Finish the image

Before you shut down for the last time:

- Remove package caches (`apt clean`) and anything else that you do not want in
  every clone.
- Give clones distinct identities. Clear `/etc/machine-id`, so that the guest
  makes a new ID at first boot, and remove `/etc/ssh/ssh_host_*`. A Debian
  guest does not make new host keys at boot, so add a first-boot step that runs
  `ssh-keygen -A` before `sshd` starts. On Windows, run Sysprep instead (see
  [Windows guests](windows.md)).
- If the guest uses systemd's predictable interface names, the name of its NIC
  follows the PCI slot, and can be `ens3` on one `vm config` and `enp0s4` on
  another. To keep the NIC as `eth0`, add `net.ifnames=0` to the kernel command
  line of the guest.

Shut down the guest from inside with its own shutdown command, and wait for
`vm info` to show the state `QUIT`, so that the filesystem is consistent. Then
flush the VM:

```minimega
vm flush
```

To shrink the image file, zero-fill the free space and then convert the image
(see [Disk images and the disk API](disk-images.md)).

The image is now a base. The template still has the installer settings, so
reset it first. Snapshot mode is then on again, and any number of VMs can share
the image without modifying it:

```minimega
clear vm config
vm config disks debian-base.qc2
vm launch kvm node[1-8]
vm start all
```

To change the base later, launch it again with `vm config snapshot false`, make
the change, and shut down the VM cleanly. To keep the original untouched, take
a `disk snapshot` first and modify the snapshot instead.

## See also

- [Disk images and the disk API](disk-images.md)
- [Windows guests](windows.md)
- [Building images with vmbetter](vmbetter.md)
- [Command and Control (cc)](cc.md)
- [Host networking](networking.md)
- References:
    - [`vm config cdrom`](../reference/minimega.md#vm-config-cdrom)
    - [`vm config disks`](../reference/minimega.md#vm-config-disks)
    - [`vm config snapshot`](../reference/minimega.md#vm-config-snapshot)
    - [`vm cdrom`](../reference/minimega.md#vm-cdrom)
    - [`vm hotplug`](../reference/minimega.md#vm-hotplug)
