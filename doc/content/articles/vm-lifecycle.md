---
description: Describe, launch, start, inspect, stop, and remove VMs of any type, save configurations for reuse, and see what each VM state means.
status: new
---

# VM lifecycle

minimega turns a description of a virtual machine into a running VM, and then
lets you start, stop, inspect, and remove it. The commands are the same for all
four VM types (`kvm`, `container`, `android`, and `firecracker`). The
type-specific details are in [VM types](vmtypes.md), and the
[VM config reference](vm-config-reference.md) lists every `vm config`
field.

You need a running minimega (see [Running minimega](running.md)) and something
to boot: a disk image, a kernel, a container filesystem, or an Android AVD. The
examples use the interactive prompt, but they also work in a command file or
through `minimega -e` (see [Command line and scripting](cli.md)).

## Configure, launch, start

minimega separates describing a VM from creating it and from running it:

1. `vm config ...` sets fields in the *current VM configuration*. Nothing is
   created yet.
2. `vm launch <type> <name or count>` copies the current configuration into one
   or more new VMs. Each VM begins in the `BUILDING` state: its instance
   directory, network taps, and (for KVM and Firecracker) the QEMU or
   Firecracker process exist, but the guest is not executing.
3. `vm start <target>` starts the guest and moves it to `RUNNING`.

The current configuration is a template that persists between launches, so the
same template can launch any number of VMs. Later `vm config` changes do not
affect a VM that you already launched. Each namespace keeps its own template and
its own saved configurations (see [Namespaces](namespaces.md)).

```minimega
vm config disks /images/ubuntu.qc2
vm config memory 4096
vm config vcpus 2
vm config net LAN
vm launch kvm web[1-3]
vm start all
```

## Describing a VM with `vm config`

`vm config` with no arguments prints the template: one block for the fields
that every type shares (`VM configuration:`) and one block for each type
(`KVM configuration:`, `Container configuration:`, `Android configuration:`, and
`Firecracker configuration:`).

Every field is a subcommand: `vm config memory` prints the current value and
`vm config memory 4096` sets it. minimega ignores fields that do not apply to
the type that you launch, so a leftover `vm config disks` does no harm to a
container, unless a disk has the `ro` option: then the launch fails. A
Firecracker launch fails for some leftover KVM fields, such as `cdrom` (see
[Firecracker VMs](firecracker.md#ignored-and-unsupported-settings)).

minimega resolves relative image paths under the files directory (`-filepath`).
Use an absolute path for an image that is stored elsewhere, or a `file:` prefix
to fetch the image from another host in the cluster (see
[File management](file.md)).

To reset the template, use `clear`:

```minimega
clear vm config disks      # reset one field to its default
clear vm config            # reset every field
```

`clear vm config` does not remove configurations that you saved with
`vm config save`. The [reference](../reference/minimega.md#clear-vm-config) and
the [VM config reference](vm-config-reference.md) list the fields that
you can clear and their defaults.

## Saved configurations

You can save the template under a name and restore it later, which is the
easiest way to keep several classes of VMs in one script:

```minimega
vm config disks /images/router.qc2
vm config memory 512
vm config save router

vm config disks /images/ubuntu.qc2
vm config memory 4096
vm config save endpoint

vm config restore router
vm launch kvm rtr
vm launch kvm 5 endpoint
```

- `vm config save <name>` stores a copy of the template.
- `vm config restore <name>` replaces the template with a saved copy.
  `vm config restore` with no name lists the saved names.
- `vm launch <type> <name or count> <config>` launches from a saved
  configuration without touching the template.
- `vm config clone <vm name>` copies the configuration of a launched VM into
  the template, without its UUID. If that VM has a static MAC address, you
  cannot launch from the template until you change the MAC.

minimega holds saved configurations in memory for each namespace. To keep a
configuration across restarts, put the `vm config` commands in a command file
(see [Command line and scripting](cli.md)).

## Launching VMs

```text
vm launch <kvm,container,android,firecracker> <name or count> [config]
```

The second argument is either a count or a name expression:

- A count (`vm launch kvm 5`) launches that many VMs named `vm-<n>`. `<n>`
  comes from a counter of the namespace and is not the VM ID.
- A name expression is a single name (`vm launch kvm web`), a comma-separated
  list (`vm launch kvm red,green,blue`), a range (`vm launch kvm web[1-10]`),
  or a mix of a list and a range (`vm launch kvm test[1-3],a[10-12]`).

Names can contain letters, digits, hyphens, underscores, and dots. A name cannot
be an integer or the reserved word `all`, and it must be unique within the
namespace across every host.

!!! warning "Use valid host names"
    A name must also be a valid host name of 2 to 253 characters: labels of
    letters, digits, and hyphens with dots between them, where no label starts
    or ends with a hyphen. For any other name, such as `a` or `web_1`,
    `vm launch` gives a warning. It also warns about a name that differs from an
    existing name only in letter case. minimega 4.0.0 will reject these names.

If minimega cannot create a VM, it puts the VM in the `ERROR` state and records
the reason in the `error` tag of the VM (see [Tags](#tags)). For example, the
disk image can be missing or QEMU can fail to start.

To share a disk image or a container filesystem between VMs, use snapshot mode
(`vm config snapshot true`, the default). Without it, minimega refuses to launch
a second VM on the same image.

If queueing is enabled in the namespace (`ns queueing true`), `vm launch` only
queues the VMs, and a bare `vm launch` hands the queue to the scheduler. See
[Namespaces](namespaces.md).

## Starting, stopping, killing, and flushing

The four lifecycle commands take a *VM target*:

```text
vm start <vm target>
vm stop <vm target>
vm kill <vm target>
vm flush [vm target]
```

A target is a VM name or ID, a comma-separated list, a range expression such as
`web[1-3,7]`, or the wildcard `all`. In a cluster, use names, because IDs are
unique only on each host.

Each command acts only on VMs in the states that it supports, and `all` can
cover fewer states than an explicit target:

| Command | Explicit target acts on | `all` acts on | Resulting state |
|---|---|---|---|
| `vm start` | `BUILDING`, `PAUSED`, `QUIT`, `ERROR` | `BUILDING`, `PAUSED` | `RUNNING` |
| `vm stop` | `RUNNING` | `RUNNING` | `PAUSED` |
| `vm kill` | `BUILDING`, `RUNNING`, `PAUSED` | same | `QUIT` |
| `vm flush` | `QUIT`, `ERROR` | `QUIT`, `ERROR` (no target means `all`) | removed |

In practice:

- `vm start all` never restarts a VM that quit or failed. After
  `vm kill a[10-12]`, name the VMs to restart them: `vm start a[10-12]`.
  minimega then relaunches each one from its original configuration.
- If `web1` is already running, `vm start web1` is an error, but
  `vm start all` silently skips running VMs.
- `vm stop` pauses the guest and keeps its memory, so `vm start` resumes the
  guest at the exact point where it stopped.
- `vm kill` is the equivalent of pulling the power cord. It terminates the
  process and blocks until the process is gone. For a clean stop, use
  [`vm shutdown`](#changing-a-running-vm) or shut the guest down from inside.
- `vm flush` removes `QUIT` and `ERROR` VMs from `vm info`, deletes their
  instance directories, and frees their names for reuse.

So the usual way to tear down an experiment is:

```minimega
vm kill all
vm flush
```

!!! warning "A flush discards disk writes"
    `vm flush` deletes the instance directory of a VM. With snapshot mode on
    (the default), that directory holds the overlay of each disk, so the disk
    writes of the VM are gone.

## VM states

`vm info` reports one of five states for each VM:

```mermaid
stateDiagram-v2
    [*] --> BUILDING : vm launch
    BUILDING --> ERROR : launch fails
    BUILDING --> RUNNING : vm start
    RUNNING --> PAUSED : vm stop, vm save
    PAUSED --> RUNNING : vm start
    RUNNING --> QUIT : vm kill, guest shuts down
    RUNNING --> ERROR : process exits abnormally
    PAUSED --> QUIT : vm kill
    BUILDING --> QUIT : vm kill
    QUIT --> RUNNING : vm start (explicit name)
    ERROR --> RUNNING : vm start (explicit name)
    QUIT --> [*] : vm flush
    ERROR --> [*] : vm flush
```

- `BUILDING`: created but never started. The process exists (QEMU, the
  container shim, the Android emulator, or Firecracker) and is waiting for
  `vm start`.
- `RUNNING`: the guest is executing.
- `PAUSED`: stopped by `vm stop` or by `vm save`.
- `QUIT`: the process exited, either because of `vm kill` or because the guest
  shut down.
- `ERROR`: the launch failed or the process exited abnormally. The `error` tag
  holds the message.

## Inspecting VMs

### `vm info`

`vm info` prints one row for each VM in the namespace, from every host. The full
table is wide, so trim it with the `.columns` and `.filter` prefixes:

```minimega
minimega$ .columns name,state,type,vlan vm info
host  | name | state    | type | vlan
node1 | web1 | RUNNING  | kvm  | [LAN (101)]
node1 | web2 | RUNNING  | kvm  | [LAN (101)]
node1 | web3 | BUILDING | kvm  | [LAN (101)]
```

The leading `host` column comes from the `.annotate` builtin (on by default) and
is not a `vm info` column. `vm info summary` shows only the key columns (`id`,
`name`, `state`, `type`, `uuid`, `cc_active`, `vlan`). The
[VM config reference](vm-config-reference.md#vm-info-columns) lists every
column.

`.filter` matches a column value: `=` and `!=` compare whole values (case
insensitive), and `~` and `!~` match substrings, which is useful for names:

```minimega
.filter state!=running .columns name,state vm info
.filter name~web .columns name,state vm info
.columns id,name .filter state=quit .csv true vm info
```

You can stack filters and column selections, and `.csv true` or `.json true`
changes the output format for scripts (see
[Command line and scripting](cli.md)). The innermost builtin runs first. If the
filter names a column that `.columns` drops, put `.columns` to the left of
`.filter`. In the other order, the filter sees a table without that column and
fails.

### `vm top`

`vm top [duration]` samples host-side resource usage for each VM over the given
number of seconds (default one). It reports:

- `virt`, `res`, and `shr` memory in MB
- host `cpu` and guest `vcpu` percentages
- total CPU `time`
- the number of `procs` inspected
- `rx`/`tx` rates in MB/s

### Tags

Tags are free-form key/value pairs on a VM. minimega uses them for its own
bookkeeping (the `error` tag). You can also use them to record groups, roles,
or anything else that a script or visualization needs:

```minimega
vm tag web[1-3] role frontend
vm tag web1                 # show all tags of web1
vm tag all role             # show one tag for every VM
clear vm tag web1 role
```

`vm config tags <key> <value>` puts a tag in the template, so every VM that you
launch afterwards carries it, and `clear vm config tag <key>` removes it again.
Tags appear in the `tags` column of `vm info`.

## Changing a running VM

These commands act on VMs after launch:

- `vm shutdown <target>` asks the guest of a running KVM VM to shut down, as the
  power button of a computer does (an ACPI event). It returns at once. The
  guest decides when to power off and can ignore the request. `vm info` shows
  `QUIT` after the guest powers off. A Firecracker VM gets Ctrl-Alt-Del instead,
  and its guest needs the i8042 and AT keyboard drivers.
- `vm net add|connect|disconnect|bond` adds, moves, or removes network
  interfaces. A Firecracker VM supports only `connect` and `disconnect`. See
  [Host networking](networking.md).
- `vm cdrom eject|change <target> ...` swaps the CD-ROM image of a KVM VM.
- `vm hotplug add <target> <file> [1.1|2.0|3.0]` attaches a disk image as a USB
  drive to a KVM VM. USB 3.0 needs `vm config usb-use-xhci true`, which is the
  default. `vm hotplug` lists attached drives, and
  `vm hotplug remove <target> <id or all>` detaches them.
- `vm screenshot <name> [max dimension]` writes `screenshot.png` to the VM's
  instance directory. `vm screenshot <name> file <path>` writes it elsewhere.
  Firecracker VMs have no graphics device, so they do not support it.
- `vm qmp <name> '<json>'` sends a raw QMP command to a KVM VM.
  `vm serial <name> [port] [milliseconds] [bytes]` reads a bounded snapshot from
  one of its serial sockets. See [VM types](vmtypes.md). For a Firecracker VM,
  `vm serial <name> 0` returns the last part of its console log.
- `vm save <name> [filename]` writes the memory state and disk of a KVM or
  Firecracker VM to files. See
  [Saving and restoring experiments](save-restore.md).
- `vm memory-dump <name> <file>` writes the guest memory of a running or paused
  KVM or Firecracker VM to an ELF core file for memory analysis tools. A KVM
  guest stops while QEMU writes the file, and a Firecracker guest pauses only
  while Firecracker writes its snapshot. A relative path is relative to the files
  directory, and the file must not exist. `vm memory-dump` with no arguments
  shows the progress of the dumps. A Firecracker VM also has a `raw` format (see
  [Memory dumps](firecracker.md#memory-dumps)).
- `vm reset-disk <target>` builds the disks of a Firecracker VM again after it
  quits, and `vm export-disk <name> <file> [raw|qcow2]` writes its first disk to
  an image file. See
  [Firecracker VMs](firecracker.md#shut-down-reset-and-export-disks).

## The instance directory

Every VM owns a directory under the base path (`-base`, by default
`/tmp/minimega`) that is named after its ID: `/tmp/minimega/<id>/`. It holds:

- `config`: the `vm config` commands that recreate the VM, in the same form that
  `ns save` records in its `launch.mm`. When `vm net` changes the interfaces or
  bonds of the VM, minimega rewrites this file.
- `state`: the current state name, updated on every transition.
- `taps` and `bonds`: the host-side interface names.
- `disk-<n>.qcow2`: if snapshot mode is on (KVM and Android), the snapshot
  overlay of each disk.
- `serial<n>` and `virtio-serial<n>`: Unix sockets for the serial and
  virtio-serial ports of a KVM VM.
- `fifo<n>`: named pipes shared with a container.
- `screenshot.png` from `vm screenshot`, `qemu.log` for bare-metal KVM VMs, and
  `android-emulator.log` for Android VMs.
- `console.log`, `firecracker.log`, and `jailer.log` for Firecracker VMs. The
  instance directory of a Firecracker VM is a link to a directory under
  `-firecracker-dir`.

A symlink `/tmp/minimega/namespaces/<namespace>/<uuid>` points at the same
directory, so tools can find a VM by namespace and UUID instead of by the
per-host ID. `vm flush` deletes the directory and the symlink.

## See also

- [VM types](vmtypes.md) for what happens inside each type at
  launch
- [VM config reference](vm-config-reference.md) for every field and
  `vm info` column
- [Namespaces](namespaces.md) for queueing, scheduling, and per-namespace
  configuration
- [Saving and restoring experiments](save-restore.md)
- [Command line and scripting](cli.md) for `.columns`, `.filter`, and command
  files
- References:
    - [`vm`](../reference/minimega.md#vm)
    - [`vm launch`](../reference/minimega.md#vm-launch)
    - [`vm config`](../reference/minimega.md#vm-config)
    - [`vm info`](../reference/minimega.md#vm-info)
    - [`vm shutdown`](../reference/minimega.md#vm-shutdown)
    - [`vm memory-dump`](../reference/minimega.md#vm-memory-dump)
    - [`vm reset-disk`](../reference/minimega.md#vm-reset-disk)
    - [`vm export-disk`](../reference/minimega.md#vm-export-disk)
    - [`vm tag`](../reference/minimega.md#vm-tag)
    - [`vm top`](../reference/minimega.md#vm-top)
