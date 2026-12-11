# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Tests for minimega.cli.

Source: FIREWHEEL: src/firewheel/tests/unit/lib/test_lib_minimega_api.py (rev d1625a7)
Covers: run, run_script, count_started_background, ns_kill, set_group_perms, mesh_run.
"""

import re
import subprocess
from unittest.mock import MagicMock, patch

import pytest

from minimega import _bindings, cli, testing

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
            result = cli.set_group_perms(mm, "/tmp/mm/subdir", base_dir="/tmp/mm")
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
            result = cli.set_group_perms(mm, "/tmp/mm/subdir", base_dir="/tmp/mm")
        finally:
            mm.close()

    assert result is False


def test_set_group_perms_relative_path():
    """set_group_perms resolves a relative path against base_dir."""
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.ok(re.compile(r"shell chmod.*"))
        mm = fake.connect()
        try:
            result = cli.set_group_perms(mm, "subdir", base_dir="/tmp/mm")
        finally:
            mm.close()

    # The command received must include the absolute path
    assert fake.calls(re.compile(r"shell chmod.*")) == [
        "shell chmod g=u -R -- /tmp/mm/subdir"
    ]
    assert result is True


# ---------------------------------------------------------------------------
# ns_kill (maps to test_ns_kill_processes_success / _status_1_returns_false)
# ---------------------------------------------------------------------------


def test_ns_kill_success():
    """ns_kill returns True when pkill succeeds.

    Maps to: test_ns_kill_processes_success
    """
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.ok(re.compile(r"ns run shell.*pkill.*"))
        mm = fake.connect()
        try:
            result = cli.ns_kill(mm, "script.py")
        finally:
            mm.close()

    assert result is True


def test_ns_kill_status_1_returns_false():
    """ns_kill returns False when pkill exits with status 1 (no process matched).

    Maps to: test_ns_kill_processes_status_1_returns_false
    """
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.on(
            re.compile(r"ns run shell.*pkill.*"),
            [testing.resp("h1", error="exit status 1")],
        )
        mm = fake.connect(raise_errors=True)
        try:
            result = cli.ns_kill(mm, "script.py")
        finally:
            mm.close()

    assert result is False


def test_ns_kill_reraises_other_errors():
    """ns_kill re-raises minimega errors that aren't status 1."""
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.on(
            re.compile(r"ns run shell.*pkill.*"),
            [testing.resp("h1", error="connection refused")],
        )
        mm = fake.connect(raise_errors=True)
        try:
            with pytest.raises(_bindings.Error, match="connection refused"):
                cli.ns_kill(mm, "script.py")
        finally:
            mm.close()


def test_ns_kill_reports_a_failure_hidden_behind_a_no_match():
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
                cli.ns_kill(mm, "script.py")


def test_ns_kill_ignores_raise_errors_off():
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.on(
            re.compile(r"ns run shell.*pkill.*"),
            [testing.resp("h1", error="permission denied")],
        )
        with fake.connect(raise_errors=False) as mm:
            with pytest.raises(_bindings.Error, match="permission denied"):
                cli.ns_kill(mm, "script.py")


def test_ns_kill_and_set_group_perms_quote_their_argument(tmp_path):
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.ok(re.compile(r"ns run .*"), re.compile(r"shell .*"))
        with fake.connect() as mm:
            cli.ns_kill(mm, r"worker\.py")
            cli.set_group_perms(mm, "/tmp/job#1 x")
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
            resps = cli.mesh_run(mm, "here,peer", "uptime")
    assert [r["Host"] for r in resps] == ["here", "peer"]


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
                    cli.mesh_run(mm, "here,peer", "false")
            else:
                resps = cli.mesh_run(mm, "here,peer", "false")
                assert {r["Host"]: r["Error"] for r in resps} == {
                    "here": "exit status 1",
                    "peer": "boom",
                }
    assert "mesh send peer shell false" in fake.commands


# ---------------------------------------------------------------------------
# run / _command (maps to test_run_cmd)
# ---------------------------------------------------------------------------


def test_run_builds_command_with_base_dir():
    """run passes -base=<base_dir> before -e when base_dir is given.

    Maps to: test_run_cmd
    """
    captured = {}

    def fake_run(cmd, **kwargs):
        captured["cmd"] = cmd
        m = MagicMock()
        m.stdout = b"output"
        return m

    with patch("minimega.cli.subprocess.run", side_effect=fake_run):
        result = cli.run(
            ["vm", "info"],
            minimega_bin="/opt/minimega/bin/minimega",
            base_dir="/tmp/mm",
        )

    assert result == "output"
    assert captured["cmd"] == [
        "/opt/minimega/bin/minimega",
        "-base=/tmp/mm",
        "-e",
        "vm",
        "info",
    ]


def test_run_builds_command_without_base_dir():
    """run does not include -base when base_dir is None.

    Maps to: test_run_cmd (no-base-dir variant)
    """
    captured = {}

    def fake_run(cmd, **kwargs):
        captured["cmd"] = cmd
        m = MagicMock()
        m.stdout = b"output"
        return m

    with patch("minimega.cli.subprocess.run", side_effect=fake_run):
        result = cli.run(
            ["vm", "info"],
            minimega_bin="/opt/minimega/bin/minimega",
        )

    assert captured["cmd"] == ["/opt/minimega/bin/minimega", "-e", "vm", "info"]
    assert result == "output"


# ---------------------------------------------------------------------------
# run_script (maps to test_run_minimega_script_raises_*)
# ---------------------------------------------------------------------------


def test_run_script_raises_called_process_error(tmp_path):
    """run_script propagates CalledProcessError from subprocess.

    Maps to: test_run_minimega_script_raises_calledprocesserror
    """
    script = tmp_path / "launch.mm"
    script.write_text("vm info", encoding="utf-8")

    with patch(
        "minimega.cli.subprocess.run",
        side_effect=subprocess.CalledProcessError(1, ["minimega"]),
    ):
        with pytest.raises(subprocess.CalledProcessError):
            cli.run_script(script)


def test_run_script_raises_oserror(tmp_path):
    """run_script propagates OSError when the binary cannot be started.

    Maps to: test_run_minimega_script_raises_oserror
    """
    script = tmp_path / "launch.mm"
    script.write_text("vm info", encoding="utf-8")

    with patch(
        "minimega.cli.subprocess.run",
        side_effect=OSError("cannot launch"),
    ):
        with pytest.raises(OSError):
            cli.run_script(script)


def test_run_script_includes_read_command():
    """run_script passes 'read <path>' to minimega -e."""
    captured = {}

    def fake_run(cmd, **kwargs):
        captured["cmd"] = cmd
        m = MagicMock()
        m.stdout = ""
        m.stderr = ""
        m.returncode = 0
        return m

    with patch("minimega.cli.subprocess.run", side_effect=fake_run):
        cli.run_script("scripts/launch.mm")

    # the whole command line is one argument after -e
    assert captured["cmd"][-2:] == ["-e", "read scripts/launch.mm"]


# ---------------------------------------------------------------------------
# count_started_background
# ---------------------------------------------------------------------------


def test_count_started_background_zero():
    """count_started_background returns 0 for output with no background lines."""
    assert cli.count_started_background("vm launched\nok") == 0


def test_count_started_background_one():
    """count_started_background counts one Started background process line."""
    out = "other line\nStarted background process with id 42\ndone"
    assert cli.count_started_background(out) == 1


def test_count_started_background_many():
    """count_started_background counts multiple background process lines."""
    out = "\n".join(
        [
            "Started background process with id 1",
            "other",
            "Started background process with id 2",
            "Started background process with id 3",
        ]
    )
    assert cli.count_started_background(out) == 3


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
            cli.mesh_run(mm, ["myhost"], "my-command", kind="shell")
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
            cli.mesh_run(mm, ["node1"], "uptime")
    assert fake.commands[-1] == "shell uptime"
    assert not fake.calls(re.compile(r"mesh send .*"))


def test_mesh_run_local_uses_background(monkeypatch):
    """mesh_run uses background locally when kind='background'."""

    with testing.FakeMinimega(hosts=["myhost"]) as fake:
        fake.ok(re.compile(r"background .*"), "mesh status")
        mm = fake.connect()
        try:
            cli.mesh_run(mm, ["myhost"], "my-command", kind="background")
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
            cli.mesh_run(mm, ["remotehost"], "my-command", kind="shell")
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
                cli.mesh_run(mm, ["h1"], "cmd", kind="exec")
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
                cli.mesh_run(mm, ["bad host"], "cmd", kind="shell")
        finally:
            mm.close()


def test_mesh_run_all_string(monkeypatch):
    """mesh_run passes 'all' to mesh send for the string 'all'."""

    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.ok(re.compile(r"mesh send .*"), "mesh status")
        mm = fake.connect()
        try:
            cli.mesh_run(mm, "all", "my-command", kind="shell")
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
            assert cli.set_group_perms(mm, "subdir") is True
        base = fake.base_dir
    assert f"shell chmod g=u -R -- {base}/subdir" in fake.commands


@pytest.mark.parametrize(
    ("name", "sent"),
    [
        ("scripts/plain.mm", "read scripts/plain.mm"),
        ("scripts/my script.mm", 'read "scripts/my script.mm"'),
        ("scripts/a#b.mm", 'read "scripts/a#b.mm"'),
    ],
)
def test_run_script_sends_the_path_as_one_argument(name, sent):
    captured = {}

    def fake_run(cmd, **_kwargs):
        captured["cmd"] = cmd
        return MagicMock(stdout="", stderr="", returncode=0)

    with patch("minimega.cli.subprocess.run", side_effect=fake_run):
        cli.run_script(name)
    assert captured["cmd"][-2:] == ["-e", sent]
