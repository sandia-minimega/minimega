# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Fixtures for the Python API smoke tests.

The tests drive a real minimega that has loaded topology.mm. tests/live/run.sh
sets these variables (the same ones the Go groups read):

    LIVE_MM_BASE      minimega's -base; the command socket is <base>/minimega
    LIVE_MM_FILES     minimega's -filepath
    LIVE_NAMESPACE    the namespace topology.mm uses (default: live)

Optional:

    LIVE_BOOT_TIMEOUT seconds to wait for the VMs and their cc clients (300)
    LIVE_MM_TIMEOUT   seconds any one command to minimega may take (120)

The minimega package must be importable. run.sh puts this checkout's
package on PYTHONPATH, with its bindings generated (by pyapigen) from the
"minimega -cli" command definitions of the image under test, so they match
that minimega.
"""

import os
import time
from typing import Final

import pytest
import minimega
from minimega import cc, vms

VMS: Final[tuple[str, ...]] = ("py-1", "py-2", "py-3")

# No command waits forever on a minimega that stopped answering.
TIMEOUT: Final[float] = float(os.environ.get("LIVE_MM_TIMEOUT", "120"))


def socket_path(base_dir):
    """The command socket of a minimega started with -base=base_dir."""
    return os.path.join(base_dir, "minimega")


def _env(name, default=None):
    value = os.environ.get(name, default)
    if value is None:
        pytest.exit(f"{name} is not set; run these tests with tests/live/run.sh")
    return value


@pytest.fixture(scope="session")
def base_dir():
    return _env("LIVE_MM_BASE")


@pytest.fixture(scope="session")
def files_dir():
    return _env("LIVE_MM_FILES")


@pytest.fixture(scope="session")
def namespace():
    return _env("LIVE_NAMESPACE", "live")


@pytest.fixture(scope="session")
def mm_root(base_dir):
    """A connection outside any namespace."""
    with minimega.connect(
        socket_path(base_dir), timeout=TIMEOUT, version_timeout=60, retries=2
    ) as mm:
        yield mm


@pytest.fixture(scope="session")
def mm(base_dir, namespace):
    """A connection bound to the experiment's namespace."""
    with minimega.connect(
        socket_path(base_dir),
        namespace=namespace,
        timeout=TIMEOUT,
        version_timeout=60,
        retries=2,
    ) as mm:
        yield mm


@pytest.fixture(scope="session")
def running(mm):
    """
    Wait until every VM is RUNNING and its miniccc client has registered, and
    return {name: (uuid, host)}. LIVE_BOOT_TIMEOUT bounds the whole wait. It
    is checked between polls, not between requests: one poll of
    locate_client sends vm info and then cc clients, so the fixture can
    overrun the deadline by one poll, at most twice the connection's timeout.
    A client found after the deadline still fails the fixture.
    """
    budget = float(os.environ.get("LIVE_BOOT_TIMEOUT", "300"))
    deadline = time.monotonic() + budget

    def remaining(what):
        left = deadline - time.monotonic()
        if left <= 0:
            pytest.fail(f"{what} within LIVE_BOOT_TIMEOUT ({budget}s)")
        return left

    while True:
        states = {vm.name: vm.state for vm in vms.VMs(mm).list()}
        if all(states.get(name) == "RUNNING" for name in VMS):
            break
        time.sleep(min(2.0, remaining(f"VMs did not reach RUNNING: {states}")))
    found = {}
    for name in VMS:
        grace = remaining(f"the miniccc client of {name} did not register")
        found[name] = cc.CC(mm).locate_client(name, grace=grace)
        remaining(f"the miniccc client of {name} registered too late")
    return found
