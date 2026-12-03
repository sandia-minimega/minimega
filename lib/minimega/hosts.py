# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""Host and mesh information from ``host``, ``mesh status`` and ``history``."""

import datetime
import platform
from collections.abc import Mapping
from typing import Final

from pydantic import Field, NonNegativeFloat, NonNegativeInt

from . import _bindings, responses, values
from .client import call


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
        """Committed vCPUs per host CPU."""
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


def hosts(mm: _bindings.minimega) -> list[Host]:
    """
    Return the hosts that answer ``host``, in the order minimega answered.

    ``host`` runs on the hosts of the client's namespace. A client outside
    any namespace (minimega's default namespace) reaches only the host it is
    connected to; one in a namespace reaches every host in that namespace,
    which by default is every mesh peer except the head node. For the whole
    mesh, use a client without a namespace and ``mesh send all host``.
    """
    return [
        Host.from_row(row, resp.get("Host", ""))
        for resp in call(mm, mm.host)
        for row in responses.rows(resp)
    ]


def host(mm: _bindings.minimega, name: str) -> Host | None:
    """Return the host called ``name`` from :func:`hosts`, or None."""
    for h in hosts(mm):
        if h.name == name:
            return h
    return None


def cpu_commit_ratio(mm: _bindings.minimega, name: str | None = None) -> float:
    """
    Return committed vCPUs per CPU on host ``name`` (default: this host,
    :func:`platform.node`). Callers use it to throttle VM launches. The host
    must answer :func:`hosts`, so it must be in the client's namespace.

    Raises:
        LookupError: the host did not answer.
    """
    name = name or platform.node()
    found = host(mm, name)
    if found is None:
        raise LookupError(f"Host {name} not found")
    return found.cpu_commit_ratio


def mesh_size(mm: _bindings.minimega) -> int:
    """Return the number of hosts in the mesh, including this one."""
    row = responses.first_row(call(mm, mm.mesh_status))
    if "size" not in row:
        raise _bindings.Error("mesh status returned no size")
    return int(row["size"])


def history(mm: _bindings.minimega) -> dict[str, list[str]]:
    """Return each host's command history as a list of non-blank lines."""
    return {
        resp.get("Host", ""): [
            line for line in (resp.get("Response") or "").splitlines() if line.strip()
        ]
        for resp in call(mm, mm.history)
    }
