---
description: Build the client and router guest images of the course with vmbetter, put them in the files directory, and boot one VM from each image.
---

# Chapter 2: Get VM images

A VM needs something to boot. In this chapter you build the two guest images
that the whole course runs on. The *client* image starts the miniccc agent at
boot, and the *router* image also runs minirouter, dnsmasq, and bird. vmbetter
builds both from the configurations that ship with minimega. Both are Debian
systems, and both come out as a kernel and initrd pair. At the end, the four
files are in the files directory of minimega, and you boot one VM from each
image to check that the images work.

This chapter assumes a running minimega from [chapter 1](01-install.md). It
runs only the two builds that the course needs.
[Building images with vmbetter](../../articles/vmbetter.md) covers vmbetter
itself, its configuration format, disk and ISO builds, and container
filesystems.

## What you are building

A *kernel and initrd pair* is a Linux kernel plus an initramfs that contains
the entire root filesystem. QEMU loads both into memory, and the guest runs from
RAM. It boots in a few seconds, never touches a disk, and is identical to every
other VM that starts from the pair, which suits disposable experiment nodes.
The cost is that nothing persists across a reboot and that the whole system
must fit in memory, which is why the images are small.

The two configurations in `misc/vmbetter_configs/` differ only in what runs at
boot:

- `miniccc.conf` inherits `default.conf` (a kernel, a DHCP client, an SSH
  server, and the usual network tools, with password-less root logins). Its
  `/init` brings up `eth0` with DHCP, starts `sshd` and
  `/miniccc -serial /dev/virtio-ports/cc`, and opens a root shell on the
  console. This is the client image that `vm-left` and `vm-right` boot.
- `minirouter.conf` adds the `dnsmasq`, `bird` and `iptables` packages. Its
  `/init` has no `eth0` DHCP step. It turns on IPv4 and IPv6 forwarding and
  starts `/minirouter` next to `/miniccc`. This is the router image.

The miniccc agent lets minimega run commands inside a guest without any
network, and the router receives its configuration through the agent in the
next chapter. Because the images carry the agent from the start, the [command
and control API](08-cc.md) works as soon as a VM is up.

## Install the build tools

vmbetter must run as root. A kernel and initrd build needs only `debootstrap`,
`chroot`, `cp`, and `bash`:

```bash
sudo apt install debootstrap        # Debian and Ubuntu
sudo dnf install debootstrap        # RHEL-family; enable EPEL first if dnf cannot find it
```

Disk and ISO builds need more (`qemu-utils`, `extlinux`, `squashfs-tools`,
`genisoimage`). The
[vmbetter guide](../../articles/vmbetter.md#installing-vmbetter-and-its-dependencies)
lists them. Skip those for now.

## Where the agent binaries come from

The overlay directories next to the configurations contain the files that
vmbetter copies over the root of the new system. `miniccc_overlay/` holds the
`init` script and a link named `miniccc`, and `minirouter_overlay/` also holds
a link named `minirouter`. The links point at `../../../bin/`. This path
resolves to `/opt/minimega/bin/` on a package install and to `bin/` in a source
tree. vmbetter follows the links, so check that they resolve before you build.
`ls -L` fails on a dangling link:

```bash
ls -L /opt/minimega/misc/vmbetter_configs/miniccc_overlay/
ls -L /opt/minimega/misc/vmbetter_configs/minirouter_overlay/
```

If either command reports a missing file, put copies of `miniccc` and
`minirouter` where the links point (a `bin/` directory three levels above the
overlay). Alternatively, remove the links and copy the binaries into the
overlays in their place.

The agents in an image must come from the same release as the daemon. A client
from a different version logs a mismatch warning and can drop commands.

## Build the two pairs

vmbetter writes `<name>.kernel` and `<name>.initrd` into the current directory,
so run it from the files directory of minimega, where the next chapters look
for the results. `-level info` shows progress. `-branch bookworm` pins the
Debian release that `debootstrap` installs (the default is `testing`).

Use the name of the release, not `stable`. `stable` is now Debian 13 (trixie),
which no longer carries the `ntp` and `dnsutils` packages that
`misc/vmbetter_configs/default.conf` installs. The build then stops with
`E: Couldn't find these debs: dnsutils ntp`.

=== "Package"

    On a package install, run the two builds from the files directory:

    ```bash
    sudo sh -c 'cd /tmp/minimega/files && /opt/minimega/bin/vmbetter -level info -branch bookworm /opt/minimega/misc/vmbetter_configs/miniccc.conf'
    sudo sh -c 'cd /tmp/minimega/files && /opt/minimega/bin/vmbetter -level info -branch bookworm /opt/minimega/misc/vmbetter_configs/minirouter.conf'
    ```

=== "Docker"

    The Docker image contains `vmbetter` but not `debootstrap` or the
    configurations. Build on the host with the binary from the container and
    the configurations from the repository. The container shares
    `/tmp/minimega`, so the output is visible inside the container:

    ```bash
    sudo docker cp minimega:/opt/minimega/bin/vmbetter /usr/local/bin/vmbetter
    git clone --depth 1 https://github.com/sandia-minimega/minimega.git ~/minimega
    mkdir -p ~/minimega/bin
    sudo docker cp minimega:/opt/minimega/bin/miniccc ~/minimega/bin/miniccc
    sudo docker cp minimega:/opt/minimega/bin/minirouter ~/minimega/bin/minirouter
    sudo sh -c "cd /tmp/minimega/files && /usr/local/bin/vmbetter -level info -branch bookworm $HOME/minimega/misc/vmbetter_configs/miniccc.conf"
    sudo sh -c "cd /tmp/minimega/files && /usr/local/bin/vmbetter -level info -branch bookworm $HOME/minimega/misc/vmbetter_configs/minirouter.conf"
    ```

    A fresh clone has no `bin/` directory, so the overlay links dangle until
    the two `docker cp` lines put the agents of the container where the links
    point. Agents from the container also match the version of the daemon.

=== "Source"

    In a source tree, the `misc/vmbetter.bash` script wraps the same two builds
    with the same flags, and it expects the binaries in `bin/`. It pins
    `branch=stable`, so first change that line to `branch=bookworm`, for the
    reason above. The script writes into the current directory, so run it from
    the repository root and then move the results:

    ```bash
    sudo bash misc/vmbetter.bash miniccc minirouter
    sudo mv miniccc.kernel miniccc.initrd minirouter.kernel minirouter.initrd /tmp/minimega/files/
    ```

Each build runs `debootstrap` against the Debian mirror and installs the listed
packages, so it takes several minutes and downloads a few hundred megabytes.
When both builds finish, list the files:

```bash
ls -l /tmp/minimega/files/
```

```text
miniccc.initrd
miniccc.kernel
minirouter.initrd
minirouter.kernel
```

## Where images live

`/tmp/minimega/files` is the *files directory* of minimega. The `-filepath` flag
sets it (`MM_FILEPATH` under systemd or Docker), and the default is
`<base>/files`. Two properties make it the right place for images:

- A relative path in `vm config kernel`, `vm config initrd`, `vm config disks`,
  and the other image fields resolves inside the files directory. The course
  can therefore write `vm config kernel miniccc.kernel`, and the same script
  works on any host that has the files there.
- The `file` API serves the directory to the rest of a cluster. In a multi-host
  experiment, minimega fetches an image named `file:miniccc.kernel` from
  whichever node has it before the VM launches. [Chapter 20](20-clusters.md)
  uses this.

`file list /` from the prompt shows what minimega sees there:

```minimega
file list /
```

minimega serves anything else in the directory the same way: the protonuke
binary in [chapter 11](11-traffic.md), scripts that you push to guests with
`cc send`, and the screenshots that miniweb serves under its Files page.

## Boot one VM from each image

Before you build on the images, check that both boot and that miniccc
connects. `vm config kernel` and `vm config initrd` point the next launch at a
pair, `vm launch kvm <name>` creates a VM from the current description, and
`vm start` boots it. Both VMs go into a namespace of their own, so they are easy
to remove. [Chapter 3](03-router-sandwich.md) explains namespaces in detail.

```minimega
namespace sandwich
vm config kernel miniccc.kernel
vm config initrd miniccc.initrd
vm config memory 3072
vm launch kvm client-test
vm config kernel minirouter.kernel
vm config initrd minirouter.initrd
vm launch kvm router-test
vm start all
```

Give the guests a minute or two. The `init` of the images waits ten seconds for
devices to settle before it starts anything, so `cc_active` takes a while to
turn `true`. This column says whether a miniccc agent is connected. A `shell`
loop can wait for it. The loop asks minimega every three seconds until two VMs
report `true`, and it gives up after five minutes. [Chapter
3](03-router-sandwich.md#start-in-order) explains the loop:

```minimega
shell timeout 300 sh -c "until minimega -e .annotate false .columns cc_active,ip namespace sandwich vm info 2>/dev/null | grep -c 'true' | grep -qx 2; do sleep 3; done"
```

Then look:

```minimega
minimega$ .annotate false .columns name,state,cc_active vm info
name        | state   | cc_active
client-test | RUNNING | true
router-test | RUNNING | true
```

If a VM is `RUNNING` but `cc_active` stays `false`, the overlay link usually
dangled, and the image has no `/miniccc`. Fix the link, and then rebuild. If a
VM is in `ERROR`, the `error` tag says why, and `vm tag client-test error`
prints it. The most common causes are a misspelled image name and a host
without KVM.

Then remove the test VMs. `vm kill` stops them and leaves them in the `QUIT`
state, and `vm flush` forgets them:

```minimega
vm kill all
vm flush
```

The script for this chapter runs the whole test, so you can rerun it any time
that you rebuild an image:

```minimega title="02-images.mm"
--8<-- "training/miniclass/scripts/02-images.mm"
```

[Download this example](scripts/02-images.mm){ download="02-images.mm" }

## Other kinds of image

The course uses only kernel and initrd pairs, but the same `vm config` and
`vm launch` commands boot anything that QEMU can boot, and they also run
containers:

- A disk image that vmbetter builds: `vmbetter -disk -size 4G ...` produces a
  bootable qcow2 from a configuration that installs an init system. Use it for
  guests that need to keep state across reboots.
- A disk image that you install from an ISO: you can install any distribution,
  or Windows, into an empty qcow2 through its own installer, and then give the
  image miniccc with `disk inject`.
  [Creating VMs from install media](../../articles/newvm.md) walks through it.
  [Disk images and the disk API](../../articles/disk-images.md) covers
  snapshots, backing chains, and injection.
- A container root filesystem: `vmbetter -rootfs`, or the `minicccfs` and
  `minirouterfs` targets of `misc/vmbetter.bash`, produce a directory tree that
  `vm launch container` runs without a kernel of its own.
  [Chapter 17](17-containers.md) builds one.

## What you built

- `miniccc.kernel` and `miniccc.initrd`, the client image, with the miniccc
  agent started at boot.
- `minirouter.kernel` and `minirouter.initrd`, the router image, with
  minirouter, dnsmasq and bird on top of the client image.
- Both in `/tmp/minimega/files`, and each booted once with a connected agent.

## Where to read more

- [Building images with vmbetter](../../articles/vmbetter.md): configuration
  files, overlays, every flag, disk and ISO builds, container filesystems.
- [Creating VMs from install media](../../articles/newvm.md) and
  [Disk images and the disk API](../../articles/disk-images.md) for
  installed-OS images.
- [File management](../../articles/file.md): the files directory and the
  `file:` prefix.
- References:
    - [`vm config kernel`](../../reference/minimega.md#vm-config-kernel)
    - [`vm config initrd`](../../reference/minimega.md#vm-config-initrd)
    - [`vm launch`](../../reference/minimega.md#vm-launch)
    - [`file`](../../reference/minimega.md#file)

## Next

[Chapter 3: The router sandwich](03-router-sandwich.md) builds the experiment
that the rest of the course extends.
