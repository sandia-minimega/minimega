---
description: Save the memory and disk of one KVM or Firecracker VM, or of every such VM in a namespace, and restore them later to continue the experiment.
status: new
---

# Saving and restoring experiments

minimega can save the memory and disks of a running KVM or Firecracker VM to
files, and later boot a new VM that continues exactly where the saved one
stopped. `vm save` does this for one VM. `ns save` does it for every VM in a
namespace and also writes a script that relaunches them.

Firecracker VMs write other files and use other fields for the restore. The
file names and the `vm config state` steps on this page are for KVM VMs. For
Firecracker VMs, see
[Save and restore](firecracker.md#save-and-restore) in Firecracker VMs.

Saving captures running state. Snapshot mode and the `disk` API manage disk
images instead, see [Disk images and the disk API](disk-images.md).

!!! note "Changed in 3.0"
    In 3.0, `vm save` replaced `vm migrate` and `vm snapshot`, `ns save`
    replaced `ns snapshot`, and `vm config state` replaced `vm config migrate`.
    The old names still work, but they are deprecated.

## What is saved

For each KVM VM, `vm save` produces two files:

- `<name>.hdd`: the snapshot overlay of the first disk at the moment of the
  save. It still depends on the original backing image. Additional disks get a
  numeric suffix, for example `<name>.hdd.1`. A VM with `snapshot false`, or
  with no disk at all, gets no `.hdd` file.
- `<name>.state`: the memory and device state of the VM.

A state file only works with the disk that was saved with it. Saving pauses the
VM, and it stays `PAUSED` until you `vm start` it.

Containers and Android VMs cannot be saved. `vm save` refuses them, and
`ns save` records only their configuration, so they relaunch without saved
state. A save also does not include host taps, VLAN aliases, captures, or `cc`
commands that are in flight.

!!! warning
    A save writes the full memory of every VM plus the overlay of every disk.
    Make sure that the files directory has enough free space.

## Saving one VM

```text
vm save <vm name> [filename]
```

```minimega
vm save web1
vm save web1 experiments/day1/web1
```

Without a filename, the files go to `saved/<vm name>.hdd` and
`saved/<vm name>.state` in the files directory (`-filepath`). A relative
filename is also relative to that directory. minimega creates missing
directories and overwrites existing files.

`vm save` copies the disk, starts the memory save in the background, and
returns.

!!! warning
    Stop the VM first with `vm stop <vm name>`. Otherwise it can write to its
    disk after the copy, and the saved disk and memory do not agree. `ns save`
    stops all VMs for you.

`vm save` with no arguments reports the memory saves:

```minimega
minimega$ vm save
id | name | status | complete (%)
3  | web1 | active | 42.17
```

The `status` column is `active`, `completed`, or `failed`.

## Restoring one VM

Configure a VM the same way as the one that you saved. Memory, vCPUs, machine
type, serial ports, and network interfaces must match, because QEMU restores
the device state. Point `vm config state` at the state file and
`vm config disks` at the saved disk. Then launch and start the VM:

```minimega
clear vm config
vm config memory 4096
vm config vcpus 2
vm config net LAN
vm config disks saved/web1.hdd
vm config state saved/web1.state
vm launch kvm web1
vm start web1
```

A Linux miniccc agent that connects over the virtio-serial port gets the UUID of
the restored VM when it connects. An agent that connects over TCP, a Windows
agent, or a Linux agent from minimega 3.4.0 or earlier, keeps the UUID of the
saved VM. To use `cc` with such an agent, also set `vm config uuid` to that UUID,
which the `uuid` column of `vm info` shows. The script that `ns save` writes sets
it for you.

With snapshot mode on (the default), the new VM writes to an overlay and the
saved `.hdd` stays intact, so you can restore the same save as often as you
want. Afterward, clear the field with `clear vm config state`, or the next VM
that you launch also tries to resume from it.

A VM with `snapshot false` writes to its image directly and has no `.hdd` file.
To checkpoint such a VM, copy the image while the VM is paused after the save,
and name the copy in `vm config disks`. Do the same in the script that
`ns save` writes, which still names a `.hdd` file for the VM.

## Saving a whole namespace

```text
ns save [name]
```

`ns save <name>` pauses every VM in the active namespace with `vm stop all`,
calls `vm save` for each KVM VM and for each Firecracker VM that is running or
paused, and writes everything to one directory:

```text
<filepath>/saved/<name>/web1.hdd
<filepath>/saved/<name>/web1.state
<filepath>/saved/<name>/web2.hdd
<filepath>/saved/<name>/web2.state
...
<filepath>/saved/<name>/launch.mm
```

The directory must not already exist. In a cluster, each host saves its own VMs
into its own files directory. `launch.mm` names the files with the `file:`
prefix, so any host can fetch them from the host that holds them (see
[File management](file.md)). If `<name>` is an absolute path, minimega uses it
as the directory and writes local paths into `launch.mm`, so each host must
hold the files at those paths.

`launch.mm` selects the namespace and then recreates each VM. It writes the
configuration of the VM with the saved disk and state paths, and launches the
VM by name. This is an abbreviated example:

```minimega
namespace "exp"

ns queueing false

clear vm config
vm config memory 4096
vm config networks LAN
vm config state file:saved/exp/web1.state
vm config disks file:saved/exp/web1.hdd
vm launch kvm "web1"

clear vm config
vm config filesystem /images/containerfs
vm launch container "svc1"

vm start all
# the save process saves the VMs in a paused state, so do a stop/start
shell sleep 10
vm stop all
vm start all
```

The script names the saved copy of only the first disk of each VM. For a VM
with more disks, change its `vm config disks` line to the saved copies, for
example `web1.hdd.1` for the second disk, before you replay the script.
Otherwise, the VM resumes with original disks that do not match its saved
memory.

Like `vm save`, `ns save` returns while the memory saves of KVM VMs continue in
the background. For Firecracker VMs, it waits until the files are complete.
`ns save` with no arguments summarizes the saves:

```minimega
minimega$ ns save
completed | total
2         | 3
```

The VMs stay paused. Start them again with `vm start all`, or tear the
experiment down after the saves complete.

## Restoring a namespace

!!! warning
    Before you kill the original VMs, run `ns save` with no name. Make sure
    that `completed` equals `total` and that `total` is the number of KVM VMs
    plus the number of saved Firecracker VMs, because a save that did not start
    is not counted. `ns save` cannot show the saves of VMs that are gone.

After that check, kill and flush the original VMs, because VM names are unique
within a namespace, and replay the script:

```minimega
read /tmp/minimega/files/saved/exp/launch.mm
```

The script starts with `namespace "exp"`, so it creates or selects that
namespace. The trailing stop/start pair in the script resumes the guests after
QEMU finishes loading their state.

## Configuration templates are not saves

`vm config save` and `vm config restore` store and recall *templates*: which
image, how much memory, which networks. The namespace holds them in memory, and
they contain no runtime state. Use templates to describe classes of VMs in a
script, and use `vm save` and `ns save` to checkpoint an experiment that is
running.

`disk snapshot` and `disk commit` work on image files, and
`vm config snapshot` decides whether a VM writes to an overlay or to the image
itself. None of them capture memory.

## See also

- [VM lifecycle](vm-lifecycle.md)
- [Namespaces](namespaces.md)
- [Firecracker VMs](firecracker.md#save-and-restore)
- [Disk images and the disk API](disk-images.md)
- [File management](file.md) for the files directory and the `file:` prefix
- References:
    - [`vm save`](../reference/minimega.md#vm-save)
    - [`vm config`](../reference/minimega.md#vm-config) (the `state` field)
    - [`ns`](../reference/minimega.md#ns)
