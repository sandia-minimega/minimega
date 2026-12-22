# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Tests for minimega.vms.

Ported from FIREWHEEL's test_lib_minimega_api.py (revision d1625a7), in
https://github.com/sandialabs/firewheel/tree/main/src/firewheel/tests/unit/lib/

Some tests, each marked by a comment, are ported from sceptre-phenix-apps'
test_utils.py (revision 2117be4), in src/python/phenix_apps/common/tests/ of
https://github.com/sandialabs/sceptre-phenix-apps

Covers: VMs.list (with filters), VMs.get, VM.virtio_serial_path, tag parsing.
"""

import json
import logging
from pathlib import Path

import pydantic
import pytest

from minimega import testing, vms

# ---------------------------------------------------------------------------
# tags (private _parse_tags)
# ---------------------------------------------------------------------------


def test_parse_tags_empty_string():
    """_parse_tags returns {} for an empty string."""
    assert vms._parse_tags("") == {}


def test_parse_tags_none():
    """_parse_tags returns {} for None (missing column)."""
    assert vms._parse_tags(None) == {}


def test_parse_tags_na():
    """_parse_tags returns {} for 'N/A'."""
    assert vms._parse_tags("N/A") == {}


def test_parse_tags_valid():
    """_parse_tags parses a valid JSON object."""
    result = vms._parse_tags('{"image": "img.qcow2", "k": "v"}')
    assert result == {"image": "img.qcow2", "k": "v"}


def test_parse_tags_invalid_json(caplog):
    """_parse_tags logs a warning and returns {} for invalid JSON."""
    with caplog.at_level(logging.WARNING, logger="minimega.vms"):
        result = vms._parse_tags("{bad json", vm="myvm")
    assert result == {}
    assert any("myvm" in r.message for r in caplog.records)


def test_parse_tags_non_object_json(caplog):
    """_parse_tags logs a warning and returns {} when JSON is not a dict."""
    with caplog.at_level(logging.WARNING, logger="minimega.vms"):
        result = vms._parse_tags('["a", "b"]', vm="vm2")
    assert result == {}
    assert any("vm2" in r.message for r in caplog.records)


# ---------------------------------------------------------------------------
# filter relations (originally check_host_filter)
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
    """_matches evaluates supported filter relations correctly.

    Maps to: test_check_host_filter (parametrize × 5)
    """
    assert vms._matches(row, filters) is expected


def test_matches_unsupported_raises_value_error():
    """_matches raises ValueError for unsupported filter relations.

    Maps to: test_check_host_filter_unsupported (original raised RuntimeError;
    the port raises ValueError).
    """
    with pytest.raises(ValueError):
        vms._matches({"state": "running"}, {"state": (">", "running")})


def test_matches_no_filters():
    """_matches returns True when filters is None."""
    assert vms._matches({"x": "1"}, None) is True


# ---------------------------------------------------------------------------
# VMs.list and VMs.get
# ---------------------------------------------------------------------------


def test_vm_info_basic():
    """VMs.list() returns VM records with the expected fields.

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
            result = {vm.name: vm for vm in vms.VMs(mm).list()}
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
    """VMs.list() gives a VM with malformed tags empty tags, with a warning.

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
                result = {vm.name: vm for vm in vms.VMs(mm).list()}
        finally:
            mm.close()

    vm = result["vm1"]
    assert vm.tags == {}
    assert any("vm1" in r.message for r in caplog.records)


def test_vm_info_merges_multiple_hosts():
    """VMs.list() merges VMs from all hosts in the mesh.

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
            result = {vm.name: vm for vm in vms.VMs(mm).list()}
        finally:
            mm.close()

    assert "vm-a" in result
    assert "vm-b" in result
    assert result["vm-a"].host == "h1"
    assert result["vm-b"].host == "h2"


def test_vm_info_skips_per_host_error_rows():
    """VMs.list() skips hosts that responded with an error.

    New behavior test.
    """
    with testing.FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on(
            "vm info",
            [
                testing.vm_info_rows("h1", {"name": "vm-ok", "uuid": "u1"}),
                # an error beside rows: the rows are not trusted
                {**testing.vm_info_rows("h2", {"name": "vm-bad"}), "Error": "boom"},
            ],
        )
        mm = fake.connect(raise_errors=False)
        try:
            result = vms.VMs(mm).list()
        finally:
            mm.close()

    assert [(v.host, v.name) for v in result] == [("h1", "vm-ok")]


def test_vm_info_attaches_data_entry():
    """VMs.list() attaches the Data entry and Namespace from it.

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
            result = {vm.name: vm for vm in vms.VMs(mm).list()}
        finally:
            mm.close()

    vm = result["vm1"]
    assert vm.namespace == "myns"
    assert vm.data == data_entry


# ---------------------------------------------------------------------------
# VMs.list(filters)
# ---------------------------------------------------------------------------


def _two_vms(fake):
    fake.on(
        "vm info",
        [
            testing.vm_info_rows(
                "h1",
                {"name": "vm-a", "state": "running", "tags": {"role": "web"}},
                {"name": "vm-b", "state": "stopped", "tags": {"role": "db"}},
            )
        ],
    )


def test_list_keeps_the_vms_matching_every_filter():
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        _two_vms(fake)
        with fake.connect() as mm:
            running = mm.vms.list({"state": ("=", "running")})
            web_stopped = mm.vms.list(
                {"state": ("=", "stopped"), "tags": ("~", '"web"')}
            )
            everything = mm.vms.list()
    assert [vm.name for vm in running] == ["vm-a"]
    assert web_stopped == []
    assert [vm.name for vm in everything] == ["vm-a", "vm-b"]


def test_list_raises_on_an_unknown_relation_or_column():
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        _two_vms(fake)
        with fake.connect() as mm:
            with pytest.raises(ValueError, match="unsupported filter relation"):
                mm.vms.list({"state": (">", "x")})
            with pytest.raises(KeyError):
                mm.vms.list({"no_such_column": ("=", "x")})


# ---------------------------------------------------------------------------
# virtio_serial_path
# ---------------------------------------------------------------------------


def test_virtio_serial_path_default_port():
    """VM.virtio_serial_path returns the expected path for the default port."""
    vm = vms.VM.from_row({"name": "a", "id": "3"})
    assert vm.virtio_serial_path("/tmp/minimega") == Path(
        "/tmp/minimega/3/virtio-serial0"
    )


def test_virtio_serial_path_non_default_port():
    """VM.virtio_serial_path includes the port number."""
    vm = vms.VM.from_row({"name": "a", "id": "7"})
    assert vm.virtio_serial_path("/tmp/minimega", port=2) == Path(
        "/tmp/minimega/7/virtio-serial2"
    )


def test_virtio_serial_path_pathlib_base():
    """VM.virtio_serial_path accepts a pathlib.Path base_dir."""
    p = vms.VM.from_row({"name": "a", "id": "1"}).virtio_serial_path(Path("/base"))
    assert isinstance(p, Path)
    assert p == Path("/base/1/virtio-serial0")


# Ported from sceptre-phenix-apps' test_mm_vm_uuid_* (test_utils.py).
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
def test_get_finds_a_vm_by_exact_name(resps, expected):
    with testing.FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on("vm info summary", resps)
        with fake.connect() as mm:
            found = mm.vms.get("foo", summary=True)
    if expected is None:
        assert found is None
    else:
        assert found is not None and found.uuid == expected


def test_vm_records_reject_a_malformed_row():
    with pytest.raises(pydantic.ValidationError, match="vnc_port"):
        vms.VM.from_row({"name": "vm", "vnc_port": "port"})
    with pytest.raises(pydantic.ValidationError, match="id"):
        vms.VM.from_row({"name": "vm", "id": "one"})


def test_vm_records_treat_empty_ports_as_missing():
    vm = vms.VM.from_row({"name": "vm", "vnc_port": "", "android_adb_port": "N/A"})
    assert vm.vnc_port is None and vm.android_adb_port is None


def test_list_rejects_an_unknown_relation_before_asking_minimega():
    # Even with no VMs, or a row an earlier filter already rejects.
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.on("vm info", [testing.resp("h1")])
        with fake.connect() as mm:
            with pytest.raises(ValueError, match="unsupported filter relation"):
                vms.VMs(mm).list({"state": ("=", "x"), "name": ("<", "y")})
    assert fake.calls("vm info") == []


def test_a_missing_filter_column_raises_whatever_the_order():
    # "state" already rejects the row, but "nope" was never reported.
    row = {"name": "a", "state": "RUNNING"}
    with pytest.raises(KeyError, match="nope"):
        vms._matches(row, {"state": ("=", "STOPPED"), "nope": ("=", "x")})


def test_a_filter_column_is_checked_against_the_header_with_no_vms():
    empty = [testing.resp("h1", list(testing.VM_INFO_HEADER), [])]
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.on("vm info", empty)
        with fake.connect() as mm:
            with pytest.raises(KeyError, match="nope"):
                vms.VMs(mm).list({"nope": ("=", "x")})
            assert vms.VMs(mm).list({"state": ("=", "RUNNING")}) == []


def test_virtio_serial_path_needs_an_id():
    with pytest.raises(ValueError, match="no id"):
        vms.VM.from_row({"name": "a"}).virtio_serial_path("/base")
    assert vms.VM.from_row({"name": "a", "id": "0"}).virtio_serial_path("/b") == Path(
        "/b/0/virtio-serial0"
    )


def test_vms_on_a_host_without_a_filter_column_are_left_out(caplog):
    # an older minimega on h2 does not report "uuid"
    with testing.FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on(
            "vm info",
            [
                testing.resp("h1", ["name", "uuid"], [["a", "u-1"]]),
                testing.resp("h2", ["name"], [["b"]]),
            ],
        )
        with fake.connect() as mm, caplog.at_level("WARNING", logger="minimega.vms"):
            found = vms.VMs(mm).list({"uuid": ("=", "u-1")})
    assert [vm.name for vm in found] == ["a"]
    assert any("leaving out VM b" in r.message for r in caplog.records)
