# Python bindings


<a id="TOC_1."></a>

## Introduction

minimega includes Python bindings for its CLI that interact with minimega using
the domain socket. These bindings are automatically generated and allow the
user to drive minimega with Python scripts. The package needs Python 3.10 or
newer, and is type annotated, including every generated command.

The package has two layers:

* **Helpers** (see [Quick start](#TOC_2.) and [Helper modules](#TOC_6.)),
  reached from a connection as `mm.vms`, `mm.hosts` and `mm.miniccc`. They
  return validated records, merge the answers of every host in the mesh and
  wait for results. Start with these.
* **Generated commands**, one method per minimega command, such as
  `mm.vm_info()` (see [The generated commands](#TOC_3.)). Each sends one
  command and returns minimega's raw per-host responses. Use them for
  everything the helpers do not cover and when you need the exact output.

The helpers do the work that projects built on minimega otherwise each do
themselves:

* [FIREWHEEL](https://sandialabs.github.io/firewheel/), an experiment
  orchestration framework;
* [phēnix](https://phenix.sceptre.dev), an orchestration platform for
  emulation experiments; and
* [SCORCH](https://phenix.sceptre.dev/latest/scorch/), phēnix's
  scenario orchestration and automation framework.

<a id="TOC_2."></a>

## Quick start

Connect with `minimega.connect()`, then use the helpers on the connection:

```python
import minimega

with minimega.connect(namespace="exp") as mm:
    for vm in mm.vms.list():
        print(vm.name, vm.host, vm.state, vm.tags)

    print(mm.vms.get("router").uuid)
    print([vm.name for vm in mm.vms.list({"state": ("=", "RUNNING")})])
    print(mm.hosts.mesh_size(), [h.name for h in mm.hosts.list()])

    result = mm.miniccc.exec_wait("router", "hostname")
    print(result.exitcode, result.stdout)
```

| Accessor | Helpers | Returns |
|---|---|---|
| `mm.vms` (`minimega.vms.VMs`) | `list(filters)`, `get(name)` | `vms.VM` records from the hosts of the namespace |
| `mm.hosts` (`minimega.hosts.Hosts`) | `list()`, `get(name)`, `mesh_size()`, `command_history()` | `hosts.Host` records and mesh facts |
| `mm.miniccc` (`minimega.cc.CC`) | `exec_wait()`, `send_wait()`, `stream_recv()`, `mount_send()`, `mount_recv()`, `locate_client()`, `filtered_vm()`, `clients()`, `commands()`, `read_responses()`, the waits, `kill_process()`, `delete_file()` | records, results, or nothing once the work is done |

Each helper module has two kinds of class: a record, such as `vms.VM` (one
VM, with fields like `uuid`, `state` and `tags`, and methods such as
`virtio_serial_path()`), and the class that fetches records for a
connection, such as `vms.VMs` (`mm.vms`). So `mm.vms.list()` returns
`VM` records, and `mm.hosts.get(name)` returns a `Host`, whose
`cpu_commit_ratio` property gives committed vCPUs per CPU.

`mm.vms.list()` takes optional filters: a dict mapping a `vm info` column
to `(relation, value)`, where the relation is `=`, `!=`, `~` (contains) or
`!~`. A VM is kept when every filter matches, for example
`mm.vms.list({"state": ("=", "RUNNING"), "tags": ("~", '"web"')})`. To
filter on anything else, filter the records with an ordinary list
comprehension.

The helpers are named for what they return, not after a minimega command, so
`mm.vms.list()` and the generated `mm.vm_info()` do not look like two
spellings of one call; their return types (`list[VM]` and
`list[minimega.Response]`) also differ, so a type checker catches a mix-up.
Where a generated method has a helper, its docstring ends with a "See also"
line naming it, so `help(mm.vm_info)` and editor hover text point to
`mm.vms.list()`.

Each accessor is a class from the helper modules bound to the connection:
`mm.vms` is `minimega.vms.VMs(mm)`, `mm.hosts` is `minimega.hosts.Hosts(mm)`
and `mm.miniccc` is `minimega.cc.CC(mm)`. The helpers exist only as these
methods, so there is one name for each. The accessors follow `namespace()`
copies, so `ns.vms.list()` lists that namespace's VMs.

<a id="TOC_3."></a>

## The generated commands

The `pyapigen` tool generates the bindings module of the `minimega` Python
package (`lib/minimega/_bindings.py`); `import minimega` provides them. They
are the low-level layer: one method per minimega command, returning the raw
per-host responses. The Python bindings include docstrings for every minimega
command -- see `help(minimega)` or the
[generated Python API reference](../reference/python.md) for a full listing.
Here's a simple example of a script to launch 10 VMs, display their info, and
then kill them:

```python
import minimega

with minimega.connect(debug=True) as mm:
    print('launching vms')
    mm.vm_launch_kvm(10)

    print('vm info:')
    minimega.print_rows(mm.vm_info())

    print('starting vms')
    mm.vm_start('all')

    print('vm info:')
    minimega.print_rows(mm.vm_info())

    print('killing vms')
    mm.vm_kill('all')

    print('flushing vms')
    mm.vm_flush()
```

`connect()` checks the socket exists and that minimega answers, then returns
a `minimega.minimega` connection:

```text
>>> help(minimega.connect)

connect(path: str = '/tmp/minimega/minimega', raise_errors: bool = True, debug: bool = False, namespace: str | None = None, timeout: float | None = None, warn_version: bool = True, *, check_version: bool = True, version_timeout: float | None = 120, retries: int = 5, retry_delay: float = 10) -> 'minimega'
    Connect to the minimega instance with UNIX socket at <path> (minimega's
    -base directory followed by "/minimega") and return a new minimega API
    object. See help(minimega.minimega) for <raise_errors>, <debug>,
    <namespace> and <timeout>, the socket timeout for later commands.

    Unless <check_version> is False, minimega's version command is run first,
    with a timeout of <version_timeout> seconds. When it times out, the
    connection is reopened and the check retried, up to <retries> attempts in
    total, with a random backoff of up to <retry_delay> * 2 ** attempt
    seconds. If <warn_version> is set, a version that differs from the one
    these bindings were built for is logged as a warning (through loguru;
    see the package documentation); mm.check_version() returns the result.

    Raises FileNotFoundError if the socket does not exist, TimeoutError if
    every version check timed out, and Error if minimega returned an error.
    The socket is closed before an error is raised.

>>> help(minimega.minimega.__init__)

__init__(self, path: str, raise_errors: bool, debug: bool, namespace: str | None, timeout: float | None = None) -> None
    Connects to the minimega instance with UNIX socket at <path>. If
    <raise_errors> is set, the Python APIs will raise an Exception whenever
    minimega returns a response with an error. If <debug> is set, debugging
    information will be printed. The <namespace> parameter allows you to
    "bind" the minimega object to a particular namespace (see
    help(minimega.minimega.namespace) for more info on namespaces).

    <timeout> is the number of seconds to wait for the socket to connect and
    for each response. The default, None, waits indefinitely. When a
    timeout expires, TimeoutError is raised and the connection is closed,
    because the rest of the response can no longer be matched to its
    command. Commands such as "vm launch" or "file get" of a large file can
    take a long time to respond, so choose a timeout that allows for them.

    Each process must create its own connection. This object is not safe to
    pickle or transfer across processes.
```

By default, the domain socket is only read/writable by root so the Python
script must run as root (or the domain socket can be chmod'd appropriately).

A `minimega` client owns a live UNIX socket. Use `close()` when done, or prefer
`with minimega.connect(...) as mm:` so the socket is closed automatically when
the block exits. The context manager does not suppress exceptions raised inside
the block.

If `connect()` opens the socket but fails during its initial version check, it
closes the socket before re-raising the error.

The connection also reports on the minimega it is connected to:
`mm.check_version()` tells whether every host runs the version these bindings
were built for, `mm.flags()` returns minimega's command-line flags as a dict
(the generated `mm.args()` returns them as raw responses), and
`mm.base_dir()` and `mm.files_dir()` return its `-base` and `-filepath`.

### Threading and multiprocessing

A `minimega` client object owns a live socket connection, lock, and response
state. One connection is serial: all responses from one command must be read
before the next command can be issued. If the client is closed while streamed
responses are pending, the connection is closed and unread responses are
discarded with the socket. Use `minimega.discard(mm)` to drain pending responses
when the response contents are not needed and the connection will continue to be
used.

Use one connection per process. Do not pickle a connected client or share it
across `multiprocessing` workers. Instead, call `minimega.connect(...)` inside
each worker process.

The `namespace()` helper creates a shallow wrapper around the same underlying
connection. It is a convenience for namespace scoping, not a separate transport
or process-isolation boundary. Namespace wrappers share the parent connection's
socket, lock, and response state, so they should not outlive the parent
connection context.

<a id="TOC_4."></a>

## Running commands

As shown above, the Python bindings include a `print_rows` function that prints
the table rows of the responses it is given. Each command method returns the
per-host responses of the first message of minimega's reply. Most commands
answer in one message, but some stream several. Due to the serial nature of the
minimega connection, all of them must be read before another command can be
issued; until then, the next command raises `minimega.Error`. When more
messages are pending, the client's `moreResponses` attribute is true, and
`streamResponses()` returns a generator for them. `minimega.discard(mm)`
discards them if no action is required in the Python script (and errors are
checked via `raise_errors`). To get every message at once, use
`minimega.responses.read_all(mm, mm.vm_info())`.

All commands have arguments based on the underlying CLI which are checked by
the Python bindings. If an argument is invalid, a `ValueError` will be raised
with a description of the error.

For command-and-control operations, use `cc_filtered(...)` to scope a group of
`cc` commands and automatically clear the filter when the block exits:

```python
with minimega.connect() as mm:
    with mm.cc_filtered("uuid=abc"):
        mm.cc_exec_once("pkill iperf3")
```

`cc_filtered` rejects blank filters, raises if setting the filter returns any
error, and clears the filter even when the block raises. If a timeout closed
the connection inside the block, the filter is cleared on a new connection; if
clearing fails while the block's own exception propagates, a `RuntimeWarning`
reports it.

minimega keeps one cc filter per namespace, and setting it, running the
command and clearing it are three requests. `cc_filtered` blocks on one
connection (including its `namespace()` wrappers) run one at a time, but a
second connection that sets the same namespace's filter in between changes
which clients the command reaches. minimega records the filter in effect on
each command, so `mm.miniccc.exec_wait()`, `send_wait()` and `stream_recv()`
check it right after creating their command and raise `cc.FilterRaceError`
if another connection's filter was used; the command may already have reached
other clients by then. To avoid it, send a namespace's cc commands from one
connection, or give each process its own namespace.

### Types

Every command returns `list[minimega.Response]`, a `TypedDict` with the keys
`Host`, `Response`, `Header`, `Tabular`, `Error` and `Data`. Arguments are
typed `minimega.Arg` (sent with `str()`), or a `Literal` of the accepted
choices, so a type checker catches `mm.vm_config_snapshot("yes")`. The package
ships a `py.typed` marker.

<a id="TOC_5."></a>

## namespaces

The Python bindings support namespaces in several ways. First, users may
specify a namespace when connecting to minimega which runs all commands from
that connection in that namespace. Second, users can use `with` statements to
run commands in a particular namespace:

```python
with minimega.connect() as mm:
    with mm.namespace("foo") as ns:
        ns.vm_launch_kvm(1)

    with mm.namespace("foo") as ns:
        with mm.namespace("bar") as ns2:
            for resp in ns.vm_info():
                for row in resp.get("Tabular", []) or []:
                    ns2.vm_launch_kvm(row[1])
```

<a id="TOC_6."></a>

## Helper modules

The helpers live in hand-written modules, imported on first use, for tasks
that [FIREWHEEL](https://sandialabs.github.io/firewheel/),
[phēnix](https://phenix.sceptre.dev) and
[SCORCH](https://phenix.sceptre.dev/latest/scorch/) previously each
implemented. They depend on [pydantic](https://docs.pydantic.dev) and
[loguru](https://loguru.readthedocs.io), as phēnix does, and change no global
state: they do not print, add log sinks, or change the multiprocessing start
method.

Records such as `vms.VM`, `hosts.Host`, `cc.Client` and `cc.Command` are
pydantic models, validated as they are built: a `cc clients` row whose `ip`
column holds something other than IP addresses raises
`pydantic.ValidationError` rather than producing a record with a bad value.
Client IPs are `ipaddress` objects and MACs are lower case.

The helpers log with loguru, disabled for the `minimega` package as loguru
recommends for libraries. Turn their messages on with:

```python
from loguru import logger

logger.enable("minimega")
```

Each message is tagged with the module that logged it (`record["name"]`, for
example `minimega.cc`), so a sink can filter on it.

| Module | Contents |
|---|---|
| `minimega.responses` | `rows()`, `by_host()`, `first_row()`, `errors()`, `raise_for_errors()`, `read_all()`, `command_ids()` |
| `minimega.values` | Convert table cells: `to_int()`, `to_float()`, `to_bool()`, `floats()`, `go_list()` (`[a b]`), `go_duration()` (`1h2m3s`), `json_object()`, `mac_address()`; pydantic field types for the same formats (`GoList`, `IPList`, `MacList`, `GoDuration`, ...) |
| `minimega.vms` | `VMs` (`mm.vms`): `list(filters)` merges the `vm info` of the namespace's hosts into `VM` records with parsed tags; `get(name)`. `VM.virtio_serial_path()` gives a VM's virtio-serial socket. |
| `minimega.hosts` | `Hosts` (`mm.hosts`): `list()` and `get()` for the hosts of the client's namespace (just the connected host outside a namespace), as `Host` records with a `cpu_commit_ratio` property; `mesh_size()`, `command_history()` |
| `minimega.cc` | `CC` (`mm.miniccc`): `clients()` and `commands()` return `Client` and `Command` records; `locate_client()`, `exec_wait()`, `send_wait()`, `wait_for_command()`, `wait_for_prefix()`, `wait_for_exitcode()`, `read_responses()`, `responses_dir()`, `mount_send()`, `mount_recv()`, `stream_recv()`, `kill_process()`, `delete_file()` |
| `minimega.files` | `FileStore`: downloads files from the mesh on demand, with `-lock` files, QCOW2 backing files, optional decompression, and mesh-wide add and remove that raise unless every host agrees. Names must stay inside the store, be ones minimega takes literally (no glob characters, quotes, `#`, backslashes or whitespace), and not end with `-lock`, and files appear only when complete. A download lock records its owner and is created complete; one left by a killed process on the same host is detected and taken over. A lock held by a process on another host (a shared file system) cannot be checked: set `lock_timeout`, or remove it by hand. Extracting tarballs needs Python 3.10.12, 3.11.4, 3.12 or newer. |
| `minimega.cli` | `run()` and `run_script()` start `minimega -e`; `mesh_run()`, `ns_kill()`, `set_group_perms()` |
| `minimega.testing` | `FakeMinimega`, a fake minimega that serves the real protocol on a temporary socket, response builders, and `fake_time()` |
| `minimega.util` | `retry()`, `monotonic()`/`sleep()` and `WaitLog` for polling loops, `sha1_file()`, `safe_extract()` |

### Command and control on a mesh

`cc` commands are broadcast, and each host numbers them from its own counter.
A command ID therefore identifies a command only together with the host that
owns the client, and the `minimega.cc` helpers carry that host:

```python
import minimega
from minimega import responses

with minimega.connect(namespace="exp") as mm:
    uuid, host = mm.miniccc.locate_client("router")
    with mm.cc_filtered(f"uuid={uuid}"):
        cmd_id = responses.command_id_for_host(mm.cc_exec_once("hostname"), host)
    mm.miniccc.wait_for_command(cmd_id, client=uuid, host=host)
```

`mm.miniccc.exec_wait("router", "hostname")` does all of this and returns the exit
code, stdout and stderr as a `cc.ExecResult` (`exitcode`, `stdout`, `stderr`).
Its `timeout` bounds the whole call, from finding the client to reading the
exit code. `mm.miniccc.read_responses(prefix)` returns a `cc.CCResult` for each
client and command; `exitcode` is None for commands that record none (`cc recv`,
`cc send` and `cc background`).
Waits raise `cc.CCTimeout`, which is a `TimeoutError`. Missing VMs, clients and
commands raise `cc.CCError`. Both are also `minimega.Error` and
`RuntimeError`. The helpers wait for a VM that is still launching, so a VM
name that does not exist raises only after `client_grace` (`grace` for
`locate_client()`), 300 seconds by default.

### Testing

`minimega.testing.FakeMinimega` lets tests run code that uses the bindings
without a minimega:

```python
from minimega import testing

with testing.FakeMinimega(hosts=["h1", "h2"]) as fake:
    fake.on("vm info summary", [testing.vm_info_rows("h1", {"name": "a", "uuid": "u-1"}),
                                        testing.resp("h2")])
    with fake.connect() as mm:
        assert mm.vms.get("a", summary=True).uuid == "u-1"
    assert fake.commands == ["version", "vm info summary"]
```

Wrap code that polls in `testing.fake_time()` so it runs without sleeping:

```python
from minimega import testing

with testing.FakeMinimega() as fake:
    fake.on("cc commands", [testing.resp(header=testing.CC_COMMANDS_HEADER, rows=[])])
    with fake.connect() as mm, testing.fake_time() as clock:
        mm.miniccc.wait_for_prefix("scan", 3, timeout=60)  # raises CCTimeout at once
```

### Paths

`FileStore`, `mm.miniccc.responses_dir()`, `mm.miniccc.stream_recv()` and
`cli.set_group_perms()` need minimega's `-filepath` or `-base`. By default they
ask the minimega they are connected to, using its `args` command (minimega
releases since August 2024). Pass `files_dir` or `base_dir` explicitly when
this process sees those directories at a different path than minimega does,
for example when minimega runs in another container. Older releases cannot
report `-filepath`, so the helpers raise an error asking for it; `-base` is
taken from the command socket's directory.
