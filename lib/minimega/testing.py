# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
A fake minimega for testing code that uses the Python API.

[`FakeMinimega`][minimega.testing.FakeMinimega] serves minimega's JSON protocol on a
temporary UNIX socket, so real [`minimega.minimega`][minimega.minimega] clients connect
to it. Each command is answered from scripted replies, and every command received is
recorded::

    from minimega import testing

    with testing.FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on("vm info", [testing.vm_info_rows("h1", {"name": "a", "uuid": "u"}),
                            testing.resp("h2")])
        mm = fake.connect()
        ...
        assert fake.commands == ["version", "vm info"]

[`fake_time`][minimega.testing.fake_time] makes the polling helpers run without
sleeping::

    with testing.fake_time() as clock, pytest.raises(cc.CCTimeout):
        cc.CC(mm).wait_for_command("7", timeout=60)  # raises at once
    assert clock.now >= 60
"""

import json
import os
import re
import shutil
import socket
import tempfile
import threading
from collections.abc import Callable, Iterable, Iterator
from contextlib import contextmanager
from dataclasses import dataclass, field
from typing import Any, Final, TypeAlias
from unittest import mock

from . import _bindings, util

Resp: TypeAlias = dict[str, Any]


def resp(
    host: str = "localhost",
    header: Iterable[str] | None = None,
    rows: Iterable[Iterable[Any]] | None = None,
    error: str = "",
    data: Any = None,
    response: str = "",
) -> Resp:
    """
    Build one host's response. Like minimega, ``Header`` and ``Tabular`` are
    None when not given, and cells are converted to strings.
    """
    return {
        "Host": host,
        "Response": response,
        "Header": list(header) if header is not None else None,
        "Tabular": [[str(c) for c in row] for row in rows]
        if rows is not None
        else None,
        "Error": error,
        "Data": data,
    }


def table(
    host: str, header: Iterable[str], *records: dict[str, Any], **kwargs: Any
) -> Resp:
    """Build a table response from dicts; missing columns are ``""``."""
    header = list(header)
    return resp(
        host, header, [[r.get(col, "") for col in header] for r in records], **kwargs
    )


VM_INFO_HEADER: Final[tuple[str, ...]] = (
    "id",
    "name",
    "state",
    "uptime",
    "type",
    "uuid",
    "cc_active",
    "pid",
    "vlan",
    "bridge",
    "tap",
    "mac",
    "ip",
    "ip6",
    "memory",
    "vcpus",
    "disks",
    "vnc_port",
    "tags",
)
VM_INFO_SUMMARY_HEADER: Final[tuple[str, ...]] = (
    "id",
    "name",
    "state",
    "type",
    "uuid",
    "cc_active",
    "vlan",
)
CC_COMMANDS_HEADER: Final[tuple[str, ...]] = (
    "id",
    "prefix",
    "command",
    "responses",
    "issued",
    "background",
    "once",
    "sent",
    "received",
    "connectivity",
    "level",
    "filter",
)
CC_CLIENTS_HEADER: Final[tuple[str, ...]] = (
    "uuid",
    "hostname",
    "arch",
    "os",
    "ip",
    "mac",
    "capabilities",
)
HOST_HEADER: Final[tuple[str, ...]] = (
    "cpus",
    "load",
    "memused",
    "memtotal",
    "rx",
    "tx",
    "vms",
    "vmlimit",
    "androidvms",
    "cpucommit",
    "memcommit",
    "netcommit",
    "uptime",
    "qemu",
)
FILE_LIST_HEADER: Final[tuple[str, ...]] = ("dir", "name", "size", "modified")
FILE_STATUS_HEADER: Final[tuple[str, ...]] = (
    "filename",
    "tempdir",
    "completed",
    "queued",
)
MESH_STATUS_HEADER: Final[tuple[str, ...]] = (
    "size",
    "degree",
    "peers",
    "context",
    "port",
)
DISK_INFO_HEADER: Final[tuple[str, ...]] = (
    "image",
    "format",
    "virtualsize",
    "disksize",
    "backingfile",
    "inuse",
)


def vm_info_rows(
    host: str,
    *vms: dict[str, Any],
    header: Iterable[str] = VM_INFO_HEADER,
    data: Any = None,
) -> Resp:
    """
    A ``vm info`` response for ``host``. ``tags`` may be a dict; it is JSON-encoded.
    """
    records = []
    for vm in vms:
        vm = dict(vm)
        if isinstance(vm.get("tags"), dict):
            vm["tags"] = json.dumps(vm["tags"])
        records.append(vm)
    return table(host, header, *records, data=data)


def cc_commands_rows(
    host: str, *commands: dict[str, Any], header: Iterable[str] = CC_COMMANDS_HEADER
) -> Resp:
    """
    A ``cc commands`` response for ``host``. Unset columns get what minimega
    prints for a new command: ``responses`` and ``issued`` ``"0"``,
    ``background`` and ``once`` ``"false"``, and ``[]`` for the lists.
    """
    defaults = {
        "responses": "0",
        "issued": "0",
        "background": "false",
        "once": "false",
        "command": "[]",
        "sent": "[]",
        "received": "[]",
    }
    return table(host, header, *({**defaults, **c} for c in commands))


def cc_clients_rows(
    host: str, *clients: dict[str, Any], header: Iterable[str] = CC_CLIENTS_HEADER
) -> Resp:
    """A ``cc clients`` response for ``host``."""
    return table(host, header, *clients)


@dataclass
class Stream:
    """A reply sent as several messages; all but the last have ``More`` set."""

    messages: list[list[Resp]]


Reply: TypeAlias = (
    list[Resp] | Stream | Callable[[str, "re.Match[str] | None"], Any] | BaseException
)


@dataclass
class _Rule:
    pattern: "str | re.Pattern[str]"
    replies: list[Reply]
    calls: int = 0

    def match(self, command: str) -> "bool | re.Match[str] | None":
        if isinstance(self.pattern, re.Pattern):
            return self.pattern.fullmatch(command)
        return command == self.pattern

    def next(self) -> Reply:
        reply = self.replies[min(self.calls, len(self.replies) - 1)]
        self.calls += 1
        return reply


@dataclass
class Request:
    """A command received by [`FakeMinimega`][minimega.testing.FakeMinimega]."""

    raw: str
    command: str
    namespace: str | None = None


class FakeMinimega:
    """
    A fake minimega serving the JSON protocol on a temporary UNIX socket.

    Use it as a context manager, or call [`start`][minimega.testing.FakeMinimega.start]
    and [`stop`][minimega.testing.FakeMinimega.stop].

    * [`on`][minimega.testing.FakeMinimega.on] scripts the reply to a command.
    * Unscripted commands get an "invalid command" error, except ``version``,
      which reports [`minimega.__version__`][minimega.__version__] from every host, and
      ``args``, which reports ``base_dir`` as ``base`` and ``files_dir`` as ``filepath``
      from the first host. Script ``args`` with [`on`][minimega.testing.FakeMinimega.on]
      to change that, or with an exception to simulate a minimega without it.
    * A ``namespace <name>`` prefix, which the bindings add for a client bound
      to a namespace, is removed before matching and kept in
      ``Request.namespace``.

    Args:
        hosts: The host names in the fake mesh. Default replies have one
            response per host.
        version: The version text the ``version`` command reports.
    """

    def __init__(
        self, hosts: Iterable[str] = ("localhost",), version: str | None = None
    ) -> None:
        self.hosts = list(hosts)
        self.version = (
            version if version is not None else f"minimega {_bindings.__version__}"
        )
        self.requests: list[Request] = []
        self._rules: list[_Rule] = []
        self._lock = threading.Lock()
        self._dir: str | None = None
        self.path = ""
        self._server: socket.socket | None = None
        self._threads: list[threading.Thread] = []
        self._conns: list[socket.socket] = []
        self._stopping = False
        self.base_dir = ""
        self.files_dir = ""

    # --- scripting -------------------------------------------------------

    def on(self, pattern: "str | re.Pattern[str]", *replies: Reply) -> "FakeMinimega":
        """
        Script the reply to commands matching ``pattern``: an exact command
        string, or a compiled regular expression that must match the whole
        command. Later rules take precedence.

        Each call consumes the next reply; the last one repeats. A reply is:

        * a list of per-host responses (see [`resp`][minimega.testing.resp]);
        * a [`Stream`][minimega.testing.Stream] of several such lists;
        * an exception, sent as an error from the first host; or
        * a callable ``f(command, match)`` that returns one of the above.

        With no replies, every host answers with an empty, successful response.
        """
        if not replies:
            replies = (lambda _cmd, _m: [resp(h) for h in self.hosts],)
        with self._lock:
            self._rules.insert(0, _Rule(pattern, list(replies)))
        return self

    def ok(self, *patterns: "str | re.Pattern[str]") -> "FakeMinimega":
        """Answer each of ``patterns`` with an empty success from every host."""
        for pattern in patterns:
            self.on(pattern)
        return self

    @property
    def commands(self) -> list[str]:
        """The commands received so far, without namespace prefixes."""
        with self._lock:
            return [r.command for r in self.requests]

    def calls(self, pattern: "str | re.Pattern[str]") -> list[str]:
        """The received commands that match ``pattern``."""
        rule = _Rule(pattern, [])
        return [c for c in self.commands if rule.match(c)]

    # --- lifecycle -------------------------------------------------------

    def start(self) -> "FakeMinimega":
        """Start serving. The socket is at ``path``, inside ``base_dir``."""
        self._stopping = False
        self._dir = tempfile.mkdtemp(prefix="fake-minimega-")
        self.base_dir = self._dir
        self.files_dir = os.path.join(self._dir, "files")
        os.makedirs(self.files_dir)
        self.path = os.path.join(self._dir, "minimega")
        self._server = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self._server.bind(self.path)
        self._server.listen()
        thread = threading.Thread(
            target=self._accept, name="fake-minimega", daemon=True
        )
        thread.start()
        self._threads.append(thread)
        return self

    def stop(self) -> None:
        """Stop serving, close every connection and remove the socket."""
        with self._lock:
            self._stopping = True
        if self._server is not None:
            try:
                self._server.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
            self._server.close()
            self._server = None
        with self._lock:
            conns, self._conns = self._conns, []
        for conn in conns:
            try:
                conn.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
            conn.close()
        for thread in self._threads:
            thread.join(timeout=5)
        self._threads = []
        if self._dir:
            shutil.rmtree(self._dir, ignore_errors=True)
            self._dir = None

    def __enter__(self) -> "FakeMinimega":
        return self.start()

    def __exit__(self, *exc_info: object) -> None:
        self.stop()

    def connect(self, **kwargs: Any) -> _bindings.minimega:
        """
        Return a [`minimega.connect`][minimega.connect] client for this server. The
        version is checked, so the first command recorded is ``version``, but a mismatch
        is not logged (``warn_version=False``); pass ``check_version=False`` to skip the
        ``version`` request.
        """
        kwargs.setdefault("warn_version", False)
        kwargs.setdefault("retries", 1)
        return _bindings.connect(self.path, **kwargs)

    # --- serving -----------------------------------------------------------

    def _accept(self) -> None:
        while True:
            server = self._server
            if server is None:
                return
            try:
                conn, _ = server.accept()
            except OSError:
                return
            with self._lock:
                # stop() may have taken its snapshot of the connections
                # already; close this one rather than leak it.
                if self._stopping:
                    conn.close()
                    return
                self._conns.append(conn)
            thread = threading.Thread(target=self._serve, args=(conn,), daemon=True)
            thread.start()
            self._threads.append(thread)

    def _serve(self, conn: socket.socket) -> None:
        decoder = json.JSONDecoder()
        buffer = ""
        try:
            while True:
                data = conn.recv(65536)
                if not data:
                    return
                buffer += data.decode("utf-8")
                while True:
                    buffer = buffer.lstrip()
                    if not buffer:
                        break
                    try:
                        message, end = decoder.raw_decode(buffer)
                    except json.JSONDecodeError:
                        break
                    buffer = buffer[end:]
                    for line in self._handle(message.get("Command", "")):
                        conn.sendall(line)
        except OSError:
            return
        finally:
            conn.close()

    def _handle(self, raw: str) -> list[bytes]:
        command, namespace = raw, None
        match = re.fullmatch(r"namespace (\S+) (.*)", raw, re.DOTALL)
        if match:
            namespace, command = match.group(1), match.group(2)
        with self._lock:
            self.requests.append(Request(raw, command, namespace))
            rule = next((r for r in self._rules if r.match(command)), None)
            reply = rule.next() if rule else None

        if rule is None:
            if command == "version":
                reply = [resp(h, response=self.version) for h in self.hosts]
            elif command == "args":
                reply = [
                    resp(
                        self.hosts[0],
                        ["base", "filepath"],
                        [[self.base_dir, self.files_dir]],
                    )
                ]
            else:
                reply = [resp(self.hosts[0], error=f"invalid command: `{command}`")]
        elif callable(reply) and not isinstance(reply, BaseException):
            m = (
                rule.pattern.fullmatch(command)
                if isinstance(rule.pattern, re.Pattern)
                else None
            )
            reply = reply(command, m)

        if isinstance(reply, BaseException):
            reply = [resp(self.hosts[0], error=str(reply))]
        # An empty stream would leave the client waiting; answer with nothing.
        messages: list[Any] = (
            (reply.messages or [[]]) if isinstance(reply, Stream) else [reply]
        )
        return [
            (json.dumps({"Resp": msg, "More": i < len(messages) - 1}) + "\n").encode()
            for i, msg in enumerate(messages)
        ]


@dataclass
class FakeClock:
    """
    A clock whose ``sleep`` advances ``now`` instead of blocking;
    ``sleeps`` records each sleep. Install it with
    [`fake_time`][minimega.testing.fake_time]. Subclass it to act at a given time, for
    example to simulate a guest that writes a file after a few polls.
    """

    now: float = 0.0
    sleeps: list[float] = field(default_factory=list)

    def monotonic(self) -> float:
        return self.now

    def sleep(self, seconds: float) -> None:
        self.sleeps.append(seconds)
        self.now += seconds


@contextmanager
def fake_time(clock: FakeClock | None = None) -> Iterator[FakeClock]:
    """
    Within the block, run every polling helper in this package on ``clock``
    (a new [`FakeClock`][minimega.testing.FakeClock] by default) and yield it. Only
    [`minimega.util.monotonic`][minimega.util.monotonic] and
    [`minimega.util.sleep`][minimega.util.sleep] are replaced; [`time`][time] itself is
    untouched.
    """
    clock = clock if clock is not None else FakeClock()
    # Look the methods up at each call, so a test may replace clock.sleep.
    with (
        mock.patch.object(util, "monotonic", lambda: clock.monotonic()),
        mock.patch.object(util, "sleep", lambda seconds: clock.sleep(seconds)),
    ):
        yield clock
