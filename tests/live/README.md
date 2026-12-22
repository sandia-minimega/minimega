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
   that image in the same job. Run by hand (`gh workflow run live.yml --ref
   <branch>`, also on a fork) the workflow builds the dispatched branch the
   same way; its optional `image` input tests an existing image instead.
2. **Guest image** — `run.sh` runs the `vmbetter` shipped *in that image*
   (in a privileged container with `debootstrap`) on `image/live.conf`: a
   Debian bookworm kernel plus a busybox initramfs with `bird`, `dnsmasq`, and
   `iptables` for routers, and the image's own `miniccc`, `minirouter`, and
   `protonuke` copied into the overlay first. `live.conf` has no parent
   (`default.conf` makes a 360 MB initrd that needs ~3 GB per VM). The boot
   scripts are in `image/overlay/`. The unpacked rootfs is ~100 MiB and an
   initramfs lives in RAM (it may use about half of it), so the guests get
   352–448 MB each: 23 VMs take ~8.9 GB of a standard runner's 16 GB.
   CI caches the guest. The cache key changes each week and when
   `image/`, `run.sh`, or the `vmbetter` source changes. With a cached guest,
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
  harness/      package harness: shared helpers (socket client, cc, polling,
                artifact parsers) and their offline unit tests
  core/         the 23-VM test group: topology.mm, topology_test.go, live_test.go,
                vnc_test.go
  containers/   the container test group (5 containers and 1 KVM VM), same files
  python/       the Python API smoke tests: topology.mm (3 VMs, no networks),
                conftest.py, test_smoke.py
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
| Boot | all 23 VMs `RUNNING`, 22 miniccc clients, `cc_active` true for exactly the VMs in `cc clients`, every expected address learned from tap snooping |
| Command and control | `cc exec` (one, all, tag and column filters), `cc exitcode`, `cc send`/`recv`, `cc background`, `cc process list/kill`, `cc responses`, `cc delete`, `cc clients` against `vm info`, `cc filter` by UUID, hostname, IP, CIDR, MAC, `vm info` column and tag, `cc commands`, `cc prefix`, `cc responses` and `cc delete` by prefix, stderr, a missing command, long output, multi-part `cc send`/`recv` with file modes, tags set in the guest with `miniccc -tag`, `cc tunnel`, named pipe ordering (`pipe` and `miniccc -pipe` into a VM reader) |
| Guest view of config | SMBIOS serial from `qemu-append`, VM UUID, disk sizes per interface, snapshot isolation, Q35 vs i440FX, xHCI, SMP, NIC driver and MAC, dual-homed addressing, router addresses on the right NIC despite GRE fallback devices |
| Networking | DHCP relay (lease, netmask, gateway, DNS, reachability), same-LAN ping, OSPF routes, cross-router ping and traceroute, no-cc host reachable, DNS, custom dnsmasq lines (wildcard `address=`, `cname=`, `clear router dnsmasq`), HTTP to protonuke, firewall drop vs control, host tap (both directions), QoS delay and loss, `capture pcap` |
| VM operations | `vm screenshot` (std and cirrus), `vm serial`, `vm qmp`, `vm tag` + tag filter, `vm top`, `vm stop/start`, `cc_active` while a client connects, expires on a paused VM, reconnects, and disconnects at `vm kill`, `vm net disconnect/connect`, `vm hotplug add/remove`, `vm save`, VM names that `vm launch` accepts or rejects, `vm kill` + `vm flush` + `vm config clone` + queued relaunch |
| Tools | `passwordify` on the guest initrd: a VM booted from it accepts the new root password and has the installed keys |
| VNC | the RFB handshake and a frame through miniweb and the VNC shim, `vnc record fb` decoded, keys typed on the `host-d3` console with QEMU extended key events, `vnc record kb` + `vnc play`, paste as keys, `vnc type`, `vnc inject` (key and `LoadFile`, with and without a playback), `vm kill` while recording and playing (entries stop, files close) |
| Teardown | `clear namespace` removes VMs, QEMU processes, and OVS ports; miniweb does not recreate the cleared namespace; the default namespace stays listed after `clear namespace minimega` |

Out of scope: Android, bare-metal VMs, and multi-node meshes.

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

## Python API smoke tests (python group)

`tests/live/python` checks the `minimega` Python package (`lib/`) against a
real minimega. Its `topology.mm` launches three small KVM VMs without network
interfaces; miniccc reaches minimega over the virtio-serial `cc` port. A group
with a `conftest.py` is a pytest suite: `run.sh` copies the checkout's
`lib/minimega`, generates its bindings with `pyapigen` from the image's
`minimega -cli` command definitions (so they match the minimega under test,
without running any Python from the image on the host), runs pytest with it,
and tears the namespace down with `clear namespace`. The Live Tests
workflow's core job runs it after the core group, with the same image and
guest.

It exercises every hand-written module and the connection: `connect()`
(version check, timeouts) and `mm.flags()`, `mm.base_dir()` and
`mm.files_dir()` (from `args`), `hosts`, `vms` (tags, filters, `Data`, virtio-serial
sockets), `cc` (`exec_wait` with stdout, stderr and exit codes, prefixes,
`send_wait` with relative and absolute paths, `stream_recv`, mounts,
`kill_process`, `delete_file`), `files` (add, list, hash, QCOW2 backing files,
tarballs), the commands on the hosts (`set_group_perms`, `kill`, a host tap
created and deleted with `mesh_run`), and checks that the fake
server in `minimega.testing` uses the headers and formats minimega really
sends. The mount test skips when minimega runs in a container, because the
host does not see mounts made in the container's mount namespace.

```bash
python3 -m venv /tmp/pysmoke && /tmp/pysmoke/bin/pip install pytest pydantic loguru
sudo LIVE_PULL=0 LIVE_GROUP=python LIVE_PYTHON=/tmp/pysmoke/bin/python \
  tests/live/run.sh minimega:dev
```

The tests only need a minimega socket, so they also run against a minimega
started any other way, with `LIVE_MM_BASE`, `LIVE_MM_FILES` and
`LIVE_NAMESPACE` set and the package on `PYTHONPATH` (see `conftest.py`).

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

## Changing the tests

- Add a phase by writing a `func(t *testing.T)` in `core/live_test.go` and
  adding it to the list in `TestLive` with the phases it needs. Use
  `harness.CCOK`/`harness.CCEventually` for guest commands and
  `harness.Eventually` for anything asynchronous.
- If you change `core/topology.mm`, update `core/topology_test.go` to match.
- A Python group is a `tests/live/<name>/` with a `topology.mm`, a
  `conftest.py` and pytest tests; see `python/`.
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
