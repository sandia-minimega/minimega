# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Python API for minimega.

``import minimega`` exposes the generated bindings: :func:`connect`, the
:class:`minimega` client class with one method per minimega command,
:class:`Error`, and the response helpers :func:`print_rows`, :func:`as_dict`
and :func:`discard`.

Start with the helpers on a connection: ``mm.vms``, ``mm.hosts`` and
``mm.miniccc`` (for example ``mm.vms.list()`` or
``mm.miniccc.exec_wait("router", "hostname")``) return records merged from
every host and wait for results. The generated methods, such as
``mm.vm_info()``, are the low-level layer: one raw command each.

The helpers live in hand-written modules beside the bindings, imported on
first use (``mm.vms`` is :class:`minimega.vms.VMs`, ``mm.hosts``
:class:`minimega.hosts.Hosts`, ``mm.miniccc`` :class:`minimega.cc.CC`):

* :mod:`minimega.responses`: turn Header/Tabular responses into dicts.
* :mod:`minimega.values`: convert table cells (numbers, Go lists, durations, JSON).
* :mod:`minimega.vms`: ``vm info`` as :class:`minimega.vms.VM` records.
* :mod:`minimega.hosts`: ``host`` and mesh information.
* :mod:`minimega.cc`: miniccc clients, commands, responses and file transfer.
* :mod:`minimega.files`: a local cache of the minimega file store.
* :mod:`minimega.cli`: run the minimega binary and mesh-wide shell commands.
* :mod:`minimega.testing`: a fake minimega server for tests.
* :mod:`minimega.util`: retries, polling clocks, hashing and safe tar extraction.

The helpers log with `loguru <https://loguru.readthedocs.io>`_, disabled by
default as loguru recommends for libraries; enable them with
``loguru.logger.enable("minimega")``.
"""

import importlib as _importlib
from types import ModuleType as _ModuleType
from typing import Final as _Final

from loguru import logger as _logger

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

# The helpers log with loguru, which libraries leave disabled: call
# loguru.logger.enable("minimega") to see their messages.
_logger.disable(__name__)

_SUBMODULES: _Final[frozenset[str]] = frozenset(
    {
        "cc",
        "cli",
        "files",
        "hosts",
        "responses",
        "testing",
        "util",
        "values",
        "vms",
    }
)


def __getattr__(name: str) -> _ModuleType:
    # Import the hand-written modules lazily so that "import minimega" only
    # loads the bindings.
    if name in _SUBMODULES:
        return _importlib.import_module(f"{__name__}.{name}")
    raise AttributeError(f"module {__name__!r} has no attribute {name!r}")


def __dir__() -> list[str]:
    return sorted(set(globals()) | _SUBMODULES)
