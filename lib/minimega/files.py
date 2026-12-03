# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
A local cache of a directory ("store") in minimega's file store.

minimega shares the files below its ``-filepath`` directory across the mesh:
``file get`` copies a file from another host into the local ``-filepath``.
:class:`FileStore` builds on that. It:

* downloads files on demand, waiting for ``file status`` to finish;
* downloads QCOW2 backing files too;
* optionally decompresses ``.xz``, ``.tar``, ``.tar.gz`` and ``.tgz`` files;
* serializes downloads between processes with ``<file>-lock`` files;
* adds and removes files on every host in the mesh and checks that the hosts
  agree.

Each download is locked with a ``<files_dir>/<store>/<file>-lock`` file
naming the process that took it (host, boot ID, PID and process start time).
The record is written first and then linked into place, so a lock never
exists without it. A waiter on the same host that finds the owner gone
(killed, or the host rebooted) breaks the lock and takes over, so a crashed
writer no longer blocks the cache forever. A lock with no readable record,
such as the ``<file>-lock`` directory older FIREWHEEL releases made, is
broken once it is older than a minute.

Names are paths inside the store, and backing files must lie inside
``files_dir``; anything that resolves outside raises :class:`ValueError`, so
names and disk images from elsewhere cannot make the store read other files.
Files appear under their final name only when complete: local writes and
decompression go through a temporary file that is renamed into place.
"""

import contextlib
import lzma
import os
import posixpath
import shutil
import socket
import tarfile
import tempfile
import threading
import time
import uuid
from collections.abc import Callable, Iterator, Mapping
from datetime import datetime, timezone
from io import BufferedReader
from types import TracebackType
from typing import IO, TYPE_CHECKING, Any, Final

from loguru import logger

try:
    import fcntl
except ImportError:  # not on Windows
    fcntl = None  # type: ignore[assignment]

from . import _bindings, hosts, responses, util
from .util import safe_extract, sha1_file

if TYPE_CHECKING:
    from loguru import Logger

TAR_SUFFIXES: Final[tuple[str, ...]] = (".tar.gz", ".tar", ".tgz")
COMPRESSED_SUFFIXES: Final[tuple[str, ...]] = (".xz", *TAR_SUFFIXES)


def strip_extension(filename: str) -> str:
    """Remove a ``.xz``, ``.tar.gz``, ``.tar`` or ``.tgz`` suffix from ``filename``."""
    for suffix in COMPRESSED_SUFFIXES:
        if filename.endswith(suffix):
            return filename.removesuffix(suffix)
    return filename


class FileStoreFile:
    """
    A file in a :class:`FileStore`, opened for reading in a ``with`` block::

        with store.get_file("image.qcow2") as f:
            chunk = f.read()

    Entering the block downloads the file if needed. Exceptions raised inside
    the block propagate.
    """

    def __init__(self, filename: str, database: "FileStore") -> None:
        self.filename = filename
        self.database = database
        self.handle: BufferedReader | None = None
        self.log = database.log

    def __enter__(self) -> "FileStoreFile":
        self.handle = open(self.database.get_path(self.filename), "rb")  # noqa: SIM115
        return self

    def read(self, size: int = 16 * 1024 * 1024) -> bytes:
        """Read up to ``size`` bytes (default 16 MiB) from the file."""
        if not self.handle:
            raise RuntimeError(
                "File handle not found. Are you using 'with' or calling '__enter__()'?"
            )
        return self.handle.read(size)

    def __exit__(
        self,
        exc_type: type[BaseException] | None,
        exc_val: BaseException | None,
        exc_tb: TracebackType | None,
    ) -> None:
        if self.handle:
            self.handle.close()
            self.handle = None
        else:
            self.log.warning("Handle for file does not exist, can't close")


class FileStore:
    """
    A local cache of directory ``store`` in minimega's file store.

    Args:
        mm: A minimega connection. The store does not close it.
        store: The directory below ``files_dir`` that holds this store's files.
        files_dir: minimega's ``-filepath`` as seen by this process. By default
            it is asked from the connected minimega (see
            :meth:`minimega.minimega.files_dir`). Pass it when this process sees
            the directory at a different path, for example from another
            container.
        decompress: Decompress files when they are downloaded, and look them up
            without their compression suffix. Tarballs are extracted with
            Python's safe ``data`` filter, which needs Python 3.10.12, 3.11.4,
            3.12 or newer; on older patch releases extracting one raises
            :class:`RuntimeError`, and nothing is extracted without the filter.
        lock_wait_warn: Warn when a download lock has been held this many
            seconds, then every ``lock_warn_every`` seconds.
        poll: Seconds between ``file status`` and lock checks.
        lock_timeout: Give up waiting for another process's download lock
            after this many seconds and raise :class:`TimeoutError`. The
            default, None, waits while the owner may still be running. A lock
            whose owner is gone (it ran on this host and was killed, or the
            host rebooted) is broken and taken over at once, and one without
            an owner record once it is a minute old; only a lock from another
            host, or one whose record this process may not read (another
            user's, under a restrictive umask), can still need removing by
            hand.
        mesh_timeout: How long :meth:`check_mesh_transfer` waits for the mesh to
            agree, including while hosts still report the transfer.
        log: The loguru logger to use, for example ``logger.bind(app="x")``
            (default: loguru's logger, bound to ``store``). Messages use
            loguru's ``{}`` formatting, so a :mod:`logging` logger does not fit.

    Raises:
        PermissionError: the cache directory cannot be created.
    """

    stale_lock_hint: str = "if no process still holds it, remove the <file>-lock file"
    #: Bytes of decompressed data written at a time from ``.xz`` files.
    xz_chunk_size: int = 16 * 1024 * 1024

    def __init__(
        self,
        mm: _bindings.minimega,
        store: str,
        *,
        files_dir: str | None = None,
        decompress: bool = False,
        lock_wait_warn: float = 300,
        lock_warn_every: float = 5,
        poll: float = 0.25,
        lock_timeout: float | None = None,
        mesh_timeout: float = 60,
        log: "Logger | None" = None,
    ) -> None:
        self.mm = mm
        self.store = store
        # minimega's own -filepath, looked up when first needed (see
        # _local_from_daemon) if files_dir was passed in.
        self._daemon_files_dir: str | None = None
        # Per-thread state: the chain of images whose backing files are being
        # fetched (see _get_backing).
        self._local = threading.local()
        if files_dir is None:
            files_dir = self._daemon_files_dir = mm.files_dir()
        self.files_dir = files_dir
        self.decompress = decompress
        self.lock_wait_warn = lock_wait_warn
        self.lock_warn_every = lock_warn_every
        self.poll = poll
        self.lock_timeout = lock_timeout
        self.mesh_timeout = mesh_timeout
        self.log = log if log is not None else logger.bind(store=store)
        self.cache = os.path.join(self.files_dir, store)
        try:
            os.makedirs(self.cache, exist_ok=True)
        except PermissionError:
            self.log.exception(
                "FileStore unable to initialize: permission denied trying to "
                "create cache directory."
            )
            raise

    def close(self) -> None:
        """
        Release the store. The connection belongs to the caller and is not
        closed. Safe to call more than once.
        """

    def __enter__(self) -> "FileStore":
        return self

    def __exit__(self, *exc_info: object) -> None:
        self.close()

    # --- locks ---------------------------------------------------------

    def _lock_path(self, location: str) -> str:
        return location + _LOCK_SUFFIX

    def _get_lock(self, location: str) -> bool:
        """
        Take the lock on ``location``: write this process's owner record to
        a temporary file and hard-link it to ``<location>-lock``. Linking is
        atomic and fails if the lock exists, so one process wins, and the
        lock never exists without its record.

        Raises:
            FileExistsError: another process holds the lock.
        """
        self.log.debug("Acquiring lock for {}", location)
        os.makedirs(os.path.dirname(location) or ".", exist_ok=True)
        lock = self._lock_path(location)
        directory, name = os.path.split(lock)
        fd, tmp = tempfile.mkstemp(
            dir=directory or ".", prefix=f".{name}.", suffix=".tmp"
        )
        try:
            with os.fdopen(fd, "wb") as out:
                # Readable like any file this process creates, so other users
                # of a shared cache can check the owner (mkstemp makes it 0600).
                os.fchmod(out.fileno(), _file_mode())
                out.write(_owner_record().encode())
                out.flush()
                os.fsync(out.fileno())
            # Under the guard, a waiter breaking a stale lock cannot remove
            # this one between its check and its removal.
            with _lock_guard(directory or "."):
                os.link(tmp, lock)
        finally:
            with contextlib.suppress(FileNotFoundError):
                os.remove(tmp)
        return True

    def _break_stale_lock(self, location: str) -> bool:
        """
        Remove the lock on ``location`` if its owner is certainly gone: it ran
        on this host, and either the host has rebooted since or that process
        no longer exists. A lock without an owner record (an older FIREWHEEL's
        ``-lock`` directory, or an empty file) is removed once it is older than
        ``_OWNERLESS_GRACE`` seconds. A record this process may not read is
        never removed, because its owner is unknown. Returns True if the lock
        was removed.

        Reading the owner and removing the lock happen under the same guard
        (an ``flock`` on the lock's directory) that :meth:`_get_lock` takes,
        so a lock taken by another process in the meantime is never removed.
        """
        lock = self._lock_path(location)
        with _lock_guard(os.path.dirname(lock) or "."):
            owner = _read_owner(lock)
            if isinstance(owner, _Unreadable):
                return False  # the owner is unknown, so it may be running
            if owner is None:
                if not _older_than(lock, _OWNERLESS_GRACE):
                    return False
            elif not _owner_is_gone(owner):
                return False
            try:
                if os.path.isdir(lock) and not os.path.islink(lock):
                    # Renamed first, so it disappears at once, not file by file.
                    aside = f"{lock}.stale-{os.getpid()}-{util.monotonic()}"
                    os.rename(lock, aside)
                    shutil.rmtree(aside, ignore_errors=True)
                else:
                    os.remove(lock)
            except FileNotFoundError:
                return False
        if owner is None:
            self.log.warning(
                "broke the lock on {}, which has no owner record and is more "
                "than {} seconds old",
                location,
                _OWNERLESS_GRACE,
            )
        else:
            self.log.warning(
                "broke the lock on {} left by process {} on {}, which is gone",
                location,
                owner.get("pid"),
                owner.get("host"),
            )
        return True

    def _wait_for_lock(self, location: str) -> bool:
        """
        Wait while another process holds the lock on ``location``. Returns
        True if the wait ended by breaking a stale lock (its owner is gone),
        False if the lock was released.

        While fetching a backing file, this thread holds the locks of the
        images that need it. If ``location``'s own backing chain (read from
        the QCOW2 headers of the cached copies) leads back to one of those
        images, the other process is waiting for this one: neither could
        finish, so this one gives up.

        Raises:
            TimeoutError: the lock was held longer than ``lock_timeout``.
            ValueError: waiting would deadlock on a looping backing chain.
        """
        start = util.monotonic()
        next_debug = start
        next_warn = start + self.lock_wait_warn
        while os.path.exists(self._lock_path(location)):
            if self._break_stale_lock(location):
                return True
            loops_to = self._chain_returns_to_held(location)
            if loops_to is not None:
                raise ValueError(
                    f"the backing file chain of {location} loops back to "
                    f"{loops_to}, which this process holds; another process is "
                    "waiting for it"
                )
            now = util.monotonic()
            if self.lock_timeout is not None and now - start >= self.lock_timeout:
                raise TimeoutError(
                    f"the lock on {location} was held for more than "
                    f"{self.lock_timeout} seconds; {self.stale_lock_hint}"
                )
            if now >= next_debug:
                self.log.debug("Waiting for lock on: {}", location)
                next_debug = now + 5
            if now >= next_warn:
                self.log.warning(
                    "Have been waiting for the lock on {} for more than {} "
                    "seconds. An error may have left the lock behind; {}.",
                    location,
                    self.lock_wait_warn,
                    self.stale_lock_hint,
                )
                next_warn = now + self.lock_warn_every
            util.sleep(self.poll)
        return False

    def _release_lock(self, location: str) -> bool:
        """
        Remove the lock on ``location`` if this process still owns it.
        Returns True if it was removed. A lock that another process now owns
        (this one's was broken) is left alone, with an error logged.
        """
        self.log.debug("Releasing lock for {}", location)
        lock = self._lock_path(location)
        with _lock_guard(os.path.dirname(lock) or "."):
            owner = _read_owner(lock)
            if owner is None and not os.path.lexists(lock):
                self.log.error("lock for {} was already released", location)
                return False
            if owner != _parse_owner(_owner_record()):
                known = owner if isinstance(owner, dict) else {}
                self.log.error(
                    "lock for {} is now held by process {} on {}; not releasing it",
                    location,
                    known.get("pid", "unknown"),
                    known.get("host", "unknown"),
                )
                return False
            os.remove(lock)
        return True

    @contextlib.contextmanager
    def file_lock(self, location: str) -> Iterator[bool | None]:
        """
        Try to take the download lock for local path ``location``. Yields True
        if it was taken, and releases it on exit; yields None if another
        process holds it.

        Raises:
            OSError: the lock could not be created for another reason, for
                example a read-only cache.
        """
        try:
            acquired: bool | None = self._get_lock(location)
        except FileExistsError:
            # A crashed owner's lock is broken and taken over at once.
            acquired = None
            if self._break_stale_lock(location):
                try:
                    acquired = self._get_lock(location)
                except FileExistsError:
                    # Another waiter took it in between: wait like any other.
                    acquired = None
        try:
            yield acquired
        finally:
            if acquired:
                self._release_lock(location)

    # --- paths ---------------------------------------------------------

    def _mm_path(self, local_path: str) -> str:
        """
        The path of ``local_path`` relative to ``files_dir``, as sent to
        minimega.

        minimega expands globs in ``file get``, ``file list`` and ``file
        delete``, and its command line splits on spaces and treats quotes,
        ``#`` and backslashes specially, so a name containing any of them
        would name other files, or none. Such names are refused, before
        anything is changed.

        Names ending with ``-lock`` are refused too: the store's download and
        import locks are named so, and such a file would be taken for a lock.

        Raises:
            ValueError: the path contains a glob, quote, ``#``, backslash or
                whitespace character, or ends with ``-lock``.
        """
        path = os.path.relpath(local_path, self.files_dir)
        bad = sorted({c for c in path if c in _MM_UNSAFE or c.isspace()})
        if bad:
            raise ValueError(
                f"{path!r} cannot be named exactly in a minimega command "
                f"(it contains {''.join(bad)!r})"
            )
        if path.endswith(_LOCK_SUFFIX):
            # The store's own locks have these names; a file called so would
            # be read as a lock, and broken as a stale one.
            raise ValueError(f"{path!r} ends with {_LOCK_SUFFIX!r}, as locks do")
        return path

    def _contained(self, path: str, root: str, what: str) -> str:
        """
        Return ``path`` with symbolic links and ``..`` resolved, if that is
        strictly below ``root``. Local access and the paths sent to minimega
        both use the returned path, so they always name the same file.

        Raises:
            ValueError: it resolves to ``root`` itself or outside it.
        """
        real_root = os.path.realpath(root)
        real = os.path.realpath(path)
        if real == real_root or os.path.commonpath([real, real_root]) != real_root:
            raise ValueError(f"{what} {path!r} is outside {root}")
        # Keep the caller's spelling of root, so paths relative to files_dir
        # (sent to minimega) stay correct when files_dir itself is a link.
        return os.path.join(root, os.path.relpath(real, real_root))

    def get_file_path(self, filename: str) -> str:
        """
        Return the local path of ``filename``, without its compression suffix
        when decompressing.

        Raises:
            ValueError: ``filename`` is empty or resolves outside the store.
        """
        path = os.path.join(self.cache, filename)
        if self.decompress:
            path = strip_extension(path)
        return self._contained(path, self.cache, "file name")

    def check_path(self, filename: str) -> bool:
        """Return True if ``filename`` is cached locally."""
        return os.path.exists(self.get_file_path(filename))

    def get_path(self, filename: str) -> str:
        """
        Make sure ``filename`` is cached locally, downloading it if needed, and
        return its local path.

        Raises:
            FileNotFoundError: minimega does not have the file.
            RuntimeError: the file could not be decompressed.
            minimega.Error: minimega returned another error.
        """
        host_file_path = self.get_file_path(filename)
        return self._fetch(host_file_path, filename, self.decompress)

    def _fetch(self, host_file_path: str, filename: str, decompress: bool) -> str:
        """Return ``host_file_path`` once it is cached, downloading it if needed."""
        _, error = self._minimega_get_data(host_file_path, filename, decompress)
        if error == "failed":
            self.log.error("Unable to get the path for: {}", filename)
            raise FileNotFoundError(f"Unable to get the local path for: {filename}")
        if error == "decompress":
            self.log.error("Unable to decompress file: {}", filename)
            raise RuntimeError(f"Unable to decompress {filename}")
        return host_file_path

    def get_file(self, filename: str) -> FileStoreFile:
        """
        Return a :class:`FileStoreFile` for ``filename``. Nothing is downloaded
        until the ``with`` block is entered, so this succeeds even if the file
        does not exist.
        """
        return FileStoreFile(filename, self)

    # --- downloading ---------------------------------------------------

    def _decompress_error(
        self, exc: Exception, tmp_path: str, host_file_path: str
    ) -> None:
        self.log.error("Unable to decompress file: {}: {}", tmp_path, exc)
        for path in (tmp_path, host_file_path):
            with contextlib.suppress(FileNotFoundError):
                os.remove(path)

    def _minimega_get_data(
        self, host_file_path: str, filename: str, decompress: bool = False
    ) -> tuple[str, str]:
        """
        Download ``filename`` to ``host_file_path`` unless it is already cached.

        Returns ``(path, "")`` on success and ``("", "failed")`` or ``("",
        "decompress")`` on failure. When another process holds the download
        lock, waits for it to finish and uses its result; the file is checked
        again afterwards, because a failed download removes it.
        """
        if os.path.exists(host_file_path):
            self._wait_for_lock(host_file_path)
            if os.path.exists(host_file_path) and not _has_backing(host_file_path):
                return host_file_path, ""

        with self.file_lock(host_file_path) as acquired:
            if not acquired:
                self.log.debug("Waiting for another process to download {}", filename)
            else:
                # Another process may have finished between the check and the
                # lock. A cached QCOW2 child may have lost its backing file (a
                # writer killed after publishing it): fetch that again.
                if os.path.exists(host_file_path):
                    if _has_backing(host_file_path):
                        self._get_backing(host_file_path, filename)
                    return host_file_path, ""
                return self._download(host_file_path, filename, decompress)

        broke = self._wait_for_lock(host_file_path)
        if broke and not os.path.exists(host_file_path):
            # The owner died before finishing: take the download over. If
            # another waiter took the lock first, this waits for it again.
            return self._minimega_get_data(host_file_path, filename, decompress)
        if os.path.exists(host_file_path):
            if _has_backing(host_file_path):
                # The writer may have been killed before fetching the backing
                # file: go round again, which fetches it under the lock.
                return self._minimega_get_data(host_file_path, filename, decompress)
            return host_file_path, ""
        return "", "failed"

    def _download(
        self, host_file_path: str, filename: str, decompress: bool
    ) -> tuple[str, str]:
        # Called with the lock held.
        # The archive is looked up by the requested name, not derived from
        # the output path, which may have been resolved through a link.
        if decompress and filename.endswith(".xz"):
            tmp_path = self._local_path(filename)
            success = self._minimega_get_file(tmp_path, filename, backing=False)
            try:
                # LZMAFile reads every stream of a concatenated file, raises
                # EOFError on a truncated one, and copying in fixed-size blocks
                # bounds the memory a highly compressed file can take.
                with (
                    lzma.open(tmp_path, "rb") as xz_file,
                    _atomic(host_file_path) as out,
                ):
                    shutil.copyfileobj(xz_file, out, self.xz_chunk_size)
            except (OSError, EOFError, lzma.LZMAError) as exc:
                self._decompress_error(exc, tmp_path, host_file_path)
                return "", "decompress"
            # The backing file belongs to the image inside, not the .xz.
            self._backing_or_remove(host_file_path, filename)
        elif decompress and filename.endswith(TAR_SUFFIXES):
            # Download under the file's own name: minimega has no "<file>.tgz".
            tmp_path = self._local_path(filename)
            success = self._minimega_get_file(tmp_path, filename, backing=False)
            try:
                self._extract_tar(tmp_path, host_file_path)
            except (OSError, tarfile.TarError) as exc:
                self._decompress_error(exc, tmp_path, host_file_path)
                return "", "decompress"
            self._backing_or_remove(host_file_path, filename)
        else:
            success = self._minimega_get_file(host_file_path, filename)

        if success:
            return host_file_path, ""
        with contextlib.suppress(FileNotFoundError):
            os.remove(host_file_path)
        return "", "failed"

    @staticmethod
    def _extract_tar(tar_path: str, host_file_path: str) -> None:
        """
        Extract ``tar_path`` into a staging directory beside ``host_file_path``
        and publish only the member named like ``host_file_path`` (the
        archive's name without its suffix), with one rename. Other members are
        discarded, so an archive can never replace other files in the store,
        and a failed or unexpected archive leaves nothing behind.

        The published member must be self-contained: a link in it (or the
        member itself being a link) that points outside it would, once the
        staging directory is gone, point at other files in the store.

        Raises:
            tarfile.TarError: the archive is unreadable, has unsafe members, or
                the expected member has a link that leaves it.
            FileNotFoundError: the archive does not contain the expected name.
            IsADirectoryError: the expected member is a directory and the
                cache already has a directory there.
        """
        directory, name = os.path.split(host_file_path)
        with tempfile.TemporaryDirectory(dir=directory, prefix=f".{name}.") as stage:
            with tarfile.open(tar_path, "r") as tar:
                safe_extract(tar, stage)
            member = os.path.join(stage, name)
            if not os.path.lexists(member):
                raise FileNotFoundError(f"{tar_path} does not contain {name}")
            _check_self_contained(member, tar_path)
            if os.path.isdir(member) and os.path.lexists(host_file_path):
                raise IsADirectoryError(f"{host_file_path} already exists")
            os.replace(member, host_file_path)

    @staticmethod
    def _not_found(exc: Exception) -> bool:
        text = str(exc).lower()
        return "no such file" in text or "file not found" in text

    def _minimega_get_file(
        self, cache_location: str, filename: str, backing: bool = True
    ) -> bool:
        """
        ``file get`` one file into ``cache_location`` and wait until the
        transfer finishes, then download its QCOW2 backing file, if any.
        Assumes the caller holds the lock.

        If the backing file cannot be downloaded, a file this call downloaded
        is removed again, so a later lookup does not find an image without its
        backing file.

        A compressed download is fetched with ``backing=False``: its backing
        file is looked up on the decompressed image instead.

        Raises:
            FileNotFoundError: minimega does not have the file.
            ValueError: the backing file is outside ``files_dir``.
            minimega.Error: minimega returned another error.
        """
        downloaded = not os.path.exists(cache_location)
        try:
            self._get_file(cache_location, filename)
            # Only a regular file can be a disk image with a backing file.
            if backing and os.path.isfile(cache_location):
                self._get_backing(cache_location, filename)
            return True
        except BaseException:
            if downloaded:
                with contextlib.suppress(FileNotFoundError):
                    _remove_path(cache_location)
            raise

    def _backing_or_remove(self, image: str, filename: str) -> None:
        """
        Fetch ``image``'s backing file, removing ``image`` if that fails. Only
        regular files can be disk images, so a directory (from a tarball) is
        left as it is.
        """
        if not os.path.isfile(image) or os.path.islink(image):
            return
        try:
            self._get_backing(image, filename)
        except BaseException:
            with contextlib.suppress(OSError):
                os.remove(image)
            raise

    def _get_file(self, cache_location: str, filename: str) -> None:
        if not os.path.exists(cache_location):
            self.log.debug("Getting file: {}", filename)
            mm_file_path = self._mm_path(cache_location)
            try:
                # Checked here too, for a client that returns errors as rows.
                responses.raise_for_errors(
                    self.mm._call(self.mm.file_get, mm_file_path)
                )
            except _bindings.Error as exc:
                if self._not_found(exc):
                    raise FileNotFoundError(exc) from exc
                if "already in flight" not in str(exc).lower():
                    self.log.error(
                        "exception getting {} from {} at {} with cache_location={}",
                        filename,
                        self.store,
                        mm_file_path,
                        cache_location,
                    )
                    raise
            # A directory arrives file by file, each its own transfer.
            while any(
                _transfers(row, mm_file_path)
                for row in responses.rows(self.mm._call(self.mm.file_status)[0])
            ):
                util.sleep(self.poll)
            if not os.path.lexists(cache_location):
                # The transfer ended (or never showed in file status) without
                # writing the file, for example because it failed.
                raise FileNotFoundError(
                    f"file get of {mm_file_path} finished, but {cache_location} "
                    "does not exist"
                )
            if os.path.isdir(cache_location) and not os.path.islink(cache_location):
                self._check_complete(mm_file_path)

        self.log.debug("Finished writing to file")

    def _check_complete(self, mm_file_path: str) -> None:
        """
        Check that directory ``mm_file_path``, just downloaded, arrived whole.
        Each of its files is a transfer of its own, and one that fails just
        ends, so the local listing must equal that of a mesh host that has
        the directory.

        Raises:
            FileNotFoundError: no host's listing matches, so some files are
                missing; the caller removes the partial directory.
        """
        local = _listing(self.mm._call(self.mm.file_list, mm_file_path, "recursive")[0])
        peers = [
            _listing(resp)
            for resp in self._mesh_send(f"file list {mm_file_path} recursive")
            if not resp.get("Error")
        ]
        if local not in [p for p in peers if p]:
            raise FileNotFoundError(
                f"file get of directory {mm_file_path} finished, but its files "
                "do not match any mesh host's copy: some transfers failed"
            )

    def _get_backing(self, cache_location: str, filename: str) -> None:
        """
        Download ``cache_location``'s QCOW2 backing file, if it has one.

        Raises:
            ValueError: the backing file is outside ``files_dir``, or the
                chain of backing files loops.
        """
        try:
            # minimega resolves a relative path against its own -filepath, which
            # may be mounted elsewhere than files_dir here.
            disk_info = responses.raise_for_errors(
                self.mm._call(self.mm.disk_info, self._mm_path(cache_location))
            )
        except _bindings.Error as exc:
            if self._not_found(exc):
                raise FileNotFoundError(exc) from exc
            self.log.error(
                "exception getting disk info from cache_location={}", cache_location
            )
            raise
        backing_file = responses.first_row(disk_info).get("backingfile")
        if backing_file:
            # QEMU resolves a relative backing file against the image's own
            # directory (disk snapshot writes one), not the working directory.
            if not os.path.isabs(backing_file):
                backing_file = os.path.join(
                    os.path.dirname(os.path.abspath(cache_location)), backing_file
                )
            else:
                backing_file = self._local_from_daemon(backing_file)
            backing_file = self._contained(
                backing_file, self.files_dir, f"backing file of {filename}"
            )
            # The images whose backing files are being fetched in this thread:
            # an image in the chain is locked by this thread, so fetching it
            # again would wait for that lock forever.
            chain = self._backing_chain()
            image = os.path.realpath(cache_location)
            target = os.path.realpath(backing_file)
            if target == image or target in chain:
                raise ValueError(
                    f"the backing file chain of {filename} loops back to {backing_file}"
                )
            self.log.debug('Downloading backing file: "{}".', backing_file)
            chain.append(image)
            try:
                self._fetch(backing_file, os.path.basename(backing_file), False)
            finally:
                chain.pop()

    def _chain_returns_to_held(self, location: str) -> str | None:
        """
        The image in this thread's backing chain that ``location``'s cached
        backing chain leads back to, or None. Only local QCOW2 headers are
        read; the walk stops at a file that is not cached or has no backing
        file.
        """
        held = set(self._backing_chain())
        if not held:
            return None
        path: str | None = location
        for _ in range(_MAX_BACKING_DEPTH):
            path = self._cached_backing_file(path) if path is not None else None
            if path is None:
                return None
            if path in held:
                return path
        return None

    def _cached_backing_file(self, image: str) -> str | None:
        """
        The resolved local path of the backing file named in cached QCOW2
        ``image``'s header, as :meth:`_get_backing` resolves it, or None.
        """
        name = _qcow2_backing_name(image)
        if not name:
            return None
        if not os.path.isabs(name):
            name = os.path.join(os.path.dirname(os.path.abspath(image)), name)
        else:
            name = self._local_from_daemon(name)
        return os.path.realpath(name)

    def _backing_chain(self) -> list[str]:
        chain: list[str] | None = getattr(self._local, "chain", None)
        if chain is None:
            chain = self._local.chain = []
        return chain

    def _local_from_daemon(self, path: str) -> str:
        """
        Map an absolute path as minimega sees it to this process's view. When
        ``files_dir`` differs from minimega's own ``-filepath`` (another
        container), a path below minimega's root is moved below
        ``files_dir``; other paths are returned unchanged, and the
        containment check then rejects them.
        """
        if self._daemon_files_dir is None:
            try:
                self._daemon_files_dir = self.mm.files_dir()
            except _bindings.Error:
                self._daemon_files_dir = self.files_dir
        root = os.path.normpath(self._daemon_files_dir)
        norm = os.path.normpath(path)
        if root != os.path.normpath(self.files_dir) and (
            os.path.commonpath([norm, root]) == root
        ):
            return os.path.join(self.files_dir, os.path.relpath(norm, root))
        return path

    # --- information ---------------------------------------------------

    def _local_path(self, filename: str) -> str:
        return self._contained(
            os.path.join(self.cache, filename), self.cache, "file name"
        )

    def get_file_size(self, filename: str) -> int:
        """
        Return the size in bytes that ``file list`` reports for ``filename``,
        ignoring the local cache.

        Raises:
            FileNotFoundError: no such file.
            RuntimeError: more than one file matched, or ``filename`` is a
                directory.
        """
        file_list = self.list_contents(filename)
        if not file_list:
            raise FileNotFoundError(filename)
        if len(file_list) != 1:
            raise RuntimeError("Number of files does not equal 1.")
        _dir, name, size = file_list[0]
        if os.path.normpath(name) != os.path.normpath(filename):
            # A directory holding one file lists that file instead.
            raise RuntimeError(f"{filename} is a directory, not a file")
        return int(size)

    def get_file_hash(self, filename: str) -> str:
        """Return the SHA-1 of the cached ``filename``, or ``""`` if not cached."""
        path = self._local_path(filename)
        return sha1_file(path) if os.path.exists(path) else ""

    def get_file_upload_date(self, filename: str) -> datetime | None:
        """Return the modification time (UTC) of the cached ``filename``, or None."""
        try:
            return datetime.fromtimestamp(
                os.path.getmtime(self._local_path(filename)), timezone.utc
            )
        except OSError:
            self.log.debug("Filename {} has not been uploaded", filename)
            return None

    def list_contents(self, pattern: str = "") -> list[tuple[str, str, str]]:
        """
        Return ``(dir, name, size)`` for each entry ``file list`` reports in the
        store (or for ``<store>/<pattern>``). ``name`` is relative to the store.

        Raises:
            RuntimeError: ``file list`` returned an unexpected response.
        """
        search = f"{self.store}/{pattern}" if pattern else self.store
        resps = self.mm._call(self.mm.file_list, search)
        if len(resps) != 1 or "Tabular" not in resps[0]:
            raise RuntimeError("Error getting the minimega file list.")
        return [
            (
                row.get("dir", ""),
                os.path.relpath(row.get("name", ""), self.store),
                row.get("size", ""),
            )
            for row in responses.rows(resps[0])
        ]

    def list_distinct_contents(self, pattern: str = "") -> list[str]:
        """Return the names from :meth:`list_contents`."""
        return [entry[1] for entry in self.list_contents(pattern=pattern)]

    # --- adding and removing -------------------------------------------

    def add_file(self, path: str, force: bool = True) -> None:
        """
        Copy local file ``path`` into the store and have every mesh host
        download it (:meth:`broadcast_get_file`). With ``force``, an existing
        copy is removed first.

        If this raises after the local copy is in place (the delete or the
        broadcast failed), the store holds the new file but some hosts may
        not; calling it again with the same file repairs that.

        Raises:
            OSError: the file could not be copied, or the mesh did not agree on
                it.
        """
        filename = os.path.basename(path)
        with open(path, "rb") as src:
            host_file_path = self._replace(
                filename, force, lambda out: shutil.copyfileobj(src, out)
            )
        shutil.copystat(path, host_file_path)
        self._broadcast_or_raise(self._mm_path(host_file_path))

    def _replace(
        self,
        filename: str,
        force: bool,
        write: Callable[[IO[bytes]], object],
        mesh: bool = True,
    ) -> str:
        """
        Write the new ``filename`` with ``write(out)`` to a temporary file,
        then (with ``force`` and ``mesh``) remove the old copy from every host
        and rename the new file into place. Returns the local path. Without
        ``mesh`` only the local copy is replaced, and other hosts keep theirs.

        A directory at ``filename`` is refused before anything is written or
        deleted.

        The working copies are deleted only once the replacement is complete,
        so a failed write leaves them alone. Once deleting has started, some
        hosts may have lost their copy, so the new file is put in place even
        when deleting fails, and the error is raised afterwards: the caller
        must retry, because a host that kept its old copy keeps serving it
        (``file get`` does not replace a file).

        Raises:
            IsADirectoryError: ``filename`` is a directory in the store.
            ValueError: minimega cannot name ``filename`` exactly.
            OSError: writing failed, or (with ``force``) a host may have kept
                the old copy; the new file is then in place locally.
        """
        host_file_path = self._contained(
            os.path.join(self.cache, filename), self.cache, "file name"
        )
        self._mm_path(host_file_path)  # refuse names minimega would glob
        if os.path.isdir(host_file_path) and not os.path.islink(host_file_path):
            raise IsADirectoryError(f"{filename} is a directory in {self.store}")
        os.makedirs(os.path.dirname(host_file_path), exist_ok=True)
        delete_error: OSError | None = None
        with _atomic(host_file_path) as out:
            write(out)
            # The new content must be on disk before the old copies go.
            out.flush()
            os.fsync(out.fileno())
            if force and mesh:
                try:
                    self.remove_file(filename)
                except OSError as exc:
                    delete_error = exc
        if delete_error is not None:
            raise OSError(
                f"replaced {filename} locally, but the mesh hosts may still have "
                f"the old copy: {delete_error}; retry the upload"
            ) from delete_error
        return host_file_path

    def _broadcast_or_raise(self, mm_file_path: str) -> None:
        try:
            agreed = self.broadcast_get_file(mm_file_path)
        except Exception as exc:
            self.log.exception("Sending {} to the mesh", mm_file_path)
            raise OSError(f"unable to send {mm_file_path} to the mesh") from exc
        if not agreed:
            raise OSError(
                f"the mesh did not agree on {mm_file_path} within "
                f"{self.mesh_timeout} seconds"
            )

    def add_file_from_content(
        self, content: str, filename: str, force: bool = True, broadcast: bool = True
    ) -> None:
        """
        Write ``content`` to ``filename`` in the store and, with ``broadcast``,
        have every mesh host download it. With ``force`` and ``broadcast``, an
        existing copy is removed from every host first; without ``broadcast``
        only the local copy is replaced.

        Raises:
            IsADirectoryError: ``filename`` is a directory in the store.
            OSError: the file could not be written, or the mesh did not agree on
                it.
        """
        data = content.encode("utf8")
        host_file_path = self._replace(
            filename, force, lambda out: out.write(data), mesh=broadcast
        )
        if broadcast:
            self._broadcast_or_raise(self._mm_path(host_file_path))

    def add_image_file(self, path: str, force: bool = True) -> bool:
        """
        Add a (usually compressed) image, decompress it into the cache and
        broadcast the result. Returns True.

        The decompressed image is written first and only then is the old one
        removed from the mesh, so a bad archive leaves the existing image in
        place. The whole import, from uploading the archive to the mesh
        agreeing on the image, holds the image's import lock, so concurrent
        imports of the same image take turns.

        Without ``force``, an image already in the store is kept and
        returned as it is, without checking that it matches ``path``.

        minimega's mesh transfers copy files, not directories, so an image
        that is a directory (from a tarball) reaches the other hosts without
        its empty subdirectories.

        Raises:
            ValueError: ``path`` is compressed but the store was created
                without ``decompress``, so it would only store the archive.
            OSError: as :meth:`add_file`, including when the mesh did not agree
                on the decompressed image.
        """
        basename = os.path.basename(path)
        expected = strip_extension(basename)
        if expected != basename and not self.decompress:
            raise ValueError(
                f"{basename} is compressed; use a FileStore with decompress=True "
                "to add it as an image"
            )
        with self._import_lock(self.get_file_path(basename)):
            self.add_file(path, force=force)
            if expected == basename:
                local_path = self.get_path(basename)
            elif force:
                local_path = self._expand_replacing_locked(
                    basename, self.get_file_path(basename)
                )
            else:
                local_path = self.get_path(basename)
            self._broadcast_or_raise(self._mm_path(local_path))
        return True

    @contextlib.contextmanager
    def _import_lock(self, target: str) -> Iterator[None]:
        """Hold the import lock of image ``target``, waiting for other imports."""
        guard = f"{target}.import"
        while True:
            with self.file_lock(guard) as acquired:
                if acquired:
                    yield
                    return
            self._wait_for_lock(guard)

    def _expand_replacing(self, archive: str, force: bool) -> str:
        """
        Decompress ``archive`` (already in the store) and return the image's
        path. With ``force``, the image is replaced on every host, but only
        after the new one decompressed cleanly: an existing local image is
        moved aside and restored if decompression fails, and the other hosts'
        copies are removed once the new image is in place. That happens even
        when this host had no copy, because ``file get`` does not replace the
        copies the other hosts already have. Without ``force``, nothing is
        removed.

        Replacing an image moves it aside and back, so imports of the same
        image (from this or another process) take turns, under a
        ``<image>.import-lock`` lock, and stage under names unique to the
        call.
        """
        target = self.get_file_path(archive)
        if not force:
            return self.get_path(archive)
        with self._import_lock(target):
            return self._expand_replacing_locked(archive, target)

    def _expand_replacing_locked(self, archive: str, target: str) -> str:
        # Called with the import lock on target held.
        stage = uuid.uuid4().hex
        aside = f"{target}.old-{stage}" if os.path.lexists(target) else None
        if aside is not None:
            os.replace(target, aside)
        try:
            self.get_path(archive)
        except BaseException:
            if aside is not None:
                os.replace(aside, target)
            raise
        if aside is not None:
            _remove_path(aside)
        new = f"{target}.new-{stage}"
        os.replace(target, new)
        try:
            self.remove_file(os.path.relpath(target, self.cache))
        finally:
            os.replace(new, target)
        return target

    def remove_file(self, filename: str) -> None:
        """
        Delete ``filename`` from the store on every mesh host and check that
        no host still lists it.

        minimega's ``file delete`` does not cancel a transfer of the file that
        is already queued or running, which publishes the file again when it
        finishes. So the deletion counts only once no host reports such a
        transfer (``file status``) and no host lists the file; a file that
        reappears is deleted again. A transfer that another caller starts
        after that cannot be prevented here.

        Raises:
            OSError: minimega returned an error, or a host still has the file.
        """
        mm_file_path = self._mm_path(
            self._contained(os.path.join(self.cache, filename), self.cache, "file name")
        )
        # The deadline covers the delete too. Each request is bounded by the
        # connection's own timeout, as for every command.
        deadline = util.monotonic() + self.mesh_timeout
        try:
            self._delete_everywhere(mm_file_path)
            # Hosts can lag; poll until they all agree it is gone.
            while True:
                transferring = self._transferring(mm_file_path)
                if not transferring:
                    result = self._check_mesh_file_consistency(mm_file_path)
                    if result["consistent"] and not result["exists"]:
                        return
                    if self._listed_anywhere(result):
                        # A transfer finished after the delete: delete again.
                        self._delete_everywhere(mm_file_path)
                if util.monotonic() >= deadline:
                    break
                util.sleep(self.poll)
        except TimeoutError as exc:
            msg = (
                f"Removing {filename} from {self.store} at {mm_file_path}: a "
                "request timed out, so whether the hosts deleted it is unknown"
            )
            self.log.exception(msg)
            raise OSError(msg) from exc
        except Exception as exc:
            msg = f"Removing {filename} from {self.store} at {mm_file_path}"
            self.log.exception(msg)
            raise OSError(msg) from exc
        raise OSError(
            f"Removing {filename} from {self.store}: the mesh hosts did not all "
            f"report it deleted within {self.mesh_timeout} seconds"
        )

    def _delete_everywhere(self, mm_file_path: str) -> None:
        self.mm.file_delete(mm_file_path)
        self._mesh_send(f"file delete {mm_file_path}")

    def _transferring(self, mm_file_path: str) -> bool:
        """
        Whether any host has a transfer of ``mm_file_path`` (or below it). A
        host whose ``file status`` failed (an error row, when the client does
        not raise) might be transferring it, so that counts as True.
        """
        resps = [*self.mm._call(self.mm.file_status), *self._mesh_send("file status")]
        failed = responses.errors(resps)
        if failed:
            self.log.debug("file status failed on {}", failed)
            return True
        return any(_transfers(row, mm_file_path) for row in responses.all_rows(resps))

    @staticmethod
    def _listed_anywhere(result: dict[str, Any]) -> bool:
        present = result.get("present_on")
        if present is not None:
            return any(present.values())
        return bool(result["exists"]) or any(
            _listing(resp) for resp in result.get("mesh_responses", [])
        )

    # --- mesh ------------------------------------------------------------

    def _mesh_send(self, command: str) -> list[_bindings.Response]:
        """Run ``command`` on every other mesh host and return all their responses."""
        return self.mm._call(self.mm.mesh_send, "all", command)

    def _check_mesh_file_consistency(self, mm_file_path: str) -> dict[str, Any]:
        """
        Compare ``file list <mm_file_path>`` on every host. Returns a dict with
        ``consistent`` (every host answered with the same listing), ``exists``
        (this host has the path), ``present_on`` (``{host: bool}``, whether
        each host that answered has the path), ``errors`` (``{host: error}``
        for listings that failed), ``local_response`` and ``mesh_responses``.

        A recursive listing leaves out directories, so an empty directory and
        a missing path both list nothing. When a host lists nothing, the
        listing of the parent directory tells them apart (it shows the path
        itself, as ``<dir>`` for a directory), and every host must agree on
        whether the path exists.

        A failed listing is never read as an empty one: a host that answered
        with an error (returned as a row when the client does not raise, for
        example with ``raise_errors=False``) neither counts towards the mesh
        size nor shows that the file is gone, so the result is inconsistent.

        Listings are recursive, so a directory is compared file by file, and
        are compared by name, size and type, and by content hash when
        minimega runs with ``-hashfiles``. The local listing is read before
        and after the other hosts', and must not change in between. The
        ``modified`` time is ignored: a host that received the file over the
        mesh has its own time. Without
        ``-hashfiles``, two files of the same size and name cannot be told
        apart, so replace a file with ``force`` (the default) to be sure the
        hosts get the new content.
        """
        mesh_size = hosts.Hosts(self.mm).mesh_size()
        local_response = self.mm._call(self.mm.file_list, mm_file_path, "recursive")
        mesh_responses = self._mesh_send(f"file list {mm_file_path} recursive")
        local_after = self.mm._call(self.mm.file_list, mm_file_path, "recursive")
        failed = responses.errors([*local_response, *mesh_responses, *local_after])
        answered = [resp for resp in mesh_responses if not resp.get("Error")]
        local = _listing(local_response[0])
        local_host = local_response[0].get("Host", "")
        present_on = {local_host: bool(local)}
        present_on.update({r.get("Host", ""): bool(_listing(r)) for r in answered})
        if not failed and not all(present_on.values()):
            target = mm_file_path.rstrip("/")
            parent = posixpath.dirname(target) or "/"
            local_parent = self.mm._call(self.mm.file_list, parent)
            mesh_parent = self._mesh_send(f"file list {parent}")
            failed = responses.errors([*local_parent, *mesh_parent])
            listed = {local_host: _lists(local_parent[0], target)}
            listed.update({r.get("Host", ""): _lists(r, target) for r in mesh_parent})
            # A regular file is always in its own listing; one only the
            # parent shows changed in between, so the comparison is redone.
            raced = {
                h
                for h, kind in listed.items()
                if kind == "file" and not present_on.get(h, True)
            }
            failed.update({h: "listed by its parent but not by itself" for h in raced})
            # A host that listed nothing and then did not answer for the
            # parent is unknown, not proof that the path is gone.
            unknown = {h for h, p in present_on.items() if not p and h not in listed}
            failed.update({h: "no reply to the parent listing" for h in unknown})
            present_on = {
                h: p or listed.get(h) is not None for h, p in present_on.items()
            }
        if failed:
            self.log.debug("file list of {} failed on {}", mm_file_path, failed)
        consistent = (
            not failed
            and len(answered) + 1 == mesh_size
            and _listing(local_after[0]) == local
            and all(_listing(resp) == local for resp in answered)
            and len(set(present_on.values())) == 1
        )
        return {
            "local_response": local_response,
            "mesh_responses": mesh_responses,
            "errors": failed,
            "consistent": consistent,
            "present_on": present_on,
            "exists": present_on[local_host],
        }

    def check_mesh_transfer(
        self, mm_file_path: str, timeout: float | None = None
    ) -> bool:
        """
        Wait until no host, this one included, is transferring
        ``mm_file_path`` (or, for a directory, anything below it) and every
        host has the same copy of it.

        Hosts refresh their ``file list`` shortly after a transfer, so the
        check is repeated until it passes or ``timeout`` seconds (default
        ``mesh_timeout``) pass, whether or not a host still reports the
        transfer. Returns whether the mesh agreed.
        """
        timeout = self.mesh_timeout if timeout is None else timeout
        deadline = util.monotonic() + timeout
        while True:
            util.sleep(self.poll)
            transferring = self._transferring(mm_file_path)
            self.log.debug("file_transferring={}", transferring)
            if not transferring:
                result = self._check_mesh_file_consistency(mm_file_path)
                self.log.debug(
                    "consistent={}, exists={}", result["consistent"], result["exists"]
                )
                if result["consistent"] and result["exists"]:
                    return True
            if util.monotonic() >= deadline:
                return False

    def broadcast_get_file(self, mm_file_path: str, attempts: int = 10) -> bool:
        """
        Have every mesh host download ``mm_file_path`` and wait until they
        agree (:meth:`check_mesh_transfer`). Returns True at once on a
        single-host mesh.

        ``file get`` is sent once; it is retried, up to ``attempts`` tries,
        only while minimega returns an error. "already in flight" counts as
        success.

        Raises:
            Exception: the last error, if every attempt failed.
        """
        if hosts.Hosts(self.mm).mesh_size() == 1:
            return True

        for attempt in range(1, attempts + 1):
            # Read each host's answer: "already in flight" from one host must
            # not hide another host's error.
            resps = self.mm._call(
                self.mm.mesh_send,
                "all",
                f"file get {mm_file_path}",
                all_hosts=True,
            )
            failed = {
                host: err
                for host, err in responses.errors(resps).items()
                if "already in flight" not in err.lower()
            }
            if not failed:
                break
            self.log.debug(
                "broadcast_get_file: attempt={}, file={}, errors={}",
                attempt,
                mm_file_path,
                failed,
            )
            if attempt == attempts:
                raise _bindings.Error(
                    "; ".join(f"{host}: {err}" for host, err in failed.items())
                )
            util.sleep(0.5)

        result = self.check_mesh_transfer(mm_file_path)
        self.log.debug("transfer_response={}", result)
        return result


# The suffix of lock files; store names ending with it are refused.
_LOCK_SUFFIX: Final[str] = "-lock"

# Seconds after which a lock without a readable owner record is broken.
_OWNERLESS_GRACE: Final[float] = 60.0

# Characters minimega's file commands or command line would not take literally.
_MM_UNSAFE: Final[frozenset[str]] = frozenset("*?[]\\\"'#")


def _check_self_contained(member: str, tar_path: str) -> None:
    """
    Raise tarfile.TarError if ``member`` is a link, or is a directory with a
    link that resolves outside it.
    """
    if os.path.islink(member):
        raise tarfile.TarError(f"{tar_path}: {os.path.basename(member)} is a link")
    if not os.path.isdir(member):
        return
    root = os.path.realpath(member)
    for dirpath, dirnames, filenames in os.walk(member):
        for entry in dirnames + filenames:
            path = os.path.join(dirpath, entry)
            if not os.path.islink(path):
                continue
            target = os.path.realpath(path)
            if target != root and os.path.commonpath([target, root]) != root:
                raise tarfile.TarError(
                    f"{tar_path}: link {os.path.relpath(path, member)} points "
                    f"outside {os.path.basename(member)}"
                )


def _file_mode() -> int:
    """0666 less this process's umask: the mode ``open()`` gives a new file."""
    return 0o666 & ~_umask()


def _umask() -> int:
    """This process's umask, read without changing it where Linux allows."""
    try:
        with open("/proc/self/status") as status:
            for line in status:
                if line.startswith("Umask:"):
                    return int(line.split()[1], 8)
    except (OSError, ValueError):
        pass
    # os.umask can only be read by setting it; restore it at once.
    mask = os.umask(0o022)
    os.umask(mask)
    return mask


def _remove_path(path: str) -> None:
    """Remove a file, link or directory tree (an extracted tarball)."""
    if os.path.isdir(path) and not os.path.islink(path):
        shutil.rmtree(path)
    else:
        os.remove(path)


def _boot_id() -> str:
    try:
        with open("/proc/sys/kernel/random/boot_id") as f:
            return f.read().strip()
    except OSError:
        return ""


@contextlib.contextmanager
def _lock_guard(directory: str) -> Iterator[None]:
    """
    Hold an exclusive ``flock`` on ``directory`` for the block, serializing
    taking and breaking the locks in it between processes. Where the file
    system does not support it (some network file systems), the block runs
    unguarded; a lock from another host is never broken anyway.
    """
    try:
        fd = os.open(directory, os.O_RDONLY | getattr(os, "O_DIRECTORY", 0))
    except OSError:
        fd = -1
    try:
        if fd != -1 and fcntl is not None:
            with contextlib.suppress(OSError):
                fcntl.flock(fd, fcntl.LOCK_EX)
        yield
    finally:
        if fd != -1:
            os.close(fd)  # releases the flock


def _start_time(pid: int) -> str | None:
    """
    A process's start time in clock ticks since boot, or None if it cannot be
    read: the process is gone, or ``/proc`` hides it (``hidepid``).
    """
    try:
        with open(f"/proc/{pid}/stat") as f:
            stat = f.read()
        # The command name (field 2) may contain spaces; later fields are fixed.
        return stat.rsplit(")", 1)[1].split()[19]
    except (OSError, IndexError):
        return None


def _pid_exists(pid: int) -> bool:
    """False only if no process ``pid`` exists; True when that is unknown."""
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except OSError:
        return True  # PermissionError: it exists but belongs to someone else
    return True


def _owner_record() -> str:
    pid = os.getpid()
    record = {
        "host": socket.gethostname(),
        "boot": _boot_id(),
        "pid": str(pid),
        "start": _start_time(pid) or "",
    }
    return "".join(f"{k}={v}\n" for k, v in record.items())


class _Unreadable:
    """The owner record exists but this process may not read it."""


_UNREADABLE: Final[_Unreadable] = _Unreadable()


def _read_owner(lock: str) -> dict[str, str] | _Unreadable | None:
    """
    The owner record in lock file ``lock``; None if it has none (missing,
    empty, or an older FIREWHEEL's lock directory); or ``_UNREADABLE`` if
    another user's record cannot be read, so its owner is unknown.
    """
    try:
        with open(lock) as f:
            text = f.read()
    except PermissionError:
        return _UNREADABLE
    except OSError:  # missing, or a directory
        return None
    return _parse_owner(text) or None


def _parse_owner(text: str) -> dict[str, str]:
    return dict(line.split("=", 1) for line in text.splitlines() if "=" in line)


def _older_than(path: str, seconds: float) -> bool:
    """Whether ``path`` was last modified more than ``seconds`` ago."""
    try:
        return time.time() - os.lstat(path).st_mtime > seconds
    except OSError:
        return False


def _owner_is_gone(owner: dict[str, str]) -> bool:
    """
    True only when the lock's owner certainly no longer runs: it was on this
    host and the host has rebooted since, or its PID now has another start
    time (a different process) or no process at all. A lock from another host
    (a shared file system) cannot be checked, and is waited on, as is one
    whose process exists but cannot be inspected.
    """
    if owner.get("host") != socket.gethostname() or not owner.get("pid", "").isdigit():
        return False
    boot = _boot_id()
    if boot and owner.get("boot") and owner["boot"] != boot:
        return True
    pid = int(owner["pid"])
    start = _start_time(pid)
    if start is None:
        return not _pid_exists(pid)
    return bool(owner.get("start")) and start != owner["start"]


_QCOW_MAGIC: Final[bytes] = b"QFI\xfb"

# How far a cached backing chain is followed when looking for a loop.
_MAX_BACKING_DEPTH: Final[int] = 64


def _qcow2_backing_name(path: str) -> str | None:
    """
    The backing file name in QCOW2 ``path``'s header (offset at bytes 8-15,
    length at 16-19), or None if it has none or cannot be read.
    """
    try:
        with open(path, "rb") as image:
            header = image.read(20)
            if len(header) < 20 or header[:4] != _QCOW_MAGIC:
                return None
            offset = int.from_bytes(header[8:16], "big")
            size = int.from_bytes(header[16:20], "big")
            if not offset or not 0 < size <= 1023:  # QEMU's limit
                return None
            image.seek(offset)
            raw = image.read(size)
    except OSError:
        return None
    if len(raw) != size:
        return None
    try:
        return raw.decode()
    except UnicodeDecodeError:
        return None


def _has_backing(path: str) -> bool:
    """
    Return True if ``path`` is a QCOW2 image whose header names a backing
    file (bytes 8-15 hold its offset; 0 means none). Read from the header, so
    plain files cost one small read and no minimega command.
    """
    try:
        with open(path, "rb") as image:
            header = image.read(16)
    except OSError:
        return False
    return (
        len(header) == 16
        and header[:4] == _QCOW_MAGIC
        and int.from_bytes(header[8:16], "big") != 0
    )


def _transfers(row: Mapping[str, str], mm_file_path: str) -> bool:
    """Whether ``file status`` row ``row`` transfers ``mm_file_path`` or below it."""
    name = row.get("filename", "")
    return name == mm_file_path or name.startswith(mm_file_path.rstrip("/") + "/")


# The "file list" columns that identify a file's content on every host.
_LISTING_COLUMNS: Final[tuple[str, ...]] = ("dir", "name", "size", "hash")


def _lists(resp: Any, target: str) -> str | None:
    """
    How a ``file list`` response names ``target`` itself: ``"dir"`` for a
    directory, ``"file"`` for anything else, or None if it does not.
    """
    for row in responses.rows(resp):
        if row.get("name", "").rstrip("/") == target:
            return "dir" if row.get("dir") == "<dir>" else "file"
    return None


def _listing(resp: Any) -> list[tuple[str, ...]]:
    return sorted(
        tuple(row.get(col, "") for col in _LISTING_COLUMNS)
        for row in responses.rows(resp)
    )


@contextlib.contextmanager
def _atomic(path: str) -> Iterator[IO[bytes]]:
    """
    Open a temporary file beside ``path`` for writing and rename it to
    ``path`` when the block succeeds, so ``path`` only ever holds a complete
    file. The temporary file is removed if the block raises. The file gets
    the mode ``open()`` would give it (0666 less the umask), not mkstemp's
    0600, so a cache shared by a group stays readable by it.
    """
    directory, name = os.path.split(path)
    fd, tmp = tempfile.mkstemp(dir=directory or ".", prefix=f".{name}.", suffix=".tmp")
    try:
        with os.fdopen(fd, "wb") as out:
            os.fchmod(out.fileno(), _file_mode())
            yield out
        os.replace(tmp, path)
    except BaseException:
        with contextlib.suppress(FileNotFoundError):
            os.remove(tmp)
        raise
