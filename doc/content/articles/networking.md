---
description: Connect VMs with VLANs, host taps, bridges, and tunnels, serve DHCP and DNS from the host, shape traffic, and reach outside networks.
status: new
---

# Host networking

minimega connects every VM interface to an Open vSwitch bridge and separates the networks of an experiment with 802.1q VLANs. From the host, you can join a VLAN with a host tap, serve DHCP and DNS, shape traffic, and extend a bridge to other hosts or to an outside network.

## How minimega wires VMs together

Every VM interface is a Linux tap device (`mega_tap0`, `mega_tap1`, ...) that minimega adds as a port on an Open vSwitch bridge, `mega_bridge` unless you say otherwise. The port carries an 802.1q VLAN tag, and only interfaces with the same tag on the same bridge share a layer-2 network.

A host tap is the same kind of port, but the host's network stack is on the other end instead of a VM. A trunk port passes every tag to a physical NIC, so that the same VLANs can exist on other hosts.

```mermaid
flowchart LR
    subgraph host["host"]
        subgraph br["mega_bridge (Open vSwitch)"]
            t0["mega_tap0<br/>tag 101"]
            t1["mega_tap1<br/>tag 101"]
            t2["mega_tap2<br/>tag 102"]
            t3["mega_tap3<br/>tag 101, host tap"]
            eth["eth1, trunk"]
        end
        a["VM a"] --- t0
        b["VM b"] --- t1
        c["VM c"] --- t2
        ip["host 10.0.0.1"] --- t3
    end
    eth --- sw["physical switch"]
```

Open vSwitch shows the same picture:

```bash
sudo ovs-vsctl show
```

```text
    Bridge mega_bridge
        Port mega_tap0
            tag: 101
            Interface mega_tap0
        Port mega_tap2
            tag: 102
            Interface mega_tap2
        Port mega_bridge
            Interface mega_bridge
                type: internal
```

## Configuring VM interfaces

`vm config networks` (alias `vm config net`) takes one netspec per interface, in the order that the guest sees them:

```text
[bridge,]vlan[,mac][,driver][,qinq]
```

Only the VLAN is required. The other fields are optional but must keep that order. The defaults are `mega_bridge`, a random MAC, and the `e1000` driver.

```minimega
# two interfaces on the VLAN aliases "dmz" and "core"
vm config net dmz core

# a fixed MAC on the first interface
vm config net dmz,00:11:22:33:44:55 core

# a different bridge for the second interface
vm config net dmz other_bridge,core

# a different QEMU device model
vm config net dmz,virtio-net-pci

# an interface in dot1q-tunnel (QinQ) mode with "dmz" as the outer tag
vm config net dmz,qinq
```

[`vm config networks`](../reference/minimega.md#vm-config-networks) describes the drivers and the QinQ mode.

minimega fills in the `ip` and `ip6` columns of `vm info` from ARP and IPv6 neighbor solicitation traffic on the bridge, so they trail the guest by a moment:

```minimega
minimega$ .columns name,vlan,tap,ip vm info
name | vlan                    | tap                    | ip
r0   | [dmz (101), core (102)] | [mega_tap0, mega_tap1] | [10.0.0.1, 10.0.1.1]
```

### Changing interfaces on a running VM

`vm net` edits the interfaces of running VMs. You address interfaces by their zero-based position in `vm config networks`:

```minimega
# add an interface, same netspec syntax as vm config networks
vm net add r0 mgmt,00:00:00:00:00:01

# move interface 1 to another VLAN, and optionally another bridge
vm net connect r0 1 core2
vm net connect r0 1 core2 other_bridge

# unplug interface 0; it stays on the VM, disconnected
vm net disconnect r0 0
```

### Bonds

`vm config bonds` bonds two or more of a VM's interfaces into one OVS bond, by index:

```text
<interface indexes>,<bond mode>[,<lacp mode>][,no-lacp-fallback][,qinq][,<bond name>]
```

```minimega
vm config net uplink uplink
vm config bonds 0,1,balance-tcp,active,no-lacp-fallback,uplink
```

[`vm config bonds`](../reference/minimega.md#vm-config-bonds) describes the bond modes, the LACP modes and the options. On a running VM, use [`vm net bond`](../reference/minimega.md#vm-net), and remove bonds with `clear vm net bond <vm> [name]`.

## VLAN aliases and ranges

Any netspec VLAN that is not an integer is an alias. The first time minimega sees an alias, it allocates the next free tag from the VLAN range. `vlans` lists the mappings of the active namespace:

```minimega
minimega$ vm config net dmz core
minimega$ vm launch kvm web
minimega$ vlans
alias | vlan
core  | 102
dmz   | 101
```

The range comes from the `-vlanrange` flag (`MM_VLANRANGE` under systemd or Docker). The default is `101-4096`, so minimega leaves tags 1 through 100 for you.

Aliases are namespace-scoped: `dmz` in namespace `foo` and `dmz` in namespace `bar` are different VLANs. To join a VLAN of another namespace on purpose, write the alias as `namespace//alias`:

```minimega
minimega[bar]$ vm config net foo//dmz
```

`vlans add <alias> <vlan>` pins an alias to a tag, and `vlans range <min> <max>` restricts the range for new aliases in the current namespace. In the default namespace, the command changes the global range instead. Set the range before you launch VMs:

```minimega
minimega[foo]$ vlans range 1500 1600
minimega[foo]$ vlans range
min  | max  | next
1500 | 1600 | 1500
```

minimega blacklists any VLAN that you give as a plain integer, and never allocates that tag to an alias. `vlans blacklist <vlan>` does the same by hand.

To remove one VLAN from the blacklist, use the `clear vlans blacklist` API with the VLAN ID:

```minimega
minimega[dev2]$ clear vlans blacklist 333
```

If the VLAN is not blacklisted or is in use, the command fails. The command checks the VMs on this node and on the hosts in each namespace that this node knows about. It checks VM configurations, saved VM configurations, queued and launching VMs, and host taps on this node only. Kill and flush those VMs and clear those configurations first. While the command runs, other commands on this node cannot use the VLAN. The blacklist is local to each node.

If a host in one of those namespaces does not return its VMs, the command also fails. If a host left the mesh, remove it from each namespace that contains it with `ns del-hosts`. For example, to remove `node5` from the `dev2` namespace:

```minimega
minimega[dev2]$ ns del-hosts node5
```

The command cannot stop commands on other hosts. A host can connect a VM to the VLAN after it returns its VMs. While the command runs, do not use the VLAN on other hosts.

`clear vlans` forgets the aliases of the current namespace. In a namespace other than the default, `clear vlans` also forgets the range. `clear vlans <prefix>` forgets only the aliases that start with the prefix.

!!! warning
    `clear vlans all` wipes every alias, range and blacklist entry in every namespace on this node. The command does not run on other hosts, and it does not check whether a VM uses a VLAN. Kill the VMs first. If you clear an alias that VMs still use, its tag becomes available for an unrelated second allocation.

## Host taps

Create a host tap on the VLAN that you want to reach and give it an address, and the host is on that network:

```minimega
minimega$ .columns name,ip,vlan vm info
name | ip           | vlan
web  | [10.0.0.234] | [dmz (101)]
minimega$ tap create dmz ip 10.0.0.1/24
mega_tap3
minimega$ tap
bridge      | tap       | vlan
mega_bridge | mega_tap3 | dmz (101)
```

`tap create` prints the name of the interface it made. The forms are:

```text
tap create <vlan>                          # no address; configure it yourself
tap create <vlan> name <tap name>
tap create <vlan> ip <address/prefix> [tap name]
tap create <vlan> dhcp [tap name]          # runs dhclient on the new tap
tap create <vlan> bridge <bridge> ...      # same options on another bridge
tap delete <tap name>
tap delete all
```

`clear tap` deletes every host tap of the current namespace together with any mirrors, on the local host only.

!!! warning "A host tap joins the host to the experiment"
    Anything on the tapped VLAN can reach the host at the tap's address, and the host's routes and services are exposed to that traffic. Use host taps for bootstrapping and debugging, then delete them. See [Security considerations](security.md).

## DHCP and DNS from the host

`dnsmasq start` runs an instance of [dnsmasq](https://dnsmasq.org/doc.html) on the host that binds to the address of a host tap, assigns leases, and answers DNS for a VLAN. This is the quickest way to give addresses to a few VMs:

```minimega title="dnsmasq.mm"
--8<-- "articles/networking/dnsmasq.mm"
```

[Download this example](networking/dnsmasq.mm){ download="dnsmasq.mm" }

With dnsmasq 2.81 or newer and no configuration file, minimega adds `--dhcp-ignore-clid`. dnsmasq then identifies clients by MAC address only and ignores `dhcp-host=id:` lines, also those in its default file, for example `/etc/dnsmasq.conf`. To use `dhcp-host=id:` lines, put them in a configuration file and give that file to minimega.

`dnsmasq` alone lists the running instances, and `dnsmasq kill <id>` or `dnsmasq kill all` stops them:

```minimega
minimega$ dnsmasq
id | address  | min      | max        | path                            | pid
0  | 10.0.0.1 | 10.0.0.2 | 10.0.0.254 | /tmp/minimega/dnsmasq_460796406 | 47997
```

`dnsmasq configure <id> ...` changes a running instance without restarting it:

```minimega
# a fixed address for a MAC
dnsmasq configure 0 ip 00:11:22:33:44:55 10.0.0.50

# a name that resolves
dnsmasq configure 0 dns 10.0.0.50 db.lan

# where to forward everything else
dnsmasq configure 0 dns upstream server 192.168.1.1

# any DHCP option, in dnsmasq's --dhcp-option syntax
dnsmasq configure 0 options option:ntp-server,10.0.0.1
```

Until you add an upstream server, the instance answers only the names that you add with `dns` and the names in `/etc/hosts` on the host.

A DHCP server on the host stays outside the saved state of an experiment. To save and replay an experiment, run DHCP and DNS from a [minirouter](router.md) VM instead.

## Bridges, trunks and tunnels

`bridge` lists the bridges that minimega manages, with their VLANs, trunk ports, tunnels and bonds:

```minimega
minimega$ bridge
bridge      | preexisting | vlans                 | trunks | tunnels | bonds | config
mega_bridge | false       | [core (102) dmz (101)] | []     | []      | []    | {}
```

minimega creates `mega_bridge`, or another bridge that a netspec or `tap create ... bridge` names, the first time something needs it.

A bridge that already existed when minimega started is `preexisting`. minimega never deletes it, not even on `nuke`, so it is the right home for a physical uplink (see [Cluster setup](cluster.md)). Add the uplink to that bridge outside minimega. When minimega exits, and on `nuke`, it removes each trunk that you added with `bridge trunk`, also from a `preexisting` bridge.

A trunk connects a bridge to a physical interface:

```minimega
bridge trunk mega_bridge eth1
bridge notrunk mega_bridge eth1
```

If another host is trunked into the same 802.1q switch, VMs on the same VLAN on both hosts share a network. A minimega cluster carries experiment traffic in this way, see [Cluster setup](cluster.md).

If no VLAN-capable switch connects the hosts, or if the hosts are themselves VMs or cloud instances, a tunnel does the same over IP:

```minimega
bridge tunnel vxlan mega_bridge 192.168.1.20
bridge tunnel gre mega_bridge 192.168.1.20 42     # with an optional key
bridge notunnel mega_bridge mega_tap5             # the name from the tunnels column
```

Create the matching tunnel on the other host, or build a full mesh between all hosts of a namespace with `ns bridge <bridge> [vxlan,gre]`. Encapsulation lowers the effective MTU. If large transfers stall while small pings work, raise the MTU on the physical path or lower it in the guests.

The Open vSwitch tools work directly on the same bridge (see the [Open vSwitch documentation](https://docs.openvswitch.org/en/latest/)):

| Command | Shows |
|---|---|
| `ovs-vsctl show` | The port and tag layout |
| `ovs-appctl fdb/show mega_bridge` | The MAC learning table |
| `ovs-ofctl show mega_bridge` | The port numbers |

## Quality of service

`qos add` shapes traffic on one VM interface with Linux `tc` on the host side of the tap:

```minimega
qos add client[1-3] 0 loss 5          # drop 5% of packets
qos add client[1-3] 0 delay 100ms     # add 100 ms of latency (no unit means ms)
qos add wan 1 rate 10 mbit            # cap at 10 Mbit/s; kbit, mbit or gbit
clear qos wan 1                       # one interface
clear qos client[1-3] all             # every interface of the VM
```

`loss` and `delay` combine. `rate` cannot coexist with them: if you add one, minimega removes the other from that interface and logs a warning.

Shaping applies only to the traffic that the VM receives. To slow both directions of a link, shape the interface at each end.

## Reaching the outside world

An experiment network is isolated by design. VMs that must install packages or talk to a real service can get out in two ways.

### NAT through the host

Create a host tap on the experiment VLAN, enable forwarding and masquerading on the host, and give the VMs the address of the tap as their gateway:

```minimega title="nat.mm"
--8<-- "articles/networking/nat.mm"
```

[Download this example](networking/nat.mm){ download="nat.mm" }

If the host runs a firewall manager such as ufw or firewalld, add the equivalent forward and masquerade rules there instead.

A minirouter in front of the VMs works the same way, see [A first router](router.md#a-first-router).

### Bridging VMs onto a real LAN

If you trunk a physical NIC into the bridge and put VMs on VLAN `0`, each VM behaves like a computer that is plugged into the LAN of that NIC. An OVS port on VLAN 0 gets no tag at all, so the frames of the VMs leave the trunk untagged:

```minimega
bridge trunk mega_bridge eth1
vm config net 0
vm launch kvm bridged[1-3]
```

Unless you have console access to the host, do this only with a dedicated NIC.

!!! warning "VLAN 0 is not isolated"
    An Open vSwitch port with no tag is a trunk port, so a VM on VLAN 0 can send and receive the tagged frames of every VLAN on its bridge. Put only guests that you trust on VLAN 0. To keep them apart from the experiment VLANs, trunk the NIC into a separate bridge and name that bridge in the netspec, for example `vm config net lan_bridge,0`.

!!! warning "Bridging the management NIC"
    If you add the interface that carries the host's own address to a bridge, the host goes off the network until the bridge itself has that address. If you must use the only NIC, work from the console and make the change in one step: add the port, release the address on the NIC, and request the address on the bridge. Then make the change persistent with netplan or NetworkManager on Ubuntu, or with NetworkManager on RHEL-family systems. Both can define an Open vSwitch bridge.

    Create the bridge before you start minimega, so that the bridge is `preexisting`. `nuke` destroys every bridge that minimega created, and destroying the bridge takes the uplink with it.

    To back the change out, remove the port, then put the address back on the NIC. `bridge notrunk` removes a trunk that `bridge trunk` added. For a port that you added outside minimega, use `ovs-vsctl del-port <bridge> <NIC>`.

## When VMs cannot talk

Work down the layers. `vm info` shows whether two VMs are on the same `vlan` and `bridge`, and whether they have an `ip` at all. `ovs-vsctl show` shows the tags on the taps, and `bridge` shows the trunks.

A guest that is up but silent often waits on DHCP that nobody serves, or has its own firewall. [Troubleshooting](troubleshooting.md) has the longer checklist.

## See also

- [Routing with minirouter](router.md): DHCP, DNS and routing from inside the experiment.
- [Network capture](capture.md): packet capture, netflow and mirrors.
- [Cluster setup](cluster.md): trunks and tunnels between hosts.
- [Namespaces](namespaces.md): how VLANs, taps and captures are scoped.
- [VM config reference](vm-config-reference.md): every `vm config` field.
- References:
    - [`vm config networks`](../reference/minimega.md#vm-config-networks)
    - [`vm config bonds`](../reference/minimega.md#vm-config-bonds)
    - [`vm net`](../reference/minimega.md#vm-net)
    - [`vlans`](../reference/minimega.md#vlans)
    - [`tap`](../reference/minimega.md#tap)
    - [`dnsmasq`](../reference/minimega.md#dnsmasq)
    - [`dnsmasq configure`](../reference/minimega.md#dnsmasq-configure)
    - [`bridge`](../reference/minimega.md#bridge)
    - [`qos`](../reference/minimega.md#qos)
