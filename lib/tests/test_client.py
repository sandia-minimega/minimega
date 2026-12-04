# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Tests for minimega.client.

Source: FIREWHEEL: src/firewheel/tests/unit/lib/test_lib_minimega_api.py (rev d1625a7)
Covers: connect, check_version, errors_as_rows, plus new behaviors.
"""

import logging
import subprocess
import sys
import time
from pathlib import Path
from typing import Final
from unittest.mock import Mock

import pytest

from minimega import _bindings, client, responses, testing

LIB: Final[Path] = Path(__file__).resolve().parents[1]

# ---------------------------------------------------------------------------
# connect: missing / unconnectable socket
# ---------------------------------------------------------------------------


def test_connect_raises_file_not_found(tmp_path):
    """connect raises FileNotFoundError when the socket does not exist.

    Maps to: test_init_raises_when_socket_missing
    """
    missing = str(tmp_path / "minimega")
    with pytest.raises(FileNotFoundError):
        client.connect(socket_path=missing, check_version=False)


def test_connect_raises_oserror_on_bad_socket(tmp_path):
    """connect raises OSError when the path exists but is not a socket.

    Maps to: test_init_raises_on_minimega_connection_failure
    """
    # A regular file is not a socket — the OS will refuse the connect.
    p = tmp_path / "minimega"
    p.write_bytes(b"")
    with pytest.raises(OSError):
        client.connect(socket_path=str(p), check_version=False)


def test_connect_no_check_version_returns_client():
    """connect(check_version=False) returns a client without calling version."""
    with testing.FakeMinimega() as fake:
        mm = client.connect(fake.base_dir, check_version=False)
        mm.close()
    assert "version" not in fake.commands


def test_connect_success():
    """connect returns a working client for FakeMinimega."""
    with testing.FakeMinimega() as fake:
        mm = client.connect(fake.base_dir, version_timeout=1.0)
        mm.close()
    assert "version" in fake.commands


# ---------------------------------------------------------------------------
# connect: timeout retry
# ---------------------------------------------------------------------------


def test_connect_raises_timeout_after_all_retries(clock):
    """connect raises TimeoutError when every version check times out.

    Maps to: test_init_raises_timeout_from_check_version
    """
    with testing.FakeMinimega() as fake:

        def slow_reply(cmd, m):
            time.sleep(0.5)  # longer than version_timeout
            return [testing.resp(h, response=fake.version) for h in fake.hosts]

        fake.on("version", slow_reply)
        with pytest.raises(TimeoutError):
            client.connect(
                fake.base_dir,
                version_timeout=0.1,
                retries=2,
                retry_delay=0.1,
            )
    # the backoff was recorded on the fake clock (one sleep between retries)
    assert len(clock.sleeps) >= 1


def test_connect_timeout_retry_then_success(clock):
    """connect retries on timeout and returns a client if a later attempt succeeds."""
    calls = {"n": 0}
    with testing.FakeMinimega() as fake:

        def maybe_slow(cmd, m):
            calls["n"] += 1
            if calls["n"] == 1:
                time.sleep(0.5)  # first attempt: triggers socket timeout
            return [testing.resp(h, response=fake.version) for h in fake.hosts]

        fake.on("version", maybe_slow)
        mm = client.connect(
            fake.base_dir,
            version_timeout=0.1,
            retries=3,
            retry_delay=0.1,
        )
        mm.close()
    assert calls["n"] >= 2
    assert len(clock.sleeps) >= 1


# ---------------------------------------------------------------------------
# connect: socket timeout restored after version check
# ---------------------------------------------------------------------------


def test_socket_timeout_restored_to_timeout():
    """The socket timeout is set back to `timeout` after the version check."""
    with testing.FakeMinimega() as fake:
        mm = client.connect(fake.base_dir, timeout=5.0, version_timeout=1.0)
        try:
            assert mm._socket.gettimeout() == 5.0
        finally:
            mm.close()


def test_socket_timeout_none_after_version_check():
    """timeout=None leaves the socket blocking after the version check."""
    with testing.FakeMinimega() as fake:
        mm = client.connect(fake.base_dir, timeout=None, version_timeout=1.0)
        try:
            assert mm._socket.gettimeout() is None
        finally:
            mm.close()


# ---------------------------------------------------------------------------
# check_version
# ---------------------------------------------------------------------------


def test_check_version_ok():
    """check_version returns True when minimega reports the bindings version."""
    with testing.FakeMinimega() as fake:
        mm = fake.connect()
        try:
            assert client.check_version(mm) is True
        finally:
            mm.close()


def test_check_version_mismatch_returns_false():
    """check_version returns False when minimega reports a different version."""
    with testing.FakeMinimega(version="minimega different-version") as fake:
        mm = fake.connect()
        try:
            assert client.check_version(mm) is False
        finally:
            mm.close()


# ---------------------------------------------------------------------------
# connect: version mismatch logs warning, does not print
# ---------------------------------------------------------------------------


def test_version_mismatch_logs_warning_no_print(caplog, capsys):
    """A version mismatch logs a warning and does not print to stdout/stderr."""
    with testing.FakeMinimega(version="minimega other-version") as fake:
        with caplog.at_level(logging.WARNING, logger="minimega.client"):
            mm = client.connect(fake.base_dir, version_timeout=1.0)
        mm.close()
    # At least one warning mentioning 'version'
    assert any("version" in r.message.lower() for r in caplog.records), (
        f"no version warning in {caplog.records!r}"
    )
    out, err = capsys.readouterr()
    assert out == ""
    assert err == ""


# ---------------------------------------------------------------------------
# errors_as_rows
# ---------------------------------------------------------------------------


def test_errors_as_rows_returns_errors_as_rows_inside_the_block():
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc clients", [testing.resp("h1", error="no client")])
        with fake.connect(raise_errors=True) as mm:
            with client.errors_as_rows(mm):
                assert responses.errors(mm.cc_clients()) == {"h1": "no client"}
            with pytest.raises(_bindings.Error, match="no client"):
                mm.cc_clients()
            with pytest.raises(RuntimeError, match="boom"):
                with client.errors_as_rows(mm):
                    raise RuntimeError("boom")
            with pytest.raises(_bindings.Error, match="no client"):
                mm.cc_clients()
            assert mm._raise_errors is True


def test_errors_as_rows_does_not_affect_other_threads():
    # Thread A sits inside errors_as_rows; thread B on the same connection
    # must still raise, and A's exit must not change B's setting.
    import threading

    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc clients", [testing.resp("h1", error="no client")])
        with fake.connect(raise_errors=True) as mm:
            inside, done = threading.Event(), threading.Event()

            def quiet():
                with client.errors_as_rows(mm):
                    inside.set()
                    done.wait(5)

            t = threading.Thread(target=quiet)
            t.start()
            try:
                # Otherwise the check below would pass without A ever having
                # suspended raising.
                assert inside.wait(5), "thread A never entered errors_as_rows()"
                with pytest.raises(_bindings.Error):
                    mm.cc_clients()
            finally:
                done.set()
                t.join(5)
            assert not t.is_alive()
            with pytest.raises(_bindings.Error):
                mm.cc_clients()


# ---------------------------------------------------------------------------
# No global side effects
# ---------------------------------------------------------------------------


def test_no_global_side_effects():
    """Importing minimega and submodules has no global side effects.

    New behavior: the library must not set the multiprocessing start method,
    print to stdout, or add root logging handlers.
    """
    code = ";".join(
        [
            "import sys",
            f"sys.path.insert(0, {str(LIB)!r})",
            "import multiprocessing, logging",
            "before = multiprocessing.get_start_method(allow_none=True)",
            "import minimega",
            "import minimega.client",
            "import minimega.vms",
            "import minimega.hosts",
            "import minimega.cli",
            "import minimega.responses",
            "import minimega.util",
            "import minimega.cc",
            "import minimega.files",
            "import minimega.testing",
            "import minimega.values",
            "after = multiprocessing.get_start_method(allow_none=True)",
            "assert before == after, f'start method changed: {before!r} -> {after!r}'",
            "root = logging.getLogger()",
            "assert not root.handlers, f'new handlers: {root.handlers!r}'",
        ]
    )
    result = subprocess.run(
        [sys.executable, "-I", "-c", code],
        capture_output=True,
        text=True,
        timeout=15,
    )
    assert result.returncode == 0, f"subprocess failed: {result.stderr}"
    assert result.stdout == "", f"unexpected stdout: {result.stdout!r}"


# ---------------------------------------------------------------------------
# Generated bindings: warn_version and timeout
# ---------------------------------------------------------------------------


def test_bindings_connect_warn_version_true_prints(capsys):
    """
    _bindings.connect with warn_version=True (default) prints a warning on mismatch.
    """
    with testing.FakeMinimega(version="minimega other-version") as fake:
        mm = _bindings.connect(fake.path, warn_version=True)
        mm.close()
    out, _ = capsys.readouterr()
    assert "WARNING" in out


def test_bindings_connect_warn_version_false_no_print(capsys):
    """_bindings.connect with warn_version=False suppresses the warning."""
    with testing.FakeMinimega(version="minimega other-version") as fake:
        mm = _bindings.connect(fake.path, warn_version=False)
        mm.close()
    out, _ = capsys.readouterr()
    assert out == ""


def test_bindings_connect_timeout_raises_time_out_error():
    """_bindings.connect raises TimeoutError when the server does not answer in time."""
    with testing.FakeMinimega() as fake:

        def slow_version(cmd, m):
            time.sleep(0.5)
            return [testing.resp(h, response=fake.version) for h in fake.hosts]

        fake.on("version", slow_version)
        with pytest.raises(TimeoutError):
            _bindings.connect(fake.path, timeout=0.1)


# ---------------------------------------------------------------------------
# Paths reported by minimega
# ---------------------------------------------------------------------------


def test_args_base_dir_and_files_dir_come_from_minimega():
    with testing.FakeMinimega() as fake:
        fake.on(
            "args",
            [testing.resp("localhost", ["base", "filepath"], [["/b", "/f"]])],
        )
        with fake.connect() as mm:
            assert client.args(mm) == {"base": "/b", "filepath": "/f"}
            assert client.base_dir(mm) == "/b"
            assert client.files_dir(mm) == "/f"


def test_fake_reports_its_own_directories():
    with testing.FakeMinimega() as fake:
        with fake.connect() as mm:
            assert client.base_dir(mm) == fake.base_dir
            assert client.files_dir(mm) == fake.files_dir


def test_old_minimega_without_args():
    """Releases before August 2024 have no args command."""
    with testing.FakeMinimega() as fake:
        fake.on("args", _bindings.Error("invalid command: `args`"))
        with fake.connect() as mm:
            with pytest.raises(_bindings.Error):
                client.args(mm)
            # The command socket is always <base>/minimega.
            assert client.base_dir(mm) == fake.base_dir
            # -filepath may have been set explicitly, so it is not guessed.
            with pytest.raises(_bindings.Error, match="pass files_dir explicitly"):
                client.files_dir(mm)


def test_args_raises_when_minimega_returns_no_table():
    with testing.FakeMinimega() as fake:
        fake.on("args", [testing.resp("localhost")])
        with fake.connect() as mm:
            with pytest.raises(_bindings.Error, match="no arguments"):
                client.args(mm)
            # files_dir does not guess either.
            with pytest.raises(_bindings.Error, match="pass files_dir explicitly"):
                client.files_dir(mm)


def test_connect_closes_the_socket_when_the_version_check_fails():
    with testing.FakeMinimega() as fake:
        fake.on("version", RuntimeError("namespace gone"))
        opened = []
        real = _bindings.minimega

        class Recording(real):
            def __init__(self, *a, **kw):
                super().__init__(*a, **kw)
                opened.append(self)

        client._bindings.minimega = Recording
        try:
            with pytest.raises(_bindings.Error, match="namespace gone"):
                client.connect(fake.base_dir, retries=3)
        finally:
            client._bindings.minimega = real
    # Not a timeout, so it is not retried, and the socket is closed.
    assert len(opened) == 1
    assert opened[0]._socket.fileno() == -1


def test_namespace_binds_commands_to_the_namespace():
    with testing.FakeMinimega() as fake:
        fake.on("vm info", [testing.resp("localhost")])
        with fake.connect() as mm:
            with mm.namespace("exp") as ns:
                ns.vm_info()
            mm.vm_info()
    assert [r.namespace for r in fake.requests[-2:]] == ["exp", None]


def test_check_version_is_false_when_no_host_answers():
    with testing.FakeMinimega() as fake:
        fake.on("version", [])
        with fake.connect() as mm:
            assert client.check_version(mm) is False


def test_a_streamed_error_leaves_nothing_for_the_next_command():
    # The first message fails; the later ones must not answer the next command.
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.on(
            "read x",
            testing.Stream(
                [
                    [testing.resp("h1", error="bad line")],
                    [testing.resp("h1", response="late")],
                ]
            ),
        )
        fake.on("version", [testing.resp("h1", response="next")])
        with fake.connect() as mm:
            with pytest.raises(_bindings.Error, match="bad line"):
                mm.read("x")
            assert mm.moreResponses is False
            assert [r["Response"] for r in mm.version()] == ["next"]


def test_a_send_timeout_closes_the_connection():
    with testing.FakeMinimega() as fake:
        with fake.connect() as mm:
            real = mm._socket
            mm._socket = Mock(wraps=real, sendall=Mock(side_effect=TimeoutError()))
            with pytest.raises(TimeoutError):
                mm.version()
            mm._socket.close.assert_called_once()
            real.close()


def test_namespace_copies_share_the_pending_reply():
    # A copy must see that the parent's streamed reply is unread, rather than
    # sending a command whose reply would be mixed up with it.
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.on("vm info", testing.Stream([[testing.resp("h1")], [testing.resp("h1")]]))
        with fake.connect() as mm:
            mm.vm_info()
            with mm.namespace("other") as ns:
                assert ns.moreResponses is True
                with pytest.raises(_bindings.Error, match="more responses"):
                    ns.version()
                minimega_discard = _bindings.discard
                minimega_discard(ns)  # the copy can drain it...
            assert mm.moreResponses is False  # ...and the parent sees that
            assert mm.version()


def test_call_keeps_a_streamed_reply_together_across_threads(monkeypatch):
    # Thread A reads a two-message reply with call(). Thread B sends a command
    # in between; it must wait for A's reply to be read, not fail or take it.
    import threading
    import time

    between = threading.Event()
    real_read_all = client.responses.read_all

    def slow_read_all(mm, first):
        between.set()  # A has its first message; the second is still unread
        time.sleep(0.3)
        return real_read_all(mm, first)

    monkeypatch.setattr(client.responses, "read_all", slow_read_all)
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.on(
            "vm info",
            testing.Stream(
                [
                    [testing.vm_info_rows("h1", {"name": "a"})],
                    [testing.vm_info_rows("h1", {"name": "b"})],
                ]
            ),
        )
        with fake.connect() as mm:
            out = {}

            def other():
                between.wait(5)
                try:
                    out["b"] = mm.version()[0]["Response"]
                except Exception as exc:
                    out["b"] = exc

            t = threading.Thread(target=other)
            t.start()
            names = [
                row[1] for r in client.call(mm, mm.vm_info) for row in r["Tabular"]
            ]
            t.join(5)
    assert names == ["a", "b"]
    assert out["b"] == fake.version, out
