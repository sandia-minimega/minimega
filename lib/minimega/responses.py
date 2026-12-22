# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Helpers for minimega responses.

Every command returns a list with one response per host. Each response is a
dict with these keys:

* ``Host``: the host that answered.
* ``Response``: free-form text.
* ``Header`` and ``Tabular``: column names and rows of table output. minimega
  sends ``None`` rather than an empty list when a host has no table.
* ``Error``: an error message, or ``""``.
* ``Data``: structured data, for example the new command ID from ``cc exec``.

Read columns by name with [`rows`][minimega.responses.rows] rather than by position:
minimega has added and reordered columns between releases.
"""

from collections.abc import Iterable, Mapping
from typing import TYPE_CHECKING, Any, TypeAlias

from ._bindings import Error, Response

if TYPE_CHECKING:
    from ._bindings import minimega

#: A response as the helpers accept it: the bindings' [`Response`][minimega.Response],
#: or any mapping with the same keys (for example one built in a test).
AnyResponse: TypeAlias = Response | Mapping[str, Any]


def rows(resp: AnyResponse) -> list[dict[str, str]]:
    """
    Return one host's table as a list of dicts keyed by column name.

    A missing or empty ``Header`` or ``Tabular`` gives no rows. A row shorter
    than the header gets ``""`` for the missing cells, and cells beyond the
    header are ignored.
    """
    header = resp.get("Header") or []
    if not header:
        return []
    return [
        {name: (row[i] if i < len(row) else "") for i, name in enumerate(header)}
        for row in resp.get("Tabular") or []
    ]


def all_rows(
    resps: Iterable[AnyResponse], *, with_host: str | None = None
) -> list[dict[str, str]]:
    """
    Return the rows of every host's table in order.

    If ``with_host`` is set, each row also gets that key with the host name,
    unless the table already has such a column.
    """
    result: list[dict[str, str]] = []
    for resp in resps:
        for row in rows(resp):
            if with_host is not None:
                row.setdefault(with_host, resp.get("Host", ""))
            result.append(row)
    return result


def by_host(resps: Iterable[AnyResponse]) -> dict[str, list[dict[str, str]]]:
    """
    Return each host's rows keyed by host name. Hosts without table rows are
    left out. Use it when the answer depends on which host gave it, such as
    ``host`` or ``vm info``; use [`all_rows`][minimega.responses.all_rows] when it does
    not.
    """
    result: dict[str, list[dict[str, str]]] = {}
    for resp in resps:
        host_rows = rows(resp)
        if host_rows:
            result[resp.get("Host", "")] = host_rows
    return result


def first_row(resps: Iterable[AnyResponse]) -> dict[str, str]:
    """
    Return the first table row of the first host that has one, or ``{}`` if no
    host has a row. Use it for commands that answer with a single row, such
    as ``mesh status`` or ``disk info``.
    """
    for resp in resps:
        host_rows = rows(resp)
        if host_rows:
            return host_rows[0]
    return {}


def read_all(mm: "minimega", resps: list[Response]) -> list[Response]:
    """
    Return ``resps`` followed by every message still streaming from the last
    command on ``mm`` (see
    [`minimega.minimega.streamResponses`][minimega.minimega.streamResponses]), as one
    flat list of per-host responses.

    Commands that run on every host in a namespace (``vm info``, ``cc
    commands`` and so on) answer in one message, but others, such as ``read``,
    send several. Unread messages make the connection's next command fail.
    """
    result = list(resps)
    while getattr(mm, "moreResponses", False):
        for more in mm.streamResponses():
            result.extend(more)
    return result


def column(header: list[str] | None, name: str) -> int | None:
    """Return the index of column ``name`` in ``header``, or None if it is absent."""
    try:
        return list(header or []).index(name)
    except ValueError:
        return None


def errors(resps: Iterable[AnyResponse]) -> dict[str, str]:
    """Return the non-empty ``Error`` of each host, keyed by host name."""
    return {resp.get("Host", ""): resp["Error"] for resp in resps if resp.get("Error")}


def raise_for_errors(resps: list[Response]) -> list[Response]:
    """
    Raise [`minimega.Error`][minimega.Error] if any host returned an error, otherwise
    return ``resps``. The message lists each failing host.
    """
    errs = errors(resps)
    if errs:
        raise Error(
            "; ".join(f"{host}: {err}" if host else err for host, err in errs.items())
        )
    return resps


def responses_text(resps: Iterable[AnyResponse]) -> dict[str, str]:
    """Return each host's ``Response`` text, keyed by host name."""
    return {resp.get("Host", ""): resp.get("Response") or "" for resp in resps}


class CommandIdError(Error, RuntimeError):
    """A command response did not carry the expected command ID."""


def command_ids(resps: Iterable[AnyResponse]) -> dict[str, str]:
    """
    Map each host to the ID it gave the command just created.

    ``cc`` commands are broadcast and every host numbers the command from its
    own counter, so there is no namespace-wide ID. The IDs come from the
    creating call's ``Data`` field, converted to strings to match ``cc
    commands`` output.

    Raises [`CommandIdError`][minimega.responses.CommandIdError] if no host returned an
    ID.
    """
    resps = list(resps)
    ids = {
        resp["Host"]: str(resp["Data"])
        for resp in resps
        if resp.get("Data") is not None and resp.get("Host")
    }
    if not ids:
        raise CommandIdError(f"no command id in cc response: {resps!r}")
    return ids


def command_id_for_host(resps: Iterable[AnyResponse], host: str) -> str:
    """
    Return the ID that ``host`` gave the command just created.

    Raises [`CommandIdError`][minimega.responses.CommandIdError] if that host did not
    create the command, which means it went somewhere else (for example another
    namespace).
    """
    ids = command_ids(resps)
    try:
        return ids[host]
    except KeyError:
        raise CommandIdError(
            f"host {host} owns the target client but never created its own copy "
            f"of the command; only {sorted(ids)} did"
        ) from None
