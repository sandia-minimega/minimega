# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Tests for minimega.hosts.

Ported from FIREWHEEL's test_lib_minimega_api.py (revision d1625a7), in
https://github.com/sandialabs/firewheel/tree/main/src/firewheel/tests/unit/lib/

Covers: Hosts.list, Hosts.get, Hosts.mesh_size,
Hosts.command_history, the Host record, and the commands run on the hosts:
Hosts.mesh_run, Hosts.kill (FIREWHEEL's ns_kill_processes) and
Hosts.set_group_perms.
"""

import datetime
import re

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
# Hosts.list() and Hosts.get()
# ---------------------------------------------------------------------------


def test_hosts_all():
    """Hosts.list() returns all hosts from the mesh.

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
            result = hosts.Hosts(mm).list()
        finally:
            mm.close()

    assert len(result) == 1
    assert result[0].name == "host1"
    assert result[0].cpus == 8


def test_hosts_all_two_hosts():
    """Hosts.list() merges responses from multiple mesh hosts."""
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
            result = hosts.Hosts(mm).list()
        finally:
            mm.close()

    assert len(result) == 2
    names = [h.name for h in result]
    assert "h1" in names
    assert "h2" in names


def test_host_missing_returns_none():
    """Hosts.get() returns None when the requested host is not found.

    Maps to: test_get_hosts_single_missing
    """
    with testing.FakeMinimega(hosts=["host1"]) as fake:
        fake.on("host", [testing.resp("host1")])  # empty table
        mm = fake.connect()
        try:
            result = hosts.Hosts(mm).get("missing")
        finally:
            mm.close()

    assert result is None


def test_host_hit():
    """Hosts.get() returns the matching host by name.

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
            result = hosts.Hosts(mm).get("host1")
        finally:
            mm.close()

    assert result is not None
    assert result.name == "host1"
    assert result.cpus == 8


# ---------------------------------------------------------------------------
# Host.cpu_commit_ratio of a listed host
# ---------------------------------------------------------------------------


def test_cpu_commit_ratio():
    """Host.cpu_commit_ratio of a listed host is committed_vcpus / host_cpus.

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
        with fake.connect() as mm:
            ratio = mm.hosts.get("host1").cpu_commit_ratio

    assert ratio == 0.5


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
            result = hosts.Hosts(mm).mesh_size()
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
                hosts.Hosts(mm).mesh_size()
        finally:
            mm.close()


# ---------------------------------------------------------------------------
# history
# ---------------------------------------------------------------------------


def test_history_returns_per_host_lines():
    """Hosts.command_history() returns non-blank lines keyed by host.

    New behavior test.
    """
    with testing.FakeMinimega(hosts=["host1"]) as fake:
        fake.on("history", [testing.resp("host1", response="vm info\n\nhost\n")])
        mm = fake.connect()
        try:
            result = hosts.Hosts(mm).command_history()
        finally:
            mm.close()

    assert "host1" in result
    assert result["host1"] == ["vm info", "host"]


def test_history_empty():
    """Hosts.command_history() handles empty response text."""
    with testing.FakeMinimega(hosts=["host1"]) as fake:
        fake.on("history", [testing.resp("host1", response="")])
        mm = fake.connect()
        try:
            result = hosts.Hosts(mm).command_history()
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


# ---------------------------------------------------------------------------
# set_group_perms (maps to test_set_group_perms_success / _failure)
# ---------------------------------------------------------------------------


def test_set_group_perms_success():
    """set_group_perms returns True when shell chmod succeeds.

    Maps to: test_set_group_perms_success
    """
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.ok(re.compile(r"shell chmod.*"))
        mm = fake.connect()
        try:
            result = mm.hosts.set_group_perms("/tmp/mm/subdir", base_dir="/tmp/mm")
        finally:
            mm.close()

    assert result is True


def test_set_group_perms_failure():
    """set_group_perms returns False when any host reports an error.

    Maps to: test_set_group_perms_failure
    """
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.on(
            re.compile(r"shell chmod.*"),
            [testing.resp("h1", error="permission denied")],
        )
        mm = fake.connect(raise_errors=False)
        try:
            result = mm.hosts.set_group_perms("/tmp/mm/subdir", base_dir="/tmp/mm")
        finally:
            mm.close()

    assert result is False


def test_set_group_perms_relative_path():
    """set_group_perms resolves a relative path against base_dir."""
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.ok(re.compile(r"shell chmod.*"))
        mm = fake.connect()
        try:
            result = mm.hosts.set_group_perms("subdir", base_dir="/tmp/mm")
        finally:
            mm.close()

    # The command received must include the absolute path
    assert fake.calls(re.compile(r"shell chmod.*")) == [
        "shell chmod g=u -R -- /tmp/mm/subdir"
    ]
    assert result is True


# ---------------------------------------------------------------------------
# kill (maps to test_ns_kill_processes_success / _status_1_returns_false)
# ---------------------------------------------------------------------------


def test_kill_success():
    """kill returns True when pkill succeeds.

    Maps to: test_ns_kill_processes_success
    """
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.ok(re.compile(r"ns run shell.*pkill.*"))
        mm = fake.connect()
        try:
            result = mm.hosts.kill("script.py")
        finally:
            mm.close()

    assert result is True


def test_kill_status_1_returns_false():
    """kill returns False when pkill exits with status 1 (no process matched).

    Maps to: test_ns_kill_processes_status_1_returns_false
    """
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.on(
            re.compile(r"ns run shell.*pkill.*"),
            [testing.resp("h1", error="exit status 1")],
        )
        mm = fake.connect(raise_errors=True)
        try:
            result = mm.hosts.kill("script.py")
        finally:
            mm.close()

    assert result is False


def test_kill_reraises_other_errors():
    """kill re-raises minimega errors that aren't status 1."""
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.on(
            re.compile(r"ns run shell.*pkill.*"),
            [testing.resp("h1", error="connection refused")],
        )
        mm = fake.connect(raise_errors=True)
        try:
            with pytest.raises(_bindings.Error, match="connection refused"):
                mm.hosts.kill("script.py")
        finally:
            mm.close()


def test_kill_reports_a_failure_hidden_behind_a_no_match():
    # One host found nothing; another failed: the failure is not swallowed.
    with testing.FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on(
            re.compile(r"ns run shell.*pkill.*"),
            [
                testing.resp("h1", error="exit status 1"),
                testing.resp("h2", error="permission denied"),
            ],
        )
        with fake.connect() as mm:
            with pytest.raises(_bindings.Error, match="h2: permission denied"):
                mm.hosts.kill("script.py")


def test_kill_ignores_raise_errors_off():
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.on(
            re.compile(r"ns run shell.*pkill.*"),
            [testing.resp("h1", error="permission denied")],
        )
        with fake.connect(raise_errors=False) as mm:
            with pytest.raises(_bindings.Error, match="permission denied"):
                mm.hosts.kill("script.py")


def test_kill_and_set_group_perms_quote_their_argument(tmp_path):
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.ok(re.compile(r"ns run .*"), re.compile(r"shell .*"))
        with fake.connect() as mm:
            mm.hosts.kill(r"worker\.py")
            mm.hosts.set_group_perms("/tmp/job#1 x")
    assert fake.commands[1:] == [
        r'ns run shell /usr/bin/pkill -f -- "worker\\.py"',
        'shell chmod g=u -R -- "/tmp/job#1 x"',
    ]


def test_mesh_run_runs_the_local_member_of_a_mixed_list():
    with testing.FakeMinimega(hosts=["here"]) as fake:
        fake.ok("mesh status")
        fake.on("shell uptime", [testing.resp("here", response="up")])
        fake.on("mesh send peer shell uptime", [testing.resp("peer", response="up")])
        with fake.connect() as mm:
            resps = mm.hosts.mesh_run("here,peer", "uptime")
    assert [r["Host"] for r in resps] == ["here", "peer"]


def test_mesh_run_runs_tap_commands_on_each_host():
    # phenix-apps' mgmt_tap creates and deletes host taps this way.
    tap = "create 100 bridge mega_bridge ip 10.0.0.1/24 mgmt0"
    with testing.FakeMinimega(hosts=["here"]) as fake:
        fake.ok("mesh status", f"tap {tap}")
        fake.on(f"mesh send peer tap {tap}", [testing.resp("peer")])
        with fake.connect(namespace="exp") as mm:
            resps = mm.hosts.mesh_run("here,peer", tap, kind="tap")
    assert [r["Host"] for r in resps] == ["here", "peer"]
    sent = [r for r in fake.requests if "tap" in r.command]
    assert [(r.command, r.namespace) for r in sent] == [
        (f"tap {tap}", "exp"),
        (f"mesh send peer tap {tap}", "exp"),
    ]


@pytest.mark.parametrize("raise_errors", [True, False])
def test_mesh_run_still_reaches_the_peers_when_the_local_run_fails(raise_errors):
    with testing.FakeMinimega(hosts=["here"]) as fake:
        fake.ok("mesh status")
        fake.on("shell false", [testing.resp("here", error="exit status 1")])
        fake.on("mesh send peer shell false", [testing.resp("peer", error="boom")])
        with fake.connect(raise_errors=raise_errors) as mm:
            if raise_errors:
                # both hosts' errors, after both ran
                with pytest.raises(
                    _bindings.Error, match="here.*exit status 1.*peer.*boom"
                ):
                    mm.hosts.mesh_run("here,peer", "false")
            else:
                resps = mm.hosts.mesh_run("here,peer", "false")
                assert {r["Host"]: r["Error"] for r in resps} == {
                    "here": "exit status 1",
                    "peer": "boom",
                }
    assert "mesh send peer shell false" in fake.commands


# ---------------------------------------------------------------------------
# mesh_run
# ---------------------------------------------------------------------------


def test_mesh_run_local_uses_shell(monkeypatch):
    """mesh_run runs locally when the only host is this machine.

    New behavior test.
    """

    with testing.FakeMinimega(hosts=["myhost"]) as fake:
        fake.ok(re.compile(r"shell .*"), "mesh status")
        mm = fake.connect()
        try:
            mm.hosts.mesh_run(["myhost"], "my-command", kind="shell")
        finally:
            mm.close()

    # Command sent to minimega was "shell my-command", NOT "mesh send ..."
    assert any(c == "shell my-command" for c in fake.commands), fake.commands


def test_mesh_run_uses_the_daemons_host_name_not_this_processs(monkeypatch):
    # Python in a container, minimega on "node1": node1 is local.
    monkeypatch.setattr("socket.gethostname", lambda: "controller")
    with testing.FakeMinimega(hosts=["node1"]) as fake:
        fake.ok(re.compile(r"shell .*"), "mesh status")
        with fake.connect() as mm:
            mm.hosts.mesh_run(["node1"], "uptime")
    assert fake.commands[-1] == "shell uptime"
    assert not fake.calls(re.compile(r"mesh send .*"))


def test_mesh_run_local_uses_background(monkeypatch):
    """mesh_run uses background locally when kind='background'."""

    with testing.FakeMinimega(hosts=["myhost"]) as fake:
        fake.ok(re.compile(r"background .*"), "mesh status")
        mm = fake.connect()
        try:
            mm.hosts.mesh_run(["myhost"], "my-command", kind="background")
        finally:
            mm.close()

    assert any(c == "background my-command" for c in fake.commands), fake.commands


def test_mesh_run_remote_uses_mesh_send(monkeypatch):
    """mesh_run uses mesh send when the host is not this machine.

    New behavior test.
    """

    with testing.FakeMinimega(hosts=["localnode"]) as fake:
        fake.ok(re.compile(r"mesh send .*"), "mesh status")
        mm = fake.connect()
        try:
            mm.hosts.mesh_run(["remotehost"], "my-command", kind="shell")
        finally:
            mm.close()

    assert any(c == "mesh send remotehost shell my-command" for c in fake.commands), (
        fake.commands
    )


def test_mesh_run_bad_kind_raises_value_error():
    """mesh_run raises ValueError for unknown kinds.

    New behavior test.
    """
    with testing.FakeMinimega() as fake:
        mm = fake.connect()
        try:
            with pytest.raises(ValueError, match="kind"):
                mm.hosts.mesh_run(["h1"], "cmd", kind="exec")
        finally:
            mm.close()


def test_mesh_run_bad_token_raises_value_error():
    """mesh_run raises ValueError when a host name contains invalid characters.

    New behavior test.
    """
    with testing.FakeMinimega() as fake:
        mm = fake.connect()
        try:
            with pytest.raises(ValueError):
                mm.hosts.mesh_run(["bad host"], "cmd", kind="shell")
        finally:
            mm.close()


def test_mesh_run_all_string(monkeypatch):
    """mesh_run passes 'all' to mesh send for the string 'all'."""

    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.ok(re.compile(r"mesh send .*"), "mesh status")
        mm = fake.connect()
        try:
            mm.hosts.mesh_run("all", "my-command", kind="shell")
        finally:
            mm.close()

    assert any("mesh send all shell my-command" == c for c in fake.commands), (
        fake.commands
    )


def test_set_group_perms_asks_minimega_for_its_base():
    """Without base_dir, a relative path is resolved against minimega's -base."""
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.ok(re.compile(r"shell chmod.*"))
        with fake.connect() as mm:
            assert mm.hosts.set_group_perms("subdir") is True
        base = fake.base_dir
    assert f"shell chmod g=u -R -- {base}/subdir" in fake.commands
