# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Tests for minimega.vms.

Source: FIREWHEEL: src/firewheel/tests/unit/lib/test_lib_minimega_api.py (rev d1625a7)
Covers: vm_info, vms_by_name, parse_tags, matches, filter_vms, virtio_serial_path.
"""

import json
import logging
from pathlib import Path

import pydantic
import pytest

from minimega import testing, vms

# ---------------------------------------------------------------------------
# parse_tags
# ---------------------------------------------------------------------------


def test_parse_tags_empty_string():
    """parse_tags returns {} for an empty string."""
    assert vms.parse_tags("") == {}


def test_parse_tags_none():
    """parse_tags returns {} for None (missing column)."""
    assert vms.parse_tags(None) == {}


def test_parse_tags_na():
    """parse_tags returns {} for 'N/A'."""
    assert vms.parse_tags("N/A") == {}


def test_parse_tags_valid():
    """parse_tags parses a valid JSON object."""
    result = vms.parse_tags('{"image": "img.qcow2", "k": "v"}')
    assert result == {"image": "img.qcow2", "k": "v"}


def test_parse_tags_invalid_json(caplog):
    """parse_tags logs a warning and returns {} for invalid JSON."""
    with caplog.at_level(logging.WARNING, logger="minimega.vms"):
        result = vms.parse_tags("{bad json", vm="myvm")
    assert result == {}
    assert any("myvm" in r.message for r in caplog.records)


def test_parse_tags_non_object_json(caplog):
    """parse_tags logs a warning and returns {} when JSON is not a dict."""
    with caplog.at_level(logging.WARNING, logger="minimega.vms"):
        result = vms.parse_tags('["a", "b"]', vm="vm2")
    assert result == {}
    assert any("vm2" in r.message for r in caplog.records)


# ---------------------------------------------------------------------------
# matches (originally check_host_filter)
# ---------------------------------------------------------------------------


@pytest.mark.parametrize(
    ("filters", "row", "expected"),
    [
        ({"state": ("=", "running")}, {"state": "running"}, True),
        ({"state": ("!=", "stopped")}, {"state": "running"}, True),
        ({"name": ("~", "vm")}, {"name": "vm1"}, True),
        ({"name": ("!~", "bad")}, {"name": "vm1"}, True),
        ({"state": ("=", "running")}, {"state": "stopped"}, False),
    ],
)
def test_matches(filters, row, expected):
    """matches evaluates supported filter relations correctly.

    Maps to: test_check_host_filter (parametrize × 5)
    """
    assert vms.matches(row, filters) is expected


def test_matches_unsupported_raises_value_error():
    """matches raises ValueError for unsupported filter relations.

    Maps to: test_check_host_filter_unsupported (original raised RuntimeError;
    the port raises ValueError).
    """
    with pytest.raises(ValueError):
        vms.matches({"state": "running"}, {"state": (">", "running")})


def test_matches_no_filters():
    """matches returns True when filters is None."""
    assert vms.matches({"x": "1"}, None) is True


# ---------------------------------------------------------------------------
# vm_info and vms_by_name
# ---------------------------------------------------------------------------


def test_vm_info_basic():
    """vm_info returns VM records with the expected fields.

    Maps to: test_mm_vms
    """
    with testing.FakeMinimega(hosts=["host1"]) as fake:
        fake.on(
            "vm info",
            [
                testing.vm_info_rows(
                    "host1",
                    {
                        "uuid": "uuid1",
                        "name": "vm1",
                        "state": "running",
                        "id": "1",
                        "vnc_port": "5900",
                        "pid": "1234",
                        "tags": json.dumps({"image": "img", "control_ip": "10.0.0.1"}),
                    },
                )
            ],
        )
        mm = fake.connect()
        try:
            result = vms.vms_by_name(mm)
        finally:
            mm.close()

    assert "vm1" in result
    vm = result["vm1"]
    assert vm.uuid == "uuid1"
    assert vm.vnc_port == 5900
    assert vm.pid == "1234"
    assert vm.host == "host1"
    # tags are parsed from JSON
    assert vm.tags == {"image": "img", "control_ip": "10.0.0.1"}


def test_vm_info_bad_tags_json(caplog):
    """vm_info handles malformed VM tags by returning empty tags and logging a warning.

    Maps to: test_mm_vms_bad_tags_json_returns_empty_tags
    """
    with testing.FakeMinimega(hosts=["host1"]) as fake:
        fake.on(
            "vm info",
            [
                testing.vm_info_rows(
                    "host1",
                    {
                        "uuid": "uuid1",
                        "name": "vm1",
                        "state": "running",
                        "id": "1",
                        "vnc_port": "5900",
                        "pid": "123",
                        "tags": "{bad json",
                    },
                )
            ],
        )
        mm = fake.connect()
        try:
            with caplog.at_level(logging.WARNING, logger="minimega.vms"):
                result = vms.vms_by_name(mm)
        finally:
            mm.close()

    vm = result["vm1"]
    assert vm.tags == {}
    assert any("vm1" in r.message for r in caplog.records)


def test_vm_info_merges_multiple_hosts():
    """vm_info merges VMs from all hosts in the mesh.

    New behavior test.
    """
    with testing.FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on(
            "vm info",
            [
                testing.vm_info_rows("h1", {"name": "vm-a", "uuid": "ua"}),
                testing.vm_info_rows("h2", {"name": "vm-b", "uuid": "ub"}),
            ],
        )
        mm = fake.connect()
        try:
            result = vms.vms_by_name(mm)
        finally:
            mm.close()

    assert "vm-a" in result
    assert "vm-b" in result
    assert result["vm-a"].host == "h1"
    assert result["vm-b"].host == "h2"


def test_vm_info_skips_per_host_error_rows():
    """vm_info skips hosts that responded with an error.

    New behavior test.
    """
    with testing.FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on(
            "vm info",
            [
                testing.vm_info_rows("h1", {"name": "vm-ok", "uuid": "u1"}),
                testing.resp("h2", error="no client"),
            ],
        )
        mm = fake.connect(raise_errors=False)
        try:
            result = vms.vm_info(mm)
        finally:
            mm.close()

    names = [v.name for v in result]
    assert "vm-ok" in names
    # h2 error is skipped
    assert all(v.host != "h2" or v.name == "vm-ok" for v in result)


def test_vm_info_attaches_data_entry():
    """vm_info attaches the Data entry and Namespace from it.

    New behavior test.
    """
    data_entry = {"Name": "vm1", "Namespace": "myns", "extra": "value"}
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.on(
            "vm info",
            [
                testing.vm_info_rows(
                    "h1", {"name": "vm1", "uuid": "u1"}, data=[data_entry]
                )
            ],
        )
        mm = fake.connect()
        try:
            result = vms.vms_by_name(mm)
        finally:
            mm.close()

    vm = result["vm1"]
    assert vm.namespace == "myns"
    assert vm.data == data_entry


# ---------------------------------------------------------------------------
# filter_vms
# ---------------------------------------------------------------------------


def test_filter_vms_keeps_matching():
    """filter_vms keeps only VMs whose raw columns match the filters."""
    vm_a = vms.VM.from_row({"name": "vm-a", "state": "running"})
    vm_b = vms.VM.from_row({"name": "vm-b", "state": "stopped"})
    result = vms.filter_vms([vm_a, vm_b], {"state": ("=", "running")})
    assert [v.name for v in result] == ["vm-a"]


def test_filter_vms_no_filters_keeps_all():
    """filter_vms with no filters returns all VMs."""
    vm_a = vms.VM.from_row({"name": "vm-a"})
    vm_b = vms.VM.from_row({"name": "vm-b"})
    result = vms.filter_vms([vm_a, vm_b], None)
    assert len(result) == 2


# ---------------------------------------------------------------------------
# virtio_serial_path
# ---------------------------------------------------------------------------


def test_virtio_serial_path_default_port():
    """virtio_serial_path returns the expected path for the default port."""
    p = vms.virtio_serial_path("/tmp/minimega", "3")
    assert p == Path("/tmp/minimega/3/virtio-serial0")


def test_virtio_serial_path_non_default_port():
    """virtio_serial_path includes the port number."""
    p = vms.virtio_serial_path("/tmp/minimega", 7, port=2)
    assert p == Path("/tmp/minimega/7/virtio-serial2")


def test_virtio_serial_path_pathlib_base():
    """virtio_serial_path accepts a pathlib.Path base_dir."""
    p = vms.virtio_serial_path(Path("/base"), "1")
    assert isinstance(p, Path)
    assert p == Path("/base/1/virtio-serial0")


# Ported from phenix-apps test_mm_vm_uuid_* (2117be4).
@pytest.mark.parametrize(
    ("resps", "expected"),
    [
        # A host with no VMs reports a null Tabular.
        (
            [
                testing.resp("h2", [], None),
                testing.resp("h1", ["name", "uuid"], [["foo", "u-1"]]),
            ],
            "u-1",
        ),
        # Columns are found by name, not position.
        ([testing.resp("h1", ["uuid", "id", "name"], [["u-2", "0", "foo"]])], "u-2"),
        # No name or uuid column.
        ([testing.resp("h1", ["id", "state"], [["0", "RUNNING"]])], None),
        # The match is exact: minimega keeps the case a VM was launched with.
        ([testing.resp("h1", ["name", "uuid"], [["Foo", "u-3"]])], None),
    ],
    ids=["null-tabular-host", "reordered-header", "missing-columns", "case-sensitive"],
)
def test_vm_uuid(resps, expected):
    with testing.FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on("vm info summary", resps)
        with fake.connect() as mm:
            assert vms.vm_uuid(mm, "foo") == expected


def test_vm_records_reject_a_malformed_row():
    with pytest.raises(pydantic.ValidationError, match="vnc_port"):
        vms.VM.from_row({"name": "vm", "vnc_port": "port"})
    with pytest.raises(pydantic.ValidationError, match="id"):
        vms.VM.from_row({"name": "vm", "id": "one"})


def test_vm_records_treat_empty_ports_as_missing():
    vm = vms.VM.from_row({"name": "vm", "vnc_port": "", "android_adb_port": "N/A"})
    assert vm.vnc_port is None and vm.android_adb_port is None
