---
description: Run miniccc in guests, and use the command and control (cc) API to run commands, transfer files, open TCP tunnels, and mount filesystems.
---

# Command and Control (cc)

The command and control (cc) API has two halves: the `cc` commands in minimega
and the miniccc agent inside each guest. Use it to run programs on
VMs, move files in and out, open TCP tunnels through VMs, and mount their
filesystems on the host.

Each VM needs miniccc in its image. The stock vmbetter configurations
`miniccc.conf` and `miniccc_container.conf` build such images. See
[Building images with vmbetter](vmbetter.md).

## How it works

Every VM with `vm config backchannel true` (the default) gets a dedicated
channel to the minimega instance that runs it, so the guest needs no IP
address.

```mermaid
flowchart LR
  subgraph host [minimega host]
    mm[minimega]
    files["-filepath directory"]
    resp[miniccc_responses]
  end
  subgraph kvm [KVM guest]
    c1[miniccc]
  end
  subgraph ctr [container guest]
    c2[miniccc]
  end
  subgraph tcp [any guest]
    c3[miniccc]
  end
  mm ---|"virtio-serial (/dev/virtio-ports/cc)"| c1
  mm ---|"UNIX socket (/cc)"| c2
  mm ---|"TCP (cc listen, miniccc -parent)"| c3
  files -->|cc send| mm
  mm -->|cc recv| resp
```

minimega queues commands and delivers them in creation order. A command stays
queued until you delete it, so a VM that you launch later also receives it.

Each namespace has its own cc server, commands, filter, prefix and responses.
In a namespace, a connection to minimega can also have
[a filter of its own](#filters-and-connections).

## Running miniccc

miniccc is a single static binary for Linux and Windows:

| Flag | Meaning |
|---|---|
| `-serial <device>` | Connect over the virtio-serial port instead of TCP. |
| `-parent <host or path>` | Host running minimega (TCP) or socket path (`-family unix`). |
| `-port <n>` | TCP port to connect to (default 9002). |
| `-family tcp\|unix` | Dial family for `-parent` (default `tcp`). |
| `-path <dir>` | Where miniccc keeps its state, received files and, on Linux, its PID file (default `/tmp/miniccc`). |
| `-uuid <uuid>` | Override the UUID that the client reports. |
| `-pipe <name>` | Attach standard input and output to a minimega named pipe, then exit (Linux only). |
| `-tag <key> <value>` | Set a VM tag through a running miniccc, then exit (Linux only). |
| `-level`, `-logfile`, `-v` | Logging, as for every minimega tool. |
| `-version` | Print the version and exit. |

### Serial (KVM guests)

The stock miniccc image starts the agent from its init script:

```bash
/miniccc -v=false -serial /dev/virtio-ports/cc -logfile /miniccc.log &
```

If miniccc cannot connect, it tries again every 15 seconds for up to two hours,
and then it exits with an error.

### UNIX socket (containers)

The init of the container image runs:

```bash
miniccc -family unix -parent /cc -logfile /miniccc.log
```

### TCP (any guest)

TCP mode is for guests that cannot use the serial device, such as bare-metal
nodes. The guest must reach the minimega host over a routable path (see
[Host networking](networking.md)). Start a listener, on a different port in
each namespace:

```minimega
cc listen 9002
```

Then run miniccc in the guest, with `-port` for a port other than 9002:

```bash
miniccc -parent 10.0.0.1
```

minimega rejects a UUID that matches no VM in the namespace with
`unregistered client`. A guest without a DMI UUID must pass `-uuid`.

!!! warning "TCP mode is not authenticated"
    A TCP listener accepts any client that knows a valid VM UUID. See
    [Security considerations](security.md).

### Windows service

`miniccc.exe -install auto-start` (or `manual-start`) registers a Windows
service named `miniccc`. The service runs `miniccc.exe -serial \\.\Global\cc`
with the `-logfile` and `-level` values that you passed.
[Windows guests](windows.md) describes the full guest setup.

!!! warning "Keep miniccc and minimega at the same version"
    If the builds differ, minimega logs
    `mismatched miniccc version on <hostname>: <revision>` and continues, and
    commands can be dropped or misreported. Rebuild your images, or use
    [automatic updates](#automatic-updates).

## Clients

Clients report their UUID, hostname, OS, architecture, IPs and MACs on every
heartbeat.

```minimega title="clients.mm"
--8<-- "articles/cc/clients.mm"
```

[Download this example](cc/clients.mm){ download="clients.mm" }

### Automatic updates

When miniccc connects to minimega, it can update itself. If a miniccc binary in
the files directory of minimega differs from the client binary, minimega then
serves that binary.

| Task | How |
|---|---|
| Turn updates on | Enable this per namespace with `cc auto-update true`. |
| Turn updates off | Disable it with `cc auto-update false`. |
| Show the setting | Run `cc auto-update` to show the current setting. |
| Change the binaries | One host has the binaries, and the other hosts in the namespace have copies. To change the binaries, first remove the old copies from the files directory on the other hosts. Then run `cc auto-update true` again. |
| Keep a fixed version in a VM | To keep a fixed miniccc version in a VM, mount the folder that contains the miniccc binary as read-only. The client then does not have the `auto-update` capability. |

Only a client that has the `auto-update` capability can update. The
`capabilities` column of `cc clients` shows the capabilities of each client.
Older miniccc binaries do not have this capability, and you must update them
manually. For each of these clients that runs a different revision, minimega
logs a warning.

For each client, minimega looks for these file names in this order:

1. `miniccc-<os>-<arch>`, for example `miniccc-linux-arm64`. On Windows, add
   the `.exe` extension, for example `miniccc-windows-amd64.exe`.
2. `miniccc`, or `miniccc.exe` for a Windows client. minimega does not use
   this name when the client architecture differs from the host architecture.

For each name, minimega looks in the namespace subdirectory of the files
directory first, and then in the files directory. When minimega does not find
a binary for a client, it logs a warning and does not update the client.

When you run `cc auto-update true`, each host in the namespace gets the miniccc
binaries over the mesh, as `cc send` gets files. Put the binaries in the files
directory of one host before you run the command. If no host has a miniccc
binary, the command fails and the setting does not change.

minimega holds commands for a client during its update. If the client does not
connect again in two minutes, minimega logs a warning and sends the commands.

A miniccc Windows service exits after it installs the update. The service
recovery action that `miniccc.exe -install` sets then starts the new binary.

!!! warning "The update kills running commands"
    The update kills every command that miniccc runs. This includes background
    processes from `cc background` and commands from `cc exec` that have not
    finished.

## Executing commands

`cc exec` queues a command for every client that matches the current filter.
Quote arguments that contain spaces or characters that minimega otherwise
interprets. Read the response with `cc responses`:

```minimega title="exec.mm"
--8<-- "articles/cc/exec.mm"
```

[Download this example](cc/exec.mm){ download="exec.mm" }

The examples assume an empty command list. Otherwise, use the ids that
`cc commands` shows.

### Background commands

`cc background` starts a program and does not wait for it to exit. Background
commands record no exit code, and miniccc does not keep their output unless you
connect it to a [pipe](#plumbing).

### Once-only commands

minimega sends a plain command again to a client that reconnects after a
reboot. A `cc exec-once` or `cc background-once` command goes only once to each
matching client, including a client that connects after you post the command:

```minimega
cc exec-once shutdown -r now
```

### Process control

You can list and kill the processes that miniccc starts. A kill reaches the
process and the processes in its process group (Linux only).

```minimega title="process.mm"
--8<-- "articles/cc/process.mm"
```

[Download this example](cc/process.mm){ download="process.mm" }

A `cc process kill` or `cc process killall` command does not wait for a command
that is still running. If minimega sends it in the same message as an earlier
command that starts a program, it waits for that command. Otherwise it runs at once. A
separate kill can then run before a `cc background` command starts, and it finds
nothing to kill. Before you send a separate kill, run `cc process list` and
confirm that the job is there. A kill of a process that already runs never
waits. The commands that the server sends after a kill start after the kill
ends.

### Command time limit

miniccc runs one foreground command at a time. If a foreground command does not
end, miniccc does not start the next command. The rule also holds when the
connection drops.

To stop a command that does not end, add a `timeout` option before the command.
The value is a duration such as `30s` or `5m`. A background command does not
block the next command, but it can have a time limit too:

```minimega
cc exec timeout=30s /usr/bin/program
cc background timeout=1h /usr/bin/program
```

When the time is up, miniccc kills the command and the processes that it
started, if they are in its process group (Linux only). A process that left the
group, for example with `setsid`, stays alive. The response of a foreground
command has the exit code `-1` and a note in `stderr`. Without `timeout`, there
is no time limit.

The time limit stops when the command ends. It does not apply to a process that
the command started and left in the background, such as a daemon. There is one
exception. A foreground command can end before its time limit while a process in
its process group keeps the output open. If the time is up during that wait,
miniccc kills the process, and the exit code is `-1`.

A miniccc client that predates this option ignores it.

### Command output

These rules apply to the output of a command:

| Case | What miniccc does |
|---|---|
| A process keeps the output open | A command can end while a process that it started keeps the output open. A daemon does this. miniccc then waits 5 seconds for the output, returns the exit code of the command, and adds a note to `stderr`. This is true when the command exits with an error too, and when the output goes to a pipe. |
| A stream does not go to a pipe | miniccc keeps the first 4 MiB of `stdout` and the first 4 MiB of `stderr` of a foreground command, for each stream that does not go to a pipe. When it drops the rest of a stream, it adds a note to the response. |
| A stream goes to a pipe | It sends the output of a stream that goes to a pipe to the pipe and does not keep it. A line in such a stream can be at most 1 MiB long. After a longer line, miniccc drops the rest of that stream, and the exit code does not show it. |

On Linux, each command runs in its own process group. A signal to the process
group of miniccc does not reach the commands.

### User sessions

On Windows, miniccc normally runs as a service, so a command cannot show a
window to the logged-in user. To run a command in the desktop session of that
user, add a `session` option:

```minimega
cc exec session=user whoami
cc background session=user charmap.exe
cc background session=elevated regedit.exe
```

| Option | Effect |
|---|---|
| None | Commands run as the user running miniccc. |
| `session=user` | On Windows, `session=user` runs the command as the logged-in user, with that user's environment and profile. |
| `session=elevated` | The same as `session=user`, with the administrator rights of the user. |

The command fails if:

- no user is logged in
- `session=elevated` is used and the user is not an administrator
- miniccc is not running as the LocalSystem service

On Linux, miniccc ignores the session option. A miniccc client that predates
this option ignores it and runs the command as usual.

Microsoft Store applications start only from a process that already runs in the
session of the user. Launch them through a shell:

```minimega
cc background session=user cmd /c start notepad
```

### Testing connectivity

`cc test-conn` asks the guest to connect to a TCP or UDP endpoint. miniccc
writes `<host>:<port> | pass` or `| fail` to the stdout of the command. A UDP
test needs a base64-encoded probe packet that provokes a reply, or it fails.

```minimega
cc test-conn tcp 10.0.0.68 443 wait 10s
```

## Responses and exit codes

minimega stores each response under its files directory, `/tmp/minimega/files`
by default:

```text
<filepath>/[<namespace>/]miniccc_responses/<command id>/<client uuid>/
```

The directory has the files `stdout` and `stderr`. An empty file is not
written. The directory also has the file `exitcode` for a foreground command
or a failed file transfer.

`cc exitcode <id> <vm>` prints the exit status on one client. A status of `-1`
means one of these:

- The program did not start.
- The [time limit](#command-time-limit) stopped the command.
- A [file transfer](#file-transfer) failed.

Responses accumulate until you remove them:

```minimega
cc delete response 3
cc delete command all
clear cc responses
```

## File transfer

### Sending files

Files that you send with `cc send` must be under the `-filepath` directory of
minimega, `/tmp/minimega/files` by default. You can use globs. Put a script
`setup.bash` there:

```bash
#!/bin/bash
echo "hello cc!"
```

Then send and run the script:

```minimega title="send.mm"
--8<-- "articles/cc/send.mm"
```

[Download this example](cc/send.mm){ download="send.mm" }

On the guest, files go to `<path>/files/`, `/tmp/miniccc/files` by default,
under the same relative path. These rules apply to repeated and failed
transfers:

| Case | What happens |
|---|---|
| The client already has the file | If a file already exists on the client, an updated client sends its size and SHA-256 hash with the request. An updated server sends the file only when its copy differs. A new copy replaces the old copy after it is complete. |
| The server is older | An older server always sends the full file. |
| The client is older | An older client does not ask for a file that it already has, so it keeps its old copy, even when the file changed. |
| The transfer fails | If a transfer fails, an updated client puts the error in the response and does not run the command that has the same 'send' files. A separate `cc exec` is a different command. It still runs and can use an old copy of the file. |

### Receiving files

`cc recv` copies a path or a glob from the guest into the response directory of
the command, under the full guest path. This script, `collect.bash`, writes a
file that we then fetch:

```bash
#!/bin/bash
ip address > /var/log/inventory.out
```

```minimega title="recv.mm"
--8<-- "articles/cc/recv.mm"
```

[Download this example](cc/recv.mm){ download="recv.mm" }

### Mounting a guest filesystem

`cc mount <vm> <path>` mounts the root filesystem of a VM on the host. The
mount point must already exist, and minimega must run as root.

```minimega title="mounts.mm"
--8<-- "articles/cc/mounts.mm"
```

[Download this example](cc/mounts.mm){ download="mounts.mm" }

Unmount before you kill or stop the VM.

## Prefixes

A prefix names the commands that you issue after it. Use the name in place of
an id with `cc responses` and `cc delete`.

```minimega title="prefix.mm"
--8<-- "articles/cc/prefix.mm"
```

[Download this example](cc/prefix.mm){ download="prefix.mm" }

## Filtering clients

`cc filter` sets `key=value` pairs that a client must match for the commands
that you issue afterwards. Commands that are already queued keep their filter.

```minimega title="filter.mm"
--8<-- "articles/cc/filter.mm"
```

[Download this example](cc/filter.mm){ download="filter.mm" }

| Key | Matches |
|---|---|
| `uuid`, `hostname`, `arch`, `os`, `mac` | What the client reports. |
| `ip` | A single address or CIDR notation. It matches any address of the client. |
| `tag=key:value` | A VM tag, named explicitly. |
| Any other key | A column of `vm info` (`name`, `vlan`, `state` and so on), or else a VM tag. The value must equal the whole cell of the column. For example, the `vlan` cell is `[DMZ (101)]`, so `vlan=DMZ` matches no client. |

Several pairs combine with AND:

```minimega
cc filter os=windows ip=10.0.0.0/24
cc filter name=webserver
cc filter tag=role:server
```

### Filters and connections

The filter that `cc filter` sets belongs to the connection that set it, in the
namespace where it was set. A connection is one `minimega -attach` session, one
Python client, or any other program that keeps the command socket open. Two
connections can each set a filter and send commands at the same time: each
command uses the filter of its own connection, and `clear cc filter` on one
connection does not change the other.

`clear cc filter` is also a filter of the connection's own: after it, the
commands of the connection go to every client, whatever filter another
connection sets, until the connection sets a filter again. `clear cc` clears
the filter too, and puts the connection back as it was when it connected: it
uses the shared filter that is described next.

A connection that has not set or cleared a filter in a namespace uses the
filter that any connection set most recently in that namespace. This keeps
separate `minimega -e` commands working, because each one is a new connection:

```bash
sudo minimega -e cc filter ip=10.0.0.0/24
sudo minimega -e cc exec hostname
sudo minimega -e clear cc filter
```

Commands that share a filter this way can still change it under each other,
and a filter that a program sets and does not clear stays as the shared filter
after the program disconnects. A program that sends a command to specific
clients should not rely on it. Use [`cc with-filter`](#filtering-one-command)
instead.

`cc filter` without arguments shows the filter that the connection uses. When
the connection has its own filter, the response is one row from the host that
the connection is to, because the other hosts of the namespace do not keep it.

### Filtering one command

`cc with-filter` sends one command to the clients that match the filter in the
command itself. It does not use or change the filter from `cc filter`, so no
other connection can change which clients get the command:

```minimega title="with-filter.mm"
--8<-- "articles/cc/with-filter.mm"
```

[Download this example](cc/with-filter.mm){ download="with-filter.mm" }

The filter is one argument. To filter on more than one field, put the fields
in quotes. The filter `all` matches every client, which is useful when a
filter is set and one command must ignore it. minimega uses the filter as you
write it, and does not expand environment variables in it. A `uuid`,
`hostname`, `arch`, `os`, `ip`, or `mac` with no value is an error, because it
would match every client.

`cc with-filter` works with the commands that go to clients: `send`, `recv`,
`exec`, `exec-once`, `background`, `background-once`, `process kill`,
`process killall`, `log level`, `rtunnel`, and `test-conn`. `cc commands` shows
the filter of each command.

!!! note "Upgrade all hosts of a cluster together"
    A connection that has its own filter sends its commands to the other hosts
    of the namespace as `cc with-filter` commands. A host that runs a version
    of minimega without `cc with-filter` rejects them as invalid commands.

## Tags

On Linux, a guest can push key/value tags to minimega through a running
miniccc:

```bash
miniccc -tag role webserver
```

The pair then appears in the `tags` column of `vm info`, where filters and
`vm tag` can use it.

## TCP tunnels

`cc tunnel` is the equivalent of `ssh -L`. It opens a listening port on the
cluster host that runs the VM. minimega forwards the port through the guest to
a host and port that the guest can reach. This gives you a way into a VM that
has no network.

!!! warning
    The port listens on every address of that host with no authentication, so
    anyone who reaches it reaches the destination.

```minimega title="tunnels.mm"
--8<-- "articles/cc/tunnels.mm"
```

[Download this example](cc/tunnels.mm){ download="tunnels.mm" }

`cc rtunnel` is the `ssh -R` counterpart. Every client that matches the current
filter listens on the source port, and its cluster host connects to the
destination:

```minimega
cc rtunnel 4444 myserver 80
```

`cc rtunnel list` shows the reverse tunnels that are open on each client, or
only on the VM that you name.

## Plumbing

To attach a command's standard streams to minimega named pipes, prefix it with
`stdin=`, `stdout=` and `stderr=` pairs. See [Plumbing (pipes)](plumbing.md).

```minimega title="plumber.mm"
--8<-- "articles/cc/plumber.mm"
```

[Download this example](cc/plumber.mm){ download="plumber.mm" }

## Client logging

`cc log level <debug|info|warn|error|fatal>` changes the log level of every
client that matches the current filter.

## See also

- [Plumbing (pipes)](plumbing.md)
- [Windows guests](windows.md)
- [File management](file.md)
- [Security considerations](security.md)
- [Troubleshooting](troubleshooting.md)
- References:
    - [`cc`](../reference/minimega.md#cc)
    - [`cc mount`](../reference/minimega.md#cc-mount)
    - [`clear cc`](../reference/minimega.md#clear-cc)
    - [`vm config backchannel`](../reference/minimega.md#vm-config-backchannel)
