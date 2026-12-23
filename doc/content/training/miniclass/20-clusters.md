---
description: Join two minimega hosts into a mesh, spread the router sandwich across them with the namespace scheduler, and connect its VMs through a VXLAN tunnel.
---

# Chapter 20: Clusters

In this chapter you join two minimega hosts into a mesh and spread the router
sandwich across them. A client on one host gets its DHCP lease from the router
on the other, and you watch the images, the VLANs, and the results follow the
VMs from host to host. At the end, `router` and `vm-right` run on `node1`,
`vm-left` runs on `node2`, and the three VMs talk through a VXLAN tunnel that
minimega built for the namespace.

This chapter assumes the installation from [Chapter 1](01-install.md), the
sandwich from [Chapter 3](03-router-sandwich.md), and namespaces from
[Chapter 16](16-namespaces.md).

!!! warning "This chapter needs two hosts"
    Everything before this point runs on one machine. A mesh needs at least
    two minimega instances on two hosts, and you cannot fake that on a single
    machine. Two VMs that each run minimega with nested virtualization enabled
    are enough for learning, and the [syllabus](syllabus.md) lists what a
    classroom needs. The chapter names the hosts `node1` (where you type) and
    `node2`.

## The lab

```mermaid
flowchart LR
    subgraph n1["node1 (head)"]
        mm1["minimega"]
        router["router"]
        vm-right["vm-right"]
    end
    subgraph n2["node2"]
        mm2["minimega"]
        vm-left["vm-left"]
    end
    mm1 <-- "mesh, port 9000" --> mm2
    router <-- "VXLAN tunnel, bridge sandwich" --> vm-left
    router --- vm-right
```

The two hosts talk to each other on a management network, and a tunnel over
that same network carries the sandwich's `net_left` VLAN between them. In a
production cluster, the experiment traffic normally uses a second NIC instead,
trunked to a VLAN-capable switch, which a later section covers.

## Prepare both hosts

Install the same minimega release, with QEMU, Open vSwitch, and dnsmasq, on
both hosts as in Chapter 1. Commands that you send over the mesh are ordinary
minimega commands, so a difference in versions shows up as unknown commands.
Then check these four things:

1. Each host has a unique hostname, and both names resolve on both hosts to
   their management addresses. If DNS is not available, put the names in
   `/etc/hosts`. Remove any `127.0.1.1 node1` line that Debian-family
   installers add, because `ns bridge` looks up the tunnel endpoint of a host
   by name and skips loopback addresses.
2. TCP and UDP port 9000 are open between the hosts. Discovery uses UDP
   broadcast, and peers connect over TCP.
3. For `deploy`, `node1` can SSH to `node2` without a password as a user
   that can run minimega. `ssh-copy-id` handles the key.
4. UDP port 4789 is open between the hosts. The VXLAN tunnel that `ns bridge`
   makes uses this port, which is the Open vSwitch default.

Copy the Chapter 2 images into `node1`'s files directory only. `node2` will
fetch what it needs.

## Start the mesh

Three flags define a mesh. `-context` and `-port` must agree on every host,
and `-degree` need not. `-context` is a label that keeps unrelated clusters on
the same network apart. `-degree` is the number of peers that each instance
tries to connect to, and its default of `0` disables discovery.

!!! warning "The mesh has no authentication"
    A host that can reach port 9000 can join the mesh with `mesh dial`, which
    ignores `-context`. Any member can then run commands on every other member
    (see [The mesh](../../articles/security.md#the-mesh)).

You can start the mesh in two ways.

=== "Service"

    With the packaged service, set the flags in `/etc/minimega/minimega.conf`
    on both hosts and restart:

    ```text
    MM_CONTEXT="miniclass"
    MM_DEGREE=2
    MM_PORT=9000
    ```

    ```bash
    sudo systemctl restart minimega
    ```

    The instances find each other by broadcast as they come up, and nothing
    has to run first on the head node. The context is the value that must be
    identical everywhere. A mesh of two needs only a degree of one, but a
    higher value costs nothing.

=== "deploy"

    `deploy` copies the running minimega binary to other hosts with `scp` and
    starts it there with `ssh`. It uses the flags that started this instance,
    plus `-nostdin=true` and `-headnode=node1`. It leaves out the flags that
    make minimega print and exit or act as a client, such as `-e` and
    `-attach`. `deploy` is made for a head node that you start by hand with
    the mesh flags:

    ```bash
    sudo minimega -nostdin -context miniclass -degree 2 &
    sudo minimega -attach
    ```

    ```minimega
    deploy flags
    deploy launch node2
    deploy launch node2 admin sudo
    ```

    `deploy flags` prints the flags that the remote instance starts with, and
    `deploy flags <flags>` replaces them. The second `launch` form logs in as
    `admin` and prefixes the remote command with `sudo`, for hosts where root
    cannot log in directly. Unless you set `deploy stdout` and
    `deploy stderr`, the output of the remote process goes to `/dev/null`.

## Check the mesh

Give discovery a few seconds, then ask either host:

```minimega
minimega$ mesh status
host  | size | degree | peers | context   | port
node1 | 2    | 2      | 1     | miniclass | 9000
minimega$ mesh list
node1
 |--node2
node2
 |--node1
```

`size` is the number to watch. When it equals the number of hosts, every host
is in the mesh. `mesh send` runs a command on other hosts and prints their
answers here, so you administer the cluster without logging in to each host:

```minimega
mesh send node2 host
mesh send all version
```

If `size` stays at 1, compare `mesh status` on both hosts, because `context`
and `port` must match exactly. If they match, the broadcast is not getting
through, and `mesh dial node2` from `node1` joins the hosts over TCP directly.
[Cluster setup](../../articles/cluster.md#when-hosts-do-not-join) has the
rest of the checklist.

## Images travel by themselves

Every minimega instance serves its files directory to the mesh through
iomeshage. If you launch a VM on `node2` with `vm config kernel miniccc.kernel`,
the path is relative and `node2` does not have the file. `node2` then asks the
mesh for the file and receives it before launching.

`file list` shows what a node has, `file status` shows transfers in flight,
and `file get` fetches something by hand:

```minimega
mesh send node2 file list
mesh send node2 file get miniccc.kernel
mesh send node2 file status
```

Transfers are always pulls, so to push a file, tell the other node to fetch
it, as above. Two files with the same name but different content on different
nodes are a problem, because iomeshage identifies files by path alone. Start
every instance with `-hashfiles` and with `-headnode node1`, so that the head
node's copy always wins. `deploy` sets `-headnode` for you.
[File management](../../articles/file.md#same-name-different-content) has
the details.

## A namespace that spans both hosts

In a mesh, a new namespace contains every host except the one that you create
it on, on the assumption that the head node stays free. For a two-host lab,
you want both hosts:

```minimega
minimega$ clear namespace sandwich
minimega$ namespace sandwich
minimega$ ns hosts
node2
minimega$ ns add-hosts localhost
minimega$ ns hosts
node[1-2]
```

If the sandwich from Chapter 3 still runs, the first command removes it.
minimega resolves `localhost` to the name of this host, and `ns del-hosts`
removes hosts from the list. From here on, `vm launch` places each VM on the
least loaded host in that list, and every `vm`, `cc`, and `router` command
finds the VM wherever it is.

## Carrying VLANs between hosts

minimega broadcasts alias assignments across the mesh, so `net_left` is the
same VLAN on `node1` and on `node2`. But frames cross between two hosts only
over connected bridges, and there are two ways to connect them.

The production way is a trunk. You cable a dedicated NIC on each host to a
switch that accepts 802.1q tags, and you add that NIC to the bridge on every
host:

```minimega
mesh send all bridge trunk mega_bridge eth1
bridge trunk mega_bridge eth1
```

The switch does the rest, and the sandwich script from Chapter 3 then runs
unchanged on the cluster.

If you have no second NIC and no trunking switch, use a tunnel instead.
`bridge tunnel vxlan <bridge> <remote ip>` connects one bridge to one remote
host, and `ns bridge` builds the whole thing for a namespace. It creates a
bridge of the given name on every host and a full mesh of tunnels between the
bridges, with a key on each tunnel that keeps the bridge separate from the
bridges of other namespaces:

```minimega
ns bridge sandwich vxlan
```

By convention, you name the bridge after the namespace, because bridge names
are not namespaced. VMs join the bridge through the bridge field of the
netspec, which is why the chapter script writes `sandwich,net_left` instead of
`net_left`. Tunnels cost MTU. If large transfers between the hosts stall while
pings work, lower the MTU in the guests.

## Placing the VMs

By default, `vm launch` places each VM immediately. Turn on queueing, so that
the scheduler sees the whole experiment first, and pin the router to the head
node with `vm config schedule`:

```minimega
ns queueing true
vm config memory 3072
vm config kernel minirouter.kernel
vm config initrd minirouter.initrd
vm config net sandwich,net_left sandwich,net_right
vm config schedule node1
vm launch kvm router
clear vm config schedule
vm config kernel miniccc.kernel
vm config initrd miniccc.initrd
vm config memory 3072
vm config net sandwich,net_left
vm launch kvm vm-left
vm config net sandwich,net_right
vm launch kvm vm-right
```

Nothing is launched yet, and `ns queue` lists the three waiting VMs. A dry run
shows where the scheduler places them, `ns schedule mv` overrides the
placement, and `ns schedule dump` prints the result. `ns schedule` (the same
as a bare `vm launch`) carries it out:

```minimega
minimega$ ns schedule dry-run
minimega$ ns schedule mv vm-left node2
minimega$ ns schedule mv vm-right node1
minimega$ ns schedule dump
host  | vm       | dst
node1 | router   | node1
node1 | vm-left  | node2
node1 | vm-right | node1
minimega$ ns schedule
minimega$ .columns name,state,vlan vm info
host  | name     | state    | vlan
node1 | router   | BUILDING | [net_left (101), net_right (102)]
node1 | vm-right | BUILDING | [net_right (102)]
node2 | vm-left  | BUILDING | [net_left (101)]
```

Every table has a `host` column while `.annotate` is on. That column is now
the interesting one, because `vm-left` is on `node2`.

The placement that the dry run proposes depends on the load of the hosts. The
two `mv` commands make the outcome the same every time, and they put a client
on the far side of the tunnel from the router. `host` shows the load that the
scheduler looked at, and `ns run host` runs it on every host in the namespace.
`ns load` changes how the load is measured.

Queueing stays on for the namespace, so a later `vm launch kvm extra` queues
until the next bare `vm launch`.

## Bring up the sandwich

Configure and start the router exactly as in Chapter 3. `router` commands are
namespace-aware. If the router lands on `node2`, they work in the same way:

```minimega
router router interface 0 10.0.0.1/24
router router dhcp 10.0.0.0 range 10.0.0.2 10.0.0.254
router router dhcp 10.0.0.0 router 10.0.0.1
router router interface 1 10.0.1.1/24
router router dhcp 10.0.1.0 range 10.0.1.2 10.0.1.254
router router dhcp 10.0.1.0 router 10.0.1.1
router router commit
vm start router
vm start all
```

Twenty seconds later, `vm-left` on `node2` has a lease from the router on
`node1`. Its DHCP request crossed the tunnel and the answer came back the
same way:

```minimega
minimega$ .columns name,state,vlan,ip vm info
host  | name     | state   | vlan                              | ip
node1 | router   | RUNNING | [net_left (101), net_right (102)] | [10.0.0.1, 10.0.1.1]
node1 | vm-right | RUNNING | [net_right (102)]                 | [10.0.1.2]
node2 | vm-left  | RUNNING | [net_left (101)]                  | [10.0.0.2]
minimega$ cc filter name=vm-left
minimega$ cc exec ping -c 3 10.0.0.1
minimega$ cc responses all
minimega$ clear cc filter
```

`cc` does not depend on the host that runs `vm-left`, because minimega
collects commands and responses on the node that you typed at. The same holds
for `vm screenshot`, VNC through miniweb, and captures. A
`capture pcap vm vm-left 0 left.pcap` writes the file on `node2`, and after
the capture is done, `file get left.pcap` brings the file to `node1`.

Finally, look at what iomeshage did while you were not watching:

```minimega
minimega$ mesh send node2 file list
host  | dir | name           | size      | modified
node2 |     | miniccc.initrd | 141852672 | 2026-09-17T14:02:11Z
node2 |     | miniccc.kernel | 7815424   | 2026-09-17T14:02:09Z
```

`node2` fetched the two files it needed for `vm-left` and nothing else.

## Clean up

`clear namespace sandwich` kills the VMs on both hosts, deletes the VLAN
aliases, and tears down the `sandwich` bridge and its tunnels everywhere.
The mesh itself stays up until the instances stop.

## The script

After `mesh status` reports a size of 2, run the script on `node1`. It adds
`node1` to the namespace, builds the tunneled bridge, queues and places the
VMs as above, brings up the sandwich, and shows what `node2` fetched.

```minimega title="20-clusters.mm"
--8<-- "training/miniclass/scripts/20-clusters.mm"
```

[Download this example](scripts/20-clusters.mm){ download="20-clusters.mm" }

## What you built

- A two-host mesh, started from the service configuration or with `deploy`,
  and checked with `mesh status`.
- The router sandwich, spread across both hosts by the namespace scheduler
  after you inspected and adjusted the placement.
- A VXLAN-tunneled bridge that carries `net_left` between the hosts.
- Images that iomeshage fetched to `node2` without any copying by hand.

## Where to read more

- [Cluster setup](../../articles/cluster.md): host preparation, trunks and
  tunnels, `deploy`, the service and Docker variants, and hosts that do not
  join.
- [Namespaces](../../articles/namespaces.md): hosts, queueing, the
  scheduler, placement hints, `ns bridge`, and `ns run`.
- [File management](../../articles/file.md): the `file` API, `-hashfiles`,
  `-headnode`, and the `file:` prefix.
- [Host networking](../../articles/networking.md#bridges-trunks-and-tunnels)
- References:
    - [`mesh status`](../../reference/minimega.md#mesh-status)
    - [`mesh send`](../../reference/minimega.md#mesh-send)
    - [`mesh dial`](../../reference/minimega.md#mesh-dial)
    - [`deploy`](../../reference/minimega.md#deploy)
    - [`ns`](../../reference/minimega.md#ns)
    - [`file`](../../reference/minimega.md#file)
    - [`bridge`](../../reference/minimega.md#bridge)
    - [`vm config schedule`](../../reference/minimega.md#vm-config-schedule)
