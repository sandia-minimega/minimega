# minimega live integration tests

End-to-end tests that run minimega the way it is deployed in practice — from
the published Docker image — boot a real KVM experiment, and drive it over the
command socket the way phēnix does. They answer one question: **does a change
to minimega still run a working experiment?**

Unit tests (`scripts/test.bash`) and minitest (`tests/*.want`) stay as they
are. These tests sit on top and need a Linux host with KVM.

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
   live job builds the pull request's code from `docker/Dockerfile` and tests
   that image in the same job. A pull request that changes only documentation
   starts no live tests, unless it changes a `.mm` script (see `paths` in
   `.github/workflows/docker.yml`). Run by hand (`gh workflow run live.yml --ref
   <branch>`, also on a fork) the workflow builds the dispatched branch the
   same way; its optional `image` input tests an existing image instead.
2. **Guest image** — `run.sh` runs the `vmbetter` shipped *in that image*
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
   `image/`, `run.sh`, or the non-test source of `vmbetter`, `vmconfig`, or
   `nbd` changes. With a cached guest,
   `run.sh` replaces `miniccc`, `minirouter`, and `protonuke` in the initrd
   with the ones in the image under test (`LIVE_GUEST_AGENTS=1`).
3. **Deployment** — the container starts with the flags from
   `docker/README.md` (privileged, `/dev`, `/lib/modules`, `/tmp/minimega`).
4. **Topology** — the group's `topology.mm` is loaded with `mm read`, exercising the CLI
   and script path used by people and FIREWHEEL.
5. **Tests** — the group's Go tests (`//go:build live`) talk to the bind-mounted socket
   with `pkg/miniclient`, the integration path phēnix uses.

A group with containers (`vm config filesystem` in its `topology.mm`) runs
them from the same guest image: `run.sh` unpacks `live.initrd` into
`live/rootfs` in the files directory, and `image/overlay/usr/local/sbin/live-container`
is the init program of each container.

## Layout

```
tests/live/
  run.sh        run one group against a Docker image
  stop.sh       check that containers stop with minimega (Docker, systemd)
  image/        vmbetter config (live.conf) and overlay for the guest kernel and initramfs
  harness/      package harness: shared helpers (socket client, cc, pipes,
                polling, artifact parsers) and their offline unit tests
  core/         the 23-VM test group: topology.mm, topology_test.go, live_test.go,
                vnc_test.go, cc_filter.py (run by the CCPythonBinding phase)
  containers/   the container test group (5 containers and 1 KVM VM), same files
  mesh/         two-node mesh group: setup.sh (peer container), topology.mm, mesh_test.go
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
| Command and control | `cc exec` (one, all, tag and column filters), `cc with-filter` (one pair, several pairs, `all`, rejected forms; a set `cc filter` is not used or changed), a `cc filter` per connection (two connections with different filters, also at the same time and through `ns run`; clear on one; a connection without a filter uses the last one set), the Python binding's `cc_with_filter` (one pair, several pairs) and `cc_filtered` on two connections, `cc exitcode`, `cc send`/`recv`, `cc background`, `cc process list/kill`, `cc responses`, `cc delete`, `cc clients` against `vm info`, `cc filter` by UUID, hostname, IP, CIDR, MAC, `vm info` column and tag, `cc commands`, `cc prefix`, `cc responses` and `cc delete` by prefix, stderr, a missing command, long output, multi-part `cc send`/`recv` with file modes, tags set in the guest with `miniccc -tag`, `cc tunnel`, `cc rtunnel`, named pipe ordering (`pipe` and `miniccc -pipe` into a VM reader), pipes from a guest (`miniccc -pipe` both ways, `cc exec stdout=<pipe>`) |
| Guest view of config | SMBIOS serial from `qemu-append`, VM UUID, disk sizes per interface, snapshot isolation, Q35 vs i440FX, xHCI, SMP, NIC driver and MAC, dual-homed addressing, router addresses on the right NIC despite GRE fallback devices |
| Networking | DHCP relay (lease, netmask, gateway, DNS, reachability), same-LAN ping, OSPF routes, cross-router ping and traceroute, no-cc host reachable, DNS, custom dnsmasq lines (wildcard `address=`, `cname=`, `clear router dnsmasq`), HTTP to protonuke, firewall drop vs control, host tap (both directions), `tap create`/`tap delete` with addresses and a failing address, QoS delay and loss, `capture pcap` |
| VM operations | `vm screenshot` (std and cirrus), `vm serial`, `vm qmp`, `vm tag` + tag filter, `vm top`, `vm stop/start`, `cc_active` while a client connects, expires on a paused VM, reconnects, and disconnects at `vm kill`, `vm net disconnect/connect`, `vm hotplug add/remove`, `vm save`, VM names that `vm launch` accepts or rejects, `vm kill` + `vm flush` + `vm config clone` + queued relaunch |
| Tools | `passwordify` on the guest initrd: a VM booted from it accepts the new root password and has the installed keys |
| VNC | the RFB handshake and a frame through miniweb and the VNC shim, `vnc record fb` decoded, keys typed on the `host-d3` console with QEMU extended key events, `vnc record kb` + `vnc play`, paste as keys, `vnc type`, `vnc inject` (key and `LoadFile`, with and without a playback), `vm kill` while recording and playing (entries stop, files close) |
| File transfer | a second minimega node in its own network namespace joins the mesh: `vm launch` pulls the guest kernel and initrd over iomeshage, `mesh send <peer> file get` of a file that fits once but not twice arrives intact, and one larger than the disk fails with a no space error and leaves nothing behind |
| Documentation | 14 chapter scripts of the training course (chapters 2 to 9 and 11 to 16) and two user guide examples (`quickstart.mm`, `capture/mirror.mm`), each run as written with `read`. A command that returns an error fails the test, and so does output that does not show what the chapter demonstrates |
| Teardown | `clear namespace` removes VMs, QEMU processes, and OVS ports; miniweb does not recreate the cleared namespace; the default namespace stays listed after `clear namespace minimega` |

Out of scope: Android, bare-metal VMs, and multi-node meshes, except for the
two-node mesh of the file transfer phase (see also
[Mesh group](#mesh-group)). The documentation phase does not run the scripts of
chapters 17 to 20, which need the container filesystem of the course, the
Android SDK, `swtpm`, and a second host.

### Documentation scripts

The `DocsScripts` phase runs example scripts from `doc/content` while the core
topology is up. The chapter scripts use the namespaces `sandwich` and
`sandwich2`, and each guide example gets a namespace of its own. The phase clears those namespaces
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
minirouter image does.

In CI, the phase runs on `master` and on manual runs. It also runs on a pull
request that is not a draft and changes a `.mm` file under `doc/content`, a
file under `tests/live`, or `live.yml`. Other pull requests skip it. When a
pull request that changes those files leaves draft, the Docker workflow runs
again with the phase.

To skip the phase, set `LIVE_DOCS_DIR` to an empty value. The scripts name
`/tmp/minimega` and start KVM guests with the default CPU, so `run.sh` skips
the phase when `LIVE_MM_BASE` names a different directory, or when `LIVE_QEMU`
or `LIVE_CPU` is set. To run the phase anyway, set `LIVE_DOCS_DIR` to the path
of `doc/content`. A guest image from `LIVE_GUEST_DIR` must come from the
current `image/live.conf` and overlay, or the scripts fail.

The unit tests of `cmd/minimega` (`docs_examples_test.go`) compile every
example script and every command in a `minimega` code block, and they need no
deployment.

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
| VM operations | `vm top`, `vm stop/start`, `vm kill` + `vm start`, `vm kill` + `vm flush` + `vm config clone` + queued relaunch |
| Teardown | `clear namespace` removes VMs, processes, OVS ports, overlay mounts, network namespaces, and cgroups |

### Containers stop with minimega

`stop.sh` checks on a cgroup v2 host that the containers of minimega stop when
minimega stops and when it is killed with `SIGKILL`, and that their cgroups
are below the cgroup of the Docker container or the systemd service. It
launches three containers that run `sleep` from a small filesystem copied from
the host and pauses one of them. The `containers` job runs it after the group
with the image under test, with a private cgroup namespace and with
`--cgroupns host`; the DEB Build workflow runs it against the installed
package and its `minimega.service`.

```bash
sudo tests/live/stop.sh docker minimega:dev
sudo tests/live/stop.sh docker-host-cgroupns minimega:dev
# after installing the deb or rpm package; uses /tmp/minimega-stop as base
sudo tests/live/stop.sh systemd
```

## Mesh group

`LIVE_GROUP=mesh` covers a namespace that spans two minimega nodes. Its
`setup.sh`, which `run.sh` sources once minimega is up, starts a second
container from the same image (`minimega-peer`, with its own base directory
`${LIVE_MM_BASE}/peer`), joins it to the mesh, and packs the guest initramfs
into `live/containerfs.tar.gz` on the first node only. `topology.mm` then
launches four containers with `vm config filesystem tar:live/containerfs.tar.gz`,
two scheduled on each node, and `mesh_test.go` checks the mesh, the placement,
that the peer fetched and extracted the tarball itself, and that every
container runs. The group launches no KVM VMs, but `run.sh` still builds the
guest image (the containers' filesystem comes from its initramfs), and the host
must support minimega containers.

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
manual run with no `image` input. In those runs, the job of the `core` group
also measures coverage:

1. It builds `minimega` and `miniweb` with coverage counters
   (`--build-arg COVERAGE=1`) and sets `LIVE_COVERDIR`.
2. `run.sh` mounts that directory in the container as `GOCOVERDIR`. It stops
   the container with `docker stop`, so that both processes exit and write
   their counters.
3. The job runs the unit tests of the daemons (`cmd/minimega`, `cmd/miniccc`,
   `cmd/miniweb`, and `cmd/minirouter`) as root.
4. It merges both profiles. If a daemon is under its floor in
   `.github/coverage-floors-tier2.yml`, the job fails.

The profiles are in the `live-coverage` artifact. The jobs of the other groups
use a build without counters. A run on `master`, or a run with an `image`
input, tests an image without counters and skips this check.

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
- `harness.CCRun` and the helpers built on it name the filter in each command
  (`cc with-filter`), so they do not use or change a `cc filter`. A phase
  that sets a `cc filter` does it on a connection of its own
  (`harness.NewConn`), because minimega keeps that filter per connection.
- Add a group by creating `tests/live/<name>/` with a `topology.mm` and
  `//go:build live` tests in `package <name>` that import
  `github.com/sandia-minimega/minimega/v2/tests/live/harness`. Call
  `harness.Connect()` from `TestMain`, then use the harness helpers. Run it
  with `LIVE_GROUP=<name> tests/live/run.sh`. Put anything a second group
  would reuse in `harness/`, with an offline test. Add the group to the
  `matrix` in `.github/workflows/live.yml` to run it in CI.
- Validate a `topology.mm` syntax against any running minimega, without
  launching VMs: `minimega -e read /abs/path/topology.mm check`.
- Without a deployment: `go test ./tests/live/...` runs the
  harness unit tests, and `go vet -tags live ./tests/live/...`
  compiles the live tests.
