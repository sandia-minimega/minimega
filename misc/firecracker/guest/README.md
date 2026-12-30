# Minimal Firecracker guest

A small Linux guest for minimega Firecracker VMs: a static BusyBox, an init
script, and a static miniccc, packed into one read-only root image that all of
your VMs can share. There is also a config for a small guest kernel that
`vm shutdown` works with.

## Build the root image

```bash
misc/firecracker/guest/build-rootfs.sh out/
```

The build runs in an Alpine container, so it needs Docker. Set `ALPINE_IMAGE`
to use an image other than the pinned `alpine:3.22.2`. As root on Alpine Linux
it runs on the host instead.

By default the script builds a static miniccc from this repository with
`go build`, and takes BusyBox from Alpine's `busybox-static` package. Pass
`--miniccc <path>` or `--busybox <path>` to use your own static binaries.

The output directory gets `rootfs.squashfs` (compressed with `SQUASHFS_COMP`,
default `zstd`) and `rootfs.ext4`. The ext4 image has no journal and is only
meant to be attached read-only.

## The init script

`init` is PID 1. It mounts a 16 MiB tmpfs on each of `/tmp`, `/run`, and
`/var` (the root stays read-only), brings up the network, and keeps miniccc
running. Once the guest is up it prints `init: ready` on the console.

It reads these parameters from the kernel command line (`vm config append`):

| Parameter | Use |
|---|---|
| `mm.hostname=<name>` | Hostname of the guest. |
| `mm.ip=<address/prefix>` | Static address for `eth0`. |
| `mm.gw=<address>` | Default gateway, with `mm.ip`. |
| `mm.dns=<address>` | Name server. It wins over the one from a DHCP lease. |
| `mm.cc=<host:port>` | Connect miniccc to this address over TCP instead of vsock. |
| `mm.uuid=<uuid>` | UUID that miniccc reports, with `mm.cc`. |

If `eth0` has no address from `mm.ip` or the kernel's own `ip=` parameter,
`init` runs `udhcpc` in the background. With `mm.cc` it waits for the lease
first, but if the first few tries fail it moves on and `udhcpc` keeps trying.

By default miniccc connects over vsock port 9002, which is where minimega
listens for VMs with `vm config backchannel true`. To use TCP instead, set
`mm.cc`, and set `mm.uuid` to the `vm config uuid` of the VM, because the
guest has no DMI UUID for miniccc to read. Every VM then needs its own UUID in
its boot arguments, so launch those VMs one at a time.

On Ctrl-Alt-Del (`vm shutdown`) or SIGTERM, `init` kills everything else,
syncs, and reboots, which makes Firecracker exit with code 0.

## Build the kernel

```bash
misc/firecracker/guest/build-kernel.sh ~/src/linux-6.18 out/ \
  --fc-config firecracker/resources/guest_configs/microvm-kernel-ci-x86_64-6.18.config
```

The script overwrites the `.config` in your kernel tree with the 6.18 guest
config from the Firecracker repository, merges `kernel/minimal-6.18.fragment`
onto it, runs `make olddefconfig`, and builds `vmlinux`. If `olddefconfig`
drops one of the fragment's options, the script prints it and stops before the
build. `vmlinux` and the final `config` end up in the output directory. Set
`JOBS` to change the number of build jobs.

The fragment turns off module support, IPv6, netfilter, BPF, audit, debug
info, and memory hotplug. It makes sure the kernel has virtio-net, virtio-blk,
vsock, the balloon driver, VMGenID, virtio-rng, the serial console, `ip=`,
squashfs, ext4, overlayfs, tmpfs, and devtmpfs.

It also adds the i8042 and AT keyboard drivers, which the Firecracker CI
kernels leave out. `vm shutdown` sends Ctrl-Alt-Del through the i8042
keyboard controller, so it only works with a kernel that has them.

## Boot the guest

```text
vm config kernel /path/to/vmlinux
vm config append root=/dev/vda ro rootfstype=squashfs quiet i8042.noaux i8042.nomux i8042.nopnp i8042.dumbkbd
vm config disks /path/to/rootfs.squashfs,ro
vm config firecracker-scratch 64M
vm config memory 64
vm launch firecracker guest[1-10]
vm start all
```

For the ext4 image, use `rootfstype=ext4` and `rootfs.ext4,ro`. The `i8042`
parameters shorten the keyboard controller probe at boot. With this kernel the
guest uses about 28 MiB after boot, so 64 to 96 MiB of memory is enough.

With `ro`, minimega caches the image once and hard-links the cached copy into
the jail of each VM. No VM gets its own copy, loop device, or device-mapper
target, and `vm config snapshot` does not apply to the disk.
`vm config firecracker-inject` needs a writable disk 0, so it does not work
here.

The `firecracker-scratch` line is optional. It adds an empty writable disk
after the other disks (`/dev/vdb` here) for a guest that needs somewhere to
write, for example as an overlayfs upper layer. The disk is a sparse file, and
`vm reset-disk` empties it again.

See [Firecracker VMs](../../../doc/content/articles/firecracker.md) for host
setup and the rest of the `vm config` options.
