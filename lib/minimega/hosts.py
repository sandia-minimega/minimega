# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Host and mesh information from ``host``, ``mesh status`` and ``history``,
through ``mm.hosts`` (a :class:`Hosts`), for example ``mm.hosts.list()``.
"""

import builtins
import datetime
from collections.abc import Mapping
from typing import Final

from pydantic import Field, NonNegativeFloat, NonNegativeInt

from . import _bindings, responses, values


class Host(values.Record):
    """
    One host from ``host``, validated: a column that does not convert raises
    :class:`pydantic.ValidationError`. ``uptime`` is converted from Go's
    format (``"1h2m3.5s"``). ``qemu`` is the host's QEMU version, or ``""``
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
        Build a :class:`Host` from one ``host`` row answered by ``host``.

        Raises:
            pydantic.ValidationError: a column does not convert.
        """
        known = {name: row[name] for name in _COLUMNS if name in row}
        return cls(name=host, raw=dict(row), **known)


# The "host" columns that become fields; "name" comes from the response.
_COLUMNS: Final[frozenset[str]] = frozenset(Host.model_fields) - {"name", "raw"}


class Hosts:
    """
    The host helpers bound to one connection; ``mm.hosts`` returns one, or
    build it as ``Hosts(mm)``.

    The generated ``mm.host()`` returns the raw per-host responses;
    :meth:`list` returns :class:`Host` records.
    """

    def __init__(self, mm: _bindings.minimega) -> None:
        self._mm = mm

    def list(self) -> builtins.list[Host]:
        """
        Return the hosts that answer ``host``, in the order minimega answered.

        ``host`` runs on the hosts of the client's namespace. A client outside
        any namespace (minimega's default namespace) reaches only the host it
        is connected to; one in a namespace reaches every host in that
        namespace, which by default is every mesh peer except the head node.
        For the whole mesh, use a client without a namespace and combine
        ``host`` (the host it is connected to) with ``mesh send all host``
        (every other host).
        """
        mm = self._mm
        return [
            Host.from_row(row, resp.get("Host", ""))
            for resp in mm._call(mm.host)
            for row in responses.rows(resp)
        ]

    def get(self, name: str) -> Host | None:
        """Return the host called ``name`` from :meth:`list`, or None."""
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
        """Return each host's command history as a list of non-blank lines."""
        mm = self._mm
        return {
            resp.get("Host", ""): [
                line
                for line in (resp.get("Response") or "").splitlines()
                if line.strip()
            ]
            for resp in mm._call(mm.history)
        }
