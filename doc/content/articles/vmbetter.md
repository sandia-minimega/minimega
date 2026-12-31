---
description: Choose an image type, build a minimal Debian-based guest with vmbetter, or turn a Docker or LXC filesystem into a minimega container.
status: new
---

# Building images with vmbetter

vmbetter builds minimal Debian-based guest images from a short configuration
file. One build produces a kernel and initrd pair (the default), a bootable
disk image, a live ISO, or a plain root filesystem directory for containers.

If you want a reproducible, scriptable guest without an installer to click
through, use vmbetter. The guest starts fast and already contains miniccc. If
you need a full distribution or Windows installed from its own media, see
[Creating VMs from install media](newvm.md). To work with existing disk images,
see [Disk images and the disk API](disk-images.md).

## Image types and which VM they boot

minimega runs two kinds of Linux guest, and they need different artifacts.
[VM types](vmtypes.md) has the details. In short:

- KVM guests are full virtual machines with their own kernel. They boot from a
  disk image, a CD image, or a kernel and initrd pair. The pair runs entirely
  from RAM and starts in a second or two, which suits hundreds of identical,
  disposable nodes. If the guest must keep its state, look like an installed
  machine, or hold more than fits comfortably in an initrd, use a disk image.
- Container guests share the host kernel and need only a root filesystem
  directory that contains an `init` program. minimega creates the namespaces
  and cgroups itself, so no container engine runs on the host. There is no
  layered image format and no registry, so a container image is a directory
  tree. vmbetter produces this tree directly, and you can also extract it from
  Docker or LXC (see [below](#container-root-filesystems-from-docker-or-lxc)).

vmbetter produces all of these from the same configuration, and a flag selects
the artifact:

| Flag | Output in the current directory | Boot it with |
|---|---|---|
| (none) | `<name>.kernel` and `<name>.initrd` | `vm config kernel` and `vm config initrd` |
| `-disk` | `<name>.<format>` (`<name>.qcow2` by default) | `vm config disks` |
| `-iso` | `<name>.iso` | `vm config cdrom` |
| `-rootfs` | `<name>_rootfs/` directory | `vm config filesystem` |

`<name>` is the basename of the configuration file without its extension,
unless you override it with `-O`. With `-O`, `-rootfs` writes a directory with
exactly that name, with no `_rootfs` suffix.

A kernel and initrd build packs the entire filesystem into the initrd, and the
kernel runs the `/init` of the overlay as PID 1. Disk and ISO builds boot
through the initramfs of the distribution from `/boot`, so those images must
contain a normal init system. This is why `minimal_ubuntu.conf` installs the
`init` package and regenerates the initramfs in its `postbuild`.

## Installing vmbetter and its dependencies

=== "Package"

    The `.deb` and `.rpm` packages install vmbetter as
    `/opt/minimega/bin/vmbetter`, together with the example configurations in
    `/opt/minimega/misc/vmbetter_configs/`.

=== "Docker"

    The Docker image contains the vmbetter binary but not the build toolchain
    below, so run vmbetter on a host.

=== "Source"

    A source build (`scripts/build.bash` or `scripts/all.bash`) puts vmbetter
    in `bin/vmbetter`.

vmbetter must run as root. It fails before the build starts if a tool that the
build needs is missing. On Debian or Ubuntu, run:

```bash
sudo apt install debootstrap extlinux syslinux-common squashfs-tools genisoimage qemu-utils
```

The tools that a build needs depend on its target:

| Build | Tools |
|---|---|
| Every build | `debootstrap`, `chroot`, `cp`, and `bash` |
| Disk image | also `qemu-img`, `qemu-nbd`, `sfdisk`, `mkfs.ext3`, `mount`, `dd`, `extlinux`, and syslinux's `mbr.bin` |
| ISO image | also `mksquashfs`, `genisoimage`, and an isolinux directory |

The repository ships an isolinux directory in `misc/isolinux/`, but the
packages do not install it.

## Configuration files

A configuration file is a list of `key = "value"` lines. A value is a
double-quoted string, or a backtick-quoted raw string for a value that spans
several lines. A `//` starts a comment. There are four keys:

| Key | Meaning |
|---|---|
| `parents` | Space-separated list of configuration files to include first. vmbetter reads parents recursively, so their packages, overlays, and postbuild commands apply before those of this file. It looks for a parent relative to the current directory first, and then relative to the file that names it. |
| `packages` | Space-separated Debian package names, passed to `debootstrap --include`. The key can appear any number of times. vmbetter concatenates the lists, and debootstrap resolves dependencies. |
| `overlay` | A directory whose contents vmbetter copies over the root of the new filesystem after debootstrap finishes. A relative path is relative to the configuration file. Overlays apply parents first, so the files of a child overwrite the files of a parent. vmbetter follows symlinks inside the overlay. |
| `postbuild` | A shell script run with `bash` inside a chroot of the new filesystem, with `/proc` and `/dev` mounted, after all overlays are in place. Parent scripts run first. |

A build-constraint comment in the style of Go source can guard a key. If the
`-constraints` flag (default `debian,amd64`) contains every listed tag, the key
that follows applies. Otherwise, it does not. For example:

```text
// +build debian amd64
packages = "linux-headers-amd64 linux-image-amd64"

// +build ubuntu
packages = "linux-headers-generic linux-image-generic"
```

A `!` before a tag negates it, as in `// +build !ubuntu`.

To see what a chain of parents produces, run `vmbetter -dry-run <config>`.

### The shipped configurations

`misc/vmbetter_configs/` holds the configurations that the project itself uses,
each with a matching `<name>_overlay/` directory:

| Configuration | What it builds |
|---|---|
| `default.conf` | The base that almost everything inherits from: a kernel, a DHCP client, an SSH server, `vim`, and the usual network tools. Its `/init` script brings up `eth0` with DHCP, starts `sshd`, and opens a shell on the console. |
| `miniccc.conf` | An `/init` that also loads the virtio and common network drivers, creates `/dev/virtio-ports/<name>` symlinks, and starts `/miniccc -v=false -serial /dev/virtio-ports/cc -logfile /miniccc.log`. |
| `minirouter.conf` | `dnsmasq`, `bird`, and `minirouter`, for use with the [router API](router.md). |
| `miniccc_container.conf`, `minirouter_container.conf` | The container equivalents. Both start `miniccc -family unix -parent /cc`. The `/init` of `miniccc_container` brings up `veth0` with DHCP, and the `/init` of `minirouter_container` brings up only `lo`. `minirouter_container_overlay` also carries a `preinit` script that enables IP forwarding. |
| `host.conf`, `ccc_host.conf`, `carnac_host.conf`, the `*_buildbot.conf` files, `miniception.conf` | Images for nodes that run minimega itself. |
| `bro.conf` | The Bro network monitor (the package that preceded Zeek). The `bro` package is not in current Debian releases, so treat it as an example rather than a working build. |
| `minimal_ubuntu.conf` | An Ubuntu disk image instead of a Debian initrd. See [Ubuntu builds](#ubuntu-builds). |

!!! warning "Password-less root logins"
    The `postbuild` of `default.conf` and the minimal `/etc/ssh/sshd_config` of
    its overlay allow password-less root logins on the console and over SSH.

The `miniccc` and `minirouter` files in the overlays are symlinks into `bin/`,
for example `../../../bin/miniccc`. The binaries therefore come from `bin/` of a
source build (`scripts/build.bash`) or from `/opt/minimega/bin/` of the package.
In a fresh clone that you did not build, the links dangle and the build stops
with a `cp` error.

### Writing your own

Put a new file next to the shipped ones and inherit from one of them. This
example adds two packages to the miniccc image and sets a message of the day:

```text title="misc/vmbetter_configs/sensor.conf"
parents = "miniccc.conf"

packages = "tshark iperf3"

overlay = "sensor_overlay"

postbuild = `
    echo "sensor built with vmbetter on $(date)" > /etc/motd
`
```

The overlay is an ordinary directory tree rooted at `/`, so a file at
`sensor_overlay/etc/iperf3.conf` lands at `/etc/iperf3.conf` in the image. To
change what runs at boot, copy `miniccc_overlay/init` into `sensor_overlay/`
and edit it. vmbetter copies child overlays last, so your `init` replaces the
`init` of the parent. Keep `init` executable, because it becomes PID 1.

## Building

Run vmbetter from the repository root, or from `/opt/minimega` for the package,
so that the relative overlay paths resolve. The default `-isolinux` directory
resolves only in a source checkout. To build an ISO from a package install,
give `-isolinux` your own directory. This example builds a kernel and an
initrd:

```bash
cd /opt/minimega
sudo bin/vmbetter -level info -branch bookworm misc/vmbetter_configs/miniccc.conf
```

This writes `miniccc.kernel` and `miniccc.initrd` to the current directory.
Copy them into the files directory of minimega, so that nodes can fetch them
across a cluster, and boot them. The image unpacks into RAM, so give each VM
3 GB of memory. A VM with the 2 GB default does not boot:

```minimega
vm config kernel /tmp/minimega/files/miniccc.kernel
vm config initrd /tmp/minimega/files/miniccc.initrd
vm config memory 3072
vm launch kvm node[1-4]
vm start all
```

For a disk image, add `-disk` and `-size`. For a live ISO, add `-iso`. These
images need a configuration that installs an init system, and `miniccc.conf`
lists no init package. [Ubuntu builds](#ubuntu-builds) has a complete disk
example with `minimal_ubuntu.conf`.

### Flags

| Flag | Default | Effect |
|---|---|---|
| `-branch` | `testing` | Debian suite passed to debootstrap. Name a release (`bookworm`, `trixie`) or use `stable` for repeatable builds. |
| `-mirror` | `http://ftp.us.debian.org/debian` | Package mirror. |
| `-constraints` | `debian,amd64` | Comma-separated tags matched against `// +build` lines. |
| `-debootstrap-append` | (none) | Extra arguments placed before debootstrap's own, for example `"--components=main,universe"`. |
| `-disk` | off | Build a disk image instead of a kernel and initrd. |
| `-size` | `1G` | Disk image size in `qemu-img` notation. Used with `-disk`. |
| `-format` | `qcow2` | Disk image format: `qcow`, `qcow2`, `raw`, or `vmdk`. |
| `-mbr` | `/usr/lib/syslinux/mbr/mbr.bin` | Master boot record written to the disk image. If your syslinux package installs `mbr.bin` elsewhere, override this flag. |
| `-iso` | off | Build a live ISO. vmbetter adds the `live-boot` package automatically. |
| `-isolinux` | `misc/isolinux/` | Directory containing `isolinux.bin`, `ldlinux.c32`, and `isolinux.cfg`, relative to the current directory. |
| `-rootfs` | off | Copy the finished filesystem to `<name>_rootfs/` for use as a container filesystem. With `-O`, the directory has exactly the `-O` name. |
| `-O` | configuration basename | Output name. |
| `-1` | off | Stop after stage one and copy the build tree to `<config basename>_stage1/`. This flag ignores `-O`. |
| `-2 <dir>` | (none) | Run stage two on an existing stage-one directory. Cannot be combined with `-1`. |
| `-noclean` | off | Keep the temporary build directory under `/tmp`. |
| `-dry-run` | off | Print the resolved configuration and exit. |
| `-level` | `error` | Log level: `debug`, `info`, `warn`, `error`, or `fatal`. `info` shows debootstrap's progress. |
| `-logfile` | (none) | Also write the log to a file. |
| `-v` | `true` | Log to standard error. |

### What a build does

1. vmbetter reads the configuration and its parents.
2. vmbetter runs `debootstrap --variant=minbase --include=<packages> <branch> <build dir> <mirror>`.
3. vmbetter copies each overlay into the build directory, parents first. This is
   the end of stage one.
4. vmbetter runs each `postbuild` script in a chroot, parents first.
5. vmbetter produces the target, as the table shows, and removes the temporary
   build directory, even when the build fails. To examine a failed build, run
   it again with `-noclean`.

| Target | Packaging |
|---|---|
| Kernel and initrd | Packs the tree with `cpio` and `gzip` and copies `/boot/vmlinu*` out. |
| Disk | Creates the image with `qemu-img`, attaches it with `qemu-nbd`, writes one bootable ext3 partition, copies the tree in, and installs `extlinux` with a `root=UUID=<uuid>` entry and the MBR. |
| ISO | Squashes the tree with `mksquashfs` and runs `genisoimage` with the isolinux files. |
| Rootfs | Copies the tree to `<name>_rootfs/`. |

!!! warning
    A `<name>_rootfs/` directory contains the setuid programs of the image, such
    as `su`, and any local user of the host can run them. On a shared host,
    build in a directory that only root can open.

### Multi-stage builds

When a build needs manual work between installing packages and packaging, split
it in two. `-1` performs debootstrap and the overlays and leaves the tree in
`<name>_stage1/`:

```bash
sudo bin/vmbetter -1 -branch bookworm misc/vmbetter_configs/miniccc.conf
ls miniccc_stage1
```

As with a `<name>_rootfs/` directory, any local user of the host can run the
setuid programs in it.

Enter the tree with `chroot`, make your changes, and leave:

```bash
sudo chroot miniccc_stage1
echo "built by hand" > /etc/motd
exit
```

Then finish with `-2`, the stage-one directory, and the original
configuration. The postbuild scripts run at this point, so they run again on
every `-2` invocation. vmbetter leaves the stage directory in place, so you can
iterate:

```bash
sudo bin/vmbetter -2 miniccc_stage1 misc/vmbetter_configs/miniccc.conf
```

### Ubuntu builds

vmbetter can debootstrap Ubuntu as well, with these flags:

- `-mirror` points at an Ubuntu archive.
- `-branch` names an Ubuntu release.
- `-constraints ubuntu` makes vmbetter select the `// +build ubuntu` kernel
  line in `default.conf`.
- `-debootstrap-append` enables the extra components.

On a Debian host, first install the `ubuntu-keyring` package, so that
debootstrap can verify the archive. `minimal_ubuntu.conf` is a self-contained
example that builds a disk image:

```bash
sudo bin/vmbetter -level info -disk -size 5G -branch noble \
    -mirror http://us.archive.ubuntu.com/ubuntu/ \
    -debootstrap-append "--components=main,universe,restricted,multiverse" \
    misc/vmbetter_configs/minimal_ubuntu.conf
```

The comment at the top of `minimal_ubuntu.conf` still shows `-branch bionic`,
so substitute a current release codename.

### The vmbetter.bash wrapper

`misc/vmbetter.bash` in the repository wraps the builds that the project uses.
It expects a source build in `bin/`, and it pins `-branch stable`, the US
Debian mirror, and `-level info`. It takes one or more target names:

```bash
sudo bash misc/vmbetter.bash miniccc minirouter minicccfs minirouterfs
```

`miniccc`, `minirouter`, `bro`, and `miniception` build kernel and initrd
pairs. `minicccfs` and `minirouterfs` build the container configurations with
`-rootfs` and pack the directory with `tar` and `gzip` into `<name>.tar.gz`,
the form that `vm config filesystem tar:<name>.tar.gz` consumes (see
[File management](file.md)). `ccc_host`, `carnac_host`, and the buildbot
targets build cluster-node images, and their `_ubuntu` variants build the same
configurations on Ubuntu.

The Ubuntu path of the script is stale. It hard-codes `-branch xenial`
(Ubuntu 16.04) and the `us.archive.ubuntu.com` mirror. Before you use the
Ubuntu targets, edit the `vmbetter_ubuntu` function to a current release, or
call vmbetter directly as shown above.

## Container root filesystems from Docker or LXC

The `-rootfs` output of vmbetter is one way to get a container filesystem. Any
Linux root filesystem that meets a few expectations works, so you can also
start from a Docker image or an LXC template.

### What minimega expects of a container filesystem

`vm config filesystem` names a directory that is a root filesystem. minimega
mounts a tmpfs `/dev` (plus `/dev/shm` and `/dev/pts`), `proc`, and a read-only
`sysfs` over `/dev`, `/proc`, and `/sys`. It creates `/dev/null`, `zero`,
`full`, `tty`, `random`, and `urandom`, and links `/dev/fd`, `/dev/stdin`,
`/dev/stdout`, and `/dev/stderr` to `/proc/self`. The tmpfs hides anything that
the image placed under `/dev`.

`vm config init` (default `/init`) names the program that minimega executes as
PID 1, with optional arguments. It must be executable and must not exit. If it
exits, the container stops. Use a shell script, because minimega does not set
up the cgroup and mount layout that systemd expects. A distribution image whose
`/sbin/init` is systemd needs a script that starts the services that you want
directly.

`vm config preinit` names an optional program that runs as root before minimega
confines the container. Use it for anything that fails inside the container
because `/proc/sys` is read-only there, such as enabling IP forwarding. The
container itself runs with a reduced capability set, so mounting filesystems or
loading modules from inside the container does not work.

Network interfaces appear as `veth0`, `veth1`, and so on, in
`vm config networks` order. minimega listens on a UNIX socket at `/cc` in the
root of the container, so miniccc runs with `-family unix -parent /cc`. With the
default `vm config snapshot true`, the container runs on an overlay and
minimega discards changes on `vm flush`. With `snapshot false`, the container
writes into the directory itself, and minimega refuses to launch a second
container on the same directory unless both containers are in snapshot mode.

### From a Docker image

Install the packages that your guest needs inside a container, export the
container, and add an `init`:

```bash
docker run -it --name mmbase debian:bookworm bash
apt-get update && apt-get install -y isc-dhcp-client iproute2 iputils-ping openssh-server
exit
mkdir /tmp/minimega/files/debianfs
docker export mmbase | sudo tar -x -C /tmp/minimega/files/debianfs
docker rm mmbase
```

Write the `init` script. It runs with an empty environment, so set `PATH`
explicitly:

```sh title="/tmp/minimega/files/debianfs/init"
#!/bin/sh
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

ip link set lo up
ip link set veth0 up
dhclient -v veth0

mkdir -p /run/sshd
/usr/sbin/sshd &

bash
```

Make it executable and launch:

```bash
sudo chmod 755 /tmp/minimega/files/debianfs/init
```

```minimega
vm config filesystem /tmp/minimega/files/debianfs
vm config net 100
vm launch container deb1
vm start deb1
```

To distribute the filesystem across a cluster, pack it as a tarball with a
single top-level directory and use the `tar:` prefix:

```bash
sudo tar -C /tmp/minimega/files -czf /tmp/minimega/files/debianfs.tar.gz debianfs
```

```minimega
vm config filesystem tar:debianfs.tar.gz
```

### From an LXC template

The [LXC](https://linuxcontainers.org/lxc/) `download` template fetches a
plain root filesystem. Copy it out of LXC's tree instead of pointing minimega
at the tree, and add the same `init` as above:

```bash
sudo lxc-create -t download -n base -- -d debian -r bookworm -a amd64
sudo cp -a /var/lib/lxc/base/rootfs /tmp/minimega/files/lxcfs
```

### Caveats

- Exported images often have no `/etc/resolv.conf`, or a stale one. If the
  DHCP server supplies DNS, `dhclient` writes one. Otherwise, create the file
  yourself.
- `init` starts with no `PATH` and no locale, so set what the image needs.
- Packages that you install while `snapshot` is `true` disappear on flush. To
  keep changes, launch with `snapshot false`, and switch back to snapshot mode
  to share the directory among many containers.

## See also

- [VM types](vmtypes.md)
- [Creating VMs from install media](newvm.md)
- [Disk images and the disk API](disk-images.md)
- [Command and Control (cc)](cc.md) for miniccc's flags
- [Routing with minirouter](router.md)
- [File management](file.md) for the `file:` and `tar:` prefixes
- References:
    - [`vm config kernel`](../reference/minimega.md#vm-config-kernel)
    - [`vm config initrd`](../reference/minimega.md#vm-config-initrd)
    - [`vm config filesystem`](../reference/minimega.md#vm-config-filesystem)
    - [`vm config init`](../reference/minimega.md#vm-config-init)
    - [`vm config preinit`](../reference/minimega.md#vm-config-preinit)
- [Debootstrap](https://wiki.debian.org/Debootstrap) and
  [EXTLINUX](https://wiki.syslinux.org/wiki/index.php?title=EXTLINUX) on the
  tools vmbetter drives
