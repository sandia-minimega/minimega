# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Connecting to minimega.

:func:`connect` opens a :class:`minimega.minimega` connection. Compared with
:func:`minimega.connect`, it:

* checks that the socket exists;
* bounds the version check with a timeout and retries it; and
* logs a version mismatch instead of printing it.

It has no global side effects: it does not change the multiprocessing start
method, print, or configure logging.
"""

import contextlib
import os
import random
from collections.abc import Callable, Iterator
from typing import Final

from loguru import logger as log

from . import _bindings, responses, util

DEFAULT_BASE_DIR: Final[str] = "/tmp/minimega"


def socket_path(base_dir: str = DEFAULT_BASE_DIR) -> str:
    """Return the command socket path for a minimega started with ``-base=base_dir``."""
    return os.path.join(base_dir, "minimega")


def check_version(mm: _bindings.minimega) -> bool:
    """
    Return True if every host reports the minimega version these bindings were
    built for (:data:`minimega.__version__`).
    """
    versions = [resp.get("Response") or "" for resp in mm.version()]
    return bool(versions) and all(_bindings.__version__ in v for v in versions)


def args(mm: _bindings.minimega) -> dict[str, str]:
    """
    Return the command-line flags the connected minimega is running with, keyed
    by flag name without the dash (for example ``"base"``, ``"filepath"``,
    ``"port"``). Unset flags have their default values.

    This is minimega's ``args`` command, so it describes only the minimega this
    client is connected to, not the other hosts in the mesh. Paths are as that
    minimega sees them; in a container they may differ from this process's.

    Raises:
        minimega.Error: minimega has no ``args`` command (releases before
            August 2024) or returned an error.
    """
    row = responses.first_row(call(mm, mm.args))
    if not row:
        raise _bindings.Error("minimega returned no arguments")
    return row


def _args_or_none(mm: _bindings.minimega) -> dict[str, str] | None:
    try:
        return args(mm)
    except _bindings.Error as exc:
        log.debug("minimega args unavailable: {}", exc)
        return None


def base_dir(mm: _bindings.minimega) -> str:
    """
    Return the connected minimega's ``-base`` directory.

    Asks minimega (:func:`args`). A minimega too old to answer always keeps
    its command socket at ``<base>/minimega``, so the socket's directory is
    used instead.
    """
    found = _args_or_none(mm)
    if found and found.get("base"):
        return found["base"]
    return os.path.dirname(mm._path)


def files_dir(mm: _bindings.minimega) -> str:
    """
    Return the connected minimega's ``-filepath`` directory, the root of its
    file store.

    Raises:
        minimega.Error: minimega cannot report it (releases before August
            2024 have no ``args`` command). ``-filepath`` may have been set
            explicitly, so it is not guessed; pass the directory explicitly.
    """
    found = _args_or_none(mm)
    if found and found.get("filepath"):
        return found["filepath"]
    raise _bindings.Error(
        "minimega did not report its -filepath (it needs the args command, "
        "added in August 2024); pass files_dir explicitly"
    )


# connect() has parameters with these names.
_socket_path: Final[Callable[[str], str]] = socket_path
_check_version: Final[Callable[[_bindings.minimega], bool]] = check_version


def connect(
    base_dir: str = DEFAULT_BASE_DIR,
    *,
    socket_path: str | None = None,
    namespace: str | None = None,
    raise_errors: bool = True,
    debug: bool = False,
    timeout: float | None = None,
    check_version: bool = True,
    version_timeout: float | None = 120,
    retries: int = 5,
    retry_delay: float = 10,
) -> _bindings.minimega:
    """
    Connect to minimega and return a :class:`minimega.minimega` client.

    The socket is ``socket_path`` if given, otherwise ``<base_dir>/minimega``.
    ``namespace``, ``raise_errors`` and ``debug`` are passed to the client.
    ``timeout`` is the socket timeout for later commands; the default, None,
    waits indefinitely, as :func:`minimega.connect` does.

    If ``check_version`` is set, ``version`` is run with a timeout of
    ``version_timeout`` seconds. When it times out, the connection is reopened
    and the check retried, up to ``retries`` attempts in total, with a random
    backoff of up to ``retry_delay * 2 ** attempt`` seconds. A version mismatch
    is logged as a warning and never raised.

    Raises:
        FileNotFoundError: the socket does not exist.
        TimeoutError: every version check timed out.
        minimega.Error: minimega returned an error.
        OSError: the socket could not be opened.
    """
    path = socket_path or _socket_path(base_dir)
    if not os.path.exists(path):
        raise FileNotFoundError(f"minimega socket does not exist at: {path}")

    if not check_version:
        return _bindings.minimega(path, raise_errors, debug, namespace, timeout)

    rand = random.SystemRandom()
    attempts = max(1, retries)
    for attempt in range(1, attempts + 1):
        mm = None
        try:
            mm = _bindings.minimega(
                path, raise_errors, debug, namespace, version_timeout
            )
            compatible = _check_version(mm)
        except TimeoutError:
            # The bindings close the socket when connecting or reading times out.
            if attempt == attempts:
                raise TimeoutError(
                    f"timed out after {version_timeout} seconds waiting for "
                    f"minimega at {path} ({attempts} attempts)"
                ) from None
            delay = rand.uniform(1, max(1, retry_delay * 2**attempt))
            log.warning(
                "minimega at {} did not answer within {} seconds (attempt {}/{}); "
                "retrying in {:.1f} seconds",
                path,
                version_timeout,
                attempt,
                attempts,
                delay,
            )
            util.sleep(delay)
            continue
        except BaseException:
            if mm is not None:
                mm.close()
            raise

        if not compatible:
            log.warning(
                "minimega Python bindings {} were built for a different "
                "minimega version than the one at {}",
                _bindings.__version__,
                path,
            )
        mm._socket.settimeout(timeout)
        return mm

    raise AssertionError("unreachable")  # pragma: no cover


@contextlib.contextmanager
def errors_as_rows(mm: _bindings.minimega) -> Iterator[_bindings.minimega]:
    """
    Within the block, return per-host errors as response rows instead of
    raising them.

    With ``raise_errors`` set, one host's error (for example "no client" from a
    host that does not run the VM) raises and discards every other host's
    answer. Use this when the answer is expected from only some hosts::

        with errors_as_rows(mm):
            resps = mm.cc_exitcode(cmd_id, uuid)

    Only commands sent from this thread are affected, so other threads sharing
    the connection keep raising. This is
    :meth:`minimega.minimega.errors_as_rows`. Transport errors still raise.
    """
    with mm.errors_as_rows():
        yield mm


def call(
    mm: _bindings.minimega,
    method: Callable[..., list[_bindings.Response]],
    *args: _bindings.Arg | None,
    all_hosts: bool = False,
    **kwargs: _bindings.Arg | None,
) -> list[_bindings.Response]:
    """
    Run a bindings method, such as ``mm.vm_info``, and return every per-host
    response, including any that stream in later messages.

    With ``all_hosts``, per-host errors are returned as rows instead of raised
    (see :func:`errors_as_rows`); use it when only some hosts are expected to
    answer, for example when reading a cc command from the host that owns the
    client. Errors then appear in each response's ``Error``.

    The connection is held from sending the command until its last message
    is read, so other threads using it (or its ``namespace()`` copies) wait
    instead of taking part of this reply.
    """
    with mm._exchange:
        if not all_hosts:
            return responses.read_all(mm, method(*args, **kwargs))
        with errors_as_rows(mm):
            return responses.read_all(mm, method(*args, **kwargs))


def call_all_hosts(
    mm: _bindings.minimega,
    method: Callable[..., list[_bindings.Response]],
    *args: _bindings.Arg | None,
    **kwargs: _bindings.Arg | None,
) -> list[_bindings.Response]:
    """``call(mm, method, *args, all_hosts=True, **kwargs)``."""
    return call(mm, method, *args, all_hosts=True, **kwargs)
