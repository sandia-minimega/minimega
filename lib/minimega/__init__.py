# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Python API for minimega.

``import minimega`` exposes the generated bindings: [`connect`][minimega.connect], the
[`minimega`][minimega.minimega] client class with one method per minimega command,
[`Error`][minimega.Error], and the response helpers [`print_rows`][minimega.print_rows],
[`as_dict`][minimega.as_dict] and [`discard`][minimega.discard].

Start with the helpers on a connection: [`mm.vms`][minimega.minimega.vms],
[`mm.hosts`][minimega.minimega.hosts] and [`mm.miniccc`][minimega.minimega.miniccc] (for
example [`mm.vms.list()`][minimega.vms.VMs.list] or
[`mm.miniccc.exec_wait("router", "hostname")`][minimega.cc.CC.exec_wait]) return records
merged from every host and wait for results. The generated methods, such as
``mm.vm_info()``, are the low-level layer: one raw command each.

The helpers live in hand-written modules beside the bindings, imported on
first use (``mm.vms`` is [`minimega.vms.VMs`][minimega.vms.VMs], ``mm.hosts``
[`minimega.hosts.Hosts`][minimega.hosts.Hosts], ``mm.miniccc``
[`minimega.cc.CC`][minimega.cc.CC]):

* [`minimega.responses`][minimega.responses]: turn Header/Tabular responses into dicts.
* [`minimega.values`][minimega.values]: convert table cells (numbers, Go lists,
  durations, JSON).
* [`minimega.vms`][minimega.vms]: ``vm info`` as [`minimega.vms.VM`][minimega.vms.VM]
  records.
* [`minimega.hosts`][minimega.hosts]: ``host`` and mesh information, and commands run on
  the hosts.
* [`minimega.cc`][minimega.cc]: miniccc clients, commands, responses and file transfer.
* [`minimega.files`][minimega.files]: a local cache of the minimega file store.
* [`minimega.testing`][minimega.testing]: a fake minimega server for tests.
* [`minimega.util`][minimega.util]: retries, polling clocks, hashing and safe tar
  extraction.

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
