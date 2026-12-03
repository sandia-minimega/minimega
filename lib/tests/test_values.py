# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.

import datetime

import pytest

from minimega import client, responses, testing, values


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
    ],
)
def test_go_duration(value, seconds):
    assert values.go_duration(value) == datetime.timedelta(seconds=seconds)


@pytest.mark.parametrize("value", ["", "abc", "1x", "1h junk"])
def test_go_duration_rejects(value):
    with pytest.raises(ValueError):
        values.go_duration(value)


def test_read_all_drains_streamed_messages():
    with testing.FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on("read x", testing.Stream([[testing.resp("h1")], [testing.resp("h2")]]))
        fake.on("host", [testing.resp("h1")])
        with fake.connect() as mm:
            got = client.call(mm, mm.read, "x")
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
            got = client.call(mm, mm.cc_clients, all_hosts=True)
            assert responses.errors(got) == {"h2": "no client"}
            assert mm._raise_errors is True
