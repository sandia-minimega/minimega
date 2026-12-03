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

    LIVE_MINIMEGA_BIN a command that runs minimega, for the minimega.cli tests
                      (run.sh supplies one that runs it in the container)
    LIVE_BOOT_TIMEOUT seconds to wait for the VMs and their cc clients (300)

The minimega package must be importable; run.sh puts the copy from the image
under test on PYTHONPATH, so the bindings match that minimega.
"""

import os
import time
from typing import Final

import pytest
from minimega import cc, client, vms

VMS: Final[tuple[str, ...]] = ("py-1", "py-2", "py-3")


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
    with client.connect(base_dir, version_timeout=60, retries=2) as mm:
        yield mm


@pytest.fixture(scope="session")
def mm(base_dir, namespace):
    """A connection bound to the experiment's namespace."""
    with client.connect(
        base_dir, namespace=namespace, version_timeout=60, retries=2
    ) as mm:
        yield mm


@pytest.fixture(scope="session")
def running(mm):
    """
    Wait until every VM is RUNNING and its miniccc client has registered, and
    return {name: (uuid, host)}.
    """
    deadline = time.monotonic() + float(os.environ.get("LIVE_BOOT_TIMEOUT", "300"))
    while True:
        states = {vm.name: vm.state for vm in vms.vm_info(mm)}
        if all(states.get(name) == "RUNNING" for name in VMS):
            break
        if time.monotonic() > deadline:
            pytest.fail(f"VMs did not reach RUNNING: {states}")
        time.sleep(2)
    remaining = max(1.0, deadline - time.monotonic())
    return {name: cc.locate_client(mm, name, grace=remaining) for name in VMS}
