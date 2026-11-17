---
description: Build the running example, two client VMs on separate networks joined by a router that serves DHCP, and ping from one client to the other.
---

# Chapter 3: The router sandwich

This chapter builds the experiment that the rest of the course extends: two
Linux VMs on separate networks, joined by a router that hands out addresses on
both. You launch the three VMs, configure the router from the minimega prompt,
and start the VMs in the right order. Then you prove that it works with a ping
from one client to the other through the router, without logging in to a guest.
At the end, you have the running *router sandwich* and a script that rebuilds
it in about two minutes.

The chapter assumes that the images from [chapter 2](02-images.md) are in
`/tmp/minimega/files` and that minimega runs as you set it up in
[chapter 1](01-install.md).

```mermaid
flowchart LR
    subgraph left["net_left  (10.0.0.0/24)"]
        vm-left["vm-left<br/>DHCP client"]
    end
    subgraph right["net_right  (10.0.1.0/24)"]
        vm-right["vm-right<br/>DHCP client"]
    end
    router["router<br/>eth0 10.0.0.1<br/>eth1 10.0.1.1<br/>DHCP on both"]
    vm-left --- router
    router --- vm-right
```

`net_left` and `net_right` are two VLANs on the host's Open vSwitch bridge.
The two clients cannot see each other directly, so every packet between them
crosses the router.

## A namespace for the experiment

Every command in the course runs inside a namespace called `sandwich`.
A namespace is a container for an experiment. Its VMs, VLAN aliases,
`vm config` template, and cc state are separate from those of every other
namespace. When you destroy the namespace, minimega tears the whole experiment
down in one command.

```minimega
namespace sandwich
```

If the namespace does not exist, `namespace <name>` creates it. The command also
makes it the active namespace for your prompt. An interactive prompt shows it
as `minimega[sandwich]$`, but an attached prompt does not. To see it, run
`namespace` with no argument:

```minimega
minimega$ .annotate false namespace
namespace | vlans    | active
minimega  | 101-4096 | false
sandwich  |          | true
```

`minimega` is the default namespace, and it is always present. If you come back
to the prompt later and `vm info` looks empty, first check that you are still
in `sandwich`. [Chapter 16](16-namespaces.md) covers namespaces in depth.

## Describe and launch the clients

`vm config` holds the description that the next `vm launch` copies. Point it at
the client image, give the VM 3 GB of memory, and put its single interface on a
network named `net_left`:

```minimega
vm config kernel miniccc.kernel
vm config initrd miniccc.initrd
vm config memory 3072
vm config net net_left
vm launch kvm vm-left
```

The default memory of 2 GB is too little. These images unpack to about 1 GB
into a RAM-backed filesystem that is capped at half of the guest's memory. A
2 GB guest therefore panics at boot with `VFS: Unable to mount root fs`.

`vm config net` is short for `vm config networks`, because minimega accepts any
unambiguous prefix of a keyword.

`net_left` is a *VLAN alias*. The first time minimega sees a name, it allocates
a VLAN tag and remembers the mapping for the namespace. From then on, it uses
that tag for every interface that names `net_left`. You never pick tag numbers
yourself. [Chapter 6](06-networking.md) explains the netspec and the alias
table.

After `vm launch`, the VM exists, with its tap on the bridge and a QEMU process
waiting, but it is not running. This is the `BUILDING` state.

The description is still there after the launch, so the second client only
needs a different network:

```minimega
vm config net net_right
vm launch kvm vm-right
```

## Describe and launch the router

The router boots the other image and has two interfaces, one on each network.
minimega numbers interfaces by their position in `vm config networks`, and the
router configuration below refers to the interfaces by that number. Interface 0
is on `net_left`, and interface 1 is on `net_right`.

```minimega
vm config kernel minirouter.kernel
vm config initrd minirouter.initrd
vm config net net_left net_right
vm launch kvm router
```

Now there are three VMs, all `BUILDING`:

```minimega
minimega$ .annotate false .columns name,state,vlan vm info
name     | state    | vlan
router   | BUILDING | [net_left (101), net_right (102)]
vm-left  | BUILDING | [net_left (101)]
vm-right | BUILDING | [net_right (102)]
```

The numbers in parentheses are the tags that minimega allocated for the aliases.
The tags start at 101, the bottom of the default VLAN range.

## Configure the router

The router image runs minirouter, a small daemon that turns the VM into a
router. You configure the router from the minimega prompt. Each
`router <vm> ...` command edits a description that minimega holds, and nothing
reaches the VM until you commit. Give interface 0 an address and a DHCP server
for its network, and then do the same for interface 1:

```minimega
router router interface 0 10.0.0.1/24
router router dhcp 10.0.0.0 range 10.0.0.2 10.0.0.254
router router dhcp 10.0.0.0 router 10.0.0.1
router router interface 1 10.0.1.1/24
router router dhcp 10.0.1.0 range 10.0.1.2 10.0.1.254
router router dhcp 10.0.1.0 router 10.0.1.1
```

The first word after `router` is the name of the VM, which here is also
`router`. The command `router r0 interface ...` configures a VM named `r0`. The
subcommands are:

- `interface <index> <address/prefix>` puts a static address on the
  interface at that position in `vm config networks`.
- `dhcp <network> range <low> <high>` starts a DHCP server for the given
  network with that pool of leases. The network address is the key: every
  later `dhcp 10.0.0.0 ...` line adds to the same server.
- `dhcp <network> router <address>` is the default gateway that the server
  hands out with each lease. Without it, the clients get addresses but no route
  to the other side.

Now commit:

```minimega
router router commit
```

`commit` writes the description to a file, `minirouter-router`, in the
namespace's part of the files directory, and queues three command and control
commands for the router VM. They remove any older copy of the file from
`/tmp/miniccc/files/` in the guest, send the new file, and run `minirouter -u`
on it. The commands wait in the queue until the miniccc agent inside the router
connects. You can therefore commit before the VM runs, and the configuration
arrives a few seconds after boot. Every commit sends the complete description,
so you change a running router with another commit.

## Start, in order

Start the router first, and then wait ten seconds. Its `init` waits for devices
to settle before it starts miniccc, and minirouter needs the configuration
before it can serve leases. If the clients boot first, their DHCP client can
time out before anyone answers.

```minimega
vm start router
shell sleep 10
vm start all
```

`shell` runs a program on the host and waits for it, which is how a command
file pauses. `vm start all` skips the VM that already runs, so it is safe to
call after `vm start router`.

Booting takes a minute or more, and a fixed `shell sleep` is either too short or
wasteful. The loop below asks minimega instead, with `minimega -e` once every
three seconds. When exactly three VMs report a connected agent (`cc_active`
true) and an address that starts with `10.`, the loop stops. The outer
`timeout` gives up after five minutes, so the script fails instead of hanging.
The loop usually returns after about 90 seconds:

```minimega
shell timeout 300 sh -c "until minimega -e .annotate false .columns cc_active,ip namespace sandwich vm info 2>/dev/null | grep -c 'true.*10[.]' | grep -qx 3; do sleep 3; done"
```

The guests boot and take their leases before the loop returns:

```minimega
minimega$ .annotate false .columns name,state,vlan,ip vm info
name     | state   | vlan                              | ip
router   | RUNNING | [net_left (101), net_right (102)] | [10.0.0.1, 10.0.1.1]
vm-left  | RUNNING | [net_left (101)]                  | [10.0.0.2]
vm-right | RUNNING | [net_right (102)]                 | [10.0.1.2]
```

minimega learns the `ip` column by watching traffic on each VM's tap, so the
column trails the guest by a moment. If a client's address never appears, the
router did not serve it. [Chapter 10](10-troubleshooting.md) explains why.

`vlans` shows the alias table that the namespace built:

```minimega
minimega$ .annotate false vlans
alias     | vlan
net_left  | 101
net_right | 102
```

## Ping through the router

Every VM in the sandwich runs miniccc, and `cc` alone reports how many
agents are connected. Three means the router and both clients:

```minimega
minimega$ .annotate false cc
clients
3
```

`cc exec` runs a command on every connected agent, and `cc filter` narrows that
to the VMs that you name. Filter on `vm-left`, and then ping `vm-right` through
the router. minimega queues and delivers the command, and the agent runs it,
but you see nothing until you ask for the response:

```minimega
cc filter name=vm-left
cc exec ping -c 3 10.0.1.2
cc commands
```

`cc commands` lists every command that minimega issued in the namespace, with
its id. The first three commands are the router commit, and the ping is the
fourth. Its `responses` column turns to 1 after `vm-left` reports back. Read
the response:

```minimega
minimega$ cc responses 4
4/<uuid of vm-left>/stdout:
PING 10.0.1.2 (10.0.1.2) 56(84) bytes of data.
64 bytes from 10.0.1.2: icmp_seq=1 ttl=63 time=1.4 ms
64 bytes from 10.0.1.2: icmp_seq=2 ttl=63 time=0.8 ms
64 bytes from 10.0.1.2: icmp_seq=3 ttl=63 time=0.7 ms

--- 10.0.1.2 ping statistics ---
3 packets transmitted, 3 received, 0% packet loss, time 2003ms
```

The `ttl=63` is the proof: the reply left `vm-right` with a TTL of 64 and
crossed one router. `cc exitcode 4 vm-left` prints `0`. When you are done, clear
the filter. Otherwise, every later `cc` command in the chapter goes to `vm-left`
alone:

```minimega
clear cc filter
```

`cc filter name=vm-left` matches on the `name` column of `vm info`, and any
other column or tag works the same way. [Chapter 8](08-cc.md) covers the rest
of the API.

## Inspect the router

`router <vm>` with no subcommand prints the description that minimega holds for
that VM, and any log lines that the router sent back:

```minimega
minimega$ router router
IPs:
Network: 0: [10.0.0.1/24]
Network: 1: [10.0.1.1/24]

Listen address: 10.0.0.0
Low address:    10.0.0.2
High address:   10.0.0.254
Router:         10.0.0.1
DNS:
Static IPs:

Listen address: 10.0.1.0
Low address:    10.0.1.2
High address:   10.0.1.254
Router:         10.0.1.1
DNS:
Static IPs:

Firewall Rules:
  Default Action: accept
Log:
```

This output is the description, not the live state of the router. The `ip`
column of the `vm info` output above has the two addresses of the router, which
shows that the description reached it. [Chapter 7](07-routers.md) adds static
leases, DNS, static routes and OSPF to it.

## Read the configuration back

The `vm config` template still holds the last description that you set, the
router's. Print it to see what minimega recorded:

```minimega
minimega$ vm config
VM configuration:
Memory:           3072
VCPUs:            1
Networks:         [net_left net_right]
Bonds:            []
Snapshot:         true
UUID:
Schedule host:
Coschedule limit: -1
Colocate:
Backchannel:      true
CC policy:
Tags:             {}

KVM configuration:
State Path:
Disks:                     []
CDROM Path:
Kernel Path:               /tmp/minimega/files/minirouter.kernel
Initrd Path:               /tmp/minimega/files/minirouter.initrd
...
```

Three items in this output matter:

- `Kernel Path` and `Initrd Path` are absolute. You typed `minirouter.kernel`,
  and minimega resolved the relative name inside the files directory. minimega
  resolves a misspelled name the same way, and at that point it only logs a
  warning. The launch then fails, with the reason in the `error` tag of the VM.
- `Networks: [net_left net_right]` is the interface list. The guest sees the
  interfaces in this order, and the `router ... interface` indexes refer to the
  same order.
- `Snapshot: true` and `Backchannel: true` are defaults that you never set.
  In snapshot mode, a VM never writes to its image, so both clients can share
  one image. The backchannel is the virtio-serial port that miniccc talks over.
  If you switch it off, the router has no way to receive its configuration.

minimega ignores the container, Android, and Firecracker blocks below these for
a KVM launch.
Each launched VM carries its own copy of this description, and
`vm config clone <vm>` copies the description of a VM back into the template.
[Chapter 4](04-vms.md) describes this command, and it launches spares from a
saved configuration.

## The script

The command file below holds everything above.

!!! warning
    The command file starts with `clear namespace sandwich`, so that it always
    builds from nothing. That line destroys the namespace and everything in
    it. When you are finished, run the same line to tear the sandwich down.

The file leaves behind one thing: the response files that `cc` wrote under
`/tmp/minimega/files/sandwich/`. Command ids start again at 1 in a new
namespace, so a later `cc responses 4` prints the old output of the same id. The
scripts that read responses therefore follow `namespace sandwich` with
`clear cc responses`. Do the same whenever you rebuild an experiment by hand.

Run the file with `read <path>` at the prompt or with
`sudo minimega -e read <path>` from a shell.

```minimega title="03-router-sandwich.mm"
--8<-- "training/miniclass/scripts/03-router-sandwich.mm"
```

[Download this example](scripts/03-router-sandwich.mm){ download="03-router-sandwich.mm" }

## What you built

- Namespace `sandwich` with `vm-left` on `net_left`, `vm-right` on
  `net_right`, and `router` on both.
- A minirouter that serves addresses and a default gateway on each network.
- A ping from one client to the other through the router, run over command and
  control without logging in to a guest.
- A script that rebuilds all of it from a clean minimega.

## Where to read more

- [VM lifecycle](../../articles/vm-lifecycle.md): the template, launching,
  and the states a VM moves through.
- [Host networking](../../articles/networking.md): VLAN aliases, the bridge,
  and what `vm info` reports per interface.
- [Routing with minirouter](../../articles/router.md): how a commit reaches
  the VM and the full `router` API.
- [Command and Control (cc)](../../articles/cc.md): `cc exec`, filters and
  responses.
- References:
    - [`namespace`](../../reference/minimega.md#namespace)
    - [`clear namespace`](../../reference/minimega.md#clear-namespace)
    - [`vm config networks`](../../reference/minimega.md#vm-config-networks)
    - [`vm launch`](../../reference/minimega.md#vm-launch)
    - [`router`](../../reference/minimega.md#router)
    - [`cc`](../../reference/minimega.md#cc)
    - [`vlans`](../../reference/minimega.md#vlans)
    - [`shell`](../../reference/minimega.md#shell)

## Next

[Chapter 4: Configure, launch, and control VMs](04-vms.md) takes the sandwich
through every VM state and explains the commands that you just used.
