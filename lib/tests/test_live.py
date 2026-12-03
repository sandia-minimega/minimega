# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Read-only checks against a real minimega. Skipped unless MINIMEGA_LIVE_SOCKET
names a minimega command socket:

    MINIMEGA_LIVE_SOCKET=/tmp/minimega/minimega python -m pytest lib/tests -m live
"""

import os
from typing import Final

import pytest

from minimega import client, hosts, vms

SOCKET: Final[str | None] = os.environ.get("MINIMEGA_LIVE_SOCKET")

pytestmark: Final[list[pytest.MarkDecorator]] = [
    pytest.mark.live,
    pytest.mark.skipif(not SOCKET, reason="MINIMEGA_LIVE_SOCKET is not set"),
]


@pytest.fixture
def mm():
    with client.connect(socket_path=SOCKET, version_timeout=30, retries=1) as mm:
        yield mm


def test_version(mm):
    assert mm.version()[0]["Response"]


def test_mesh_size(mm):
    assert hosts.mesh_size(mm) >= 1


def test_hosts(mm):
    found = hosts.hosts(mm)
    assert found and all(h.cpus > 0 for h in found)


def test_vm_info(mm):
    for vm in vms.vm_info(mm):
        assert vm.name and vm.host


def test_paths(mm):
    # Needs a minimega with the args command (August 2024 or later). The
    # daemon's own -base, not the socket's directory: this process may reach
    # the socket by another path (a link, or a container mount). The fallback
    # for releases without args is unit-tested (test_old_minimega_without_args).
    flags = client.args(mm)
    assert client.base_dir(mm) == flags["base"]
    assert client.files_dir(mm) == flags["filepath"]
