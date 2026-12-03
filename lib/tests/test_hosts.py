# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Tests for minimega.hosts.

Source: FIREWHEEL: src/firewheel/tests/unit/lib/test_lib_minimega_api.py (rev d1625a7)
Covers: hosts, host, cpu_commit_ratio, mesh_size, history, Host dataclass.
"""

import datetime

import pytest

from minimega import _bindings, hosts, testing, values

# ---------------------------------------------------------------------------
# Host.from_row / test_parse_host
# ---------------------------------------------------------------------------


def test_host_from_row_converts_integers():
    """from_row converts integer fields correctly.

    Maps to: test_parse_host
    """
    row = {
        "cpus": "8",
        "cpucommit": "4",
        "memtotal": "1024",
        "memcommit": "512",
        "memused": "256",
        "vms": "2",
        "vmlimit": "100",
        "netcommit": "0",
        "androidvms": "0",
        "load": "0.10 0.20 0.30",
        "rx": "1.5",
        "tx": "0.5",
        "uptime": "2h3m",
    }
    h = hosts.Host.from_row(row, "host1")
    assert h.name == "host1"
    assert h.cpus == 8
    assert h.cpucommit == 4
    assert h.memtotal == 1024
    assert h.memcommit == 512
    assert h.load == [0.10, 0.20, 0.30]
    assert h.rx == 1.5
    assert h.tx == 0.5


# ---------------------------------------------------------------------------
# hosts() and host()
# ---------------------------------------------------------------------------


def test_hosts_all():
    """hosts() returns all hosts from the mesh.

    Maps to: test_get_hosts_all
    """
    with testing.FakeMinimega(hosts=["host1"]) as fake:
        fake.on(
            "host",
            [
                testing.table(
                    "host1",
                    testing.HOST_HEADER,
                    {
                        "cpus": "8",
                        "cpucommit": "4",
                        "memtotal": "1024",
                        "memcommit": "512",
                        "load": "0.0 0.0 0.0",
                        "memused": "0",
                        "rx": "0",
                        "tx": "0",
                        "vms": "0",
                        "vmlimit": "0",
                        "androidvms": "0",
                        "netcommit": "0",
                        "uptime": "0s",
                    },
                )
            ],
        )
        mm = fake.connect()
        try:
            result = hosts.hosts(mm)
        finally:
            mm.close()

    assert len(result) == 1
    assert result[0].name == "host1"
    assert result[0].cpus == 8


def test_hosts_all_two_hosts():
    """hosts() merges responses from multiple mesh hosts."""
    with testing.FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on(
            "host",
            [
                testing.table(
                    "h1",
                    testing.HOST_HEADER,
                    {
                        "cpus": "4",
                        "cpucommit": "2",
                        "memtotal": "512",
                        "memcommit": "256",
                        "load": "0.0",
                        "memused": "0",
                        "rx": "0",
                        "tx": "0",
                        "vms": "0",
                        "vmlimit": "0",
                        "androidvms": "0",
                        "netcommit": "0",
                        "uptime": "0s",
                    },
                ),
                testing.table(
                    "h2",
                    testing.HOST_HEADER,
                    {
                        "cpus": "8",
                        "cpucommit": "0",
                        "memtotal": "1024",
                        "memcommit": "0",
                        "load": "0.0",
                        "memused": "0",
                        "rx": "0",
                        "tx": "0",
                        "vms": "0",
                        "vmlimit": "0",
                        "androidvms": "0",
                        "netcommit": "0",
                        "uptime": "0s",
                    },
                ),
            ],
        )
        mm = fake.connect()
        try:
            result = hosts.hosts(mm)
        finally:
            mm.close()

    assert len(result) == 2
    names = [h.name for h in result]
    assert "h1" in names
    assert "h2" in names


def test_host_missing_returns_none():
    """host() returns None when the requested host is not found.

    Maps to: test_get_hosts_single_missing
    """
    with testing.FakeMinimega(hosts=["host1"]) as fake:
        fake.on("host", [testing.resp("host1")])  # empty table
        mm = fake.connect()
        try:
            result = hosts.host(mm, "missing")
        finally:
            mm.close()

    assert result is None


def test_host_hit():
    """host() returns the matching host by name.

    Maps to: test_get_hosts_single_hit
    """
    with testing.FakeMinimega(hosts=["host1"]) as fake:
        fake.on(
            "host",
            [
                testing.table(
                    "host1",
                    testing.HOST_HEADER,
                    {
                        "cpus": "8",
                        "cpucommit": "4",
                        "memtotal": "1024",
                        "memcommit": "512",
                        "load": "0.0",
                        "memused": "0",
                        "rx": "0",
                        "tx": "0",
                        "vms": "0",
                        "vmlimit": "0",
                        "androidvms": "0",
                        "netcommit": "0",
                        "uptime": "0s",
                    },
                )
            ],
        )
        mm = fake.connect()
        try:
            result = hosts.host(mm, "host1")
        finally:
            mm.close()

    assert result is not None
    assert result.name == "host1"
    assert result.cpus == 8


# ---------------------------------------------------------------------------
# cpu_commit_ratio
# ---------------------------------------------------------------------------


def test_cpu_commit_ratio():
    """cpu_commit_ratio returns committed_vcpus / host_cpus.

    Maps to: test_get_cpu_commit_ratio
    """
    with testing.FakeMinimega(hosts=["host1"]) as fake:
        fake.on(
            "host",
            [
                testing.table(
                    "host1",
                    testing.HOST_HEADER,
                    {
                        "cpus": "8",
                        "cpucommit": "4",
                        "memtotal": "0",
                        "memcommit": "0",
                        "load": "0.0",
                        "memused": "0",
                        "rx": "0",
                        "tx": "0",
                        "vms": "0",
                        "vmlimit": "0",
                        "androidvms": "0",
                        "netcommit": "0",
                        "uptime": "0s",
                    },
                )
            ],
        )
        mm = fake.connect()
        try:
            ratio = hosts.cpu_commit_ratio(mm, "host1")
        finally:
            mm.close()

    assert ratio == 0.5


def test_cpu_commit_ratio_missing_raises_lookup_error():
    """cpu_commit_ratio raises LookupError when the host is not found.

    New behavior: original raised a generic error; port raises LookupError.
    """
    with testing.FakeMinimega(hosts=["host1"]) as fake:
        fake.on("host", [testing.resp("host1")])  # empty table
        mm = fake.connect()
        try:
            with pytest.raises(LookupError):
                hosts.cpu_commit_ratio(mm, "absent")
        finally:
            mm.close()


# ---------------------------------------------------------------------------
# mesh_size
# ---------------------------------------------------------------------------


def test_mesh_size():
    """mesh_size returns the number parsed from mesh status.

    Maps to: test_get_mesh_size
    """
    with testing.FakeMinimega(hosts=["host1"]) as fake:
        fake.on(
            "mesh status",
            [
                testing.table(
                    "host1",
                    ["size", "degree", "peers", "context", "port"],
                    {"size": "3"},
                )
            ],
        )
        mm = fake.connect()
        try:
            result = hosts.mesh_size(mm)
        finally:
            mm.close()

    assert result == 3


def test_mesh_size_bad_shape_raises_error():
    """mesh_size raises Error when the response has no 'size' column.

    Maps to: test_get_mesh_size_bad_shape_raises_keyerror (original raised KeyError;
    port raises minimega.Error).
    """
    with testing.FakeMinimega(hosts=["host1"]) as fake:
        fake.on("mesh status", [testing.resp("host1")])  # no table
        mm = fake.connect()
        try:
            with pytest.raises(_bindings.Error):
                hosts.mesh_size(mm)
        finally:
            mm.close()


# ---------------------------------------------------------------------------
# history
# ---------------------------------------------------------------------------


def test_history_returns_per_host_lines():
    """history() returns non-blank lines keyed by host.

    New behavior test.
    """
    with testing.FakeMinimega(hosts=["host1"]) as fake:
        fake.on("history", [testing.resp("host1", response="vm info\n\nhost\n")])
        mm = fake.connect()
        try:
            result = hosts.history(mm)
        finally:
            mm.close()

    assert "host1" in result
    assert result["host1"] == ["vm info", "host"]


def test_history_empty():
    """history() handles empty response text."""
    with testing.FakeMinimega(hosts=["host1"]) as fake:
        fake.on("history", [testing.resp("host1", response="")])
        mm = fake.connect()
        try:
            result = hosts.history(mm)
        finally:
            mm.close()

    assert result["host1"] == []


# ---------------------------------------------------------------------------
# parse_duration
# ---------------------------------------------------------------------------


@pytest.mark.parametrize(
    ("value", "expected_seconds"),
    [
        ("0", 0),
        ("0s", 0),
        ("1s", 1),
        ("350ms", 0.35),
        ("2m30s", 150),
        ("1h2m3s", 3723),
        ("1h2m3.5s", 3723.5),
        ("1h", 3600),
        ("500us", 500e-6),
        ("500µs", 500e-6),
        ("1000ns", 1000e-9),  # 1µs: 100ns rounds to 0 in timedelta (µs resolution)
    ],
)
def test_parse_duration_valid(value, expected_seconds):
    """parse_duration correctly parses Go-style duration strings.

    New behavior test.
    """
    td = values.go_duration(value)
    assert abs(td.total_seconds() - expected_seconds) < 1e-9


def test_parse_duration_invalid_raises():
    """parse_duration raises ValueError for non-duration strings."""
    with pytest.raises(ValueError):
        values.go_duration("not-a-duration")


def test_parse_duration_partial_invalid():
    """parse_duration raises ValueError for partially valid duration strings."""
    with pytest.raises(ValueError):
        values.go_duration("1h garbage")


def test_parse_duration_returns_timedelta():
    """parse_duration returns a datetime.timedelta."""
    result = values.go_duration("5s")
    assert isinstance(result, datetime.timedelta)


# ---------------------------------------------------------------------------
# Host.cpu_commit_ratio property
# ---------------------------------------------------------------------------


def test_host_cpu_commit_ratio_property_zero_cpus():
    """Host.cpu_commit_ratio is inf when cpus == 0."""
    h = hosts.Host(name="x", cpus=0, cpucommit=10)
    assert h.cpu_commit_ratio == float("inf")


def test_host_cpu_commit_ratio_property_normal():
    """Host.cpu_commit_ratio is cpucommit / cpus."""
    h = hosts.Host(name="x", cpus=4, cpucommit=2)
    assert h.cpu_commit_ratio == 0.5


def test_host_reports_the_qemu_version_when_minimega_does():
    # minimega added the "qemu" column after 3.4.0; older releases omit it.
    row = {"cpus": "4", "qemu": "QEMU emulator version 8.2.2"}
    assert hosts.Host.from_row(row, "h1").qemu == "QEMU emulator version 8.2.2"
    assert hosts.Host.from_row({"cpus": "4"}, "h1").qemu == ""
