# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Running the minimega binary and shell commands on mesh hosts.

:func:`run` and :func:`run_script` start ``minimega -e``, which sends one
command to a running minimega and prints the result. Prefer the bindings when
you have a connection; use these to run a script file (``read``) or when the
plain-text output is what you want.

``minimega -e`` exits 0 even when the command fails: it prints minimega's
error to stderr and returns normally (issue #1822). A non-zero status from
these helpers therefore means the binary itself failed (bad flags, no
socket), never that minimega rejected the command. To have a failing command
raise, send it with the bindings, for example ``mm.read(path)``, which
raises :class:`minimega.Error` with the error of the first failing line.

These helpers run commands with minimega's privileges. Never pass untrusted
input without validating it first, for example with
:func:`minimega.cc.validate_token`.
"""

import subprocess
from collections.abc import Sequence
from pathlib import Path
from typing import Final, Literal

from loguru import logger as log

from . import _bindings, responses, util
from .cc import validate_token


def _command(minimega_bin: str, base_dir: str | None, args: Sequence[str]) -> list[str]:
    cmd = [str(minimega_bin)]
    if base_dir is not None:
        cmd.append(f"-base={base_dir}")
    return [*cmd, "-e", *map(str, args)]


def run(
    args: Sequence[str],
    *,
    minimega_bin: str = "minimega",
    base_dir: str | None = None,
    timeout: float | None = None,
) -> str:
    """
    Run ``minimega [-base=<base_dir>] -e <args...>`` and return its standard output.

    Raises:
        subprocess.CalledProcessError: minimega exited with a non-zero status.
        subprocess.TimeoutExpired: it ran longer than ``timeout`` seconds.
        OSError: the binary could not be started.
    """
    result = subprocess.run(
        _command(minimega_bin, base_dir, args),
        capture_output=True,
        check=True,
        timeout=timeout,
    )
    return result.stdout.decode("utf-8")


def run_script(
    path: str | Path,
    *,
    minimega_bin: str = "minimega",
    base_dir: str | None = None,
    timeout: float | None = None,
) -> tuple[int, str]:
    """
    Run a minimega script with ``minimega -e read <path>``.

    Returns the exit status and the combined standard output and error (stdout
    first, separated by a newline when both are non-empty).

    Raises:
        subprocess.CalledProcessError: minimega exited with a non-zero status.
        OSError: the binary could not be started.
    """
    # One argument after -e: minimega runs it as the whole command line, so
    # the path is quoted for its lexer (spaces, quotes, "#").
    result = subprocess.run(
        _command(minimega_bin, base_dir, [f"read {util.quote(str(path))}"]),
        capture_output=True,
        check=True,
        text=True,
        timeout=timeout,
    )
    output = "\n".join(part for part in (result.stdout, result.stderr) if part)
    log.info("{}", output)
    return result.returncode, output


def count_started_background(output: str) -> int:
    """Count the "Started background process with id" lines in minimega output."""
    return sum(
        "Started background process with id" in line for line in output.splitlines()
    )


def ns_kill(mm: _bindings.minimega, pattern: str) -> bool:
    """
    Run ``pkill -f <pattern>`` on every host in the namespace (``ns run``).

    Returns True if pkill killed something on every host that answered, and
    False if it found no process (exit status 1) on at least one host and no
    host failed otherwise. ``pattern`` reaches pkill as one argument after
    ``--``, so a pattern such as ``--uid=1000`` is a pattern, not an option.

    Raises:
        minimega.Error: a host failed in another way; the message lists every
            such host.
    """
    resps = mm._call(
        mm.ns_run,
        f"shell /usr/bin/pkill -f -- {util.quote(pattern)}",
        all_hosts=True,
    )
    errs = responses.errors(resps)
    failed = {h: e for h, e in errs.items() if "status 1" not in e.lower()}
    if failed:
        raise _bindings.Error("; ".join(f"{h}: {e}" for h, e in failed.items()))
    if errs:
        log.debug("pkill -f {} matched no processes on {}", pattern, sorted(errs))
        return False
    return True


def set_group_perms(
    mm: _bindings.minimega, path: str | Path, *, base_dir: str | Path | None = None
) -> bool:
    """
    Run ``chmod g=u -R`` on ``path`` with minimega's ``shell`` command, so files
    minimega creates are usable by its group.

    The command runs inside minimega, so a relative ``path`` is taken relative
    to minimega's ``-base``: ``base_dir`` if given, otherwise asked from
    minimega (:meth:`minimega.minimega.base_dir`). Returns False if any host
    reported an error.
    """
    target = Path(path)
    if not target.is_absolute():
        base = base_dir if base_dir is not None else mm.base_dir()
        target = Path(base) / target
    log.debug("setting group permissions on {}", target)
    resps = mm._call(
        mm.shell, f"chmod g=u -R -- {util.quote(str(target))}", all_hosts=True
    )
    if any(resp.get("Error") for resp in resps):
        log.error("setting group permissions on {} failed", target)
        return False
    return True


_KINDS: Final[tuple[str, ...]] = ("shell", "background")


def mesh_run(
    mm: _bindings.minimega,
    hosts: str | Sequence[str],
    command: str,
    *,
    kind: Literal["shell", "background"] = "shell",
) -> list[_bindings.Response]:
    """
    Run ``command`` with minimega's ``shell`` or ``background`` on ``hosts``
    (``"all"``, a comma-separated list, or a sequence of names), in the
    client's namespace.

    minimega cannot ``mesh send`` to itself, so the host minimega runs on
    (the ``Host`` of its own answers, not this process's host name, which
    differs in a container) runs the command locally when it is listed, and
    the other hosts get it with ``mesh send``; the responses are combined.
    ``"all"`` means every other mesh host, as in ``mesh send all``. Use
    :meth:`minimega.minimega.namespace` to pick the namespace.

    This replaces phenix-apps' ``mm_compute_cmd``. It raises on errors instead
    of exiting, and runs locally only when the host name matches exactly.

    Both groups always run: one host's error does not keep the command from
    the others. Their errors are then handled as the client handles errors:
    raised together (listing every failed host) with ``raise_errors``, or
    returned as rows otherwise. Transport failures raise at once.

    Raises:
        ValueError: ``kind`` is not shell or background, or a host name is not
            a single token.
        minimega.Error: a host returned an error (with ``raise_errors``).
    """
    if kind not in _KINDS:
        raise ValueError(f"kind must be one of {_KINDS}, not {kind!r}")
    names = hosts.split(",") if isinstance(hosts, str) else list(hosts)
    for name in names:
        validate_token(name)
    local = {resp["Host"] for resp in mm._call(mm.mesh_status)}
    remote = [n for n in names if n not in local]
    result: list[_bindings.Response] = []
    if len(remote) < len(names):
        run_local = mm.shell if kind == "shell" else mm.background
        result += mm._call(run_local, command, all_hosts=True)
    if remote:
        result += mm._call(
            mm.mesh_send, ",".join(remote), f"{kind} {command}", all_hosts=True
        )
    if mm._raising():
        responses.raise_for_errors(result)
    return result
