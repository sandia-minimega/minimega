# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Tests for connecting: minimega.connect() and the connection's own helpers
(check_version, flags, base_dir, files_dir, errors_as_rows and the private
_call the helper modules use).

Ported from FIREWHEEL's test_lib_minimega_api.py (revision d1625a7), in
https://github.com/sandialabs/firewheel/tree/main/src/firewheel/tests/unit/lib/
"""

import contextlib
import inspect
import logging
import subprocess
import sys
import time
from pathlib import Path
from typing import Final
from unittest.mock import Mock

import pytest

import minimega
from minimega import _bindings, responses, testing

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
        minimega.connect(missing, check_version=False)


def test_connect_raises_oserror_on_bad_socket(tmp_path):
    """connect raises OSError when the path exists but is not a socket.

    Maps to: test_init_raises_on_minimega_connection_failure
    """
    # A regular file is not a socket — the OS will refuse the connect.
    p = tmp_path / "minimega"
    p.write_bytes(b"")
    with pytest.raises(OSError):
        minimega.connect(str(p), check_version=False)


def test_connect_no_check_version_returns_client():
    """connect(check_version=False) returns a client without calling version."""
    with testing.FakeMinimega() as fake:
        mm = minimega.connect(fake.path, check_version=False)
        mm.close()
    assert "version" not in fake.commands


def test_connect_success():
    """connect returns a working client for FakeMinimega."""
    with testing.FakeMinimega() as fake:
        mm = minimega.connect(fake.path, version_timeout=1.0)
        mm.close()
    assert "version" in fake.commands


# ---------------------------------------------------------------------------
# connect: timeout retry
# ---------------------------------------------------------------------------


def test_connect_raises_timeout_after_all_retries(clock):
    """connect raises TimeoutError when every version check times out.

    Maps to: test_init_raises_timeout_from_check_version
    """
    import threading

    release = threading.Event()
    with testing.FakeMinimega() as fake:

        def slow_reply(cmd, m):
            # held past version_timeout; released once the test is done
            release.wait(5)
            return [testing.resp(h, response=fake.version) for h in fake.hosts]

        fake.on("version", slow_reply)
        try:
            with pytest.raises(TimeoutError):
                minimega.connect(
                    fake.path,
                    version_timeout=0.1,
                    retries=2,
                    retry_delay=0.1,
                )
        finally:
            release.set()
        # each attempt reached the fake (requests are recorded on receipt)
        assert fake.calls("version") == ["version", "version"]
    # one backoff, between the two attempts, on the fake clock
    assert len(clock.sleeps) == 1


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
        mm = minimega.connect(
            fake.path,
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
        mm = minimega.connect(fake.path, timeout=5.0, version_timeout=1.0)
        try:
            assert mm._socket.gettimeout() == 5.0
        finally:
            mm.close()


def test_socket_timeout_none_after_version_check():
    """timeout=None leaves the socket blocking after the version check."""
    with testing.FakeMinimega() as fake:
        mm = minimega.connect(fake.path, timeout=None, version_timeout=1.0)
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
            assert mm.check_version() is True
        finally:
            mm.close()


def test_check_version_mismatch_returns_false():
    """check_version returns False when minimega reports a different version."""
    with testing.FakeMinimega(version="minimega different-version") as fake:
        mm = fake.connect()
        try:
            assert mm.check_version() is False
        finally:
            mm.close()


# ---------------------------------------------------------------------------
# connect: version mismatch logs warning, does not print
# ---------------------------------------------------------------------------


def test_version_mismatch_logs_warning_no_print(caplog, capsys):
    """A version mismatch logs a warning and does not print to stdout/stderr."""
    with testing.FakeMinimega(version="minimega other-version") as fake:
        with caplog.at_level(logging.WARNING, logger="minimega._bindings"):
            mm = minimega.connect(fake.path, version_timeout=1.0)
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
            with mm.errors_as_rows():
                assert responses.errors(mm.cc_clients()) == {"h1": "no client"}
            with pytest.raises(_bindings.Error, match="no client"):
                mm.cc_clients()
            with pytest.raises(RuntimeError, match="boom"):
                with mm.errors_as_rows():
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
                with mm.errors_as_rows():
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
            # -I ignores PYTHONPATH and user site-packages; keep the parent's
            # path, so the dependencies are found however they are installed.
            f"sys.path[:0] = {[str(LIB), *sys.path]!r}",
            "import multiprocessing, logging",
            "before = multiprocessing.get_start_method(allow_none=True)",
            "import minimega",
            "import minimega.vms",
            "import minimega.hosts",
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
# warn_version, positional parameters and timeouts
# ---------------------------------------------------------------------------


def test_warn_version_false_keeps_a_mismatch_quiet(caplog, capsys):
    with testing.FakeMinimega(version="minimega other-version") as fake:
        with caplog.at_level(logging.WARNING, logger="minimega._bindings"):
            mm = minimega.connect(fake.path, warn_version=False)
            assert mm.check_version() is False
            mm.close()
    assert not caplog.records
    assert capsys.readouterr() == ("", "")


def test_connect_keeps_its_positional_parameters():
    # minimega.connect(path, raise_errors, debug, namespace, timeout, warn_version)
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.on("vm info", [testing.resp("h1", error="boom")])
        with minimega.connect(fake.path, False, False, "exp", 5.0, False) as mm:
            assert mm._namespace == "exp" and mm._socket.gettimeout() == 5.0
            assert mm.vm_info()[0]["Error"] == "boom"  # raise_errors=False


def test_bindings_connect_timeout_raises_time_out_error():
    """_bindings.connect raises TimeoutError when the server does not answer in time."""
    with testing.FakeMinimega() as fake:

        def slow_version(cmd, m):
            time.sleep(0.5)
            return [testing.resp(h, response=fake.version) for h in fake.hosts]

        fake.on("version", slow_version)
        with pytest.raises(TimeoutError):
            minimega.connect(fake.path, version_timeout=0.1, retries=1)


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
            assert mm.flags() == {"base": "/b", "filepath": "/f"}
            assert mm.base_dir() == "/b"
            assert mm.files_dir() == "/f"


def test_fake_reports_its_own_directories():
    with testing.FakeMinimega() as fake:
        with fake.connect() as mm:
            assert mm.base_dir() == fake.base_dir
            assert mm.files_dir() == fake.files_dir


def test_old_minimega_without_args():
    """Releases before August 2024 have no args command."""
    with testing.FakeMinimega() as fake:
        fake.on("args", _bindings.Error("invalid command: `args`"))
        with fake.connect() as mm:
            with pytest.raises(_bindings.Error):
                mm.flags()
            # The command socket is always <base>/minimega.
            assert mm.base_dir() == fake.base_dir
            # -filepath may have been set explicitly, so it is not guessed.
            with pytest.raises(_bindings.Error, match="pass files_dir explicitly"):
                mm.files_dir()


@pytest.mark.parametrize("quiet", ["raise_errors_off", "errors_as_rows"])
def test_old_minimega_without_args_when_errors_are_rows(quiet):
    # The error must not be read as an empty table ("no arguments").
    with testing.FakeMinimega() as fake:
        fake.on("args", _bindings.Error("invalid command: `args`"))
        with fake.connect(raise_errors=quiet != "raise_errors_off") as mm:
            with contextlib.ExitStack() as stack:
                if quiet == "errors_as_rows":
                    stack.enter_context(mm.errors_as_rows())
                with pytest.raises(_bindings.Error, match="invalid command"):
                    mm.flags()
                assert mm.base_dir() == fake.base_dir
            with fake.connect(raise_errors=False) as quiet_mm:
                fake.on("args", [testing.resp("localhost", error="permission denied")])
                with pytest.raises(_bindings.Error, match="permission denied"):
                    quiet_mm.base_dir()


def test_bindings_without_an_args_method_fall_back(monkeypatch):
    # Bindings generated from a minimega that has no args command.
    monkeypatch.delattr(_bindings.minimega, "args")
    with testing.FakeMinimega() as fake:
        with fake.connect() as mm:
            assert mm.base_dir() == fake.base_dir
            with pytest.raises(_bindings.Error, match="pass files_dir explicitly"):
                mm.files_dir()
    assert "args" not in fake.commands


def test_args_raises_when_minimega_returns_no_table():
    with testing.FakeMinimega() as fake:
        fake.on("args", [testing.resp("localhost")])
        with fake.connect() as mm:
            with pytest.raises(_bindings.Error, match="no arguments"):
                mm.flags()
            # Only a missing args command falls back; a bad reply is raised.
            with pytest.raises(_bindings.Error, match="no arguments"):
                mm.files_dir()
            with pytest.raises(_bindings.Error, match="no arguments"):
                mm.base_dir()


def test_connect_closes_the_socket_when_the_version_check_fails():
    with testing.FakeMinimega() as fake:
        fake.on("version", RuntimeError("namespace gone"))
        opened = []
        real = _bindings.minimega

        class Recording(real):
            def __init__(self, *a, **kw):
                super().__init__(*a, **kw)
                opened.append(self)

        _bindings.minimega = Recording
        try:
            with pytest.raises(_bindings.Error, match="namespace gone"):
                minimega.connect(fake.path, retries=3)
        finally:
            _bindings.minimega = real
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
            assert mm.check_version() is False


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

    between = threading.Event()
    b_waiting = threading.Event()
    real_read_rest = _bindings.minimega._read_rest

    def read_rest_after_b_waits(mm, first):
        between.set()  # A has its first message; the second is still unread
        assert b_waiting.wait(5), "thread B never tried to take the exchange"
        return real_read_rest(mm, first)

    class Exchange:
        """The connection's exchange lock, noting when B starts waiting."""

        def __init__(self, lock):
            self._lock = lock

        def __enter__(self):
            if threading.current_thread() is other_thread:
                b_waiting.set()
            return self._lock.__enter__()

        def __exit__(self, *exc):
            return self._lock.__exit__(*exc)

    monkeypatch.setattr(_bindings.minimega, "_read_rest", read_rest_after_b_waits)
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
            mm._exchange = Exchange(mm._exchange)
            out = {}

            def other():
                between.wait(5)
                try:
                    out["b"] = mm.version()[0]["Response"]
                except Exception as exc:
                    out["b"] = exc

            other_thread = threading.Thread(target=other)
            other_thread.start()
            names = [row[1] for r in mm._call(mm.vm_info) for row in r["Tabular"]]
            other_thread.join(5)
    assert names == ["a", "b"]
    assert out["b"] == fake.version, out


def test_connect_retry_backoff_can_be_short(monkeypatch, clock):
    # The jitter starts at zero, so a short retry_delay is honored and 0
    # retries at once.
    import random

    bounds = []

    class Rand:
        def uniform(self, low, high):
            bounds.append((low, high))
            return low

    monkeypatch.setattr(random, "SystemRandom", Rand)
    with testing.FakeMinimega() as fake:
        calls = {"n": 0}

        def slow_first(cmd, m):
            calls["n"] += 1
            if calls["n"] == 1:
                time.sleep(0.5)
            return [testing.resp(h, response=fake.version) for h in fake.hosts]

        fake.on("version", slow_first)
        minimega.connect(
            fake.path, version_timeout=0.1, retries=2, retry_delay=0
        ).close()
    assert bounds == [(0, 0)]
    assert clock.sleeps == [0]


def test_a_failed_args_reply_is_not_replaced_by_a_guess():
    with testing.FakeMinimega() as fake:
        fake.on("args", RuntimeError("namespace gone"))
        with fake.connect() as mm:
            with pytest.raises(_bindings.Error, match="namespace gone"):
                mm.base_dir()


def test_the_args_docstring_points_to_the_parsed_flags():
    doc = minimega.minimega.args.__doc__
    assert "See also:" in doc and "mm.flags()" in doc


def test_there_is_one_way_to_connect():
    # The helpers live on the connection; there is no separate client module.
    with pytest.raises(AttributeError):
        minimega.client  # noqa: B018
    assert not (LIB / "minimega" / "client.py").exists()
    params = inspect.signature(minimega.connect).parameters
    for name in ("check_version", "version_timeout", "retries", "retry_delay"):
        assert params[name].kind is inspect.Parameter.KEYWORD_ONLY, name


def test_an_empty_namespace_name_is_refused():
    with testing.FakeMinimega() as fake:
        with fake.connect() as mm:
            with pytest.raises(ValueError, match="namespace name"):
                mm.namespace("")


def test_cc_filtered_blocks_do_not_nest_in_one_namespace():
    with testing.FakeMinimega() as fake:
        fake.ok("cc filter a=1", "cc filter b=2", "clear cc filter")
        with fake.connect(namespace="lab") as mm:
            with mm.cc_filtered("a=1"):
                with pytest.raises(RuntimeError, match="do not nest"):
                    with mm.cc_filtered("b=2"):
                        pass
                # another namespace is independent
                with mm.namespace("exp") as ns, ns.cc_filtered("b=2"):
                    pass
            with mm.cc_filtered("b=2"):  # closed blocks do not count
                pass
    sent = [(r.command, r.namespace) for r in fake.requests if "filter" in r.command]
    # the outer filter was never replaced or cleared by the refused block
    assert sent == [
        ("cc filter a=1", "lab"),
        ("cc filter b=2", "exp"),
        ("clear cc filter", "exp"),
        ("clear cc filter", "lab"),
        ("cc filter b=2", "lab"),
        ("clear cc filter", "lab"),
    ]


def test_a_cc_filtered_block_without_a_namespace_nests_with_no_other():
    # Without a namespace, the filter is minimega's active namespace's, which
    # may be the same one as the other block's.
    with testing.FakeMinimega() as fake:
        fake.ok("cc filter a=1", "cc filter b=2", "clear cc filter")
        with fake.connect() as mm:
            with mm.cc_filtered("a=1"):
                with pytest.raises(RuntimeError, match="do not nest"):
                    with mm.namespace("exp") as ns, ns.cc_filtered("b=2"):
                        pass
            with mm.namespace("exp") as ns, ns.cc_filtered("b=2"):
                with pytest.raises(RuntimeError, match="do not nest"):
                    with mm.cc_filtered("a=1"):
                        pass
    assert [r.command for r in fake.requests if "filter" in r.command] == [
        "cc filter a=1",
        "clear cc filter",
        "cc filter b=2",
        "clear cc filter",
    ]


def test_an_interrupted_cc_filtered_cleanup_still_closes_the_block(monkeypatch):
    with testing.FakeMinimega() as fake:
        fake.ok("cc filter a=1", "clear cc filter")
        with fake.connect() as mm:
            monkeypatch.setattr(
                mm, "_clear_cc_filter_after_block", Mock(side_effect=KeyboardInterrupt)
            )
            with pytest.raises(KeyboardInterrupt):
                with mm.cc_filtered("a=1"):
                    pass
            monkeypatch.undo()
            with mm.cc_filtered("a=1"):  # not refused as still open
                pass
