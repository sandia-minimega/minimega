---
description: Find out what the command socket, the mesh, VM consoles, miniweb, and miniccc expose, and decide where to put the security boundary.
status: new
---

# Security considerations

minimega is built to run experiments on hosts that you control, on a management
network that you trust. It has almost no internal access control: whoever can
reach one of its interfaces can do everything that minimega can do, and
minimega runs as root. Before you put a minimega host on a shared network or
give other people access to it, read what each interface exposes and decide
where to put the security boundary.

## minimega runs as root

minimega needs root to create taps and bridges, drive KVM, mount guest
filesystems and manage cgroups. The systemd unit in `misc/daemon/` starts the
daemon as root.

Anything that can issue commands to minimega therefore has root on the host:
`shell` and `background` run arbitrary host programs, `cc mount` mounts
filesystems, `disk` writes images, and `read` executes command files.

## The command socket

Every client of the daemon talks to the UNIX socket `<base>/minimega` (default
`/tmp/minimega/minimega`) with an unauthenticated JSON protocol. The clients
include `minimega -e`, `minimega -attach`, miniweb, the Python bindings and
phēnix. Filesystem permissions are the only control on the socket.

minimega creates the base directory with mode `0770`. The `.deb` and `.rpm`
packages create a system user and group named `minimega`. After startup, the
systemd unit runs `chgrp -R minimega` and `chmod -R g=u` over the base
directory, and sets the setgid bit on the base directory and on the socket.
Members of the `minimega` group can therefore use the socket without `sudo`.

Membership in that group gives root on the host. The same applies to the base
directory as a whole, which holds the QMP and serial sockets of each VM (they
give control of the VM) and the response files that miniccc writes.

## The mesh

Cluster nodes find each other by UDP broadcast and connect over TCP port
9000 (`-port`). The handshake exchanges a node name, a solicitation flag and
the version string, with no authentication and no encryption. A host that can
reach the port can join the mesh: `-context` limits only the discovery by
broadcast, and a direct `mesh dial` ignores it. Any member can then run
commands on any other member with `mesh send`.

Keep the mesh on an isolated management network. `deploy` copies the binary and
starts remote nodes over SSH with the credentials of the user who runs it.

## VM consoles

For each KVM VM, minimega opens a TCP listener on all of the addresses of the
host, on a random port that the `vnc_port` column of `vm info` shows. It
proxies the listener to the VNC socket of QEMU, and it starts QEMU with VNC on
a UNIX socket and no VNC password. Anyone who can reach the addresses of the
host can therefore open the console of any VM, watch it and type into it. For
each container, minimega opens a TCP listener for the console in the same way,
on the port in the `console_port` column. A host firewall that admits only the
management network to those ports mitigates this. A Firecracker VM has no VNC
or console port.

## Firecracker VMs

The Firecracker jailer runs the virtual machine monitor (VMM) of each
Firecracker VM in its own chroot, cgroup, and network namespace, with a seccomp
filter. Each VMM has its own user ID, and none runs as root. The configuration
of the VM names the `firecracker` and `jailer` binaries, and minimega starts
the jailer as root. The group and other users must therefore not have write
access to the binaries, to `-firecracker-dir`, or to their parent directories.
See [Firecracker VMs](firecracker.md#host-requirements).

## miniweb

miniweb serves HTTP on `:9001` by default, on all addresses. Without
`-passwords`, it requires no login. A visitor can then list VMs and hosts,
start, stop, kill and launch VMs, download any file under the `-filepath`
directory of minimega, and connect to VM consoles. With
`-console <path to minimega>`, miniweb also exposes:

- `/console`, a browser terminal that runs `minimega -attach`. It gives the full
  CLI, with `shell`.
- `/command`, which runs a POSTed minimega command and returns the result.
- `/commands`, which runs a POSTed JSON list of minimega commands.

Without `-console` those three paths return `501 Not Implemented`.

Authentication is HTTP basic auth against a JSON password file of
bcrypt-hashed entries, each scoped to a URL path prefix. `-bootstrap` writes
the file interactively, and requires `-passwords` to say where.

A rule applies to every path that starts with its string. A rule for `/` covers
the whole site. A rule for `/vm/webserver/` limits a user to the VMs with the
name `webserver`, in any namespace. Without the final `/`, the rule also
matches `/vm/webserver2`. A path that matches no rule needs no password, so
also keep a rule for `/`.

Basic auth sends the password with every request, so enable TLS with `-cert`
and `-key`. miniweb needs both flags, and reports a startup error if you give
only one.

`-namespace <name>` pins every command miniweb issues to that namespace and
disables the namespaces pages. Without that flag, the `namespace` query
parameter on any request selects the namespace. A per-path password rule
therefore cannot limit a user to one namespace.

The Docker image's start script launches miniweb on `0.0.0.0:9001` with no
password file. See [miniweb](miniweb.md) and [Running in Docker](docker.md).

## miniccc and the guest

The agent executes whatever minimega sends it, as the user that the agent runs
as: root in the stock Linux images, and `LocalSystem` when you install the
agent as a Windows service. The host can run any program, read and write any
file, open tunnels in both directions and change the log level of the agent.
`cc mount` serves `/`, or the system drive on Windows, read/write. The channel
has no authentication or encryption in either direction.

Which side can reach the channel is what matters:

- minimega creates the virtio-serial port, the container UNIX socket, and the
  UNIX socket of the vsock device of a Firecracker VM. They exist only on the
  host, so nothing on the experiment network can reach them.
- `cc listen <port>` opens a TCP listener on all of the addresses of the host.
  It accepts any connection that presents the UUID of a VM in the namespace,
  and `vm info` and every guest show UUIDs. If something other than a guest
  that you trust can reach the listener, do not use TCP mode. We recommend a
  tap on an isolated VLAN instead of a management interface.

Data flows upward too. Hostname, addresses, tags and command output come from
the guest, and minimega stores and displays them unchanged. `cc filter` matches
on them, so a guest that changes its hostname can change which commands it
receives. minimega limits what each client can send (see
[Client limits](cc.md#client-limits)).

`cc tunnel` opens a listener on the minimega host that reaches whatever the
tunneling guest can reach. A working reverse tunnel can give guests a path to
whatever the host can reach. By default, a guest can also ask minimega for such
a tunnel, except for the guest of a Firecracker VM. To refuse these requests,
set `vm config cc-policy strict` (see
[Tunnel requests from the guest](cc.md#tunnel-requests-from-the-guest)).

Treat the host as part of the experiment boundary, and keep it isolated.

## Files

The `file` API serves the `-filepath` directory (`/tmp/minimega/files` by
default) to every node in the mesh. `cc send` serves it to guests, and miniweb
serves it to visitors under `/files/`. Keep only files in that directory that
the least trusted of those readers can read. minimega stores responses and
files received from guests under `miniccc_responses` in the same tree.

## Passwords in images

Images that vmbetter builds carry whatever credentials their configurations and
overlays set. `passwordify` rewrites an initramfs: it runs `passwd` in a chroot
to set the password of root, and installs an `authorized_keys` file for root
from `-keys`.

By default (`-passwordless=true`), `passwordify` also generates an SSH key pair
inside the image and adds the public half to `authorized_keys`. Every VM that
boots from that initrd then trusts the same private key and can log into every
other VM as root. If you do not want this, pass `-passwordless=false`:

```bash
passwordify -keys ~/.ssh/id_ed25519.pub -passwordless=false in.initrd out.initrd
```

## See also

- [Running minimega](running.md) for the systemd unit and base directory.
- [miniweb](miniweb.md) for the password file format.
- [Command and Control (cc)](cc.md) for the transports.
- [Cluster setup](cluster.md) for the mesh.
- [Building images with vmbetter](vmbetter.md).
- [AI agents](ai-agents.md) for the access to give a coding agent.
