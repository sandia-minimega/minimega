# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Helpers used by the other modules and useful to their callers: the clock the
polling loops use ([`monotonic`][minimega.util.monotonic],
[`sleep`][minimega.util.sleep], [`WaitLog`][minimega.util.WaitLog]),
[`retry`][minimega.util.retry], [`sha1_file`][minimega.util.sha1_file], and tar
extraction that refuses members outside the target directory
([`safe_extract`][minimega.util.safe_extract]).

Every polling loop in this package reads the time with
[`monotonic`][minimega.util.monotonic] and waits with [`sleep`][minimega.util.sleep],
looked up on this module at each call, so a test can replace both (see
[`minimega.testing.fake_time`][minimega.testing.fake_time]).
"""

import functools
import hashlib
import random
import tarfile
import time
from collections.abc import Callable
from pathlib import Path
from typing import Final, ParamSpec, TypeVar

from loguru import logger as log

P = ParamSpec("P")
R = TypeVar("R")


def monotonic() -> float:
    """Return [`time.monotonic`][time.monotonic]; the clock every polling loop reads."""
    return time.monotonic()


def sleep(seconds: float) -> None:
    """Call [`time.sleep`][time.sleep]; every polling loop waits with this."""
    time.sleep(seconds)


class WaitLog:
    """
    Rate-limits a polling loop's "still waiting" message.
    [`due`][minimega.util.WaitLog.due] is true at most once per interval, and the
    interval doubles up to ``max_interval``.
    """

    def __init__(self, interval: float = 10.0, max_interval: float = 320.0) -> None:
        self.interval = interval
        self.max_interval = max_interval
        self._due = monotonic() + interval

    def due(self) -> bool:
        """Return True at most once per interval, then lengthen the interval."""
        if monotonic() < self._due:
            return False

        self.interval = min(self.interval * 2, self.max_interval)
        self._due = monotonic() + self.interval

        return True


def retry(
    num_tries: int,
    exceptions: tuple[type[BaseException], ...] = (Exception,),
    base_delay: float = 10,
    exp_factor: float = 2,
) -> Callable[[Callable[P, R]], Callable[P, R]]:
    """
    Decorate a function so it is retried when it raises one of ``exceptions``.

    Before attempt ``i + 1`` the wrapper sleeps for a random time between 1 and
    ``base_delay * exp_factor ** i`` seconds. The last exception is re-raised
    after ``num_tries`` attempts. Each failure is logged at debug level with
    its traceback.
    """

    def decorator(func: Callable[P, R]) -> Callable[P, R]:
        @functools.wraps(func)
        def wrapper(*args: P.args, **kwargs: P.kwargs) -> R:
            rand = random.SystemRandom()
            for attempt in range(1, num_tries + 1):
                try:
                    return func(*args, **kwargs)
                except exceptions as exc:
                    log.opt(exception=True).debug(
                        "{} failed on try {}/{}: {}",
                        func.__name__,
                        attempt,
                        num_tries,
                        exc,
                    )
                    if attempt == num_tries:
                        raise
                    delay = rand.uniform(1, max(1, base_delay * exp_factor**attempt))
                    log.debug("retrying {} in {:.1f} seconds", func.__name__, delay)
                    sleep(delay)
            raise AssertionError("unreachable")  # pragma: no cover

        return wrapper

    return decorator


_QUOTE_ESCAPES: Final[dict[int, str]] = str.maketrans(
    {"\\": "\\\\", '"': '\\"', "\r": "\\r", "\n": "\\n", "\t": "\\t"}
)


def quote(value: str) -> str:
    """
    Return ``value`` as one argument of a minimega command.

    minimega's command lexer splits on whitespace, ends the command at ``#``
    and treats quotes and backslashes as syntax, so a value with any of those
    is wrapped in double quotes with ``\\``, ``"``, and line breaks and tabs
    escaped, as minimega itself does. Other values are returned unchanged.
    """
    if value and not any(c.isspace() or c in "\"'\\#" for c in value):
        return value
    return '"' + value.translate(_QUOTE_ESCAPES) + '"'


def sha1_file(path: str | Path, chunk_size: int = 1024 * 1024) -> str:
    """
    Return the SHA-1 hex digest of a file. SHA-1 is used for speed to detect
    changed files, not for security.
    """
    digest = hashlib.sha1()  # noqa: S324
    with open(path, "rb") as file:
        for chunk in iter(lambda: file.read(chunk_size), b""):
            digest.update(chunk)
    return digest.hexdigest()


def safe_extract(tar: tarfile.TarFile, dest: str | Path) -> None:
    """
    Extract ``tar`` into ``dest`` with Python's ``data`` extraction filter
    (PEP 706). It refuses ``..`` paths, links that leave ``dest`` or are
    absolute, and device files; extracts absolute paths inside ``dest`` (the
    leading ``/`` is dropped); and drops unsafe permission bits.

    Members before an unsafe one are already extracted when it is refused.
    An unsafe member raises even when ``tar.errorlevel`` is 0, which would
    otherwise skip it silently; ``tar.errorlevel`` is restored afterwards.

    Raises:
        tarfile.FilterError: a member is unsafe (a
            [`tarfile.TarError`][tarfile.TarError]).
        RuntimeError: this Python has no extraction filters; they need 3.10.12,
            3.11.4, 3.12 or newer.
    """
    if not hasattr(tarfile, "data_filter"):
        raise RuntimeError(
            "safe tar extraction needs Python 3.10.12, 3.11.4, 3.12 or newer"
        )
    errorlevel = tar.errorlevel
    tar.errorlevel = max(errorlevel, 1)  # 0 would skip a refused member quietly
    try:
        tar.extractall(dest, filter="data")
    finally:
        tar.errorlevel = errorlevel
