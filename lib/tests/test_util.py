# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Tests for minimega.util.

Ported from FIREWHEEL's test_lib_utilities.py (revision d1625a7), in
https://github.com/sandialabs/firewheel/tree/main/src/firewheel/tests/unit/lib/

Some tests, each marked by a comment, are ported from sceptre-phenix-apps'
test_utils.py (revision 2117be4), in src/python/phenix_apps/common/tests/ of
https://github.com/sandialabs/sceptre-phenix-apps

Covers: retry, sha1_file, safe_extract.
"""

import io
import tarfile

import pytest

from minimega.util import retry, safe_extract, sha1_file

# ---------------------------------------------------------------------------
# sha1_file (maps to test_hash_file)
# ---------------------------------------------------------------------------


def test_sha1_file_stable(tmp_path):
    """sha1_file returns a stable, non-empty hex digest.

    Maps to: test_hash_file
    """
    f = tmp_path / "data.bin"
    f.write_bytes(b"abcdef")
    first = sha1_file(str(f))
    second = sha1_file(str(f))
    assert first == second
    assert first  # non-empty


def test_sha1_file_pathlib(tmp_path):
    """sha1_file accepts a Path."""
    f = tmp_path / "data.bin"
    f.write_bytes(b"hello")
    digest = sha1_file(f)
    assert len(digest) == 40  # SHA-1 hex is 40 chars


def test_sha1_file_different_content(tmp_path):
    """sha1_file returns different digests for different content."""
    f1 = tmp_path / "a.bin"
    f2 = tmp_path / "b.bin"
    f1.write_bytes(b"content-a")
    f2.write_bytes(b"content-b")
    assert sha1_file(f1) != sha1_file(f2)


# ---------------------------------------------------------------------------
# retry (maps to test_retry_*)
# ---------------------------------------------------------------------------


def test_retry_success_after_retries(clock):
    """retry retries transient failures and returns on success.

    Maps to: test_retry_success_after_retries
    """
    calls = {"count": 0}
    sleeps = clock.sleeps

    @retry(3, exceptions=(ValueError,), base_delay=1, exp_factor=1)
    def flaky():
        calls["count"] += 1
        if calls["count"] < 3:
            raise ValueError("temporary")
        return "ok"

    result = flaky()
    assert result == "ok"
    assert calls["count"] == 3
    assert len(sleeps) == 2


def test_retry_raises_on_final_attempt(clock):
    """retry re-raises the exception after exhausting all attempts.

    Maps to: test_retry_raises_on_final_attempt
    """
    sleeps = clock.sleeps

    @retry(2, exceptions=(ValueError,), base_delay=1, exp_factor=1)
    def always_fail():
        raise ValueError("boom")

    with pytest.raises(ValueError, match="boom"):
        always_fail()

    assert len(sleeps) == 1  # sleep between attempt 1 and 2


def test_retry_logs_each_failure_with_its_traceback(clock, caplog):
    """retry logs each failure, with the traceback, and the delay at debug level."""
    calls = {"n": 0}

    @retry(2, exceptions=(RuntimeError,), base_delay=1, exp_factor=1)
    def run():
        calls["n"] += 1
        if calls["n"] == 1:
            raise RuntimeError("fail once")
        return "done"

    with caplog.at_level("DEBUG", logger="minimega.util"):
        assert run() == "done"
    failed, delay = [r for r in caplog.records if r.name == "minimega.util"]
    assert "run failed on try 1/2: fail once" in failed.getMessage()
    assert "RuntimeError: fail once" in caplog.text
    assert delay.getMessage().startswith("retrying run in ")


def test_retry_defaults_to_exception_tuple(clock):
    """retry defaults to catching Exception when no exceptions= given.

    Maps to: test_retry_defaults_to_exception_tuple
    """
    calls = {"count": 0}

    @retry(2, base_delay=1, exp_factor=1)
    def flaky():
        calls["count"] += 1
        if calls["count"] == 1:
            raise RuntimeError("temporary")
        return "ok"

    assert flaky() == "ok"
    assert calls["count"] == 2


def test_retry_does_not_catch_unlisted_exception():
    """retry does not catch exceptions not in the exceptions tuple.

    Maps to: test_retry_does_not_catch_unlisted_exception
    """

    @retry(3, exceptions=(ValueError,), base_delay=1, exp_factor=1)
    def fail():
        raise RuntimeError("not caught")

    with pytest.raises(RuntimeError):
        fail()


def test_retry_single_attempt_no_sleep(clock):
    """retry with num_tries=1 raises without sleeping."""
    sleeps = clock.sleeps

    @retry(1, exceptions=(ValueError,), base_delay=1)
    def fail():
        raise ValueError("x")

    with pytest.raises(ValueError):
        fail()

    assert sleeps == []


# ---------------------------------------------------------------------------
# safe_extract (ported from test_badpath, test_badlink and
# test_get_safe_tarfile_members_*; Python's data filter now does the checks)
# ---------------------------------------------------------------------------


def _member(name, type_=tarfile.REGTYPE, linkname=""):
    info = tarfile.TarInfo(name)
    info.type = type_
    info.linkname = linkname
    return info


def _tar(*members):
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w") as tar:
        for info in members:
            tar.addfile(info, io.BytesIO(b"") if info.isreg() else None)
    buf.seek(0)
    return tarfile.open(fileobj=buf)


def test_safe_extract_extracts_regular_files_and_inner_links(tmp_path):
    tar = _tar(
        _member("dir/file.txt"),
        _member("dir/sym", tarfile.SYMTYPE, "file.txt"),
        _member("hard", tarfile.LNKTYPE, "dir/file.txt"),
    )
    safe_extract(tar, tmp_path)
    assert (tmp_path / "dir" / "file.txt").is_file()
    assert (tmp_path / "dir" / "sym").is_symlink()
    assert (tmp_path / "hard").is_file()


def test_safe_extract_keeps_absolute_paths_inside_the_destination(tmp_path):
    # The data filter strips the leading "/" rather than refusing the member.
    safe_extract(_tar(_member("/etc/absolute.txt")), tmp_path)
    assert (tmp_path / "etc" / "absolute.txt").is_file()


@pytest.mark.parametrize(
    "member",
    [
        _member("../escape.txt"),
        # A sibling sharing the prefix: FIREWHEEL's startswith check let it pass.
        _member("../outx/file.txt"),
        _member("sym", tarfile.SYMTYPE, "../../etc/passwd"),
        _member("a/b/c/sym", tarfile.SYMTYPE, "../../../../../etc"),
        _member("sym", tarfile.SYMTYPE, "/etc/passwd"),
        _member("hard", tarfile.LNKTYPE, "../../etc/passwd"),
        _member("dev/sda", tarfile.BLKTYPE),
    ],
    ids=[
        "dotdot",
        "sibling-prefix",
        "symlink",
        "nested-symlink",
        "absolute-symlink",
        "hard-link",
        "device",
    ],
)
def test_safe_extract_refuses_members_outside_the_destination(tmp_path, member):
    dest = tmp_path / "out"
    with pytest.raises(tarfile.TarError):
        safe_extract(_tar(member), dest)
    assert not (tmp_path / "escape.txt").exists()
    assert not (tmp_path / "outx").exists()


def test_safe_extract_raises_even_when_the_tar_ignores_errors(tmp_path):
    # errorlevel 0 makes tarfile skip a refused member without raising
    tar = _tar(_member("../escape.txt"))
    tar.errorlevel = 0
    with pytest.raises(tarfile.TarError):
        safe_extract(tar, tmp_path / "out")
    assert tar.errorlevel == 0
    assert not (tmp_path / "escape.txt").exists()


def test_retry_backoff_is_bounded_by_base_delay_and_factor(clock):
    sleeps = clock.sleeps
    calls = {"n": 0}

    @retry(4, (ValueError,), base_delay=2, exp_factor=3)
    def flaky():
        calls["n"] += 1
        if calls["n"] < 4:
            raise ValueError("again")
        return "ok"

    assert flaky() == "ok"
    assert len(sleeps) == 3
    for attempt, delay in enumerate(sleeps, start=1):
        assert 1 <= delay <= 2 * 3**attempt


def test_wait_log_gates_by_interval_then_doubles_up_to_max(clock):
    # Ported from sceptre-phenix-apps'
    # test_wait_log_due_gates_by_interval_then_doubles_up_to_max (test_utils.py).
    from minimega.util import WaitLog

    log = WaitLog(interval=5.0, max_interval=100.0)
    assert log.due() is False  # nothing has elapsed yet
    intervals = []
    for step in (5, 10, 20, 40, 80, 100):
        clock.sleep(step)
        assert log.due() is True
        assert log.due() is False  # never twice in one interval
        intervals.append(log.interval)
    assert intervals == [10, 20, 40, 80, 100, 100]  # doubles, then saturates
