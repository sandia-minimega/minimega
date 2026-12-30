---
description: Capture experiment traffic as PCAP or netflow, mirror it to a monitor VM, and build a Zeek sensor that analyzes the mirrored traffic.
status: new
---

# Network capture

minimega has several built-in ways to observe the traffic of an experiment. You can write PCAP from a VM interface, a whole bridge, or a whole namespace, and record netflow from a bridge to a file or a collector. You can also mirror the traffic of a VM into a monitor VM that runs its own analysis tools, for example a Zeek sensor.

## Choosing a method

| You want | Use |
|---|---|
| Every packet that one VM interface sends and receives, as PCAP | `capture pcap vm` |
| Everything on a bridge, as PCAP | `capture pcap bridge` |
| The traffic of a whole namespace, from every host, in one PCAP file | `capture pcap namespace` |
| Who talked to whom and how much, compactly | `capture netflow` |
| A VM of your own to run tcpdump, Zeek, Suricata or Snort on live traffic | `tap mirror` |
| Logs and files produced inside a guest | [cc](cc.md) |

Open vSwitch takes PCAP and netflow on the host, so the guests cannot tell that they are watched. A mirror delivers the same frames to another VM. Use a mirror in these cases:

- The analysis tool is easier to run in a guest than on the host.
- The monitor VM must be part of the saved experiment.
- You want the analysis to run in real time.
- The traffic volume is more than you want to write to the disk of the host.

## PCAP

`capture pcap vm` captures one interface of one VM. By default, `capture pcap bridge` captures everything that crosses a bridge, on every VLAN. A relative file name goes to the iomeshage files directory (`/tmp/minimega/files` by default) on the host that runs the VM or owns the bridge:

```minimega
minimega$ capture pcap vm web 0 web.pcap
minimega$ capture pcap bridge mega_bridge everything.pcap
minimega$ .columns bridge,type,interface,mode,compress,path capture
bridge      | type | interface | mode | compress | path
mega_bridge | pcap | web:0     |      |          | /tmp/minimega/files/web.pcap
mega_bridge | pcap |           |      |          | /tmp/minimega/files/everything.pcap
```

A capture never creates a bridge. If the bridge does not exist, a bridge capture (PCAP or netflow) fails.

Three settings apply to captures that you start afterwards, not to captures that already run. `capture pcap snaplen <bytes>` limits how much of each packet minimega keeps. The default is 1600 bytes, which holds a whole frame at the standard 1500-byte MTU. To keep larger frames whole, set a larger value. `capture pcap filter <bpf>` applies a `pcap-filter` expression, for example `capture pcap filter "tcp port 80"`. `capture pcap format <pcap or pcapng>` sets the file format. The default is `pcap`, the classic format with nanosecond timestamps. A pcapng file also records the interface, its description, the filter, the snaplen, the drop counts, and the known VM addresses. Each command without an argument prints the current value. Until you set a snaplen, that query prints `0`, which means the 1600-byte default.

A VM or bridge capture also takes options, as `key=value` items after the file name. The options override the namespace settings for that one capture:

| Option | Capture | Effect |
|---|---|---|
| `snaplen=<size>` | VM, bridge | Keeps this many bytes of each packet, from 14 to 262144. |
| `filter=<bpf>` | VM, bridge | Applies a BPF filter. Put a filter that contains spaces in quotes, for example `filter="tcp port 80"`. |
| `maxsize=<size>` | VM, bridge | When the file reaches this size, the capture stops as `full`. Give the size in bytes, or with a `K`, `M`, or `G` suffix. |
| `format=<format>` | VM, bridge | Sets the file format, `pcap` or `pcapng`. |
| `ports=<ports>` | Bridge | `all` (the default) mirrors all frames on the bridge. `edge` mirrors only the frames that the bridge receives from the VM, container, and host taps of the active namespace. |
| `vlans=<vlans>` | Bridge | Limits the mirror to these VLANs, as a comma-separated list of aliases or IDs. |
| `vms=<vms>` | Bridge with `ports=edge` | Limits the mirror to the taps of these VMs, as a comma-separated list of names. |
| `direction=<dir>` | VM | `in`, `out`, or `both` (the default). `in` captures the frames that the VM sends. |

```minimega
capture pcap bridge mega_bridge edge.pcap ports=edge
```

With `ports=edge`, a bridge capture records each frame once, where it enters the bridge. It does not record frames from trunks, tunnels, or other ports that minimega did not make.

`capture` lists the VM captures, the bridge captures, and the netflow writers. Between `compress` and `path`, which is always the last column, the list has these columns:

| Column | Content |
|---|---|
| `id` | The ID of the capture. IDs are local to each host. |
| `state` | `running`, `failed`, or `full`. |
| `format`, `snaplen`, `filter` | The settings of a PCAP capture. |
| `packets`, `bytes` | The frames written to the file, and their original length. |
| `kdrops` | The frames that the kernel dropped. |
| `size` | The size of the file, in bytes. |
| `start` | The start time, in UTC. |
| `error` | The reason that the capture failed or is full. |

minimega closes the file of a `failed` or `full` capture, and keeps the capture in the list until you delete it.

Stop captures by what they capture, or by ID:

```minimega
capture pcap delete vm web         # every interface of web
capture pcap delete vm web 0       # just interface 0
capture pcap delete vm all
capture pcap delete bridge mega_bridge
capture pcap delete bridge all
capture pcap delete id 3           # one capture, by its ID in the list
clear capture pcap                 # all pcap captures in the namespace
clear capture                      # all captures of every kind
```

A delete that names a VM, a bridge, or an ID and matches no capture returns an error. `capture pcap delete id` stops only a capture on the host that you are attached to.

If the VM or bridge is on another host, pull the PCAP back to the head node with `file get` (see [File management](file.md)).

!!! note "Changed in 3.4"
    - In 3.4, `clear capture pcap` and `clear capture netflow` stop only the captures of their kind. Before 3.4, each one stopped all captures.
    - In 3.4, a relative file name in `capture pcap bridge` is relative to the files directory. Before 3.4, it was relative to the working directory of minimega.
    - In 3.4, the `capture` list has new columns before `path`, and PCAP files have nanosecond timestamps. Before 3.4, they had microsecond timestamps.

## Netflow

Netflow records flows, not packets: the endpoints, ports, protocol, byte and packet counts, and timing of each conversation. It is far smaller than PCAP and often all you need. minimega attaches a netflow exporter to a bridge and writes the records to a file, to a TCP or UDP collector, or to several at once:

```minimega
minimega$ capture netflow mode ascii            # or raw (binary), the default
minimega$ capture netflow gzip true             # compress file output
minimega$ capture netflow bridge mega_bridge flows.nf
minimega$ capture netflow bridge mega_bridge udp collector.example.org:2055
minimega$ .columns bridge,type,interface,mode,compress,path capture
bridge      | type    | interface | mode  | compress | path
mega_bridge | netflow |           | ascii | true     | /tmp/minimega/files/flows.nf
mega_bridge | netflow |           | ascii | false    | udp:collector.example.org:2055
```

When minimega creates a writer, it reads `mode` and `gzip`, and the listing shows them for each writer. `capture netflow timeout <seconds>` sets the active-flow timeout, 10 seconds by default. After this time, a long conversation is emitted as a record and started afresh. Open vSwitch keeps one netflow object for each bridge, so everything on that bridge shares the timeout. `capture netflow delete bridge <bridge>` or `... bridge all` stops the writers, and `clear capture netflow` stops them all.

!!! warning "The netflow port is open to other hosts"
    The UDP port of a netflow capture listens on every address of the host with no authentication, so any host that reaches it can add records to the capture. Firewall the port if untrusted hosts can reach it. The `targets` column of `ovs-vsctl list NetFlow` shows the port.

Raw files are the compact form. The example above writes gzip-compressed text, which you can read with `zcat flows.nf`. To convert a raw file to text on any machine, use `nfcat`, which ships with minimega. For a raw file that you wrote with `gzip true`, add `-gunzip`:

```bash
nfcat raw.nf > flows.txt
nfcat -gunzip raw.nf.gz > flows.txt
```

## Captures and namespaces

`capture pcap vm` and the `capture pcap` and `capture netflow` settings follow the namespace. They run on every host in the namespace, and `capture` lists the results from all of them. Captures on a bridge (`capture pcap bridge`, `capture netflow bridge ...`, their deletes, and `capture netflow timeout`) act only on the host that you are attached to.

!!! warning
    A bridge carries every namespace that uses it, so a bridge capture on a shared host contains the traffic of other people. When namespaces share hardware, capture from VM interfaces. With `ports=edge`, a bridge capture records only the frames that enter the bridge from the taps of the active namespace. A [namespace capture](#capturing-a-whole-namespace) does this on every host.

## Capturing a whole namespace

`capture pcap namespace <filename> [option]...` captures the frames that enter the bridges of the active namespace from its VM, container, and host taps. It does this on every host of the namespace. Each host sends its frames over the mesh to the node that runs the command. That node merges them in timestamp order into one file, with each frame in the file once. A relative file name goes to the files directory of that node. The command returns the ID of the capture:

```minimega
capture pcap namespace exp1.pcapng format=pcapng
```

A namespace capture also takes `vlans=`, `vms=`, `filter=`, `format=`, and `maxsize=`, and these options:

| Option | Effect |
|---|---|
| `bridges=<bridge>[,...]` | Captures only on these bridges. |
| `snaplen=<size>` | Keeps this many bytes of each frame, from 14 to 65535. |
| `attribute=<mode>` | pcapng only. `port` (the default) gives each frame the interface of its source VM port. `stream` gives one interface for each host and bridge. |
| `names=<bool>` | pcapng only. Writes the VM addresses to the file (default `true`). |
| `window=<duration>` | Sets the reorder window, from `100ms` to `10s` (default `1s`). |

`capture pcap namespace` without arguments lists the captures: one summary row for each capture, then one row for each host and bridge. The states are `starting`, `running`, `stalled`, `stopping`, `stopped`, `failed`, and `full`. The row of a host and bridge is `stalled` when the node receives nothing from it for 10 seconds. When the file reaches `maxsize=`, the capture is `full`. The drop columns count these frames:

| Column | Frames |
|---|---|
| `kdrops` | Dropped by the kernel. |
| `pdrops` | Reserved for an estimate of the drops before the kernel. minimega does not fill this column, so it shows 0. |
| `qdrops` | Dropped in the queue of a host. |
| `lost` | Did not arrive at the node. |
| `late` | Arrived after the reorder window. They are in the file, out of order. |

To stop a capture, give its ID, its file name, or `all`. `clear capture` and `clear capture pcap` also stop the namespace captures:

```minimega
capture pcap delete namespace 3
capture pcap delete namespace all
```

The file keeps the timestamps of each host, so keep the clocks of the hosts synchronized with chrony or PTP. A namespace capture does not record frames from hardware behind trunks. Every mesh node, relays included, must run a minimega that supports namespace captures. If a node does not, minimega refuses the start. See [`capture`](../reference/minimega.md#capture) for the other options and columns.

## Mirroring traffic to a monitor VM

A mirror tells Open vSwitch to copy every frame that enters or leaves one port to another port. Point the mirror at a VM that has tcpdump, Zeek, or an IDS installed. That VM sees the traffic of the VMs that you study without being on their network:

```text
tap mirror <vm> <interface index> <monitor vm> <interface index>
tap mirror <source tap> <destination tap> [bridge]
```

The first form addresses interfaces by VM name and position. The second form addresses them by tap name, as shown in the `tap` column of `vm info` or by `tap`. With this form, a host tap can also be the source or the destination. Both ends must be on the same bridge, so both VMs must be on the same host. A destination can receive only one mirror, but a source can feed several destinations.

```minimega title="mirror.mm"
--8<-- "articles/capture/mirror.mm"
```

[Download this example](capture/mirror.mm){ download="mirror.mm" }

!!! warning "VLAN 0 is a trunk port"
    The example launches the monitor on VLAN `0`, which gives it a port on the bridge with no VLAN tag. A port with no tag is a trunk port, not an isolated one, so put only a monitor that you trust on VLAN `0` (see the warning in [Host networking](networking.md#bridging-vms-onto-a-real-lan)).

The mirror delivers the frames. When `tcpdump -i eth0` runs on the monitor, a ping from `vm-A` to `vm-B` shows up on both sides:

```text
root@vm-A:/# ping -c 3 10.0.0.2
PING 10.0.0.2 (10.0.0.2) 56(84) bytes of data.
64 bytes from 10.0.0.2: icmp_seq=1 ttl=64 time=0.885 ms
64 bytes from 10.0.0.2: icmp_seq=2 ttl=64 time=0.595 ms
64 bytes from 10.0.0.2: icmp_seq=3 ttl=64 time=0.594 ms
```

```text
root@monitor:/# tcpdump -i eth0
listening on eth0, link-type EN10MB (Ethernet), capture size 262144 bytes
23:52:55.738688 IP 10.0.0.1 > 10.0.0.2: ICMP echo request, id 111, seq 1, length 64
23:52:55.739049 IP 10.0.0.2 > 10.0.0.1: ICMP echo reply, id 111, seq 1, length 64
23:52:56.740360 IP 10.0.0.1 > 10.0.0.2: ICMP echo request, id 111, seq 2, length 64
23:52:56.740542 IP 10.0.0.2 > 10.0.0.1: ICMP echo reply, id 111, seq 2, length 64
```

To remove mirrors, use `clear tap mirror <destination tap>`, `clear tap mirror <vm> <index or all>`, or `clear tap mirror` for all of them. `clear tap` removes them together with the host taps.

`vm net connect`, `vm net disconnect`, and `vm net bond` on the source or destination interface delete the mirror, so create it again after `vm net connect`. An interface in a bond cannot have a mirror.

`bridge mirrors` lists the Open vSwitch mirrors on the bridges of the host, and `bridge mirrors <bridge>` lists those of one bridge. Open vSwitch applies at most 32 mirrors on a bridge. Tap mirrors, bridge captures, and namespace captures share that limit, and minimega refuses a new mirror on a bridge that has 32. At startup and in `nuke`, minimega removes the mirrors of a minimega process on the host that no longer runs. With `-recover`, it keeps the tap mirrors of the recovered taps. It cannot check a minimega process in another PID namespace, such as another container, so it keeps the mirrors of that process. See [`bridge`](../reference/minimega.md#bridge).

## A Zeek sensor on the mirror

Replace the plain monitor with a VM that runs [Zeek](https://zeek.org/) on `eth0` and writes its logs to a disk that you can read afterwards. minimega ships `misc/vmbetter_configs/bro.conf`, a [vmbetter](vmbetter.md) configuration from before the project was renamed. It installs the `bro` package, and the `init` in its overlay starts miniccc. If a disk is attached, `init` partitions `/dev/sda`, formats `/dev/sda1`, and mounts it on `/bro`. Then `init` starts `bro -i eth0` there.

To build a current sensor:

1. Copy the configuration.
2. Remove the `bro` package. In `postbuild`, add the package repository of the Zeek project and install `zeek` from it. `debootstrap` cannot install the package, because it is not in the Debian archive.
3. Change the paths and the command in `init` to `zeek`.
4. Launch the sensor in place of the monitor, with a dedicated, non-snapshot disk so that the logs survive the VM:

```minimega
disk create qcow2 zeek.qc2 10G
vm config net 0
vm config kernel zeek.kernel
vm config initrd zeek.initrd
vm config snapshot false
vm config disks zeek.qc2
vm launch kvm monitor
vm start monitor
tap mirror vm-A 0 monitor 0
```

Each sensor needs its own disk image. Without one, the logs stay in memory, and a busy network will exhaust the memory.

!!! warning
    The `init` script of the sensor formats the disk at each boot, so copy the logs before you start the sensor again.

When the experiment ends, mount the image on the host to collect the logs, with the same NBD steps as for any qcow2 (see [Disk images](disk-images.md)):

```bash
sudo modprobe nbd max_part=10
sudo qemu-nbd -c /dev/nbd0 zeek.qc2
sudo mount /dev/nbd0p1 /mnt
sudo cp -a /mnt/. /path/to/results/
sudo umount /mnt
sudo qemu-nbd -d /dev/nbd0
```

Alternatively, omit the disk and pull the logs over [cc](cc.md) while the VM runs.

## See also

- [Host networking](networking.md): taps, bridges and VLANs.
- [Command and Control (cc)](cc.md): running tools inside guests and collecting their output.
- [File management](file.md): getting capture files off remote hosts.
- [Namespaces](namespaces.md): how captures are scoped.
- References:
    - [`capture`](../reference/minimega.md#capture)
    - [`clear capture`](../reference/minimega.md#clear-capture)
    - [`tap`](../reference/minimega.md#tap)
    - [`clear tap`](../reference/minimega.md#clear-tap)
