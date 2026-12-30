# minimega live integration tests

End-to-end tests that run minimega the way it is deployed in practice — from
the published Docker image — boot a real KVM experiment, and drive it over the
command socket the way phēnix does. They answer one question: **does a change
to minimega still run a working experiment?**

Unit tests (`scripts/test.bash`) stay as they are. These tests sit on top and
need a Linux host with KVM. The
[testing article](../../doc/content/articles/testing.md) describes the other
kinds of tests.

## What runs

```mermaid
flowchart LR
  subgraph CI["GitHub Actions"]
    D["Docker workflow<br/>build + push image (master)"] --> L["Live Tests workflow<br/>(live.yml; builds the image on pull requests)"]
  end
  L --> R["tests/live/run.sh"]
  R -->|1. pull or local build| I[("minimega image")]
  R -->|2. build guest in image| G["live.kernel + live.initrd"]
  R -->|3. docker run| C["minimega container<br/>OVS · miniweb · minimega"]
  R -->|4. mm read topology.mm| C
  R -->|5. go test -tags live| T["Go tests (one group)<br/>pkg/miniclient over /tmp/minimega/minimega"]
  T --> C
  C --> V["23 KVM VMs · 5 VLANs"]
```

1. **Image** — on master, CI tests the exact image the Docker workflow just
   pushed (its immutable short-SHA tag). A pull request cannot push, so the
   Live Tests workflow builds the pull request's code from `docker/Dockerfile`
   and tests that image. A pull request that changes only documentation
   starts no live tests, unless it changes an example that they run (see `paths`
   in `.github/workflows/docker.yml`). Run by hand (`gh workflow run live.yml --ref
   <branch>`, also on a fork) the workflow builds the dispatched branch the
   same way; its optional `image` input tests an existing image instead.
2. **Guest image** — `guest.sh` runs the `vmbetter` shipped *in that image*
   (in a privileged container with `debootstrap`) on `image/live.conf`: a
   Debian bookworm kernel plus a busybox initramfs with `bird`, `dnsmasq`, and
   `iptables` for routers, `curl` and `tcpdump` for the documentation scripts,
   and the image's own `miniccc`, `minirouter`, and
   `protonuke` copied into the overlay first. `live.conf` has no parent
   (`default.conf` makes a 360 MB initrd that needs ~3 GB per VM). The boot
   scripts are in `image/overlay/`. The unpacked rootfs is ~100 MiB and an
   initramfs lives in RAM (it may use about half of it), so the guests get
   352–448 MB each: 23 VMs take ~8.9 GB of a standard runner's 16 GB.
   CI caches the guest. The cache key changes each week and when
   `image/`, `guest.sh`, or the non-test source of `vmbetter`, `vmconfig`, or
   `nbd` changes. With a cached guest,
   `guest.sh` replaces `miniccc`, `minirouter`, and `protonuke` in the initrd
   with the ones in the image under test.
3. **Deployment** — the container starts with the flags from
   `docker/README.md` (privileged, `/dev`, `/lib/modules`, `/tmp/minimega`).
4. **Topology** — the group's `topology.mm` is loaded with `mm read`, exercising the CLI
   and script path used by people and FIREWHEEL.
5. **Tests** — the group's Go tests (`//go:build live`) talk to the bind-mounted socket
   with `pkg/miniclient`, the integration path phēnix uses.

In CI, one job builds the image, the guest image, and the test binaries. The
groups then run in parallel jobs, next to a job for the unit and root tests of
the daemons, and a last job merges the [coverage](#coverage).

A group with containers (`vm config filesystem` in its `topology.mm`) runs
them from the same guest image: `run.sh` unpacks `live.initrd` into
`live/rootfs` in the files directory, and `image/overlay/usr/local/sbin/live-container`
is the init program of each container.

## Layout

```
tests/live/
  run.sh        run one group against a Docker image
  guest.sh      build the guest image, or update the agents in it
  stop.sh       check that containers stop with minimega, and launch again after
                a new start (Docker, systemd)
  screenshots.py  make the miniweb screenshots of the documentation
  image/        vmbetter config (live.conf) and overlay for the guest kernel and initramfs
  harness/      package harness: shared helpers (socket client, cc, pipes,
                polling, artifact parsers) and their offline unit tests
  core/         the 23-VM test group: topology.mm, topology_test.go, live_test.go,
                vnc_test.go
  containers/   the container test group (5 containers and 1 KVM VM), same files
  mesh/         two-node mesh group: hostname, setup.sh (peer container),
                topology.mm, mesh_test.go, clusters_test.go (chapter 20 of the course)
  docs/         the examples of the documentation: setup.sh, topology.mm, live_test.go,
                docs_test.go (scripts), fragments_test.go (cc.md and vnc.md)
  images/       the images of the documentation and the examples that need them:
                setup.sh (builds), client.conf, topology.mm, live_test.go, images_test.go
```

Each test group is a sub-folder holding its `topology.mm` and the Go tests
(`//go:build live`) that check it. `run.sh` runs one group, chosen with
`LIVE_GROUP` (default `core`).

## Topology (core group)

```mermaid
flowchart TB
  subgraph A["lan-a · VLAN 1001 · 10.10.1.0/24 (dynamic DHCP)"]
    a1[host-a1]
    a2[host-a2]
    a3[host-a3]
    a4[host-a4]
    a5[host-a5]
    tap[["live-mgmt host tap .250"]]
  end
  subgraph B["lan-b · 10.10.2.0/24 (static DHCP, OSPF transit)"]
    b1[host-b1]
    b2[host-b2]
    b3[host-b3]
    b4[host-b4]
    b5[host-b5]
  end
  subgraph C["lan-c · 10.10.3.0/24"]
    c1[host-c1 web.live]
    c2[host-c2]
    c3[host-c3]
    c4[host-c4]
    c5[host-c5]
  end
  subgraph D["lan-d · 10.10.4.0/24"]
    d1[host-d1 fw.live]
    d2[host-d2]
    d3[host-d3]
    d4[host-d4 no cc]
  end
  subgraph E["lan-e · 10.10.5.0/24 (DHCP relayed to rtr-ab)"]
    e1[host-e1]
  end
  rab{{"rtr-ab<br/>DHCP · DNS · OSPF"}}
  rcd{{"rtr-cd<br/>DHCP · DHCP relay · DNS · OSPF · firewall"}}
  d5[host-d5 dual-homed]
  A --- rab --- B --- rcd
  rcd --- C
  rcd --- D
  rcd --- E
  d5 --- C
  d5 --- D
```

| Group | VMs | What it exercises |
|---|---|---|
| Routers | `rtr-ab`, `rtr-cd` | minirouter: interfaces (with `ip_gre` fallback devices present), DHCP ranges and static leases, DHCP relay, DNS records, custom `dnsmasq` lines, OSPF (bird), `fw` (iptables), `rid`, `schedule` |
| lan-a | `host-a1..a5` | dynamic leases, range launch (`host-a[2-5]`), `serial-ports`, `virtio-ports`, `colocate`, host tap |
| lan-b | `host-b1..b5` | static MACs, `e1000` vs `virtio-net-pci`, `vcpus`/`cores` |
| lan-c | `host-c1..c5` | `disk create`, virtio/IDE disks, cache mode, snapshot isolation, `qemu-append`, `machine q35`, `usb-use-xhci`, `vga cirrus` |
| lan-d | `host-d1..d5` | firewall target, `backchannel false`, dual-homed NICs, fixed `uuid` |
| lan-e | `host-e1` | static lease from rtr-ab relayed by rtr-cd (`router dhcp ... relay`, `netmask`) |

Every VM shares one saved configuration (`vm config save live-base`), launches
through the namespace queue (`ns queueing true` + `vm launch`), and is started
with `vm start all`.

## What is tested

In the core group, `TestLive` runs ordered phases. Each phase names the phases it needs (for
example cc clients, or cc clients and DHCP for networking) and is skipped
unless they passed, so one root cause produces one failure while unrelated
phases (screenshots, QMP, serial, ...) still run.

| Area | Checks |
|---|---|
| Control plane | `version`, `check`, `host`, `namespace`, `ns hosts/queue/queueing`, `vm info` and `vm info summary` (columns, unique IDs, UUIDs, PIDs, taps and MACs, uptime, one value per NIC, `.columns` and `.filter`), `vlans`, `bridge` + OVS port/VLAN tags, `file list`, `-hashfiles` (no hash mid-copy, bounded CPU while copying, appends, renames, new directories), `disk info/snapshot` |
| miniweb | every UI page with and without a namespace prefix and the assets they load, `/vms/info.json` and `/vms/top.json` against `vm info`, `hosts`/`vlans`/`namespaces`/`files` JSON, file download, screenshots (PNG, `size`, `base64`), the noVNC page and its websocket's RFB greeting, `POST /vm/<name>/stop` and `start`, the console left disabled, and unknown and cleared namespaces that stay absent |
| Pipes | `minimega -pipe` (exits 0 with its lines in the pipe, no command socket errors in the minimega log), `pipe` writes, modes and vias, clients attached over the socket (each reads what the others write, not its own lines), `plumb` through a process and its teardown |
| Boot | all 23 VMs `RUNNING`, 22 miniccc clients, `cc_active` true for exactly the VMs in `cc clients`, every expected address learned from tap snooping |
| Command and control | `cc exec` (one, all, tag and column filters), `cc exitcode`, `cc send`/`recv`, `cc background`, `cc process list/kill`, `cc responses`, `cc delete`, `cc clients` against `vm info`, `cc filter` by UUID, hostname, IP, CIDR, MAC, `vm info` column and tag, `cc commands`, `cc prefix`, `cc responses` and `cc delete` by prefix, stderr, a missing command, long output, multi-part `cc send`/`recv` with file modes, tags set in the guest with `miniccc -tag`, `cc tunnel`, `cc rtunnel`, named pipe ordering (`pipe` and `miniccc -pipe` into a VM reader), pipes from a guest (`miniccc -pipe` both ways, `cc exec stdout=<pipe>`) |
| Guest view of config | SMBIOS serial from `qemu-append`, VM UUID, disk sizes per interface, snapshot isolation, Q35 vs i440FX, xHCI, SMP, NIC driver and MAC, dual-homed addressing, router addresses on the right NIC despite GRE fallback devices |
| Networking | DHCP relay (lease, netmask, gateway, DNS, reachability), same-LAN ping, OSPF routes, cross-router ping and traceroute, no-cc host reachable, DNS, custom dnsmasq lines (wildcard `address=`, `cname=`, `clear router dnsmasq`), HTTP to protonuke, firewall drop vs control, host tap (both directions), `tap create`/`tap delete` with addresses and a failing address, QoS delay and loss, `capture pcap`, addresses and OSPF routes of a router that rebooted |
| VM operations | `vm screenshot` (std and cirrus), `vm serial`, `vm qmp` (also before `vm start`), `vm tag` + tag filter, `vm top`, `vm stop/start`, `cc_active` while a client connects, expires on a paused VM, reconnects, and disconnects at `vm kill`, `vm net disconnect/connect`, `vm hotplug add/remove`, `vm save`, VM names that `vm launch` accepts or rejects, `vm kill` + `vm flush` + `vm config clone` + queued relaunch |
| Tools | `passwordify` on the guest initrd: a VM booted from it accepts the new root password and has the installed keys |
| VNC | the RFB handshake and a frame through miniweb and the VNC shim, `vnc record fb` decoded, keys typed on the `host-d3` console with QEMU extended key events, `vnc record kb` + `vnc play`, paste as keys, `vnc type`, `vnc inject` (key and `LoadFile`, with and without a playback), `vm kill` while recording and playing (entries stop, files close) |
| File transfer | a second minimega node in its own network namespace joins the mesh: `vm launch` pulls the guest kernel and initrd over iomeshage, `mesh send <peer> file get` of a file that fits once but not twice arrives intact, and one larger than the disk fails with a no space error and leaves nothing behind |
| Teardown | `clear namespace` removes VMs, QEMU processes, and OVS ports; miniweb does not recreate the cleared namespace; the default namespace stays listed after `clear namespace minimega` |

Out of scope: Android, bare-metal VMs, and meshes of more than two nodes (the
[mesh group](#mesh-group) and the file transfer phase use two).

## Docs group

`LIVE_GROUP=docs` runs the examples of the documentation as a reader does. A
command that returns an error fails the test, and so does output or an effect
that differs from what the example shows.

| Phase | Examples |
|---|---|
| `CCFragments` | the examples of [`cc.md`](../../doc/content/articles/cc.md) |
| `VNCFragments` | the examples of [`vnc.md`](../../doc/content/articles/vnc.md) |
| `DocsScripts` | the scripts of chapters 2 to 9, 11 to 16, 19, and 21 of the training course, and three user guide examples (`networking/nat.mm`, `quickstart/quickstart.mm`, and `capture/mirror.mm`) |

The [images group](#images-group) runs Chapter 17, and the
[mesh group](#mesh-group) runs Chapter 20. No group runs Chapter 18, which
needs the Android SDK and emulator
([#1723](https://github.com/sandia-minimega/minimega/issues/1723)), or the
guides for [Windows guests](../../doc/content/articles/windows.md) and
[install media](../../doc/content/articles/newvm.md), where the reader installs
the system by hand.

`setup.sh` installs `curl` and `swtpm` in the minimega container, and loads the
`9p` and `9pnet_fd` kernel modules on the test host for `cc mount`. On a kernel
without them, `cc/mounts.mm` fails.

### Examples that need an experiment

The examples of `cc.md` and `vnc.md` launch no VMs. `topology.mm` launches the
VMs that they name: `desktop`, `kiosk`, `client0`, `server`, `webserver`, and
`workstation`. The test runs the commands of an example one at a time in the
namespace `live`, as a reader types them. It runs a command that only shows
state, such as `cc responses`, again until the clients have answered. It checks
the effect of the other commands in the guest, on the host, or in the files that
they write. A new `.mm` file in `articles/cc` or `articles/vnc` needs an entry in
`fragments_test.go`, or its phase fails.

- Each example of `cc.md` starts with no commands and no responses, because the
  examples name command IDs.
- The examples of `vnc.md` depend on each other, so the first failure ends the
  phase.
- The guest image has no `sshd` or `cmd.exe`, so the test sends the VMs a shell
  script with each name.
- The test has its own `setup.bash` and `collect.bash`, and fails if `cc.md`
  shows a different script.

### Example scripts

The `DocsScripts` phase runs each script as written: a `.mm` file with `read`,
and `21-automation.py` with `python3` and the Python bindings of the image, in
the minimega container.

The chapter scripts use the namespaces `sandwich` and `sandwich2`, and each
guide example gets a namespace of its own. The phase clears those namespaces
when a script ends. It saves what each script printed as `docs-<script>.txt` in
the artifacts. It has a budget of 30 minutes, and a script that starts after
the budget fails at once.

The scripts name the images of the course, so the phase puts the live guest
image in the files directory as `miniccc.kernel`, `miniccc.initrd`,
`minirouter.kernel`, and `minirouter.initrd`. The scripts set no kernel
arguments, so `minirouter.initrd` is `live.initrd` plus one file,
`/etc/live.role`, that gives the guest the router role
(`harness.InitrdWithFile`). The guest image has `curl`, `tcpdump` with its
user, and `/etc/motd` only for these scripts. For the same reason, a guest
with the router role listens on TCP port 22, as the SSH server of the
minirouter image does, and the image has the index of the built-in kernel
modules, without which the `modprobe tpm_tis` of Chapter 19 fails.

In CI, this group and the [images group](#images-group) run on `master` and on
manual runs. They also run on a pull request that is not a draft and changes a
documentation script, `vmbetter` or its configs, or the live tests (`PATHS` in
`live.yml`). When such a pull request leaves draft, the Docker workflow runs
again with the two groups.

The scripts name `/tmp/minimega` and start KVM guests with the default CPU, so
the group skips the examples when `LIVE_MM_BASE` names a different directory,
or when `LIVE_QEMU` or `LIVE_CPU` is set. To run them anyway, set
`LIVE_DOCS_DIR` to the path of `doc/content`. A guest image from
`LIVE_GUEST_DIR` must come from the current `image/live.conf` and overlay, or
the scripts fail.

The unit tests of `cmd/minimega` (`docs_examples_test.go`) compile every
example script and every command in a `minimega` code block, and they need no
deployment.

### Screenshots of miniweb

On request, the docs group also makes the miniweb screenshots of the
documentation: `mw_*.png` in `doc/content/articles/miniweb/`, and `05-*.png` in
`doc/content/training/miniclass/images/`. Set the `screenshots` input of the
workflow, or `LIVE_SCREENSHOTS=1` for `run.sh`:

```bash
gh workflow run live.yml --ref <branch> -f screenshots=true

# only the screenshots, on a Linux host with python3 and Chrome or Chromium
sudo LIVE_PULL=0 LIVE_GROUP=docs LIVE_SCREENSHOTS=1 \
  LIVE_TEST_ARGS='-test.run TestLive/DocsScripts/05-miniweb$' \
  tests/live/run.sh minimega:dev
```

When the script of chapter 5 ends, `screenshots.py` opens each page in a
headless Chrome or Chromium. If a page shows an error or no data, the
`05-miniweb` test fails, and `error.png` shows the page.

The images are in the `screenshots` directory of the artifacts, with the names
that the documentation uses. No test compares them with the images in the
repository, so review them before you commit them.

The `/console` page needs miniweb with `-console`, which gives a minimega prompt
with no password to everyone who can reach the port. `run.sh` sets this option
only for the screenshots, and then opens port 9001 only on the loopback address
of the host. Still, make the screenshots on a CI runner or a test host, and do
not browse the web on that host during the run.

## Images group

`LIVE_GROUP=images` builds the images of the documentation and runs the
examples that need them, so it also tests `vmbetter` and the configurations in
`misc/vmbetter_configs`. The [docs group](#docs-group) uses the live guest in
place of those images.

`setup.sh` does the builds of
[chapter 2](../../doc/content/training/miniclass/02-images.md),
[chapter 17](../../doc/content/training/miniclass/17-containers.md), and
[the vmbetter article](../../doc/content/articles/vmbetter.md) in one
privileged container of the image under test, with its `vmbetter`, `miniccc`,
and `minirouter`:

| Build | Result in the files directory |
|---|---|
| `vmbetter.bash miniccc` | `miniccc.kernel`, `miniccc.initrd` |
| `vmbetter.bash minirouter` | `minirouter.kernel`, `minirouter.initrd` |
| `vmbetter.bash minicccfs` | `minicccfs.tar.gz`, which the group unpacks with the `tar:` prefix |
| `vmbetter.bash minirouterfs` | `minirouterfs`, with the link `/root/uminirouterfs` that the router guide names |
| `vmbetter -disk client.conf` | `client.qc2`, also as `server.qc2` and `router.qc2` |

`client.conf` is a child of `miniccc.conf` that adds an init system and a
systemd unit for miniccc. The router scripts name the busybox filesystem of
`misc/uminirouter`; the group uses the Debian-based one, which the guide gives
as the alternative. The build logs are in `logs/images` of the artifacts, and a
build that fails stops the run.

The first two phases check the images. Each later phase runs one example as
written and clears its namespace at the end:

| Phase | Checks |
|---|---|
| `DiskImage` | the VM of `topology.mm` boots from the disk image: the kernel finds the root filesystem by its UUID, and miniccc connects |
| `ContainerFilesystem` | `vm config filesystem tar:minicccfs.tar.gz` gives the directory that chapter 17 shows |
| `Chapter3` | the router sandwich with the images of chapter 2, and a ping with a TTL of 63 from one client to the other |
| `Chapter17` | 100 containers run next to 3 KVM VMs, each with its own lease and a miniccc client, the volume, the ping, and one `cc exec` in all 103 VMs |
| `Lab` | `articles/cli/lab.mm`: the disk images from `$IMAGES`, the networks, and a miniccc client in each VM |
| `Dnsmasq` | `articles/networking/dnsmasq.mm`: five leases from the host, and a DNS record |
| `VMTypes` | `articles/vmtypes/example1.mm`: eleven VMs with 4 GB, of which only `server` starts |
| `RouterBasic` | `router-basic.mm`: the addresses, and the lease, gateway, resolver, static lease, and DNS record of two clients on the LAN |
| `RouterOSPF` | `router-ospf.mm`: the OSPF routes of the triangle, and the path after a change of a link cost |
| `RouterStatic` | `router-static.mm`: DHCP on both LANs, and pings between them with a TTL of 62 |
| `RouterOSPFLarge` | `router-ospf-large.mm`: the addresses and VLANs that the guide lists, and a ping from each of six clients to all of them |

The examples name `/tmp/minimega` and start KVM guests with the default CPU, so
the group needs the default `LIVE_MM_BASE` and KVM. It also needs the `nbd`
kernel module, 16 GB of memory, and about 10 GB of free disk space.

## Containers group

`LIVE_GROUP=containers` runs five containers and one KVM VM on two VLANs. One
container runs minirouter and routes between the VLANs, so traffic crosses
containers, the KVM VM, and Open vSwitch.

```mermaid
flowchart LR
  subgraph A["lan-a · VLAN 1101 · 10.20.1.0/24 (dynamic DHCP)"]
    a1["ctr-a1 (hostname alpha)<br/>2 CPUs · volume · fifo"]
    a2[ctr-a2]
    a3[ctr-a3]
  end
  subgraph B["lan-b · 10.20.2.0/24 (static DHCP)"]
    b1["ctr-b1<br/>protonuke HTTP"]
    k1["kvm-b1 (KVM)"]
  end
  rtr{{"ctr-rtr<br/>minirouter in a container"}}
  A --- rtr --- B
```

minimega limits containers with cgroups, and the group passes on a host with
cgroup v1 or cgroup v2 (GitHub-hosted runners have cgroup v2). `TestLive`
reads the cgroup of each container on the minimega host (limits, processes,
freezer state) and checks the device filter from inside the containers.

| Area | Checks |
|---|---|
| Control plane | `version`, `namespace`, `vm info` for both VM types, `vm config` values (`filesystem`, `init`, `preinit`, `hostname`, `fifos`, `volume`), the VLAN of each interface, the ports on the OVS bridge, a network namespace for each container |
| Cgroups | one cgroup per container with its memory limit and CPU quota, the init process of the container in it, none for the KVM VM, the freezer state on `vm stop`/`vm start`, no cgroup left after `vm kill` or `clear namespace` |
| Boot | every VM `RUNNING`, a miniccc client for each (unix socket for containers, virtio-serial for KVM), DHCP leases from the router container |
| Isolation | PID namespace, hostname, read-only `/proc/sys`, dropped capabilities, no `mount`, UUID, a snapshot overlay for each container |
| Devices | the default devices work, and a block device node that the container creates cannot be opened |
| Host integration | `vm config volume` in both directions, `vm config fifos`, `preinit` (IP forwarding on the router) |
| Networking | ping on a LAN, ping across the router between containers and the KVM VM, HTTP to protonuke in a container |
| Command and control | named pipes between two containers (`cc background stdin= stdout=`), `cc send` and `cc recv` of a file that is larger than the memory of the container |
| KVM VMs | `vm cdrom change/eject`, `vnc play` with `WaitForIt`, `vm net add` with a ping over the new NIC, `ns save` |
| VM operations | `vm top`, `vm stop/start`, `vm kill` + `vm start` of a container and of the KVM VM with their miniccc clients, `vm kill` + `vm flush` + `vm config clone` + queued relaunch |
| Teardown | `clear namespace` removes VMs, processes, OVS ports, overlay mounts, network namespaces, and cgroups |

### Containers stop with minimega

`stop.sh` checks on a cgroup v2 host that the containers of minimega stop when
minimega stops and when it is killed with `SIGKILL`, and that their cgroups
are below the cgroup of the Docker container or the systemd service. It
launches three containers that run `sleep` from a small filesystem copied from
the host and pauses one of them.

After each stop, the script starts minimega again (`docker start`,
`systemctl start`) with the same base directory. The new minimega must have no
VM and must launch the three containers again. After `SIGKILL`, the script runs
`nuke` before the launch, as [Stopping](../../doc/content/articles/running.md#stopping)
says. A killed minimega leaves the folders, the overlays, and the network
namespace links of its containers, and `nuke` removes them.

The `containers` job runs the script after the group with the image under test,
with a private cgroup namespace and with `--cgroupns host`; the DEB Build
workflow runs it against the installed package and its `minimega.service`.

```bash
sudo tests/live/stop.sh docker minimega:dev
sudo tests/live/stop.sh docker-host-cgroupns minimega:dev
# after installing the deb or rpm package; uses /tmp/minimega-stop
sudo tests/live/stop.sh systemd
```

## Mesh group

`LIVE_GROUP=mesh` covers a namespace that spans two minimega nodes, `node1` and
`node2`. Its `setup.sh`, which `run.sh` sources once minimega is up, starts a
second container from the same image (`minimega-peer`, with the host name
`node2` and its own base directory `${LIVE_MM_BASE}/peer`), joins it to the
mesh, and packs the guest initramfs into `live/containerfs.tar.gz` on the first
node only. `topology.mm` then launches four containers with
`vm config filesystem tar:live/containerfs.tar.gz`, two scheduled on each node,
and `mesh_test.go` checks the mesh, the placement, that the peer fetched and
extracted the tarball itself, that every container runs, that a named pipe
carries lines from a container on the peer to one on the first node (once and
in order), and that `clear namespace` removes the namespace on both nodes.

The `Clusters` phase (`clusters_test.go`) runs the script of chapter 20 of the
training course as written, with three KVM VMs in the namespace `sandwich`. It
stages the images of the course on the first node only, as the
[docs group](#docs-group) does, and skips the script in the same cases. It
checks that:

- Each node has one VXLAN tunnel on the bridge `sandwich`.
- `vm-left` runs on `node2`, and `router` and `vm-right` run on `node1`.
- `vm-left` gets a lease from the router and three answers to its ping through
  the tunnel.
- `node2` has an exact copy of the two images that `vm-left` needs, and no other
  image.

The `ClustersClear` phase clears the namespace on `node1` and checks that no VM,
tap, or tunnel of the script is left on either node.

The host must support KVM guests and minimega containers. Each VM of the script
has 3 GB of memory, but uses about 0.5 GB of the host.

## Running locally

Needs Linux, root, Docker, `/dev/kvm`, the `openvswitch` kernel module, and Go.
The containers group also needs `cpio` and `gzip`.

```bash
# test the image CI publishes for master
sudo tests/live/run.sh ghcr.io/sandia-minimega/minimega:master

# test a local build
docker build -t minimega:dev -f docker/Dockerfile .
sudo LIVE_PULL=0 tests/live/run.sh minimega:dev

# run a subset and keep the experiment up to poke at it
sudo LIVE_KEEP=1 LIVE_TEST_ARGS='-test.run TestLive/(Version|Namespace|Inventory|CCClients|DHCP|DNS)$' \
  tests/live/run.sh minimega:dev
docker exec minimega mm namespace live vm info

# run the containers group
sudo LIVE_PULL=0 LIVE_GROUP=containers tests/live/run.sh minimega:dev
```

`run.sh` refuses to replace an existing `minimega` container, or to delete a
non-empty `/tmp/minimega` (`LIVE_MM_BASE`), unless `LIVE_FORCE=1` is set, and
always refuses a base directory that is not an absolute, normalized path at
least two levels deep or that is a home or system directory; a finished run removes both
unless `LIVE_KEEP=1` kept them. `LIVE_GROUP=<name>` runs
the group in `tests/live/<name>`. Results land in
`./live-artifacts`: the test log, a Markdown summary, minimega and container
logs, diagnostics (`vm info`, routers, OVS), cc responses, screenshots, and a
pcap.

### Without x86 KVM (e.g. an arm64 host)

The guests are x86. On a host that cannot run them under KVM, run them in
QEMU's TCG emulator and supply an x86 guest image. `vmbetter` builds an x86 guest from the
image's own binaries only on x86, so take the `guest/` directory (`live.kernel`
and `live.initrd`) from the `live-test-artifacts-core` artifact of a CI run:

```bash
sudo LIVE_PULL=0 LIVE_GUEST_DIR=/path/to/x86-guest \
  LIVE_QEMU=/usr/bin/qemu-system-x86_64 LIVE_CPU=qemu64 \
  tests/live/run.sh minimega:dev
```

The image must contain `qemu-system-x86_64`. The suite passes this way, only
slower.

## Coverage

The Live Tests workflow builds the image itself for a pull request and for a
manual run with no `image` input. In those runs, it also measures coverage:

1. The image has `minimega` and `miniweb` with coverage counters
   (`--build-arg COVERAGE=1`). The job of each group sets `LIVE_COVERDIR`.
2. `run.sh` mounts that directory in the container as `GOCOVERDIR`. It stops
   the container with `docker stop`, so that both processes exit and write
   their counters.
3. The `Tier 2 package tests` job runs the unit tests of the daemons
   (`cmd/minimega`, `cmd/miniccc`, `cmd/miniweb`, `cmd/minirouter`, and
   `cmd/rond`) as root.
4. The last job merges the counters of all groups and the profile of the
   package tests. If a daemon is under its floor in
   `.github/coverage-floors-tier2.yml`, the job fails.

The profiles are in the `live-coverage` artifact. A run on `master`, or a run
with an `image` input, tests an image without counters and skips this check.

To collect the counters locally:

```bash
docker build --build-arg COVERAGE=1 -t minimega:cover -f docker/Dockerfile .
sudo LIVE_PULL=0 LIVE_COVERDIR=/tmp/live-cover tests/live/run.sh minimega:cover
go tool covdata percent -i=/tmp/live-cover
```

## Changing the tests

- Add a phase by writing a `func(t *testing.T)` in `core/live_test.go` and
  adding it to the list in `TestLive` with the phases it needs. Use
  `harness.CCOK`/`harness.CCEventually` for guest commands and
  `harness.Eventually` for anything asynchronous.
- If you change `core/topology.mm`, update `core/topology_test.go` to match.
- A group that needs more than the one container can add a `setup.sh`, which
  `run.sh` sources (with its variables and helpers) before loading
  `topology.mm`; define `group_cleanup` there to remove what it started.
- The host name of minimega is `minimega`. A group whose scripts need a
  different name puts it in a `hostname` file in its directory.
- Add a group by creating `tests/live/<name>/` with a `topology.mm` and
  `//go:build live` tests in `package <name>` that import
  `github.com/sandia-minimega/minimega/v2/tests/live/harness`. Call
  `harness.Connect()` from `TestMain`, then use the harness helpers. Run it
  with `LIVE_GROUP=<name> tests/live/run.sh`. Put anything a second group
  would reuse in `harness/`, with an offline test. Add the group to the
  `Choose the test groups` step in `.github/workflows/live.yml` to run it in CI.
- Validate a `topology.mm` syntax against any running minimega, without
  launching VMs: `minimega -e read /abs/path/topology.mm check`.
- Without a deployment: `go test ./tests/live/...` runs the
  harness unit tests, and `go vet -tags live ./tests/live/...`
  compiles the live tests.
