# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Smoke tests of the minimega Python package against a real minimega running
topology.mm: every hand-written module, plus checks that the fake server in
minimega.testing matches what minimega really sends.
"""

import hashlib
import ipaddress
import os
import re
import tarfile
import time
import uuid as uuidlib
from pathlib import Path
from typing import Final

import minimega
import pytest
from minimega import cc, files, hosts, responses, testing, vms

from conftest import VMS, socket_path

# exec_wait waits indefinitely by default; a missing response fails the test.
EXEC_TIMEOUT: Final[float] = 120.0

# Names unique to this run, so leftovers from an earlier run cannot interfere.
RUN: Final[str] = uuidlib.uuid4().hex[:8]


def _require(mm, vm, *tools):
    """Skip unless the guest has every one of ``tools`` on its PATH."""
    missing = [
        t
        for t in tools
        if cc.CC(mm)
        .exec_wait(vm, f"sh -c 'command -v {t}'", timeout=EXEC_TIMEOUT)
        .exitcode
    ]
    if missing:
        pytest.skip(f"guest {vm} lacks {', '.join(missing)}")


def _eventually(check, timeout=120.0, interval=1.0):
    """
    Call ``check(remaining)`` until it returns a true value, failing after
    ``timeout`` seconds. ``remaining`` is the time left, so a check that waits
    (``_exec``) returns before the deadline instead of outliving it. A result
    that arrives after the deadline is rejected; this does not interrupt a
    request exec_wait has already sent, which the connection's timeout bounds.
    """
    deadline = time.monotonic() + timeout
    while True:
        remaining = deadline - time.monotonic()
        if remaining <= 0:  # checked before starting another attempt
            pytest.fail(
                f"condition not met within {timeout}s: {check.__doc__ or check}"
            )
        result = check(remaining)
        if result and time.monotonic() > deadline:
            pytest.fail(
                f"condition met only after {timeout}s: {check.__doc__ or check}"
            )
        if result:
            return result
        time.sleep(min(interval, max(0.0, deadline - time.monotonic())))


def _exec(mm, vm, cmd, remaining):
    """
    cc.exec_wait, bounded by an _eventually budget: its timeout covers finding
    the client, the response and the exit code (its default is unbounded).
    """
    return cc.CC(mm).exec_wait(vm, cmd, timeout=remaining)


# --- client ------------------------------------------------------------------


def test_connect_checks_the_version(mm):
    # The bindings were generated from this minimega, so the versions match.
    assert mm.check_version() is True


def test_connect_rejects_a_missing_socket(tmp_path):
    with pytest.raises(FileNotFoundError):
        minimega.connect(str(tmp_path / "minimega"))


def test_paths_come_from_minimega(mm, base_dir, files_dir):
    assert mm.base_dir() == base_dir
    assert mm.files_dir() == files_dir
    assert mm.flags()["base"] == base_dir


def test_socket_timeout_is_restored_after_connecting(base_dir):
    with minimega.connect(socket_path(base_dir), timeout=30, version_timeout=5) as mm:
        assert mm._socket.gettimeout() == 30


def test_errors_as_rows_returns_a_failing_command_as_rows(mm):
    with pytest.raises(minimega.Error):
        mm.cc_exitcode("999999", "no-such-client")
    resps = mm._call(mm.cc_exitcode, "999999", "no-such-client", all_hosts=True)
    assert responses.errors(resps)
    assert mm._raise_errors is True


# --- hosts -------------------------------------------------------------------


def test_hosts(mm, running):
    (host,) = hosts.Hosts(mm).list()
    assert host.name and host.cpus > 0 and host.memtotal > 0
    assert len(host.load) == 3
    assert host.uptime.total_seconds() > 0
    again = hosts.Hosts(mm).get(host.name)  # a second sample: uptime and load move
    assert (again.name, again.cpus, again.memtotal) == (
        host.name,
        host.cpus,
        host.memtotal,
    )
    assert host.qemu  # minimega reports the host's QEMU version
    assert again.cpu_commit_ratio > 0  # the VMs commit vCPUs
    assert hosts.Hosts(mm).mesh_size() == 1


def test_history(mm_root):
    mm_root.version()
    (commands,) = hosts.Hosts(mm_root).command_history().values()
    assert any("version" in line for line in commands)


# --- vms -----------------------------------------------------------------------


def test_vm_info(mm, running, namespace):
    found = {vm.name: vm for vm in mm.vms.list()}
    assert sorted(found) == list(VMS)
    (host,) = {vm.host for vm in found.values()}
    for name, vm in found.items():
        assert vm.state == "RUNNING"
        assert vm.type == "kvm"
        assert vm.namespace == namespace
        assert vm.uuid == running[name][0]
        assert vm.id.isdigit() and vm.pid.isdigit()
        assert vm.data and vm.data["Name"] == name
    assert host == running["py-1"][1]
    assert found["py-1"].tags == {"role": "web"}
    assert found["py-3"].tags == {"role": "db"}


def test_vm_info_summary_and_get(mm, running):
    summary = mm.vms.list(summary=True)
    assert {vm.name for vm in summary} == set(VMS)
    assert mm.vms.get("py-2", summary=True).uuid == running["py-2"][0]
    assert mm.vms.get("py-2").uuid == running["py-2"][0]
    assert mm.vms.get("no-such-vm") is None


def test_list_filters(mm, running):
    web = mm.vms.list({"tags": ("~", '"web"')})
    assert sorted(vm.name for vm in web) == ["py-1", "py-2"]
    named = mm.vms.list({"name": ("!=", "py-1"), "state": ("=", "RUNNING")})
    assert sorted(vm.name for vm in named) == ["py-2", "py-3"]


def test_virtio_serial_path(mm, running, base_dir):
    # Only py-3 has "vm config virtio-ports 1".
    assert os.path.exists(mm.vms.get("py-3").virtio_serial_path(base_dir))
    assert not os.path.exists(mm.vms.get("py-1").virtio_serial_path(base_dir))


def test_accessors(mm, running):
    # mm.vms, mm.hosts and mm.miniccc are the helper classes bound to mm.
    assert sorted(vm.name for vm in mm.vms.list()) == list(VMS)
    # two samples: uptime and other columns move, the identity does not
    assert vms.VMs(mm).get("py-2").uuid == mm.vms.get("py-2").uuid
    assert [vm.name for vm in mm.vms.list({"tags": ("~", '"db"')})] == ["py-3"]
    (host,) = mm.hosts.list()
    assert mm.hosts.get(host.name).cpus == host.cpus
    assert mm.hosts.mesh_size() == 1
    result = mm.miniccc.exec_wait("py-1", "hostname", timeout=EXEC_TIMEOUT)
    assert (result.exitcode, result.stdout) == (0, "py-1")
    assert {c.uuid for c in mm.miniccc.clients()} >= {u for u, _ in running.values()}


# --- cc ----------------------------------------------------------------------


def test_cc_clients(mm, running):
    # Building the records validates every IP and MAC address miniccc reports.
    clients = {c.uuid: c for c in cc.CC(mm).clients()}
    for name, (uuid, host) in running.items():
        assert clients[uuid].hostname == name
        assert clients[uuid].host == host
        assert clients[uuid].os == "linux"
        assert all(isinstance(ip, ipaddress._BaseAddress) for ip in clients[uuid].ips)
    # a VM is located by name, and its client by UUID
    for name, (uuid, host) in running.items():
        assert mm.miniccc.locate_client(name, grace=30) == (uuid, host)


def test_exec_wait(mm, running):
    result = cc.CC(mm).exec_wait("py-1", "hostname", timeout=EXEC_TIMEOUT)
    assert (result.exitcode, result.stdout) == (0, "py-1")


def test_exec_wait_reports_stderr_and_exit_status(mm, running):
    result = cc.CC(mm).exec_wait(
        "py-2", "sh -c 'echo out; echo err >&2; exit 3'", timeout=EXEC_TIMEOUT
    )
    assert (result.exitcode, result.stdout, result.stderr) == (3, "out", "err")


def test_exec_wait_leaves_no_filter(mm, running):
    cc.CC(mm).exec_wait("py-3", "true", timeout=EXEC_TIMEOUT)
    assert responses.first_row(mm.cc_filter()) == {}


def test_commands_records(mm, running):
    uuid, host = running["py-1"]
    with mm.cc_filtered(f"uuid={uuid}"):
        cmd_id = cc.command_id_for_host(mm.cc_exec_once("echo records"), host)
    cc.CC(mm).wait_for_command(cmd_id, host=host, client=uuid, timeout=120)
    (cmd,) = [c for c in cc.CC(mm).commands(host) if c.id == cmd_id]
    assert cmd.command == ["echo", "records"]
    assert cmd.once is True and cmd.responses == 1


def test_prefix_wait_and_read_responses(mm, running):
    prefix = f"pysmoke-{RUN}"
    mm.cc_prefix(prefix)
    try:
        with mm.cc_filtered("role=web"):
            mm.cc_exec("hostname")
    finally:
        mm.clear_cc_prefix()
    cc.CC(mm).wait_for_prefix(prefix, 2, timeout=120)
    results = cc.CC(mm).read_responses(prefix)
    assert sorted(r.stdout for r in results) == ["py-1", "py-2"]
    assert all(r.exitcode == 0 and r.id for r in results)
    assert cc.CC(mm).responses_dir() is not None


def test_send_wait(mm, running, files_dir, namespace):
    src = Path(files_dir, namespace, f"pysmoke-send-{RUN}.txt")
    src.write_text("sent by the smoke tests\n")
    cc.CC(mm).send_wait("py-2", f"{namespace}/{src.name}", namespace, grace=120)
    got = cc.CC(mm).exec_wait(
        "py-2",
        f"cat /tmp/miniccc/files/{namespace}/{src.name}",
        timeout=EXEC_TIMEOUT,
    )
    assert got.stdout == "sent by the smoke tests"


def test_send_wait_with_an_absolute_path(mm, running, files_dir, namespace):
    # minimega records a path below its -filepath relative to it
    src = Path(files_dir, namespace, f"pysmoke-abs-{RUN}.txt")
    src.write_text("sent by absolute path\n")
    cc.CC(mm).send_wait("py-2", str(src), namespace, grace=120)
    got = cc.CC(mm).exec_wait(
        "py-2",
        f"cat /tmp/miniccc/files/{namespace}/{src.name}",
        timeout=EXEC_TIMEOUT,
    )
    assert got.stdout == "sent by absolute path"


def test_stream_recv(mm, running, tmp_path):
    cc.CC(mm).exec_wait(
        "py-1", "sh -c 'echo streamed > /tmp/pysmoke-out.txt'", timeout=EXEC_TIMEOUT
    )
    out = cc.CC(mm).stream_recv("py-1", "/tmp/pysmoke-out.txt", str(tmp_path))
    assert out == tmp_path / "pysmoke-out.txt"
    assert out.read_text() == "streamed\n"


def _mount_visible(mm, uuid, root):
    """Return True if a miniccc mount made by minimega is visible to this process."""
    probe = Path(root, "probe")
    probe.mkdir(parents=True, exist_ok=True)
    try:
        mm.cc_mount(uuid, str(probe))
        deadline = time.monotonic() + 15
        while time.monotonic() < deadline:
            if os.path.ismount(probe):
                return True
            time.sleep(0.5)
        return False
    finally:
        mm.clear_cc_mount(uuid)
        time.sleep(1)


def test_mount_send_and_recv(mm, running, base_dir, tmp_path):
    root = Path(base_dir, "pysmoke-mounts")
    root.mkdir(exist_ok=True)
    uuid, _ = running["py-3"]
    if not _mount_visible(mm, uuid, root):
        # minimega in a container mounts in its own mount namespace; the host
        # sees the mount only with shared mount propagation.
        pytest.skip("miniccc mounts made by minimega are not visible here")
    src = tmp_path / "up.txt"
    src.write_text("mounted")
    cc.CC(mm).mount_send("py-3", src, "/tmp/pysmoke-up.txt", mount_root=root)
    assert (
        cc.CC(mm)
        .exec_wait("py-3", "cat /tmp/pysmoke-up.txt", timeout=EXEC_TIMEOUT)
        .stdout
        == "mounted"
    )
    dst = tmp_path / "down.txt"
    cc.CC(mm).mount_recv("py-3", "/tmp/pysmoke-up.txt", str(dst), mount_root=root)
    assert dst.read_text() == "mounted"


def test_kill_process(mm, running, files_dir, namespace):
    _require(mm, "py-2", "pgrep", "pkill")
    uuid, _ = running["py-2"]
    # A script named for this run, so the test finds and kills only the
    # process it started, not another sleep in the guest. It is 15 characters,
    # the most a process name holds; killing it also stops its sleep.
    name = f"pysleep{RUN}"
    Path(files_dir, namespace, name).write_text(
        "#!/bin/sh\ntrap 'kill \"$child\"; exit' TERM\nsleep 1000 &\nchild=$!\nwait\n"
    )
    cc.CC(mm).send_wait("py-2", f"{namespace}/{name}", namespace, grace=120)
    script = f"/tmp/miniccc/files/{namespace}/{name}"
    assert (
        cc.CC(mm).exec_wait("py-2", f"chmod +x {script}", timeout=EXEC_TIMEOUT).exitcode
        == 0
    )
    with mm.cc_filtered(f"uuid={uuid}"):
        mm.cc_background(script)
    _eventually(lambda left: _exec(mm, "py-2", f"pgrep {name}", left).exitcode == 0)
    cc.CC(mm).kill_process(f"uuid={uuid}", name)
    _eventually(lambda left: _exec(mm, "py-2", f"pgrep {name}", left).exitcode == 1)


def test_delete_file(mm, running):
    uuid, _ = running["py-1"]
    path = f"/tmp/pysmoke-delete-{RUN}.txt"
    made = cc.CC(mm).exec_wait("py-1", f"touch {path}", timeout=EXEC_TIMEOUT)
    assert made.exitcode == 0, made.stderr
    cc.CC(mm).delete_file(f"uuid={uuid}", path)
    _eventually(lambda left: _exec(mm, "py-1", f"test -e {path}", left).exitcode == 1)


def test_delete_file_glob(mm, running):
    # The glob form matches files directly below / (find -maxdepth 1).
    _require(mm, "py-1", "bash", "/usr/bin/find", "/usr/bin/xargs")
    uuid, _ = running["py-1"]
    stem = f"/pysmoke-glob-{RUN}"
    made = cc.CC(mm).exec_wait("py-1", f"touch {stem}-1 {stem}-2", timeout=EXEC_TIMEOUT)
    assert made.exitcode == 0, made.stderr  # else the test would pass vacuously
    cc.CC(mm).delete_file(f"uuid={uuid}", stem, glob=True)
    _eventually(
        lambda left: (
            _exec(
                mm, "py-1", f"sh -c 'test ! -e {stem}-1 && test ! -e {stem}-2'", left
            ).exitcode
            == 0
        )
    )


# --- files -------------------------------------------------------------------


@pytest.fixture
def store(mm):
    with files.FileStore(mm, f"pysmoke-{RUN}") as store:
        yield store


def test_filestore_add_list_read_remove(store, tmp_path):
    store.add_file_from_content("hello store\n", "note.txt")
    assert store.list_distinct_contents() == ["note.txt"]
    assert store.get_file_size("note.txt") == len("hello store\n")
    path = store.get_path("note.txt")
    assert path == os.path.join(store.cache, "note.txt")
    assert store.check_path("note.txt")
    digest = hashlib.sha1(b"hello store\n").hexdigest()  # noqa: S324
    assert store.get_file_hash("note.txt") == digest
    assert store.get_file_upload_date("note.txt") is not None
    with store.get_file("note.txt") as f:
        assert f.read() == b"hello store\n"

    local = tmp_path / "copy.bin"
    local.write_bytes(b"\x00\x01")
    store.add_file(str(local))
    assert sorted(store.list_distinct_contents()) == ["copy.bin", "note.txt"]

    store.remove_file("note.txt")
    store.remove_file("copy.bin")
    assert store.list_contents() == []


def test_filestore_resolves_the_backing_file_of_a_cached_qcow2(mm, store):
    # minimega writes both images into this host's cache, so this checks the
    # warm path (a one-host mesh has no peer to fetch from); downloading a
    # missing backing file is covered by the unit tests.
    mm.disk_create("qcow2", f"{store.store}/base.qcow2", "16M")
    mm.disk_snapshot(f"{store.store}/base.qcow2", f"{store.store}/child.qcow2")
    info = responses.first_row(mm.disk_info(os.path.join(store.cache, "child.qcow2")))
    # disk snapshot records the backing file relative to the image.
    assert os.path.basename(info["backingfile"]) == "base.qcow2"
    assert store.get_path("child.qcow2") == os.path.join(store.cache, "child.qcow2")
    assert store.check_path("base.qcow2")
    store.remove_file("child.qcow2")
    store.remove_file("base.qcow2")


@pytest.mark.skipif(
    not hasattr(tarfile, "data_filter"), reason="this Python has no tarfile data filter"
)
def test_filestore_decompresses_a_tarball(mm, tmp_path):
    payload = tmp_path / "bundle"
    payload.write_text("from a tarball")
    with files.FileStore(mm, f"pysmoke-tar-{RUN}", decompress=True) as store:
        with tarfile.open(os.path.join(store.cache, "bundle.tar.gz"), "w:gz") as tar:
            tar.add(payload, arcname="bundle")
        path = store.get_path("bundle.tar.gz")
        assert path == os.path.join(store.cache, "bundle")
        assert Path(path).read_text() == "from a tarball"


def test_broadcast_on_a_single_host_mesh(store):
    assert store.broadcast_get_file(f"{store.store}/anything") is True


# --- commands on the hosts ---------------------------------------------------


def test_set_group_perms(mm, base_dir):
    target = Path(base_dir, f"pysmoke-perms-{RUN}")
    target.mkdir(exist_ok=True)
    (target / "f").write_text("x")
    os.chmod(target / "f", 0o700)
    assert mm.hosts.set_group_perms(target.name) is True
    assert oct(os.stat(target / "f").st_mode & 0o777) == oct(0o770)


def test_kill_without_matches(mm, running):
    assert mm.hosts.kill("pysmoke-no-such-process") is False


def test_mesh_run_creates_and_deletes_a_host_tap(mm, running):
    # A bridge of its own, so no other experiment's bridge is touched.
    here = mm.mesh_status()[0]["Host"]
    bridge, tap = f"pysb{RUN[:6]}", f"pyst{RUN[:6]}"
    create = f"create 4001 bridge {bridge} name {tap}"
    try:
        mm.hosts.mesh_run(here, create, kind="tap")
        created = [row["tap"] for row in responses.all_rows(mm.tap())]
    finally:
        # cleanup that cannot hide a failure above
        with mm.errors_as_rows():
            deleted = mm.hosts.mesh_run(here, f"delete {tap}", kind="tap")
            destroyed = mm.bridge_destroy(bridge)
    # checked only here, so a failure in the body above is what propagates
    assert tap in created
    assert not responses.errors(deleted)
    assert not responses.errors(destroyed)
    assert tap not in [row["tap"] for row in responses.all_rows(mm.tap())]


# --- the fake server matches the real one ------------------------------------


def _header_image(mm):
    """A small disk image in the file store, made once per run."""
    name = f"pysmoke-headers-{RUN}.qcow2"
    if not responses.all_rows(mm.file_list(name)):
        mm.disk_create("qcow2", name, "1M")
    return name


@pytest.mark.parametrize(
    ("command", "header"),
    [
        (lambda mm: mm.cc_commands(), testing.CC_COMMANDS_HEADER),
        (lambda mm: mm.cc_clients(), testing.CC_CLIENTS_HEADER),
        (lambda mm: mm.host(), testing.HOST_HEADER),
        (lambda mm: mm.mesh_status(), testing.MESH_STATUS_HEADER),
        (lambda mm: mm.file_status(), testing.FILE_STATUS_HEADER),
        # A file the test makes, rather than one topology.mm happens to stage.
        (lambda mm: mm.file_list(_header_image(mm)), testing.FILE_LIST_HEADER),
        (lambda mm: mm.disk_info(_header_image(mm)), testing.DISK_INFO_HEADER),
    ],
    ids=[
        "cc commands",
        "cc clients",
        "host",
        "mesh status",
        "file status",
        "file list",
        "disk info",
    ],
)
def test_fake_headers_match_minimega(mm, running, command, header):
    (resp,) = command(mm)
    got = tuple(resp["Header"])
    if header == testing.FILE_LIST_HEADER and got[-1:] == ("hash",):
        got = got[:-1]  # minimega started with -hashfiles adds a hash column
    assert got == tuple(header)


@pytest.mark.parametrize(
    ("summary", "header"),
    [(False, testing.VM_INFO_HEADER), (True, testing.VM_INFO_SUMMARY_HEADER)],
)
def test_fake_vm_info_columns_exist(mm, running, summary, header):
    (resp,) = mm.vm_info("summary") if summary else mm.vm_info()
    assert set(header) <= set(resp["Header"])


def test_fake_cc_commands_data_and_responses_format(mm, running):
    uuid, host = running["py-1"]
    with mm.cc_filtered(f"uuid={uuid}"):
        resps = mm.cc_exec_once("echo format")
    # Command IDs arrive in Data, as the fake's builders assume.
    cmd_id = cc.command_id_for_host(resps, host)
    cc.CC(mm).wait_for_command(cmd_id, host=host, client=uuid, timeout=120)
    text = responses.responses_text(mm.cc_responses(cmd_id))[host]
    assert re.match(rf"^{cmd_id}/{uuid}/stdout:$", text.splitlines()[0])
    assert cc._response_files(text)[(cmd_id, uuid)]["stdout"] == "format"
