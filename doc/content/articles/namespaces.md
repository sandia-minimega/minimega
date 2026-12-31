---
description: Use namespaces to pool the nodes of a cluster, schedule VMs across those nodes, and keep experiments separate.
---

# Namespaces

Namespaces let you configure and launch VMs across a cluster without deciding
which host runs each VM. They also keep experiments separate, so several people
can share the same hosts. Every VM, tap, capture, VLAN alias, and `vm config`
template belongs to exactly one namespace, and the `vm`, `host`, `cc`, and
`capture` commands operate on the active namespace.

The design goal was to leave the single-host API alone. A script that runs an
experiment on your laptop runs unchanged on a hundred-node cluster, after the
namespace contains those nodes. [Cluster setup](cluster.md) covers how to build
the cluster itself (the mesh and `deploy`).

## The default namespace

minimega starts in the `minimega` namespace, which is special in two ways. If
you delete it, minimega recreates it automatically. At creation, it contains
only the local node. To run VMs on other nodes from the default namespace, add
the nodes with `ns add-hosts`.

The prompt shows the active namespace. You can also start the command line or
`-e` with a namespace preselected. `minimega -attach -namespace foo` and
`minimega -e -namespace foo vm info` prepend `namespace foo` to every command
(see [Running minimega](running.md)).

## The `namespace` command

`namespace <name>` creates the namespace, unless it already exists, and makes
it active:

```minimega
minimega[minimega]$ namespace foo
minimega[foo]$
```

From then on, commands apply to resources that belong to `foo`. In a cluster, a
new namespace contains every node in the mesh except the local node, which
minimega treats as the head node. If the mesh has no peers, the namespace
contains only the local node. The names `all`, `.`, and `..` are reserved.

`clear namespace` returns to the default namespace without deleting anything:

```minimega
minimega[foo]$ clear namespace
minimega[minimega]$
```

`namespace` alone lists the namespaces:

```minimega
minimega[minimega]$ namespace
host | namespace | vlans    | active
mm0  | foo       |          | false
mm0  | minimega  | 101-4096 | true
```

The `vlans` column is empty until the namespace has its own VLAN range (see
[VLANs](#vlans) below).

To run a single command in another namespace without switching, prefix it
with the namespace name. These two forms are equivalent:

```minimega
minimega[minimega]$ namespace foo .columns name,state vm info
minimega[minimega]$ .columns name,state namespace foo vm info
```

!!! warning
    `clear namespace <name>` destroys a namespace on every host in the cluster.
    It kills the VMs of the namespace, stops its captures, deletes its VLAN
    aliases and host taps, and tears down any `ns bridge` that the namespace
    created. `clear namespace all` destroys every namespace, and minimega
    recreates the default namespace empty. `clear all` runs
    `clear namespace all`, so it kills every VM on every node in the mesh,
    including the VMs of other users.

## The `ns` command

`ns` inspects and changes the active namespace.

### Hosts

```minimega
minimega[foo]$ ns hosts
ccc[1-5]
minimega[foo]$ ns add-hosts ccc[6-10]
minimega[foo]$ ns del-hosts ccc[1,3,5,7,9]
```

`ns add-hosts` accepts names, ranges, `localhost`, and `all` (every mesh
peer). A host must already be part of the mesh. `ns del-hosts all` empties the
host list.

### Queueing and the scheduler

Each namespace has its own `vm config` template and its own saved
configurations, so users do not overwrite the configuration of other users.
`vm launch <type> <name> <saved config>` works for each namespace, as described
in [VM lifecycle](vm-lifecycle.md#saved-configurations).

By default, `vm launch` creates VMs immediately. The scheduler picks a host for
each VM and launches it there. If queueing is enabled, `vm launch` only adds VMs
to a queue, and `vm launch` with no arguments (or `ns schedule`) runs the
scheduler. Queueing lets the scheduler see the whole experiment before it
places anything:

```minimega
minimega[foo]$ ns queueing true
minimega[foo]$ vm launch kvm vm-a
minimega[foo]$ vm launch kvm vm-b
minimega[foo]$ ns queue
... configuration of vm-a and vm-b ...
minimega[foo]$ vm launch
minimega[foo]$ ns schedule status
host | start               | end                 | state     | launched | failures | total | hosts
mm0  | 02 Jan 06 15:04 MST | 02 Jan 06 15:04 MST | completed | 2        | 0        | 2     | 1
```

`ns queue` shows what is waiting, and `ns flush` discards the queue without
launching anything. `ns schedule status` lists every scheduler run so far.
Queued VMs do not appear in `vm info` until minimega launches them.

### Load

The scheduler places each VM on the least loaded host. `ns load` shows or
changes how the scheduler measures load, from the `host` statistics of every
host in the namespace:

- `cpucommit` (the default): total vCPU commit divided by the number of CPUs
- `memcommit`: total memory commit divided by total memory
- `netcommit`: total number of network interfaces

The commits count every VM on the host, in any namespace, so the scheduler
avoids hosts that are already busy with other experiments. The scheduler always
sorts a host that reached its `coschedule` limit last.

### Placement hints

Three `vm config` fields pin VMs to hosts or to each other:

- `vm config schedule <host>` puts the VM on that host.
- `vm config coschedule <n>` limits how many other VMs can share the host.
  `0` means the VM runs alone. `-1` (the default) means no limit.
- `vm config colocate <vm>` puts the VM on the same host as a VM that is
  already launched or queued.

If the scheduler cannot satisfy a hint, `vm launch` fails and launches no VM,
even in a namespace with one host. A VM counts against the `coschedule` limit
until you flush it.

For example, these commands launch `solo` on `ccc50` and keep every other VM
off that host:

```minimega
vm config schedule ccc50
vm config coschedule 0
vm launch kvm solo
```

These commands put `vm-b` next to `vm-a` and let nothing else join them:

```minimega
vm launch kvm vm-a
vm config colocate vm-a
vm config coschedule 1
vm launch kvm vm-b
```

You cannot set `schedule` and `colocate` in the same template. With
`coschedule 3` on a range such as `quad[0-3]`, the four VMs do not share a
host. The least-loaded rule spreads them out, unless you also `colocate` them.

### Dry runs

`ns schedule dry-run` computes a placement for the queued VMs without
launching them. `ns schedule mv` edits the placement, `ns schedule dump` prints
it, and `ns schedule` then launches the VMs according to it:

```minimega
minimega$ ns queueing true
minimega$ vm launch kvm vm[0-3]
minimega$ ns schedule dry-run
host | vm  | dst
mm0  | vm0 | mm0
mm0  | vm1 | mm1
mm0  | vm2 | mm2
mm0  | vm3 | mm3
minimega$ ns schedule mv vm0 mm1
minimega$ ns schedule mv vm[1-2] mm0
minimega$ ns schedule dump
host | vm  | dst
mm0  | vm0 | mm1
mm0  | vm1 | mm0
mm0  | vm2 | mm0
mm0  | vm3 | mm3
minimega$ ns schedule
```

You can move only named VMs, because VMs that you launch by count
(`vm launch kvm 4`) get their names at launch.

The edited placement applies to the next launch only. `ns flush`,
`ns del-hosts`, and a `vm launch` that adds VMs discard it.

### Private bridges

`ns bridge <name> [vxlan,gre]` creates a bridge on every host in the namespace
and connects them with a full mesh of GRE (the default) or VXLAN tunnels. Each
namespace uses its own tunnel key, so the bridges stay isolated:

```minimega
namespace foo
ns bridge foo
vm config net foo,LAN
vm launch kvm 2
```

Bridge names themselves are not namespaced, so we recommend that you prefix
them with the namespace name. `ns del-bridge <name>` destroys the bridge, and
`clear namespace <name>` does it for you.

### Running commands on every host

`ns run <command>` runs a command on every host in the namespace and collects
the responses. If the head node is a member, `ns run` includes it. It replaces
`mesh send all` for namespace-scoped work. You cannot run `read`, `mesh send`,
`vm launch`, or a nested `ns run` this way.

```minimega
minimega[foo]$ ns run host
```

### Saving a namespace

`ns save <name>` pauses every VM in the namespace, saves the memory state and
disk of each KVM VM, and writes a `launch.mm` that relaunches the experiment.
It records containers and Android VMs as configuration only, because `vm save`
supports KVM VMs alone. `ns save` with no arguments reports progress. See
[Saving and restoring experiments](save-restore.md) for the file layout and the
restore procedure.

## Other commands inside a namespace

### `vm`

All `vm` commands are namespace aware. minimega sends them to every host in the
namespace and collects the responses on the issuing node, so `vm info`,
`vm start`, and the rest see VMs wherever they run. VM names are unique within a
namespace across hosts. VMs of the same name can exist in different namespaces.
`vm launch` warns about `WEB1` when `web1` is already in the namespace, because
host names are not case-sensitive. minimega 4.0.0 will reject such a name. IDs
are unique only for each host, so address VMs by name.

### VLANs

Each namespace resolves VLAN aliases separately, so `LAN` in namespace `foo` is
a different VLAN from `LAN` in namespace `bar`. If you set
`vlans range <min> <max>` in the default namespace, it applies to every
namespace that does not have its own range. See
[Host networking](networking.md).

### `cc`

Every namespace runs its own `cc` server, which writes responses under
`<filepath>/<namespace>/miniccc_responses/`. The default namespace uses
`<filepath>/miniccc_responses/`. See [Command and Control (cc)](cc.md).

### `host`

minimega broadcasts `host` to every host in the active namespace, and `host`
reports one row for each host. The VM statistics that it reports count VMs in
every namespace.

### `capture`

Capturing traffic for a VM is namespace aware. The capture runs on the host
where the VM lives, and you can fetch the file with `file get` after the
capture completes. We recommend that you do not capture a whole bridge in a
shared cluster, because the bridge can carry traffic from other experiments.
See [Network capture](capture.md).

VM and bridge captures accept options after the file name, such as
`snaplen=128` or `filter="tcp port 80"`. These options apply to one capture
only, so you do not have to change the namespace settings around a capture.

To capture all the traffic of a namespace on all its hosts into one file, use
`capture pcap namespace <filename>`. Each host mirrors the edge ports of the
namespace, that is, its VM, container and host taps, and sends the frames to
the node that runs the command. That node merges the frames in timestamp order.
Each frame is in the file once, also when it crosses a GRE or VXLAN tunnel.
To order the frames, that node adds the measured clock offset of each host to
the host timestamps. The file keeps the host timestamps. Frames that a host
sends before the first acknowledgment from that node have no offset
correction. Thus, keep the clocks of the hosts synchronized with chrony or
PTP. Every mesh node must run a minimega that supports namespace captures. See
`help capture pcap namespace`.

## See also

- [Cluster setup](cluster.md)
- [VM lifecycle](vm-lifecycle.md)
- [Saving and restoring experiments](save-restore.md)
- [Running minimega](running.md) for the `-namespace` flag
- References:
    - [`namespace`](../reference/minimega.md#namespace)
    - [`ns`](../reference/minimega.md#ns)
    - [`clear namespace`](../reference/minimega.md#clear-namespace)
    - [`vm config schedule`](../reference/minimega.md#vm-config-schedule)
    - [`vm config coschedule`](../reference/minimega.md#vm-config-coschedule)
    - [`vm config colocate`](../reference/minimega.md#vm-config-colocate)
