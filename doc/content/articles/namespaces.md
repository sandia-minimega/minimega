---
description: Use namespaces to pool the nodes of a cluster, schedule VMs across those nodes, and keep experiments separate.
---

# Namespaces


<a id="TOC_1."></a>

## Introduction

One of the early feature requests for minimega was a scheduler that would launch
VMs across a cluster of machines as easily as VMs are launched on a single
machine. In minimega 2.3, we introduced the concept of `namespaces`, which
attempts to provide this functionality. In minimega 2.4, we enabled namespaces
by default.

<a id="TOC_2."></a>

## Overview

namespaces are a way to automatically pool resources across a cluster.
Specifically, namespaces allow you to configure and launch VMs without worrying
too much about which host that they actually run on. namespaces also provide a
logical separation between experiments, allowing for multitenancy among
cooperating users.

One of the design goals for namespaces was to minimize changes to the existing
API. Specifically, we wanted to allow users to create the same scripts to run
experiments on a single host and on a cluster of hundreds of hosts. To support
this, there are minimal changes to the existing APIs (except behind the scenes,
of course) and a few new namespace-specific APIs.

<a id="TOC_2.1."></a>

### Default namespace

By default, minimega starts out in the `minimega` namespace. This namespace is
special for several reasons:

- If you delete it, it gets recreated automatically.
- It only contains the local node on creation.

<a id="TOC_2.2."></a>

### namespace API

namespaces are managed by the `namespace` API. For example, to create a new
namespace called `foo` and set it as the active namespace:

```text
minimega[minimega]$ namespace foo
minimega[foo]$
```

Now that the namespace `foo` is active, commands will apply only to resources,
such as VMs, that belong to the namespace. In a clustered environment, a
newly-created namespace includes all nodes in the mesh **except** the local node,
which is treated as the head node. When there are not any nodes in the mesh, the
namespace includes just the local node.

The names `all`, `.`, and `..` are reserved.

To return to the default namespace, use:

```text
minimega[foo]$ clear namespace
minimega[minimega]$
```

When run without arguments, `namespace` prints summary info about namespaces:

```text
minimega[minimega]$ namespace
namespace | vms | vlans    | active
foo       | 0   |          | false
minimega  | 0   | 101-4096 | true
```

To make it easier to run commands that target a namespace, users may prefix
commands with the namespace they with to use. For example, to display
information about VMs running inside the `foo` namespace, any of the following
work:

```text
minimega[minimega]$ namespace foo
minimega[foo]$ .columns name,state,namespace vm info
name     | state    | namespace
vm-foo-0 | BUILDING | foo


minimega[minimega]$ namespace foo .columns name,state,namespace vm info
name     | state    | namespace
vm-foo-0 | BUILDING | foo


minimega[minimega]$ .columns name,state,namespace namespace foo vm info
name     | state    | namespace
vm-foo-0 | BUILDING | foo
```

Finally, to delete a namespace, again use the `clear namespace` API:

```text
minimega$ clear namespace foo
```

Deleting a namespace will clean up all state associated with the namespace
including: killing VMs, stopping captures, deleting VLAN aliases, removing
host taps. It does this on every node in the mesh.

`clear namespace all` deletes every namespace. `clear all` runs this command
too, so it kills the VMs of every namespace on every node in the mesh, including
the VMs of other users. This is a known behavior. If `clear all` cleared only the
local node, the VMs on the other nodes would keep running with VLANs that the
local node then assigns to new VMs. The rest of `clear all` runs only on the
local node.

<a id="TOC_2.3."></a>

### ns API

The `ns` API allows users to view and configure parameters of the active
namespace such as which hosts belong to the namespace.

To display the list of hosts, use `ns hosts`:

```text
minimega[foo]$ ns hosts
ccc[1-5]
```

To add hosts to the namespace, use `ns add-hosts`:

```text
minimega[foo]$ ns add-hosts ccc[6-10]
```

minimega only adds hosts that are already part of the mesh.

To remove hosts, use `ns del-hosts`:

```text
minimega[foo]$ ns del-hosts ccc[1,3,5,7,9]
```

An important parameter is whether VMs should be queued or not. This is
configured by the `ns queueing` option which defaults to false. See the
Launching VMs section below for an explanation of queueing.

The `ns` API also allows you to control parameters of the scheduler such as how
the scheduler determines which host is the least loaded. This is done via the
`ns load` API:

```text
minimega$ ns load cpucommit
```

See the Scheduler section below for a description of the different ways the
scheduler can compute load.

`ns` can also be used to display the current VM queue with `ns queue` and
information about the schedules it has run so far with `ns schedule status`.

<a id="TOC_2.4."></a>

### Launching VMs

VMs are configured with the `vm config` APIs. Each namespace has a separate
`vm config` to prevent users from clobbering each other's configurations.

When queueing is enabled and when the user calls `vm launch` the specified VMs
are not created immediately -- they are instead added to a queue. This queue
allows the scheduler to make smarter decisions about where it launches VMs. For
example, the scheduler could schedule VMs with the same VLANs or disk image on
the same host.

Each call to `vm launch` queues a new VM:

```text
minimega[minimega]$ namespace foo
minimega[foo]$ ns queueing true
minimega[foo]$ vm launch kvm vm-a
minimega[foo]$ vm launch kvm vm-b
minimega[foo]$ vm info
minimega[foo]$ ns queue
... displays VM configuration for vm-a and vm-b ...
```

Calling `vm launch` with no additional arguments flushes the queue and invokes
the scheduler:

```text
minimega[foo]$ vm launch
minimega[foo]$ ns schedule status
start               | end                 | state     | launched | failures | total | hosts
02 Jan 06 15:04 MST | 02 Jan 06 15:04 MST | completed | 1        | 0        | 1     | 1
```

The scheduler, described below, distributes the queued VMs to nodes in the
namespace and starts them. Once the queue is flushed, the VMs become visible in
`vm info`.

<a id="TOC_2.5."></a>

### Scheduler

The scheduler for namespaces is fairly simple -- for each VM, it finds the least
loaded node and schedules the VM on it. Load is calculated in one of the
following ways:

```text
* CPU commit      : Sum of the Virtual CPUs across all launched VMs.
* Network commit  : Sum of the count of network interfaces across all launched VMs.
* Memory load     : Sum of the total memory minus the total memory reserved for all launched VMs.
```

These values are summed across all VMs running on the host, regardless of
namespace. This means that the scheduler will avoid launching new VMs on already
busy nodes if there are multiple namespaces are using the same nodes or there
are VMs running outside of a namespace.

In order to allow users to statically schedule some portions of their experiment
(such as when there is hardware or people in the loop), there are three APIs to modify VM placement on a per-VM basis:

```text
* vm config schedule   : schedule these VMs on a particular node
* vm config coschedule : limit the number of coscheduled VMs
* vm config colocate   : schedule VM on the same node as another VM
```

These three APIs can be used together or separately:

```text
minimega$ vm config schedule ccc50
minimega$ vm config coschedule 0
minimega$ vm launch kvm solo
```

Instructs the scheduler to launch a VM called `solo` on ccc50 and not to
schedule any other VMs on ccc50.

```text
minimega$ vm config coschedule 0
minimega$ vm launch kvm solo
```

Instructs the scheduler to launch a VM called `solo` on any node and not to
schedule any other VMs on that node.

```text
minimega$ vm config coschedule 3
minimega$ vm launch kvm quad[0-3]
```

Instructs the scheduler to launch four VMs called quad[0-3] on any node and not
to schedule at most four other VMs on those nodes. Note: because of the way the
least loaded scheduler works, quad[0-3] will most likely not be scheduled on the
same node.

```text
minimega$ vm launch kvm vm-a
minimega$ vm config colocate vm-a
minimega$ vm launch kvm vm-b
```

Instructs the scheduler to schedule `vm-b` on the same node as `vm-a`.

```text
minimega$ vm config coschedule 1
minimega$ vm launch kvm vm-a
minimega$ vm config colocate vm-a
minimega$ vm launch kvm vm-b
```

Instructs the scheduler to schedule `vm-b` on the same node as `vm-a` on the same
node with no other VMs.

Note that `vm config schedule` and `vm config colocate` cannot be used for the
same VM as this could lead to conflicts in VM placement.

<a id="TOC_2.5.1."></a>

#### Dry-run

The `ns` API also allows users to perform dry runs with the scheduler. This
will determine VM placement but stop before launching any VMs. The VM placement
is displayed back to the user for editing with the `ns schedule mv` API. For
example, if we launched four VMs with queueing enabled:

```text
minimega$ ns queueing true
minimega$ vm launch kvm vm[0-3]
minimega$ ns schedule dry-run
vm   | dst
vm0  | mm0
vm1  | mm1
vm2  | mm2
vm3  | mm3
```

We can then move one or more VMs:

```text
minimega$ ns schedule mv vm0 mm1
minimega$ ns schedule mv vm[1-2] mm0
minimega$ ns schedule dump
vm   | dst
vm0  | mm1
vm1  | mm0
vm2  | mm0
vm3  | mm3
```

To launch the VMs based on the edited VM placement, simply run `ns schedule`:

```text
minimega$ ns schedule dump
```

The edited placement applies to the next launch only. `ns flush`,
`ns del-hosts`, and each `vm launch` with new VM names clear it.

Note that only named VMs can be manipulated in this manner. If you launch VMs
with a number (i.e. `vm launch kvm 4`), the VMs do not have names until they
are launched.

<a id="TOC_2.6."></a>

### Private bridge

The `ns bridge` API creates a bridge on all the hosts in the namespace and then
creates a fully connected mesh of GRE or VXLAN tunnels between them. This
bridge can then be used when launching VMs:

```text
minimega$ namespace foo
minimega$ ns bridge foo
minimega$ vm config net foo,LAN
minimega$ vm launch kvm 2
```

minimega uses tunnel keys on the GRE or VXLAN tunnels so that each namespace
has an isolated bridge. This allows VLANs to be reused although this is not
currently supported.

Note that bridge names are not automatically namespaced -- users may wish to
follow a convention of prefixing the bridge name with the namespace name. This
may happen automatically in a future release.

The bridge can be manually destroyed using the `ns del-bridge` API or it will
be automatically destroyed when the namespace is destroyed.

<a id="TOC_2.7."></a>

### Replacing mesh send all

Before namespaces, users would call `mesh send all` to run a command across the
cluster and then run the command locally as well if it applied to the head
node. To help with running commands across nodes in a namespace which can be a
segment of the mesh, we created the `ns run` API. This API runs the subcommand
on all nodes in the namespace including the head node, if it is part of the
namespace.

<a id="TOC_2.8."></a>

### Save

The `ns save` API can be used to take a full experiment snapshot of a running
experiment. This API first pauses all VMs in the experiment and then calls
`vm save` on each VM to capture both its memory and disk state as separate
files. In addition, the command records a minimega script to relaunch the
running VMs using the saved disk and memory files via the `vm config state`
and `vm config disk` APIs. This snapshot capability will work for both KVM and
container type VMs. For KVMs without a disk (kernel/initrd), only the memory
state is saved. For containers, no state is saved -- the vm config is simply
copied to the relaunch script. `vm save` copies only disk snapshots, so
`ns save` fails if a KVM with a disk was launched with
`vm config snapshot false`.

The state files and relaunch script are saved in a user-specified subdirectory
where `<name>` is the passed-in name of the saved experiment:

```text
<minimega filepath>/saved/<name>/vm1.hdd
<minimega filepath>/saved/<name>/vm1.state
<minimega filepath>/saved/<name>/vm2.hdd
<minimega filepath>/saved/<name>/vm2.state
...
<minimega filepath>/saved/<name>/launch.mm
```

Notes: This command will block until VMs have completed the disk save portion
of the snapshot. After that, the memory save portion will continue to run in
the background until finished. Progress can be monitored by running
`ns save` or `vm save` without arguments. This command does not
restart any VMs after it completes, so they will be left in a paused state. The
saved experiment can be restarted using the `read` command and passing it
the generated minimega script. If `ns save` fails, minimega deletes the folder
of the saved experiment on the local node.

Warning: The process of saving both disk and memory state for an entire
experiment can result in large files created on the host filesystem. Before
running, verify there is enough storage available.

<a id="TOC_2.9."></a>

### vm API

Besides the changes noted above to `vm launch`, all of the `vm` APIs are
namespace-specific. These commands are broadcast out to all hosts in the
namespace and the responses are collected on the issuing node. `vm` APIs that
target one or more VMs now apply to VMs across the namespace on any host.

Note: because of the above changes, minimega now enforces globally unique VM
names within a namespace. VMs of the same name can exist in different
namespaces. `vm launch` warns about `WEB1` when `web1` is already in the
namespace, because host names are not case-sensitive. minimega 4.0.0 will
refuse such a name. Users should use VM names rather than IDs to perform
actions on VMs since multiple hosts can have VMs with the same ID.

<a id="TOC_2.10."></a>

### vlans API

Setting `vlans range` in the default namespace applies to all namespaces that
do not have their own range specified.

<a id="TOC_2.11."></a>

### cc API

minimega starts a separate `cc` server for each namespace. Each server creates
a separate `miniccc_response` directory in the files directory.

<a id="TOC_2.12."></a>

### host API

The `host` API broadcasts the `host` command to all hosts in the namespace and
collects the responses on the issuing host when a namespace is active.
Otherwise, it only reports information for the issuing node.

<a id="TOC_2.13."></a>

### capture API

The `capture` API is partially namespace-aware. Specifically, the commands to
capture traffic for a VM work perfect with namespaces -- traffic will be
captured on the node that runs the VM and can be retrieved with `file get` when
the capture completes. Capturing traffic on a bridge (PCAP or netflow) is not
advised -- it may contain traffic from other experiments. See `help capture`
for more details.

minimega opens the UDP port of a netflow capture on all addresses of its host.
This is intended, so that an exporter on another host can send records to it.
Any host that can reach the port can add records to the capture. If your network
has hosts that you do not trust, use a firewall that lets only trusted hosts
connect. The `targets` column of `ovs-vsctl list NetFlow` shows the port.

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
