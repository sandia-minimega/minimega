# Python bindings


<a id="TOC_1."></a>

## Introduction

minimega includes Python bindings for its CLI that interact with minimega using
the domain socket. These bindings are automatically generated and allow the
user to drive minimega with Python scripts. The package needs Python 3.10 or
newer, and is type annotated, including every generated command.

The package has two layers:

* **Helpers** (see [Quick start](#TOC_2.) and [Helper modules](#TOC_6.)),
  reached from a connection as [`mm.vms`][minimega.minimega.vms], [`mm.hosts`][minimega.minimega.hosts] and [`mm.miniccc`][minimega.minimega.miniccc]. They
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

Connect with [`minimega.connect()`][minimega.connect], then use the helpers on the connection:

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
| [`mm.vms`][minimega.minimega.vms] ([`minimega.vms.VMs`][minimega.vms.VMs]) | [`list(filters)`][minimega.vms.VMs.list], [`get(name)`][minimega.vms.VMs.get] | [`vms.VM`][minimega.vms.VM] records from the hosts of the namespace |
| [`mm.hosts`][minimega.minimega.hosts] ([`minimega.hosts.Hosts`][minimega.hosts.Hosts]) | [`list()`][minimega.hosts.Hosts.list], [`get(name)`][minimega.hosts.Hosts.get], [`mesh_size()`][minimega.hosts.Hosts.mesh_size], [`command_history()`][minimega.hosts.Hosts.command_history]; [`mesh_run()`][minimega.hosts.Hosts.mesh_run], [`kill()`][minimega.hosts.Hosts.kill], [`set_group_perms()`][minimega.hosts.Hosts.set_group_perms] | [`hosts.Host`][minimega.hosts.Host] records and mesh facts; the commands' responses or whether they succeeded |
| [`mm.miniccc`][minimega.minimega.miniccc] ([`minimega.cc.CC`][minimega.cc.CC]) | [`exec_wait()`][minimega.cc.CC.exec_wait], [`send_wait()`][minimega.cc.CC.send_wait], [`stream_recv()`][minimega.cc.CC.stream_recv], [`mount_send()`][minimega.cc.CC.mount_send], [`mount_recv()`][minimega.cc.CC.mount_recv], [`locate_client()`][minimega.cc.CC.locate_client], [`filtered_vm()`][minimega.cc.CC.filtered_vm], [`clients()`][minimega.cc.CC.clients], [`commands()`][minimega.cc.CC.commands], [`read_responses()`][minimega.cc.CC.read_responses], the waits, [`kill_process()`][minimega.cc.CC.kill_process], [`delete_file()`][minimega.cc.CC.delete_file] | records, results, or nothing once the work is done |

Each helper module has two kinds of class: a record, such as [`vms.VM`][minimega.vms.VM] (one
VM, with fields like `uuid`, `state` and `tags`, and methods such as
[`virtio_serial_path()`][minimega.vms.VM.virtio_serial_path]), and the class that fetches records for a
connection, such as [`vms.VMs`][minimega.vms.VMs] ([`mm.vms`][minimega.minimega.vms]). So [`mm.vms.list()`][minimega.vms.VMs.list] returns
[`VM`][minimega.vms.VM] records, and [`mm.hosts.get(name)`][minimega.hosts.Hosts.get] returns a [`Host`][minimega.hosts.Host], whose
[`cpu_commit_ratio`][minimega.hosts.Host.cpu_commit_ratio] property gives committed vCPUs per CPU.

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
methods, so there is one name for each. The accessors follow [`namespace()`][minimega.minimega.namespace]
copies, so `ns.vms.list()` lists that namespace's VMs.

<a id="TOC_3."></a>

## The generated commands

The `pyapigen` tool generates the bindings module of the `minimega` Python
package (`lib/minimega/_bindings.py`); `import minimega` provides them. They
are the low-level layer: one method per minimega command, returning the raw
per-host responses. The Python bindings include docstrings for every minimega
command -- see `help(minimega)` or the
[generated Python API reference](../reference/python.md) for a full listing.
Prefer a helper where one exists (a generated method's docstring names it in a
"See also" line). Here's a simple example of a script that launches 10 VMs
with the generated methods, lists them with [`mm.vms`][minimega.minimega.vms], and then kills them:

```python
import minimega

with minimega.connect(debug=True) as mm:
    print('launching vms')
    mm.vm_launch_kvm(10)

    print('vms:')
    for vm in mm.vms.list():
        print(vm.name, vm.state)

    print('starting vms')
    mm.vm_start('all')

    print('vms:')
    for vm in mm.vms.list():
        print(vm.name, vm.state)

    print('killing vms')
    mm.vm_kill('all')

    print('flushing vms')
    mm.vm_flush()
```

[`connect()`][minimega.connect] checks the socket exists and that minimega answers, then returns
a [`minimega.minimega`][minimega.minimega] connection:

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
[`mm.check_version()`][minimega.minimega.check_version] tells whether every host runs the version these bindings
were built for, [`mm.flags()`][minimega.minimega.flags] returns minimega's command-line flags as a dict
(the generated `mm.args()` returns them as raw responses), and
[`mm.base_dir()`][minimega.minimega.base_dir] and [`mm.files_dir()`][minimega.minimega.files_dir] return its `-base` and `-filepath`.

### Threading and multiprocessing

A [`minimega`][minimega.minimega] client object owns a live socket connection, lock, and response
state. One connection is serial: all responses from one command must be read
before the next command can be issued. If the client is closed while streamed
responses are pending, the connection is closed and unread responses are
discarded with the socket. Use [`minimega.discard(mm)`][minimega.discard] to drain pending responses
when the response contents are not needed and the connection will continue to be
used.

Use one connection per process. Do not pickle a connected client or share it
across `multiprocessing` workers. Instead, call [`minimega.connect(...)`][minimega.connect] inside
each worker process.

The [`namespace()`][minimega.minimega.namespace] helper creates a shallow wrapper around the same underlying
connection. It is a convenience for namespace scoping, not a separate transport
or process-isolation boundary. Namespace wrappers share the parent connection's
socket, lock, and response state, so they should not outlive the parent
connection context.

<a id="TOC_4."></a>

## Running commands

For a command without a helper, the Python bindings include a [`print_rows`][minimega.print_rows]
function that prints the table rows of the responses it is given (for example
`minimega.print_rows(mm.tap())`), and [`minimega.responses.all_rows()`][minimega.responses.all_rows] returns
them as one dict per row. Each command method returns the
per-host responses of the first message of minimega's reply. Most commands
answer in one message, but some stream several. Due to the serial nature of the
minimega connection, all of them must be read before another command can be
issued; until then, the next command raises [`minimega.Error`][minimega.Error]. When more
messages are pending, the client's `moreResponses` attribute is true, and
[`streamResponses()`][minimega.minimega.streamResponses] returns a generator for them. [`minimega.discard(mm)`][minimega.discard]
discards them if no action is required in the Python script (and errors are
checked via `raise_errors`). To get every message at once, use
[`minimega.responses.read_all(mm, mm.vm_info())`][minimega.responses.read_all].

All commands have arguments based on the underlying CLI which are checked by
the Python bindings. If an argument is invalid, a [`ValueError`][ValueError] will be raised
with a description of the error.

The [`mm.miniccc`][minimega.minimega.miniccc] helpers set and clear the cc filter themselves. For raw
command-and-control operations, use [`cc_filtered(...)`][minimega.minimega.cc_filtered] to scope a group of
`cc` commands and automatically clear the filter when the block exits:

```python
with minimega.connect(namespace="exp") as mm:
    mm.miniccc.kill_process("os=linux", "iperf3")  # a helper: no filter to manage

    with mm.cc_filtered("os=linux"):
        mm.cc_background("iperf3 -s")
```

`cc_filtered` rejects blank filters, raises if setting the filter returns any
error, and clears the filter even when the block raises. If a timeout closed
the connection inside the block, the filter is cleared on a new connection; if
clearing fails while the block's own exception propagates, a [`RuntimeWarning`][RuntimeWarning]
reports it. Blocks do not nest within one namespace, because the inner one
would replace and then clear the outer filter: a nested block (or a helper
such as [`mm.miniccc.exec_wait()`][minimega.cc.CC.exec_wait] inside a block) for the same namespace raises
[`RuntimeError`][RuntimeError] before touching the filter. Blocks for different namespaces are
independent.

minimega keeps one cc filter per namespace, and setting it, running the
command and clearing it are three requests. `cc_filtered` blocks on one
connection (including its [`namespace()`][minimega.minimega.namespace] wrappers) run one at a time, but a
second connection that sets the same namespace's filter in between changes
which clients the command reaches. minimega records the filter in effect on
each command, so `mm.miniccc.exec_wait()`, [`send_wait()`][minimega.cc.CC.send_wait] and [`stream_recv()`][minimega.cc.CC.stream_recv]
check it right after creating their command and raise [`cc.FilterRaceError`][minimega.cc.FilterRaceError]
if another connection's filter was used; the command may already have reached
other clients by then. To avoid it, send a namespace's cc commands from one
connection, or give each process its own namespace.

### Types

Every command returns [`list[minimega.Response]`][minimega.Response], a `TypedDict` with the keys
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
            for vm in ns.vms.list():
                ns2.vm_launch_kvm(vm.name)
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

Records such as [`vms.VM`][minimega.vms.VM], [`hosts.Host`][minimega.hosts.Host], [`cc.Client`][minimega.cc.Client] and [`cc.Command`][minimega.cc.Command] are
pydantic models, validated as they are built: a `cc clients` row whose `ip`
column holds something other than IP addresses raises
[`pydantic.ValidationError`][pydantic_core.ValidationError] rather than producing a record with a bad value.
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
| [`minimega.responses`][minimega.responses] | [`rows()`][minimega.responses.rows], [`by_host()`][minimega.responses.by_host], [`first_row()`][minimega.responses.first_row], [`errors()`][minimega.responses.errors], [`raise_for_errors()`][minimega.responses.raise_for_errors], [`read_all()`][minimega.responses.read_all], [`command_ids()`][minimega.responses.command_ids] |
| [`minimega.values`][minimega.values] | Convert table cells: [`to_int()`][minimega.values.to_int], [`to_float()`][minimega.values.to_float], [`to_bool()`][minimega.values.to_bool], [`floats()`][minimega.values.floats], [`go_list()`][minimega.values.go_list] (`[a b]`), [`go_duration()`][minimega.values.go_duration] (`1h2m3s`), [`json_object()`][minimega.values.json_object], [`mac_address()`][minimega.values.mac_address]; pydantic field types for the same formats (`GoList`, `IPList`, `MacList`, `GoDuration`, ...) |
| [`minimega.vms`][minimega.vms] | [`VMs`][minimega.vms.VMs] ([`mm.vms`][minimega.minimega.vms]): [`list(filters)`][minimega.vms.VMs.list] merges the `vm info` of the namespace's hosts into [`VM`][minimega.vms.VM] records with parsed tags; [`get(name)`][minimega.vms.VMs.get]. [`VM.virtio_serial_path(base_dir)`][minimega.vms.VM.virtio_serial_path] gives a VM's virtio-serial socket below minimega's `-base` ([`mm.base_dir()`][minimega.minimega.base_dir]). |
| [`minimega.hosts`][minimega.hosts] | [`Hosts`][minimega.hosts.Hosts] ([`mm.hosts`][minimega.minimega.hosts]): [`list()`][minimega.hosts.Hosts.list] and [`get()`][minimega.hosts.Hosts.get] for the hosts of the client's namespace (just the connected host outside a namespace), as [`Host`][minimega.hosts.Host] records with a [`cpu_commit_ratio`][minimega.hosts.Host.cpu_commit_ratio] property; [`mesh_size()`][minimega.hosts.Hosts.mesh_size], [`command_history()`][minimega.hosts.Hosts.command_history]; [`mesh_run()`][minimega.hosts.Hosts.mesh_run] runs a `shell`, `background` or `tap` command on mesh hosts, this one included; [`kill()`][minimega.hosts.Hosts.kill] runs `pkill -f` on the namespace's hosts; [`set_group_perms()`][minimega.hosts.Hosts.set_group_perms] |
| [`minimega.cc`][minimega.cc] | [`CC`][minimega.cc.CC] ([`mm.miniccc`][minimega.minimega.miniccc]): [`clients()`][minimega.cc.CC.clients] and [`commands()`][minimega.cc.CC.commands] return [`Client`][minimega.cc.Client] and [`Command`][minimega.cc.Command] records; [`locate_client()`][minimega.cc.CC.locate_client], [`exec_wait()`][minimega.cc.CC.exec_wait], [`send_wait()`][minimega.cc.CC.send_wait], [`wait_for_command()`][minimega.cc.CC.wait_for_command], [`wait_for_prefix()`][minimega.cc.CC.wait_for_prefix], [`wait_for_exitcode()`][minimega.cc.CC.wait_for_exitcode], [`read_responses()`][minimega.cc.CC.read_responses], [`responses_dir()`][minimega.cc.CC.responses_dir], [`mount_send()`][minimega.cc.CC.mount_send], [`mount_recv()`][minimega.cc.CC.mount_recv], [`stream_recv()`][minimega.cc.CC.stream_recv], [`kill_process()`][minimega.cc.CC.kill_process], [`delete_file()`][minimega.cc.CC.delete_file] |
| [`minimega.files`][minimega.files] | [`FileStore`][minimega.files.FileStore]: downloads files from the mesh on demand, with lock files kept outside the shared file store (`lock_dir`, by default `filestore-locks` beside `-filepath`), QCOW2 backing files (looked up only for a QCOW2 image whose header names one, so other files need no `qemu-img`), optional decompression, and mesh-wide add and remove that raise unless every host agrees. Names must stay inside the store, be ones minimega takes literally (no glob characters, quotes, `#`, backslashes or whitespace), and files appear only when complete. A downloaded directory must match the files the mesh hosts list; a single file is taken as minimega publishes it, and minimega does not check its own copy of the parts into place, so a write failure on this host (a full disk) can leave it truncated. A download lock records its owner and is created complete; one left by a killed process on the same host is detected and taken over. A lock held by a process on another host (a shared file system), or one whose owner record this process may not read (another user's, under a restrictive umask), cannot be checked, so it stays even after its writer dies: set `lock_timeout`, or remove it by hand. Extracting tarballs needs Python 3.10.12, 3.11.4, 3.12 or newer. |
| [`minimega.testing`][minimega.testing] | [`FakeMinimega`][minimega.testing.FakeMinimega], a fake minimega that serves the real protocol on a temporary socket, response builders, and [`fake_time()`][minimega.testing.fake_time] |
| [`minimega.util`][minimega.util] | [`retry()`][minimega.util.retry], [`monotonic()`][minimega.util.monotonic]/[`sleep()`][minimega.util.sleep] and [`WaitLog`][minimega.util.WaitLog] for polling loops, [`sha1_file()`][minimega.util.sha1_file], [`safe_extract()`][minimega.util.safe_extract] |

### Command and control on a mesh

`cc` commands are broadcast, and each host numbers them from its own counter.
A command ID therefore identifies a command only together with the host that
owns the client, and the [`minimega.cc`][minimega.cc] helpers carry that host:

```python
import minimega
from minimega import responses

with minimega.connect(namespace="exp") as mm:
    uuid, host = mm.miniccc.locate_client("router")
    with mm.cc_filtered(f"uuid={uuid}"):
        cmd_id = responses.command_id_for_host(mm.cc_exec_once("hostname"), host)
    mm.miniccc.wait_for_command(cmd_id, client=uuid, host=host)
```

[`mm.miniccc.exec_wait("router", "hostname")`][minimega.cc.CC.exec_wait] does all of this and returns the exit
code, stdout and stderr as a [`cc.ExecResult`][minimega.cc.ExecResult] (`exitcode`, `stdout`, `stderr`).
Its `timeout` is one deadline for the whole call, from finding the client to
reading the exit code, checked between requests to minimega. It is not a hard
limit on how long the call takes: the connection's own `timeout` (see
[`connect()`][minimega.connect]) bounds each wait for data from minimega, not a
whole request, so a reply that keeps arriving is read to its end, and clearing
the cc filter afterwards can run past the deadline. [`mm.miniccc.read_responses(prefix)`][minimega.cc.CC.read_responses] returns a [`cc.CCResult`][minimega.cc.CCResult]
for each client and command; `exitcode` is None for commands that record none
(`cc recv`, `cc send` and `cc background`).
On a connection without a namespace, `exec_wait()`, [`send_wait()`][minimega.cc.CC.send_wait],
[`mount_send()`][minimega.cc.CC.mount_send], [`mount_recv()`][minimega.cc.CC.mount_recv], [`kill_process()`][minimega.cc.CC.kill_process] and
[`delete_file()`][minimega.cc.CC.delete_file] work in minimega's default namespace (`minimega`), so each
call stays in one namespace even if minimega's active one changes meanwhile.
The mount helpers mount the VM instance they located, by UUID. minimega mounts
the guest over 9P2000, which shows the guest's symbolic links on this host as
plain files that read their target inside the guest, so a copy cannot be led
outside the mount.
Waits raise [`cc.CCTimeout`][minimega.cc.CCTimeout], which is a [`TimeoutError`][TimeoutError]. Missing VMs, clients and
commands raise [`cc.CCError`][minimega.cc.CCError]. Both are also [`minimega.Error`][minimega.Error] and
[`RuntimeError`][RuntimeError]. The helpers wait for a VM that is still launching, so a VM
name that does not exist raises only after `client_grace` (`grace` for
[`locate_client()`][minimega.cc.CC.locate_client]), 300 seconds by default.

### Testing

[`minimega.testing.FakeMinimega`][minimega.testing.FakeMinimega] lets tests run code that uses the bindings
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

Wrap code that polls in [`testing.fake_time()`][minimega.testing.fake_time] so it runs without sleeping:

```python
from minimega import testing

with testing.FakeMinimega() as fake:
    fake.on("cc commands", [testing.resp(header=testing.CC_COMMANDS_HEADER, rows=[])])
    with fake.connect() as mm, testing.fake_time() as clock:
        mm.miniccc.wait_for_prefix("scan", 3, timeout=60)  # raises CCTimeout at once
```

### Paths

[`FileStore`][minimega.files.FileStore], [`mm.miniccc.responses_dir()`][minimega.cc.CC.responses_dir], [`mm.miniccc.stream_recv()`][minimega.cc.CC.stream_recv] and
[`mm.hosts.set_group_perms()`][minimega.hosts.Hosts.set_group_perms] need minimega's `-filepath` or `-base`. By default they
ask the minimega they are connected to, using its `args` command (minimega
releases since August 2024). Pass `files_dir` explicitly when this process sees
the file store at a different path than minimega does, for example when
minimega runs in another container. `mm.hosts.set_group_perms()` is the
exception: minimega runs its `chmod`, so its `base_dir` is the path as
minimega sees it, not this process's. So is [`mm.miniccc.send_wait()`][minimega.cc.CC.send_wait] given
an absolute path: minimega records a path below its `-filepath` relative to
it, so `send_wait()` needs minimega's own `-filepath` (its `files_dir`) only to
match such a path. Older releases cannot
report `-filepath`, so the helpers raise an error asking for it; `-base` is
taken from the command socket's directory.
