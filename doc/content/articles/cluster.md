---
description: Prepare the hosts of a cluster, carry experiment VLANs between them, start the minimega mesh, and check that every host joins it.
---

# Cluster setup

A single host runs out of memory and cores long before a realistic experiment runs out of VMs. minimega scales through a mesh of instances, one on each host. A namespace can then place VMs across every host, and you keep typing at one prompt.

Before you start, [install](installing.md) minimega on every host and learn how to [run it](running.md) on one. [Host networking](networking.md) explains VLANs, trunks, and tunnels. [Namespaces](namespaces.md) explains how a namespace decides where a VM runs.

## How a cluster works

Every minimega instance is a node in a mesh built by meshage, minimega's message-passing layer. Nodes find each other by UDP broadcast and hold TCP connections to a few peers. They route messages to any node through the mesh, so no host needs a connection to every other host. There is no server, and any node can send a command to any other node. The "head node" is the host that you type on and, usually, the host that holds the images. These flags define a mesh:

| Flag | Meaning |
|---|---|
| `-context` | A label. Only nodes with the same context connect to each other during discovery, so several clusters can share a network. |
| `-degree` | How many peers a node tries to keep. `0`, the default, disables discovery. `3` or `4` is enough for a cluster of any size. |
| `-port` | The TCP port for peer connections and the UDP port for discovery. The default is `9000`. |
| `-broadcast` | The discovery address. The default is `255.255.255.255`. |
| `-msa` | The period in seconds of the mesh state announcements that detect lost peers. The default is `10`. |

Do not confuse a context with a namespace. minimega fixes the context at start-up, and the context decides which hosts form one mesh. You create namespaces at runtime inside that mesh, and a namespace decides which hosts of the mesh an experiment uses.

```mermaid
flowchart LR
    you["you"] --> n1
    subgraph mesh["mesh, context lab"]
        n1["node1 (head)"] --- n2["node2"]
        n1 --- n3["node3"]
        n2 --- n4["node4"]
        n3 --- n4
        n2 --- n3
    end
    n1 -. "VLAN trunk or tunnel" .- sw["experiment switch"]
    n2 -.- sw
    n3 -.- sw
    n4 -.- sw
```

## Preparing the hosts

On every host, install the same version of minimega with the same external tools (QEMU, Open vSwitch, dnsmasq). A difference in versions shows up as unknown commands or missing fields.

Every host needs a hostname that is unique in the cluster and that every other host can resolve, because minimega identifies nodes and connects to them by hostname. Use a common prefix and a number (`node1`, `node2`, ...), because every command that takes hosts accepts ranges such as `node[1-10]` and `node[1-3],node7`. If you have no DNS, put every host in `/etc/hosts` on every host:

```bash
for i in $(seq 1 10); do echo "192.168.1.$((100 + i)) node$i"; done | sudo tee -a /etc/hosts
sudo hostnamectl set-hostname node1      # on each host, its own name
```

Open TCP and UDP port 9000 (or your `-port`) between the hosts. For VXLAN tunnels, also open UDP port 4789, which is the Open vSwitch default. If a host firewall or the network drops UDP broadcast, discovery does not work, and you must join the nodes by hand with `mesh dial`.

!!! warning "The mesh has no authentication"
    A host that can reach the mesh port can join the mesh: `-context` limits only the discovery by broadcast. Any member can run commands on every other member with `mesh send`, so keep the mesh on an isolated management network (see [Security considerations](security.md#the-mesh)).

For `deploy`, you also need SSH without a password from the head node to every other host, as a user that can run minimega. We recommend an SSH key:

```bash
ssh-keygen -t ed25519
for i in $(seq 2 10); do ssh-copy-id admin@node$i; done
```

The user does not have to be root. For another account, add `sudo` to `deploy launch`, and let that account run `sudo` without a password prompt.

## Carrying experiment traffic between hosts

If a VM on `node1` and a VM on `node2` both name the VLAN `dmz`, they get the same tag, because the mesh shares alias assignments across hosts. For the VMs to exchange frames, you must also connect the bridge of each host to the other bridges. The two options are the same as on one host.

### A trunked NIC

The normal cluster design has two networks: a management network, and an experiment network with one dedicated NIC on each host. Each of those NICs connects to a switch whose ports accept 802.1q tags. Add that NIC to the bridge on each host:

```minimega
mesh send all bridge trunk mega_bridge eth1
bridge trunk mega_bridge eth1
```

A trunk that you set this way lasts until minimega exits. To keep the trunk, put the command in the file that you `read` at startup (see [Running minimega](running.md)), or make the port a permanent part of a bridge that exists before minimega starts.

If a host has only one NIC, the same interface must carry the management traffic and the trunk, and the bridge, not the NIC, must hold the address of the host. Define the bridge with the network configuration of your distribution (netplan or NetworkManager), so that the bridge comes up at boot and is `preexisting` at minimega start.

!!! warning
    Move the address from the console, because the host drops off the network while the address moves.

minimega adopts an existing `mega_bridge` and never deletes it. If minimega created the bridge and `bridge trunk` added your only NIC, `nuke` destroys the bridge together with your connectivity.

### Tunnels

If routers separate the hosts, the hosts sit inside the VLAN of a cloud provider, or the switch cannot trunk, connect the bridges over IP instead:

```minimega
bridge tunnel vxlan mega_bridge 192.168.1.102
```

Run that command on each host, toward each other host. With three or more hosts, these tunnels make a loop, so first run `bridge config mega_bridge rstp_enable=true` on each host. Or let a namespace build the full mesh of tunnels between its hosts with one command, which also enables RSTP:

```minimega
ns bridge mega_bridge vxlan
```

!!! warning
    When you clear the namespace, minimega runs `bridge destroy` for that bridge on each host of the namespace. That command removes all taps, trunks, and tunnels on the bridge, also those of other experiments. If other experiments use `mega_bridge`, give this experiment its own bridge.

Tunnels reduce the MTU. Allow for the encapsulation on the physical path, or lower the MTU in the guests.

## Starting the mesh

Whichever way you start the instances, they all need the same `-context` and `-port`, a `-degree` above zero, and a `-broadcast` address that reaches the others.

### As a service

The packages install a systemd unit that reads `/etc/minimega/minimega.conf`. In that file, the mesh flags below have an `MM_` variable (see [Running minimega](running.md)). On each host, set the mesh values and restart the service:

```text
MM_CONTEXT="lab"
MM_DEGREE=3
MM_PORT=9000
MM_BROADCAST="255.255.255.255"
MM_MSA=10
```

The instances discover each other as they come up, so you do not need to run anything on the head node first. Because the file is per host, you must make `MM_CONTEXT` and `MM_PORT` identical everywhere. Flags such as `-headnode` and `-hashfiles` have no `MM_` variable, so override the systemd unit to set them. `MM_APPEND` exists only in the Docker image.

### With deploy

If you start minimega by hand on the head node, `deploy` copies that binary to the other hosts with `scp` and starts it there with `ssh`:

```minimega
deploy launch node[2-10]
deploy launch node[2-10] admin sudo
```

The first form logs in as the user that runs minimega. The second form logs in as `admin` and prefixes the remote command with `sudo`.

The remote instances get the flags that the head node started with. `deploy` leaves out the flags that make minimega print and exit or act as a client: `-suggest`, `-completion`, `-e`, `-version`, `-attach`, `-pipe`, and `-cli`. The remote instances also get `-nostdin=true`, so that they can run in the background, and `-headnode=<this host>`, so that they send their logs here. When the head node ran with `-hashfiles`, they also fetch files from here.

To change the flags that they get, set `deploy flags` before you launch. `deploy stdout` and `deploy stderr` redirect the output of the remote process, which otherwise goes to `/dev/null`:

```minimega
deploy flags -context=lab -degree=3 -level=info -logfile=/var/log/minimega.log
deploy stdout /var/log/minimega.out
deploy stderr /var/log/minimega.err
```

minimega expands variables in these three values on the head node. To expand one on each node instead, put `.preprocess false` before the command. The nodes run the text with `sh`, where a `bash` variable such as `$HOSTNAME` can be empty.

`deploy flags` rejects a flag that minimega does not have, unless the text contains a shell character such as `>` or `;`.

If you launch with `sudo` and set `deploy stdout` or `deploy stderr`, root opens those files, so the sudo rule on each node must allow `nohup sh`.

!!! warning
    With `sudo`, put the output files in a directory that only root can write to. Elsewhere, a local user can make root overwrite a file through a symlink.

`deploy launch` fails for a node when the binary cannot run there, when `sudo` asks for a password, when an output file cannot be opened, or when the node does not answer for 30 to 45 seconds. It does not notice a minimega that exits later.

See [`deploy`](../reference/minimega.md#deploy) for the other forms.

Start the head node itself with the mesh flags, and attach to it with `minimega -attach`. A typical start is `minimega -nostdin -context lab -degree 3` plus any other flags that you need.

### In Docker

Each host runs the container from [Running in Docker](docker.md). Set the mesh values in the environment of the container, or in the file that is bound to `/etc/default/minimega`. The variables are `MM_CONTEXT`, `MM_DEGREE`, `MM_PORT`, `MM_BROADCAST`, and `MM_APPEND` for anything else, for example `MM_APPEND="-headnode=node1 -hashfiles"`.

For discovery to work, the container must use the network of the host (`--network host`), because published ports do not carry the discovery broadcasts between hosts. Without the host network, connect the nodes with `mesh dial`. The start script can add a physical NIC to the bridge for you with `OVS_HOST_IFACE=mega_bridge:eth1`, in place of `bridge trunk`. See `docker/README.md` in the source tree for the full variable list.

## Checking the mesh

Give discovery a few seconds, then ask any node:

```minimega
minimega$ mesh status
host  | size | degree | peers | context | port
node1 | 10   | 3      | 4     | lab     | 9000
minimega$ mesh list
node1
 |--node2
 |--node5
 |--node8
 |--node9
node2
 |--node1
 |--node3
 |--node7
...
```

`size` is the number of nodes in the mesh, and it is the number to watch. If it equals your host count, every host is in the mesh. `peers` is the connection count of this node, which can exceed `degree` because nodes accept connections from any node that asks.

The other [`mesh` commands](../reference/minimega.md#mesh-commands) are for running the mesh:

| Command | Use |
|---|---|
| `mesh list all`, `mesh list peers` | Print only the hostnames, with or without the local one. |
| `mesh dot <file>` | Write the topology as a Graphviz file. |
| `mesh degree [n]` | Read or change the degree at runtime. |
| `mesh dial <host>` | Connect to a node directly, to join hosts that cannot hear each other's broadcasts. A dialed connection ignores contexts, so `mesh dial` can also splice two meshes together. |
| `mesh hangup <host>` | Drop a connection. |
| `mesh timeout [seconds]` | Set how long a command waits for the next response from a node. `0`, the default, sets no limit. |
| `mesh send <hosts> <command>` | Run a command on other nodes and print their responses here. |

Even with no timeout, a command stops waiting for a node that leaves the mesh for one minute (or five times `-msa`, if that is longer), and reports `left the mesh before it answered` for that node. If minimega restarts on the node and rejoins the mesh sooner, only a `mesh timeout` ends the wait.

For `mesh send`, the hosts can be a name, a range, a list, or `all` for every node but this one:

```minimega
minimega$ mesh send node[2-4] host
host  | cpus | load           | memused | memtotal | rx  | tx  | vms | vmlimit | androidvms | cpucommit | memcommit | netcommit | uptime   | qemu
node2 | 32   | 0.12 0.10 0.08 | 1204    | 128000   | 0.0 | 0.0 | 3   | -1      | 0          | 6         | 6144      | 3         | 2h14m10s | 8.2.2
node3 | 32   | 0.08 0.07 0.05 | 980     | 128000   | 0.0 | 0.0 | 2   | -1      | 0          | 4         | 4096      | 2         | 2h14m8s  | 8.2.2
node4 | 32   | 0.31 0.28 0.24 | 4410    | 128000   | 0.0 | 0.0 | 9   | -1      | 0          | 18        | 18432     | 9         | 2h13m55s | 8.2.2
minimega$ mesh send all vm info
```

minimega refuses commands that only make sense locally, such as `read` and another `mesh send`. You rarely need `mesh send` for experiment work, because namespaces send commands to all hosts for you. Use it for host administration, for example to run `host` on every node or to fix the bridge of one host. [`host qemu`](../reference/minimega.md#host) prints only the value of the last column, the QEMU version that `kvm -version` reports on each host.

## Using the cluster

Everything else about a cluster is a namespace. The default namespace contains only the local host, so VMs that you launch there stay on that host. A new namespace contains every host in the mesh except the one that you created it on, normally the head node, which you want to keep free. `ns hosts` shows the hosts, and `ns add-hosts` and `ns del-hosts` adjust the list.

Within a namespace, `vm launch` places each VM on the least loaded host, and `vm info` and every other VM command address VMs wherever they are. If placement matters, `vm config schedule`, `coschedule`, and `colocate` steer it. [Namespaces](namespaces.md) covers all of it.

Images must be where the VMs are. minimega looks up any path that is relative or prefixed with `file:` in the iomeshage files directory. A host that does not have the file fetches it from a host that does, before it launches the VM. If every node also runs with `-hashfiles`, `-headnode` makes every node ask the head node first.

[File management](file.md) explains the transfer layer. Files that a VM produces on a remote host, such as PCAPs from [capture](capture.md), come back the same way. Host taps, bridges, and captures on bridges are per host.

## When hosts do not join

Compare `mesh status` on the missing host and on a good host. `context` and `port` must match exactly. If they match, the host is not hearing broadcasts. Possible causes are a different subnet, a filtered UDP port, or a `-broadcast` address that points elsewhere. Run `mesh dial <host>` from a member, and the host joins the mesh.

If `mesh dial` fails, check name resolution and the TCP port. If a node is in the mesh but never receives VMs, the node is not in the namespace (see `ns hosts`).

Two hosts with the same hostname behave as one node, so fix the names. If the `mesh status` of one host shows a `size` of 1 while every other host shows 10, that instance probably started with a different context. Fix the context and restart it. An instance that started before its network was up keeps broadcasting, and joins within about 2 minutes of the network coming up.

## See also

- [Running minimega](running.md): flags, `MM_*` variables and the systemd unit.
- [Running in Docker](docker.md): the container's configuration.
- [Namespaces](namespaces.md): placing VMs across the hosts.
- [File management](file.md): moving images and results between hosts.
- [Host networking](networking.md): trunks and tunnels.
- References:
    - [`mesh status`](../reference/minimega.md#mesh-status)
    - [`mesh send`](../reference/minimega.md#mesh-send)
    - [`mesh dial`](../reference/minimega.md#mesh-dial)
    - [`deploy`](../reference/minimega.md#deploy)
    - [`ns`](../reference/minimega.md#ns)
