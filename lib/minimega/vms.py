# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
VM information from ``vm info``.

Two classes: [`VM`][minimega.vms.VM] is one VM's record, and [`VMs`][minimega.vms.VMs],
reached as [`mm.vms`][minimega.minimega.vms], fetches them for a connection:
[`mm.vms.list()`][minimega.vms.VMs.list] merges the answers from the hosts of the
client's namespace, and [`mm.vms.get(name)`][minimega.vms.VMs.get] finds one. Values are
the strings minimega prints; ``tags`` is parsed from its JSON column.
"""

import builtins
from collections.abc import Callable, Iterable, Mapping
from pathlib import Path
from typing import Any, Final

from loguru import logger as log
from pydantic import Field

from . import _bindings, responses, values


class VM(values.Record):
    """
    One VM from ``vm info``, validated: a malformed ``vm info`` row raises
    [`pydantic.ValidationError`][pydantic_core.ValidationError]. ``raw`` holds every
    column as a string, keyed by name.

    ``id`` and ``pid`` stay strings, as minimega prints them, because they are
    passed back to minimega and joined into paths. ``vnc_port`` and the
    Android ports are None when the column is empty or missing.
    """

    name: str
    uuid: str = ""
    id: str = Field(default="", pattern=r"^\d*$")
    host: str = ""
    namespace: str = ""
    state: str = ""
    type: str = ""
    pid: str = Field(default="", pattern=r"^\d*$")
    vnc_port: values.Optional[int] = None
    tags: dict[str, Any] = Field(default_factory=dict)
    android_serial: str = ""
    android_console_port: values.Optional[int] = None
    android_adb_port: values.Optional[int] = None
    raw: dict[str, str] = Field(default_factory=dict)
    data: dict[str, Any] | None = None

    @classmethod
    def from_row(
        cls,
        row: Mapping[str, str],
        host: str = "",
        namespace: str = "",
        data: dict[str, Any] | None = None,
    ) -> "VM":
        """
        Build a [`VM`][minimega.vms.VM] from one ``vm info`` row answered by ``host``.
        An unreadable ``tags`` column gives ``{}`` with a warning; other bad columns
        raise [`pydantic.ValidationError`][pydantic_core.ValidationError].
        """
        name = row.get("name", "")
        return cls(
            name=name,
            uuid=row.get("uuid", ""),
            id=row.get("id", ""),
            host=host,
            namespace=namespace,
            state=row.get("state", ""),
            type=row.get("type", ""),
            pid=row.get("pid", ""),
            vnc_port=row.get("vnc_port"),
            tags=_parse_tags(row.get("tags"), name),
            android_serial=row.get("android_serial", ""),
            android_console_port=row.get("android_console_port"),
            android_adb_port=row.get("android_adb_port"),
            raw=dict(row),
            data=data,
        )

    def virtio_serial_path(self, base_dir: str | Path, port: int = 0) -> Path:
        """
        Return the host socket path of this VM's ``virtio-serial<port>`` port.

        minimega keeps each VM's runtime files in ``<base_dir>/<id>``, where
        ``base_dir`` is minimega's ``-base`` (see
        [`minimega.minimega.base_dir`][minimega.minimega.base_dir]). When ``vm config
        virtio-ports`` is a number, the ports are named ``virtio-serial0`` and up; QEMU
        guest agent images usually use port 0. The socket exists only on the host
        running the VM (``host``).

        Raises:
            ValueError: the record has no ``id`` (``"0"`` is a valid one).
        """
        if not self.id:
            raise ValueError(f"VM {self.name!r} has no id, so no socket path")
        return Path(base_dir) / self.id / f"virtio-serial{int(port)}"


def _parse_tags(raw: str | None, vm: str = "") -> dict[str, Any]:
    """
    Parse the ``tags`` column. ``""``, ``"N/A"``, a missing column and invalid
    JSON all give ``{}``; invalid JSON is also logged as a warning.
    """
    tags = values.json_object(raw)
    if tags is None:
        log.warning("Unable to parse minimega tags for VM {}: {}", vm, raw)
        return {}
    return tags


def _from_responses(
    resps: Iterable[_bindings.Response], namespace: str = ""
) -> list[VM]:
    """
    Build [`VM`][minimega.vms.VM] records from a ``vm info`` response list.

    Hosts that answered with an error are skipped. ``namespace`` is used when a
    VM's ``Data`` entry does not name one.
    """
    vms = []
    for resp in resps:
        if resp.get("Error"):
            log.warning(
                "skipping vm info error from {}: {}", resp.get("Host"), resp["Error"]
            )
            continue
        data: dict[str, dict[str, Any]] = {}
        for entry in resp.get("Data") or []:
            if isinstance(entry, dict) and "Name" in entry:
                data[entry["Name"]] = entry
        for row in responses.rows(resp):
            entry = data.get(row.get("name", ""))
            ns = (entry or {}).get("Namespace") or namespace
            vms.append(VM.from_row(row, resp.get("Host", ""), ns, entry))
    return vms


_RELATIONS: Final[dict[str, Callable[[Any, Any], bool]]] = {
    "=": lambda value, want: value == want,
    "!=": lambda value, want: value != want,
    "~": lambda value, want: want in value,
    "!~": lambda value, want: want not in value,
}


def _matches(
    row: Mapping[str, Any], filters: Mapping[str, tuple[str, Any]] | None
) -> bool:
    """
    Whether ``row`` satisfies every filter (see [`VMs.list`][minimega.vms.VMs.list]).

    Raises:
        ValueError: an unsupported relation.
        KeyError: a column ``row`` does not have.
    """
    missing = [key for key in filters or {} if key not in row]
    if missing:  # whatever the other filters say, as documented
        raise KeyError(missing[0])
    for key, (relation, want) in (filters or {}).items():
        try:
            check = _RELATIONS[relation]
        except KeyError:
            raise ValueError(
                f"unsupported filter relation {relation!r} for {key!r}"
            ) from None
        if not check(row[key], want):
            return False
    return True


class VMs:
    """
    The VMs of one connection's namespace; [`mm.vms`][minimega.minimega.vms] returns
    one, or build it as ``VMs(mm)``. [`list`][minimega.vms.VMs.list] and
    [`get`][minimega.vms.VMs.get] return [`VM`][minimega.vms.VM] records merged from the
    namespace's hosts, where the generated ``mm.vm_info()`` returns minimega's raw
    per-host responses.
    """

    def __init__(self, mm: _bindings.minimega) -> None:
        self._mm = mm

    def list(
        self,
        filters: Mapping[str, tuple[str, Any]] | None = None,
        *,
        summary: bool = False,
    ) -> builtins.list[VM]:
        """
        Return the VMs of the client's namespace, from the hosts that
        namespace covers (``vm info`` runs on each of them), keeping those
        that match ``filters``.

        ``filters`` maps a ``vm info`` column to ``(relation, value)``, and a
        VM is kept when every column matches. The relations are ``=``,
        ``!=``, ``~`` (the column contains ``value``) and ``!~``. For example,
        ``{"state": ("=", "RUNNING"), "tags": ("~", '"web"')}``. Columns are
        compared as the strings minimega prints (``VM.raw``); for
        anything else, filter the records yourself.

        Errors from individual hosts are logged and skipped. With ``summary``,
        ``vm info summary`` is used, which is faster and has fewer columns.

        Raises:
            ValueError: an unsupported relation, checked before minimega is
                asked.
            KeyError: a filter names a column no host reported. VMs on a
                host that lacks a column another host reports are left out,
                with a warning.
        """
        for key, (relation, _want) in (filters or {}).items():
            if relation not in _RELATIONS:
                raise ValueError(
                    f"unsupported filter relation {relation!r} for {key!r}"
                )
        mm = self._mm
        args = ("summary",) if summary else ()
        resps = mm._call(mm.vm_info, *args, all_hosts=True)
        # Columns are checked against the headers too, so a filter on a column
        # minimega does not report raises even when there are no VMs.
        headers = [
            set(resp.get("Header") or ())
            for resp in resps
            if not resp.get("Error") and resp.get("Header")
        ]
        for key in filters or {}:
            if headers and not any(key in header for header in headers):
                raise KeyError(key)
        found = _from_responses(resps, getattr(mm, "_namespace", None) or "")
        # A host that does not report a filter's column (an older minimega in
        # a mixed mesh) cannot evaluate it: its VMs are left out, with a
        # warning, rather than failing the whole listing.
        wanted = set(filters or {})
        usable = []
        for vm in found:
            missing = wanted - vm.raw.keys()
            if missing:
                log.warning(
                    "leaving out VM {} on {}: it does not report {}",
                    vm.name,
                    vm.host,
                    sorted(missing),
                )
                continue
            usable.append(vm)
        return [vm for vm in usable if _matches(vm.raw, filters)]

    def get(self, name: str, *, summary: bool = False) -> VM | None:
        """
        Return the VM called ``name``, or None. The match is exact: minimega
        keeps the case a VM was launched with. With ``summary``, the record
        comes from ``vm info summary`` (see [`list`][minimega.vms.VMs.list]).
        """
        for vm in self.list(summary=summary):
            if vm.name == name:
                return vm
        return None
