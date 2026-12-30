---
description: Find out which parties minimega trusts, where input crosses a trust boundary, and which findings of a code review are security defects.
status: new
---

# Threat model

This page is for reviewers of minimega code, people and AI agents. It names
the parties that minimega trusts and does not trust, and the findings that are
security defects. Use it to give each finding one label: security defect,
reliability defect, hardening, documented design, or out of scope.

Read [Security considerations](../security.md) first: it describes the same
interfaces for an operator.

## The model in short

minimega is a tool for cyber experiments. An experiment is a namespace.
minimega trusts the host and the people who run it. It does not trust a
guest. Guests can attack each other on the networks that the operator
connects them to, which is part of the experiment, but a guest must not
reach the host, minimega, or a network that the operator did not give it.

1. The host, its operator, root, and the members of the `minimega` and
   `docker` groups are trusted. minimega runs as root, and each program that
   can send it a command has root on the host.
2. The management network is trusted, and a mesh node is trusted the same as
   the host.
3. No guest is trusted, and no user in a guest, root included: malware or a
   red team can work in a guest. A guest is a KVM VM, a minimega container
   (VM type `container`), or an Android VM. Each kind is a security boundary.
   A vulnerability in QEMU or KVM itself is a dependency: see "Dependencies"
   below.
4. A disk image or a container file system is trusted until a guest starts
   from it. From then on, its content is guest data.
5. A web client of miniweb is not trusted beyond the routes that the miniweb
   flags turn on and the paths that its login permits.
6. The other users of the host are not trusted. They still reach each port
   that is open by design.
7. A finding that needs a trusted party as the attacker is not a security
   defect.

## Trusted parties

| Party | Why it is trusted |
|---|---|
| The operator, root, and the members of the `minimega` and `docker` groups | They control each guest already. |
| A client of the command socket: `minimega -e`, `minimega -attach`, miniweb with `-console`, the Python bindings, phēnix | The socket gives each command, `shell` included. minimega has no users and no roles. |
| A mesh node | Each mesh member can run commands on each other member, `shell` included. |
| A management network host that connects to a port that is open by design: a VNC or console client, a client of a tunnel port or of the `cc mount` relay port, a NetFlow sender, a PDU or BMC that powerbot talks to | The operator keeps these ports on a trusted network. |
| Operator input: command files for `read`, VM configuration, `qemu-append` and `qemu-override`, VNC playback files, vmbetter configurations and overlays, the powerbot configuration, the miniweb password file, the `launch.mm` of a saved namespace, the state files that minimega writes in the base directory, and each new disk image, container file system, and archive | It is the same as an operator command. |
| The host programs that minimega uses: see "Dependencies" below | They are part of the host. |

A client with its own users, such as phēnix, must check their values before
it sends a command: minimega does not know those users. When only the command
sender controls a command argument, a missing quote or check of it is a
reliability defect and not a security defect.

## Untrusted parties

| Party | Input that it controls | Code that reads the input (examples) |
|---|---|---|
| A guest and each user in it, root included. A client of `cc listen` acts as a guest. | Each program in the guest, miniccc included. miniccc messages (responses, files, hostname, addresses, tags, pipe data, tunnel requests) and `cc mount` messages. The screen, the serial output, and the network frames. The display and console of an Android VM. Requests to a dnsmasq on a host tap. | `internal/ron`, `internal/minitunnel`, `internal/vnc`, `internal/bridge`, `internal/gonetflow`, `internal/nscapture`, `cmd/minimega/cc*.go`, `cmd/minimega/android*.go`, `cmd/miniweb/android_display.go` |
| A user in a guest who is not root | The socket, pipes, and files of miniccc in the guest, and the minirouter socket in a router VM. | `cmd/miniccc`, `cmd/minirouter` |
| The content of a used image | The files and links in a disk image or a container file system that a guest has started from, also in a snapshot or a copy of it, and the names of its backing files. The disks and the memory states that `vm save`, `vm snapshot`, `vm migrate`, and `ns save` write. Capture files, and the recordings that minimega makes of a guest screen. | `cmd/minimega/disk.go`, `cmd/minimega/container.go`, `cmd/rfbplay`, `cmd/nfcat` |
| A web client of miniweb | Each part of a request, also a request that another site makes in the browser of a user with a login. | `cmd/miniweb`, `web/js` |
| Another user of the host | The files that this user can make in a shared folder such as `/tmp`, and each minimega file, socket, and port that this user can open. | `cmd/minimega/main.go`, `cmd/minimega/command_socket.go`, and each tool that writes a temporary file |
| The author of a pull request from a fork | The content of the pull request, which the repository workflows build and test. | `.github/workflows/` |

A value keeps the trust of the party that made it. A guest tag stays a guest
value in a state file, in a saved namespace, and in a message from a mesh
peer, and the output of a host program such as QEMU can carry guest data.

## Security defects

When an untrusted party gets one of these effects, the finding is a security
defect. Fix it.

- **Host files.** The party reads or writes a file outside the folder that
  minimega gives it. Examples are a guest file name that leaves the response
  folder, and a link in a used image that makes `disk inject` write on the
  host. A guest can write its response folder, its own disk, its container
  root, and the volumes that the operator gave it, and can read the files
  folder. The folder of a used image is the image mount or the container
  root. The folder of a web client is the files folder.
- **Host commands.** Text from the party changes the meaning of a command, a
  QEMU argument, or a script. Guest data makes a host command act on the
  wrong process. Guest data in a pipe changes a command through a helper in
  `cmd/plumbing/`.
- **Host network.** A guest reaches an address or a service of the host that
  the operator did not open to it.
- **VLAN separation.** A guest sends or receives frames on a VLAN, a bridge,
  or a mirror that the operator did not connect it to, also a VLAN of a
  different namespace.
- **The container boundary.** A program in a minimega container leaves its
  file system, namespaces, or cgroup, or gets a capability or a device of the
  host. The default capabilities, namespaces, and device rules are in this
  class.
- **Denial of service.** A guest stops minimega, makes it hang, or blocks one
  command or the service of minimega to a different VM. Examples are a
  message that minimega cannot parse, a state write that the guest can make
  fail, and a use of host memory, disk space, or processes with no limit. A
  guest that uses the CPU, memory, and disk size that the operator configured
  for it is not a defect. Neither is the host disk space that command output
  and files from `cc recv` use: they have no size limit by design. The same
  effects are a security defect for a web client and for another user of the
  host. For a user of the host, the effect must come through a file, a socket,
  or a port of minimega: use of the memory, the CPU, the disk, or the
  processes of the host that each user has is out of scope. An image or an
  archive that stops only the command that reads it is a reliability defect,
  also a used image.
- **Rights on the host.** Another user of the host gets the rights of
  minimega, or reads or changes experiment data. Examples are a socket or a
  file that each user can open, and a temporary file in a shared folder that
  another user can make first. A file that minimega writes at a path from a
  command, such as a capture, a recording, a screenshot, or a saved namespace,
  gets its mode from the umask, and the operator chooses the folder or the
  files folder: a finding about its mode is hardening.
- **Other namespaces.** The party reads or changes a VM or a file of a
  namespace that it is not in. A name from input, such as `..`, selects a
  folder that it must not select. A namespace limits a guest, and a web
  client of a miniweb with `-namespace` that cannot reach a `-console` path,
  but not a command sender or a mesh peer. All namespaces share the files
  folder.
- **Identity of a VM.** A guest gets the commands or the files of a different
  VM, or changes what minimega records for a different VM. The documented
  exception is `cc listen`, which accepts each client that gives a VM UUID.
- **The browser of a web user.** Text from a guest or from a file runs as
  script in the browser. A request from another site uses the login of a user
  to change state. A login gets past the path rules of the password file.
  Requests start processes with no limit.
- **The terminal of the operator.** Guest text that minimega prints makes that
  terminal act, for example through a control sequence. The output of a guest
  command (`cc responses`) and a console are the exceptions: they are guest
  text by request, which is documented design.
- **The agents in a guest.** A user of a guest who is not root uses the rights
  of miniccc or minirouter (root in the stock Linux images), or stops the
  agent, through the socket, the pipes, or the files of the agent. A user of
  the host who is not trusted does the same by a path other than a connection
  to a port that is open by design. A user who only uses up the memory, the
  CPU, the disk, or the processes of the guest is not in this class. By
  documented design, miniccc in TCP mode does not check the server: a party
  other than a user of the host that answers at the address of the server
  gets the rights of the agent. What the host tells an agent to do, and what
  root in a guest does to the agent of that guest, are out of scope.
- **Network separation.** A firewall rule that minirouter sets does not do
  what the command says, so a guest reaches a network that the operator closed
  to it.
- **Secrets.** minimega or one of its tools copies a password or a key that it
  handles to a place that the operator did not choose and an untrusted party
  can read, for example a temporary file in a shared folder, a file below the
  files folder, or a response to a guest or to a web client. What the operator
  puts in an image, an inject, or a command is not in this class: do not
  search it for secrets (see "Secrets of the operator"). A copy to a place
  that no untrusted party can read is a reliability defect.
- **Build and release.** A pull request from a fork gets a secret or a write
  token of the repository, or changes a published package or image.

A change under review must not add a weakness of these kinds. When a review
finds one in the change, also one of low severity, fix it in the same pull
request.

Findings in miniweb have a low priority.

## Findings that are not security defects

The first two entries are documented design. Each other entry is out of
scope, unless it names a different label.

**Documented design.** [Security considerations](../security.md) describes
each of these:

- The command socket, the mesh, the VNC and console ports, the ports of an
  Android VM, and `cc listen` have no authentication and no encryption.
  miniweb without `-passwords` has no authentication. A miniccc that does not
  check its server is in the class "The agents in a guest".
- miniweb with `-console` gives the full command line through each one of the
  paths `/console`, `/command`, and `/commands`, to each visitor that the
  password rules do not stop. Access past a rule is a security defect.
- The miniweb password rules match a path by its prefix, and a path with no
  rule needs no password. Without `-namespace`, the `namespace` parameter of a
  request selects each namespace.
- A guest can read each file below the files folder, also the responses of
  other VMs. A secret that minimega copies there is in Secrets.
- `cc filter` matches on values that the guest sets, and minimega stores those
  values unchanged. What their display does is in the classes of the browser
  and of the terminal. A tunnel that the operator makes gives a guest a path
  to what the host can reach.

**Other intended behavior.**

- The NetFlow collector listens on each address of the host.
- `clear all` clears the namespaces of all nodes.
- Each port that is open by design answers on the loopback address too: the
  mesh port, the VNC and console ports, the ports of an Android VM,
  `cc listen`, the tunnel and relay ports, the NetFlow port, miniweb, and the
  ports of `rond` and `rfbplay`. Another user of the host who connects to one
  gets what the port gives by design. The mesh port gives each command, so
  judge that user there as a mesh node. At each other port, an effect past
  what the port gives, such as a stop of minimega through the VNC port, stays
  a security defect.
- With no password file, miniweb acts on each request that reaches it, also a
  request that another site makes in a browser on the management network.
- A guest uses what the operator gave it. Examples are a host tap with an
  address (each open port of the host answers there too), a port on VLAN 0 or
  on a trunk, a route or a NAT rule on the host, a container volume, and a
  hotplug device.
- A guest can read and write each pipe of its namespace.
- Clear text and no check of the peer are design on the management network.
  Examples are `deploy` without a check of the SSH host key, telnet to a PDU,
  and HTTP basic authentication without TLS.
- `rond` and the HTTP port of `rfbplay` have no login by design. A client of
  `rond` is judged as a guest.

**A trusted party as the attacker.** When minimega does what a trusted party
told it, the finding is out of scope. Examples are `cc send` of a large file,
which can end miniccc in a VM with little memory, and `shell`, `background`,
`read`, `deploy`, and `vm config qemu-append`: a sender that can run them
needs no other defect. When minimega fails on the input of a trusted party,
such as a command argument with no check or a bad message of a mesh node,
report a reliability defect.

**New images and archives.** A new image, container file system, or archive is
operator input, and bad content in it is a reliability defect, such as a
`tar:` archive with no single top-level directory. minimega cannot tell a new
one from a used one. So when a guest can write the same content in a used one,
such as a file, a link, or a file mode, judge the finding for the used one.
This applies to the `disk` commands, to the start of a VM or a container, and
to an archive or a copy of a used file system.

**Guests on one network.** What a guest does to a different guest on a network
that the operator connected both to, such as ARP spoofing or a false DHCP
server, is part of the experiment. An effect on minimega or on the host stays
a security defect.

**The Docker container of minimega.** The Compose file in `docker/` runs
minimega and miniweb in one privileged container on the host network. It is
not a security boundary: minimega in it has root on the host. A finding about
its isolation, such as too many capabilities, is hardening. Do not confuse it
with a minimega container, which is a guest.

**protonuke and image configurations.** protonuke is a traffic generator that
runs in guests, and only the VMs of an experiment reach it. The
configurations and overlays in `misc/vmbetter_configs/` decide what an image
holds and starts, and the operator chooses them.

**Secrets of the operator.** A finding that a secret of an image build or of
the provisioning of a guest is readable in the image, the build files, or the
guest is out of scope. Examples are a password or a key in a vmbetter
configuration or overlay, in the output of `passwordify`, and in a file that
`disk inject` puts into an image. A secret in a command is also the operator's
to protect: the command history and the log hold the command as given.

**Build scripts.** A finding in a build script that a person runs, such as a
download with no check, is hardening. The workflows and published packages
are in Build and release.

**Dependencies.** A vulnerability in a Go module or the standard library gets
an update, not a finding: the `govulncheck` workflow reports them. The same
applies to the host programs and kernel code that minimega uses: QEMU and
KVM, Open vSwitch, dnsmasq, `qemu-img`, `qemu-nbd`, `tar`, the file system
drivers, and the Android emulator. It also applies to the JavaScript
libraries in `web/`, the packages of the Docker image, and the programs of
other projects in an image, such as dnsmasq and BIRD in a router VM. How
minimega starts such a program, for example as root with no sandbox, is
hardening. Untrusted text in its arguments stays in the class Host commands.

**Hardening.** A change that adds protection but closes no path from an
untrusted party is hardening. Open an issue for it. Do not make it a
condition for the pull request under review.

## Reliability defects

A defect that is not a security defect can still lose data or stop an
experiment. Examples are a defect that needs a trusted party, and an effect
of an untrusted party that is not in the list of security defects. Report it
as a reliability defect, with no security label and with the same detail as
other defects: the input, the code, and the effect.

## Judge a finding

1. Name the party that controls the input. Follow the value back to where it
   enters minimega: a guest message, a web request, a file in an image, a file
   in a shared folder, or a command. For a leak, the party is the one that
   gets the data.
2. If an entry of "Findings that are not security defects", or an exception
   in a class, covers the finding, it gives the label, or says how to judge
   the finding.
3. If step 2 gives no label, the party is not trusted, and the effect is in
   the list of security defects, report a security defect with the party, the
   entry point (`file:line`), the path of the value, and the effect.
4. If no step gave a label, the finding is not a security defect. If it is
   still a defect, report a reliability defect or hardening. If the list
   misses a class, propose the class to a maintainer.

When two parties can control the same value, judge the finding for the party
with less trust: the operator sets a VM name in a command, and a web client
sets it in a URL.

## Report and fix a security defect

minimega has no private channel for reports. Report a security defect in a
normal bug report, or fix it in a normal pull request, with a test that fails
without the fix.
