---
description: Run minirouter in a VM to provide DHCP, DNS, IPv6 router advertisements, static routes, OSPF with link costs, BGP, and a basic firewall.
---

# Routing with minirouter

minirouter is a small daemon that runs inside a VM and turns it into a router that you configure from the minimega prompt: interface addresses, DHCP, DNS, IPv6 router advertisements, static routes, OSPF, BGP and a basic firewall. minimega reaches it over the [command and control](cc.md) channel, so miniccc must work in the VM first. In return, a router VM needs no management network, and its whole configuration is part of the experiment.

## How it works

A minirouter VM runs two of minimega's agents: miniccc, which provides the back-channel, and minirouter, which listens on a Unix socket (`/tmp/minirouter/minirouter` by default) for configuration. Each `router <vm> ...` command only edits a description that minimega holds.

`router <vm> commit` writes that description to a file and queues cc commands that send the file to the VM and run `minirouter -u` on it. The running daemon then rewrites the configuration of the programs that it drives, restarts them, and reports back through VM tags.

```mermaid
sequenceDiagram
    participant P as minimega prompt
    participant M as minimega
    participant C as miniccc in VM
    participant R as minirouter in VM
    P->>M: router r0 interface 0 10.0.0.1/24
    P->>M: router r0 commit
    M->>M: write files/minirouter-r0
    M->>C: rm old file, send file, exec minirouter -u
    C->>R: minirouter -u /tmp/miniccc/files/minirouter-r0
    R->>R: rewrite bird and dnsmasq configs, set addresses, restart
    R-->>M: status via miniccc -tag
```

| Function | Program minirouter drives |
|---|---|
| Interface addresses, loopbacks | `ip`, `dhclient` |
| Default gateway | `ip` |
| DHCP, DNS, router advertisements | `dnsmasq` |
| Static routes, OSPF, BGP | `bird` and `bird6` ([BIRD 1.x](https://bird.network.cz/?get_doc&v=16&f=bird.html)) |
| Firewall | `iptables` and `ip6tables` |

When minirouter stops, DHCP, DNS and dynamic routing stop with it, and an interface that uses DHCP loses its IPv4 addresses. Commit again after minirouter restarts.

Delivery is asynchronous, so a commit does nothing until the VM runs with miniccc connected, and changes take a few seconds to arrive. `router <vm>` with no subcommand prints the description that minimega holds and the log lines that the router sent back.

The flags of minirouter all have default values:

| Flag | Purpose |
|---|---|
| `-path` | The socket directory. |
| `-miniccc` | The miniccc binary that minirouter calls to send logs and tags back (`/miniccc`). |
| `-force` | If a stale socket exists, start anyway. |
| `-u <file>` | Push a configuration file into a running instance. Waits up to 10 seconds for the instance to start. |
| `-cli` | Print the command grammar. |

The [minirouter reference](../reference/minirouter.md) lists that grammar, which a committed file contains.

## Getting a minirouter image

minirouter runs as a container, as a KVM guest, or on any Linux system that has miniccc plus `ip`, `dhclient`, `dnsmasq`, `bird`, `bird6`, `iptables` and `ip6tables` installed. These programs must not already be running. Containers are the usual choice, because they start instantly and route much faster than an emulated NIC in a KVM guest.

### Container root filesystem

`misc/uminirouter/build.bash` in the source tree builds a minimal busybox-based root filesystem. Run it on a Debian or Ubuntu host that has `bird`, `dnsmasq` and `isc-dhcp-client` installed, in a checkout that also contains a built `bin/minirouter` and `bin/miniccc`:

```bash
cd misc/uminirouter
./build.bash
```

The script produces `uminirouterfs/` and `uminirouterfs.tar.gz`. The `init` of the directory starts miniccc and minirouter, and its `preinit` turns on IPv4 and IPv6 forwarding. Give the `preinit` to minimega with `vm config preinit`, because the `/proc` of a container is read-only after the container starts:

```minimega
vm config filesystem /root/uminirouterfs
vm config preinit /root/uminirouterfs/preinit
vm launch container r0
```

`vm config filesystem tar:uminirouterfs.tar.gz` unpacks the tarball from the iomeshage directory on the host that launches the container.

The Debian-based alternative is `misc/vmbetter_configs/minirouter_container.conf`, built with `vmbetter -rootfs`, which adds sshd and a full userland.

### KVM image

`misc/vmbetter_configs/minirouter.conf` builds a kernel and initrd pair whose init enables forwarding and starts sshd, miniccc on the virtio serial port and minirouter:

```bash
sudo /opt/minimega/bin/vmbetter -branch bookworm /opt/minimega/misc/vmbetter_configs/minirouter.conf
```

The overlay holds `init` and symlinks to `bin/miniccc` and `bin/minirouter`. The packages install both binaries. In a source tree, build them first, and use `bin/vmbetter` and `misc/vmbetter_configs/minirouter.conf`. Boot the result with `vm config kernel minirouter.kernel` and `vm config initrd minirouter.initrd`, and give the VM enough memory for a full Debian userland. [Building images with vmbetter](vmbetter.md) covers the tool.

## Configuring a router

The pattern is always the same: describe, then commit.

```minimega
router r0 interface 0 10.0.0.1/24
router r0 dhcp 10.0.0.0 range 10.0.0.100 10.0.0.200
router r0 commit
```

Each commit sends the complete description, so a change to a running router is another commit. A router VM that reboots gets its last commit again. A commit that changes any address removes and re-adds all of them, and an interface that uses DHCP gets a new lease. To see what the router is doing, run `router r0 log level debug` before the next commit. `router r0 rid 10.0.0.1` sets the router ID that OSPF and BGP use.

### Interfaces

The number of an interface is its position in the `vm config networks` of the router VM. Give an interface one or more static IPv4 or IPv6 addresses, or let it ask for one with DHCP:

```minimega
vm config net wan lan
# ...
router r0 interface 0 dhcp
router r0 interface 1 192.168.1.1/24
router r0 interface 1 2001:db8:1::1/64
```

The `lo` keyword puts the address on the loopback interface instead, and the index is then only a label. Give each loopback address its own index:

```minimega
router r0 interface 2 10.255.0.1/32 lo
```

`router r0 gw <ip>` sets a default gateway, which cannot be an IPv6 link-local address. Without a gateway or a static route to `0.0.0.0/0`, a router that uses DHCP falls back to the gateway of its lease. `router r0 upstream <ip>` sets the DNS server that the resolver of the router forwards to.

### DHCP

You name a DHCP server on a router by the network that it serves. Add a range, static leases, and the gateway and DNS server to advertise:

```minimega
router r0 dhcp 192.168.1.0 range 192.168.1.100 192.168.1.200
router r0 dhcp 192.168.1.0 static 00:11:22:33:44:55 192.168.1.10
router r0 dhcp 192.168.1.0 router 192.168.1.1
router r0 dhcp 192.168.1.0 dns 192.168.1.1
```

A router can also relay DHCP requests to a DHCP server in a different part of the experiment. `router r1 dhcp <address> relay <server>` forwards the requests that arrive on that address of the router:

```minimega
router r1 dhcp 10.0.1.1 relay 10.0.0.1
```

The DHCP server needs a route back to the relay address. If the server is a minirouter that has no interface on the relayed subnet, set the netmask of that subnet, because dnsmasq otherwise uses the classful netmask, for example `/8` for `10.0.0.0`:

```minimega
router r0 dhcp 10.0.1.1 range 10.0.1.100 10.0.1.200
router r0 dhcp 10.0.1.1 netmask 255.255.255.0
router r0 dhcp 10.0.1.1 router 10.0.1.1
```

### DNS and router advertisements

`router r0 dns <ip> <hostname>` adds an A or AAAA record that dnsmasq on the router serves. `router r0 ra <prefix>` enables IPv6 router advertisements for a /64, so that hosts can configure themselves with SLAAC:

```minimega
router r0 dns 192.168.1.10 fileserver.lan
router r0 dns 2001:db8:1::10 fileserver.lan
router r0 ra 2001:db8:1::
```

### Custom dnsmasq lines

`router r0 dnsmasq <line>` adds a raw line to the `dnsmasq.conf` file that minirouter generates, for dnsmasq options that the other subcommands do not cover. Put quotes around a line that contains a `#`:

```minimega
router r0 dnsmasq address=/test.com/10.0.0.10
router r0 dnsmasq server=/test2.com/10.0.1.53
router r0 dnsmasq cname=www.test.com,test.com
```

!!! warning
    The minirouter in the router image must support custom lines. An older minirouter stops at the first custom line and does not apply the rest of the configuration.

### Static routes

A static route is a destination and a next hop, IPv4 or IPv6:

```minimega
router r0 route static 192.168.2.0/24 10.0.0.2
router r0 route static 0.0.0.0/0 10.0.0.254
router r0 route static 2001:db8:2::/64 2001:db8::2
```

A third argument names the route, so that OSPF and BGP export filters can refer to it. A name has up to 57 characters: letters, digits, `_`, `.`, `:` and `-`. To define a named IPv4 prefix only to advertise it, use `0` as the next hop, as in `router r0 route static 10.0.0.0/24 0 lan_routes`.

### OSPF

You configure OSPF (and OSPFv3 for IPv6, enabled together) per area and per interface index. Every network on a listed interface takes part:

```minimega
vm config net a b c
# ...
router r0 route ospf 0 0      # interface a into area 0
router r0 route ospf 0 2      # interface c into area 0
```

To advertise a prefix without running OSPF on the interface that carries it, or to advertise a named static route, use `export` with the area:

```minimega
router r0 route ospf 0 export 10.0.0.0/24
router r0 route static 0.0.0.0/0 10.0.0.254 default_route
router r0 route ospf 0 export default_route
```

#### Link cost and other interface options

OSPF picks paths by the summed interface cost, and BIRD gives every interface a default cost of 10. A fifth and sixth argument set `cost` or any other interface option that BIRD accepts, such as `hello`, `dead` or `priority`:

```minimega
router routerA route ospf 0 1 cost 20
router routerA commit
```

[OSPF and link cost](#ospf-and-link-cost) below shows a change of one cost that moves the path.

### BGP

A BGP session is a named process with a local address and AS, a neighbor address and AS, and an export policy. The process name follows the rules for a route name, with up to 60 characters, and `birdc` shows it with a `bgp-` prefix, such as `bgp-to_r2`. `export all all` re-advertises the routes that the router learned over BGP, and `export filter <name>` advertises only a named static route. `rrclient` marks the neighbor as a route-reflector client:

```minimega
router r1 route static 10.0.0.0/24 0 r1_lan
router r1 route bgp to_r2 local 10.0.0.1 100
router r1 route bgp to_r2 neighbor 10.0.1.1 200
router r1 route bgp to_r2 export filter r1_lan

router r2 route bgp to_r1 local 10.0.1.1 200
router r2 route bgp to_r1 neighbor 10.0.0.1 100
router r2 route bgp to_r1 export all all
router r2 route bgp to_r1 rrclient
```

!!! note "`export all` takes a trailing token"
    The command pattern is `export <all,filter> <filtername>`, so a third word
    is mandatory even for `all`, which ignores it. `export all` on its own
    matches no pattern, and minimega rejects it.

### Firewall

The `fw` subcommands generate iptables rules on the router. Each commit replaces the whole rule set at once. If `iptables` rejects a rule, the router logs it and loads the others.

!!! warning "Firewall rules need a KVM router"
    The `fw` rules work only on KVM routers, because a container cannot load netfilter modules of its own. The stock `misc/vmbetter_configs/minirouter.conf` installs `iptables`. When the router applies the commit, every `fw` rule fails on a custom image without `iptables`.

Set the default policy for forwarded traffic, then allow or deny flows for each interface. `in` and `out` are relative to the interface at the given index, so traffic toward a host on the network of interface 0 needs an `out` rule on interface 0. The endpoint is an address with an optional `:port`, and you can omit the source. Put an IPv6 address that has a port in brackets:

```minimega
router fw0 fw default drop
router fw0 fw accept out 0 192.168.0.5:80 tcp
router fw0 fw accept in 1 192.168.0.0/24 0.0.0.0/0 udp
router fw0 fw accept out 0 [2001:db8::5]:80 tcp
```

The default policy and the chains apply to IPv4 and IPv6. A rule applies only to the IP version of its addresses, so `0.0.0.0/0` matches every IPv4 address and `::/0` every IPv6 address. The router always forwards the replies to TCP, UDP and ICMP traffic that it accepted, and the ICMP errors for it. Replies of other protocols need their own rule. The rules do not filter the traffic of the router itself, such as neighbor discovery, router advertisements and OSPF.

!!! warning
    A router image with an older minirouter filters only IPv4. It forwards all IPv6 traffic, even with `fw default drop`, and logs an error for each rule with an IPv6 address.

Chains group rules so that you can apply them to more than one interface:

```minimega
router fw0 fw chain allow-http default action drop
router fw0 fw chain allow-http action accept 192.168.0.5:80 tcp
router fw0 fw chain allow-http apply out 0
```

### Removing configuration

Most subcommands have a `clear router <vm> ...` counterpart that removes that piece of the description, for example `clear router r0 dhcp 192.168.1.0` or `clear router r0 fw`. [`clear router`](../reference/minimega.md#clear-router) lists all of them.

`clear router r0` clears everything and resets the log level to `error`. `clear router` forgets every router in the namespace. Clearing only edits the description, so commit to make the router match.

## A first router

This example puts one container between an outside network and a client LAN, with DHCP, a static lease and a name:

```minimega title="router-basic.mm"
--8<-- "articles/router/router-basic.mm"
```

[Download this example](router/router-basic.mm){ download="router-basic.mm" }

A client that you launch on `lan` with DHCP gets an address, uses `192.168.1.1` as its gateway and resolver, and can resolve `fileserver.lan`. To let the client also reach the outside network through the router, give the host a tap at `10.0.0.1` on `wan` and NAT, as shown in [Host networking](networking.md). The host also needs a route back to the client LAN, so run `ip route add 192.168.1.0/24 via 10.0.0.2` on the host.

## Two routers with static routes

Two routers share a transit link, and each router serves a LAN. A static route on each router points at the LAN of the other router:

```minimega title="router-static.mm"
--8<-- "articles/router/router-static.mm"
```

[Download this example](router/router-static.mm){ download="router-static.mm" }

The client VMs boot with DHCP from their own router, and `a1` can reach `b1` through both routers. If you replace the two `route static` lines with `route ospf 0 0` and `route ospf 0 1` on each router, the result is the same.

## OSPF and link cost

Three routers form a triangle with every interface in area 0:

```minimega title="router-ospf.mm"
--8<-- "articles/router/router-ospf.mm"
```

[Download this example](router/router-ospf.mm){ download="router-ospf.mm" }

From `routerA` there are two equal-cost ways to reach `10.0.2.1`, routerB's address on the `bc` link: straight to B over `ab`, or through C. Open the console of routerA through [miniweb](miniweb.md) and run a traceroute to see which path OSPF chose in this run:

```text
/ # traceroute 10.0.2.1
traceroute to 10.0.2.1 (10.0.2.1), 30 hops max, 46 byte packets
 1  10.0.1.2 (10.0.1.2)  0.009 ms  0.005 ms  0.005 ms
 2  10.0.2.1 (10.0.2.1)  0.005 ms  0.005 ms  0.005 ms
```

Raise the cost of interface 1 of A, the `ac` link, from the default 10 to 20, and commit:

```minimega
router routerA route ospf 0 1 cost 20
router routerA commit
```

A few seconds later, OSPF reconverges. The path through C now costs 30 and the path straight to B costs 20, so the traceroute shows a single hop:

```text
/ # traceroute 10.0.2.1
traceroute to 10.0.2.1 (10.0.2.1), 30 hops max, 46 byte packets
 1  10.0.2.1 (10.0.2.1)  0.009 ms  0.005 ms  0.006 ms
```

## Appendix: a larger OSPF network

This network has six routers, nine transit links and six client LANs, all in area 0. The script pins the VLAN range, so the aliases get predictable tags:

```mermaid
graph LR
    l1 ---|A| r0
    l2 ---|D| r1
    l3 ---|K| r4
    l4 ---|F| r2
    l5 ---|H| r3
    l6 ---|J| r5
    r0 ---|B| r1
    r0 ---|B2| r4
    r0 ---|C| r3
    r1 ---|B3| r4
    r1 ---|E| r2
    r2 ---|G| r4
    r2 ---|G2| r3
    r3 ---|G3| r4
    r3 ---|I| r5
```

```minimega title="router-ospf-large.mm"
--8<-- "articles/router/router-ospf-large.mm"
```

[Download this example](router/router-ospf-large.mm){ download="router-ospf-large.mm" }

After you commit every router, every client can reach every other client. If a router or a link goes down, OSPF reroutes around it without further commits. `vm info` shows this layout:

| VM | VLANs | Addresses |
|---|---|---|
| r0 | A (1500), B (1501), B2 (1502), C (1503) | 10.1.0.1, 10.21.0.1, 10.22.0.1, 10.3.0.1 |
| r1 | D (1504), B (1501), B3 (1505), E (1506) | 10.4.0.1, 10.21.0.2, 10.23.0.1, 10.5.0.1 |
| r2 | E (1506), G (1507), G2 (1508), F (1509) | 10.5.0.2, 10.71.0.1, 10.72.0.1, 10.6.0.1 |
| r3 | C (1503), G3 (1510), G2 (1508), H (1511), I (1512) | 10.3.0.2, 10.73.0.1, 10.72.0.2, 10.8.0.1, 10.9.0.1 |
| r4 | B3 (1505), K (1513), G (1507), G3 (1510), B2 (1502) | 10.23.0.2, 10.11.0.1, 10.71.0.2, 10.73.0.2, 10.22.0.2 |
| r5 | I (1512), J (1514) | 10.9.0.2, 10.10.0.1 |
| l1 to l6 | A, D, K, F, H, J | one DHCP lease each from the local router |

## When the router does not respond

Before a commit can reach the router, `vm info` must show `cc_active` true for the router VM. If it does not, the image does not start miniccc or the serial channel is missing (see [Command and Control (cc)](cc.md)).

A router that accepts addresses but does not forward has forwarding turned off: you did not pass the `preinit` to the busybox container, or the init of the KVM image did not set `net.ipv4.ip_forward`.

The log at the end of the `router r0` output shows the errors of the router VM, such as the configuration line that bird or dnsmasq rejects.

If routes never appear, check that `bird` and `bird6` exist in the image, and that no other instance of them or of dnsmasq was already running when minirouter started.

## See also

- [Host networking](networking.md): VLANs, host taps, NAT from the host.
- [Command and Control (cc)](cc.md): the channel the router is configured over.
- [Building images with vmbetter](vmbetter.md): building the KVM and container images.
- [VM types](vmtypes.md): container versus KVM behavior.
- References:
    - [`router`](../reference/minimega.md#router)
    - [`clear router`](../reference/minimega.md#clear-router)
    - [minirouter API](../reference/minirouter.md)
