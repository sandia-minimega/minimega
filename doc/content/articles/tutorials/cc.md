---
description: Learn the command and control (cc) API through examples of miniccc, commands, file transfers, client filters, TCP tunnels, and tags.
---

# Command and Control API Tutorial


<a id="TOC_1."></a>

## Introduction

This tutorial illustrates the use of each feature present in the command and
control (cc) API, including executing commands, file I/O, and TCP tunnels. The
examples are static documentation; copy or enter them in a running minimega
instance to follow the tutorial.

<a id="TOC_1.1."></a>

### Setup

In order to run the content in this tutorial you will need a running minimega
instance and at least one virtual machine. We use a standard debian linux VM in
the examples given here. To use the virtio service described below, your VM and
host both need to have virtio support available.

<a id="TOC_2."></a>

## About cc

The Command and Control (cc) API in minimega provides a mechanism to
programmatically execute programs and send and receive files to VMs launched by
minimega. In addition, the cc API allows creating TCP tunnels (as well as
reverse tunnels) from the host machine to/from any VM.

The cc API supports two modes of communication with VMs. The first is a simple
TCP connection from the VM to the host via some routable network. In this mode
the VMs must be able to communicate directly with the host they are launched
on. This can be accomplished with the `tap` API, or through several other
means.

The second connection mode is over either virtio-serial (for kvm-based VMs), or
over a UNIX domain socket (for container-based VMs), which provides a simple
i/o layer, similar to a UNIX pipe between the host and VM. In order to use the
virtio-serial mode, both host and VM must have virtio-serial support. Most
modern linux distributions have this enabled by default. Windows VMs must
install virtio-serial drivers, available from
[here](http://www.linux-kvm.org/page/WindowsGuestDrivers/Download_Drivers).
Domain sockets for container-based VMs are created by default when launching
containers.

Both connection modes provide the same features, although the TCP mode can be
significantly faster, depending on the underlying network.

Commands issued with the cc API (including file I/O) are always executed
*in order* on the client. This means you can chain commands, such as "send a
file, execute that file, then receive the output from that file".

Commands can also contain filters, which allow you to select which VMs execute
that command. Filters are stacked, meaning you can apply filters such as
"execute this command on windows VMs with an IP in the network 10.0.0.0/24."

<a id="TOC_2.1."></a>

### Starting miniccc, the cc client

The miniccc client uses several command line switches to control how to connect
to minimega, as well as where to store files received for the client. To
connect over TCP, provide the `-parent` flag with the host/ip of host running
minimega.

```bash
miniccc -parent 10.0.0.1
```

To use virtio-serial, instead use the `-serial` flag, with the path to the
virtio-serial file.

```bash
miniccc -serial /dev/virtio-ports/cc
```

Miniccc normally reads its VM UUID from the guest platform. When a serial
client has no local UUID source, minimega binds the connection to the UUID of
the VM that owns that serial port. A TCP client without a platform UUID must
provide one explicitly:

```minimega
miniccc -parent 10.0.0.1 -uuid 3b440429-067f-5b75-a0c3-f436519f8ccb
```

**NOTE:** In linux, the default virtio-serial cc port is `/dev/virtio-ports/cc`.
In Windows, the path is `\\.\Global\cc`.

By default, miniccc will create the directory `/tmp/miniccc` to store state and
files in. Files sent to the client will be stored in `/tmp/miniccc/files`. You
can change this directory with the `-base` flag.

<a id="TOC_3."></a>

## Client Information

Clients report their UUID, hostname, OS, architecture, IP and MAC addresses to
minimega. This information is updated periodically, so if an IP changes,
minimega will see the change.

To list clients, use the `cc clients` API.

```minimega title="clients.mm"
--8<-- "articles/tutorials/cc/clients.mm"
```

[Download this example](cc/clients.mm){ download="clients.mm" }

Client information is stored by UUID in minimega. When a client responds to a
command, the response is logged by minimega in a subdirectory named after the
UUID for that client. We'll discuss responses later.

### Automatic updates

Miniccc can update itself when it connects to minimega. Enable this per
namespace with `cc auto-update true`. minimega then serves a miniccc binary from
its files directory when that binary differs from the client binary.
Disable it with `cc auto-update false`. Run `cc auto-update` to show the
current setting.

The update occurs only for a client that has the `auto-update` capability. The
`capabilities` column of `cc clients` shows the capabilities of each client. A
client has this capability only when it can create a file in the folder that
contains its binary. Older miniccc binaries do not have this capability, and you
must update them manually. For each of these clients that runs a different
revision, minimega logs a warning.

To keep a fixed miniccc version in a VM, mount the folder that contains the
miniccc binary as read-only. The client then does not have the `auto-update`
capability.

For each client, minimega looks for these file names in this order:

1. `miniccc-<os>-<arch>`, for example `miniccc-linux-arm64`. On Windows, add
   the `.exe` extension, for example `miniccc-windows-amd64.exe`.
2. `miniccc`, or `miniccc.exe` for a Windows client. minimega uses this name
   only when the client architecture is the same as the host architecture.

For each name, minimega looks in the namespace subdirectory of the files
directory first, and then in the files directory. When minimega does not find
a binary for a client, it logs a warning and does not update the client.

When you run `cc auto-update true`, each host in the namespace gets the miniccc
binaries over the mesh, as `cc send` gets files. Put the binaries in the files
directory of one host before you run the command. If no host has a miniccc
binary, the command fails and the setting does not change.

A host keeps its existing copy of a binary when no `-headnode` is set. To
change the binaries, first remove the old copies from the files directory on
the other hosts. Then run `cc auto-update true` again.

When you add hosts with `ns add-hosts`, the new hosts also get the setting.
This occurs only when you run `ns add-hosts` on the node that ran
`cc auto-update`, and only until that node restarts.

minimega holds commands for a client during its update. It sends the commands
when the client connects again. If the client does not connect again in two
minutes, minimega logs a warning and sends the commands.

A miniccc Windows service exits after it installs the update. The service
recovery action that `miniccc.exe -install` sets then starts the new binary.

**WARNING:** The update kills every command that miniccc runs. This includes
background processes from `cc background` and commands from `cc exec` that have
not finished. Both miniccc and minimega log a warning when this occurs. Enable
auto-update when no commands must keep running, or start them again after the
update.

<a id="TOC_4."></a>

## Executing Commands

Executing commands is simple - just issue `cc exec` with the command you want
to execute. You may need to wrap your command in quotes or escape special
characters. You can inspect current in-flight commands with `cc commands`,
which shows the contents of the command, any applied filters (more on that
later), and how many clients have responded.

```minimega title="exec.mm"
--8<-- "articles/tutorials/cc/exec.mm"
```

[Download this example](cc/exec.mm){ download="exec.mm" }

There are two things to note at this point. First, commands don't go away until
you delete them with `cc delete command`. This means that if you were to reset
a VM or start new VMs, they would all see and execute this command. Second, the
response from the client isn't printed to screen. Instead, responses are logged
in a special directory structure in minimega's base path. You can browse to the
responses yourself, or use the `cc responses` command to view responses from
clients (more on that later).

For now, we'll simply wait for the client to respond by checking `cc commands`,
and then ask minimega to print the response.

```minimega title="exec2.mm"
--8<-- "articles/tutorials/cc/exec2.mm"
```

[Download this example](cc/exec2.mm){ download="exec2.mm" }

When the client responds to a `cc exec` command, standard out and error are
stored in the files `stdout` and `stderr` respectively.

<a id="TOC_4.1."></a>

### Background commands

Sometimes you want to execute a command on the client that doesn't return, such
as a daemon or other agent. To tell cc not to wait on a response for a given
command, use `cc background` instead of `cc exec`. When using background mode,
miniccc will execute the command and immediately move on to the next command
queued to run.

<a id="TOC_4.2."></a>

### Process control

Processes that miniccc started can later be listed and killed using the
`cc process` API. A kill reaches the process and the processes in its process
group (Linux only). For example:

```minimega title="process.mm"
--8<-- "articles/tutorials/cc/process.mm"
```

[Download this example](cc/process.mm){ download="process.mm" }

<a id="TOC_4.3."></a>

### Command time limit

miniccc runs one foreground command at a time. If a foreground command does not
end, miniccc does not start the next command. The exception is a command that
only kills processes, such as `cc process kill`. It runs at once, even while a
foreground command runs. If the server sends the kill together with an earlier
command that can start a process, the kill waits behind that command in the
queue. A kill of a process that already runs never waits. The commands that the
server sends after a kill start after the kill ends. The rule also holds when the connection drops. If the connection drops
while a foreground command runs, miniccc waits for that command to end before
it runs the next command on the new connection. To stop a command that does not end, add a
`timeout` option before the command. The value is a duration such as `30s` or `5m`. A
background command does not block the next command, but it can have a time
limit too:

```minimega
cc exec timeout=30s /usr/bin/program
cc background timeout=1h /usr/bin/program
```

When the time is up, miniccc kills the command and the processes that it
started, if they are in its process group (Linux only). A process that left
the group, for example with `setsid`, stays alive. The response of a foreground
command has the exit code `-1` and a note in `stderr`. Without `timeout`, there is no time limit. The
time limit stops when the command ends. It does not apply to a process that
the command started and left in the background, such as a daemon.

A foreground command can end before its time limit while a process in its
process group keeps the output open. The time limit then still applies to that
process. When the time is up, miniccc kills it, and the response has the exit
code `-1`.

A command can end while a process that it started keeps the output open. A
daemon does this. miniccc then waits 5 seconds for the output, returns the exit
code of the command, and adds a note to `stderr`. This is true when the command
exits with an error too, and when the output goes to a pipe.

On Linux, each command runs in its own process group. A signal to the process
group of miniccc does not reach the commands.

miniccc keeps the first 4 MiB of `stdout` and the first 4 MiB of `stderr` of a
foreground command, for each stream that does not go to a pipe. It sends the
output of a stream that goes to a pipe to the pipe and does not keep it. A line
in such a stream can be at most 1 MiB long. After a longer line, miniccc drops
the rest of that stream, and the exit code does not show it. It
adds a note to the response when it drops the rest of a kept stream. It does
not keep the output of a background command, unless you connect the output to
a pipe.

**NOTE:** A miniccc client that predates this option ignores it.

<a id="TOC_4.4."></a>

### User sessions

Commands run as the user running miniccc. On Windows, miniccc normally runs as
a service in a session that is isolated from the desktop, so a command cannot
show a window to the logged-in user, change the display, or use that user's
profile.

To run a command in the logged-in user's desktop session instead, add a
`session` option before the command:

```minimega
cc exec session=user whoami
cc background session=user charmap.exe
cc background session=elevated regedit.exe
```

On Windows, `session=user` runs the command as the logged-in user, with that user's
environment and profile. `session=elevated` does the same with the user's
administrator rights, which only differs from `session=user` for an
administrator logged in with User Account Control enabled. The program is found
using the user's `PATH` and runs in miniccc's working directory.

miniccc tries to identify the logged-in user on the console, or otherwise
picks the lowest numbered active session (e.g. a remote desktop connection).
The command fails if:

- no user is logged in
- `session=elevated` is used and the user is not an administrator
- miniccc is not running as the LocalSystem service

On Linux, the session option is ignored and commands run as miniccc's own user.

Applications installed from the Microsoft Store only start from a process
that is already running in the user's session. Launch them through a shell:

```minimega
cc background session=user cmd /c start notepad
```

**NOTE:** A miniccc client that predates this option ignores it and runs the
command as usual.

<a id="TOC_5."></a>

## File I/O

The cc API supports sending and receiving files to and from the client. Files
can be specified by name or glob (wildcard). When sending files, they must be
rooted in a specific directory provided by minimega.

<a id="TOC_5.1."></a>

### Sending Files

In order to send files to a client, the files must be rooted in the `files`
subdirectory in the minimega base directory. By default minimega uses
`/tmp/minimega/files`. Let's send a simple bash script to the client by placing
a file `foo.bash` in `/tmp/minimega/files` (or whatever base directory your
minimega uses). Have `foo.bash` do something simple, like `echo`:

```minimega
#!/bin/bash
echo "hello cc!"
```

Now we'll send it to the client by using the `cc send` command.

```minimega title="send.mm"
--8<-- "articles/tutorials/cc/send.mm"
```

[Download this example](cc/send.mm){ download="send.mm" }

Clients will fetch the files from minimega before moving on to any other
commands. You can inspect file send commands with `cc commands`, just like we
did with `cc exec` before.

If a file already exists on the client, an updated client sends its size and
SHA-256 hash with the request. An updated server sends the file only when its
copy differs. A new copy replaces the old copy after it is complete. An older
server always sends the full file. An older client does not ask for a file
that it already has, so it keeps its old copy, even when the file changed.

If a transfer fails, an updated client puts the error in the response and
does not run the command that has the same 'send' files. A separate `cc exec`
is a different command. It still runs and can use an old copy of the file.

We can also send globs (wildcard) of files, using the * operator. For example:

```minimega
minimega$ cc send somedirectory/*
```

Files will appear in the `files` subdirectory in the client's base directory.
By default, this is `/tmp/miniccc/files`.

At this point we can both send and execute a file on the client. Let's execute
the script we sent a moment ago:

```minimega title="send2.mm"
--8<-- "articles/tutorials/cc/send2.mm"
```

[Download this example](cc/send2.mm){ download="send2.mm" }

After the client responds to the `cc exec` command, we can check the output.

```minimega title="send3.mm"
--8<-- "articles/tutorials/cc/send3.mm"
```

[Download this example](cc/send3.mm){ download="send3.mm" }

<a id="TOC_5.2."></a>

### Receiving Files

Receiving files is just like sending files, except that you can specify any
path on the client to receive files from. Globs (wildcards) work with receiving
files too, so you can receive entire directories of files.

Let's modify our example above and send a bash script that creates a file,
execute it, and then get that file back. We'll have our bash script create the
file `/foo/bar.out`, and name is `bar.bash`:

```text
#!/bin/bash
mkdir /foo
echo "hello cc!" >> /foo/bar.out
```

```minimega title="recv.mm"
--8<-- "articles/tutorials/cc/recv.mm"
```

[Download this example](cc/recv.mm){ download="recv.mm" }

Use `cc responses` to check the file received after it completes. You'll notice
in the output that the file `bar.out` was received and stored in the response
subdirectory `/foo`. This is because the `/foo` subdirectory was specified with
the receive command.

```minimega title="recv2.mm"
--8<-- "articles/tutorials/cc/recv2.mm"
```

[Download this example](cc/recv2.mm){ download="recv2.mm" }

<a id="TOC_5.3."></a>

### Full filesystem access

The `cc mount` can be used to mount the guest filesystem on the host. This is
accomplished by a 9p server integrated into miniccc that serves the guest's
filesystem over the existing connection to the command and control server.
`cc mount` is fully integrated with namespaces -- you may mount a VM's
filesystem to the head node, regardless of which host is actually running the
VM. In order to mount the filesystem, you'll need to use either the name or
UUID of the VM:

```text
cc mount vm-0 /mnt
```

To list existing mounts, run it with no arguments:

```text
cc mount
```

You can unmount a specific VM or mount by path using:

```text
clear cc mount [uuid or name or path].
```

Without an argument, `clear cc mount` clears all mounts. This also occurs when
you call `clear cc`.

<a id="TOC_6."></a>

## Examining Responses

We've seen the use of `cc responses` several times so far. The `responses`
command simply outputs all files of the specified command, indexed by id as
shown in `cc commands`, with the name of the file. If you don't want the
filename shown, you can suffix the response command with `raw`:

```minimega title="recv3.mm"
--8<-- "articles/tutorials/cc/recv3.mm"
```

[Download this example](cc/recv3.mm){ download="recv3.mm" }

You can also print **all** responses by using the `all` keyword instead of a
command id:

```minimega title="recv4.mm"
--8<-- "articles/tutorials/cc/recv4.mm"
```

[Download this example](cc/recv4.mm){ download="recv4.mm" }

<a id="TOC_7."></a>

## Command Prefixes

It's useful to group similar commands into named groups. The `cc prefix`
command allows creating groups of commands by associating all issued commands
after a `cc prefix` command with that prefix. You can then use the prefix name
instead of a command id when using `cc responses`, or when deleting commands.

```minimega title="prefix.mm"
--8<-- "articles/tutorials/cc/prefix.mm"
```

[Download this example](cc/prefix.mm){ download="prefix.mm" }

After the commands complete, we'll look at the responses.

```minimega title="prefix2.mm"
--8<-- "articles/tutorials/cc/prefix2.mm"
```

[Download this example](cc/prefix2.mm){ download="prefix2.mm" }

<a id="TOC_8."></a>

## Filtering Clients

In all of the examples so far, each command is run by every connecting client.
Sometimes you want to only send commands to specific clients, say, by hostname
or IP range. The `cc filter` command allows you to set a client filter that
will be applied to every command issued while the filter is assigned. For
example to send a command only to clients that have an IP in the network
`10.0.0.0/24`:

```minimega title="filter.mm"
--8<-- "articles/tutorials/cc/filter.mm"
```

[Download this example](cc/filter.mm){ download="filter.mm" }

Any commands issued from now on will be executed only by clients that meet all
filter fields. You can set multiple filter arguments, such as restricting
commands to only windows machines in a specific IP range.

You can filter on any of UUID, hostname, architecture, OS, IP (including CIDR
notation), and MAC address.

To clear the current filter, use `clear cc filter`.

### Filters and Connections

The filter that `cc filter` sets belongs to the connection that set it, in the
namespace where it was set. A connection is one `minimega -attach` session, one
Python client, or any other program that keeps the command socket open. Two
connections can each set a filter and send commands at the same time: each
command uses the filter of its own connection, and `clear cc filter` on one
connection does not change the other.

`clear cc filter` is also a filter of the connection's own: after it, the
commands of the connection are sent to every client, whatever filter another
connection sets, until the connection sets a filter again. `clear cc` clears
the filter too, and puts the connection back as it was when it connected: it
uses the shared filter that is described next.

`cc filter` without arguments shows the filter that the connection uses. When
the connection has its own filter, the response is one row from the host that
the connection is to, because the other hosts of the namespace do not keep it.

A connection that has not set or cleared a filter in a namespace uses the
filter that any connection set most recently in that namespace. This keeps
separate `minimega -e` commands working, because each one is a new connection:

```bash
minimega -e cc filter ip=10.0.0.0/24
minimega -e cc exec hostname
minimega -e clear cc filter
```

Commands that share a filter this way can still change it under each other,
and a filter that a program sets and does not clear stays as the shared filter
after the program disconnects. A program that sends a command to specific
clients should not rely on it. Use `cc with-filter` instead.

### Filtering One Command

`cc with-filter` sends one command to the clients that match the filter given
in the command itself. The filter from `cc filter` is not used and is not
changed, so no other connection can change which clients get the command:

```minimega title="with-filter.mm"
--8<-- "articles/tutorials/cc/with-filter.mm"
```

[Download this example](cc/with-filter.mm){ download="with-filter.mm" }

The filter is one argument. To filter on more than one field, put the fields
in quotes. The filter `all` matches every client, which is useful when a
filter is set and one command must ignore it. The filter is used as it is
written: environment variables in it are not expanded.

A connection that has its own filter sends its commands to the other hosts of
the namespace as `cc with-filter` commands. A host that runs a version of
minimega without `cc with-filter` rejects them as invalid commands, so upgrade
all hosts of a cluster together.

`cc with-filter` works with the commands that are sent to clients: `send`,
`recv`, `exec`, `exec-once`, `background`, `background-once`, `process kill`,
`process killall`, `log level`, `rtunnel`, and `test-conn`. `cc commands` shows
the filter of each command.

<a id="TOC_9."></a>

## TCP Tunnels

The `cc` interface allows creating forward and reverse TCP tunnels over the
`cc` connection, including over virtio-serial connections. This is similar to
the forward and reverse tunnel support in `ssh`. To create a forward tunnel,
that is, a listening port on the minimega host that is tunneled to a
destination host and port from the perspective of the client, use `cc tunnel`.
When creating a forward tunnel the UUID of the client **must** be specified. The
destination host can be `localhost` or any other host reachable from the
client.

Similarly, a reverse tunnel, a listening port on the client tunneled to a host
and port reachable from the minimega host, can be created by using
`cc rtunnel`. Reverse tunnels do not require a UUID to be specified, and
instead use the current client filter to restrict which clients create the
tunnel. That means you can tunnel a port for every client to a resource outside
of the experiment.

For example, to tunnel local port 4444 on each client to a web server reachable
from the minimega host:

```minimega
cc rtunnel 4444 myserver 80
```

To show the reverse tunnels that are open on each client, use
`cc rtunnel list`. To show only the reverse tunnels on one VM, give its name or
UUID:

```minimega
cc rtunnel list
cc rtunnel list myvm
```

<a id="TOC_10."></a>

## Tags

The `miniccc` client can add tags to the info for the VM the client is running
on. This enables third party tools to upstream information about a VM to
minimega via miniccc. Tags are key/value pairs, and are added simply by using
the `-tag` switch on a running `miniccc` instance.

```text
./miniccc -tag foo bar
```

<a id="TOC_11."></a>

## Logging

You may adjust the log level of clients at runtime from minimega:

```text
minimega$ cc log level debug
```

This will apply to clients matching the current filter.
