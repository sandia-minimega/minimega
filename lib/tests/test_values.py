# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.

import datetime
import ipaddress

import pydantic
import pytest

from minimega import cc, responses, testing, values


@pytest.mark.parametrize("value", [None, "", "  ", "N/A"])
def test_is_empty(value):
    assert values.is_empty(value)


def test_numbers():
    assert values.to_int("42") == 42
    assert values.to_int("x") == 0
    assert values.to_int(None, default=-1) == -1
    assert values.to_float("12.5") == 12.5
    assert values.to_float("") == 0.0


@pytest.mark.parametrize(
    ("value", "expected"),
    [("true", True), ("FALSE", False), ("", False), ("yes", False)],
)
def test_to_bool(value, expected):
    assert values.to_bool(value) is expected


def test_to_bool_default():
    assert values.to_bool("N/A", default=True) is True


def test_floats():
    assert values.floats("0.10 0.20 0.30") == [0.1, 0.2, 0.3]
    assert values.floats("0.1 x") == []
    assert values.floats(None) == []


@pytest.mark.parametrize(
    ("value", "expected"),
    [
        ("[10.0.0.1 fe80::1]", ["10.0.0.1", "fe80::1"]),
        ("[whoami]", ["whoami"]),
        ("[]", []),
        ("", []),
        ("N/A", []),
        ("bare", ["bare"]),
        # without brackets the cell is one element, spaces and all
        ("  a b  ", ["a b"]),
    ],
)
def test_go_list(value, expected):
    assert values.go_list(value) == expected


@pytest.mark.parametrize(
    ("value", "expected"),
    [("", {}), ("N/A", {}), ('{"a": 1}', {"a": 1}), ("{", None), ("[1]", None)],
)
def test_json_object(value, expected):
    assert values.json_object(value) == expected


@pytest.mark.parametrize(
    ("value", "seconds"),
    [
        ("0s", 0),
        ("1h2m3.5s", 3723.5),
        ("350ms", 0.35),
        ("2m0s", 120),
        ("1500us", 0.0015),
        ("-1.5s", -1.5),
        ("-1h2m", -3720),
        ("+2s", 2),
        ("-0s", 0),
    ],
)
def test_go_duration(value, seconds):
    assert values.go_duration(value) == datetime.timedelta(seconds=seconds)


@pytest.mark.parametrize("value", ["", "abc", "1x", "1h junk", "-", "--1s", "1s-"])
def test_go_duration_rejects(value):
    with pytest.raises(ValueError):
        values.go_duration(value)


def test_read_all_drains_streamed_messages():
    with testing.FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on("read x", testing.Stream([[testing.resp("h1")], [testing.resp("h2")]]))
        fake.on("host", [testing.resp("h1")])
        with fake.connect() as mm:
            got = mm._call(mm.read, "x")
            assert [r["Host"] for r in got] == ["h1", "h2"]
            assert not mm.moreResponses
            # The connection is usable afterwards.
            assert responses.errors(mm.host()) == {}


def test_call_all_hosts_returns_error_rows():
    with testing.FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on(
            "cc clients", [testing.resp("h1"), testing.resp("h2", error="no client")]
        )
        with fake.connect() as mm:
            got = mm._call(mm.cc_clients, all_hosts=True)
            assert responses.errors(got) == {"h2": "no client"}
            assert mm._raise_errors is True


def test_cc_clients_records():
    row = {
        "uuid": "u-1",
        "hostname": "web",
        "arch": "amd64",
        "os": "linux",
        "ip": "[10.0.0.1 fe80::1]",
        "mac": "[00:11:22:33:44:55]",
        "capabilities": "a,b",
    }
    with testing.FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on(
            "cc clients",
            [testing.cc_clients_rows("h2", row), testing.resp("h1", error="x")],
        )
        with fake.connect() as mm:
            (found,) = cc.CC(mm).clients()
    assert found.host == "h2"
    assert found.ips == [
        ipaddress.ip_address("10.0.0.1"),
        ipaddress.ip_address("fe80::1"),
    ]
    assert found.macs == ["00:11:22:33:44:55"]
    assert found.capabilities == ["a", "b"]
    assert found.raw["ip"] == "[10.0.0.1 fe80::1]"


def test_cc_commands_records_and_host_filter():
    with testing.FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on(
            "cc commands",
            [
                testing.cc_commands_rows(
                    "h1",
                    {
                        "id": "1",
                        "command": "[ls -l]",
                        "responses": "2",
                        "once": "true",
                        "sent": "[exp/a exp/b]",
                    },
                ),
                testing.cc_commands_rows("h2", {"id": "1", "prefix": "p"}),
            ],
        )
        with fake.connect() as mm:
            every = cc.CC(mm).commands()
            on_h1 = cc.CC(mm).commands(host="h1")
    assert [c.host for c in every] == ["h1", "h2"]
    (cmd,) = on_h1
    assert cmd.command == ["ls", "-l"]
    assert cmd.responses == 2 and cmd.once is True and cmd.background is False
    assert cmd.sent == ["exp/a", "exp/b"]
    assert cmd.raw["sent"] == "[exp/a exp/b]"


@pytest.mark.parametrize(
    ("column", "value", "error"),
    [
        ("ip", "[10.0.0.256]", "valid IPv4 or IPv6 address"),
        ("ip", "[not-an-ip]", "valid IPv4 or IPv6 address"),
        ("mac", "[00:11:22:33:44]", "invalid MAC address"),
        ("mac", "[00:11:22:33:44:zz]", "invalid MAC address"),
    ],
)
def test_cc_clients_records_reject_malformed_addresses(column, value, error):
    row = {"uuid": "u-1", "ip": "[]", "mac": "[]", column: value}
    with pytest.raises(pydantic.ValidationError, match=error):
        cc.Client.from_row(row, "h1")


def test_cc_clients_records_normalize_macs_and_allow_empty_lists():
    found = cc.Client.from_row(
        {"uuid": "u", "ip": "[]", "mac": "[00:11:22:AA:BB:CC]"}, "h1"
    )
    assert found.ips == [] and found.macs == ["00:11:22:aa:bb:cc"]
    # 8- and 20-byte hardware addresses (EUI-64, InfiniBand) are valid too.
    values.mac_address("00:11:22:33:44:55:66:77")
    values.mac_address(":".join(["00"] * 20))


def test_records_validate_assignment():
    found = cc.Client.from_row({"uuid": "u"}, "h1")
    with pytest.raises(pydantic.ValidationError):
        found.ips = ["nope"]


def test_cc_commands_records_reject_a_bad_row():
    with pytest.raises(pydantic.ValidationError, match="responses"):
        cc.Command.from_row({"id": "1", "responses": "many"}, "h1")
    with pytest.raises(pydantic.ValidationError, match="id"):
        cc.Command.from_row({"id": ""}, "h1")
