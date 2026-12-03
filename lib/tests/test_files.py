# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Tests for minimega.files (FileStore and FileStoreFile).

Ported from:
  FIREWHEEL: src/firewheel/tests/unit/lib/test_lib_file_store.py  (57 tests)
  FIREWHEEL: src/firewheel/tests/unit/vrm/test_vm_resource_store.py  (23 tests)
FIREWHEEL revision: d1625a7
"""

import contextlib
import io
import lzma
import os
import re
import tarfile as tf
from datetime import datetime
from pathlib import Path
from typing import Final
from unittest.mock import MagicMock, Mock, patch

import pytest

from minimega import _bindings, testing
from minimega.files import FileStore, FileStoreFile, strip_extension

STORE: Final[str] = "images"


def _mesh_status(size: int = 1, host: str = "localhost"):
    return [testing.table(host, testing.MESH_STATUS_HEADER, {"size": str(size)})]


def _file_status_done(host: str = "localhost"):
    """Empty file status = no transfers in progress."""
    return [testing.table(host, testing.FILE_STATUS_HEADER)]


def _disk_info_no_backing(host: str = "localhost"):
    return [testing.table(host, testing.DISK_INFO_HEADER, {"backingfile": ""})]


def _disk_info_with_backing(path, host: str = "localhost"):
    return [testing.table(host, testing.DISK_INFO_HEADER, {"backingfile": path})]


def _file_list_empty(host: str = "localhost"):
    return [testing.table(host, testing.FILE_LIST_HEADER)]


def _file_list_row(name: str, size: str = "10", host: str = "localhost"):
    return [testing.table(host, testing.FILE_LIST_HEADER, {"name": name, "size": size})]


def _mesh_file_status(filename, host: str = "localhost"):
    return [testing.table(host, testing.FILE_STATUS_HEADER, {"filename": filename})]


def make_store(mm, tmp_path, store=STORE, **kwargs):
    kwargs.setdefault("files_dir", str(tmp_path))
    return FileStore(mm, store, **kwargs)


def _build_store_no_mm(tmp_path: Path, store=STORE, **kwargs):
    """
    FileStore backed by a bare Mock (no network). Its ``_call`` runs the real
    one, so the store's commands reach the mocked methods.
    """
    mm = MagicMock(moreResponses=False)
    mm._call = lambda method, *args, **kw: _bindings.minimega._call(
        mm, method, *args, **kw
    )
    mm._read_rest = lambda resps: list(resps)
    kwargs.setdefault("files_dir", str(tmp_path))
    return FileStore(mm, store, **kwargs)


# Extraction needs tarfile's data filter (Python 3.10.12, 3.11.4, 3.12+);
# without it FileStore refuses to extract, as tested below.
needs_tar_filter: Final[pytest.MarkDecorator] = pytest.mark.skipif(
    not hasattr(tf, "data_filter"), reason="this Python has no tarfile data filter"
)


def _make_tar_gz(members):
    """Build an in-memory .tar.gz from dicts with 'name' and 'content' (bytes)."""
    buf = io.BytesIO()
    with tf.open(fileobj=buf, mode="w:gz") as tar:
        for m in members:
            data = m["content"]
            ti = tf.TarInfo(name=m["name"])
            ti.size = len(data)
            tar.addfile(ti, io.BytesIO(data))
    buf.seek(0)
    return buf.read()


def _make_writer(path, content=b"x"):
    """Return a file-get handler that writes *content* to *path* and returns ok."""

    def handle(cmd, m):
        Path(path).write_bytes(content)
        return [testing.resp("localhost")]

    return handle


def _script_download(fake, mm_name, write_path, content=b"x"):
    """Script file-get + file-status-done + disk-info-no-backing on *fake*."""
    fake.on(f"file get {STORE}/{mm_name}", _make_writer(write_path, content))
    fake.on("file status", _file_status_done())
    fake.on(re.compile(r"disk info .*"), _disk_info_no_backing())


def _setup_consistency_ok(fake, mm_file_path, size=2):
    """
    Script mesh_status, file_list and mesh_send all file_list to report consistent.
    """
    fake.on("mesh status", _mesh_status(size=size))
    fake.on("file status", _file_status_done())  # no local transfer
    fake.on(f"file list {mm_file_path} recursive", _file_list_row(mm_file_path))
    fake.on(
        f"mesh send all file list {mm_file_path} recursive",
        _file_list_row(mm_file_path, host="h2"),
    )


def _script_parent_listing(fake, *local_rows, mesh_rows=(), mesh_host="h2"):
    """
    Script ``file list <store>`` locally and on the mesh: what the consistency
    check reads when a recursive listing is empty (an empty directory or a
    missing path).
    """
    fake.on(
        f"file list {STORE}",
        [testing.table("localhost", testing.FILE_LIST_HEADER, *local_rows)],
    )
    fake.on(
        f"mesh send all file list {STORE}",
        [testing.table(mesh_host, testing.FILE_LIST_HEADER, *mesh_rows)],
    )


_FG_VM: Final[str] = f"file get {STORE}/vm_resource"
_DI_RE: Final[re.Pattern[str]] = re.compile(r"disk info .*")


def test_filestorefile_behavior(tmp_path):
    """
    FileStoreFile: reads data, closes cleanly, raises without __enter__, exit returns
    None.
    """
    data_file = tmp_path / "file.bin"
    data_file.write_bytes(b"abcdef")
    db = Mock(get_path=Mock(return_value=str(data_file)), log=Mock())
    with FileStoreFile("file.bin", db) as handle:
        assert handle.read(3) == b"abc"
        assert handle.read() == b"def"
    assert handle.handle is None  # __exit__ with handle
    assert handle.__exit__(None, None, None) is None  # __exit__ without handle
    with pytest.raises(RuntimeError):
        FileStoreFile("x", Mock(log=Mock())).read()  # read without __enter__


def test_lock_behavior(tmp_path):
    """
    Locks are files; double-acquire raises; context manager acquires and releases.
    """
    store = _build_store_no_mm(tmp_path)
    target = str(tmp_path / "target")
    assert store._get_lock(target) is True
    assert os.path.isfile(target + "-lock")
    with pytest.raises(FileExistsError):
        store._get_lock(target)
    assert store._release_lock(target) is True
    assert not os.path.exists(target + "-lock")
    assert store._release_lock(target) is False
    # context manager
    with store.file_lock(target) as acquired:
        assert acquired is True
        assert os.path.isfile(target + "-lock")
    assert not os.path.exists(target + "-lock")
    # only contention yields None; other errors (a read-only cache) propagate
    with patch.object(store, "_get_lock", side_effect=FileExistsError()):
        with store.file_lock(target) as acquired:
            assert acquired is None
    with patch.object(store, "_get_lock", side_effect=PermissionError("ro")):
        with pytest.raises(PermissionError):
            with store.file_lock(target):
                pass


@pytest.mark.parametrize(
    "trigger,extra_kwargs",
    [(2, {}), (4, {"lock_wait_warn": 1.0, "lock_warn_every": 0.5, "poll": 0.5})],
)
def test_wait_for_lock(tmp_path, clock, trigger, extra_kwargs):
    """Lock wait exits when lock removed; long waits emit a warning."""
    mock_log = Mock() if extra_kwargs else None
    if mock_log:
        extra_kwargs = {**extra_kwargs, "log": mock_log}
    store = _build_store_no_mm(tmp_path, **{"poll": 0.25, **extra_kwargs})
    target = str(tmp_path / "target")
    lock_dir = Path(target + "-lock")
    lock_dir.mkdir()
    sleep_count = [0]
    orig_sleep = clock.sleep

    def patched_sleep(secs):
        orig_sleep(secs)
        sleep_count[0] += 1
        if sleep_count[0] >= trigger:
            lock_dir.rmdir()

    clock.sleep = patched_sleep
    store._wait_for_lock(target)
    assert sleep_count[0] >= trigger
    if mock_log:
        assert mock_log.warning.called


@pytest.mark.parametrize(
    "fname,expected",
    [
        ("file.xz", "file"),
        ("file.tar.gz", "file"),
        ("file.tar", "file"),
        ("file.tgz", "file"),
        ("file.raw", "file.raw"),
    ],
)
def test_strip_extension(fname, expected):
    """Compressed suffixes are removed; unknown suffixes are kept."""
    assert strip_extension(fname) == expected


def test_filestore_construction(tmp_path):
    """
    FileStore creates/reuses cache dir; raises on bad perms; resolves files_dir via
    args.
    """
    mm = Mock()
    store = FileStore(mm, "mystore", files_dir=str(tmp_path))
    assert os.path.isdir(store.cache)
    assert FileStore(mm, "mystore", files_dir=str(tmp_path)) is not None
    # mocked, so the test does not depend on running without root
    with patch("os.makedirs", side_effect=PermissionError("denied")):
        with pytest.raises(PermissionError):
            FileStore(Mock(), "cache/subdir", files_dir=str(tmp_path))
    with testing.FakeMinimega() as fake:
        with fake.connect() as mm2:
            store2 = FileStore(mm2, "images")
        assert store2.files_dir == fake.files_dir and "args" in fake.commands
    with testing.FakeMinimega() as fake:
        with fake.connect() as mm3:
            store3 = FileStore(mm3, "images", files_dir=str(tmp_path))
        assert store3.files_dir == str(tmp_path) and "args" not in fake.commands


@pytest.mark.parametrize(
    "decompress,filename,expected_suffix",
    [
        (False, "backup.tar", "backup.tar"),
        (True, "backup.tar.gz", "backup"),
    ],
)
def test_get_file_path(tmp_path, decompress, filename, expected_suffix):
    """
    Cache path is built from filename; compression suffix stripped when decompress=True.
    """
    store = _build_store_no_mm(tmp_path)
    store.decompress = decompress
    expected = os.path.join(str(tmp_path), STORE, expected_suffix)
    assert store.get_file_path(filename) == expected


def test_check_path_and_get_file(tmp_path):
    """check_path reflects local cache; get_file returns a FileStoreFile wrapper."""
    store = _build_store_no_mm(tmp_path)
    assert store.check_path("missing") is False
    (tmp_path / STORE / "thing").write_text("x", encoding="utf-8")
    assert store.check_path("thing") is True
    f = store.get_file("name.txt")
    assert isinstance(f, FileStoreFile) and f.filename == "name.txt"


def test_get_path_success(tmp_path):
    """get_path returns path on success; strips suffix when decompress=True."""
    store = _build_store_no_mm(tmp_path)
    target = str(tmp_path / STORE / "file.txt")
    Path(target).write_bytes(b"x")
    with (
        patch.object(store, "get_file_path", return_value=target),
        patch.object(store, "_minimega_get_data", return_value=(target, "")),
    ):
        assert store.get_path("file.txt") == target

    # decompress=True strips the suffix
    store.decompress = True
    target2 = str(tmp_path / STORE / "file")
    with (
        patch.object(store, "get_file_path", return_value=target2),
        patch.object(store, "_minimega_get_data", return_value=(target2 + ".xz", "")),
    ):
        assert store.get_path("file.xz") == target2


@pytest.mark.parametrize(
    "error_code,exc_type",
    [("failed", FileNotFoundError), ("decompress", RuntimeError)],
)
def test_get_path_error_raises(tmp_path, error_code, exc_type):
    """get_path raises FileNotFoundError for 'failed', RuntimeError for 'decompress'."""
    store = _build_store_no_mm(tmp_path)
    with (
        patch.object(store, "get_file_path", return_value="/tmp/file"),
        patch.object(store, "_minimega_get_data", return_value=("", error_code)),
    ):
        with pytest.raises(exc_type):
            store.get_path("file")


def test_get_file_invalid_raises_on_enter(tmp_path):
    """Entering a FileStoreFile for a missing file raises FileNotFoundError."""
    with testing.FakeMinimega() as fake:
        fake.on(
            re.compile(r"file get .*"),
            [testing.resp("localhost", error="no such file: missing")],
        )
        store = make_store(fake.connect(), tmp_path)
        with pytest.raises(FileNotFoundError):
            with store.get_file("missing"):
                pass


@pytest.mark.parametrize(
    "entries,exc,val",
    [
        ([("host", "file.txt", "123")], None, 123),
        ([], FileNotFoundError, None),
        ([("h", "a", "1"), ("h", "b", "2")], RuntimeError, None),
    ],
)
def test_get_file_size(tmp_path, entries, exc, val):
    """get_file_size returns int size, or raises on 0 or >1 results."""
    store = _build_store_no_mm(tmp_path)
    store.list_contents = Mock(return_value=entries)
    if exc:
        with pytest.raises(exc):
            store.get_file_size("file.txt")
    else:
        assert store.get_file_size("file.txt") == val


def test_get_file_hash_and_upload_date(tmp_path):
    """Hash is a 40-char SHA-1; mtime is datetime; both empty/None for missing files."""
    store = _build_store_no_mm(tmp_path)
    (tmp_path / STORE / "file.txt").write_text("data", encoding="utf-8")
    assert len(store.get_file_hash("file.txt")) == 40
    assert isinstance(store.get_file_upload_date("file.txt"), datetime)
    assert store.get_file_hash("missing.txt") == ""
    assert store.get_file_upload_date("missing.txt") is None


def test_decompress_error_removes_files(tmp_path):
    """Decompression cleanup removes temp and destination files."""
    store = _build_store_no_mm(tmp_path)
    tmp_local = tmp_path / "tmp.xz"
    host_file = tmp_path / "host"
    tmp_local.write_text("x", encoding="utf-8")
    host_file.write_text("y", encoding="utf-8")
    store._decompress_error(OSError("bad"), str(tmp_local), str(host_file))
    assert not tmp_local.exists()
    assert not host_file.exists()


def test_list_contents(tmp_path):
    """file_list normalizes to tuples; raises on multi-host; distinct returns names."""
    row = testing.table(
        "localhost",
        testing.FILE_LIST_HEADER,
        {"name": f"{STORE}/file1.txt", "size": "10"},
    )
    with testing.FakeMinimega() as fake:
        fake.on(f"file list {STORE}", [row])
        assert make_store(fake.connect(), tmp_path).list_contents() == [
            ("", "file1.txt", "10")
        ]
    with testing.FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on(f"file list {STORE}", [testing.resp("h1"), testing.resp("h2")])
        with pytest.raises(RuntimeError):
            make_store(fake.connect(), tmp_path).list_contents()
    store = _build_store_no_mm(tmp_path)
    store.list_contents = Mock(return_value=[("h", "a", "1"), ("h", "b", "2")])
    assert store.list_distinct_contents() == ["a", "b"]


def test_minimega_get_file_skips_download_if_cached(tmp_path):
    """_minimega_get_file skips file_get when file already exists."""
    with testing.FakeMinimega() as fake:
        fake.on(re.compile(r"disk info .*"), _disk_info_no_backing())
        store = make_store(fake.connect(), tmp_path)
        cache = str(tmp_path / STORE / "exists.txt")
        Path(cache).write_text("original", encoding="utf-8")
        store._minimega_get_file(cache, "exists.txt")
    assert "file get" not in " ".join(fake.commands)
    assert Path(cache).read_text(encoding="utf-8") == "original"


@pytest.mark.parametrize(
    "err_cmd,err_msg,exc_type,pre_write",
    [
        (_FG_VM, "no such file: vm_resource", FileNotFoundError, False),
        (_FG_VM, "other failure", _bindings.Error, False),
        (_DI_RE, "file not found: file.txt", FileNotFoundError, True),
    ],
)
def test_minimega_get_file_raises(tmp_path, err_cmd, err_msg, exc_type, pre_write):
    """file_get and disk_info errors map to the right exception types."""
    name = "file.txt" if pre_write else "vm_resource"
    cache = str(tmp_path / STORE / name)
    with testing.FakeMinimega() as fake:
        fake.on(err_cmd, [testing.resp("localhost", error=err_msg)])
        store = make_store(fake.connect(), tmp_path, poll=0.0)
        if pre_write:
            Path(cache).write_bytes(b"data")
        with pytest.raises(exc_type):
            store._minimega_get_file(cache, name)


def test_minimega_get_file_allows_already_in_flight(tmp_path):
    """already-in-flight download errors are tolerated."""
    cache = tmp_path / STORE / "file.txt"
    in_flight = testing.table(
        "localhost", testing.FILE_STATUS_HEADER, {"filename": f"{STORE}/file.txt"}
    )

    def finished(_cmd, _m):
        # the other transfer completes while this one polls
        cache.write_bytes(b"data")
        return _file_status_done()

    with testing.FakeMinimega() as fake:
        fake.on(
            f"file get {STORE}/file.txt",
            [testing.resp("localhost", error="already in flight")],
        )
        fake.on("file status", [in_flight], finished)
        fake.on(re.compile(r"disk info .*"), _disk_info_no_backing())
        store = make_store(fake.connect(), tmp_path, poll=0.0)
        assert store._minimega_get_file(str(cache), "file.txt") is True
    assert fake.commands.count("file status") == 2
    assert cache.read_bytes() == b"data"


def test_minimega_get_file_downloads_backing_file(tmp_path):
    """When disk_info reports a backing file, get_path is called for it."""
    cache = str(tmp_path / STORE / "image.qcow2")
    backing_path = str(tmp_path / STORE / "base.qcow2")
    with testing.FakeMinimega() as fake:
        fake.on(f"file get {STORE}/image.qcow2", _make_writer(cache, b"image"))
        fake.on(f"file get {STORE}/base.qcow2", _make_writer(backing_path, b"base"))
        fake.on("file status", _file_status_done())
        fake.on(
            re.compile(r"disk info .*"),
            _disk_info_with_backing(backing_path),
            _disk_info_no_backing(),
        )
        store = make_store(fake.connect(), tmp_path, poll=0.0)
        store._minimega_get_file(cache, "image.qcow2")
    assert Path(backing_path).exists()


def test_minimega_get_data(tmp_path):
    """Full download; cache hit returns immediately; FileNotFoundError propagates."""
    cache = str(tmp_path / STORE / "vm_resource")
    with testing.FakeMinimega() as fake:
        _script_download(fake, "vm_resource", cache, b"content")
        store = make_store(fake.connect(), tmp_path, poll=0.0)
        result, error = store._minimega_get_data(cache, "vm_resource")
    assert result == cache and error == "" and Path(cache).read_bytes() == b"content"
    # cache hit: returns immediately without downloading
    store2 = _build_store_no_mm(tmp_path)
    cache2 = str(tmp_path / STORE / "file.txt")
    Path(cache2).write_text("data", encoding="utf-8")
    with patch.object(store2, "_wait_for_lock") as wait:
        path, err = store2._minimega_get_data(cache2, "file.txt", False)
    assert path == cache2 and err == ""
    wait.assert_called_once_with(cache2)
    # FileNotFoundError propagates from minimega
    with testing.FakeMinimega() as fake:
        fake.on(
            re.compile(r"file get .*"),
            [testing.resp("localhost", error="no such file: v")],
        )
        store3 = make_store(fake.connect(), tmp_path)
        with pytest.raises(FileNotFoundError):
            store3._minimega_get_data(str(tmp_path / STORE / "v"), "v")


@pytest.mark.parametrize(
    "stem,ext,bad_bytes,get_ok,expected_error",
    [
        ("file", ".txt", b"partial", False, "failed"),
        ("file", ".xz", b"not really xz", True, "decompress"),
        ("archive", ".tar", b"not a tar archive", True, "decompress"),
    ],
)
def test_minimega_get_data_download_failure(
    tmp_path, stem, ext, bad_bytes, get_ok, expected_error
):
    """
    Failed/corrupt downloads return appropriate error codes; partial files are removed.
    """
    store = _build_store_no_mm(tmp_path)
    store.decompress = get_ok
    cache = tmp_path / STORE / stem

    def fake_get(loc, _fn, backing=True):
        Path(loc).write_bytes(bad_bytes)
        return get_ok

    with (
        patch.object(store, "file_lock") as fl,
        patch.object(store, "_minimega_get_file", side_effect=fake_get),
    ):
        fl.return_value.__enter__.return_value = True
        fl.return_value.__exit__.return_value = False
        path, error = store._minimega_get_data(str(cache), f"{stem}{ext}", get_ok)

    assert path == "" and error == expected_error
    if not get_ok:
        assert not cache.exists()


@pytest.mark.parametrize(
    "mesh_size,consistent,exists",
    [(2, True, True), (3, False, False)],
)
def test_check_mesh_file_consistency(tmp_path, mesh_size, consistent, exists):
    """Mesh consistency: matching hosts → True; mesh size mismatch → False."""
    with testing.FakeMinimega() as fake:
        if consistent:
            _setup_consistency_ok(fake, f"{STORE}/file", size=mesh_size)
        else:
            fake.on("mesh status", _mesh_status(size=mesh_size))
            fake.on(f"file list {STORE}/file recursive", _file_list_empty())
            fake.on(
                f"mesh send all file list {STORE}/file recursive", _file_list_empty()
            )
            _script_parent_listing(fake)
        store = make_store(fake.connect(), tmp_path)
        result = store._check_mesh_file_consistency(f"{STORE}/file")
    assert result["consistent"] is consistent and result["exists"] is exists


def test_check_mesh_transfer_success(tmp_path, clock):
    """Mesh transfer polling returns True once consistency is achieved."""
    mm_file_path = f"{STORE}/file"
    with testing.FakeMinimega() as fake:
        fake.on(
            "mesh send all file status",
            _mesh_file_status(mm_file_path),
            _file_status_done(),
        )
        _setup_consistency_ok(fake, mm_file_path, size=2)
        store = make_store(fake.connect(), tmp_path, poll=0.25)
        result = store.check_mesh_transfer(mm_file_path)
    assert result is True


def test_broadcast_get_file_short_circuit_single_node(tmp_path):
    """Mesh broadcast is skipped for a single-node mesh."""
    with testing.FakeMinimega() as fake:
        fake.on("mesh status", _mesh_status(size=1))
        store = make_store(fake.connect(), tmp_path)
        result = store.broadcast_get_file(f"{STORE}/file")
    assert result is True
    assert fake.calls(f"mesh send all file get {STORE}/file") == []


@pytest.mark.parametrize("file_get_err", [None, "already in flight"])
def test_broadcast_get_file_succeeds(tmp_path, clock, file_get_err):
    """Mesh broadcast returns True; 'already in flight' is treated as success."""
    mm_file_path = f"{STORE}/file"
    reply = (
        [testing.resp("localhost", error=file_get_err)]
        if file_get_err
        else lambda _c, _m: [testing.resp("localhost")]
    )
    with testing.FakeMinimega() as fake:
        fake.on("mesh status", _mesh_status(size=2))
        fake.on(f"mesh send all file get {mm_file_path}", reply)
        fake.on("mesh send all file status", _file_status_done())
        _setup_consistency_ok(fake, mm_file_path, size=2)
        store = make_store(fake.connect(), tmp_path, poll=0.25)
        assert store.broadcast_get_file(mm_file_path) is True


def test_broadcast_get_file_raises_non_inflight_exception(tmp_path, clock):
    """
    broadcast_get_file re-raises unexpected mesh_send exceptions after all attempts.
    """
    mm_file_path = f"{STORE}/file"
    with testing.FakeMinimega() as fake:
        fake.on("mesh status", _mesh_status(size=2))
        fake.on(
            f"mesh send all file get {mm_file_path}",
            [testing.resp("localhost", error="hard failure")],
        )
        store = make_store(fake.connect(), tmp_path, poll=0.0)
        with pytest.raises(_bindings.Error):
            store.broadcast_get_file(mm_file_path, attempts=3)
        assert len(fake.calls(f"mesh send all file get {mm_file_path}")) == 3


def test_add_file_from_content(tmp_path):
    """File content is written locally and optionally broadcast."""
    store = _build_store_no_mm(tmp_path)
    store.remove_file = Mock()
    store.broadcast_get_file = Mock(return_value=True)
    store.add_file_from_content("hello", "file.txt", force=True, broadcast=True)
    assert (tmp_path / STORE / "file.txt").read_text(encoding="utf-8") == "hello"
    store.broadcast_get_file.assert_called_once_with(f"{STORE}/file.txt")


def test_add_file(tmp_path):
    """add_file copies to cache and broadcasts; raises on copy or mesh send failure."""
    source = tmp_path / "source.txt"
    source.write_text("payload", encoding="utf-8")
    with testing.FakeMinimega() as fake:
        store = make_store(fake.connect(), tmp_path)
        fake.on("mesh status", [testing.table("localhost", ["size"], {"size": "1"})])
        store.add_file(str(source), force=False)
    assert (tmp_path / STORE / "source.txt").read_text(encoding="utf-8") == "payload"
    # a single-host mesh has nobody to send to
    assert not any(c.startswith("mesh send") for c in fake.commands)
    # copy failure: nothing appears under the final name
    (tmp_path / STORE / "source.txt").unlink()
    with patch("shutil.copyfileobj", side_effect=OSError("copy fail")):
        with pytest.raises(OSError, match="copy fail"):
            make_store(Mock(), tmp_path).add_file(str(source), force=False)
    assert list((tmp_path / STORE).iterdir()) == []
    # mesh send failure
    with testing.FakeMinimega() as fake:
        store2 = make_store(fake.connect(), tmp_path, mesh_timeout=1)
        fake.on("mesh status", [testing.table("localhost", ["size"], {"size": "2"})])
        fake.on(
            f"mesh send all file get {STORE}/source.txt",
            [testing.resp("localhost", error="mesh fail")],
        )
        with pytest.raises(OSError, match="unable to send"):
            store2.add_file(str(source), force=False)


def test_remove_file(tmp_path):
    """remove_file sends delete commands; wraps failures as OSError."""
    store = _build_store_no_mm(tmp_path)
    store._transferring = Mock(return_value=False)
    store._check_mesh_file_consistency = Mock(
        return_value={"consistent": True, "exists": False}
    )
    store.mm.file_delete = Mock()
    store.mm.mesh_send = Mock(return_value=[])
    store.remove_file("file.txt")
    store.mm.file_delete.assert_called_once_with(f"{STORE}/file.txt")
    store.mm.mesh_send.assert_called_once_with("all", f"file delete {STORE}/file.txt")
    store2 = _build_store_no_mm(tmp_path)
    store2.mm.file_delete = Mock(side_effect=Exception("delete fail"))
    with pytest.raises(OSError):
        store2.remove_file("file.txt")


@pytest.mark.parametrize(
    "path,should_remove",
    [("/tmp/image.qcow2.xz", True), ("/tmp/image.qcow2", False)],
)
def test_add_image_file(tmp_path, path, should_remove):
    """
    add_image_file uploads, decompresses, broadcasts; removes old if suffix changed.
    """
    store = _build_store_no_mm(tmp_path, decompress=should_remove)
    store.add_file = Mock()
    store.remove_file = Mock()
    image = tmp_path / STORE / "image.qcow2"
    image.write_bytes(b"old")  # an image from an earlier upload
    store.get_path = Mock(
        side_effect=lambda _f: image.write_bytes(b"new") and str(image)
    )
    store.broadcast_get_file = Mock(return_value=True)
    result = store.add_image_file(path, force=True)
    assert result is True
    if should_remove:
        store.remove_file.assert_called_once_with("image.qcow2")
        assert image.read_bytes() == b"new"
    else:
        store.remove_file.assert_not_called()


def test_add_image_file_refuses_an_archive_without_decompress(tmp_path):
    store = _build_store_no_mm(tmp_path)
    store.add_file = Mock()
    with pytest.raises(ValueError, match="decompress=True"):
        store.add_image_file("/tmp/image.qcow2.xz")
    store.add_file.assert_not_called()


def test_a_bad_archive_keeps_the_existing_image(tmp_path):
    store = _build_store_no_mm(tmp_path, decompress=True)
    store.add_file = Mock()
    store.remove_file = Mock()
    image = tmp_path / STORE / "image.qcow2"
    image.write_bytes(b"old")
    store.get_path = Mock(side_effect=RuntimeError("Unable to decompress"))
    with pytest.raises(RuntimeError):
        store.add_image_file("/tmp/image.qcow2.xz")
    assert image.read_bytes() == b"old"
    store.remove_file.assert_not_called()


@needs_tar_filter
@pytest.mark.parametrize(
    "member,should_raise",
    [("archive", False), ("../escape.txt", True)],
)
def test_filestore_decompress_tgz(tmp_path, member, should_raise):
    """
    decompress=True: safe extraction succeeds; path-traversal raises RuntimeError (bug
    #5).
    """
    # Both archives hold the expected member, so only the unsafe one can fail.
    members = [{"name": "archive", "content": b"hello world"}]
    if member != "archive":
        members.append({"name": member, "content": b"escaped"})
    tar_content = _make_tar_gz(members)
    with testing.FakeMinimega() as fake:
        store = make_store(fake.connect(), tmp_path, poll=0.0, decompress=True)
        cache = str(tmp_path / STORE / "archive")
        _script_download(fake, "archive.tgz", cache + ".tgz", tar_content)
        if should_raise:
            with pytest.raises(RuntimeError):
                store.get_path("archive.tgz")
            # nothing was written outside the staging directory
            assert not (tmp_path / STORE / "escape.txt").exists()
            assert not (tmp_path / "escape.txt").exists()
            assert not os.path.exists(cache)
        else:
            assert Path(store.get_path("archive.tgz")).read_bytes() == b"hello world"


@needs_tar_filter
@pytest.mark.parametrize("suffix", [".tar.gz", ".tar", ".tgz"])
def test_regression_tar_downloads_under_its_own_name(tmp_path, suffix):
    """
    Regression: tar archive was always fetched as "<name>.tgz"; now uses its own name.
    """
    tar_content = _make_tar_gz([{"name": "archive", "content": b"hello"}])
    with testing.FakeMinimega() as fake:
        store = make_store(fake.connect(), tmp_path, poll=0.0, decompress=True)
        cache = str(tmp_path / STORE / "archive")
        _script_download(fake, f"archive{suffix}", cache + suffix, tar_content)
        path = store.get_path(f"archive{suffix}")
        sent = fake.calls(re.compile(r"file get .*"))
    assert sent == [f"file get {STORE}/archive{suffix}"]
    assert Path(path).read_bytes() == b"hello"


def test_regression_exit_propagates_exceptions(tmp_path):
    """
    Regression #1: Old __exit__ returned True, swallowing exceptions. Now returns None.
    """
    store = make_store(Mock(), tmp_path)
    (tmp_path / STORE / "file.bin").write_bytes(b"data")
    with store.get_file("file.bin") as f:
        assert f.read() == b"data"
    with pytest.raises(ValueError, match="intentional error"):
        with store.get_file("file.bin") as _f:
            raise ValueError("intentional error")


@pytest.mark.parametrize(
    "write_file,release_on,expected_path,expected_error",
    [(True, 2, "cache", ""), (False, 1, "", "failed")],
)
def test_regression_lock_contention(
    tmp_path, clock, write_file, release_on, expected_path, expected_error
):
    """Regression #2: Old code re-downloaded when file_lock yielded None; now waits."""
    store = _build_store_no_mm(tmp_path)
    cache = str(tmp_path / STORE / "file.txt")
    lock_path = cache + "-lock"
    os.makedirs(lock_path, exist_ok=True)
    sleep_count = [0]
    orig_sleep = clock.sleep

    def patched_sleep(secs):
        orig_sleep(secs)
        sleep_count[0] += 1
        if sleep_count[0] == release_on:
            if write_file:
                Path(cache).write_bytes(b"cached by other process")
            os.rmdir(lock_path)

    clock.sleep = patched_sleep
    path, error = store._minimega_get_data(cache, "file.txt", False)
    expected = cache if expected_path == "cache" else ""
    assert path == expected and error == expected_error
    if write_file:
        assert Path(cache).read_bytes() == b"cached by other process"
        assert sleep_count[0] == 2


def test_regression_check_mesh_transfer_polls_not_returns_false_immediately(
    tmp_path, clock
):
    """
    Regression #3: Old code returned False immediately; now polls until consistent or
    timeout.
    """
    mm_file_path = f"{STORE}/file"
    with testing.FakeMinimega() as fake:
        fake.on("file status", _file_status_done())
        fake.on("mesh send all file status", _file_status_done())
        fake.on("mesh status", _mesh_status(size=2))
        fake.on(
            f"file list {mm_file_path} recursive",
            _file_list_empty(),
            _file_list_empty(),
            _file_list_row(mm_file_path),
        )
        fake.on(
            f"mesh send all file list {mm_file_path} recursive",
            _file_list_empty(),
            _file_list_empty(),
            _file_list_row(mm_file_path),
        )
        _script_parent_listing(fake)
        store = make_store(fake.connect(), tmp_path, poll=0.25, mesh_timeout=60)
        result = store.check_mesh_transfer(mm_file_path, timeout=60.0)
    assert result is True


def test_regression_check_mesh_transfer_timeout_path(tmp_path, clock):
    """
    Regression #3 (timeout path): check_mesh_transfer returns False when deadline
    expires.
    """
    mm_file_path = f"{STORE}/file"
    with testing.FakeMinimega() as fake:
        fake.on("file status", _file_status_done())
        fake.on("mesh send all file status", _file_status_done())
        fake.on("mesh status", _mesh_status(size=2))
        fake.on(f"file list {mm_file_path} recursive", _file_list_empty())
        fake.on(f"mesh send all file list {mm_file_path} recursive", _file_list_empty())
        _script_parent_listing(fake)
        store = make_store(fake.connect(), tmp_path, poll=0.25)
        result = store.check_mesh_transfer(mm_file_path, timeout=1.0)
    assert result is False
    assert clock.now >= 1.0


def test_regression_broadcast_get_file_sends_once_on_success(tmp_path, clock):
    """
    Regression #4: Old code sent file get for every attempt; now breaks after first
    success.
    """
    mm_file_path = f"{STORE}/file"
    with testing.FakeMinimega() as fake:
        fake.on("mesh status", _mesh_status(size=2))
        fake.on(f"mesh send all file get {mm_file_path}")
        fake.on("mesh send all file status", _file_status_done())
        _setup_consistency_ok(fake, mm_file_path, size=2)
        store = make_store(fake.connect(), tmp_path, poll=0.0)
        store.broadcast_get_file(mm_file_path, attempts=10)
    sent = fake.calls(f"mesh send all file get {mm_file_path}")
    assert len(sent) == 1, f"Expected 1 file get, got {len(sent)}"


def test_regression_close_is_idempotent(tmp_path):
    """
    Regression #6: close() is safe to call multiple times; also works as context
    manager.
    """
    store = _build_store_no_mm(tmp_path)
    store.close()
    store.close()
    with FileStore(Mock(), STORE, files_dir=str(tmp_path)) as s:
        assert s is not None


def test_regression_truncated_xz_raises_runtimeerror(tmp_path):
    """
    Regression #7: Old xz loop spun forever on truncated input; now raises RuntimeError.
    """
    compressed = lzma.compress(b"A" * 50000)
    truncated = compressed[: len(compressed) // 2]
    with testing.FakeMinimega() as fake:
        store = make_store(fake.connect(), tmp_path, poll=0.0, decompress=True)
        cache = str(tmp_path / STORE / "bigfile")
        _script_download(fake, "bigfile.xz", cache + ".xz", truncated)
        with pytest.raises(RuntimeError):
            store.get_path("bigfile.xz")


def test_regression_no_importtime_default_files_dir(tmp_path):
    """
    Regression #8: files_dir was read from config at import; now asked from minimega at
    construction.
    """
    with testing.FakeMinimega() as fake:
        fake.on("args", _bindings.Error("invalid command: `args`"))
        with fake.connect() as mm:
            with pytest.raises(_bindings.Error, match="pass files_dir explicitly"):
                FileStore(mm, "images")


def test_lock_holder_finished_between_check_and_lock(tmp_path):
    """The file appeared after the existence check: use it, do not download."""
    with testing.FakeMinimega() as fake:
        with fake.connect() as mm:
            store = make_store(mm, tmp_path, poll=0.0)
            target = tmp_path / STORE / "late.bin"
            real_get_lock = store._get_lock

            def get_lock_after_download(location):
                target.write_bytes(b"done")
                return real_get_lock(location)

            store._get_lock = get_lock_after_download
            assert store.get_path("late.bin") == str(target)
    assert not fake.calls(re.compile(r"file get .*"))
    assert not os.path.exists(str(target) + "-lock")


def test_file_get_polls_file_status_until_the_transfer_ends(tmp_path, clock):
    """file_status is polled until the transfer disappears from the list."""
    transferring = testing.table(
        "localhost", testing.FILE_STATUS_HEADER, {"filename": f"{STORE}/big.img"}
    )
    with testing.FakeMinimega() as fake:
        fake.on(
            f"file get {STORE}/big.img",
            _make_writer(str(tmp_path / STORE / "big.img"), b"x"),
        )
        fake.on("file status", [transferring], [transferring], _file_status_done())
        fake.on(re.compile(r"disk info .*"), _disk_info_no_backing())
        with fake.connect() as mm:
            store = make_store(mm, tmp_path, poll=0.5)
            store.get_path("big.img")
    assert fake.commands.count("file status") == 3
    assert clock.sleeps == [0.5, 0.5]


def test_xz_is_decompressed_in_chunks(tmp_path):
    """xz files are decompressed incrementally (small chunk size exercises the loop)."""
    payload = os.urandom(64 * 1024)
    xz_path = str(tmp_path / STORE / "disk.img.xz")
    with testing.FakeMinimega() as fake:
        _script_download(fake, "disk.img.xz", xz_path, lzma.compress(payload))
        with fake.connect() as mm:
            store = make_store(mm, tmp_path, poll=0.0, decompress=True)
            store.xz_chunk_size = 1024
            path = store.get_path("disk.img.xz")
    assert Path(path).read_bytes() == payload


def test_disk_info_errors_other_than_not_found_propagate(tmp_path):
    """Non-not-found disk_info errors are re-raised; lock is released."""
    cache = str(tmp_path / STORE / "a.img")
    with testing.FakeMinimega() as fake:
        fake.on(f"file get {STORE}/a.img", _make_writer(cache, b"x"))
        fake.on("file status", _file_status_done())
        fake.on(re.compile(r"disk info .*"), RuntimeError("qemu-img crashed"))
        with fake.connect() as mm:
            store = make_store(mm, tmp_path, poll=0.0)
            with pytest.raises(_bindings.Error, match="qemu-img crashed"):
                store.get_path("a.img")
    assert not os.path.exists(cache + "-lock")


def test_a_partly_failed_delete_keeps_the_new_copy_and_raises(tmp_path):
    """
    The delete may have removed some copies before failing: the new file is
    kept in place (not lost with the temporary file), nothing is broadcast,
    and the caller is told to retry.
    """
    src = tmp_path / "new.bin"
    src.write_bytes(b"new")
    store = _build_store_no_mm(tmp_path)
    store.remove_file = Mock(side_effect=OSError("h2 kept it"))
    store.broadcast_get_file = Mock(return_value=True)
    with pytest.raises(OSError, match="h2 kept it.*retry"):
        store.add_file(str(src))
    with pytest.raises(OSError, match="h2 kept it.*retry"):
        store.add_file_from_content("text", "note.txt")
    assert (tmp_path / STORE / "new.bin").read_bytes() == b"new"
    assert (tmp_path / STORE / "note.txt").read_text() == "text"
    assert not list((tmp_path / STORE).glob(".*.tmp"))
    store.broadcast_get_file.assert_not_called()


def test_add_file_from_content_raises_a_write_failure(tmp_path):
    """add_file_from_content raises when writing fails and leaves no temp file."""
    store = _build_store_no_mm(tmp_path)
    (tmp_path / STORE / "adir").mkdir()
    with pytest.raises(OSError):
        store.add_file_from_content("x", "adir", force=False, broadcast=False)
    assert [p.name for p in (tmp_path / STORE).iterdir()] == ["adir"]


def test_add_file_from_content_raises_when_the_mesh_disagrees(tmp_path):
    store = _build_store_no_mm(tmp_path, mesh_timeout=7)
    store.broadcast_get_file = Mock(return_value=False)
    with pytest.raises(OSError, match="did not agree .* within 7 seconds"):
        store.add_file_from_content("x", "note.txt", force=False)


@pytest.mark.parametrize("name", ["../escape.txt", "/etc/passwd", "a/../../b"])
def test_names_outside_the_store_are_refused(tmp_path, name):
    store = _build_store_no_mm(tmp_path)
    with pytest.raises(ValueError, match="outside"):
        store.get_path(name)
    with pytest.raises(ValueError, match="outside"):
        store.add_file_from_content("x", name, force=False, broadcast=False)
    with pytest.raises(ValueError, match="outside"):
        store.remove_file(name)


def test_a_symlink_out_of_the_store_is_refused(tmp_path):
    store = _build_store_no_mm(tmp_path)
    outside = tmp_path / "secret"
    outside.write_text("s")
    (tmp_path / STORE / "link").symlink_to(outside)
    with pytest.raises(ValueError, match="outside"):
        store.get_path("link")


def test_a_backing_file_outside_files_dir_is_refused(tmp_path):
    store = _build_store_no_mm(tmp_path / "files")
    store._daemon_files_dir = str(tmp_path / "files")
    (tmp_path / "files" / STORE / "img.qcow2").write_bytes(b"q")
    store.mm.file_status = Mock(return_value=[testing.resp()])
    store.mm.disk_info = Mock(
        return_value=[
            testing.table("localhost", ["backingfile"], {"backingfile": "/etc/shadow"})
        ]
    )
    with pytest.raises(ValueError, match="backing file of img "):
        store._minimega_get_file(str(tmp_path / "files" / STORE / "img.qcow2"), "img")


def test_an_image_is_removed_when_its_backing_file_cannot_be_downloaded(tmp_path):
    store = _build_store_no_mm(tmp_path)
    image = tmp_path / STORE / "child.qcow2"

    def file_get(_path):
        image.write_bytes(b"child")
        return [testing.resp()]

    store.mm.file_get = Mock(side_effect=file_get)
    store.mm.file_status = Mock(return_value=[testing.resp()])
    store.mm.disk_info = Mock(
        return_value=[
            testing.table("localhost", ["backingfile"], {"backingfile": "base.qcow2"})
        ]
    )
    store._fetch = Mock(side_effect=FileNotFoundError("no base"))
    with pytest.raises(FileNotFoundError):
        store._minimega_get_file(str(image), "child.qcow2")
    assert not image.exists()


def test_waiting_for_a_lock_rechecks_the_file(tmp_path):
    # Another process held the lock and its download failed: the file it had
    # created is gone, so the waiter must not return its path.
    store = _build_store_no_mm(tmp_path)
    target = tmp_path / STORE / "f"
    target.write_bytes(b"partial")
    store._wait_for_lock = Mock(side_effect=lambda _loc: target.unlink())
    store._download = Mock(return_value=("", "failed"))
    assert store._minimega_get_data(str(target), "f") == ("", "failed")
    store._download.assert_called_once()


def test_lock_timeout_raises(tmp_path, clock):
    store = _build_store_no_mm(tmp_path, lock_timeout=30, poll=1)
    target = tmp_path / STORE / "f"
    os.mkdir(f"{target}-lock")
    with pytest.raises(TimeoutError, match="held for more than 30 seconds"):
        store._wait_for_lock(str(target))
    assert clock.now == 30


def test_stale_lock_hint_can_be_overridden(tmp_path, caplog, clock):
    """stale_lock_hint is included in warning messages."""

    class Store(FileStore):
        stale_lock_hint = "run firewheel mm flush_locks"

    store = Store(MagicMock(moreResponses=False), STORE, files_dir=str(tmp_path))
    location = str(tmp_path / STORE / "held")
    os.mkdir(location + "-lock")
    orig_sleep = clock.sleep

    def release_sleep(secs):
        orig_sleep(secs)
        if clock.now >= 301:
            os.rmdir(location + "-lock")

    clock.sleep = release_sleep
    with caplog.at_level("WARNING", logger="minimega.files"):
        store._wait_for_lock(location)
    assert any("run firewheel mm flush_locks" in r.message for r in caplog.records)


def test_regression_relative_backing_file_is_resolved_against_the_image(
    tmp_path, monkeypatch
):
    """
    Regression: relative backing paths in disk info resolved against image dir, not cwd.
    """
    monkeypatch.chdir("/")
    cache_location = str(tmp_path / STORE / "child.qcow2")
    backing_path = tmp_path / STORE / "base.qcow2"
    with testing.FakeMinimega() as fake:
        fake.on(f"file get {STORE}/child.qcow2", _make_writer(cache_location, b"child"))
        fake.on(
            f"file get {STORE}/base.qcow2", _make_writer(str(backing_path), b"base")
        )
        fake.on("file status", _file_status_done())
        # disk info gets paths relative to minimega's -filepath
        fake.on(f"disk info {STORE}/child.qcow2", _disk_info_with_backing("base.qcow2"))
        fake.on(f"disk info {STORE}/base.qcow2", _disk_info_no_backing())
        with fake.connect() as mm:
            store = make_store(mm, tmp_path, poll=0.0)
            store.get_path("child.qcow2")
        gets = fake.calls(re.compile(r"file get .*"))
    assert gets == [f"file get {STORE}/child.qcow2", f"file get {STORE}/base.qcow2"]
    assert backing_path.read_bytes() == b"base"


def test_xz_with_several_streams_is_decompressed_completely(tmp_path):
    xz_path = str(tmp_path / STORE / "disk.img.xz")
    data = lzma.compress(b"first ") + lzma.compress(b"second")
    with testing.FakeMinimega() as fake:
        _script_download(fake, "disk.img.xz", xz_path, data)
        with fake.connect() as mm:
            store = make_store(mm, tmp_path, poll=0.0, decompress=True)
            path = store.get_path("disk.img.xz")
    assert Path(path).read_bytes() == b"first second"


def test_double_suffix_returns_the_written_path(tmp_path):
    # disk.tar.xz decompresses to disk.tar; that is the path returned.
    xz_path = str(tmp_path / STORE / "disk.tar.xz")
    with testing.FakeMinimega() as fake:
        _script_download(fake, "disk.tar.xz", xz_path, lzma.compress(b"tar"))
        with fake.connect() as mm:
            store = make_store(mm, tmp_path, poll=0.0, decompress=True)
            path = store.get_path("disk.tar.xz")
    assert path == str(tmp_path / STORE / "disk.tar")
    assert Path(path).read_bytes() == b"tar"


@needs_tar_filter
def test_a_tarball_without_the_expected_member_leaves_no_files(tmp_path):
    tar_content = _make_tar_gz([{"name": "other", "content": b"x"}])
    with testing.FakeMinimega() as fake:
        store = make_store(fake.connect(), tmp_path, poll=0.0, decompress=True)
        cache = str(tmp_path / STORE / "archive")
        _script_download(fake, "archive.tgz", cache + ".tgz", tar_content)
        with pytest.raises(RuntimeError):
            store.get_path("archive.tgz")
    assert sorted(os.listdir(tmp_path / STORE)) == []


def test_nested_names_get_their_lock_in_their_directory(tmp_path):
    cache = tmp_path / STORE / "sub" / "f.bin"
    with testing.FakeMinimega() as fake:
        _script_download(fake, "sub/f.bin", str(cache), b"x")
        with fake.connect() as mm:
            store = make_store(mm, tmp_path, poll=0.0)
            assert store.get_path("sub/f.bin") == str(cache)


def test_metadata_lookups_keep_nested_paths(tmp_path):
    store = _build_store_no_mm(tmp_path)
    (tmp_path / STORE / "a").mkdir()
    (tmp_path / STORE / "a" / "f").write_text("nested")
    (tmp_path / STORE / "f").write_text("top")
    assert store.get_file_hash("a/f") != store.get_file_hash("f")
    store.list_contents = Mock(return_value=[("", "a/f", "6")])
    assert store.get_file_size("a/f") == 6
    store.list_contents.assert_called_once_with("a/f")


def test_broadcast_retries_a_host_error_beside_an_in_flight_host(tmp_path, clock):
    mm_file_path = f"{STORE}/file"
    mixed = [
        testing.resp("h2", error="already in flight"),
        testing.resp("h3", error="connection reset"),
    ]
    with testing.FakeMinimega(hosts=["h1", "h2", "h3"]) as fake:
        fake.on("mesh status", _mesh_status(size=3, host="h1"))
        fake.on(f"mesh send all file get {mm_file_path}", mixed, [testing.resp("h2")])
        fake.on("file status", _file_status_done("h1"))
        fake.on("mesh send all file status", _file_status_done("h2"))
        fake.on(
            f"file list {mm_file_path} recursive",
            _file_list_row(mm_file_path, host="h1"),
        )
        fake.on(
            f"mesh send all file list {mm_file_path} recursive",
            _file_list_row(mm_file_path, host="h2")
            + _file_list_row(mm_file_path, host="h3"),
        )
        store = make_store(fake.connect(), tmp_path, poll=0.0)
        assert store.broadcast_get_file(mm_file_path) is True
    assert len(fake.calls(f"mesh send all file get {mm_file_path}")) == 2


def test_remove_file_waits_for_hosts_to_catch_up(tmp_path, clock):
    store = _build_store_no_mm(tmp_path, poll=1)
    store._transferring = Mock(return_value=False)
    store.mm.file_delete = Mock()
    store.mm.mesh_send = Mock(return_value=[])
    store._check_mesh_file_consistency = Mock(
        side_effect=[
            {"consistent": False, "exists": False},
            {"consistent": True, "exists": False},
        ]
    )
    store.remove_file("file.txt")
    assert clock.sleeps == [1]


def test_remove_file_raises_when_a_host_keeps_the_file(tmp_path, clock):
    store = _build_store_no_mm(tmp_path, poll=1, mesh_timeout=3)
    store._transferring = Mock(return_value=False)
    store.mm.file_delete = Mock()
    store.mm.mesh_send = Mock(return_value=[])
    store._check_mesh_file_consistency = Mock(
        return_value={"consistent": False, "exists": True}
    )
    with pytest.raises(OSError, match="did not all report it deleted within 3"):
        store.remove_file("file.txt")


def test_names_resolving_to_the_store_root_are_refused(tmp_path):
    # An empty name would make "file delete" remove the whole store.
    store = _build_store_no_mm(tmp_path)
    store.mm.file_delete = Mock()
    for name in ["", ".", "a/.."]:
        with pytest.raises(ValueError, match="outside"):
            store.add_file_from_content("x", name)
        with pytest.raises(ValueError, match="outside"):
            store.remove_file(name)
    store.mm.file_delete.assert_not_called()


def test_paths_through_a_symlink_use_the_resolved_file(tmp_path):
    store = _build_store_no_mm(tmp_path)
    (tmp_path / STORE / "sub" / "deep").mkdir(parents=True)
    (tmp_path / STORE / "alias").symlink_to(tmp_path / STORE / "sub" / "deep")
    path = store.get_file_path("alias/../disk.img")
    # the local check and the name sent to minimega agree
    assert path == str(tmp_path / STORE / "sub" / "disk.img")
    assert store._mm_path(path) == f"{STORE}/sub/disk.img"


def test_a_compressed_source_symlinked_out_of_the_store_is_refused(tmp_path):
    store = _build_store_no_mm(tmp_path, decompress=True)
    outside = tmp_path / "secret"
    outside.write_text("s")
    (tmp_path / STORE / "disk.img.xz").symlink_to(outside)
    with pytest.raises(ValueError, match="outside"):
        store.get_path("disk.img.xz")


@needs_tar_filter
def test_a_tarball_publishes_only_its_own_member(tmp_path):
    other = tmp_path / STORE / "other"
    other.mkdir(parents=True)
    (other / "keep").write_text("mine")
    tar_content = _make_tar_gz(
        [
            {"name": "archive", "content": b"payload"},
            {"name": "other/keep", "content": b"overwritten"},
        ]
    )
    with testing.FakeMinimega() as fake:
        store = make_store(fake.connect(), tmp_path, poll=0.0, decompress=True)
        cache = str(tmp_path / STORE / "archive")
        _script_download(fake, "archive.tgz", cache + ".tgz", tar_content)
        assert Path(store.get_path("archive.tgz")).read_bytes() == b"payload"
    assert (other / "keep").read_text() == "mine"


def test_the_backing_file_of_a_decompressed_image_is_fetched(tmp_path):
    base = tmp_path / STORE / "base.qcow2"
    image = tmp_path / STORE / "disk.qcow2"
    with testing.FakeMinimega() as fake:
        _script_download(fake, "disk.qcow2.xz", str(image) + ".xz", lzma.compress(b"q"))
        fake.on(f"file get {STORE}/base.qcow2", _make_writer(str(base), b"base"))
        # only the decompressed image has a backing file
        fake.on(f"disk info {STORE}/disk.qcow2", _disk_info_with_backing("base.qcow2"))
        with fake.connect() as mm:
            store = make_store(mm, tmp_path, poll=0.0, decompress=True)
            assert store.get_path("disk.qcow2.xz") == str(image)
        assert not fake.calls(f"disk info {STORE}/disk.qcow2.xz")
    assert base.read_bytes() == b"base"


def test_a_decompressed_image_without_its_backing_file_is_not_cached(tmp_path):
    image = tmp_path / STORE / "disk.qcow2"
    with testing.FakeMinimega() as fake:
        _script_download(fake, "disk.qcow2.xz", str(image) + ".xz", lzma.compress(b"q"))
        fake.on(f"disk info {STORE}/disk.qcow2", _disk_info_with_backing("base.qcow2"))
        fake.on(
            f"file get {STORE}/base.qcow2",
            [testing.resp("localhost", error="no such file: base.qcow2")],
        )
        with fake.connect() as mm:
            store = make_store(mm, tmp_path, poll=0.0, decompress=True)
            with pytest.raises(FileNotFoundError):
                store.get_path("disk.qcow2.xz")
    assert not image.exists()


def test_an_absolute_backing_path_is_mapped_from_minimegas_root(tmp_path):
    # minimega sees its files at /daemon/files; this process at tmp_path.
    base = tmp_path / STORE / "base.qcow2"
    image = tmp_path / STORE / "child.qcow2"
    with testing.FakeMinimega() as fake:
        fake.on(
            "args",
            [
                testing.table(
                    "localhost", ["base", "filepath"], {"filepath": "/daemon/files"}
                )
            ],
        )
        _script_download(fake, "child.qcow2", str(image))
        fake.on(
            f"disk info {STORE}/child.qcow2",
            _disk_info_with_backing(f"/daemon/files/{STORE}/base.qcow2"),
        )
        fake.on(f"file get {STORE}/base.qcow2", _make_writer(str(base), b"base"))
        with fake.connect() as mm:
            store = make_store(mm, tmp_path, poll=0.0)
            store.get_path("child.qcow2")
    assert base.read_bytes() == b"base"


def test_a_failed_write_leaves_the_working_copies_alone(tmp_path):
    src = tmp_path / "new.bin"
    src.write_bytes(b"new")
    store = _build_store_no_mm(tmp_path)
    store.remove_file = Mock()
    with patch("shutil.copyfileobj", side_effect=OSError("disk full")):
        with pytest.raises(OSError, match="disk full"):
            store.add_file(str(src))
    store.remove_file.assert_not_called()


def test_the_old_copy_is_removed_only_after_the_new_one_is_written(tmp_path):
    store = _build_store_no_mm(tmp_path)
    staged = []

    def remove(_name):
        # the new content is already complete in a temporary file beside it
        staged.extend(p.read_text() for p in (tmp_path / STORE).glob(".note.txt.*.tmp"))

    store.remove_file = Mock(side_effect=remove)
    store.broadcast_get_file = Mock(return_value=True)
    store.add_file_from_content("new", "note.txt")
    assert staged == ["new"]
    assert (tmp_path / STORE / "note.txt").read_text() == "new"


def test_a_local_only_replacement_leaves_the_other_hosts_alone(tmp_path):
    store = _build_store_no_mm(tmp_path)
    (tmp_path / STORE / "note.txt").write_text("old")
    store.remove_file = Mock()
    store.broadcast_get_file = Mock()
    store.add_file_from_content("new", "note.txt", broadcast=False)
    assert (tmp_path / STORE / "note.txt").read_text() == "new"
    store.remove_file.assert_not_called()
    store.broadcast_get_file.assert_not_called()


@pytest.mark.parametrize("force", [True, False])
def test_a_directory_is_refused_before_anything_is_deleted(tmp_path, force):
    store = _build_store_no_mm(tmp_path)
    (tmp_path / STORE / "adir").mkdir()
    (tmp_path / STORE / "adir" / "keep").write_text("x")
    store.remove_file = Mock()
    with pytest.raises(IsADirectoryError):
        store.add_file_from_content("x", "adir", force=force)
    store.remove_file.assert_not_called()
    assert (tmp_path / STORE / "adir" / "keep").read_text() == "x"
    assert [p.name for p in (tmp_path / STORE).iterdir()] == ["adir"]


@pytest.mark.parametrize(
    "name", ["a*.txt", "a?.txt", "[ab].txt", "a b.txt", "a#b", "a\\b"]
)
def test_names_minimega_would_not_take_literally_are_refused(tmp_path, name):
    store = _build_store_no_mm(tmp_path)
    store.remove_file = Mock()
    with pytest.raises(ValueError, match="cannot be named exactly"):
        store.add_file_from_content("x", name)
    store.remove_file.assert_not_called()
    assert list((tmp_path / STORE).iterdir()) == []


def test_nested_content_uploads_create_their_directory(tmp_path):
    store = _build_store_no_mm(tmp_path)
    store.add_file_from_content("x", "sub/note.txt", force=False, broadcast=False)
    assert (tmp_path / STORE / "sub" / "note.txt").read_text() == "x"


def test_consistency_ignores_modification_times_but_not_hashes(tmp_path):
    header = ["dir", "name", "size", "modified", "hash"]

    def listing(host, modified, digest):
        return [
            testing.table(
                host,
                header,
                {
                    "name": f"{STORE}/f",
                    "size": "3",
                    "modified": modified,
                    "hash": digest,
                },
            )
        ]

    with testing.FakeMinimega() as fake:
        fake.on("mesh status", _mesh_status(size=2))
        fake.on(
            f"file list {STORE}/f recursive",
            listing("h1", "2020-01-01T00:00:00Z", "aa"),
        )
        fake.on(
            f"mesh send all file list {STORE}/f recursive",
            listing("h2", "2026-12-02T00:00:00Z", "aa"),
            listing("h2", "2026-12-02T00:00:00Z", "bb"),
        )
        store = make_store(fake.connect(), tmp_path)
        assert store._check_mesh_file_consistency(f"{STORE}/f")["consistent"] is True
        assert store._check_mesh_file_consistency(f"{STORE}/f")["consistent"] is False


@needs_tar_filter
def test_a_tarball_holding_a_directory_skips_the_backing_lookup(tmp_path):
    buf = io.BytesIO()
    with tf.open(fileobj=buf, mode="w:gz") as tar:
        info = tf.TarInfo("bundle")
        info.type = tf.DIRTYPE
        tar.addfile(info)
        member = tf.TarInfo("bundle/f")
        member.size = 1
        tar.addfile(member, io.BytesIO(b"x"))
    with testing.FakeMinimega() as fake:
        store = make_store(fake.connect(), tmp_path, poll=0.0, decompress=True)
        cache = str(tmp_path / STORE / "bundle")
        _script_download(fake, "bundle.tgz", cache + ".tgz", buf.getvalue())
        fake.on(re.compile(r"disk info .*bundle$"), RuntimeError("not an image"))
        assert store.get_path("bundle.tgz") == cache
    assert (tmp_path / STORE / "bundle" / "f").read_bytes() == b"x"
    assert not fake.calls(re.compile(r"disk info .*bundle$"))


def _qcow2_child(path):
    # a QCOW2 header: magic, version 3, a non-zero backing file offset
    path.write_bytes(b"QFI\xfb" + (3).to_bytes(4, "big") + (512).to_bytes(8, "big"))


def test_a_cached_child_whose_backing_file_is_gone_fetches_it_again(tmp_path):
    # A writer was killed after publishing child.qcow2 and before fetching
    # base.qcow2; the stale lock was removed by hand.
    child = tmp_path / STORE / "child.qcow2"
    base = tmp_path / STORE / "base.qcow2"
    with testing.FakeMinimega() as fake:
        store = make_store(fake.connect(), tmp_path, poll=0.0)
        _qcow2_child(child)
        fake.on(f"disk info {STORE}/child.qcow2", _disk_info_with_backing("base.qcow2"))
        fake.on(f"disk info {STORE}/base.qcow2", _disk_info_no_backing())
        fake.on("file status", _file_status_done())
        fake.on(f"file get {STORE}/base.qcow2", _make_writer(str(base), b"base"))
        assert store.get_path("child.qcow2") == str(child)
    assert base.read_bytes() == b"base"
    assert not fake.calls(f"file get {STORE}/child.qcow2")


def test_a_cached_plain_file_is_used_without_asking_minimega(tmp_path):
    with testing.FakeMinimega() as fake:
        store = make_store(fake.connect(), tmp_path)
        (tmp_path / STORE / "disk.raw").write_bytes(b"raw bytes")
        assert store.get_path("disk.raw") == str(tmp_path / STORE / "disk.raw")
    assert fake.commands == ["version"]  # only the connection's own check


def _write_owner(lock, **fields):
    import socket as _socket

    from minimega import files as files_mod

    os.makedirs(os.path.dirname(lock), exist_ok=True)
    record = {
        "host": _socket.gethostname(),
        "boot": files_mod._boot_id(),
        "pid": str(os.getpid()),
        "start": files_mod._start_time(os.getpid()),
        **fields,
    }
    Path(lock).write_text("".join(f"{k}={v}\n" for k, v in record.items()))


def test_a_lock_records_its_owner_and_is_released_cleanly(tmp_path):
    store = _build_store_no_mm(tmp_path)
    target = str(tmp_path / STORE / "f")
    with store.file_lock(target) as acquired:
        assert acquired is True
        owner = Path(target + "-lock").read_text()
        assert f"pid={os.getpid()}" in owner
    assert not os.path.exists(target + "-lock")
    # the record was written beside the lock and linked; nothing is left over
    assert [p.name for p in (tmp_path / STORE).iterdir()] == []


@pytest.mark.parametrize(
    "fields",
    [
        {"pid": "999999999"},  # no such process
        {"start": "1"},  # the PID now belongs to a different process
        {"boot": "an-earlier-boot"},  # the host rebooted since
    ],
)
def test_a_lock_whose_owner_is_gone_is_broken_and_taken(tmp_path, fields):
    store = _build_store_no_mm(tmp_path)
    target = str(tmp_path / STORE / "f")
    _write_owner(target + "-lock", **fields)
    with store.file_lock(target) as acquired:
        assert acquired is True
        assert f"pid={os.getpid()}" in Path(target + "-lock").read_text()


@pytest.mark.parametrize(
    "fields",
    [
        {},  # the owner is alive (this very process)
        {"host": "another-host", "pid": "999999999"},  # cannot be checked
    ],
)
def test_a_lock_whose_owner_may_be_alive_is_kept(tmp_path, fields):
    store = _build_store_no_mm(tmp_path)
    target = str(tmp_path / STORE / "f")
    _write_owner(target + "-lock", **fields)
    with store.file_lock(target) as acquired:
        assert acquired is None
    assert os.path.isfile(target + "-lock")


@pytest.mark.parametrize("kind", ["dir", "empty"])
def test_a_young_lock_without_an_owner_is_waited_on(tmp_path, clock, kind):
    # an older FIREWHEEL's empty -lock directory, or an unreadable record
    store = _build_store_no_mm(tmp_path, lock_timeout=3, poll=1)
    lock = tmp_path / STORE / "f-lock"
    lock.mkdir() if kind == "dir" else lock.write_text("")
    with pytest.raises(TimeoutError):
        store._wait_for_lock(str(tmp_path / STORE / "f"))
    assert lock.exists()


@pytest.mark.parametrize("kind", ["dir", "empty"])
def test_an_old_lock_without_an_owner_is_broken_and_taken(tmp_path, kind):
    store = _build_store_no_mm(tmp_path)
    target = str(tmp_path / STORE / "f")
    lock = Path(target + "-lock")
    lock.mkdir() if kind == "dir" else lock.write_text("")
    old = lock.stat().st_mtime - 120
    os.utime(lock, (old, old))
    with store.file_lock(target) as acquired:
        assert acquired is True
        assert f"pid={os.getpid()}" in lock.read_text()


def test_a_lock_taken_over_by_another_process_is_not_released(tmp_path, caplog):
    store = _build_store_no_mm(tmp_path)
    target = str(tmp_path / STORE / "f")
    with caplog.at_level("ERROR"):
        with store.file_lock(target) as acquired:
            assert acquired is True
            # this lock was broken and another process took the path
            os.remove(target + "-lock")
            _write_owner(target + "-lock", pid="1", start="1")
    assert "pid=1\n" in Path(target + "-lock").read_text()
    assert any("not releasing" in r.message for r in caplog.records)


def test_a_waiter_takes_over_from_a_crashed_downloader(tmp_path, clock):
    # The writer died holding the lock: the next get_path downloads at once.
    cache = tmp_path / STORE / "f.bin"
    with testing.FakeMinimega() as fake:
        _script_download(fake, "f.bin", str(cache), b"data")
        with fake.connect() as mm:
            store = make_store(mm, tmp_path, poll=0.0)
            _write_owner(str(cache) + "-lock", pid="999999999")
            assert Path(store.get_path("f.bin")).read_bytes() == b"data"
    assert clock.sleeps == []
    assert not os.path.exists(str(cache) + "-lock")


def test_breaking_a_stale_lock_loses_the_race_gracefully(tmp_path, monkeypatch):
    store = _build_store_no_mm(tmp_path)
    target = str(tmp_path / STORE / "f")
    _write_owner(target + "-lock", pid="999999999")
    # another waiter removed it first
    monkeypatch.setattr("os.remove", Mock(side_effect=FileNotFoundError()))
    assert store._break_stale_lock(target) is False


def test_a_lock_taken_while_breaking_a_stale_one_is_kept(tmp_path, monkeypatch):
    # Another process tries to take the lock while a waiter is breaking the
    # stale one: it must wait for the break, and its lock must survive.
    import threading

    from minimega import files as files_mod

    store = _build_store_no_mm(tmp_path)
    target = str(tmp_path / STORE / "f")
    _write_owner(target + "-lock", pid="999999999")
    taken = threading.Event()
    at_guard = threading.Event()
    seen_during_break = []
    real_guard = files_mod._lock_guard

    @contextlib.contextmanager
    def guard(directory):
        if threading.current_thread() is gone.thread:
            at_guard.set()  # about to wait for the breaker's guard
        with real_guard(directory):
            yield

    def take():
        store._get_lock(target)
        taken.set()

    def gone(owner):
        gone.thread = threading.Thread(target=take)
        gone.thread.start()
        assert at_guard.wait(5), "the contender never reached the guard"
        # Blocked on the guard: give it a moment to get through if the guard
        # did not hold it, then check that the stale lock is still on disk.
        taken.wait(0.1)
        owner_now = files_mod._read_owner(target + "-lock") or {}
        seen_during_break.append((taken.is_set(), owner_now.get("pid")))
        return True

    gone.thread = None
    monkeypatch.setattr(files_mod, "_lock_guard", guard)
    monkeypatch.setattr(files_mod, "_owner_is_gone", gone)
    assert store._break_stale_lock(target) is True
    gone.thread.join(5)
    assert seen_during_break == [(False, "999999999")]
    assert taken.is_set()
    assert files_mod._read_owner(target + "-lock")["pid"] == str(os.getpid())


@pytest.mark.parametrize(
    ("kill_error", "gone"),
    [(ProcessLookupError(), True), (PermissionError(), False), (None, False)],
)
def test_an_owner_hidden_from_proc_is_gone_only_if_it_does_not_exist(
    monkeypatch, kill_error, gone
):
    from minimega import files as files_mod

    monkeypatch.setattr(files_mod, "_start_time", lambda _pid: None)
    monkeypatch.setattr(
        files_mod.os, "kill", Mock(side_effect=kill_error) if kill_error else Mock()
    )
    import socket as _socket

    owner = {"host": _socket.gethostname(), "pid": "4242", "start": "1"}
    assert files_mod._owner_is_gone(owner) is gone


def test_boot_id_is_empty_without_proc(monkeypatch):
    from minimega import files as files_mod

    monkeypatch.setattr("builtins.open", Mock(side_effect=OSError()))
    assert files_mod._boot_id() == ""


# --- review follow-ups --------------------------------------------------------


def test_extraction_is_refused_without_the_tarfile_data_filter(tmp_path, monkeypatch):
    monkeypatch.delattr(tf, "data_filter", raising=False)
    tar_content = _make_tar_gz([{"name": "archive", "content": b"x"}])
    with testing.FakeMinimega() as fake:
        store = make_store(fake.connect(), tmp_path, poll=0.0, decompress=True)
        cache = str(tmp_path / STORE / "archive")
        _script_download(fake, "archive.tgz", cache + ".tgz", tar_content)
        with pytest.raises(RuntimeError, match="3.10.12, 3.11.4, 3.12"):
            store.get_path("archive.tgz")
    assert not os.path.exists(cache)


def _tar_with(entries):
    """A .tar.gz of (name, type, data-or-link-target) entries."""
    buf = io.BytesIO()
    with tf.open(fileobj=buf, mode="w:gz") as tar:
        for name, kind, value in entries:
            info = tf.TarInfo(name)
            if kind == "dir":
                info.type = tf.DIRTYPE
                tar.addfile(info)
            elif kind == "link":
                info.type = tf.SYMTYPE
                info.linkname = value
                tar.addfile(info)
            else:
                info.size = len(value)
                tar.addfile(info, io.BytesIO(value))
    return buf.getvalue()


@needs_tar_filter
@pytest.mark.parametrize(
    "entries",
    [
        # a link to a sibling member, which is discarded with the staging tree
        [
            ("bundle", "dir", None),
            ("bundle/conf", "link", "../secret"),
            ("secret", "file", b"s"),
        ],
        # a link one level further up, to other files in the store
        [
            ("bundle", "dir", None),
            ("bundle/sub", "dir", None),
            ("bundle/sub/conf", "link", "../../other"),
        ],
        # the expected member is itself a link
        [("bundle", "link", "elsewhere"), ("elsewhere", "file", b"x")],
    ],
)
def test_a_tarball_member_with_links_out_of_it_is_refused(tmp_path, entries):
    with testing.FakeMinimega() as fake:
        store = make_store(fake.connect(), tmp_path, poll=0.0, decompress=True)
        cache = str(tmp_path / STORE / "bundle")
        _script_download(fake, "bundle.tgz", cache + ".tgz", _tar_with(entries))
        with pytest.raises(RuntimeError, match="decompress"):
            store.get_path("bundle.tgz")
    assert not os.path.lexists(cache)
    assert [p.name for p in (tmp_path / STORE).iterdir()] == []


@needs_tar_filter
def test_a_tarball_member_with_links_inside_it_is_published(tmp_path):
    entries = [
        ("bundle", "dir", None),
        ("bundle/real", "file", b"x"),
        ("bundle/sub", "dir", None),
        ("bundle/sub/alias", "link", "../real"),
    ]
    with testing.FakeMinimega() as fake:
        store = make_store(fake.connect(), tmp_path, poll=0.0, decompress=True)
        cache = str(tmp_path / STORE / "bundle")
        _script_download(fake, "bundle.tgz", cache + ".tgz", _tar_with(entries))
        assert store.get_path("bundle.tgz") == cache
    assert (tmp_path / STORE / "bundle" / "sub" / "alias").read_bytes() == b"x"


@pytest.mark.parametrize(
    "backing",
    [
        {"a.qcow2": "a.qcow2"},  # an image backed by itself
        {"a.qcow2": "b.qcow2", "b.qcow2": "a.qcow2"},  # a loop of two
    ],
)
def test_a_looping_backing_chain_is_refused_instead_of_deadlocking(tmp_path, backing):
    with testing.FakeMinimega() as fake:
        # A positive poll advances the fake clock, so a regression that waits
        # on the loop's lock reaches lock_timeout instead of spinning forever.
        store = make_store(fake.connect(), tmp_path, poll=0.5, lock_timeout=5)
        fake.on("file status", _file_status_done())
        for name, parent in backing.items():
            path = tmp_path / STORE / name
            fake.on(
                f"file get {STORE}/{name}",
                lambda _c, _m, path=path: (_qcow2_child(path), [testing.resp()])[1],
            )
            fake.on(f"disk info {STORE}/{name}", _disk_info_with_backing(parent))
        with pytest.raises(ValueError, match="loops back"):
            store.get_path("a.qcow2")
    # nothing half-fetched is left to be mistaken for a cached image
    assert not (tmp_path / STORE / "a.qcow2").exists()
    assert not list((tmp_path / STORE).glob("*-lock"))


def test_after_waiting_for_a_writer_a_missing_backing_file_is_fetched(tmp_path):
    # Another writer published child.qcow2 and was killed before fetching its
    # backing file; this process waited for its lock to go.
    child = tmp_path / STORE / "child.qcow2"
    base = tmp_path / STORE / "base.qcow2"
    with testing.FakeMinimega() as fake:
        store = make_store(fake.connect(), tmp_path, poll=0.0)
        fake.on(f"disk info {STORE}/child.qcow2", _disk_info_with_backing("base.qcow2"))
        fake.on(f"disk info {STORE}/base.qcow2", _disk_info_no_backing())
        fake.on("file status", _file_status_done())
        fake.on(f"file get {STORE}/base.qcow2", _make_writer(str(base), b"base"))
        calls = []
        real_lock = store.file_lock

        @__import__("contextlib").contextmanager
        def busy_once(location):
            if not calls:
                calls.append(location)
                _qcow2_child(child)  # the other writer publishes it
                yield False
            else:
                with real_lock(location) as acquired:
                    yield acquired

        store.file_lock = busy_once
        store._wait_for_lock = lambda _location: None
        assert store._minimega_get_data(str(child), "child.qcow2") == (str(child), "")
    assert base.read_bytes() == b"base"


def test_consistency_compares_directories_file_by_file(tmp_path):
    def listing(host, size):
        return [
            testing.table(
                host,
                testing.FILE_LIST_HEADER,
                {"name": f"{STORE}/d/a", "size": "1"},
                {"name": f"{STORE}/d/sub/b", "size": size},
            )
        ]

    with testing.FakeMinimega() as fake:
        fake.on("mesh status", _mesh_status(size=2))
        fake.on(f"file list {STORE}/d recursive", listing("h1", "2"))
        fake.on(f"mesh send all file list {STORE}/d recursive", listing("h2", "3"))
        store = make_store(fake.connect(), tmp_path)
        assert store._check_mesh_file_consistency(f"{STORE}/d")["consistent"] is False


def test_consistency_fails_when_the_local_copy_changes_during_the_check(tmp_path):
    with testing.FakeMinimega() as fake:
        fake.on("mesh status", _mesh_status(size=2))
        fake.on(
            f"file list {STORE}/f recursive",
            _file_list_row(f"{STORE}/f", size="1"),
            _file_list_row(f"{STORE}/f", size="2"),
        )
        fake.on(
            f"mesh send all file list {STORE}/f recursive",
            _file_list_row(f"{STORE}/f", size="1", host="h2"),
        )
        store = make_store(fake.connect(), tmp_path)
        assert store._check_mesh_file_consistency(f"{STORE}/f")["consistent"] is False


def test_replacing_a_directory_image_removes_the_old_tree(tmp_path):
    store = _build_store_no_mm(tmp_path, decompress=True)
    target = tmp_path / STORE / "bundle"
    target.mkdir()
    (target / "old").write_text("old")

    def extract(_archive):
        target.mkdir()
        (target / "new").write_text("new")
        return str(target)

    store.get_path = Mock(side_effect=extract)
    store.remove_file = Mock()
    assert store._expand_replacing("bundle.tgz", force=True) == str(target)
    assert [p.name for p in target.iterdir()] == ["new"]
    assert [p.name for p in (tmp_path / STORE).iterdir()] == ["bundle"]


def test_remove_file_waits_out_a_transfer_and_deletes_what_it_republished(
    tmp_path, clock
):
    # file delete does not cancel a running transfer, which publishes the file
    # again when it finishes.
    store = _build_store_no_mm(tmp_path, poll=1)
    store.mm.file_delete = Mock()
    store.mm.mesh_send = Mock(return_value=[])
    store._transferring = Mock(side_effect=[True, True, False, False])
    store._check_mesh_file_consistency = Mock(
        side_effect=[
            {"consistent": True, "exists": True, "mesh_responses": []},
            {"consistent": True, "exists": False, "mesh_responses": []},
        ]
    )
    store.remove_file("file.txt")
    assert store.mm.file_delete.call_count == 2
    assert store._check_mesh_file_consistency.call_count == 2


def test_transferring_matches_the_file_and_paths_below_it(tmp_path):
    def status(*names):
        return [
            testing.table(
                "h1", testing.FILE_STATUS_HEADER, *({"filename": n} for n in names)
            )
        ]

    with testing.FakeMinimega() as fake:
        fake.on("file status", status(f"{STORE}/other"))
        fake.on("mesh send all file status", status(f"{STORE}/dir/x", f"{STORE}/dirty"))
        store = make_store(fake.connect(), tmp_path)
        assert store._transferring(f"{STORE}/dir") is True
        assert store._transferring(f"{STORE}/di") is False
        assert store._transferring(f"{STORE}/other") is True


@pytest.mark.skipif(os.geteuid() == 0, reason="root can read any file")
def test_a_lock_whose_owner_cannot_be_read_is_never_broken(tmp_path, clock):
    # Another user's record in a shared cache: its owner is unknown, however
    # old the lock is.
    store = _build_store_no_mm(tmp_path, lock_timeout=3, poll=1)
    target = str(tmp_path / STORE / "f")
    lock = Path(target + "-lock")
    _write_owner(str(lock), pid="999999999")
    old = lock.stat().st_mtime - 3600
    os.utime(lock, (old, old))
    lock.chmod(0)
    try:
        assert store._break_stale_lock(target) is False
        with pytest.raises(TimeoutError):
            store._wait_for_lock(target)
        assert lock.exists()
    finally:
        lock.chmod(0o600)


@pytest.mark.parametrize("umask", [0o022, 0o002, 0o077])
def test_locks_and_cached_files_get_the_mode_open_would_give(tmp_path, umask):
    store = _build_store_no_mm(tmp_path)
    target = str(tmp_path / STORE / "f")
    previous = os.umask(umask)
    try:
        assert store._get_lock(target) is True
        lock_mode = os.stat(target + "-lock").st_mode & 0o777
        store._release_lock(target)
        store.add_file_from_content("x", "note.txt", force=False, broadcast=False)
        file_mode = (tmp_path / STORE / "note.txt").stat().st_mode & 0o777
    finally:
        os.umask(previous)
    assert lock_mode == file_mode == 0o666 & ~umask


def test_a_failed_peer_listing_is_not_read_as_an_empty_one(tmp_path):
    # With raise_errors=False the peer's error comes back as a row with no
    # table. It must not count as "this host has no such file".
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.on("mesh status", _mesh_status(size=2))
        fake.on(f"file list {STORE}/f recursive", _file_list_empty("h1"))
        fake.on(
            f"mesh send all file list {STORE}/f recursive",
            [testing.resp("h2", error="permission denied")],
        )
        with fake.connect(raise_errors=False) as mm:
            store = make_store(mm, tmp_path)
            result = store._check_mesh_file_consistency(f"{STORE}/f")
    assert result["consistent"] is False
    assert result["errors"] == {"h2": "permission denied"}


def test_remove_file_does_not_accept_a_failed_peer_listing(tmp_path, clock):
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.on("mesh status", _mesh_status(size=2))
        fake.ok(f"file delete {STORE}/f", f"mesh send all file delete {STORE}/f")
        fake.on("file status", _file_status_done())
        fake.on("mesh send all file status", _file_status_done("h2"))
        fake.on(f"file list {STORE}/f recursive", _file_list_empty("h1"))
        fake.on(
            f"mesh send all file list {STORE}/f recursive",
            [testing.resp("h2", error="permission denied")],
        )
        with fake.connect(raise_errors=False) as mm:
            store = make_store(mm, tmp_path, poll=1, mesh_timeout=5)
            with pytest.raises(OSError, match="did not all report it deleted"):
                store.remove_file("f")


def test_a_forced_image_replaces_peer_copies_even_without_a_local_one(tmp_path):
    # The other hosts may still have an old image that file get would not
    # replace, so they are cleared once the new image decompressed cleanly.
    store = _build_store_no_mm(tmp_path, decompress=True)
    target = tmp_path / STORE / "disk.qcow2"
    events = []

    def extract(_archive):
        target.write_bytes(b"new image")
        events.append("decompressed")
        return str(target)

    store.get_path = Mock(side_effect=extract)
    store.remove_file = Mock(side_effect=lambda name: events.append(f"removed {name}"))
    assert store._expand_replacing("disk.qcow2.xz", force=True) == str(target)
    assert events == ["decompressed", "removed disk.qcow2"]
    assert target.read_bytes() == b"new image"


def test_a_failed_forced_image_leaves_the_peers_alone(tmp_path):
    store = _build_store_no_mm(tmp_path, decompress=True)
    store.get_path = Mock(side_effect=RuntimeError("Unable to decompress"))
    store.remove_file = Mock()
    with pytest.raises(RuntimeError):
        store._expand_replacing("disk.qcow2.xz", force=True)
    store.remove_file.assert_not_called()


def test_an_unforced_image_never_clears_the_peers(tmp_path):
    store = _build_store_no_mm(tmp_path, decompress=True)
    store.get_path = Mock(return_value=str(tmp_path / STORE / "disk.qcow2"))
    store.remove_file = Mock()
    store._expand_replacing("disk.qcow2.xz", force=False)
    store.remove_file.assert_not_called()


def _empty_dir_check(tmp_path, *, local_has_dir, peer_has_dir):
    target = f"{STORE}/emptydir"
    entry = {"dir": "<dir>", "name": target, "size": "4096"}
    with testing.FakeMinimega(hosts=["localhost"]) as fake:
        fake.on("mesh status", _mesh_status(size=2))
        fake.on(f"file list {target} recursive", _file_list_empty())
        fake.on(f"mesh send all file list {target} recursive", _file_list_empty("h2"))
        _script_parent_listing(
            fake,
            *([entry] if local_has_dir else []),
            mesh_rows=[dict(entry, size="512")] if peer_has_dir else [],
        )
        store = make_store(fake.connect(), tmp_path)
        return store._check_mesh_file_consistency(target)


@pytest.mark.parametrize(
    ("local_has_dir", "peer_has_dir", "consistent", "exists"),
    [
        (True, True, True, True),  # an empty directory everywhere
        (False, False, True, False),  # gone everywhere
        (True, False, False, True),  # the peer lacks the directory
        (False, True, False, False),  # the peer still has it (a failed delete)
    ],
)
def test_an_empty_directory_is_told_apart_from_a_missing_path(
    tmp_path, local_has_dir, peer_has_dir, consistent, exists
):
    result = _empty_dir_check(
        tmp_path, local_has_dir=local_has_dir, peer_has_dir=peer_has_dir
    )
    assert (result["consistent"], result["exists"]) == (consistent, exists)
    assert result["present_on"] == {"localhost": local_has_dir, "h2": peer_has_dir}


def test_remove_file_waits_for_an_empty_directory_left_on_a_peer(tmp_path, clock):
    target = f"{STORE}/emptydir"
    entry = {"dir": "<dir>", "name": target, "size": "4096"}
    with testing.FakeMinimega(hosts=["localhost"]) as fake:
        fake.on("mesh status", _mesh_status(size=2))
        fake.ok(f"file delete {target}", f"mesh send all file delete {target}")
        fake.on("file status", _file_status_done())
        fake.on("mesh send all file status", _file_status_done("h2"))
        fake.on(f"file list {target} recursive", _file_list_empty())
        fake.on(f"mesh send all file list {target} recursive", _file_list_empty("h2"))
        _script_parent_listing(fake, mesh_rows=[entry])  # h2 still has it
        store = make_store(fake.connect(), tmp_path, poll=1, mesh_timeout=3)
        with pytest.raises(OSError, match="did not all report it deleted"):
            store.remove_file("emptydir")
        # the leftover directory was deleted again
        assert len(fake.calls(f"mesh send all file delete {target}")) > 1


def _qcow2_with_backing(path, name):
    """A minimal QCOW2 header naming backing file ``name`` (at offset 64)."""
    raw = name.encode()
    header = (
        b"QFI\xfb"
        + (3).to_bytes(4, "big")
        + (64).to_bytes(8, "big")
        + len(raw).to_bytes(4, "big")
    )
    Path(path).write_bytes(header.ljust(64, b"\0") + raw)


def test_workers_fetching_a_looping_chain_from_both_ends_both_fail(tmp_path):
    # Worker A holds a.qcow2 and needs b.qcow2; worker B holds b.qcow2 and
    # needs a.qcow2. With no lock_timeout they would wait for each other
    # forever; each must instead see the loop in the other's cached header.
    import threading

    written = {"a": threading.Event(), "b": threading.Event()}
    other = {"a": "b", "b": "a"}

    def file_get(name):
        def handle(_cmd, _m):
            _qcow2_with_backing(
                tmp_path / STORE / f"{name}.qcow2", f"{other[name]}.qcow2"
            )
            written[name].set()
            return [testing.resp()]

        return handle

    def disk_info(name):
        def handle(_cmd, _m):
            written[other[name]].wait(10)  # both images are on disk first
            return _disk_info_with_backing(f"{other[name]}.qcow2")

        return handle

    with testing.FakeMinimega() as fake:
        fake.on("file status", _file_status_done())
        for name in "ab":
            fake.on(f"file get {STORE}/{name}.qcow2", file_get(name))
            fake.on(f"disk info {STORE}/{name}.qcow2", disk_info(name))
        outcome = {}

        def worker(name):
            with fake.connect() as mm:
                store = make_store(mm, tmp_path, poll=0.01, lock_timeout=None)
                try:
                    store.get_path(f"{name}.qcow2")
                    outcome[name] = "fetched"
                except (ValueError, FileNotFoundError) as exc:
                    outcome[name] = exc

        threads = [
            threading.Thread(target=worker, args=(n,), daemon=True) for n in "ab"
        ]
        for t in threads:
            t.start()
        for t in threads:
            t.join(20)
        assert not any(t.is_alive() for t in threads), "the workers deadlocked"
    assert set(outcome) == {"a", "b"}
    # Neither fetches the loop. The first to see it raises ValueError and
    # removes its image; the other may see that first, then finds the image
    # it waited for gone, and raises FileNotFoundError instead.
    assert all(isinstance(e, Exception) for e in outcome.values()), outcome
    loops = [e for e in outcome.values() if isinstance(e, ValueError)]
    assert loops and all("loops back" in str(e) for e in loops), outcome
    # neither left a lock or a half-fetched image behind
    assert sorted(p.name for p in (tmp_path / STORE).iterdir()) == []


def test_a_cached_header_names_its_backing_file(tmp_path):
    from minimega import files as files_mod

    image = tmp_path / "child.qcow2"
    _qcow2_with_backing(image, "base.qcow2")
    assert files_mod._qcow2_backing_name(str(image)) == "base.qcow2"
    _qcow2_child(image)  # offset set but no name stored: not readable
    assert files_mod._qcow2_backing_name(str(image)) is None
    image.write_bytes(b"not an image")
    assert files_mod._qcow2_backing_name(str(image)) is None


def test_losing_the_race_after_breaking_a_stale_lock_waits_instead_of_failing(
    tmp_path,
):
    # This waiter breaks a crashed owner's lock, but another takes it before
    # this one's retry: that is contention, not an error.
    store = _build_store_no_mm(tmp_path)
    target = str(tmp_path / STORE / "f")
    real_get = store._get_lock
    calls = []

    def get_lock(location):
        calls.append(location)
        if len(calls) == 2:
            raise FileExistsError(location)
        return real_get(location)

    store._get_lock = get_lock
    _write_owner(target + "-lock", pid="999999999")
    with store.file_lock(target) as acquired:
        assert acquired is None
    assert len(calls) == 2
    # other acquisition errors still propagate
    store._get_lock = Mock(side_effect=[FileExistsError(target), PermissionError("ro")])
    _write_owner(target + "-lock", pid="999999999")
    with pytest.raises(PermissionError):
        with store.file_lock(target):
            pass


def test_concurrent_forced_imports_of_one_image_take_turns(tmp_path):
    # Two imports replace the same image: each moves it aside and back, so
    # the second must wait until the first has put its image in place.
    import threading

    store = _build_store_no_mm(tmp_path, decompress=True)
    target = tmp_path / STORE / "disk.qcow2"
    target.write_bytes(b"old")
    inside = threading.Lock()
    overlaps = []
    first_in = threading.Event()
    second_waiting = threading.Event()

    def extract(_archive):
        if not inside.acquire(blocking=False):
            overlaps.append(threading.current_thread().name)
            return str(target)
        try:
            first_in.set()
            target.write_bytes(threading.current_thread().name.encode())
            # stay inside until the other import waits for the lock
            if threading.current_thread().name == "a":
                assert second_waiting.wait(5), "the second import never contended"
            return str(target)
        finally:
            inside.release()

    store.get_path = Mock(side_effect=extract)
    store.remove_file = Mock()
    store.poll = 0.01
    results = {}

    def run(name):
        results[name] = store._expand_replacing("disk.qcow2.xz", force=True)

    real_wait = store._wait_for_lock

    def wait_for_lock(location):
        if threading.current_thread().name == "b":
            second_waiting.set()  # b found a's import lock and waits for it
        real_wait(location)

    store._wait_for_lock = wait_for_lock
    threads = [threading.Thread(target=run, args=(n,), name=n) for n in ("a", "b")]
    threads[0].start()
    assert first_in.wait(5)
    threads[1].start()
    for t in threads:
        t.join(10)
    assert not any(t.is_alive() for t in threads), "an import never finished"
    assert second_waiting.is_set(), "the second import never contended"
    assert overlaps == [] and results == {"a": str(target), "b": str(target)}
    assert target.read_bytes() == b"b"  # the last import wins, whole
    leftovers = sorted(p.name for p in target.parent.iterdir())
    assert leftovers == ["disk.qcow2"]


def test_get_path_raises_a_file_get_error_returned_as_a_row(tmp_path):
    with testing.FakeMinimega() as fake:
        fake.on(f"file get {STORE}/f.bin", [testing.resp(error="permission denied")])
        fake.on("file status", _file_status_done())
        store = make_store(fake.connect(raise_errors=False), tmp_path, poll=0.0)
        with pytest.raises(_bindings.Error, match="permission denied"):
            store.get_path("f.bin")
    assert not (tmp_path / STORE / "f.bin").exists()


def test_get_path_raises_when_the_transfer_left_no_file(tmp_path):
    # file get was accepted and file status is empty, but nothing was written.
    with testing.FakeMinimega() as fake:
        fake.ok(f"file get {STORE}/f.bin")
        fake.on("file status", _file_status_done())
        store = make_store(fake.connect(), tmp_path, poll=0.0)
        with pytest.raises(FileNotFoundError, match="does not exist"):
            store.get_path("f.bin")
        assert fake.calls(re.compile(r"disk info .*")) == []


def test_get_path_raises_a_disk_info_error_returned_as_a_row(tmp_path):
    with testing.FakeMinimega() as fake:
        cache = str(tmp_path / STORE / "img.qcow2")
        fake.on(f"file get {STORE}/img.qcow2", _make_writer(cache))
        fake.on("file status", _file_status_done())
        fake.on(re.compile(r"disk info .*"), [testing.resp(error="qemu-img failed")])
        store = make_store(fake.connect(raise_errors=False), tmp_path, poll=0.0)
        with pytest.raises(_bindings.Error, match="qemu-img failed"):
            store.get_path("img.qcow2")
    assert not os.path.exists(cache)  # not left behind without its check


def test_check_mesh_transfer_waits_for_transfers_below_a_directory(tmp_path, clock):
    mm_file_path = f"{STORE}/bundle"
    with testing.FakeMinimega() as fake:
        fake.on(
            "mesh send all file status",
            _mesh_file_status(f"{mm_file_path}/part1"),
            _mesh_file_status(f"{STORE}/bundle-other"),  # not below it
        )
        _setup_consistency_ok(fake, mm_file_path, size=2)
        store = make_store(fake.connect(), tmp_path, poll=0.25)
        assert store.check_mesh_transfer(mm_file_path) is True
        # the consistency check ran only once the subtree was idle
        assert len(fake.calls("mesh send all file status")) == 2
        assert len(fake.calls(f"file list {mm_file_path} recursive")) == 2


@pytest.mark.parametrize("name", ["disk-lock", "sub/disk.import-lock"])
def test_names_that_look_like_locks_are_refused(tmp_path, name):
    store = _build_store_no_mm(tmp_path)
    with pytest.raises(ValueError, match="as locks do"):
        store.add_file_from_content("x", name, force=False, broadcast=False)
    with pytest.raises(ValueError, match="as locks do"):
        store.remove_file(name)


def test_a_directory_download_waits_for_every_file_in_it(tmp_path, clock):
    bundle = tmp_path / STORE / "bundle"
    status = [
        [
            testing.table(
                "localhost",
                testing.FILE_STATUS_HEADER,
                {"filename": f"{STORE}/bundle/part"},
            )
        ]
    ]

    def get(_cmd, _m):
        (bundle / "sub").mkdir(parents=True)
        (bundle / "sub" / "part").write_bytes(b"x")
        return [testing.resp()]

    with testing.FakeMinimega() as fake:
        fake.on(f"file get {STORE}/bundle", get)
        fake.on("file status", *status, _file_status_done())
        fake.on(re.compile(r"disk info .*"), RuntimeError("not an image"))
        fake.on(f"file list {STORE}/bundle recursive", _bundle_listing("localhost"))
        fake.on(
            f"mesh send all file list {STORE}/bundle recursive", _bundle_listing("h2")
        )
        store = make_store(fake.connect(), tmp_path, poll=0.5)
        assert store.get_path("bundle") == str(bundle)
        assert fake.calls("file status") == ["file status"] * 2
        assert fake.calls(re.compile(r"disk info .*")) == []  # not an image


def _bundle_listing(host, *names):
    names = names or ("sub/part",)
    rows = [{"name": f"{STORE}/bundle/{n}", "size": "1"} for n in names]
    return [testing.table(host, testing.FILE_LIST_HEADER, *rows)]


def test_a_directory_missing_a_file_is_not_cached(tmp_path):
    # One file's transfer failed: the peer has two files, only one arrived.
    bundle = tmp_path / STORE / "bundle"

    def get(_cmd, _m):
        (bundle / "sub").mkdir(parents=True)
        (bundle / "sub" / "part").write_bytes(b"x")
        return [testing.resp()]

    with testing.FakeMinimega() as fake:
        fake.on(f"file get {STORE}/bundle", get)
        fake.on("file status", _file_status_done())
        fake.on(f"file list {STORE}/bundle recursive", _bundle_listing("localhost"))
        fake.on(
            f"mesh send all file list {STORE}/bundle recursive",
            _bundle_listing("h2", "sub/part", "sub/lost"),
        )
        store = make_store(fake.connect(), tmp_path)
        with pytest.raises(FileNotFoundError, match="transfers failed"):
            store.get_path("bundle")
    assert not bundle.exists()


def test_get_file_size_refuses_a_directory_holding_one_file(tmp_path):
    store = _build_store_no_mm(tmp_path)
    store.list_contents = Mock(return_value=[("", "d/only", "5")])
    with pytest.raises(RuntimeError, match="is a directory"):
        store.get_file_size("d")


def test_a_peer_missing_from_the_parent_listing_is_not_proof_of_deletion(tmp_path):
    with testing.FakeMinimega() as fake:
        fake.on("mesh status", _mesh_status(size=2))
        fake.on(f"file list {STORE}/f recursive", _file_list_empty())
        fake.on(f"mesh send all file list {STORE}/f recursive", _file_list_empty("h2"))
        fake.on(f"file list {STORE}", [testing.table("localhost", ["name"])])
        fake.on(f"mesh send all file list {STORE}", [])  # h2 did not answer
        store = make_store(fake.connect(), tmp_path)
        result = store._check_mesh_file_consistency(f"{STORE}/f")
    assert result["consistent"] is False
    assert "h2" in result["errors"]


def test_check_mesh_transfer_waits_for_a_local_transfer(tmp_path, clock):
    mm_file_path = f"{STORE}/file"
    with testing.FakeMinimega() as fake:
        _setup_consistency_ok(fake, mm_file_path, size=2)
        fake.on("file status", _mesh_file_status(mm_file_path), _file_status_done())
        fake.on("mesh send all file status", _file_status_done("h2"))
        store = make_store(fake.connect(), tmp_path, poll=0.25)
        assert store.check_mesh_transfer(mm_file_path) is True
        assert len(fake.calls("file status")) == 2


def test_a_timed_out_delete_is_reported_as_unknown(tmp_path):
    store = _build_store_no_mm(tmp_path)
    store.mm.file_delete = Mock(side_effect=TimeoutError("timed out"))
    with pytest.raises(OSError, match="whether the hosts deleted it is unknown"):
        store.remove_file("f")


def test_add_image_file_holds_the_import_lock_throughout(tmp_path):
    store = _build_store_no_mm(tmp_path, decompress=True)
    lock = tmp_path / STORE / "disk.qcow2.import-lock"
    held = []
    store.add_file = Mock(side_effect=lambda *_a, **_k: held.append(lock.exists()))
    store._broadcast_or_raise = Mock(side_effect=lambda *_a: held.append(lock.exists()))

    def extract(_archive):
        held.append(lock.exists())
        (tmp_path / STORE / "disk.qcow2").write_bytes(b"new")
        return str(tmp_path / STORE / "disk.qcow2")

    store.get_path = Mock(side_effect=extract)
    store.remove_file = Mock()
    assert store.add_image_file("/tmp/disk.qcow2.xz") is True
    assert held == [True, True, True] and not lock.exists()


def test_a_failed_chmod_does_not_leak_the_file(tmp_path, monkeypatch):
    from minimega import files as files_mod

    store = _build_store_no_mm(tmp_path)
    monkeypatch.setattr(files_mod.os, "fchmod", Mock(side_effect=OSError("ro")))
    before = len(os.listdir("/proc/self/fd"))
    for _ in range(3):
        with pytest.raises(OSError, match="ro"):
            store._get_lock(str(tmp_path / STORE / "f"))
        with pytest.raises(OSError, match="ro"):
            store.add_file_from_content("x", "n.txt", force=False, broadcast=False)
    assert len(os.listdir("/proc/self/fd")) == before
    assert list((tmp_path / STORE).iterdir()) == []


# --- review follow-ups (2) ----------------------------------------------------


def test_a_forced_import_in_a_subdirectory_removes_that_image(tmp_path):
    store = _build_store_no_mm(tmp_path, decompress=True)
    target = tmp_path / STORE / "sub" / "disk.qcow2"
    target.parent.mkdir(parents=True)
    store.get_path = Mock(side_effect=lambda _a: target.write_bytes(b"new"))
    store.remove_file = Mock()
    store._expand_replacing("sub/disk.qcow2.xz", force=True)
    # not a same-named image at the top of the store
    store.remove_file.assert_called_once_with(os.path.join("sub", "disk.qcow2"))


def test_a_failed_file_status_counts_as_a_transfer(tmp_path):
    with testing.FakeMinimega() as fake:
        fake.on("file status", [testing.resp("localhost", error="busy")])
        fake.on("mesh send all file status", _file_status_done("h2"))
        store = make_store(fake.connect(raise_errors=False), tmp_path)
        assert store._transferring(f"{STORE}/f") is True
        fake.on("file status", _file_status_done())
        assert store._transferring(f"{STORE}/f") is False


def test_a_file_only_its_parent_lists_is_compared_again(tmp_path):
    # The recursive listing missed the file, but the parent shows it as a
    # regular file: it changed in between, so the result is not trusted.
    with testing.FakeMinimega() as fake:
        fake.on("mesh status", _mesh_status(size=2))
        fake.on(f"file list {STORE}/f recursive", _file_list_empty())
        fake.on(
            f"mesh send all file list {STORE}/f recursive",
            _file_list_row(f"{STORE}/f", host="h2"),
        )
        _script_parent_listing(
            fake,
            {"name": f"{STORE}/f", "size": "10"},
            mesh_rows=[{"name": f"{STORE}/f", "size": "10"}],
        )
        store = make_store(fake.connect(), tmp_path)
        result = store._check_mesh_file_consistency(f"{STORE}/f")
    assert result["consistent"] is False
    assert "localhost" in result["errors"]


def test_a_waiter_takes_over_a_download_whose_owner_died(tmp_path):
    store = _build_store_no_mm(tmp_path)
    path = str(tmp_path / STORE / "f")
    held = iter([None, True])

    @contextlib.contextmanager
    def file_lock(_location):
        yield next(held)

    store.file_lock = file_lock
    # The lock is broken (its owner is gone) and nothing was written.
    store._wait_for_lock = Mock(return_value=True)
    store._download = Mock(return_value=(path, ""))
    assert store._minimega_get_data(path, "f") == (path, "")
    store._download.assert_called_once_with(path, "f", False)


def test_a_released_lock_without_the_file_is_still_a_failure(tmp_path):
    store = _build_store_no_mm(tmp_path)
    path = str(tmp_path / STORE / "f")

    @contextlib.contextmanager
    def file_lock(_location):
        yield None

    store.file_lock = file_lock
    store._wait_for_lock = Mock(return_value=False)  # the owner's download failed
    store._download = Mock()
    assert store._minimega_get_data(path, "f") == ("", "failed")
    store._download.assert_not_called()


def test_an_archive_is_fetched_by_its_requested_name(tmp_path):
    # "disk" is a dangling link to "other": the archive is still disk.xz.
    store = _build_store_no_mm(tmp_path, decompress=True)
    cache = tmp_path / STORE
    (cache / "disk").symlink_to("other")
    fetched = []

    def get(location, _filename, backing=True):
        fetched.append(location)
        Path(location).write_bytes(lzma.compress(b"image"))
        return True

    store._minimega_get_file = get
    store._backing_or_remove = Mock()
    store.get_path("disk.xz")
    assert fetched == [str(cache / "disk.xz")]
    assert (cache / "other").read_bytes() == b"image"
