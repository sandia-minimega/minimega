# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Python API for minimega.

``import minimega`` exposes the generated bindings: :func:`connect`, the
:class:`minimega` client class with one method per minimega command,
:class:`Error`, and the response helpers :func:`print_rows`, :func:`as_dict`
and :func:`discard`.
"""

import importlib as _importlib
from types import ModuleType as _ModuleType
from typing import Final as _Final

from ._bindings import *  # noqa: F401,F403
from ._bindings import (  # noqa: F401
    Arg,
    Error,
    Response,
    __date__,
    __version__,
    as_dict,
    connect,
    discard,
    minimega,
    print_rows,
)

# The hand-written helper modules, imported on first use (see __getattr__).
_SUBMODULES: _Final[frozenset[str]] = frozenset()


def __getattr__(name: str) -> _ModuleType:
    # Import the hand-written modules lazily so that "import minimega" only
    # loads the bindings.
    if name in _SUBMODULES:
        return _importlib.import_module(f"{__name__}.{name}")
    raise AttributeError(f"module {__name__!r} has no attribute {name!r}")


def __dir__() -> list[str]:
    return sorted(set(globals()) | _SUBMODULES)
