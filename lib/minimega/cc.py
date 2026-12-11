# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Command and control (miniccc) helpers: find clients, run commands, wait for
results, read responses and move files.

These rules from running miniccc on a mesh shape the API:

* ``cc`` commands are broadcast, and every host numbers them from its own
  counter, so a command ID only means something together with the host that
  owns the client. :meth:`CC.locate_client` returns that host; pass it on as
  ``host``.
* Clients check in about every five seconds, so one missing ``cc clients``
  row is a sample, not proof that a client is gone. The helpers retry until a
  grace period expires.
* Only the host running a VM has its answers. The others report errors such as
  "no client", so the helpers read every host's answer with
  the connection's ``errors_as_rows()``.
* Columns are read by name, because they differ between minimega releases
  (before 3.3.0 ``cc commands`` had no ``issued`` column).
* minimega keeps one cc filter per namespace, and setting it, sending the
  command and clearing it are separate requests. The helpers set it with
  :meth:`minimega.minimega.cc_filtered`, which serializes the helpers on one
  connection but cannot stop another connection from changing the same
  namespace's filter in between. minimega records the filter in effect on
  each command, so the single-VM helpers (:meth:`CC.exec_wait`,
  :meth:`CC.send_wait`, :meth:`CC.stream_recv`) check it right after creating the
  command and raise :class:`FilterRaceError` if it is not theirs. The command
  may already have reached other clients by then; the error says so. To
  avoid it, send a namespace's cc commands from one connection (or one
  process), or give each process its own namespace.

The waits read the time through :mod:`minimega.util`, so tests can run them
without sleeping (see :func:`minimega.testing.fake_time`).
"""

import contextlib
import errno
import os
import re
import shutil
import tempfile
from collections.abc import Callable, Collection, Iterator, Mapping
from pathlib import Path
from typing import Any, Final, Literal, TypeVar

from loguru import logger as log
from pydantic import Field, NonNegativeInt

from . import _bindings, util, values
from . import responses as _responses
from .responses import command_id_for_host, command_ids  # noqa: F401 - re-exported
from .util import WaitLog
from .vms import VMs

# Defaults, in seconds. They match phenix-apps' PHENIX_CC_* settings.
CLIENT_GRACE: Final[float] = 300.0
SEND_GRACE: Final[float] = 300.0
EXITCODE_GRACE: Final[float] = 10.0
POLL: Final[float] = 2.0
COMMAND_POLL: Final[float] = 1.0
LIVENESS_INTERVAL: Final[float] = 10.0
LOG_INTERVAL: Final[float] = 10.0
LOG_MAX_INTERVAL: Final[float] = 320.0


class CCError(_bindings.Error, RuntimeError):
    """A cc operation failed: the VM, client or command could not be found."""


class CCTimeout(CCError, TimeoutError):
    """A cc wait ran out of time."""


class FilterRaceError(CCError):
    """
    A command was created with another caller's cc filter, because that
    caller changed the namespace's filter in between. It may have reached
    clients other than the intended one.
    """


class ExecResult(values.Record):
    """The result of :meth:`CC.exec_wait`. Missing output is ``""``."""

    id: str
    cmd: str
    exitcode: int
    stdout: str = ""
    stderr: str = ""


class CCResult(values.Record):
    """
    One client's answer to a command, from :meth:`CC.read_responses`.
    ``all_output`` holds every file in the client's response directory,
    each as ``<name>:`` and its contents, including files other than
    stdout and stderr. ``exitcode`` is None for a command that records no
    exit code: one that ran no program (``cc recv``, ``cc send``) or ran
    it in the background.
    """

    id: str
    uuid: str
    host: str
    exitcode: int | None
    stdout: str = ""
    stderr: str = ""
    all_output: str = ""


class Client(values.Record):
    """
    One miniccc client from ``cc clients``, validated: ``ips`` must be IP
    addresses and ``macs`` MAC addresses (lower case), or
    :class:`pydantic.ValidationError` is raised. ``host`` is the minimega host
    that owns the client; ``raw`` holds every column as a string.
    """

    uuid: str
    host: str = ""
    hostname: str = ""
    arch: str = ""
    os: str = ""
    ips: values.IPList = Field(default_factory=list)
    macs: values.MacList = Field(default_factory=list)
    capabilities: list[str] = Field(default_factory=list)
    raw: dict[str, str] = Field(default_factory=dict)

    @classmethod
    def from_row(cls, row: Mapping[str, str], host: str = "") -> "Client":
        """
        Build a :class:`Client` from one ``cc clients`` row answered by ``host``.

        Raises:
            pydantic.ValidationError: an IP or MAC address is malformed.
        """
        caps = row.get("capabilities", "")
        return cls(
            uuid=row.get("uuid", ""),
            host=host,
            hostname=row.get("hostname", ""),
            arch=row.get("arch", ""),
            os=row.get("os", ""),
            ips=row.get("ip"),
            macs=row.get("mac"),
            capabilities=[c for c in caps.split(",") if c],
            raw=dict(row),
        )


class Command(values.Record):
    """
    One command from ``cc commands`` on ``host``, validated. IDs are per-host.
    ``command``, ``sent`` and ``received`` are parsed from Go's ``[a b]`` list
    format, which joins elements with spaces; use ``raw`` for the exact text.
    """

    id: str = Field(pattern=r"^\d+$")
    host: str = ""
    prefix: str = ""
    command: values.GoList[str] = Field(default_factory=list)
    responses: NonNegativeInt = 0
    background: bool = False
    once: bool = False
    sent: values.GoList[str] = Field(default_factory=list)
    received: values.GoList[str] = Field(default_factory=list)
    filter: str = ""
    raw: dict[str, str] = Field(default_factory=dict)

    @classmethod
    def from_row(cls, row: Mapping[str, str], host: str = "") -> "Command":
        """
        Build a :class:`Command` from a ``cc commands`` row answered by ``host``.

        Raises:
            pydantic.ValidationError: a column does not convert.
        """
        known = {k: row[k] for k in _COMMAND_COLUMNS if k in row}
        return cls(host=host, raw=dict(row), **known)


_COMMAND_COLUMNS: Final[frozenset[str]] = frozenset(Command.model_fields) - {
    "host",
    "raw",
}

_R = TypeVar("_R", Client, Command)


def _records(resps: list[_bindings.Response], cls: type[_R]) -> list[_R]:
    return [
        cls.from_row(row, resp.get("Host", ""))
        for resp in resps
        for row in _responses.rows(resp)
    ]


# --- validation -----------------------------------------------------------


def validate_token(value: str) -> str:
    """
    Return ``value`` if it is safe to place in a minimega command as one word:
    not empty, and with no whitespace, quotes, backslashes or ``#``.

    minimega's lexer ends a command at a ``#`` anywhere in a word, so ``clear
    pipe #`` would run as ``clear pipe`` and delete every pipe.

    Raises:
        ValueError: ``value`` is not a single safe token.
    """
    if not isinstance(value, str) or not value or re.search(r"[\s'\"#\\]", value):
        raise ValueError(f"invalid minimega command token '{value}'")
    return value


def validate_filter(value: str) -> str:
    """
    Return ``value`` if it can be wrapped in single quotes in a minimega
    command (for example a capture filter): spaces are allowed, but quotes,
    backslashes, ``#`` and line breaks are not.

    A backslash is an escape inside quotes too, so it is refused rather than
    doubled: ``capture pcap filter`` is re-lexed on each host from its rendered
    text, which quotes only items that contain whitespace.

    Raises:
        ValueError: ``value`` contains one of those characters.
    """
    if any(c in value for c in "'\"\\#\n\r"):
        raise ValueError(f"invalid characters in capture filter '{value}'")
    return value


def _safe_join(base: str | Path, *parts: str | Path) -> Path:
    resolved = Path(base).resolve()
    joined = resolved.joinpath(*parts).resolve()
    if joined != resolved and not joined.is_relative_to(resolved):
        raise ValueError(f"path '{joined}' escapes base directory '{resolved}'")
    return joined


# --- clients --------------------------------------------------------------


# --- waiting for commands -------------------------------------------------


def _sleep_until(poll: float, deadline: float | None) -> None:
    """Sleep ``poll`` seconds, but not past ``deadline`` (None: no deadline)."""
    if deadline is None:
        util.sleep(poll)
    else:
        util.sleep(max(0.0, min(poll, deadline - util.monotonic())))


# --- responses ------------------------------------------------------------

# A `cc responses` file header, `<id>/<uuid>/<file>:`, on a line of its own.
_RESPONSE_HEADER: Final[re.Pattern[str]] = re.compile(
    r"^(\d+)/(\w+(?:-\w+){4})/(.+):$", re.MULTILINE
)


def _response_files(text: str) -> dict[tuple[str, str], dict[str, str]]:
    """
    Split ``cc responses`` text into ``{(id, uuid): {file: contents}}``.

    minimega prints each response file as a header line followed by its
    contents, so the text is split on whole header lines only; the contents
    may contain ``/`` or ``:``. Contents are stripped of surrounding
    whitespace.
    """
    files: dict[tuple[str, str], dict[str, str]] = {}
    headers = list(_RESPONSE_HEADER.finditer(text))
    ends = [h.start() for h in headers[1:]] + [len(text)]
    for header, end in zip(headers, ends, strict=False):
        cmd_id, uuid, name = header.groups()
        files.setdefault((cmd_id, uuid), {})[name] = text[header.end() : end].strip()
    return files


def _response_outputs(resp: Mapping[str, Any]) -> dict[tuple[str, str], dict[str, str]]:
    """
    ``{(id, uuid): {file: contents}}`` for one host's ``cc responses`` reply.

    minimega releases since October 2026 also return the output as structured
    ``Data`` (``ID``, ``UUID``, ``Stdout``, ``Stderr``), which is used when
    present: in the text, a line of output that looks like a response header
    cannot be told apart from one. ``Data`` has only stdout and stderr, so
    the client's other response files are taken from the text, with the
    stdout and stderr sections removed first. Older releases are parsed with
    :func:`_response_files`. Contents are stripped of surrounding whitespace
    either way; files with no contents are left out of ``Data`` replies.
    """
    data = resp.get("Data")
    text = resp.get("Response") or ""
    if isinstance(data, list) and all(
        isinstance(d, Mapping) and "ID" in d and "UUID" in d for d in data
    ):
        known = {(str(d["ID"]), str(d["UUID"])): d for d in data}
        out: dict[tuple[str, str], dict[str, str]] = {}
        for key, d in known.items():
            files = {
                name: str(d.get(field) or "").strip()
                for name, field in _STDIO
                if d.get(field)
            }
            out[key] = files or {"stdout": ""}
        for key, files in _other_files(text, known).items():
            out[key].update(files)
        return out
    return _response_files(text)


_STDIO: Final[tuple[tuple[str, str], ...]] = (
    ("stdout", "Stdout"),
    ("stderr", "Stderr"),
)


def _other_files(
    text: str, known: Mapping[tuple[str, str], Mapping[str, Any]]
) -> dict[tuple[str, str], dict[str, str]]:
    """
    The response files other than stdout and stderr in ``cc responses`` text,
    for the clients in ``known`` (the structured ``Data``).

    The text is read section by section. A stdout or stderr section is
    skipped by the exact length ``Data`` gives for it, so its contents are
    never read as headers. Another file's section runs to the next header
    line, which a header-shaped line inside it would end early; when that
    puts the text out of step with ``Data`` (the next stdout or stderr
    section is not where its length says), the other files cannot be told
    apart and none are returned, with a warning.
    """
    found: dict[tuple[str, str], dict[str, str]] = {}
    fields = dict(_STDIO)
    pos = 0
    while True:
        while text.startswith("\n", pos):
            pos += 1  # the blank line between commands' sections
        if pos >= len(text):
            return found
        header = _RESPONSE_HEADER.match(text, pos)
        if header is None:
            break
        cmd_id, uuid, name = header.groups()
        key = (cmd_id, uuid)
        body = header.end() + 1
        if name in fields and key in known:
            expected = str(known[key].get(fields[name]) or "") + "\n"
            if not text.startswith(expected, body):
                break
            pos = body + len(expected)
            continue
        following = _RESPONSE_HEADER.search(text, body)
        end = following.start() if following else len(text)
        if key in known and name not in fields:
            found.setdefault(key, {})[name] = text[body:end].strip()
        pos = end
    log.warning(
        "cc responses text does not match its structured data; response "
        "files other than stdout and stderr are left out"
    )
    return {}


#: minimega's default namespace, whose cc files have no namespace directory.
DEFAULT_NAMESPACE: Final[str] = "minimega"


def _responses_root(files_dir: str | Path, namespace: str) -> Path:
    """Where minimega keeps ``namespace``'s cc responses below ``files_dir``."""
    if namespace == DEFAULT_NAMESPACE:
        return _safe_join(files_dir, "miniccc_responses")
    return _safe_join(files_dir, namespace, "miniccc_responses")


# --- running commands -----------------------------------------------------


def _sent_names(src: str, namespace: str) -> list[str]:
    """
    The paths ``cc commands`` may show in ``sent`` for ``cc send <src>``,
    relative to the file store and keeping directories, in the order
    minimega tries them: ``src`` itself, and then, if that is not in the
    store, ``<namespace>/<src>``. Which one minimega used depends on which
    file exists, so both are accepted.
    """
    rel = os.path.normpath(src).lstrip("/")
    names = [rel]
    # "exp/x" is tried as "exp/exp/x" too, when "exp/x" is not in the store.
    if namespace and namespace != DEFAULT_NAMESPACE:
        names.append(f"{namespace}/{rel}")
    return names


_CMD_SPECIAL: Final[frozenset[str]] = frozenset('"%!&|<>^()')


# --- moving files ---------------------------------------------------------


@contextlib.contextmanager
def _mounted(
    mm: _bindings.minimega,
    vm: str,
    mount_root: str | Path,
    settle: float,
    *guest_paths: str,
) -> Iterator[list["_GuestPath"]]:
    """
    Mount ``vm``'s file system on a new directory in ``mount_root`` for the
    block, then clear the mount and remove the directory. Yields the local
    paths of ``guest_paths`` (relative to the guest's root) in the mount.

    The mount is cleared by its path, never by VM: minimega refuses a second
    mount of a VM, and clearing by VM would tear down the other caller's
    mount. A failed ``cc mount`` is cleared by path too, in case minimega
    mounted it and only the reply was lost. minimega only logs a failed unmount, so
    after ``settle`` seconds (miniccc unmounts asynchronously) the path is
    checked too.

    The directory is removed with :func:`os.rmdir`, never recursively, so a
    mount that is still in place cannot have the guest's files deleted.

    A failed clear is retried on a new connection, and the path is checked
    whether or not the clear succeeded.

    Each guest path is checked twice: before mounting, and again once the
    guest's files are visible, because a symbolic link in the guest (to
    ``/etc``, say) resolves against this host's file system.

    After ``settle`` seconds the directory must be a mount point here, or
    the block does not run: a minimega in another mount namespace (a
    container without shared propagation) mounts where this process cannot
    see it, and copying would then write to the empty directory instead.

    Raises:
        ValueError: a guest path escapes the mount.
        CCError: the mount is not visible here, the directory is still a
            mount point afterwards (it is then left in place), or clearing
            the mount failed.
    """
    path = tempfile.mkdtemp(dir=mount_root)
    try:
        for p in guest_paths:
            _safe_join(path, p)
        try:
            # One argument to minimega, whatever mount_root contains. Errors
            # are checked here too, for a client that does not raise them.
            errs = _responses.errors(mm._call(mm.cc_mount, vm, util.quote(path)))
            if errs:
                raise CCError(f"cc mount of {vm} at {path} failed: {errs}")
            util.sleep(settle)
            if not os.path.ismount(path):
                raise CCError(
                    f"minimega mounted {vm} at {path}, but it is not a mount "
                    "point here: minimega runs in another mount namespace (in "
                    "a container, give mount_root shared mount propagation)"
                )
        except BaseException as exc:
            # minimega may have mounted it even though the reply was lost. A
            # timeout closes the connection, so clear by this unique path (it
            # cannot touch another caller's mount of the VM) on a new one.
            _clear_mount_after_failure(mm, vm, path, settle, exc)
            raise
        try:
            yield [_GuestPath(path, p) for p in guest_paths]
        finally:
            clear_error: Exception | None = None
            try:
                _clear_mount(mm, path)
            except Exception as exc:
                clear_error = exc
            util.sleep(settle)
            if os.path.ismount(path):
                raise CCError(
                    f"{path} is still mounted after clearing the cc mount of "
                    f"{vm}; unmount it by hand"
                ) from clear_error
            if clear_error is not None:
                raise CCError(
                    f"clearing the cc mount of {vm} at {path} failed: "
                    f"{clear_error}; it is not mounted here any more, but "
                    f"minimega may still list it: run 'clear cc mount {path}'"
                ) from clear_error
    finally:
        with contextlib.suppress(OSError):
            os.rmdir(path)


def _no_links_in_the_way(
    src_root: str | Path, dst_root: str | Path
) -> Callable[[str, list[str]], list[str]]:
    """
    A :func:`shutil.copytree` ``ignore`` callback that copies everything but
    raises ValueError if an entry would be written where ``dst_root`` already
    has a symbolic link: copying into or over it would follow the link, which
    an earlier copy from the guest may have made, out of ``dst_root``.
    """

    def check(src_dir: str, names: list[str]) -> list[str]:
        dst_dir = os.path.join(dst_root, os.path.relpath(src_dir, src_root))
        for name in names:
            target = os.path.join(dst_dir, name)
            if os.path.islink(target):
                raise ValueError(
                    f"refusing to copy into {dst_root}: {target} is a link"
                )
        return []

    return check


def _clear_mount(mm: _bindings.minimega, path: str) -> None:
    """
    ``clear cc mount <path>``, on ``mm`` and, if that fails (a timeout closes
    ``mm``), once more on a new connection to the same socket and namespace.
    Clearing by the unique path is safe to repeat.
    """
    quoted = util.quote(path)  # one argument, whatever mount_root contains
    if mm._socket.fileno() != -1:
        try:
            _responses.raise_for_errors(mm._call(mm.clear_cc_mount, quoted))
            return
        except Exception as exc:
            log.warning("clearing the cc mount at {} failed, retrying: {}", path, exc)
    with _bindings.minimega(
        mm._path, True, False, mm._namespace, mm._socket.gettimeout()
    ) as fresh:
        _responses.raise_for_errors(fresh._call(fresh.clear_cc_mount, quoted))


def _clear_mount_after_failure(
    mm: _bindings.minimega, vm: str, path: str, settle: float, exc: BaseException
) -> None:
    """
    Clear a mount that ``cc mount`` may have made before failing
    (:func:`_clear_mount`), then check the path as the normal cleanup does.
    If the clear fails or the path is still a mount point, the failure is
    logged and a note naming the mount is added to ``exc``, which stays the
    error raised.
    """
    problem = None
    try:
        _clear_mount(mm, path)
    except Exception as clear_exc:
        problem = f"could not be cleared: {clear_exc}"
    else:
        util.sleep(settle)
        if os.path.ismount(path):
            problem = "is still mounted after clearing it"
    if problem is None:
        return
    log.error("cc mount of {} failed and the mount at {} {}", vm, path, problem)
    note = (
        f"minimega may have mounted {vm} at {path}; clear it with "
        f"'clear cc mount {path}' and unmount it if it is still mounted"
    )
    if hasattr(exc, "add_note"):  # Python 3.11+
        exc.add_note(note)


class _GuestPath:
    """A path in a mounted guest, re-checked against the mount when used."""

    def __init__(self, mount: str, guest_path: str) -> None:
        self.mount = mount
        self.local = Path(mount, guest_path)

    def resolve(self) -> Path:
        """
        Return the path with links resolved.

        Raises:
            ValueError: it resolves outside the mount (a link in the guest).
        """
        return _safe_join(self.mount, self.local.relative_to(self.mount))


def _check_destination(dst: str | Path) -> None:
    dst = str(dst)
    # Path() collapses repeated slashes and "." segments but not "..", so this
    # is the same as requiring os.path.normpath(dst) == dst.
    if not Path(dst).is_absolute() or str(Path(dst)) != dst or ".." in Path(dst).parts:
        raise ValueError(
            f"invalid host destination path '{dst}' (must be absolute and "
            "normalized, with no '..' segments)"
        )


class CC:
    """
    The command and control helpers bound to one connection;
    ``mm.miniccc`` returns one, or build it as ``CC(mm)``.

    The generated ``mm.cc_*`` methods send one raw ``cc`` command each; these
    locate clients, check the filter and wait for results.
    """

    def __init__(self, mm: _bindings.minimega) -> None:
        self._mm = mm

    def clients(self) -> list[Client]:
        """
        Return the miniccc clients registered on every host. Hosts that answer
        with an error are skipped.
        """
        mm = self._mm
        return _records(mm._call(mm.cc_clients, all_hosts=True), Client)

    def commands(self, host: str | None = None) -> list[Command]:
        """
        Return the cc commands of every host, or only of ``host``. Hosts that
        answer with an error are skipped.
        """
        mm = self._mm
        found = _records(mm._call(mm.cc_commands, all_hosts=True), Command)
        return [c for c in found if host is None or c.host == host]

    def _client_seen(self, uuid: str) -> str | None:
        """
        Return the host whose ``cc clients`` lists ``uuid`` (compared without
        case), or None.
        """
        for client in self.clients():
            if client.uuid.lower() == uuid.lower():
                return client.host
        return None

    def locate_client(
        self,
        vm: str,
        *,
        grace: float = CLIENT_GRACE,
        poll: float = POLL,
        by_uuid: bool = False,
    ) -> tuple[str, str]:
        """
        Wait until the miniccc client of VM ``vm`` registers and return its
        ``(uuid, host)``.

        ``host`` is the minimega host that owns the client. The VM is matched by
        name and the client by UUID, never by guest hostname: a guest's hostname
        can differ from its VM name (an unrenamed Windows image) or be shared. With
        ``by_uuid``, ``vm`` may also be a UUID.

        Raises:
            CCError: no VM called ``vm`` appeared within ``grace`` seconds.
            CCTimeout: the VM exists but its client did not register in time.
        """
        mm = self._mm
        start = util.monotonic()
        deadline = start + grace
        wait_log = WaitLog(LOG_INTERVAL, LOG_MAX_INTERVAL)
        uuid = None

        while True:
            # Looked up on every poll, so a VM recreated during the grace period
            # is found by its new UUID; one miss is a sample, not proof, so the
            # last UUID seen is kept when the VM is briefly not listed.
            found = VMs(mm).get(vm, summary=True)
            uuid = (found.uuid if found else None) or uuid

            candidate = uuid or (vm if by_uuid else None)

            if candidate is not None:
                host = self._client_seen(candidate)
                if host is not None:
                    return candidate, host

            if util.monotonic() >= deadline:
                if candidate is None:
                    raise CCError(f"vm {vm} does not exist in the namespace")
                raise CCTimeout(
                    f"timed out after {grace}s waiting for miniccc client on VM "
                    f"{vm} (uuid {candidate})"
                )

            if wait_log.due():
                log.warning(
                    "miniccc client for VM {} (uuid {}) not yet registered after "
                    "{:.1f}s (grace {}s); retrying",
                    vm,
                    candidate,
                    util.monotonic() - start,
                    grace,
                )

            util.sleep(poll)

    @contextlib.contextmanager
    def filtered_vm(
        self,
        vm: str,
        *,
        grace: float = CLIENT_GRACE,
    ) -> Iterator[tuple[str, str]]:
        """
        Wait for the client of ``vm`` and set the cc filter to its UUID for
        the ``with`` block, which gets its ``(uuid, host)``. The filter is
        cleared when the block exits, even when it raises.
        """
        mm = self._mm
        uuid, host = self.locate_client(vm, grace=grace)
        with mm.cc_filtered(f"uuid={uuid}"):
            yield uuid, host

    def wait_for_command(
        self,
        cmd_id: str,
        *,
        timeout: float = 0,
        poll: float = COMMAND_POLL,
        client: str | None = None,
        client_grace: float = CLIENT_GRACE,
        host: str | None = None,
        match_column: str | None = None,
        match_value: str | Collection[str] | None = None,
        appear_grace: float = SEND_GRACE,
        liveness_interval: float = LIVENESS_INTERVAL,
    ) -> None:
        """
        Wait until cc command ``cmd_id`` has at least one response.

        * ``host``: read the command only from this host, because IDs are
          per-host. The row must then appear within ``appear_grace`` seconds.
          Without ``host``, any host's row with that ID counts.
        * Once seen, a command that is missing from ``cc commands`` for longer
          than ``appear_grace`` (deleted, or its namespace cleared) ends the
          wait; a single missed listing is tolerated.
        * ``match_column`` and ``match_value``: also require that column to equal
          that value (or one of them, given a collection), so another command
          that reused the ID is not mistaken for this one.
        * ``timeout``: bounds the whole wait; 0 (the default) waits indefinitely.
          No sleep goes past it. It bounds the polling, not a single request to
          minimega, which the connection's own timeout bounds. A response seen
          on the last poll is still returned.
        * ``client``: a UUID checked every ``liveness_interval`` seconds. The wait
          fails if the client is missing from ``cc clients`` for longer than
          ``client_grace``; one missed check is tolerated.

        Raises:
            CCError: the command never appeared on ``host``, disappeared after
                appearing, or the client disappeared.
            CCTimeout: ``timeout`` expired.
        """
        start = util.monotonic()
        deadline = start + timeout
        appear_deadline = start + appear_grace
        wait_log = WaitLog(LOG_INTERVAL, LOG_MAX_INTERVAL)
        last_seen = start
        next_check = start + liveness_interval
        seen = host is None
        ever_present = False
        missing_since: float | None = None

        accepted = {match_value} if isinstance(match_value, str) else match_value

        while True:
            present = False
            for command in self.commands(host):
                if command.id != cmd_id:
                    continue
                # Same ID, different payload: not this command.
                if (
                    match_column is not None
                    and accepted is not None
                    and command.raw.get(match_column) not in accepted
                ):
                    continue
                seen = present = True
                if command.responses > 0:
                    return

            now = util.monotonic()
            elapsed = now - start

            if present:
                ever_present = True
                missing_since = None
            elif ever_present:
                if missing_since is None:
                    missing_since = now
                elif now - missing_since > appear_grace:
                    raise CCError(
                        f"cc command {cmd_id} disappeared from cc commands"
                        f"{f' on host {host}' if host else ''} for "
                        f"{now - missing_since:.1f}s before it had a response"
                    )

            if not seen and now >= appear_deadline:
                raise CCError(
                    f"cc command {cmd_id} never appeared on host {host} within "
                    f"{appear_grace}s; it was most likely created under a different "
                    "namespace"
                )

            if timeout and now >= deadline:
                raise CCTimeout(
                    f"timed out after {elapsed:.1f}s waiting for cc command "
                    f"{cmd_id} (timeout={timeout})"
                )

            if client and now >= next_check:
                next_check = now + liveness_interval
                if self._client_seen(client) is not None:
                    last_seen = now
                elif now - last_seen > client_grace:
                    raise CCError(
                        f"miniccc client {client} unreachable for "
                        f"{now - last_seen:.1f}s while waiting for cc command {cmd_id}"
                    )

            if wait_log.due():
                log.info(
                    "waiting for cc command {} on {} "
                    "(elapsed={:.1f}s, client={}, timeout={})",
                    cmd_id,
                    host,
                    elapsed,
                    client,
                    timeout,
                )

            _sleep_until(poll, deadline if timeout else None)

    def wait_for_prefix(
        self,
        prefix: str,
        num_responses: int,
        *,
        timeout: float = SEND_GRACE,
        poll: float = COMMAND_POLL,
    ) -> None:
        """
        Wait until the commands with prefix ``prefix`` have ``num_responses``
        responses in total, summed over all hosts.

        Unlike :meth:`wait_for_command` there is no single client to supervise, so
        the wait is bounded by default; ``timeout=0`` waits indefinitely. No sleep
        goes past ``timeout``; like :meth:`wait_for_command`, it bounds the
        polling, not a single request to minimega.

        Raises:
            CCTimeout: ``timeout`` expired.
        """
        start = util.monotonic()
        deadline = start + timeout
        wait_log = WaitLog(LOG_INTERVAL, LOG_MAX_INTERVAL)

        while True:
            seen = sum(c.responses for c in self.commands() if c.prefix == prefix)
            if seen >= num_responses:
                return

            now = util.monotonic()
            elapsed = now - start

            if timeout and now >= deadline:
                raise CCTimeout(
                    f"timed out after {elapsed:.1f}s waiting for {num_responses} cc "
                    f"responses with prefix '{prefix}' (timeout={timeout})"
                )

            if wait_log.due():
                log.info(
                    "waiting for cc commands with prefix '{}' "
                    "(elapsed={:.1f}s, timeout={})",
                    prefix,
                    elapsed,
                    timeout,
                )

            _sleep_until(poll, deadline if timeout else None)

    def wait_for_exitcode(
        self,
        cmd_id: str,
        client: str,
        *,
        grace: float = EXITCODE_GRACE,
        poll: float = POLL,
        host: str | None = None,
    ) -> _bindings.Response:
        """
        Wait for the exit code of command ``cmd_id`` on ``client`` and return that
        host's response; the code is its ``Response``.

        Pass ``host``: IDs are per-host, and without it another host's unrelated
        command with the same ID may answer. minimega's errors are included in the
        timeout message. Transport errors raise at once.

        Raises:
            CCTimeout: no exit code within ``grace`` seconds.
            minimega.Error: the request itself failed.
        """
        mm = self._mm
        if host is None:
            log.warning(
                "wait_for_exitcode called without a host for cmd {}; cc ids are "
                "per-host, so this may read another host's unrelated command",
                cmd_id,
            )

        deadline = util.monotonic() + grace
        wait_log = WaitLog(LOG_INTERVAL, LOG_MAX_INTERVAL)

        while True:
            resps = mm._call(mm.cc_exitcode, cmd_id, client, all_hosts=True)

            errs = [resp["Error"] for resp in resps if resp.get("Error")]

            for resp in resps:
                if host is not None and resp.get("Host") != host:
                    continue
                if not resp.get("Error") and resp.get("Response") not in (None, ""):
                    return resp

            detail = f"; last errors from minimega: {'; '.join(errs)}" if errs else ""

            if util.monotonic() >= deadline:
                raise CCTimeout(
                    f"timed out after {grace}s waiting for exit code of command "
                    f"{cmd_id} on {client}{detail}"
                )

            if wait_log.due():
                log.warning(
                    "exit code for {} (cmd {}) not yet reported by any host; "
                    "retrying{}",
                    client,
                    cmd_id,
                    detail,
                )

            util.sleep(poll)

    def read_responses(
        self,
        id_or_prefix_or_all: str,
        *,
        exitcode_grace: float = EXITCODE_GRACE,
        poll: float = POLL,
    ) -> list[CCResult]:
        """
        Return one :class:`CCResult` per client and command for ``cc responses
        <id_or_prefix_or_all>``, with the exit code from :meth:`wait_for_exitcode`.
        Commands that record no exit code (``cc recv``, ``cc send``,
        ``cc background``, as listed by ``cc commands``) are returned with
        ``exitcode`` None, without waiting for one.

        Responses from clients that are no longer registered are skipped with a
        warning: their exit codes cannot be read. They are usually left over from
        an earlier run of the namespace, because ``clear namespace`` restarts
        command IDs but leaves the response files on disk.

        For the same reason, after ``clear cc commands`` or ``clear namespace`` a
        command that reuses an ID can report files a cleared command left for the
        same client, in the text and in ``Data`` alike: minimega files responses
        only by ID and client, so they cannot be told apart here.

        A host that reports "no responses for" the command has none; other host
        errors are logged, and raised as :class:`CCError` when every host failed.
        """
        mm = self._mm
        resps = mm._call(mm.cc_responses, id_or_prefix_or_all, all_hosts=True)
        # A host without the command's responses says so; other errors are real.
        errs = {
            host: err
            for host, err in _responses.errors(resps).items()
            if not err.startswith("no responses for")
        }
        if errs and all(resp.get("Error") for resp in resps):
            raise CCError(
                f"cc responses {id_or_prefix_or_all} failed: "
                + "; ".join(f"{h}: {e}" for h, e in errs.items())
            )
        for host, err in errs.items():
            log.warning(
                "cc responses {} failed on {}: {}", id_or_prefix_or_all, host, err
            )

        results = []
        registered: set[str] | None = None
        commands: dict[tuple[str, str], Command] | None = None
        for resp in resps:
            if not resp.get("Response") and not resp.get("Data"):
                continue
            host = resp.get("Host", "")
            for (cmd_id, uuid), files in _response_outputs(resp).items():
                if registered is None:
                    registered = {c.uuid.lower() for c in self.clients()}
                if uuid.lower() not in registered:
                    log.warning(
                        "skipping the response to command {} from {} on {}: the "
                        "client is not registered (left over from an earlier run?)",
                        cmd_id,
                        uuid,
                        host,
                    )
                    continue
                if commands is None:
                    commands = {(c.host, c.id): c for c in self.commands()}
                command = commands.get((host, cmd_id))
                exitcode = None
                # miniccc records an exit code only for a foreground program.
                if command is None or (command.command and not command.background):
                    if "stderr" not in files and "stdout" not in files:
                        log.warning("no stderr or stdout in response: {!r}", files)
                    exit_resp = self.wait_for_exitcode(
                        cmd_id,
                        uuid,
                        grace=exitcode_grace,
                        poll=poll,
                        host=host,
                    )
                    exitcode = int(exit_resp["Response"])
                results.append(
                    CCResult(
                        id=cmd_id,
                        uuid=uuid,
                        host=host,
                        exitcode=exitcode,
                        stdout=files.get("stdout", ""),
                        stderr=files.get("stderr", ""),
                        all_output="\n".join(f"{k}:\n{v}" for k, v in files.items()),
                    )
                )
        return results

    def responses_dir(self, files_dir: str | Path | None = None) -> Path | None:
        """
        Return the directory miniccc writes the client's namespace's responses
        to, ``<files_dir>/<namespace>/miniccc_responses``
        (``<files_dir>/miniccc_responses`` for minimega's default namespace,
        ``minimega``), or None if it does not exist. ``files_dir`` is minimega's
        ``-filepath``; by default it is asked from minimega
        (:meth:`minimega.minimega.files_dir`).

        Raises:
            ValueError: the client is not bound to a namespace.
        """
        mm = self._mm
        namespace = getattr(mm, "_namespace", None)
        if not namespace:
            raise ValueError("no minimega namespace defined")
        if files_dir is None:
            files_dir = mm.files_dir()
        path = _responses_root(files_dir, namespace)
        if not path.is_dir():
            log.error("miniccc responses dir doesn't exist at {}", path)
            return None
        return path

    def exec_wait(
        self,
        vm: str,
        cmd: str,
        *,
        once: bool = True,
        timeout: float = 0,
        poll: float = COMMAND_POLL,
        client_grace: float = CLIENT_GRACE,
        exitcode_grace: float = EXITCODE_GRACE,
    ) -> ExecResult:
        """
        Run ``cmd`` on ``vm`` with ``cc exec`` (``cc exec once`` when ``once``),
        wait for it to finish and return its exit code and output.

        ``timeout`` bounds the whole call: finding the client, the wait for the
        response and the wait for the exit code share one deadline, and
        :class:`CCTimeout` is raised once it passes. 0 (the default) waits
        indefinitely for the response while the client stays registered (see
        :meth:`wait_for_command`); ``client_grace`` and ``exitcode_grace``
        still bound their steps. The cc filter is cleared before returning.

        After ``clear cc commands`` or ``clear namespace``, minimega reuses
        command IDs and keeps the old response files, which it files only by ID
        and client. The output can then include what a cleared command with the
        same ID left for this client; clear the namespace's response files too
        (``cc delete response all``) to avoid that.
        """
        mm = self._mm
        deadline = util.monotonic() + timeout if timeout else None

        def left(limit: float) -> float:
            """``limit``, cut to the time left before the deadline."""
            if deadline is None:
                return limit
            remaining = deadline - util.monotonic()
            if remaining <= 0:
                raise CCTimeout(
                    f"timed out after {timeout}s running {cmd!r} on {vm} "
                    f"(timeout={timeout})"
                )
            return min(limit, remaining)

        with self.filtered_vm(vm, grace=left(client_grace)) as (uuid, host):
            # Every host answers; read them all (other hosts may report errors)
            # so the command ID of the VM's host is not lost.
            created = mm._call(
                mm.cc_exec_once if once else mm.cc_exec, cmd, all_hosts=True
            )
        cmd_id = command_id_for_host(created, host)
        self._check_filter(host, cmd_id, f"uuid={uuid}", f"cc exec of {cmd!r} on {vm}")

        # The command is not matched by content: minimega re-renders it as argv,
        # so it would not compare equal.
        wait = left(float("inf")) if deadline is not None else 0
        self.wait_for_command(
            cmd_id,
            timeout=wait,
            poll=poll,
            client=uuid,
            client_grace=client_grace,
            host=host,
        )
        exit_resp = self.wait_for_exitcode(
            cmd_id, uuid, grace=left(exitcode_grace), poll=poll, host=host
        )
        result = ExecResult(id=cmd_id, cmd=cmd, exitcode=int(exit_resp["Response"]))

        # Only the VM's host has the response; the others report "no responses",
        # or have an unrelated command with the same per-host ID.
        resps = mm._call(mm.cc_responses, cmd_id, all_hosts=True)
        for resp in resps:
            if resp.get("Host") != host:
                continue
            err = resp.get("Error") or ""
            # "no responses for" is the VM's host saying the command was silent.
            if err and not err.startswith("no responses for"):
                raise CCError(
                    f"cc responses {cmd_id} failed on {host}, the host of {vm}: {err}"
                )
            if not (resp.get("Response") or resp.get("Data")):
                continue
            files = _response_outputs(resp).get((cmd_id, uuid))
            if files is None:
                log.error("UUID '{}' not in response: {!r}", uuid, resp.get("Response"))
                continue
            result.stderr = files.get("stderr", result.stderr)
            result.stdout = files.get("stdout", result.stdout)
            if "stderr" not in files and "stdout" not in files:
                log.error("no stderr or stdout in response: {!r}", resp["Response"])

        return result

    def send_wait(
        self,
        vm: str,
        src: str,
        namespace: str | None = None,
        *,
        grace: float = SEND_GRACE,
        client_grace: float = CLIENT_GRACE,
    ) -> None:
        """
        Send ``src`` (a path relative to minimega's ``-filepath``) to ``vm`` with
        ``cc send`` and wait up to ``grace`` seconds for the client to answer
        the command.

        The answer does not prove the file arrived: miniccc answers the command
        even when it could not fetch or write the file, and reports that only in
        its own log. To be sure, check the file in the guest afterwards, for
        example with :meth:`exec_wait` (miniccc writes it below
        ``<miniccc base>/files``).

        The command's ``sent`` column must match too, because the file
        identifies the command. minimega records ``src`` relative to the file
        store, with its directories (``exp/sub/tool.sh``). minimega looks ``src``
        up as given and then in the namespace's directory, so either form of the
        name is accepted. The cc filter is cleared before returning.

        ``namespace`` is the namespace the command runs in; by default the
        connection's (minimega's default namespace, ``minimega``, for a
        connection without one).

        Raises:
            ValueError: ``namespace`` differs from the connection's namespace.
        """
        mm = self._mm
        bound = getattr(mm, "_namespace", None)
        if namespace is None:
            namespace = bound or DEFAULT_NAMESPACE
        elif bound and namespace != bound:
            raise ValueError(
                f"send_wait was given namespace {namespace!r}, but the connection "
                f"runs commands in {bound!r}"
            )
        with self.filtered_vm(vm, grace=client_grace) as (uuid, host):
            # One operand, even with spaces; _sent_names() uses the raw path.
            created = mm._call(mm.cc_send, util.quote(src), all_hosts=True)
        cmd_id = command_id_for_host(created, host)
        self._check_filter(host, cmd_id, f"uuid={uuid}", f"cc send of {src} to {vm}")
        self.wait_for_command(
            cmd_id,
            timeout=grace,
            client=uuid,
            client_grace=client_grace,
            host=host,
            match_column="sent",
            match_value={f"[{name}]" for name in _sent_names(src, namespace)},
        )

    def kill_process(
        self,
        filter: str,
        process: str,
        os_type: Literal["linux", "windows"] = "linux",
    ) -> None:
        """
        Kill ``process`` on the clients matching ``filter``: ``pkill -- <process>``
        on Linux, ``taskkill -f -im <process>`` on Windows. Does not wait.
        ``process`` reaches the guest as one argument (miniccc runs no shell), and
        after ``--`` on Linux, so a pattern that starts with ``-`` is not an option.

        Raises:
            ValueError: an unknown ``os_type``, or an empty ``process``.
        """
        mm = self._mm
        if os_type not in ("linux", "windows"):
            raise ValueError(
                f"unknown os_type '{os_type}' for kill_process with filter '{filter}'"
            )
        if not process:
            raise ValueError("kill_process needs a process name")
        name = util.quote(process)
        with mm.cc_filtered(filter):
            if os_type == "linux":
                mm.cc_exec_once(f"pkill -- {name}")
            else:
                mm.cc_exec_once(f"taskkill -f -im {name}")

    def delete_file(
        self,
        filter: str,
        path: str,
        os_type: Literal["linux", "windows"] = "linux",
        glob: bool = False,
    ) -> None:
        """
        Delete ``path`` on the clients matching ``filter``. Does not wait.

        With ``glob``, ``*`` is appended unless ``path`` already ends with one,
        and the files in ``path``'s directory whose names match are deleted (on
        Linux, with ``find <dir> -maxdepth 1 -type f -name <name*> -exec rm``,
        which busybox ``find`` supports too). Without it, Linux's ``rm`` refuses a
        directory. On Windows a path that starts with ``/`` is taken to be on
        drive C.

        On Linux ``path`` reaches the guest as one argument, whatever it
        contains: miniccc runs the command without a shell, and the glob is
        passed to ``find`` rather than expanded. On Windows ``del`` runs in
        ``cmd.exe``, which reads the command line itself, so paths containing a
        character it interprets are refused. ``del`` given a directory deletes
        the files in it, so do not pass one.

        Raises:
            ValueError: an unknown ``os_type``, or a path that is empty or (on
                Windows) contains one of ``"%!&|<>^()``, or ``*`` or ``?``
                without ``glob``.
        """
        mm = self._mm
        if os_type not in ("linux", "windows"):
            raise ValueError(
                f"unknown os_type '{os_type}' for delete_file with filter '{filter}'"
            )
        if not path or "\x00" in path:
            raise ValueError(f"invalid path for delete_file: {path!r}")
        # del expands * and ? itself: without glob, delete only the path.
        if os_type == "windows" and not glob and any(char in path for char in "*?"):
            raise ValueError(f"wildcard in path for delete_file without glob: {path!r}")
        with mm.cc_filtered(filter):
            if os_type == "linux":
                if glob:
                    if not path.endswith("*"):
                        path += "*"
                    parent, name = os.path.split(path)
                    mm.cc_exec_once(
                        f"/usr/bin/find {util.quote(parent or '.')} -maxdepth 1 "
                        f"-type f -name {util.quote(name)} -exec /bin/rm -f -- {{}} +"
                    )
                else:
                    mm.cc_exec_once(f"rm -f -- {util.quote(path)}")
            else:
                # Go quotes an argument only when it has a space or tab, so
                # cmd.exe would act on these in the rest; % expands even quoted.
                if any(char in path for char in _CMD_SPECIAL):
                    raise ValueError(f"invalid path for delete_file: {path!r}")
                if path.startswith("/"):
                    path = "c:" + path
                path = path.replace("/", "\\")
                if glob and not path.endswith("*"):
                    path += "*"
                # Go quotes an argument with spaces when it builds the Windows
                # command line, which cmd /c accepts.
                mm.cc_exec_once(f"cmd /c del /q {util.quote(path)}")

    def mount_send(
        self,
        vm: str,
        src: str | Path,
        dst: str,
        *,
        mount_root: str | Path,
        grace: float = CLIENT_GRACE,
        settle: float = 1.0,
    ) -> None:
        """
        Copy local file or directory ``src`` to ``dst`` in ``vm`` through a miniccc
        mount (``cc mount``).

        The guest's file system is mounted below a temporary directory in
        ``mount_root``, which must be a directory minimega can reach (in a
        container deployment, one mounted into the minimega container too). The
        mount is cleared afterwards, and ``settle`` seconds are allowed before and
        after for miniccc to set it up and take it down.

        The mount must be visible to this process too: a minimega in a container
        mounts in its own mount namespace, which this process sees only with
        shared mount propagation. Nothing is copied when it is not.

        Raises:
            ValueError: ``src`` does not exist, or ``dst`` escapes the mount.
            CCError: the mount is not visible here, or could not be cleared.
        """
        mm = self._mm
        if not Path(src).exists():
            raise ValueError(f"{src} not found locally")

        self.locate_client(vm, grace=grace)

        with _mounted(mm, vm, mount_root, settle, dst.strip("/")) as (guest_dst,):
            vm_dst = guest_dst.resolve()
            vm_dst.parent.mkdir(parents=True, exist_ok=True)
            if Path(src).is_dir():
                shutil.copytree(src, vm_dst, dirs_exist_ok=True)
            else:
                shutil.copyfile(src, vm_dst)

    def mount_recv(
        self,
        vm: str,
        srcs: list[str] | str,
        dst: str | Path,
        *,
        mount_root: str | Path,
        grace: float = CLIENT_GRACE,
        settle: float = 1.0,
        appear_tries: int = 5,
        appear_poll: float = 0.5,
    ) -> None:
        """
        Copy files or directories ``srcs`` from ``vm`` to local path ``dst`` through
        a miniccc mount. See :meth:`mount_send` for ``mount_root`` and ``settle``.

        ``dst`` must be absolute and normalized, and not a link. Each source
        must appear in the mount within ``appear_tries`` checks,
        ``appear_poll`` seconds apart.
        Directories are merged into ``dst``, with links copied as links; an
        entry that would be written through a link already below ``dst`` raises
        ValueError instead.

        Raises:
            ValueError: ``dst`` is invalid, a source escapes the mount, a
                source was not found in the VM, or a copy would follow a link
                below ``dst``.
        """
        mm = self._mm
        _check_destination(dst)
        dst = str(dst)
        if os.path.islink(dst):
            # Copying into it would write wherever the link points.
            raise ValueError(f"refusing to copy into {dst}: it is a link")

        self.locate_client(vm, grace=grace)

        if isinstance(srcs, str):
            srcs = [srcs]

        parts = [s.strip("/") for s in srcs]
        with _mounted(mm, vm, mount_root, settle, *parts) as vm_sources:
            Path(dst).parent.mkdir(parents=True, exist_ok=True)
            for guest_src in vm_sources:
                tries = 0
                while not guest_src.local.exists():
                    tries += 1
                    if tries >= appear_tries:
                        raise ValueError(f"{srcs} not found in VM {vm}")
                    util.sleep(appear_poll)
                vm_src = guest_src.resolve()
                if vm_src.is_dir():
                    # Links inside the tree are copied as links, not followed, and
                    # nothing is written through a link already in dst.
                    shutil.copytree(
                        vm_src,
                        dst,
                        symlinks=True,
                        dirs_exist_ok=True,
                        ignore=_no_links_in_the_way(vm_src, dst),
                    )
                else:
                    target = Path(dst, vm_src.name) if Path(dst).is_dir() else Path(dst)
                    if target.is_symlink():
                        raise ValueError(
                            f"refusing to copy {srcs} over the link {target}"
                        )
                    shutil.copy2(vm_src, dst)

    def stream_recv(
        self,
        vm: str,
        src: str,
        dst: str | Path,
        *,
        files_dir: str | Path | None = None,
        grace: float = CLIENT_GRACE,
    ) -> Path:
        """
        Copy file ``src`` from ``vm`` to local path ``dst`` with ``cc recv`` and
        return the path written. If ``dst`` is a directory the file keeps its name.

        miniccc streams the file into the namespace's responses directory below
        ``files_dir`` (minimega's ``-filepath``, asked from minimega by default),
        which must be readable here. The
        response directory is removed afterwards, so a later command that reuses
        the ID is not mistaken for this one. An existing ``dst`` is replaced only
        when the whole file arrived.

        minimega restarts command IDs after ``clear cc commands`` and files
        responses only by ID and client, so responses found before the command is
        created are refused, but a late response from a cleared command with the
        same ID cannot be told apart from this one's.

        Raises:
            ValueError: ``src`` is not one absolute file path without wildcards,
                ``dst`` is invalid, the client is not bound to a namespace, old
                responses already exist for the command ID, the file was not
                received, or ``dst`` is inside the command's response directory.
        """
        mm = self._mm
        if (
            not isinstance(src, str)
            or not Path(src).is_absolute()
            or src.startswith("//")
            or not Path(src).name
            or str(Path(src)) != src
            or ".." in Path(src).parts
            or any(char in src for char in "*?[]\\\x00\r\n")
        ):
            raise ValueError(
                "stream receive requires one absolute file path without globs"
            )
        _check_destination(dst)
        dst = Path(dst)
        namespace = getattr(mm, "_namespace", None)
        if not namespace:
            raise ValueError("stream receive requires a minimega namespace")

        uuid, host = self.locate_client(vm, grace=grace)
        if files_dir is None:
            files_dir = mm.files_dir()
        resp_dir = _responses_root(files_dir, namespace)
        # Clearing commands can reset IDs without deleting older response files.
        existing_ids = {path.parent.name for path in resp_dir.glob(f"*/{uuid}")}
        quoted = '"' + src.replace('"', '\\"') + '"'
        with mm.cc_filtered(f"uuid={uuid}"):
            created = mm._call(mm.cc_recv, quoted, all_hosts=True)
        cmd_id = command_id_for_host(created, host)

        if cmd_id in existing_ids:
            raise ValueError(
                f"receive command {cmd_id} for VM {vm} has stale responses"
            )
        self._check_filter(host, cmd_id, f"uuid={uuid}", f"cc recv of {src} from {vm}")
        self.wait_for_command(cmd_id, client=uuid, client_grace=grace, host=host)
        received = _safe_join(resp_dir, cmd_id, uuid, src.removeprefix("/"))
        # miniccc writes an incomplete file with a .partial suffix.
        if not received.is_file():
            raise ValueError(f"'{src}' was not received from VM {vm} on host {host}")

        if dst.is_dir():
            dst = dst / received.name
        staging = _safe_join(resp_dir, cmd_id, uuid)
        real_staging = os.path.realpath(staging)
        real_dst = os.path.realpath(dst)
        if os.path.commonpath([real_dst, real_staging]) == real_staging:
            # The staging tree is removed below, and dst with it.
            raise ValueError(
                f"destination {dst} is inside the response directory {staging}"
            )
        dst.parent.mkdir(parents=True, exist_ok=True)
        try:
            received.replace(dst)
        except OSError as exc:
            if exc.errno != errno.EXDEV:
                raise
            with tempfile.TemporaryDirectory(dir=dst.parent) as tmp:
                staged = Path(tmp, dst.name)
                shutil.copy2(received, staged)
                staged.replace(dst)
            try:
                received.unlink()
            except OSError as exc:
                # dst is complete; only the staging copy is left behind.
                log.warning(
                    "received {} into {}, but could not remove the staging copy {}: {}",
                    src,
                    dst,
                    received,
                    exc,
                )

        shutil.rmtree(staging, ignore_errors=True)
        with contextlib.suppress(OSError):
            _safe_join(resp_dir, cmd_id).rmdir()
        return dst

    def _check_filter(self, host: str, cmd_id: str, want: str, what: str) -> None:
        """
        Raise :class:`FilterRaceError` unless command ``cmd_id`` on ``host`` was
        created with filter ``want``. minimega records the filter in effect when
        it creates a command, so this catches another connection that changed the
        namespace's filter between ``cc filter`` and the command.
        """
        mm = self._mm
        resps = [
            r for r in mm._call(mm.cc_commands, all_hosts=True) if r.get("Host") == host
        ]
        if not resps or any(r.get("Error") for r in resps):
            err = "; ".join(r.get("Error", "") for r in resps) or "no reply"
            raise CCError(
                f"could not check the cc filter of {what} (command {cmd_id} on "
                f"{host}): cc commands failed there: {err}"
            )
        found = [c for c in _records(resps, Command) if c.id == cmd_id]
        if not found:
            return  # cleared already; wait_for_command reports a missing command
        got = found[0].filter
        if got != want:
            raise FilterRaceError(
                f"{what} (command {cmd_id} on {host}) was created with cc filter "
                f"{got or '(none)'!r} instead of {want!r}: another connection "
                "changed this namespace's filter in between, so the command may "
                "have reached other clients too"
            )
