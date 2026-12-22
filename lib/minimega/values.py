# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Converting the cells of minimega tables.

minimega prints every cell as a string, using Go's formatting:

* numbers: ``"4"``, ``"12.5"``
* booleans: ``"true"``, ``"false"``
* lists: ``"[10.0.0.1 fe80::1]"`` (``%v`` of a slice; the elements are joined
  with spaces, so an element that contains a space cannot be recovered)
* durations: ``"1h2m3.5s"``, ``"350ms"``
* JSON objects, such as the ``tags`` column of ``vm info``
* ``""`` or ``"N/A"`` when there is no value

The functions here convert one cell. A cell that cannot be converted gives a
default rather than raising; [`go_duration`][minimega.values.go_duration] is the
exception. Nothing here logs.

The annotated types at the end (``GoList``, ``IPList``, ...) do the same
conversions for pydantic models, such as [`minimega.vms.VM`][minimega.vms.VM], but raise
on a cell that does not convert: the records fail on a malformed response instead of
carrying a made-up value.
"""

import datetime
import json
import re
from typing import Annotated, Any, Final, TypeAlias, TypeVar

from pydantic import (
    AfterValidator,
    BaseModel,
    BeforeValidator,
    ConfigDict,
    IPvAnyAddress,
)

EMPTY: Final[tuple[str, ...]] = ("", "N/A")


def is_empty(value: str | None) -> bool:
    """Return True for a missing cell, ``""`` or ``"N/A"``."""
    return value is None or value.strip() in EMPTY


def to_int(value: str | None, default: int = 0) -> int:
    """Convert ``"42"`` to 42; anything else gives ``default``."""
    try:
        return int(value)  # type: ignore[arg-type]
    except (TypeError, ValueError):
        return default


def to_float(value: str | None, default: float = 0.0) -> float:
    """Convert ``"12.5"`` to 12.5; anything else gives ``default``."""
    try:
        return float(value)  # type: ignore[arg-type]
    except (TypeError, ValueError):
        return default


def to_bool(value: str | None, default: bool = False) -> bool:
    """Convert ``"true"`` or ``"false"`` (any case); anything else gives ``default``."""
    text = (value or "").strip().lower()
    if text == "true":
        return True
    if text == "false":
        return False
    return default


def floats(value: str | None) -> list[float]:
    """
    Convert space-separated numbers, such as the ``load`` column
    (``"0.10 0.20 0.30"``). Returns ``[]`` if any part is not a number.
    """
    try:
        return [float(part) for part in (value or "").split()]
    except ValueError:
        return []


def go_list(value: str | None) -> list[str]:
    """
    Convert a Go slice printed with ``%v``, such as ``"[10.0.0.1 fe80::1]"``,
    to a list of strings. ``"[]"``, ``""`` and ``"N/A"`` give ``[]``. A value
    without brackets is treated as a one-element list.
    """
    if is_empty(value):
        return []
    text = value.strip()  # type: ignore[union-attr]
    if text.startswith("[") and text.endswith("]"):
        return text[1:-1].split()
    return [text]


def json_object(value: str | None) -> dict[str, Any] | None:
    """
    Convert a JSON object cell, such as ``vm info``'s ``tags``. An empty cell
    gives ``{}``; invalid JSON, or JSON that is not an object, gives None so the
    caller can report it.
    """
    if is_empty(value):
        return {}
    try:
        parsed = json.loads(value)  # type: ignore[arg-type]
    except json.JSONDecodeError:
        return None
    return parsed if isinstance(parsed, dict) else None


_DURATION: Final[re.Pattern[str]] = re.compile(r"(\d+(?:\.\d+)?)(h|ms|m|s|us|µs|ns)")
_UNITS: Final[dict[str, float]] = {
    "h": 3600,
    "m": 60,
    "s": 1,
    "ms": 1e-3,
    "us": 1e-6,
    "µs": 1e-6,
    "ns": 1e-9,
}


def go_duration(value: str) -> datetime.timedelta:
    """
    Convert a Go duration such as ``"1h2m3.5s"``, ``"350ms"`` or ``"-1.5s"``,
    the format of ``uptime`` columns.

    Raises:
        ValueError: ``value`` is not a Go duration.
    """
    text = value.strip()
    sign = -1 if text.startswith("-") else 1
    text = text.removeprefix("-") if sign < 0 else text.removeprefix("+")
    if text in ("0", "0s"):
        return datetime.timedelta()
    parts = _DURATION.findall(text)
    if not parts or "".join(n + u for n, u in parts) != text:
        raise ValueError(f"invalid duration {value!r}")
    seconds = sum(float(n) * _UNITS[u] for n, u in parts)
    return datetime.timedelta(seconds=sign * seconds)


# --- pydantic types ---------------------------------------------------------


class Record(BaseModel):
    """
    Base class of the records built from minimega tables. Cells are validated
    in pydantic's lax mode, so ``"4"`` is accepted for an ``int`` field and
    ``"true"`` for a ``bool``, but ``"four"`` raises
    [`pydantic.ValidationError`][pydantic_core.ValidationError]. Fields assigned later
    are validated too.
    """

    model_config = ConfigDict(validate_assignment=True, extra="forbid")


def _empty_none(value: Any) -> Any:
    return None if isinstance(value, str) and is_empty(value) else value


def _go_list(value: Any) -> Any:
    return go_list(value) if isinstance(value, str) or value is None else value


def _floats(value: Any) -> Any:
    if isinstance(value, str):
        return value.split()
    return value


def _json(value: Any) -> Any:
    if not isinstance(value, str) and value is not None:
        return value
    parsed = json_object(value)
    if parsed is None:
        raise ValueError(f"not a JSON object: {value!r}")
    return parsed


def _duration(value: Any) -> Any:
    return go_duration(value) if isinstance(value, str) else value


_MAC: Final[re.Pattern[str]] = re.compile(r"[0-9a-f]{2}(?::[0-9a-f]{2})*")


def mac_address(value: str) -> str:
    """
    Return ``value`` in lower case if it is a MAC address as Go prints one:
    6, 8 or 20 colon-separated hex bytes.

    Raises:
        ValueError: ``value`` is not such an address.
    """
    text = value.strip().lower()
    if not _MAC.fullmatch(text) or (len(text) + 1) // 3 not in (6, 8, 20):
        raise ValueError(f"invalid MAC address {value!r}")
    return text


T = TypeVar("T")

#: An optional cell: ``""`` and ``"N/A"`` become None, e.g. ``Optional[int]``.
Optional: TypeAlias = Annotated[T | None, BeforeValidator(_empty_none)]
#: A Go slice printed with ``%v`` (see [`go_list`][minimega.values.go_list]).
GoList: TypeAlias = Annotated[list[T], BeforeValidator(_go_list)]
#: Space-separated numbers (see [`floats`][minimega.values.floats]).
Floats: TypeAlias = Annotated[list[float], BeforeValidator(_floats)]
#: A JSON object cell (see [`json_object`][minimega.values.json_object]); empty gives
#: ``{}``.
JSONObject: TypeAlias = Annotated[dict[str, Any], BeforeValidator(_json)]
#: A Go duration (see [`go_duration`][minimega.values.go_duration]).
GoDuration: TypeAlias = Annotated[datetime.timedelta, BeforeValidator(_duration)]
#: A MAC address (see [`mac_address`][minimega.values.mac_address]).
MacAddress: TypeAlias = Annotated[str, AfterValidator(mac_address)]
#: A Go list of IP addresses, such as ``cc clients``' ``ip`` column.
IPList: TypeAlias = GoList[IPvAnyAddress]
#: A Go list of MAC addresses, such as ``cc clients``' ``mac`` column.
MacList: TypeAlias = GoList[MacAddress]
