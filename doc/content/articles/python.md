---
description: Control minimega from Python scripts with the generated bindings, which connect to the minimega domain socket.
---

# Python API

minimega ships Python bindings: a single module named `minimega`, generated
from the same command definitions as the CLI. Every minimega command, except
those listed below, is a method on a connection object. The module talks to a
running daemon over its UNIX command socket and returns the parsed JSON
responses. You need a running minimega ([Running minimega](running.md)) and
Python 3.10 or newer.

!!! note "Changed in 3.4"
    In 3.4, the minimum Python version changed from 3.6 to 3.10, and the
    package moved from `lib/setup.py` to `lib/pyproject.toml`.

For the method-by-method listing, see the
[Python API reference](../reference/python.md), or run `help(minimega)` after
you import the module.

## Installing

Every minimega release publishes the module on PyPI as `minimega`, with the
same version number as the release:

```bash
pip install minimega
```

`pyapigen` generates the bindings from a specific minimega revision, so install
the release that matches your daemon. When you connect, the module runs
`version`. If the daemon does not match, the module prints
`WARNING: API was built using a different version of minimega`.

The module also comes with minimega itself, whichever way you installed it:

=== "Package"

    The `.deb` and `.rpm` packages install the `lib/` directory of the
    repository as `/opt/minimega/lib`, which contains `minimega.py`. Put that
    directory on the module path, or copy the file next to your script:

    ```bash
    PYTHONPATH=/opt/minimega/lib python3 script.py
    ```

    If Python 3 was present on the build host, `/opt/minimega/lib/dist/` also
    holds a wheel that you can `pip install`.

=== "Docker"

    The Docker image includes `/opt/minimega/lib`, which holds the module and
    the `pyproject.toml`, `README.md`, and `VERSION` files that the package
    build needs. Inside the container, run:

    ```bash
    pip install /opt/minimega/lib
    ```

    Or copy the module out with
    `docker cp <container>:/opt/minimega/lib/minimega.py .`.

=== "Source"

    In a source tree, `./scripts/build.bash` and `./scripts/doc.bash` both
    regenerate `lib/minimega.py`. They run `pyapigen` against the freshly built
    `bin/minimega`. Do not edit the generated file by hand.

## Connecting

```python
import minimega

with minimega.connect() as mm:
    minimega.print_rows(mm.vm_info())
```

`connect(path='/tmp/minimega/minimega', raise_errors=True, debug=False, namespace=None)`
returns a `minimega.minimega` object bound to one socket connection.

- `path` is the command socket, `<base>/minimega`. If the daemon runs with a
  different `-base`, change `path`.
- `raise_errors` makes every method raise `minimega.Error` as soon as a
  response carries an error. Set it to `False` to inspect the `Error` field of
  each response yourself.
- `debug` prints each command as it is sent and each response as it arrives.
- `namespace` runs every command from this connection inside that namespace
  (see [Namespaces](#namespaces)).

There is no timeout parameter: a call blocks until minimega answers. minimega
answers commands in the order that it receives them.

The connection owns a live UNIX socket. When you are done, call `mm.close()`, or
use `with minimega.connect(...) as mm:` as above, which closes the socket at the
end of the block and does not suppress exceptions raised inside it. If
`connect()` opens the socket but fails during its initial version check, it
closes the socket before re-raising the error.

minimega normally runs as root and creates the socket with root ownership. Run
your scripts as root, or change the ownership or permissions of the socket file
for the account that runs them.

### Threading and multiprocessing

A `minimega` client object owns a live socket connection, lock, and response
state. One connection is serial: read all responses from one command before you
issue the next command, as [Responses](#responses) describes.

Use one connection per process. Do not pickle a connected client or share it
across `multiprocessing` workers: the client raises `TypeError` if you try.
Call `minimega.connect(...)` inside each worker process instead.

## Running commands

The method name is the words of the command joined with underscores. Dashes
also become underscores:

| Command | Method |
|---|---|
| `vm info` | `mm.vm_info(summary=None)` |
| `vm launch kvm <name or count> [config]` | `mm.vm_launch_kvm(name, config=None)` |
| `vm config memory [value]` | `mm.vm_config_memory(value=None)` |
| `clear vm config` | `mm.clear_vm_config()` |
| `ns queueing [true,false]` | `mm.ns_queueing(true_or_false=None)` |
| `background-status [id]` | `mm.background_status(id=None)` |

Arguments are positional, in the order of the command pattern, and optional
arguments default to `None`. The module converts the values to strings and joins
them with spaces, so pass what you type at the prompt: `mm.vm_launch_kvm(10)`,
`mm.vm_launch_kvm("web[0-3]")`, `mm.vm_config_networks("LAN")`.

If a pattern offers a fixed set of words, the method raises
`ValueError("invalid value for ...")` for any other value. A combination of
arguments that matches no variant raises
`ValueError("invalid argument combination")`. In both cases, the module sends
nothing.

The bindings do not include `namespace`, `clear namespace`, `help`, or the dot
commands such as `.filter` and `.columns`. To select a namespace, use the
`namespace` parameter or the context manager described below. All `ns` commands
are available, for example `mm.ns_hosts()`, `mm.ns_queueing()`, and
`mm.ns_schedule()`. The `cc with-filter` commands share one method,
[`cc_with_filter(...)`](#scoping-cc-filters).

### Responses

Every method returns a list of response objects, one per host that answered.
Each is a dictionary with the fields `Host`, `Response` (plain text), `Header`,
`Tabular`, `Error`, and `Data`. `Header` and `Tabular` hold a table, for
commands such as `vm info`, and `Data` holds structured data for the commands
that provide it. Two helpers make tables easier to handle:

```python
minimega.print_rows(mm.vm_info())          # print every row of every response

for resp in mm.vm_info():
    if not resp["Tabular"]:                # a host with no VMs gives no rows
        continue
    for vm in minimega.as_dict(resp):      # rows as dicts keyed by column name
        print(vm["name"], vm["state"], vm["ip"])
```

`as_dict` fails on a response that has no rows, so skip such a response first.

Some commands return more than one batch of responses. The method returns the
first batch and sets `mm.moreResponses`. Read the rest with the generator
`mm.streamResponses()`, or throw them away with `minimega.discard(mm)`. If you
call another method while responses are pending, it raises
`Error('more responses to be read from last command')`.

### Scoping cc filters

For command and control, use `cc_with_filter(...)` to send `cc` commands to
specific clients. It returns a client that names the filter in each command, as
[`cc with-filter`](cc.md#filtering-one-command) does, so no other connection can
change which clients a command reaches:

```python
with minimega.connect() as mm:
    one = mm.cc_with_filter("uuid=abc")
    one.cc_exec_once("pkill iperf3")
    one.cc_send("script.sh")
```

Each argument is exactly one `id=value` pair, and a client must match all of
them: `mm.cc_with_filter("os=linux", "note=two words")`. The bindings quote the
pairs for minimega, so do not add quotes and do not put two pairs in one
argument. `"all"` alone matches every client. The returned client shares the
connection of `mm` and sends only the `cc` commands that use a filter. Use `mm`
itself for the others, such as `cc_responses`.

Older versions of minimega do not have `cc with-filter`. `has_cc_with_filter()`
reports whether the connected minimega has it.

`cc_filtered(...)` instead sets a `cc filter` for a group of `cc` commands and
clears it at the end of the block:

```python
with minimega.connect() as mm:
    with mm.cc_filtered("uuid=abc"):
        mm.cc_exec_once("pkill iperf3")
```

`cc_filtered` rejects blank filters, raises if setting the filter returns any
error, and clears the filter even when the block raises. It also clears any
previous filter and does not restore it: after the block, the `cc` commands of
the connection reach every client until it sets a filter again.

The block sets the filter of the connection, so other connections cannot change
which clients its commands reach. The filter is not private. A connection that
has not set or cleared a filter of its own, such as each `minimega -e` command,
uses the filter that was set most recently, so the block changes which clients
its commands reach. Threads and copies that use the connection in the same
namespace use the filter too. Older versions of minimega keep one filter for the
whole namespace, which any connection can change during the block. Prefer
`cc_with_filter`, which changes no state.

### A complete example

This script launches three KVM VMs on one VLAN, prints the name, state, and
IPv4 address of each, and cleans up. Change the disk path to an image on your
host.

!!! warning
    The script starts and kills all VMs in the active namespace, so run it in
    a namespace that has no other VMs.

```python
import minimega

with minimega.connect() as mm:
    mm.clear_vm_config()
    mm.vm_config_memory(1024)
    mm.vm_config_vcpus(1)
    mm.vm_config_disks("/tmp/minimega/files/debian.qc2")
    mm.vm_config_networks("LAN")

    mm.vm_launch_kvm(3)
    mm.vm_start("all")

    for resp in mm.vm_info():
        if not resp["Tabular"]:
            continue
        for vm in minimega.as_dict(resp):
            print(f'{vm["name"]:12} {vm["state"]:10} {vm["ip"]}')

    mm.vm_kill("all")
    mm.vm_flush()
```

## Namespaces

You can bind a connection to a namespace when you open it. The connection then
sends every command as `namespace <name> <command>`:

```python
lab = minimega.connect(namespace="lab")
lab.vm_launch_kvm(2)
```

Or scope a block of commands with `with mm.namespace(...)`, which returns a
copy of the connection bound to the namespace. Copies share the socket and the
lock, so commands still run one at a time, and a copy must not outlive the
parent connection. Copies also share pending responses, so read all responses
from a copy before you use the parent or another copy. The end of the `with`
block does not delete the namespace:

```python
with minimega.connect() as mm:
    with mm.namespace("lab") as lab:
        lab.vm_launch_kvm(2)
        lab.vm_start("all")

    with mm.namespace("lab") as lab, mm.namespace("copy") as copy:
        for resp in lab.vm_info():
            if not resp["Tabular"]:
                continue
            for vm in minimega.as_dict(resp):
                copy.vm_launch_kvm(vm["name"])
```

## Errors

- When `raise_errors` is on, the module raises `minimega.Error` for any command
  that minimega rejects, with the error text of minimega as the message. It
  raises the same exception if the socket closes unexpectedly or a write fails.
- The module raises `ValueError` for bad arguments before it sends anything.
- If the socket is missing, not writable, or has no daemon behind it,
  `connect()` raises the standard socket exceptions (`FileNotFoundError`,
  `PermissionError`, `ConnectionRefusedError`).

```python
try:
    mm.vm_start("nosuchvm")
except minimega.Error as e:
    print("minimega:", e)
```

With `raise_errors=False`, inspect the `Error` field of each response instead:

```python
mm = minimega.connect(raise_errors=False)
for resp in mm.vm_start("all"):
    if resp["Error"]:
        print(resp["Host"], resp["Error"])
```

## The protocol underneath

The module is a thin wrapper around the command socket. A client connects to
`<base>/minimega` and writes one JSON object per request:
`{"Command": "vm info"}`. minimega answers with one or more JSON lines of the
form `{"Resp": [...], "Rendered": "...", "More": false}`. `Resp` is the list of
responses described above, `Rendered` is the text that the CLI prints, and
`More` says whether another line follows.

The same socket accepts `{"Suggest": "vm sta"}` for tab completion and
`{"PlumbPipe": "<name>"}` to attach to a plumbing pipe. In Go, use
`pkg/miniclient` rather than reimplement the framing (see
[Command line and scripting](cli.md)).

## Regenerating the bindings

`pyapigen` produces the bindings from `minimega -cli`, which prints every
command pattern and help text as JSON. After you change or add commands,
rebuild and run:

```bash
./scripts/doc.bash
```

This regenerates `lib/minimega.py` along with the command reference pages. Git
ignores these files, so they are not part of the commit.

## See also

- [Python API reference](../reference/python.md)
- [Command line and scripting](cli.md)
- [Namespaces](namespaces.md)
- [Tools overview](../tools/index.md)
