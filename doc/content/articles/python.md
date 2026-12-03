# Python bindings


<a id="TOC_1."></a>

## Introduction

minimega includes Python bindings for its CLI that interact with minimega using
the domain socket. These bindings are automatically generated and allow the
user to drive minimega with Python scripts. The package needs Python 3.10 or
newer, and is type annotated, including every generated command.

The package also has hand-written helper modules (see
[Helper modules](#TOC_5.)) for the work that projects built on minimega
otherwise each do themselves:

* [FIREWHEEL](https://sandialabs.github.io/firewheel/), an experiment
  orchestration framework;
* [phēnix](https://phenix.sceptre.dev), an orchestration platform for
  emulation experiments; and
* [SCORCH](https://phenix.sceptre.dev/latest/scorch/), phēnix's
  scenario orchestration and automation framework.

<a id="TOC_2."></a>

## General Usage

The `pyapigen` tool generates the bindings module of the `minimega` Python
package (`lib/minimega/_bindings.py`); `import minimega` provides them.
The Python bindings include docstrings for every minimega command -- see
`help(minimega)` or the [generated Python API reference](../reference/python.md)
for a full listing. Here's a simple example of a script to launch 10 VMs,
display their info, and then kill them:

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

The `connect` method wraps `minimega.minimega.__init__`:

```text
>>> help(minimega.connect)

connect(path: str = '/tmp/minimega/minimega', raise_errors: bool = True, debug: bool = False, namespace: str | None = None, timeout: float | None = None, warn_version: bool = True) -> 'minimega'
    Connect to the minimega instance with UNIX socket at <path> and return a
    new minimega API object. See help(minimega.minimega) for an explanation of
    the other parameters.

    If <warn_version> is set, a warning is printed when the minimega instance
    reports a different version than the one these bindings were built for.
    Set it to False to suppress the warning; minimega.client.check_version()
    returns the result instead.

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

<a id="TOC_3."></a>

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
`minimega.client.call(mm, mm.vm_info)` or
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
each command, so `cc.exec_wait()`, `cc.send_wait()` and `cc.stream_recv()`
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

<a id="TOC_4."></a>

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

<a id="TOC_5."></a>

## Helper modules

The package also has hand-written modules, imported on first use, for tasks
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
| `minimega.client` | `connect()` checks the socket exists, bounds the version check with a timeout and retries it, and logs a version mismatch. `call()` runs a command and returns every response, including streamed messages; with `all_hosts=True`, per-host errors come back as rows instead of being raised. `args()`, `base_dir()` and `files_dir()` report the connected minimega's command-line flags. |
| `minimega.responses` | `rows()`, `by_host()`, `first_row()`, `errors()`, `raise_for_errors()`, `read_all()`, `command_ids()` |
| `minimega.values` | Convert table cells: `to_int()`, `to_float()`, `to_bool()`, `floats()`, `go_list()` (`[a b]`), `go_duration()` (`1h2m3s`), `json_object()`, `mac_address()`; pydantic field types for the same formats (`GoList`, `IPList`, `MacList`, `GoDuration`, ...) |
| `minimega.vms` | `vm_info()` merges every host's `vm info` into `VM` records with parsed tags; `vm_uuid()`, `filter_vms()`, `virtio_serial_path()` |
| `minimega.hosts` | `hosts()`, `host()`, `cpu_commit_ratio()` for the hosts of the client's namespace (just the connected host outside a namespace); `mesh_size()`, `history()` |
| `minimega.cc` | `clients()` and `commands()` return `Client` and `Command` records; `locate_client()`, `exec_wait()`, `send_wait()`, `wait_for_command()`, `wait_for_prefix()`, `wait_for_exitcode()`, `read_responses()`, `mount_send()`, `mount_recv()`, `stream_recv()`, `kill_process()`, `delete_file()` |
| `minimega.files` | `FileStore`: downloads files from the mesh on demand, with `-lock` files, QCOW2 backing files, optional decompression, and mesh-wide add and remove that raise unless every host agrees. Names must stay inside the store and be ones minimega takes literally (no glob characters, quotes, `#`, backslashes or whitespace), and files appear only when complete. A download lock records its owner and is created complete; one left by a killed process is detected and taken over. Extracting tarballs needs Python 3.10.12, 3.11.4, 3.12 or newer. |
| `minimega.cli` | `run()` and `run_script()` start `minimega -e`; `mesh_run()`, `ns_kill()`, `set_group_perms()` |
| `minimega.testing` | `FakeMinimega`, a fake minimega that serves the real protocol on a temporary socket, response builders, and `fake_time()` |
| `minimega.util` | `retry()`, `monotonic()`/`sleep()` and `WaitLog` for polling loops, `sha1_file()`, `safe_extract()` |

### Command and control on a mesh

`cc` commands are broadcast, and each host numbers them from its own counter.
A command ID therefore identifies a command only together with the host that
owns the client, and the `minimega.cc` helpers carry that host:

```python
from minimega import cc, client

with client.connect(namespace="exp") as mm:
    uuid, host = cc.locate_client(mm, "router")
    with mm.cc_filtered(f"uuid={uuid}"):
        cmd_id = cc.command_id_for_host(mm.cc_exec_once("hostname"), host)
    cc.wait_for_command(mm, cmd_id, client=uuid, host=host)
```

`cc.exec_wait(mm, "router", "hostname")` does all of this and returns the exit
code, stdout and stderr as a `cc.ExecResult` (`exitcode`, `stdout`, `stderr`).
Waits raise `cc.CCTimeout`, which is a `TimeoutError`. Missing VMs, clients and
commands raise `cc.CCError`. Both are also `minimega.Error` and
`RuntimeError`. The helpers wait for a VM that is still launching, so a VM
name that does not exist raises only after `client_grace` (`grace` for
`locate_client()`), 300 seconds by default.

### Testing

`minimega.testing.FakeMinimega` lets tests run code that uses the bindings
without a minimega:

```python
from minimega import testing, vms

with testing.FakeMinimega(hosts=["h1", "h2"]) as fake:
    fake.on("vm info summary", [testing.vm_info_rows("h1", {"name": "a", "uuid": "u-1"}),
                                        testing.resp("h2")])
    with fake.connect() as mm:
        assert vms.vm_uuid(mm, "a") == "u-1"
    assert fake.commands == ["version", "vm info summary"]
```

Wrap code that polls in `testing.fake_time()` so it runs without sleeping:

```python
from minimega import cc, testing

with testing.FakeMinimega() as fake:
    fake.on("cc commands", [testing.resp(header=testing.CC_COMMANDS_HEADER, rows=[])])
    with fake.connect() as mm, testing.fake_time() as clock:
        cc.wait_for_prefix(mm, "scan", 3, timeout=60)  # raises CCTimeout at once
```

### Paths

`FileStore`, `cc.responses_dir()`, `cc.stream_recv()` and
`cli.set_group_perms()` need minimega's `-filepath` or `-base`. By default they
ask the minimega they are connected to, using its `args` command (minimega
releases since August 2024). Pass `files_dir` or `base_dir` explicitly when
this process sees those directories at a different path than minimega does,
for example when minimega runs in another container. Older releases cannot
report `-filepath`, so the helpers raise an error asking for it; `-base` is
taken from the command socket's directory.
