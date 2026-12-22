# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Host and mesh information from ``host``, ``mesh status`` and ``history``, and commands
run on the hosts, through [`mm.hosts`][minimega.minimega.hosts] (a
[`Hosts`][minimega.hosts.Hosts]), for example
[`mm.hosts.list()`][minimega.hosts.Hosts.list] or
[`mm.hosts.mesh_run("all", "uptime")`][minimega.hosts.Hosts.mesh_run].

The commands run with minimega's privileges. Never pass untrusted input
without validating it first, for example with
[`minimega.cc.validate_token`][minimega.cc.validate_token].
"""

import builtins
import datetime
from collections.abc import Mapping, Sequence
from pathlib import Path
from typing import Final, Literal

from loguru import logger as log
from pydantic import Field, NonNegativeFloat, NonNegativeInt

from . import _bindings, responses, util, values
from .cc import validate_token


class Host(values.Record):
    """
    One host from ``host``, validated: a column that does not convert raises
    [`pydantic.ValidationError`][pydantic_core.ValidationError]. ``uptime`` is converted
    from Go's format (``"1h2m3.5s"``). ``qemu`` is the host's QEMU version, or ``""``
    from a minimega that does not report it. ``raw`` holds every column as a
    string.

    Columns a minimega does not report keep their defaults, so records from
    older releases still validate.
    """

    name: str
    cpus: NonNegativeInt = 0
    cpucommit: NonNegativeInt = 0
    memused: NonNegativeInt = 0
    memtotal: NonNegativeInt = 0
    memcommit: NonNegativeInt = 0
    netcommit: NonNegativeInt = 0
    vms: NonNegativeInt = 0
    vmlimit: int = 0
    androidvms: NonNegativeInt = 0
    load: values.Floats = Field(default_factory=list)
    rx: NonNegativeFloat = 0.0
    tx: NonNegativeFloat = 0.0
    uptime: values.GoDuration = datetime.timedelta()
    qemu: str = ""
    raw: dict[str, str] = Field(default_factory=dict)

    @property
    def cpu_commit_ratio(self) -> float:
        """
        Committed vCPUs per host CPU, for example to throttle VM launches:
        ``mm.hosts.get(name).cpu_commit_ratio``. Infinite when ``cpus`` is 0.
        """
        return self.cpucommit / self.cpus if self.cpus else float("inf")

    @classmethod
    def from_row(cls, row: Mapping[str, str], host: str) -> "Host":
        """
        Build a [`Host`][minimega.hosts.Host] from one ``host`` row answered by
        ``host``.

        Raises:
            pydantic.ValidationError: a column does not convert.
        """
        known = {name: row[name] for name in _COLUMNS if name in row}
        return cls(name=host, raw=dict(row), **known)


# The "host" columns that become fields; "name" comes from the response.
_COLUMNS: Final[frozenset[str]] = frozenset(Host.model_fields) - {"name", "raw"}


class Hosts:
    """
    The host helpers bound to one connection; [`mm.hosts`][minimega.minimega.hosts]
    returns one, or build it as ``Hosts(mm)``.

    The generated ``mm.host()`` returns the raw per-host responses;
    [`list`][minimega.hosts.Hosts.list] returns [`Host`][minimega.hosts.Host] records.
    """

    def __init__(self, mm: _bindings.minimega) -> None:
        self._mm = mm

    def list(self) -> builtins.list[Host]:
        """
        Return the hosts that answer ``host``, in the order minimega answered.

        ``host`` runs on the hosts of the connection's namespace. minimega's
        default namespace, ``minimega``, holds only the host the connection
        reaches; any other namespace holds every host added to it, by default
        every mesh peer except the head node. A connection without a namespace
        uses minimega's active namespace, which is ``minimega`` only until
        someone switches it with ``namespace <name>``. For the whole mesh,
        combine this host's answer, read in the default namespace
        (``with mm.namespace("minimega") as local: local.hosts.list()``), with
        ``mesh send all host`` (every other host).
        """
        mm = self._mm
        return [
            Host.from_row(row, resp.get("Host", ""))
            for resp in mm._call(mm.host)
            for row in responses.rows(resp)
        ]

    def get(self, name: str) -> Host | None:
        """
        Return the host called ``name`` from [`list`][minimega.hosts.Hosts.list], or
        None.
        """
        for h in self.list():
            if h.name == name:
                return h
        return None

    def mesh_size(self) -> int:
        """Return the number of hosts in the mesh, including this one."""
        mm = self._mm
        row = responses.first_row(mm._call(mm.mesh_status))
        if "size" not in row:
            raise _bindings.Error("mesh status returned no size")
        return int(row["size"])

    def command_history(self) -> dict[str, builtins.list[str]]:
        """
        Return the connected host's command history as a list of non-blank
        lines, keyed by that host's name (``history`` runs on it alone).
        """
        mm = self._mm
        return {
            resp.get("Host", ""): [
                line
                for line in (resp.get("Response") or "").splitlines()
                if line.strip()
            ]
            for resp in mm._call(mm.history)
        }

    def mesh_run(
        self,
        hosts: str | Sequence[str],
        command: str,
        *,
        kind: Literal["shell", "background", "tap"] = "shell",
    ) -> builtins.list[_bindings.Response]:
        """
        Run ``command`` with minimega's ``shell``, ``background`` or ``tap``
        on ``hosts`` (``"all"``, a comma-separated list, or a sequence of
        names), in the client's namespace. With ``tap``, ``command`` is the
        rest of a minimega ``tap`` command, for example ``create 100 bridge
        mega_bridge name mgmt0`` or ``delete mgmt0``.

        minimega cannot ``mesh send`` to itself, so the host minimega runs on
        (the ``Host`` of its own answers, not this process's host name, which
        differs in a container) runs the command locally when it is listed
        by its exact name, and the other hosts get it with ``mesh send``; the
        responses are combined. ``"all"`` means every other mesh host, as in
        ``mesh send all``. Use
        [`minimega.minimega.namespace`][minimega.minimega.namespace] to pick the
        namespace.

        Both groups always run: one host's error does not keep the command
        from the others. Their errors are then handled as the client handles
        errors: raised together (listing every failed host) with
        ``raise_errors``, or returned as rows otherwise. Transport failures
        raise at once.

        Raises:
            ValueError: ``kind`` is not shell, background or tap, or a host
                name is not a single token.
            minimega.Error: a host returned an error (with ``raise_errors``).
        """
        mm = self._mm
        if kind not in _KINDS:
            raise ValueError(f"kind must be one of {_KINDS}, not {kind!r}")
        names = hosts.split(",") if isinstance(hosts, str) else builtins.list(hosts)
        for name in names:
            validate_token(name)
        local = {resp["Host"] for resp in mm._call(mm.mesh_status)}
        remote = [n for n in names if n not in local]
        result: builtins.list[_bindings.Response] = []
        if len(remote) < len(names):
            if kind == "tap":
                # The generated tap methods take typed arguments; this is the
                # same command as the one sent to the other hosts.
                result += mm._call(mm._run, "tap", command, all_hosts=True)
            else:
                run_local = mm.shell if kind == "shell" else mm.background
                result += mm._call(run_local, command, all_hosts=True)
        if remote:
            result += mm._call(
                mm.mesh_send, ",".join(remote), f"{kind} {command}", all_hosts=True
            )
        if mm._raising():
            responses.raise_for_errors(result)
        return result

    def kill(self, pattern: str) -> bool:
        """
        Run ``pkill -f <pattern>`` on every host in the namespace (``ns run``).

        Returns True if pkill killed something on every host that answered,
        and False if it found no process (exit status 1) on at least one host
        and no host failed otherwise. ``pattern`` reaches pkill as one
        argument after ``--``, so a pattern such as ``--uid=1000`` is a
        pattern, not an option.

        Raises:
            minimega.Error: a host failed in another way; the message lists
                every such host.
        """
        mm = self._mm
        resps = mm._call(
            mm.ns_run,
            f"shell /usr/bin/pkill -f -- {util.quote(pattern)}",
            all_hosts=True,
        )
        errs = responses.errors(resps)
        failed = {h: e for h, e in errs.items() if "status 1" not in e.lower()}
        if failed:
            raise _bindings.Error("; ".join(f"{h}: {e}" for h, e in failed.items()))
        if errs:
            log.debug("pkill -f {} matched no processes on {}", pattern, sorted(errs))
            return False
        return True

    def set_group_perms(
        self, path: str | Path, *, base_dir: str | Path | None = None
    ) -> bool:
        """
        Run ``chmod g=u -R`` on ``path`` with minimega's ``shell`` command, so
        files minimega creates are usable by its group.

        The command runs inside minimega, so a relative ``path`` is taken
        relative to minimega's ``-base``: ``base_dir`` if given, otherwise
        asked from minimega
        ([`minimega.minimega.base_dir`][minimega.minimega.base_dir]). Returns False if
        any host reported an error.
        """
        mm = self._mm
        target = Path(path)
        if not target.is_absolute():
            base = base_dir if base_dir is not None else mm.base_dir()
            target = Path(base) / target
        log.debug("setting group permissions on {}", target)
        resps = mm._call(
            mm.shell, f"chmod g=u -R -- {util.quote(str(target))}", all_hosts=True
        )
        if any(resp.get("Error") for resp in resps):
            log.error("setting group permissions on {} failed", target)
            return False
        return True


_KINDS: Final[tuple[str, ...]] = ("shell", "background", "tap")
