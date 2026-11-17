---
description: Start minimega, enter commands, describe and launch VMs, connect them to networks, write scripts, and use multiple nodes.
---

# Using minimega


<a id="TOC_1."></a>

## Launching, Contexts, and the Base Directory

minimega is designed to be simple to deploy, and is configured at runtime by
running minimega scripts (more on that later). A few optional startup options
are provided as command line switches.

<a id="TOC_1.1."></a>

### Single Node

If running minimega on a single node, simply launch it with no arguments
**as root** (unless you have special permissions on kvm). You should be presented
with the minimega command line, along with any errors encountered when
searching for external tools.

```json
$ sudo bin/minimega
minimega, Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
rights in this software.
minimega 3.2.0 200d51ac8b6dee778c4c8bc519445d63be3ec963 2026-09-11

minimega$
```

minimega will exit if stdin is closed, which means that if you put minimega in
the background at this point, it will simply interpret that as a call to exit.
To start minimega in a way that allows you to put it in the background, use the
`nostdin` flag:

```text
$ sudo bin/minimega -nostdin &
```

The only way to communicate with a daemonized minimega instance is over the
network, through the minimega local command mode, or by attaching a minimega
CLI to the running instance. We'll go over each of these access modes.

To attach to a local minimega instance, use the `attach` flag:

```text
$ sudo bin/minimega -attach
CAUTION: calling 'quit' will cause the minimega daemon to exit
use 'disconnect' or ^d to exit just the minimega command line

minimega:/tmp/minimega/minimega$
```

The `attach` interface shows the CLI prompt as before, this time with the path
to the minimega command socket you've connected to.

<a id="TOC_1.2."></a>

### Multiple Nodes

minimega communicates with other minimega instances via the `meshage` protocol,
which supports arbitrary meshes of nodes, auto-discovery, and basic resiliency
when nodes fail. Details of meshage are explained later in this document. For
the sake of launching, minimega uses meshage to discover other nodes on the
cluster and attempts to connect to them. Meshage uses UDP broadcast to solicit
new connections, so your cluster nodes should be on the same broadcast domain.
If not, you will have to manually dial each of the nodes.

minimega will attempt to maintain several connections to the mesh of minimega
nodes, the number of which is defined by the `degree` flag. `degree` is by
default 0, which means that when you launch minimega, it will not solicit
connections to any other nodes. Additionally, minimega supports partitioning
meshage-based groups of nodes by specifying a context at launch using the
`context` flag. This allows you to have two minimega clusters on the same
network co-exist without connecting to each other.

For example, if you want to launch minimega on a number of nodes and put
minimega in the background on each node with a context of `foo` and a degree of
2 - run the following on each node:

```text
$ sudo bin/minimega -nostdin -degree 2 -context foo &
```

Each node will then auto-discover at least two other nodes with the context
`foo` and connect to them. If the number of connections to any given node drops
below 2, it will attempt to discover additional nodes.

<a id="TOC_1.2.1."></a>

#### The `deploy` command

minimega includes a command to make launching on multiple nodes easier. If you
launch minimega on one node, you can then run the `deploy` command to copy
minimega to additional nodes and launch it there.

For example, if we have the minimega binary on host `ccc1` and want to run it
on the whole cluster, `ccc1` through `ccc14`, we can use deploy to push it out
and launch it:

```text
# Launch minimga on ccc1
ccc1$ sudo bin/minimega -degree 2 -context foo
# Now, tell deploy to launch it on the other nodes
minimega$ deploy launch ccc[2-14]
```

This will use `scp` to copy the minimega binary to nodes `ccc2 - ccc14`, then
use `ssh` to launch it. If any node needs a password, it will prompt; you may
find that installing SSH keys will make the process simpler.

By default, `deploy` will launch minimega with the same set of command-line
options as the original instance, which in this case is fine. See `help deploy`
for more information.

<a id="TOC_1.3."></a>

### Base Directory

minimega creates a number of files that describe and allow control of virtual
machines, DNS/DHCP servers, and other components under a base directory, by
default `/tmp/minimega`. You can change this path using the `base` flag. If you
attempt to run minimega while another instance is already running, it will exit
with an error that the base directory is already in use. If you know that
minimega is not already running, you can force minimega to repopulate the base
directory with the `force` flag, or just delete the existing base directory.
The base directory is important when connecting to an already running minimega
instance with the `attach` or `e` flags, as those modes both look for the
minimega command socket in a specified base directory.

<a id="TOC_2."></a>

## Input Methods

There are three ways to communicate with minimega - the minimega command line
(including the `attach` mode), the local command port (including the `e` mode),
and over a network with meshage. Each input method uses the same command set,
and all minimega commands are available on each communication interface, even
over the network.

<a id="TOC_2.1."></a>

### Command Prompt

minimega uses a readline-like command prompt for input. Just like bash,
minimega supports tab completion on commands and paths, line editing via
emacs-like bindings, and history. Commands are input simply as
`<command> <arguments>`, with arguments split on whitespace, and grouped by ""
or '', just like bash.

For example, to set a disk to boot (the list of commands are described later):

```text
minimega$ vm config disk /home/minimega/mydisk.qcow2
```

Any errors will be returned. Internal errors will be logged using the logging
arguments either set at runtime or specified with command line switches.

In general, giving a command without arguments will return the current value of
that command (such as `vm config disk`). Some commands take no arguments. See
the list of commands for more information.

<a id="TOC_2.2."></a>

### Command Port and the Local Command Flag

If minimega is already running and you do not have access to the minimega
command prompt (which is the case if running as a daemon), you can send
commands to the local minimega instance using the `e` flag, or by attaching to
the minimega instance with the `attach` flag. Both `e` and `attach` use the
command UNIX domain socket created by minimega at `<base>/minimega`.

```text
$ sudo bin/minimega -nostdin &
$ sudo bin/minimega -e host name
foo
$
```

Using `e` will connect to the local minimega instance's command port in the
base directory, issue the command, and print any results/errors. This is
especially useful for pipelining minimega commands with other unix utilities.

<a id="TOC_2.3."></a>

### Shell Tab Completion

minimega can generate a tab-completion script for `bash`, `zsh`, or `fish`
for its command line flags, as well as for minimega commands typed after
the `e` or `attach` flags:

```text
$ minimega -completion bash
$ minimega -completion zsh
$ minimega -completion fish
```

To enable completion for the current shell session:

```text
$ source <(minimega -completion bash)   # bash
$ source <(minimega -completion zsh)    # zsh
$ minimega -completion fish | source    # fish
```

To enable it for every session, write the script somewhere your shell's
completion system will find it. For bash, that's typically:

```text
$ minimega -completion bash | sudo tee /usr/share/bash-completion/completions/minimega >/dev/null
```

or, on older systems without a `/usr/share/bash-completion/completions`
directory:

```text
$ minimega -completion bash | sudo tee /etc/bash_completion.d/minimega >/dev/null
```

For zsh, write it somewhere in your `fpath` (a directory searched by
`compinit`), e.g.:

```text
$ minimega -completion zsh | sudo tee /usr/share/zsh/site-functions/_minimega >/dev/null
```

For fish, write it to fish's vendor completions directory, e.g.:

```text
$ minimega -completion fish | sudo tee /usr/share/fish/vendor_completions.d/minimega.fish >/dev/null
```

With completion installed, typing `minimega -e vm sta<TAB>` at the shell
prompt will complete to `minimega -e vm start`, the same way tab completion
works at the minimega command prompt itself.

minimega packages (RPM and Debian) install the bash completion script
automatically to `/usr/share/bash-completion/completions/minimega` as part
of a standard package install; see the packaging scripts under `packaging/`
for details.

The command port can also be interfaces by external programs. It is a UNIX
domain socket in the base directory at `<base>/minimega`. The command port uses
JSON encoded commands and responses using the following schema:

```text
{
    "name": "Command",
    "properties": {
    "Original": {
        "type": "string",
        "description": "string form of command, with arguments separated by whitespace",
        "required": true
    },
    }
}

{
    "name": "localResponse",
    "properties": {
    "Resp": {
        "type": "array",
        "items": {
        "type": "Response"
        }
        "description": "array if responses to a single command"
    },
    "Rendered": {
        "type": "string",
        "description": "pre-rendered output of the Resp object according to output rendering rules"
    },
    "More": {
        "type": "bool",
        "description": "true if additional responses to the command are incoming"
    },
    }
}

{
    "name": "Response",
    "properties": {
    "Host": {
        "type": "string",
        "description": "host this response was created on"
    },
    "Response": {
        "type": "string",
        "description": "simple string response (exclusive to Header/Tabular)
    },
    "Header": {
        "type": "array",
        "items": {
        "type": "string"
        },
        "description": "column headers for tabular data"
    },
    "Tabular": {
        "type": "array",
        "items": {
        "type": "array",
        "items": {
            "type": "string"
        }
        },
        "description": "tabular data, each column is an array of strings"
    },
    "Error": {
        "type": "string",
        "description": "Error, if any"
    },
    "Data": {
        "type": "any",
        "description": "structured data, if any, set by some commands such as vm info, host, and cc"
    }
    }
}
```

<a id="TOC_2.4."></a>

### Meshage Commands

minimega nodes can receive commands from other nodes over the network via
Meshage. Meshage commands are sent using either of the methods above, and
consist of a normal command prefixed by a meshage operator. For example, to
send the command `host name` to node `bar` from node `foo`:

```text
minimega$ mesh send bar host name
bar
```

This sends the command `host name` to a set of nodes (in this case just one
node, bar). Any response or error from bar will be printed locally on foo.

The `mesh send` prefix supports grouping like nodes with a numeric suffix
and/or comma delimited names. For example, if you want to send a command to
nodes `compute0` - `compute15`, and some oddly named node `foo`:

```text
minimega$ mesh send compute[0-15],foo host name
```

You can also broadcast a command to all nodes on the mesh from any other node,
exclusive of the node issuing the command, with the `all` keyword. For example,
to get the hostname of all nodes (other than the local node):

```text
minimega$ mesh send all host name
node0
node1
node2
```

<a id="TOC_2.5."></a>

### Output rendering modes

minimega supports a number of ways to output data as well. By default, output
will be tabular (pretty printed) if tabular data is present, and a simple
string otherwise. Additionally, with mesh commands, like responses will be
grouped into a single response prefixed with a list of the nodes that had that
response.

You can override this behavior with a number of builtin output operators,
including JSON, csv, etc., all prefixed with the `.` character. For example, to
output tabular data in csv instead of pretty-printing, set csv mode with `.csv
true`:

```text
minimega$ host
host  | name | cpus | load           | memused | memtotal | bandwidth
foo   | foo  | 4    | 0.25 0.11 0.07 | 606 MB  | 7706 MB  | 0.0 (MB/s)
minimega$ .csv true
minimega$ host
host,name,cpus,load,memused,memtotal,bandwidth
foo,foo,4,0.21 0.10 0.07,606 MB,7706 MB,0.0 (MB/s)
minimega$
```

Setting an output mode as a single command sets that output mode globally (all
output rendering from that minimega instance will use that output mode). You
can optionally set an output mode for a single command by simply adding the
command as a suffix to the output mode command:

```text
.csv true host
```

Builtin operators can stack, so it's possible to issue compound one-time output
modes. For example, to not group like responses from a mesh command, and
display the output in csv:

```text
.csv true .compress false mesh send host
```

Pretty-printed tables limit each column to 50 characters by default; longer
values are truncated with `...`. This limit only applies when output is printed
to a terminal, so piped output, csv mode, and JSON mode always include all data.
Use `.width` to view or change the limit, and `.width 0` to show all data:

```text
.width 0 cc clients
```

Other builtins allow searching, sorting, and arraning (and removing) columns
from tabular data. See the API help, or the minimega `help` command for more
information on builtins.

<a id="TOC_3."></a>

## Describing Virtual Machines

minimega is designed to launch experiments with procedural scripts instead of
static configurations. Virtual machines are described in terms of memory, disk
image, etc., and then launched. minimega stores information about the last
description of a VM, making it possible to launch more than one VM of that
description or simply change a few parameters of the description and launch
another VM.

For example, to describe a VM that uses a raw disk image `foo.img`, with 2048
MB of RAM, and 2 CPUs:

```text
minimega$ vm config disk /tmp/foo.img
minimega$ vm config memory 2048
minimega$ vm config vcpus 2
```

(Note that this only describes the VM to be launched, it doesn't launch it. The
next section describes launching VMs.)

After launching that VM, say you want to launch another with a different
disk image, `bar.qcow2` and a network interface on a virtual network
called `experiment`, but otherwise with the same parameters (2048 MB of
RAM and 2 CPUs). All you need to change is `vm config disk`, and add a
network with `vm config net`. Previously defined parameters will stay
the same until changed or cleared:

```text
minimega$ vm config disk /tmp/bar.qcow2
minimega$ vm config net experiment
```

At this point, say we want to launch a third virtual machine, this time with no
disk image, but instead a linux kernel and initrd. First, let's take a look at
the current VM description:

```text
minimega$ vm config
Current VM configuration:
Memory:   2048
VCPUS:    2
Networks: [mega_bridge,experiment (101)]
Snapshot: true
UUID:
Tags:     {}

Current KVM configuration:
Migrate Path:
Disk Paths:         [/tmp/bar.qcow2]
CDROM Path:
Kernel Path:
Initrd Path:
Kernel Append:
QEMU Path:          /usr/bin/kvm
QEMU Append:        []
SerialPorts:        0
Virtio-SerialPorts: 0

Current container configuration:
Filesystem Path:
Hostname:
Init:            [/init]
Pre-init:
FIFOs:           0
```

This looks fine, empty fields are either just not included in the next VM to
launch or will be randomly generated (such as UUID). Note that minimega has
automatically selected a VLAN number, 101, for the `experiment` network.

Next, tell minimega to use an initrd and kernel:

```text
minimega$ vm config initrd /tmp/foo.initrd
minimega$ vm config kernel /tmp/foo.kernel
```

And look at our configuration again:

```text
minimega$ vm config
Current VM configuration:
Memory:   2048
VCPUS:    2
Networks: [mega_bridge,experiment (101)]
Snapshot: true
UUID:
Tags:     {}

Current KVM configuration:
Migrate Path:
Disk Paths:         [/tmp/bar.qcow2]
CDROM Path:
Kernel Path:        /tmp/foo.kernel
Initrd Path:        /tmp/foo.initrd
Kernel Append:
QEMU Path:          /usr/bin/kvm
QEMU Append:        []
SerialPorts:        0
Virtio-SerialPorts: 0

Current container configuration:
Filesystem Path:
Hostname:
Init:            [/init]
Pre-init:
FIFOs:           0
```

Something isn't right here, we see that while the initrd and kernel fields are
set correctly, the disk image field is still set. We'd like to get rid of that,
so let's use the `clear` command:

```text
minimega$ clear vm config disk
```

And look at the config one last time:

```text
minimega$ vm config
Current VM configuration:
Memory:   2048
VCPUS:    2
Networks: [mega_bridge,experiment (101)]
Snapshot: true
UUID:
Tags:     {}

Current KVM configuration:
Migrate Path:
Disk Paths:         []
CDROM Path:
Kernel Path:        /tmp/foo.kernel
Initrd Path:        /tmp/foo.initrd
Kernel Append:
QEMU Path:          /usr/bin/kvm
QEMU Append:        []
SerialPorts:        0
Virtio-SerialPorts: 0

Current container configuration:
Filesystem Path:
Hostname:
Init:            [/init]
Pre-init:
FIFOs:           0
```

<a id="TOC_3.1."></a>

### Launching Virtual Machines

We'll start with a VM configuration that uses a disk image and 2048 MB of RAM.
We're going to launch more than one VM with this image, so we want to make sure
that the VM doesn't have the ability to write to the disk image. In QEMU
language, this is called snapshot mode. minimega has snapshot mode **on** by
default, but we'll make sure just to be safe:

```text
minimega$ vm config disk /tmp/foo.qcow2
minimega$ vm config snapshot true
minimega$ vm config memory 2048
```

From here, let's launch a single virtual machine with the name `foo-1`. We do
this with the `vm launch` command:

```text
minimega$ vm launch kvm foo-1
```

To check on our VM, we can use the `vm info` command, which, with no arguments,
will tell us about all VMs minimega has on this node:

```text
minimega$ vm info
host | id | host | name  | state    | memory | vcpus | disk                      | initrd | kernel | cdrom | append | bridge | tap | mac | ip | ip6 | VLAN | uuid                                 | cc_active
foo  | 0  | foo  | foo-1 | BUILDING | 2048   | 1     | [/tmp/foo.qc2] [snapshot] |        |        |       |        | []     | []  | []  | [] | []  | []   | 64b94cc6-925b-403a-a975-a7723079e74d | false
```

You'll notice that the state of the VM from the above `vm info` command is
`BUILDING`. That's because VMs launch in a paused state. We can start a VM by
name or ID with the `vm start` command:

```text
minimega$ vm start foo-1
minimega$ vm info
host | id | host | name  | state   | memory | vcpus | disk                      | initrd | kernel | cdrom | append | bridge | tap | mac | ip | ip6 | VLAN | uuid                                 | cc_active
foo  | 0  | foo  | foo-1 | RUNNING | 2048   | 1     | [/tmp/foo.qc2] [snapshot] |        |        |       |        | []     | []  | []  | [] | []  | []   | 64b94cc6-925b-403a-a975-a7723079e74d | false
```

Now we see that the VM is in the running state. You can also just call
`vm start all` if you wish to start all VMs that are in the `PAUSED` or
`BUILDING` state.

Let's kill this VM and try a different approach. We'll use the `vm kill`
command to kill foo-1:

```text
minimega$ vm kill foo-1
minimega$ vm info
host | id | host | name  | state | memory | vcpus | disk                      | initrd | kernel | cdrom | append | bridge | tap | mac | ip | ip6 | VLAN | uuid                                 | cc_active
foo  | 0  | foo  | foo-1 | QUIT  | 2048   | 1     | [/tmp/foo.qc2] [snapshot] |        |        |       |        | []     | []  | []  | [] | []  | []   | 64b94cc6-925b-403a-a975-a7723079e74d | false
```

foo-1 is now in the `QUIT` state. Now let's use `vm launch` to launch 5 VMs at
the same time, all using the configuration we described earlier. To do that, we
simply call `vm launch` with a number instead of a name:

```text
minimega$ vm launch kvm 5
```

We'll also tell minimega to only render certain columns moving forward by using
the `.columns` command as a prefix to `vm info`.

If we check `vm info` again, we'll notice two things:

```text
minimega$ .columns id,name,state,uuid vm info
id   | name  | state    | uuid
0    | foo-1 | QUIT     | 64b94cc6-925b-403a-a975-a7723079e74d
1    | vm-1  | BUILDING | a144622f-f0e9-4f28-aaa9-5918e4083e4e
2    | vm-2  | BUILDING | f6a03b73-40ca-4d7d-ae5e-8e07bb0ef9d4
3    | vm-3  | BUILDING | f33fe9c5-2333-47a7-81b8-6ed6ab7beca6
4    | vm-4  | BUILDING | 7d534443-eabd-4a56-a96b-57d944c57929
5    | vm-5  | BUILDING | 6baa17b2-59a3-4b4c-b90a-3210bb4449c2
```

First, the VM foo-1 that we killed earlier is still hanging around in our info
table, even though it was killed a while back. We can clear that with a
`vm flush` command, which will remove any VMs that are in the `QUIT` or `ERROR`
state.

```text
minimega$ vm flush
minimega$ .columns id,name,state,uuid vm info
id   | name  | state    | uuid
1    | vm-1  | BUILDING | a144622f-f0e9-4f28-aaa9-5918e4083e4e
2    | vm-2  | BUILDING | f6a03b73-40ca-4d7d-ae5e-8e07bb0ef9d4
3    | vm-3  | BUILDING | f33fe9c5-2333-47a7-81b8-6ed6ab7beca6
4    | vm-4  | BUILDING | 7d534443-eabd-4a56-a96b-57d944c57929
5    | vm-5  | BUILDING | 6baa17b2-59a3-4b4c-b90a-3210bb4449c2
```

The second thing we notice is that we have 5 VMs of the same type, and each of
them have a generated name. That's because we used `vm launch` with a number
instead of a name.

We can start all of the VMs using `vm start all`:

```text
minimega$ vm start all
minimega$ .columns id,name,state,uuid vm info
id   | name  | state   | uuid
1    | vm-1  | RUNNING | a144622f-f0e9-4f28-aaa9-5918e4083e4e
2    | vm-2  | RUNNING | f6a03b73-40ca-4d7d-ae5e-8e07bb0ef9d4
3    | vm-3  | RUNNING | f33fe9c5-2333-47a7-81b8-6ed6ab7beca6
4    | vm-4  | RUNNING | 7d534443-eabd-4a56-a96b-57d944c57929
5    | vm-5  | RUNNING | 6baa17b2-59a3-4b4c-b90a-3210bb4449c2
```

And off we go!

<a id="TOC_4."></a>

## Virtual Machine Networking

minimega uses 802.1q VLAN tagging with openvswitch to support arbitrary
topologies of networks across all nodes. This is accomplished in minimega by
assigning one or more VLAN tags to the virtual machine description.

<a id="TOC_4.1."></a>

### Simple Networking Between VMs

Say we want to network two virtual machines together on a private lan. We
can do this by simply specifying a network name; minimega will select
an un-used VLAN (for example, VLAN 101) and use that for any VMs on
the network.

```text
minimega$ vm config memory 2048
minimega$ vm config disk /tmp/foo.qcow2
minimega$ vm config net experiment
minimega$ vm launch kvm 2
```

This will launch two VMs with a single ethernet device on a virtual
network called `experiment`. If, for example, one of the VMs is running a
DHCP server, the others will be able to obtain a lease from that VM. When
VMs are created, MAC addresses are assigned randomly (with a few exclusions):

```text
minimega$ .columns id,mac vm info
id   | mac
0    | [00:81:ac:7a:54:e1]
1    | [00:a2:12:3f:4f:55]
```

If you want a VM to have more than one interface, simply supply additional VLAN
tags with the `vm config net` command, separated by spaces:

```text
minimega$ vm config net net1 net2 net3
minimega$ vm launch kvm many-interfaces
minimega$ .columns name,mac,VLAN .filter name=many-interfaces vm info
name            | mac                                                     | VLAN
many-interfaces | [00:db:30:d0:b0:a3 00:2a:53:1d:28:08 00:0a:8d:70:8c:f2] | [net1 (102), net2 (103), net3 (104)]
```

Note that minimega has selected VLANs 102, 103, and 104 for the new
networks, since 101 was already taken by the `experiment` network.

<a id="TOC_4.1.1."></a>

#### Explicitly specifying a VLAN

In some situations, you may want a VM to be connected to a specific VLAN
rather than one minimega selects. For instance, this can be very useful
when testing "hardware in the loop": by configuring a piece of real,
physical hardware to communicate on e.g. VLAN 500, any VMs configured
on VLAN 500 will be able to communicate with the device.

To specify a VLAN explicitly, simply give a number between 1 and 4096
instead of a network name:

```text
minimega$ vm config net 500
```

<a id="TOC_4.2."></a>

### Host Taps

minimega's `tap` command allows creating local interfaces on particular VLANs
to allow 'tapping' into a guest network.

For example, say you have a VM running on a network called `experiment`,
it has an IP already, and you wish to be able to connect to it. Use the
`tap` command to create a new interface on the same virtual network,
and assign it a static IP that can reach that VM:

```text
minimega$ .columns name,ip,VLAN vm info
name | ip           | VLAN
foo  | [10.0.0.234] | [experiment (101)]
minimega$ tap create experiment ip 10.0.0.1/24
mega_tap2
```

`tap` returns the name of the interface it created. At this point, we should be
able to ping the VM:

```text
$ ping -c 1 10.0.0.234
PING 10.0.0.234 (10.0.0.234) 56(84) bytes of data.
64 bytes from 10.0.0.234: icmp_req=1 ttl=64 time=0.888 ms

--- 10.0.0.234 ping statistics ---
1 packets transmitted, 1 received, 0% packet loss, time 0ms
rtt min/avg/max/mdev = 0.888/0.888/0.888/0.000 ms
```

You can obtain information about host taps by invoking `tap` with no arguments:

```text
minimega$ tap
bridge      | tap       | VLAN              | option
mega_bridge | mega_tap2 | experiment (101)  | 10.0.0.1/24
```

Additionally, you can start a host tap using DHCP, assuming a DHCP server
exists on that VLAN already:

```text
minimega$ tap create experiment dhcp
mega_tap3
```

Finally, you can delete host taps using the `delete` keyword with the tap name:

```text
minimega$ tap delete mega_tap3
```

<a id="TOC_4.3."></a>

### DNS and DHCP

minimega supports running `dnsmasq`, a tool to serve DHCP and DNS on a host tap
connected to a VLAN. This allows you to use the host node to run DHCP and DNS
to VMs.

For example, to launch a VM that is configured to obtain an IP using DHCP,
assign the VM a network interface on a VLAN, and a host tap on the same VLAN:

```text
minimega$ vm config memory 2048
minimega$ vm config disk /tmp/foo.qcow2
minimega$ vm config net experiment
minimega$ tap create experiment ip 10.0.0.1/24
mega_tap0
```

Before launching the VM, start a dnsmasq instance attached to the IP of the
host tap, as well as a range of IPs to serve to any clients:

```text
minimega$ dnsmasq start 10.0.0.1 10.0.0.2 10.0.0.254
```

You can obtain information about running dnsmasq instances by invoking
`dnsmasq` with no arguments:

```text
minimega$ dnsmasq
ID   | Listening Address | Min      | Max        | Path                            | PID
0    | 10.0.0.1          | 10.0.0.2 | 10.0.0.254 | /tmp/minimega/dnsmasq_460796406 | 47997
```

Finally, we can boot a VM:

```text
minimega$ vm launch kvm foo
minimega$ vm start foo
minimega$ .columns name,ip .filter name=foo vm info
name | ip
foo  | [10.0.0.6]
```

Optionally, you can specify a configuration file for dnsmasq to use. See the
dnsmasq documentation on configuration files.

```text
minimega$ dnsmasq start 10.0.0.1 10.0.0.2 10.0.0.254 /path/to/myconfig.conf
```

Finally, you can kill dnsmasq instances by passing the kill keyword and the id
of the dnsmasq instance (or `all` for all instances)

```text
minimega$ dnsmasq kill 0
```

<a id="TOC_4.4."></a>

### Routing & advanced networks

[minirouter](router.md) provides more advanced routing, DHCP,
and DNS functionality by booting a virtual machine which can then act
as a router. It is controlled entirely by commands within minimega and
is the preferred way to build non-trivial network environments.

<a id="TOC_5."></a>

## Scripting

<a id="TOC_5.1."></a>

### Command files

Command files are simply text files containing a list of minimega commands to
run. They can either be written by hand or created using the `write` command,
which creates a file containing minimega's command history. So, for example,
one could set up a VM, launch it, and start it, then save the sequence of
commands for later use:

```text
minimega$ vm config disk foo.img
minimega$ vm config net foo-net
minimega$ vm launch kvm foo-vm
minimega$ vm start foo-vm
minimega$ write launch-foo.mm
```

This will write out a file called `launch-foo.mm`, which looks like this:

```text
vm config disk foo.img
vm config net foo-net
vm launch kvm foo-vm
vm start foo-vm
```

This script can then be executed by minimega using the `read` command:

```text
minimega$ read launch-foo.mm
```

<a id="TOC_5.2."></a>

### Shell scripts

If simple command files aren't sufficient--if, for example, a `for` loop is
needed--minimega commands can easily be executed from a shell script.

As mentioned earlier, you can script a local minimega instance using the `e`
flag:

```text
$ sudo bin/minimega -nostdin &
$ sudo bin/minimega -e host name
foo
$
```

Using `e` will connect to the local minimega instance's command port in the
base directory, issue the command, and print any results/errors.

This enables extending the minimega API to external controls, such as a bash
script:

```text
!/bin/bash

# path to disk images
IMAGES="/tmp/images"

# pointer to invoke a running minimega with the -e flag
MM="/usr/local/bin/minimega -e"

# launch VMs, all with 512MB of RAM and using one of each
# disk images in a directory
$MM vm config memory 512

for i in `ls $IMAGES`
do
    $MM vm config disk $IMAGES/$i
    $MM vm launch kvm vm-$i
done

$MM vm start all
```

<a id="TOC_6."></a>

## Web Interface

minimega includes a standalone webserver called `miniweb` that users can use to
view VM state and connect to running VMs. See the
[miniweb](miniweb.md) article for more information.

<a id="TOC_7."></a>

## Multi-node Usage

minimega is designed to scale by running instances on individual nodes that
communicate over a message passing protocol, meshage. The goal is to make
minimega use the same command set on any number of participating nodes by
starting commands with a designation of which nodes (one, some, or all) should
execute the command.

<a id="TOC_7.1."></a>

### Meshage

Meshage is a mesh-based message passing and connectivity protocol designed to
support arbitrary connections of nodes, auto-discovery, resiliency, and
fully-distributed operation. Meshage operates over TCP/IP on a single port
during operation, and optionally uses UDP broadcast for auto-discovery. The
operational goal of meshage is to support running a cluster of minimega
instances that significantly oversubscribe resources. In such an environment,
participating nodes can regularly fail, leave the network, and later rejoin.
Meshage is also designed to support multiple sessions running on the same
network simultaneously via contexts that partitions meshage networks.

<a id="TOC_7.1.1."></a>

#### Node connections

minimega connects to other minimega instances (which are communicated to via
the `mesh send` command) using the meshage package. When a minimega instance
connects to another instance (either through auto-discovery or the `mesh dial`
command), a simple handshake occurs to verify connection prerequisites and to
check the connection context. If using auto-discovery and the contexts are not
the same, the connection is dropped. If using `mesh dial`, contexts are
ignored. This allows two minimega networks to be forcibly joined.

Two connected nodes have three TCP connections, called links: a control link,
a bulk link, and a log link. The control link carries the mesh state,
commands, and small responses. The bulk link carries files, VM launches, and
large responses. The log link carries the log lines that a node sends with
`-headnode` or `log mesh`. When the bulk or log link is down, its messages use
the control link. A link can send up to 64 messages before it gets their
acknowledgments. A link closes when a message has no acknowledgment and the
link received nothing for two MSA periods (`-msa`). The default is 20 seconds.
When two nodes use different MSA periods, their links use the longer period.
All nodes in a mesh must use the same version of the meshage handshake. A node
with an older version cannot connect.

<a id="TOC_7.1.2."></a>

#### Auto-discovery

minimega instances can auto-discover other instances on a network using the
auto-discovery model provided by meshage. This is enabled by using the
`-degree` flag at startup or the `mesh degree` command at runtime. These
commands set the minimum mesh degree to attempt to maintain. If non-zero,
meshage will broadcast over UDP solicitations for other nodes to attempt a
connection to the soliciting node. Other listening nodes, even if they already
have enough connections, will attempt to initiate a new connection as described
above. When a node meets its degree requirements, it simply stops broadcasting
solicitations. To reduce broadcast traffic, nodes uses an exponential backoff
function to throttle the rate of solicitation broadcasts. When the number of
connections to a given node decreases below the specified degree, the node will
resume soliciting connections.

Because nodes that are solicited will attempt to make connections regardless of
how many connections they have, it is possible for nodes to have more
connections than specified using the degree field.

<a id="TOC_7.1.3."></a>

#### Message Delivery

Messages that are sent to other nodes are routed through connections on the
mesh to the recipients. Routing messages to other nodes over meshage
connections instead of directly to the recipient node can, in some
circumstances, reduce load on individual nodes (via distributed rebroadcasting
of messages), and allows for messages to be sent over special connections such
as SSH tunnels.

Messages can be sent to all nodes as a broadcast message using `mesh send all`,
or to a subset of nodes using `mesh send <nodes>`. Messages are always sent
along the shortest route. Messages timeout after 10 seconds by default. The
user can adjust this timeout using the `mesh timeout` parameter.
