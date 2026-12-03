# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""Tests of the fake minimega server that the other tests rely on."""

import os
import re

import pytest

import minimega
from minimega import testing


@pytest.fixture
def fake():
    with testing.FakeMinimega(hosts=["h1", "h2"]) as fake:
        yield fake


def test_version_answers_from_every_host(fake):
    with fake.connect() as mm:
        resps = mm.version()
    assert [r["Host"] for r in resps] == ["h1", "h2"]
    assert all(minimega.__version__ in r["Response"] for r in resps)


def test_unscripted_commands_are_errors(fake):
    with fake.connect() as mm, pytest.raises(minimega.Error, match="invalid command"):
        mm.vm_info()


def test_exact_and_regex_rules_and_recorded_commands(fake):
    fake.on("vm info", [testing.resp("h1", ["name"], [["a"]])])
    fake.on(
        re.compile(r"cc exec (.*)"),
        lambda cmd, m: [testing.resp("h1", data=m.group(1))],
    )
    with fake.connect() as mm:
        assert minimega.as_dict(mm.vm_info()[0]) == [{"name": "a"}]
        assert mm.cc_exec("ls -l")[0]["Data"] == "ls -l"
    assert fake.commands == ["version", "vm info", "cc exec ls -l"]
    assert fake.calls(re.compile(r"cc .*")) == ["cc exec ls -l"]


def test_later_rules_take_precedence(fake):
    fake.on("host", [testing.resp("h1", response="old")])
    fake.on("host", [testing.resp("h1", response="new")])
    with fake.connect() as mm:
        assert mm.host()[0]["Response"] == "new"


def test_replies_are_consumed_in_order_and_the_last_repeats(fake):
    fake.on(
        "history",
        [testing.resp("h1", response="1")],
        [testing.resp("h1", response="2")],
    )
    with fake.connect() as mm:
        got = [mm.history()[0]["Response"] for _ in range(3)]
    assert got == ["1", "2", "2"]


def test_on_without_replies_succeeds_on_every_host(fake):
    fake.ok("clear cc filter")
    with fake.connect() as mm:
        assert [r["Host"] for r in mm.clear_cc_filter()] == ["h1", "h2"]


def test_exception_reply_is_an_error(fake):
    fake.on("vm start all", RuntimeError("no VMs"))
    with fake.connect() as mm, pytest.raises(minimega.Error, match="no VMs"):
        mm.vm_start("all")


def test_stream_sets_more(fake):
    fake.on("vm info", testing.Stream([[testing.resp("h1")], [testing.resp("h2")]]))
    with fake.connect() as mm:
        first = mm.vm_info()
        assert mm.moreResponses
        rest = list(mm.streamResponses())
    assert first[0]["Host"] == "h1" and rest[0][0]["Host"] == "h2"


def test_namespace_prefix_is_recorded_separately(fake):
    fake.on("vm info", [testing.resp("h1")])
    with fake.connect(namespace="exp") as mm:
        mm.vm_info()
    assert fake.requests[-1].namespace == "exp"
    assert fake.requests[-1].command == "vm info"
    assert fake.requests[-1].raw == "namespace exp vm info"


def test_multiple_connections(fake):
    fake.on("host", [testing.resp("h1")])
    with fake.connect() as a, fake.connect() as b:
        a.host()
        b.host()
    assert fake.commands.count("host") == 2


def test_stop_removes_the_socket():
    fake = testing.FakeMinimega().start()
    path = fake.path
    assert os.path.exists(path)
    fake.stop()
    assert not os.path.exists(path)


def test_builders():
    r = testing.vm_info_rows(
        "h1", {"name": "a", "tags": {"k": "v"}}, header=["name", "tags"]
    )
    assert r["Tabular"] == [["a", '{"k": "v"}']]
    r = testing.cc_commands_rows("h1", {"id": "1"}, header=["id", "responses"])
    assert r["Tabular"] == [["1", "0"]]
    r = testing.cc_clients_rows("h1", {"uuid": "u"}, header=["uuid", "os"])
    assert r["Tabular"] == [["u", ""]]
    r = testing.resp("h1", ["n"], [[1]])
    assert r["Tabular"] == [["1"]] and r["Data"] is None and r["Error"] == ""


def test_fake_clock(clock):
    clock.sleep(1.5)
    clock.sleep(2)
    assert clock.monotonic() == 3.5
    assert clock.sleeps == [1.5, 2]


def test_fake_time_drives_the_polling_helpers_only():
    import time

    from minimega import util

    with testing.fake_time() as clock:
        util.sleep(30)
        assert util.monotonic() == 30
        assert time.monotonic() != 30  # the time module itself is untouched
    assert clock.sleeps == [30]


def test_fake_time_uses_a_replaced_sleep():
    from minimega import util

    with testing.fake_time() as clock:
        calls = []
        clock.sleep = calls.append
        util.sleep(1)
    assert calls == [1]


def test_an_empty_stream_answers_with_no_responses():
    with testing.FakeMinimega() as fake:
        fake.on("vm info", testing.Stream([]))
        with fake.connect(timeout=5) as mm:
            assert mm.vm_info() == []
