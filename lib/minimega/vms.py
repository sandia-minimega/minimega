# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
VM information from ``vm info``.

:func:`vm_info` merges the answers from every host in the mesh into
:class:`VM` records. Values are the strings minimega prints; ``tags`` is parsed
from its JSON column.
"""

from collections.abc import Callable, Iterable, Mapping
from pathlib import Path
from typing import Any, Final

from loguru import logger as log
from pydantic import Field

from . import _bindings, responses, values
from .client import call


class VM(values.Record):
    """
    One VM from ``vm info``, validated: a malformed ``vm info`` row raises
    :class:`pydantic.ValidationError`. ``raw`` holds every column as a string,
    keyed by name.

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
        Build a :class:`VM` from one ``vm info`` row answered by ``host``. An
        unreadable ``tags`` column gives ``{}`` with a warning; other bad
        columns raise :class:`pydantic.ValidationError`.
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
            tags=parse_tags(row.get("tags"), name),
            android_serial=row.get("android_serial", ""),
            android_console_port=row.get("android_console_port"),
            android_adb_port=row.get("android_adb_port"),
            raw=dict(row),
            data=data,
        )


def parse_tags(raw: str | None, vm: str = "") -> dict[str, Any]:
    """
    Parse the ``tags`` column. ``""``, ``"N/A"``, a missing column and invalid
    JSON all give ``{}``; invalid JSON is also logged as a warning.
    """
    tags = values.json_object(raw)
    if tags is None:
        log.warning("Unable to parse minimega tags for VM {}: {}", vm, raw)
        return {}
    return tags


def from_responses(
    resps: Iterable[_bindings.Response], namespace: str = ""
) -> list[VM]:
    """
    Build :class:`VM` records from a ``vm info`` response list.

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


def vm_info(mm: _bindings.minimega, *, summary: bool = False) -> list[VM]:
    """
    Return every VM in the client's namespace from all hosts in the mesh.

    Errors from individual hosts are logged and skipped. With ``summary``,
    ``vm info summary`` is used, which has fewer columns.
    """
    args = ("summary",) if summary else ()
    resps = call(mm, mm.vm_info, *args, all_hosts=True)
    return from_responses(resps, getattr(mm, "_namespace", None) or "")


def vms_by_name(
    mm: _bindings.minimega,
    filters: Mapping[str, tuple[str, Any]] | None = None,
    *,
    summary: bool = False,
) -> dict[str, VM]:
    """Return :func:`vm_info` keyed by VM name, keeping VMs that match ``filters``."""
    return {vm.name: vm for vm in filter_vms(vm_info(mm, summary=summary), filters)}


def vm_uuid(mm: _bindings.minimega, name: str) -> str | None:
    """
    Return the UUID of the VM called ``name``, or None if there is none. The
    match is exact: minimega keeps the case a VM was launched with.
    """
    for vm in vm_info(mm, summary=True):
        if vm.name == name and vm.uuid:
            return vm.uuid
    return None


_RELATIONS: Final[dict[str, Callable[[Any, Any], bool]]] = {
    "=": lambda value, want: value == want,
    "!=": lambda value, want: value != want,
    "~": lambda value, want: want in value,
    "!~": lambda value, want: want not in value,
}


def matches(
    row: Mapping[str, Any], filters: Mapping[str, tuple[str, Any]] | None
) -> bool:
    """
    Return True if ``row`` satisfies every filter.

    ``filters`` maps a column to ``(relation, value)``. The relations are
    ``=``, ``!=``, ``~`` (``value`` is contained in the column) and ``!~``.
    This is FIREWHEEL's ``minimegaAPI.check_host_filter``.

    Raises:
        ValueError: an unsupported relation.
        KeyError: a column ``row`` does not have.
    """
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


def filter_vms(
    vms: Iterable[VM], filters: Mapping[str, tuple[str, Any]] | None = None
) -> list[VM]:
    """
    Return the VMs whose ``vm info`` columns (:attr:`VM.raw`) match ``filters``; see
    :func:`matches`.
    """
    return [vm for vm in vms if matches(vm.raw, filters)]


def virtio_serial_path(base_dir: str | Path, vm_id: str | int, port: int = 0) -> Path:
    """
    Return the host socket path of a VM's ``virtio-serial<port>`` port.

    minimega keeps each VM's runtime files in ``<base_dir>/<vm id>``, where
    ``base_dir`` is minimega's ``-base`` and ``vm id`` is the numeric
    :attr:`VM.id`. When ``vm config virtio-ports`` is a number, the ports are
    named ``virtio-serial0`` and up; QEMU guest agent images usually use port
    0. The socket exists only on the host running the VM (:attr:`VM.host`).
    """
    return Path(base_dir) / str(vm_id) / f"virtio-serial{int(port)}"
