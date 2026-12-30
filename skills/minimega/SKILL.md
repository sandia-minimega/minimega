---
name: minimega
description: 'Runs, configures, and troubleshoots minimega, which launches KVM virtual machines, Firecracker microVMs, containers, and Android emulators on one host or a mesh cluster. Use for minimega commands and startup flags, namespaces, VM configuration and lifecycle, VLANs, taps, packet captures, VNC, miniccc command and control, a Docker or systemd deployment, or when a phēnix or FIREWHEEL experiment fails in minimega.'
license: GPL-3.0-only
---

# minimega

minimega launches and manages KVM virtual machines, Firecracker microVMs,
containers, and Android emulators on one Linux host, or on a cluster of hosts
joined in a mesh.

The help in the binary is the authority for syntax:

```bash
minimega -h                  # startup flags and their defaults
minimega -e help             # every runtime command
minimega -e help vm launch   # one command, with its full description
```

The same help is at <https://sandia-minimega.github.io/minimega/reference/minimega/>.
A minimega checkout does not have that page: there, the help text of each
command is in `cmd/minimega/*.go`, mostly in the `*_cli.go` files. The
articles this skill names are at
`https://sandia-minimega.github.io/minimega/articles/<name>/`, and in a
checkout at `doc/content/articles/<name>.md`. The site follows the upstream
`master` branch. If the site and the binary you run disagree, the binary is
right.

## Run commands

```bash
minimega -nostdin &                 # start a daemon (as root)
minimega -e vm info                 # run one command on the running daemon
minimega -base=/data/mm -e vm info  # the daemon uses another -base
minimega -attach                    # prompt on the running daemon
docker exec minimega mm vm info     # in the minimega container, mm is "minimega -e"
```

- Use `-e` in scripts. minimega reads flags up to the first argument that is
  not a flag. The rest is the command.
- `-e` and `-attach` find the daemon through the socket `<base>/minimega`. The
  default base is `/tmp/minimega`.
- Leave an `-attach` prompt with `disconnect`. `quit` stops the daemon.
- A daemon without `-nostdin` exits when its stdin closes.
- To run a command file, use `minimega -e read /absolute/path/file.mm`. Add
  `check` to only check the syntax. The daemon opens the file, so the path must
  exist where the daemon runs (inside the container, for Docker). `read` stops
  at a syntax error, but continues after a command that returns an error.
  [assets/minimal-kvm.mm](assets/minimal-kvm.mm) is a complete file.
- Put an output modifier before a command to get stable output:
  `.columns name,state vm info`, `.filter state=running vm info`,
  `.json true vm info`, `.csv true vm info`. A modifier with no command, such
  as `.annotate false`, changes the default for all later commands of every
  session. A terminal cuts table cells at `.width` characters (default 50).
  Select columns by name; do not parse the default table by position.

## Model

- **Base, file path, context.** `-base` holds the runtime state and the
  socket. `-filepath` (default `<base>/files`) holds the files that minimega
  shares across the cluster. A relative file path in `vm config`, such as a
  disk or a kernel, is under it. Android SDK paths and `vm config preinit` are
  not: give them an absolute path.
  `-context` limits automatic peer discovery to daemons with the same context.
- **Namespace.** A namespace is one experiment inside a running cluster. It
  scopes VMs, `vm config`, VLAN aliases, taps, and captures. The default is
  `minimega`. `namespace foo` makes and selects one, `namespace foo vm info`
  runs one command in it, and `clear namespace foo` destroys it and kills its
  VMs. A context is not a namespace: it only limits automatic peer discovery.
  `mesh dial` ignores it.
- **VM lifecycle.** `vm config` sets the values for the next launches. It
  stays set in the namespace and does not change VMs that exist; reset it with
  `clear vm config`. `vm launch <kvm|container|android|firecracker> <name>`
  makes a VM in the `BUILDING` state, and `vm start <name|all>` boots it. With
  `ns queueing true`, `vm launch <type> <name>` only queues the VM; `vm launch`
  with no arguments then schedules and makes the queued VMs, which also need
  `vm start`.
- **Disks.** Snapshot mode is on by default, so a VM does not write to its
  disk image.

## Gotchas

- **`-force` and `-recover` each take a base directory that looks in use.**
  Make sure that no daemon owns it first.
- **Some commands reach past the namespace.** `quit` stops the daemon and its
  VMs. `nuke` and `clear all` destroy every namespace. `shell` and `background`
  run a program on the host as the user of the daemon, which is normally root.
  `mesh send` runs a command on other nodes. Run one of these only when the user
  agrees, or when it only reads state, such as `mesh send all vm info`.
- **`clear vlans all` clears the VLAN state of every namespace.** To remove one
  blacklisted VLAN, use `clear vlans blacklist <vlan>`. The blacklist is local
  to each node.
- **`vm config` left from another VM breaks a launch.** For example, a
  bare-metal VM (`vm config baremetal true`) refuses a disk that is still set.
- **A VM name must be a valid host name:** 2 to 253 characters, in labels of
  letters, digits, and hyphens with dots between them. minimega launches
  `web_1` or a one-letter name with a warning only, and minimega 4.0.0 will
  refuse such a name. See `help vm launch`.
- **A file path must be valid where minimega runs.** A path that works in your
  shell can be missing on another cluster node or inside the container.
- **Capture IDs are local to each host.** `capture` does not list namespace
  captures: `capture pcap namespace` does, on the node that started them.
- **A bridge has 32 mirrors.** Tap mirrors and captures share them. See
  `bridge mirrors`.
- **Text pasted through VNC is typed as keys** (printable ASCII, about 50
  characters each second), unless the VM was launched with
  `vm config bidirectional-copy-paste true`. Bare-metal and Firecracker VMs
  have no VNC.
- **`cc auto-update` updates only clients that show `auto-update`** in the
  `capabilities` column of `cc clients`.
- **One host runs at most 64 Android VMs.**
- **Firecracker VMs do not survive a restart of minimega.** `-recover` skips
  them, and each start of minimega removes the VMs in `-firecracker-dir`. So a
  second daemon on one host needs its own `-firecracker-dir` and
  `-firecracker-uid-base`, also when its `-base` is different.
- **A Firecracker guest has no virtio-serial port for `cc`.** Start
  `miniccc -family vsock` in the guest.
- **In Docker and under systemd, the defaults and the stop procedure differ**
  from a daemon you start yourself. Read
  [references/configuration.md](references/configuration.md) before you change
  a flag, the base directory, or how the service stops.

## Where the detail is

| Topic | Help | Article |
|---|---|---|
| Startup flags, `MM_*` variables, precedence, Docker, systemd | `minimega -h` | [references/configuration.md](references/configuration.md) |
| Start, command files, output modes | `help read` | `running`, `cli` |
| Cluster and mesh | `help mesh` | `cluster` |
| Namespaces, hosts, scheduling, queueing | `help ns` | `namespaces` |
| KVM, bare-metal firmware, containers | `help vm config`, `help vm launch` | `vmtypes` |
| Android emulators | `help vm config` | `android` |
| Firecracker microVMs | `help vm config`, `help vm launch` | `firecracker` |
| VLANs, aliases, the blacklist | `help vlans`, `help clear vlans` | `networking` |
| Taps, bridges, mirrors | `help tap`, `help bridge` | `networking`, `capture` |
| Packet captures | `help capture`, `help ns` | `capture`, `namespaces` |
| miniccc command and control | `help cc` | `cc` |
| Files across the cluster | `help file` | `file` |
| VNC, recording, typing, copy and paste | `help vnc`, `help vm config bidirectional-copy-paste` | `vnc` |
| Routers (minirouter) | `help router` | `router` |
| Web interface (miniweb) | | `miniweb` |
| Python bindings | | `python` |

## Troubleshooting

| Symptom | Check |
|---|---|
| `-e` or `-attach` finds no instance | Give the `-base` of the daemon, and check that `<base>/minimega` exists. For a moved base in Docker, see [references/configuration.md](references/configuration.md). |
| A VM stays in `BUILDING` | That is the state before `vm start`. With queueing on, run `vm launch` with no arguments first. |
| A VM is in `ERROR` | Read `vm info` and the minimega log. Run `check` for missing external tools. Check the image path and that KVM is available. |
| An image is not found | A relative path is under `-filepath`. In Docker, the path must exist inside the container. |
| Peers are not in the mesh | The daemons need the same `-context` and `-port`, one broadcast domain, and at least one daemon with a `-degree` above 0. Otherwise connect them with `mesh dial`. Upgrade minimega on every node if a log says `peer uses an older mesh protocol` (a new node that dials an older one) or `gob: decoding into local type *string` (an older node that dials a new one, which logs nothing). |
| A phēnix experiment fails in minimega | Run the minimega command through `phenix mm <command>`, then look at the namespace, VM, file, and `cc` state. |
| A FIREWHEEL experiment fails in minimega | Get the minimega command that FIREWHEEL made, and run it directly. |
