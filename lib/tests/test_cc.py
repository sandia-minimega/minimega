# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Tests for minimega.cc, ported from these files of sceptre-phenix-apps
(revision 2117be4), in src/python/phenix_apps/common/tests/ of
https://github.com/sandialabs/sceptre-phenix-apps:

* test_utils.py
* test_utils_cc_filter.py
* test_utils_cc_output.py
* test_command_helpers.py

Name mapping (phenix → minimega.cc; the cc.CC methods are mm.miniccc):
  mm_cc_client_seen     → cc.CC.clients / cc.CC.locate_client
  mm_cc_client_locate   → cc.CC.locate_client
  mm_cc_filter          → minimega.minimega.cc_filtered
  mm_cc_filter_vm       → cc.CC.filtered_vm
  mm_wait_for_cmd       → cc.CC.wait_for_command
  mm_wait_for_prefix    → cc.CC.wait_for_prefix
  mm_cc_exitcode_wait   → cc.CC.wait_for_exitcode
  mm_exec_wait          → cc.CC.exec_wait (returns ExecResult dataclass)
  mm_cc_send_wait       → cc.CC.send_wait
  mm_get_cc_responses   → cc.CC.read_responses (returns CCResult list)
  _cc_response_files    → (private: cc._response_files)
  mm_get_cc_path        → cc.CC.responses_dir
  mm_recv(stream)       → cc.CC.stream_recv
  mm_kill_process       → cc.CC.kill_process
  mm_delete_file        → cc.CC.delete_file
  _validate_mm_token    → cc.validate_token (raises ValueError, not AppError)
  _validate_mm_filter   → cc.validate_filter (raises ValueError, not AppError)
  mm_command_ids        → minimega.responses.command_ids
  mm_command_id_for_host→ minimega.responses.command_id_for_host
  mm_cc_all_hosts       → minimega.minimega.errors_as_rows
  _WaitLog              → minimega.util.WaitLog

Dropped (deprecated):
  mm_command_id, mm_last_command, mm_cc_client_active
"""

import errno
import json
import os
import re
import shlex
import shutil
from pathlib import Path
from typing import Any, Final
from unittest.mock import Mock

import pytest

import minimega
from minimega import cc, testing
from minimega.testing import (
    CC_COMMANDS_HEADER,
    VM_INFO_SUMMARY_HEADER,
    FakeClock,
    cc_clients_rows,
    resp,
    vm_info_rows,
)

_UUID: Final[str] = "0ab5dbc3-8ca6-4b75-a503-b5a191995dae"


_FILTER_UNSET: Final[str] = "<filter in effect>"


def cc_commands_rows(host, *commands, **kwargs):
    """testing.cc_commands_rows whose ``filter`` defaults to the one in effect."""
    rows = ({"filter": _FILTER_UNSET, **c} for c in commands)
    return testing.cc_commands_rows(host, *rows, **kwargs)


class FakeMinimega(testing.FakeMinimega):
    """
    The fake, plus what minimega does that the cc helpers check: a command
    records the cc filter in effect when it was created, and ``cc commands``
    shows that recorded filter. Rows built without a ``filter`` get the
    filter recorded for their host and ID, or, for a command this fake never
    saw created, the filter in effect when the listing is read. Like
    minimega, each namespace has its own filter and its own command IDs, a
    command without a namespace runs in the default one, ``minimega``, and a
    rejected ``cc filter`` leaves the filter as it was.
    """

    def __init__(self, *args, **kwargs):
        super().__init__(*args, **kwargs)
        self.cc_filters = {}  # namespace -> filter in effect
        self.recorded_filters = {}  # (namespace, host, id) -> filter

    @property
    def cc_filter(self):
        """The filter in effect in the default namespace."""
        return self.cc_filters.get(cc.DEFAULT_NAMESPACE, "")

    @cc_filter.setter
    def cc_filter(self, value):
        self.cc_filters[cc.DEFAULT_NAMESPACE] = value

    def _handle(self, raw):
        if raw.startswith("namespace "):
            _, ns, command = raw.split(" ", 2)
        else:
            ns, command = cc.DEFAULT_NAMESPACE, raw
        in_effect = self.cc_filters.get(ns, "")
        out = super()._handle(raw)
        _track_mounts(command, out)
        accepted = not any(
            r.get("Error") for line in out for r in json.loads(line)["Resp"]
        )
        if accepted and command.startswith("cc filter "):
            self.cc_filters[ns] = command.removeprefix("cc filter ")
        elif accepted and command == "clear cc filter":
            self.cc_filters[ns] = ""
        if command.startswith("cc ") and command != "cc commands":
            # A reply with an ID in Data created a command under this filter.
            for line in out:
                for r in json.loads(line)["Resp"]:
                    if (
                        r.get("Data") is not None
                        and r.get("Host")
                        and not r.get("Error")
                    ):
                        if isinstance(r["Data"], (int, str)):
                            key = (ns, r["Host"], str(r["Data"]))
                            self.recorded_filters[key] = in_effect
            return out
        if command != "cc commands":
            return out
        lines = []
        for line in out:
            msg = json.loads(line)
            for r in msg["Resp"]:
                header = r.get("Header") or []
                if "filter" in header:
                    i = header.index("filter")
                    id_col = header.index("id") if "id" in header else None
                    for row in r.get("Tabular") or []:
                        if i < len(row) and row[i] == _FILTER_UNSET:
                            key = (
                                ns,
                                r.get("Host"),
                                row[id_col] if id_col is not None else None,
                            )
                            row[i] = self.recorded_filters.get(key, in_effect)
            lines.append((json.dumps(msg) + "\n").encode())
        return lines


# Paths the fake has "mounted": cc mount adds its path, clear cc mount
# removes it. os.path.ismount reports them as mount points (see below).
MOUNTED: Final[set[str]] = set()


def _operand(cmd, index):
    """Operand ``index`` of a command, with minimega's double quotes decoded."""
    return shlex.split(cmd)[index]


@pytest.fixture(autouse=True)
def _fake_mounts(monkeypatch):
    real = os.path.ismount
    MOUNTED.clear()
    monkeypatch.setattr(cc.os.path, "ismount", lambda p: str(p) in MOUNTED or real(p))
    yield
    MOUNTED.clear()


def _track_mounts(command, out):
    if command.startswith("cc mount ") or command.startswith("clear cc mount "):
        if any(r.get("Error") for line in out for r in json.loads(line)["Resp"]):
            return
        path = _operand(command, -1)
        if command.startswith("cc mount "):
            MOUNTED.add(path)
        else:
            MOUNTED.discard(path)


_OTHER_UUID: Final[str] = "11111111-2222-3333-4444-555555555555"


@pytest.fixture
def loc_h1():
    with FakeMinimega(hosts=["h1"]) as f:
        _located(f)
        with f.connect() as mm:
            yield f, mm


def _cc_responses_text(cmd_id="3", uuid=_UUID, **files):
    return "".join(
        f"{cmd_id}/{uuid}/{name}:\n{body}\n" for name, body in sorted(files.items())
    )


def _vm_resp(host, name, uuid_val, *, state="RUNNING"):
    return vm_info_rows(
        host,
        {"name": name, "uuid": uuid_val, "state": state},
        header=VM_INFO_SUMMARY_HEADER,
    )


def _client_resp(host, uuid_val, hostname="vm"):
    return cc_clients_rows(host, {"uuid": uuid_val, "hostname": hostname})


def _located(fake, host="h1", vm="vm", uuid="abc-1234"):
    fake.on("vm info summary", [_vm_resp(host, vm, uuid)])
    fake.on("cc clients", [_client_resp(host, uuid, vm)])


def _mount_dir(cmd):
    return Path(_operand(cmd, -1))


def _mount_snapshot_fake(fake, seen):

    def on_mount(cmd, _m):
        seen["dir"] = _mount_dir(cmd)
        return [resp("h1")]

    def on_clear(_cmd, _m):
        seen["files"] = {
            str(p.relative_to(seen["dir"])): p.read_text()
            for p in seen["dir"].rglob("*")
            if p.is_file()
        }
        # Unmounting empties the directory.
        for child in seen["dir"].iterdir():
            shutil.rmtree(child) if child.is_dir() else child.unlink()
        return [resp("h1")]

    fake.on(re.compile(r"cc mount abc-1234 .*"), on_mount)
    fake.on(re.compile(r"clear cc mount .*"), on_clear)


def _stream_recv_common(fake, tmp_path):
    files_dir = tmp_path / "files"
    files_dir.mkdir(exist_ok=True)
    resp_dir = files_dir / "exp" / "miniccc_responses"
    _located(fake)
    fake.ok(re.compile(r"cc filter .*"), "clear cc filter")
    fake.on(re.compile(r"cc recv .*"), [resp("h1", data=7)])
    return files_dir, resp_dir


def _write_response(resp_dir, filename, data, *, append_to=None):
    def callback(cmd, m):
        path = resp_dir / "7" / "abc-1234" / filename
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(data() if callable(data) else data)
        if append_to is not None:
            append_to.append(path)
        return [cc_commands_rows("h1", {"id": "7", "responses": "1"})]

    return callback


def _exec_wait_fake(
    fake, cmd, cmd_id, responses_text, *, vm="foo", exitcode="0", once=True
):
    _located(fake, vm=vm, uuid=_UUID)
    fake.ok(re.compile(r"cc filter .*"), "clear cc filter")
    verb = "cc exec-once" if once else "cc exec"
    fake.on(f"{verb} {cmd}", [resp("h1", data=cmd_id)])
    _cmd_row = cc_commands_rows("h1", {"id": str(cmd_id), "responses": "1"})
    fake.on("cc commands", [_cmd_row])
    fake.on(f"cc exitcode {cmd_id} {_UUID}", [resp("h1", response=exitcode)])
    fake.on(f"cc responses {cmd_id}", [resp("h1", response=responses_text)])


def _cmd_reply_after(n, answered=None, unanswered=None):
    if answered is None:
        answered = _CMD_ANSWERED
    if unanswered is None:
        unanswered = _CMD_UNANSWERED

    def reply(cmd, m):
        reply.state["calls"] += 1
        return answered if reply.state["calls"] > n else unanswered

    reply.state = {"calls": 0}
    return reply


@pytest.mark.parametrize("value", ["exp1", "node-2", "a.b_c"])
def test_validate_token_accepts(value):
    assert cc.validate_token(value) == value


@pytest.mark.parametrize(
    "value",
    ["", "two words", "quo'te", 'dou"ble', "#", "back\\slash"],
)
def test_validate_token_rejects(value):
    with pytest.raises(ValueError):
        cc.validate_token(value)


def test_validate_filter_accepts_spaces():
    assert cc.validate_filter("tcp port 80") == "tcp port 80"


@pytest.mark.parametrize(
    "value", ["x' or 1", 'a"b', "a\nb", "a\rb", "a\\nb", "a\\", "a#b"]
)
def test_validate_filter_rejects(value):
    with pytest.raises(ValueError):
        cc.validate_filter(value)


@pytest.mark.parametrize(
    "vm_name,search_name,client_host,kwargs",
    [
        ("foo", "foo", "foo", {"grace": 60.0}),
        ("foo", "abc-1234", "foo", {"grace": 60.0, "by_uuid": True}),
        ("win-ws01", "win-ws01", "WIN-3K7Q2M9J1AB", {"grace": 0.0, "by_uuid": True}),
        ("win-ws01", "win-ws01", "WIN-3K7Q2M9J1AB", {"grace": 0.0}),
    ],
)
def test_locate_client_success(vm_name, search_name, client_host, kwargs):
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("vm info summary", [_vm_resp("h1", vm_name, "abc-1234")])
        fake.on("cc clients", [_client_resp("h1", "abc-1234", client_host)])
        mm = fake.connect()
        assert cc.CC(mm).locate_client(search_name, **kwargs) == ("abc-1234", "h1")


@pytest.mark.parametrize(
    "vm_name,clients_resp",
    [
        ("Foo", [_client_resp("h1", "zzz-9999", "foo")]),
        ("foo", [resp("h1")]),
        ("foo", [_client_resp("h1", "zzz-9999", "other")]),
    ],
)
def test_locate_client_times_out(vm_name, clients_resp):
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("vm info summary", [_vm_resp("h1", vm_name, "abc-1234")])
        fake.on("cc clients", clients_resp)
        mm = fake.connect()
        with pytest.raises(cc.CCTimeout, match="timed out"):
            cc.CC(mm).locate_client(vm_name, grace=0.0)


def test_locate_client_unknown_vm_raises_after_grace(clock):
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("vm info summary", [_vm_resp("h1", "foo", "abc-1234")])
        mm = fake.connect()
        with pytest.raises(cc.CCError, match="does not exist"):
            cc.CC(mm).locate_client("nope", grace=30.0, poll=1.0)
        assert clock.now >= 30.0 and len(fake.calls("vm info summary")) > 1


def test_locate_client_polls_until_visible(clock):
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("vm info summary", [_vm_resp("h1", "foo", "abc-1234")])
        c2 = [_client_resp("h1", "zzz-9999", "other")]
        c3 = [_client_resp("h1", "abc-1234", "foo")]
        fake.on("cc clients", [resp("h1")], c2, c3)
        mm = fake.connect()
        cc.CC(mm).locate_client("foo", grace=60.0)
        assert len(fake.calls("cc clients")) == 3


def test_locate_client_returns_uuid_owner_not_hostname_decoy():
    with FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on("vm info summary", [_vm_resp("h1", "foo", "abc-1234"), resp("h2")])
        fake.on(
            "cc clients",
            [
                _client_resp("h1", "zzz-9999", "foo"),
                _client_resp("h2", "abc-1234", "foo"),
            ],
        )
        mm = fake.connect()
        assert cc.CC(mm).locate_client("foo", grace=0.0) == ("abc-1234", "h2")


def test_cc_filtered_clears_on_exit_and_error():
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.ok("cc filter uuid=abc", "cc filter uuid=def", "cc exec-once true")
        fake.ok("clear cc filter")
        mm = fake.connect()
        with mm.cc_filtered("uuid=abc"):
            mm.cc_exec_once("true")
        with pytest.raises(RuntimeError):
            with mm.cc_filtered("uuid=def"):
                raise RuntimeError("boom")
        assert ",".join(fake.commands[1:]) == (
            "cc filter uuid=abc,cc exec-once true,clear cc filter,"
            "cc filter uuid=def,clear cc filter"
        )


def test_cc_filtered_blocks_are_serialized_across_namespace_copies():
    # Two threads sharing a connection (one through a namespace copy) must not
    # interleave their filter, command and clear.
    import threading

    with FakeMinimega(hosts=["h1"]) as fake:
        fake.ok(re.compile(r"cc filter .*"), "clear cc filter")
        fake.ok(re.compile(r"cc exec-once .*"))
        mm = fake.connect()
        inside = threading.Event()
        release = threading.Event()
        second_waiting = threading.Event()

        class Lock:
            """The connection's cc lock, noting when the second thread waits."""

            def __init__(self, lock):
                self._lock = lock

            def __enter__(self):
                if threading.current_thread() is t2:
                    second_waiting.set()
                return self._lock.__enter__()

            def __exit__(self, *exc):
                return self._lock.__exit__(*exc)

        mm._cc_lock = Lock(mm._cc_lock)

        def first():
            with mm.cc_filtered("uuid=a"):
                inside.set()
                release.wait(5)
                mm.cc_exec_once("a")

        def second():
            with mm.namespace("exp") as ns, ns.cc_filtered("uuid=b"):
                ns.cc_exec_once("b")

        t1 = threading.Thread(target=first)
        t2 = threading.Thread(target=second)
        try:
            t1.start()
            assert inside.wait(5)
            t2.start()
            assert second_waiting.wait(5), "the second block never tried the lock"
            # It is waiting for the lock, so it has sent nothing yet.
            assert "cc filter uuid=b" not in fake.commands
        finally:
            release.set()
            t1.join(5)
            if t2.ident is not None:  # an assertion may fail before it starts
                t2.join(5)
        assert not t1.is_alive() and not t2.is_alive()
    assert fake.commands[1:] == [
        "cc filter uuid=a",
        "cc exec-once a",
        "clear cc filter",
        "cc filter uuid=b",
        "cc exec-once b",
        "clear cc filter",
    ]


def test_kill_and_delete_leave_no_filter_behind():
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.ok(re.compile(r"cc filter .*"), re.compile(r"cc exec-once .*"))
        fake.ok("clear cc filter")
        mm = fake.connect()
        cc.CC(mm).kill_process("uuid=abc", "iperf3")
        cc.CC(mm).delete_file("uuid=abc", "/tmp/out.json")
        with pytest.raises(ValueError, match="unknown os_type"):
            cc.CC(mm).kill_process("uuid=abc", "iperf3", os_type="beos")
        assert ",".join(fake.commands[1:]) == (
            "cc filter uuid=abc,cc exec-once pkill -- iperf3,clear cc filter,"
            "cc filter uuid=abc,cc exec-once rm -f -- /tmp/out.json,clear cc filter"
        )


_SIBLING_ONLY: Final[list[dict[str, Any]]] = [resp("h2", error="no client foo")]
_WITH_CODE: Final[list[dict[str, Any]]] = [
    resp("h2", error="no client foo"),
    resp("h1", response="0"),
]


def test_wait_for_exitcode_picks_host_with_code():
    with FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on("cc exitcode 1 foo", _SIBLING_ONLY, _SIBLING_ONLY, _WITH_CODE)
        mm = fake.connect()
        row = cc.CC(mm).wait_for_exitcode("1", "foo", grace=60.0)
        assert row["Response"] == "0" and len(fake.calls("cc exitcode 1 foo")) == 3


@pytest.mark.parametrize(
    "responses_,cmd,match_",
    [
        ([resp("h1", error="vm not found: foo")], "1", None),
        (_SIBLING_ONLY, "1", None),
        ([resp("h1", error="no such command id 99")], "99", "no such command id 99"),
    ],
)
def test_wait_for_exitcode_times_out(responses_, cmd, match_):
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on(f"cc exitcode {cmd} foo", responses_)
        mm = fake.connect()
        kw = {"match": match_} if match_ else {}
        with pytest.raises(cc.CCTimeout, **kw):
            cc.CC(mm).wait_for_exitcode(cmd, "foo", grace=0.0)


def test_wait_for_exitcode_ignores_sibling_host(clock):
    with FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on("cc exitcode 20 foo", [resp("h1", response="0")])
        mm = fake.connect()
        with pytest.raises(cc.CCTimeout, match="timed out"):
            cc.CC(mm).wait_for_exitcode("20", "foo", grace=5.0, host="h2")
        assert clock.now >= 5.0


_CMD_HEADER_LEGACY: Final[tuple[str, ...]] = tuple(
    c for c in CC_COMMANDS_HEADER if c != "issued"
)

_CMD_ANSWERED: Final[list[dict[str, Any]]] = [
    resp("h2"),  # Tabular=None — sibling with no commands
    cc_commands_rows("h1", {"id": "7", "responses": "1"}),
]
_CMD_UNANSWERED: Final[list[dict[str, Any]]] = [
    cc_commands_rows("h1", {"id": "7", "responses": "0"})
]

_SPLIT_COMMANDS: Final[list[dict[str, Any]]] = [
    cc_commands_rows("h1", {"id": "21", "responses": "0", "sent": "[exp/other.sh]"}),
    cc_commands_rows("h2", {"id": "20", "responses": "1", "sent": "[exp/ours.sh]"}),
]

_KW_SENT: Final[dict[str, str]] = {
    "match_column": "sent",
    "match_value": "[exp/not-ours.sh]",
}


@pytest.mark.parametrize(
    "id_,kw,cmds",
    [("7", {}, _CMD_ANSWERED), ("20", {"host": "h2"}, _SPLIT_COMMANDS)],
)
def test_wait_for_command_returns_on_response(id_, kw, cmds):
    with FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on("cc commands", cmds)
        mm = fake.connect()
        cc.CC(mm).wait_for_command(id_, **kw)


def test_wait_for_command_default_is_unbounded(clock):
    reply = _cmd_reply_after(400)
    with FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on("cc commands", reply)
        mm = fake.connect()
        cc.CC(mm).wait_for_command("7")
    assert clock.now == 400.0 and reply.state["calls"] == 401


def test_wait_for_command_live_client_waits_past_grace(clock):
    reply = _cmd_reply_after(400)
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc commands", reply)
        fake.on("cc clients", [_client_resp("h1", "abc-1234", "foo")])
        mm = fake.connect()
        cc.CC(mm).wait_for_command("7", client="abc-1234")
    assert (
        clock.now > 300.0
        and reply.state["calls"] == 401
        and len(fake.calls("cc clients")) > 0
    )


def test_wait_for_command_raises_on_client_absence():
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc commands", _CMD_UNANSWERED)
        fake.on("cc clients", [resp("h1")])  # always empty
        mm = fake.connect()
        # timeout far past the liveness failure, so a regression ends the test
        with pytest.raises(cc.CCError, match=r"client abc-1234.*cc command 7"):
            cc.CC(mm).wait_for_command(
                "7", client="abc-1234", client_grace=50.0, timeout=600
            )


def test_wait_for_command_tolerates_missed_liveness_poll(clock):
    reply = _cmd_reply_after(25)
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc commands", reply)
        fake.on("cc clients", [resp("h1")], [_client_resp("h1", "abc-1234", "foo")])
        mm = fake.connect()
        cc.CC(mm).wait_for_command("7", client="abc-1234", client_grace=15.0)
    assert len(fake.calls("cc clients")) >= 2


def test_wait_for_command_timeout_enforces_deadline(clock):
    # Answered only well after the deadline, so a wait that ignores its
    # timeout returns (and fails pytest.raises) instead of hanging.
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc commands", _cmd_reply_after(150, answered=_CMD_ANSWERED[1:]))
        mm = fake.connect()
        with pytest.raises(cc.CCTimeout, match=r"timed out after .*timeout=100"):
            cc.CC(mm).wait_for_command("7", timeout=100.0)
    assert clock.now >= 100.0


@pytest.mark.parametrize(
    "id_,kw,match",
    [
        ("21", {}, "never appeared on host h2"),
        ("20", _KW_SENT, "never appeared"),
    ],
)
def test_wait_for_command_appear_grace_raises(id_, kw, match, clock):
    with FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on("cc commands", _SPLIT_COMMANDS)
        mm = fake.connect()
        with pytest.raises(cc.CCError, match=match):
            # timeout past appear_grace: a regression fails instead of hanging
            cc.CC(mm).wait_for_command(
                id_, host="h2", appear_grace=30.0, timeout=120.0, **kw
            )
    assert clock.now >= 30.0


def test_wait_for_command_appearance_bounded_response_not(clock):
    ans = [cc_commands_rows("h1", {"id": "7", "responses": "1"})]
    unans = [cc_commands_rows("h1", {"id": "7", "responses": "0"})]
    reply = _cmd_reply_after(400, answered=ans, unanswered=unans)
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc commands", reply)
        mm = fake.connect()
        cc.CC(mm).wait_for_command("7", host="h1", appear_grace=30.0)
    assert clock.now == 400.0


def test_wait_reads_legacy_cc_header():
    kw = {"id": "20", "responses": "1", "sent": "[exp/ours.sh]"}
    row_cmd = cc_commands_rows("h2", kw, header=_CMD_HEADER_LEGACY)
    kw2 = {"id": "3", "prefix": "testing", "responses": "2"}
    row_pfx = cc_commands_rows("h1", kw2, header=_CMD_HEADER_LEGACY)
    with FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on("cc commands", [row_cmd, row_pfx])
        mm = fake.connect()
        cc.CC(mm).wait_for_command(
            "20",
            host="h2",
            match_column="sent",
            match_value="[exp/ours.sh]",
            appear_grace=30.0,
        )
        cc.CC(mm).wait_for_prefix("testing", 2)


def _prefix_reply_after(n, prefix="testing"):
    """Unanswered for ``n`` polls, then answered: an unbounded wait returns."""
    rows = {
        r: [cc_commands_rows("h1", {"id": "9", "prefix": prefix, "responses": r})]
        for r in ("0", "9")
    }
    return _cmd_reply_after(n, answered=rows["9"], unanswered=rows["0"])


def test_wait_for_prefix_is_bounded_by_default(clock):
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc commands", _prefix_reply_after(400))
        mm = fake.connect()
        with pytest.raises(cc.CCTimeout, match=r"timed out after .*timeout=300"):
            cc.CC(mm).wait_for_prefix("testing", 1)
    assert clock.now >= cc.SEND_GRACE == 300.0


def test_wait_for_prefix_sums_across_hosts():
    rows = [
        cc_commands_rows("h1", {"id": "9", "prefix": "testing", "responses": "2"}),
        cc_commands_rows("h2", {"id": "8", "prefix": "testing", "responses": "3"}),
    ]
    with FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on("cc commands", rows)
        mm = fake.connect()
        cc.CC(mm).wait_for_prefix("testing", 5)  # 2+3=5


def test_wait_for_prefix_ignores_other_prefixes(clock):
    other = cc_commands_rows("h1", {"id": "9", "prefix": "other", "responses": "9"})
    ours = cc_commands_rows("h1", {"id": "8", "prefix": "testing", "responses": "9"})
    with FakeMinimega(hosts=["h1"]) as fake:
        # "testing" is answered only long after the timeout.
        reply = _cmd_reply_after(50, answered=[ours], unanswered=[other])
        fake.on("cc commands", reply)
        mm = fake.connect()
        with pytest.raises(cc.CCTimeout, match="timed out"):
            cc.CC(mm).wait_for_prefix("testing", 1, timeout=5.0)
    assert clock.now >= 5.0


def test_responses_one_result_per_client():
    text = _cc_responses_text(stderr="warn: x", stdout="tcp 0.0.0.0:22 sshd/1")
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc responses netstat_linux", [resp("h1", response=text)])
        fake.on(f"cc exitcode 3 {_UUID}", [resp("h1", response="0")])
        fake.on("cc clients", [_client_resp("h1", _UUID)])
        mm = fake.connect()
        (result,) = cc.CC(mm).read_responses("netstat_linux")
    assert (result.id, result.uuid, result.exitcode) == ("3", _UUID, 0)
    assert (result.stderr, result.stdout) == ("warn: x", "tcp 0.0.0.0:22 sshd/1")


def test_exec_wait_separates_stdout_and_stderr():
    text = _cc_responses_text("3", _UUID, stderr="warn: x", stdout="/usr/bin/ls")
    with FakeMinimega(hosts=["h1"]) as fake:
        _exec_wait_fake(fake, "which ls", 3, text)
        mm = fake.connect()
        result = cc.CC(mm).exec_wait("foo", "which ls")
    assert (result.stderr, result.stdout) == ("warn: x", "/usr/bin/ls")
    assert (result.exitcode, result.cmd) == (0, "which ls")


def test_exec_wait_missing_output_is_empty():
    with FakeMinimega(hosts=["h1"]) as fake:
        _exec_wait_fake(fake, "true", 7, "", vm="vm1")
        mm = fake.connect()
        result = cc.CC(mm).exec_wait("vm1", "true")
    assert (result.stdout, result.stderr) == ("", "")


def test_responses_dir(tmp_path):
    with FakeMinimega() as fake:
        with fake.connect() as mm_no_ns:
            with pytest.raises(ValueError, match="namespace"):
                cc.CC(mm_no_ns).responses_dir(tmp_path)
        with fake.connect(namespace="exp") as mm:
            assert cc.CC(mm).responses_dir(tmp_path) is None
            rdir = tmp_path / "exp" / "miniccc_responses"
            rdir.mkdir(parents=True)
            assert cc.CC(mm).responses_dir(tmp_path) == rdir
        rdir2 = Path(fake.files_dir) / "exp" / "miniccc_responses"
        rdir2.mkdir(parents=True)
        with fake.connect(namespace="exp") as mm2:
            assert str(cc.CC(mm2).responses_dir()) == str(rdir2)


def test_stream_recv_uses_vm_hosts_command(tmp_path):
    files_dir = tmp_path / "files"
    files_dir.mkdir()
    resp_dir = files_dir / "exp" / "miniccc_responses"
    dst_dir = tmp_path / "results"
    dst_dir.mkdir()
    payload = b"a\x00b\xff"
    src = '/file "name".log'
    response_file = resp_dir / "7" / "abc-1234" / 'file "name".log'
    with FakeMinimega(hosts=["other", "node"]) as fake:
        fake.on("vm info summary", [resp("other"), _vm_resp("node", "vm", "abc-1234")])
        fake.on("cc clients", [resp("other"), _client_resp("node", "abc-1234", "vm")])
        fake.ok("cc filter uuid=abc-1234")
        quoted = '"/file \\"name\\".log"'
        # Each host numbers commands itself; only node's ID is the VM's.
        fake.on(f"cc recv {quoted}", [resp("other", data=3), resp("node", data=7)])
        fake.ok("clear cc filter")

        def write_and_reply(cmd, m):
            response_file.parent.mkdir(parents=True, exist_ok=True)
            response_file.write_bytes(payload)
            row = cc_commands_rows("node", {"id": "7", "responses": "1"})
            return [resp("other"), row]

        fake.on("cc commands", write_and_reply)
        mm = fake.connect(namespace="exp")
        result = cc.CC(mm).stream_recv(
            "vm", src, dst_dir, files_dir=files_dir, grace=5.0
        )
    assert (result, result.read_bytes()) == (dst_dir / 'file "name".log', payload)
    assert not response_file.exists()
    cmds = fake.commands[1:]
    assert f"cc recv {quoted}" in cmds
    assert "cc filter uuid=abc-1234" in cmds and "clear cc filter" in cmds
    assert not any(c.startswith("cc mount") for c in cmds)


def test_stream_recv_removes_response_directory(tmp_path):
    # Each cc recv writes its file once; cc commands only reports it.
    received_files = iter([b"first", b"second"])
    dst = tmp_path / "result"
    with FakeMinimega(hosts=["h1"]) as fake:
        files_dir, resp_dir = _stream_recv_common(fake, tmp_path)

        def recv(_cmd, _m):
            path = resp_dir / "7" / "abc-1234" / "file"
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(next(received_files))
            return [resp("h1", data=7)]

        fake.on(re.compile(r"cc recv .*"), recv)
        fake.on("cc commands", [cc_commands_rows("h1", {"id": "7", "responses": "1"})])
        mm = fake.connect(namespace="exp")
        cc.CC(mm).stream_recv("vm", "/file", dst, files_dir=files_dir)
        assert not (resp_dir / "7" / "abc-1234").exists()
        cc.CC(mm).stream_recv("vm", "/file", dst, files_dir=files_dir)
        assert dst.read_bytes() == b"second"


def test_stream_recv_leaves_existing_on_incomplete(tmp_path):
    dst = tmp_path / "result"
    dst.write_bytes(b"existing")
    with FakeMinimega(hosts=["h1"]) as fake:
        files_dir, resp_dir = _stream_recv_common(fake, tmp_path)
        cb = _write_response(resp_dir, "large.log.partial", b"incomplete")
        fake.on("cc commands", cb)
        mm = fake.connect(namespace="exp")
        with pytest.raises(ValueError, match="was not received"):
            cc.CC(mm).stream_recv("vm", "/large.log", dst, files_dir=files_dir)
    assert dst.read_bytes() == b"existing"


def test_stream_recv_moves_across_filesystems(tmp_path, monkeypatch):
    dst = tmp_path / "result"
    dst.write_bytes(b"old")
    received_path = []
    with FakeMinimega(hosts=["h1"]) as fake:
        files_dir, resp_dir = _stream_recv_common(fake, tmp_path)
        cb = _write_response(resp_dir, "data.log", b"complete", append_to=received_path)
        fake.on("cc commands", cb)
        mm = fake.connect(namespace="exp")
        real_replace = Path.replace

        def cross_device(self, target):
            if received_path and self == received_path[0]:
                raise OSError(errno.EXDEV, "cross-device link")
            return real_replace(self, target)

        monkeypatch.setattr(Path, "replace", cross_device)
        cc.CC(mm).stream_recv("vm", "/data.log", dst, files_dir=files_dir)
    assert dst.read_bytes() == b"complete" and not received_path[0].exists()


def test_stream_recv_rejects_stale_responses(tmp_path):
    dst = tmp_path / "result"
    dst.write_bytes(b"existing")
    with FakeMinimega(hosts=["h1"]) as fake:
        files_dir, resp_dir = _stream_recv_common(fake, tmp_path)
        stale = resp_dir / "7" / "abc-1234" / "file"
        stale.parent.mkdir(parents=True, exist_ok=True)
        stale.write_bytes(b"stale")
        fake.on("cc commands", [cc_commands_rows("h1", {"id": "7"})])
        mm = fake.connect(namespace="exp")
        with pytest.raises(ValueError, match="stale responses"):
            cc.CC(mm).stream_recv("vm", "/file", dst, files_dir=files_dir)
    # only the filter check read cc commands; nothing was waited for
    assert fake.commands.count("cc commands") == 1
    assert dst.read_bytes() == b"existing"


@pytest.mark.parametrize(
    "src", ["relative", "/", "/one/../file", "/a*.txt", ["/one", "/two"]]
)
def test_stream_recv_rejects_ambiguous_sources(src, tmp_path):
    with FakeMinimega() as fake:
        mm = fake.connect(namespace="exp")
        with pytest.raises(ValueError, match="one absolute file path"):
            cc.CC(mm).stream_recv("vm", src, tmp_path / "result", files_dir=tmp_path)
    assert fake.commands == ["version"]


def test_regression_exec_wait_clears_filter():
    """
    Regression: filter must be cleared before wait calls, not left set after exec-once.
    """
    text = _cc_responses_text("3", _UUID, stdout="ok")
    with FakeMinimega(hosts=["h1"]) as fake:
        _exec_wait_fake(fake, "cmd", 3, text, vm="vm")
        mm = fake.connect()
        cc.CC(mm).exec_wait("vm", "cmd")
    cmds = fake.commands[1:]
    ei = cmds.index("cc exec-once cmd")
    cf, ci = cmds.index("clear cc filter"), cmds.index("cc commands")
    assert ei < cf < ci, "exec-once → clear filter → cc commands"


@pytest.mark.parametrize("other", ["os=linux", ""])
def test_exec_wait_detects_a_filter_changed_by_another_connection(other):
    # Between our "cc filter" and "cc exec-once", another connection set (or
    # cleared) the namespace's filter; minimega recorded that on the command.
    text = _cc_responses_text("3", _UUID, stdout="ok")
    with FakeMinimega(hosts=["h1"]) as fake:
        _exec_wait_fake(fake, "cmd", 3, text, vm="vm")
        fake.on(
            "cc commands",
            [cc_commands_rows("h1", {"id": "3", "responses": "1", "filter": other})],
        )
        with fake.connect() as mm:
            with pytest.raises(cc.FilterRaceError, match="may have reached other"):
                cc.CC(mm).exec_wait("vm", "cmd")
    # the filter is still cleared
    assert "clear cc filter" in fake.commands


def test_regression_send_wait_clears_filter(loc_h1):
    """
    Regression: filter must be cleared before wait_for_command, not left set after cc
    send.
    """
    fake, _ = loc_h1
    mm = fake.connect(namespace="exp")  # the namespace the sent path names
    fake.ok(re.compile(r"cc filter .*"), "clear cc filter")
    fake.on("cc send myfile.sh", [resp("h1", data=5)])
    row = cc_commands_rows(
        "h1", {"id": "5", "responses": "1", "sent": "[exp/myfile.sh]"}
    )
    fake.on("cc commands", [row])
    cc.CC(mm).send_wait("vm", "myfile.sh", "exp")
    cmds = fake.commands[1:]
    si = cmds.index("cc send myfile.sh")
    cf, ci = cmds.index("clear cc filter"), cmds.index("cc commands")
    assert si < cf < ci, "send → clear filter → cc commands"


def test_mount_send_copies_a_file_into_the_mount(tmp_path, clock, loc_h1):
    src = tmp_path / "payload.txt"
    src.write_text("hello")
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    seen = {}
    fake, mm = loc_h1
    _mount_snapshot_fake(fake, seen)
    cc.CC(mm).mount_send("vm", src, "/opt/app/payload.txt", mount_root=mount_root)
    assert seen["dir"].parent == mount_root and clock.sleeps == [1.0, 1.0]
    assert (
        seen["files"] == {"opt/app/payload.txt": "hello"} and not seen["dir"].exists()
    )


def test_mount_send_copies_a_directory(tmp_path, loc_h1):
    src = tmp_path / "tree"
    (src / "sub").mkdir(parents=True)
    (src / "sub" / "a.txt").write_text("a")
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    seen = {}
    fake, mm = loc_h1
    _mount_snapshot_fake(fake, seen)
    cc.CC(mm).mount_send("vm", src, "/dst", mount_root=mount_root)
    assert "dst/sub/a.txt" in seen["files"]


def test_mount_send_rejects_a_missing_source_before_contacting_minimega(tmp_path):
    with FakeMinimega() as fake:
        with fake.connect() as mm:
            with pytest.raises(ValueError, match="not found locally"):
                cc.CC(mm).mount_send("vm", tmp_path / "nope", "/x", mount_root=tmp_path)
    assert fake.commands == ["version"]


def test_mount_send_rejects_a_destination_that_escapes_the_mount(tmp_path, loc_h1):
    src = tmp_path / "f"
    src.write_text("x")
    fake, mm = loc_h1
    with pytest.raises(ValueError, match="escapes base directory"):
        cc.CC(mm).mount_send("vm", src, "../../etc/passwd", mount_root=tmp_path)
    assert not any(c.startswith("cc mount") for c in fake.commands)


def test_mount_send_clears_the_mount_when_copying_fails(tmp_path, loc_h1):
    src = tmp_path / "f"
    src.write_text("x")
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    fake, mm = loc_h1
    fake.on(re.compile(r"cc mount abc-1234 .*"), RuntimeError("mount failed"))
    fake.ok(re.compile(r"clear cc mount .*"))
    with pytest.raises(minimega.Error, match="mount failed"):
        cc.CC(mm).mount_send("vm", src, "/x", mount_root=mount_root)
    # The VM may be mounted by someone else, so nothing is cleared by VM;
    # only this call's own path, in case minimega mounted it anyway.
    (mounted,) = [
        c.split()[-1] for c in fake.calls(re.compile(r"cc mount abc-1234 .*"))
    ]
    assert fake.calls(re.compile(r"clear cc mount .*")) == [f"clear cc mount {mounted}"]
    assert list(mount_root.iterdir()) == []


def test_a_lost_mount_reply_is_cleared_on_a_new_connection(tmp_path, monkeypatch):
    # minimega mounted the VM, but the reply never arrived: the socket times
    # out, which closes the connection. The mount is still cleared by path.
    src = tmp_path / "f"
    src.write_text("x")
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    mounts = set()

    def on_mount(cmd, _m):
        mounts.add(_operand(cmd, -1))
        return [resp("h1")]

    def on_clear(cmd, _m):
        mounts.discard(_operand(cmd, -1))
        return [resp("h1")]

    with FakeMinimega(hosts=["h1"]) as fake:
        _located(fake)
        fake.on(re.compile(r"cc mount abc-1234 .*"), on_mount)
        fake.on(re.compile(r"clear cc mount .*"), on_clear)
        with fake.connect(timeout=5) as mm:
            real_run = mm._run

            def run(*args):
                if args[:2] == ("cc", "mount") and len(args) > 3:
                    real_run(*args)  # minimega mounts it...
                    mm.close()  # ...but the reply times out, closing mm
                    raise TimeoutError("timed out")
                return real_run(*args)

            monkeypatch.setattr(mm, "_run", run)
            with pytest.raises(TimeoutError):
                cc.CC(mm).mount_send("vm", src, "/x", mount_root=mount_root)
    (mounted,) = [
        c.split()[-1] for c in fake.calls(re.compile(r"cc mount abc-1234 .*"))
    ]
    assert fake.calls(re.compile(r"clear cc mount .*")) == [f"clear cc mount {mounted}"]
    assert mounts == set()
    assert list(mount_root.iterdir()) == []


def test_a_failed_mount_cleanup_names_the_mount(tmp_path, caplog):
    src = tmp_path / "f"
    src.write_text("x")
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    with FakeMinimega(hosts=["h1"]) as fake:
        _located(fake)
        fake.on(re.compile(r"cc mount abc-1234 .*"), RuntimeError("mount failed"))
        fake.on(re.compile(r"clear cc mount .*"), RuntimeError("clear failed"))
        with fake.connect() as mm:
            with caplog.at_level("ERROR", logger="minimega.cc"):
                with pytest.raises(minimega.Error, match="mount failed") as info:
                    cc.CC(mm).mount_send("vm", src, "/x", mount_root=mount_root)
    assert any("could not be cleared" in r.message for r in caplog.records)
    if hasattr(info.value, "__notes__"):
        assert "clear cc mount" in info.value.__notes__[0]


def test_mount_send_clears_its_own_mount_by_path_when_copying_fails(
    tmp_path, loc_h1, monkeypatch
):
    src = tmp_path / "f"
    src.write_text("x")
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    fake, mm = loc_h1
    fake.ok(re.compile(r"cc mount abc-1234 .*"), re.compile(r"clear cc mount .*"))
    monkeypatch.setattr(cc.shutil, "copyfile", Mock(side_effect=OSError("full")))
    with pytest.raises(OSError, match="full"):
        cc.CC(mm).mount_send("vm", src, "/x", mount_root=mount_root)
    (mounted,) = [
        c.split()[-1] for c in fake.calls(re.compile(r"cc mount abc-1234 .*"))
    ]
    assert fake.commands[-1] == f"clear cc mount {mounted}"
    assert list(mount_root.iterdir()) == []


def test_mount_send_raises_and_keeps_the_directory_when_still_mounted(
    tmp_path, loc_h1, monkeypatch
):
    src = tmp_path / "f"
    src.write_text("x")
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    fake, mm = loc_h1
    fake.ok(re.compile(r"cc mount abc-1234 .*"), re.compile(r"clear cc mount .*"))
    monkeypatch.setattr(cc.os.path, "ismount", lambda _p: True)
    with pytest.raises(cc.CCError, match="still mounted"):
        cc.CC(mm).mount_send("vm", src, "/x", mount_root=mount_root)
    assert len(list(mount_root.iterdir())) == 1


def test_mount_recv_copies_files_and_directories_from_the_guest(tmp_path, loc_h1):
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    dst = tmp_path / "out"
    dst.mkdir()
    fake, mm = loc_h1

    def on_mount(cmd, _m):
        guest = _mount_dir(cmd)
        for path, text in [("var/log/syslog", "log"), ("etc/conf.d/a.conf", "a")]:
            (guest / path).parent.mkdir(parents=True, exist_ok=True)
            (guest / path).write_text(text)
        return [resp("h1")]

    fake.on(re.compile(r"cc mount abc-1234 .*"), on_mount)
    fake.ok(re.compile(r"clear cc mount .*"))
    cc.CC(mm).mount_recv(
        "vm", ["/var/log/syslog", "/etc/conf.d"], str(dst), mount_root=mount_root
    )
    assert (dst / "syslog").read_text() == "log" and (dst / "a.conf").read_text() == "a"
    assert fake.commands[-1].startswith(f"clear cc mount {mount_root}")


def test_mount_recv_waits_for_the_source_to_appear(tmp_path):
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    dst = tmp_path / "out.txt"
    state = {}

    class AppearingClock(FakeClock):
        def sleep(self, seconds):
            super().sleep(seconds)
            if len(self.sleeps) == 3:
                (state["dir"] / "f.txt").write_text("late")

    with (
        FakeMinimega(hosts=["h1"]) as fake,
        testing.fake_time(AppearingClock()) as clock,
    ):
        _located(fake)

        def mount_cb(cmd, _m):
            return state.update(dir=_mount_dir(cmd)) or [resp("h1")]

        fake.on(re.compile(r"cc mount abc-1234 .*"), mount_cb)
        fake.ok(re.compile(r"clear cc mount .*"))
        with fake.connect() as mm:
            cc.CC(mm).mount_recv("vm", "/f.txt", str(dst), mount_root=mount_root)
    # settle after mounting, then the appear polls
    assert dst.read_text() == "late" and clock.sleeps[:3] == [1.0, 0.5, 0.5]


def test_mount_recv_gives_up_when_the_source_never_appears(tmp_path, clock, loc_h1):
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    fake, mm = loc_h1
    fake.ok(re.compile(r"cc mount abc-1234 .*"), re.compile(r"clear cc mount .*"))
    with pytest.raises(ValueError, match="not found in VM vm"):
        cc.CC(mm).mount_recv(
            "vm",
            "/missing",
            str(tmp_path / "out"),
            mount_root=mount_root,
            appear_tries=3,
        )
    # settle after mounting, the appear polls, settle after clearing
    assert clock.sleeps == [1.0, 0.5, 0.5, 1.0]
    assert fake.commands[-1].startswith(f"clear cc mount {mount_root}")


def test_mount_recv_refuses_a_guest_symlink_out_of_the_mount(tmp_path, loc_h1):
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    secret = tmp_path / "host-secret"
    secret.write_text("host only")
    fake, mm = loc_h1

    def on_mount(cmd, _m):
        # the guest has /etc/shadow -> an absolute path, seen here on the host
        guest = _mount_dir(cmd)
        (guest / "etc").mkdir()
        (guest / "etc" / "shadow").symlink_to(secret)
        return [resp("h1")]

    def on_clear(cmd, _m):
        shutil.rmtree(_mount_dir(cmd) / "etc")
        return [resp("h1")]

    fake.on(re.compile(r"cc mount abc-1234 .*"), on_mount)
    fake.on(re.compile(r"clear cc mount .*"), on_clear)
    with pytest.raises(ValueError, match="escapes"):
        cc.CC(mm).mount_recv(
            "vm", "/etc/shadow", str(tmp_path / "out"), mount_root=mount_root
        )
    assert not (tmp_path / "out").exists()
    assert fake.commands[-1].startswith(f"clear cc mount {mount_root}")


@pytest.mark.parametrize("dst", ["relative/out", "/a//b", "/a/./b", "/a/../b"])
def test_mount_recv_rejects_unnormalized_destinations(tmp_path, dst):
    with FakeMinimega() as fake:
        with fake.connect() as mm:
            with pytest.raises(ValueError, match="invalid host destination"):
                cc.CC(mm).mount_recv("vm", "/f", dst, mount_root=tmp_path)
    assert fake.commands == ["version"]


def test_filtered_vm_clears_the_filter(loc_h1):
    fake, mm = loc_h1
    fake.ok("cc filter uuid=abc-1234", "clear cc filter")
    with cc.CC(mm).filtered_vm("vm") as (uuid, host):
        assert (uuid, host) == ("abc-1234", "h1")
    assert fake.commands[-2:] == ["cc filter uuid=abc-1234", "clear cc filter"]


def test_kill_process_on_windows_uses_taskkill():
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.ok("cc filter os=windows", "cc exec-once taskkill -f -im iperf3.exe")
        fake.ok("clear cc filter")
        with fake.connect() as mm:
            cc.CC(mm).kill_process("os=windows", "iperf3.exe", os_type="windows")
    assert "cc exec-once taskkill -f -im iperf3.exe" in fake.commands


def test_delete_file_rejects_unknown_os_without_touching_the_filter():
    with FakeMinimega() as fake:
        with fake.connect() as mm:
            with pytest.raises(ValueError, match="unknown os_type"):
                cc.CC(mm).delete_file("uuid=a", "/tmp/x", os_type="beos")
    assert fake.commands == ["version"]


@pytest.mark.parametrize(
    ("path", "directory", "name"),
    [
        # searches the path's own directory, not just /
        ("/tmp/out", "/tmp", "out*"),
        # find prints "./out.1" for ".", so the name is matched, not the path
        ("out", ".", "out*"),
        ("logs/run-", "logs", "run-*"),
    ],
)
def test_delete_file_linux_glob_uses_find(path, directory, name):
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.ok("cc filter uuid=a", "clear cc filter", re.compile(r"cc exec-once .*"))
        with fake.connect() as mm:
            cc.CC(mm).delete_file("uuid=a", path, glob=True)
    (cmd,) = fake.calls(re.compile(r"cc exec-once .*"))
    assert cmd == (
        f"cc exec-once /usr/bin/find {directory} -maxdepth 1 -type f -name {name} "
        "-exec /bin/rm -f -- {} +"
    )


@pytest.mark.parametrize("char", list('"%!&|<>^()'))
def test_delete_file_windows_refuses_cmd_metacharacters(char):
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.ok("cc filter uuid=a", "clear cc filter", re.compile(r"cc exec-once .*"))
        with fake.connect() as mm:
            with pytest.raises(ValueError, match="invalid path"):
                cc.CC(mm).delete_file("uuid=a", f"/tmp/a{char}b", os_type="windows")
    assert fake.calls(re.compile(r"cc exec-once .*")) == []


@pytest.mark.parametrize(
    ("path", "sent"),
    [
        ("/tmp/a #b", 'rm -f -- "/tmp/a #b"'),
        ("/tmp/my file", 'rm -f -- "/tmp/my file"'),
        ("/tmp/q'\"x", 'rm -f -- "/tmp/q\'\\"x"'),
    ],
)
def test_delete_file_sends_the_path_as_one_argument(path, sent):
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.ok("cc filter uuid=a", "clear cc filter", re.compile(r"cc exec-once .*"))
        with fake.connect() as mm:
            cc.CC(mm).delete_file("uuid=a", path)
    (cmd,) = fake.calls(re.compile(r"cc exec-once .*"))
    assert cmd == f"cc exec-once {sent}"


def test_kill_process_sends_the_name_as_one_argument():
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.ok("cc filter uuid=a", "clear cc filter", re.compile(r"cc exec-once .*"))
        with fake.connect() as mm:
            cc.CC(mm).kill_process("uuid=a", "a #b")
            with pytest.raises(ValueError, match="process name"):
                cc.CC(mm).kill_process("uuid=a", "")
    assert fake.calls(re.compile(r"cc exec-once .*")) == [
        'cc exec-once pkill -- "a #b"'
    ]


@pytest.mark.parametrize(
    "path,glob,expected",
    [
        ("/tmp/out.json", False, '"c:\\\\tmp\\\\out.json"'),
        ("/tmp/out", True, '"c:\\\\tmp\\\\out*"'),
        ("d:/x*", True, '"d:\\\\x*"'),
    ],
)
def test_delete_file_windows_paths(path, glob, expected):
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.ok("cc filter uuid=a", "clear cc filter", re.compile(r"cc exec-once .*"))
        with fake.connect() as mm:
            cc.CC(mm).delete_file("uuid=a", path, os_type="windows", glob=glob)
    (cmd,) = fake.calls(re.compile(r"cc exec-once .*"))
    assert cmd == f"cc exec-once cmd /c del /q {expected}"


def test_read_responses_warns_when_a_client_wrote_neither_stdout_nor_stderr(caplog):
    text = _cc_responses_text("3", _UUID, **{"result.json": "{}"})
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc responses x", [resp("h1", response=text)])
        fake.on(f"cc exitcode 3 {_UUID}", [resp("h1", response="0")])
        fake.on("cc clients", [_client_resp("h1", _UUID)])
        with fake.connect() as mm:
            with caplog.at_level("WARNING", logger="minimega.cc"):
                (result,) = cc.CC(mm).read_responses("x")
    assert result.stdout == "" and result.stderr == ""
    assert result.all_output == "result.json:\n{}" and any(
        "no stderr or stdout" in r.message for r in caplog.records
    )


@pytest.mark.parametrize(
    "uuid,files,log_msg",
    [
        (_OTHER_UUID, {"stdout": "not ours"}, "not in response"),
        (_UUID, {"other": "x"}, "no stderr or stdout"),
    ],
)
def test_exec_wait_error_logging(uuid, files, log_msg, caplog):
    text = _cc_responses_text("3", uuid, **files)
    with FakeMinimega(hosts=["h1"]) as fake:
        _exec_wait_fake(fake, "true", 3, text, vm="vm", exitcode="2")
        with fake.connect() as mm:
            with caplog.at_level("ERROR", logger="minimega.cc"):
                result = cc.CC(mm).exec_wait("vm", "true")
    assert (result.exitcode, result.stdout) == (2, "")
    assert any(log_msg in r.message for r in caplog.records)


def test_exec_wait_runs_repeating_commands_with_cc_exec():
    text = _cc_responses_text("3", _UUID, stdout="ok")
    with FakeMinimega(hosts=["h1"]) as fake:
        _exec_wait_fake(fake, "true", 3, text, vm="vm", exitcode="2")
        fake.on("cc exec true", [resp("h1", data=3)])
        with fake.connect() as mm:
            result = cc.CC(mm).exec_wait("vm", "true", once=False)
    assert result.stdout == "ok" and "cc exec true" in fake.commands


@pytest.mark.parametrize(
    "ns,use_abs,match",
    [
        ("exp", False, "invalid host destination"),
        (None, True, "requires a minimega namespace"),
    ],
)
def test_stream_recv_bad_args(tmp_path, ns, use_abs, match):
    dst = str(tmp_path / "out") if use_abs else "relative"
    with FakeMinimega() as fake:
        with fake.connect(namespace=ns) as mm:
            with pytest.raises(ValueError, match=match):
                cc.CC(mm).stream_recv("vm", "/f", dst, files_dir=tmp_path)


def _stream_fake(fake, resp_dir, payload=b"data"):
    _located(fake)
    fake.ok("cc filter uuid=abc-1234", "clear cc filter")
    fake.on('cc recv "/f.bin"', [resp("h1", data=7)])
    fake.on("cc commands", _write_response(resp_dir, "f.bin", payload))


def test_stream_recv_defaults_to_minimegas_filepath(tmp_path):
    with FakeMinimega(hosts=["h1"]) as fake:
        _stream_fake(fake, Path(fake.files_dir) / "exp" / "miniccc_responses")
        with fake.connect(namespace="exp") as mm:
            out = cc.CC(mm).stream_recv("vm", "/f.bin", str(tmp_path / "f"))
    assert out.read_bytes() == b"data"


def test_stream_recv_reraises_errors_other_than_cross_device(tmp_path, monkeypatch):
    files_dir = tmp_path / "files"
    resp_dir = files_dir / "exp" / "miniccc_responses"

    def denied(self, target):
        raise OSError(errno.EACCES, "permission denied")

    monkeypatch.setattr(Path, "replace", denied)
    with FakeMinimega(hosts=["h1"]) as fake:
        _stream_fake(fake, resp_dir)
        with fake.connect(namespace="exp") as mm:
            with pytest.raises(PermissionError):
                cc.CC(mm).stream_recv(
                    "vm", "/f.bin", str(tmp_path / "f"), files_dir=files_dir
                )


def test_send_wait_matches_the_sent_column(loc_h1, clock):
    fake, mm = loc_h1
    fake.ok("cc filter uuid=abc-1234", "clear cc filter")
    fake.on("cc send exp/tool.sh", [resp("h1", data=4)])
    # First an answered command with the same ID for another file (a reused
    # ID): it must not count. Then the requested file's row.
    other = cc_commands_rows("h1", {"id": "4", "responses": "1", "sent": "[x.sh]"})
    row = cc_commands_rows("h1", {"id": "4", "responses": "1", "sent": "[exp/tool.sh]"})
    fake.on("cc commands", [other], [other], [row])
    cc.CC(mm).send_wait("vm", "exp/tool.sh", "exp")
    # _check_filter reads once, then the wait skips "other" and reads again
    assert len(fake.calls("cc commands")) == 3 and clock.sleeps[-1:] == [1.0]
    assert (
        fake.commands[fake.commands.index("cc send exp/tool.sh") + 1]
        == "clear cc filter"
    )


@pytest.mark.parametrize(
    ("src", "sent"),
    [
        ("exp/sub/tool.sh", "[exp/sub/tool.sh]"),
        ("sub/tool.sh", "[exp/sub/tool.sh]"),
        ("tool.sh", "[exp/tool.sh]"),
    ],
)
def test_send_wait_keeps_source_directories_in_the_sent_column(src, sent):
    with FakeMinimega(hosts=["h1"]) as fake:
        _located(fake)
        fake.ok("cc filter uuid=abc-1234", "clear cc filter")
        fake.on(f"cc send {src}", [resp("h1", data=4)])
        fake.on(
            "cc commands",
            [cc_commands_rows("h1", {"id": "4", "responses": "1", "sent": sent})],
        )
        with fake.connect(namespace="exp") as mm:
            cc.CC(mm).send_wait("vm", src, "exp", grace=5)
    (request,) = [r for r in fake.requests if r.command == f"cc send {src}"]
    assert request.namespace == "exp"


@pytest.mark.parametrize("explicit", [False, True])
def test_send_wait_matches_an_absolute_source_below_the_file_store(explicit):
    # minimega records "/<filepath>/exp/tool.sh" as "exp/tool.sh".
    with FakeMinimega(hosts=["h1"]) as fake:
        root = "/srv/mm/files" if explicit else fake.files_dir
        src = f"{root}/exp/tool.sh"
        _located(fake)
        fake.ok("cc filter uuid=abc-1234", "clear cc filter")
        fake.on(f"cc send {src}", [resp("h1", data=4)])
        row = {"id": "4", "responses": "1", "sent": "[exp/tool.sh]"}
        fake.on("cc commands", [cc_commands_rows("h1", row)])
        with fake.connect(namespace="exp") as mm:
            cc.CC(mm).send_wait(
                "vm", src, grace=5, files_dir=root if explicit else None
            )
    assert ("args" in fake.commands) is not explicit


def test_regression_read_responses_skips_unregistered_clients(caplog):
    """Regression: skip old-run clients that no longer appear in cc clients."""
    stale = _OTHER_UUID
    _r = _cc_responses_text
    text = _r("3", stale, stdout="old") + _r("3", _UUID, stdout="new")
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc responses 3", [resp("h1", response=text)])
        fake.on("cc clients", [_client_resp("h1", _UUID.upper())])
        fake.on(f"cc exitcode 3 {_UUID}", [resp("h1", response="0")])
        with fake.connect() as mm:
            with caplog.at_level("WARNING", logger="minimega.cc"):
                results = cc.CC(mm).read_responses("3")
        asked = fake.calls(re.compile(r"cc exitcode .*"))
    assert [(r.uuid, r.stdout) for r in results] == [(_UUID, "new")] and asked == [
        f"cc exitcode 3 {_UUID}"
    ]
    assert any(stale in r.message for r in caplog.records)


@pytest.mark.parametrize("cmd,text", [("silent", "\n"), ("9", "")])
def test_read_responses_skips_empty(cmd, text):
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on(f"cc responses {cmd}", [resp("h1", response=text)])
        with fake.connect() as mm:
            assert cc.CC(mm).read_responses(cmd) == []
    assert "cc clients" not in fake.commands


# Ported from sceptre-phenix-apps' test_mm_cc_client_seen_* (test_utils.py).
@pytest.mark.parametrize(
    ("resps", "uuid", "expected"),
    [
        ([_client_resp("h1", "abc-1234")], "ABC-1234", "h1"),  # case-insensitive
        ([_client_resp("h1", "zzz-9999")], "abc-1234", None),
        # Guest hostnames are not unique: the host owning the UUID wins.
        (
            [
                _client_resp("h1", "zzz-9999", "foo"),
                _client_resp("h2", "abc-1234", "foo"),
            ],
            "abc-1234",
            "h2",
        ),
        ([resp("h1"), _client_resp("h2", "abc-1234")], "abc-1234", "h2"),  # null table
    ],
    ids=["case-insensitive", "absent", "owner-not-decoy", "null-tabular"],
)
def test_client_seen(resps, uuid, expected):
    with FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on("cc clients", resps)
        with fake.connect() as mm:
            assert cc.CC(mm)._client_seen(uuid) == expected


def test_response_files_splits_on_header_lines_only():
    # Ported from test_cc_response_files_*: contents may contain "/" and ":".
    other = "11111111-2222-3333-4444-555555555555"
    text = _cc_responses_text("3", stderr="warn: x", stdout="a/b") + _cc_responses_text(
        "12", other, stdout="c: d"
    )
    assert cc._response_files(text) == {
        ("3", _UUID): {"stderr": "warn: x", "stdout": "a/b"},
        ("12", other): {"stdout": "c: d"},
    }


def test_wait_for_exitcode_without_a_host_warns(caplog):
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc exitcode 3 abc", [resp("h1", response="0")])
        with fake.connect() as mm, caplog.at_level("WARNING", logger="minimega.cc"):
            assert cc.CC(mm).wait_for_exitcode("3", "abc")["Response"] == "0"
    assert any("without a host" in r.message for r in caplog.records)


# --- review follow-ups --------------------------------------------------------


def test_fake_lists_the_filter_each_command_was_created_under():
    # minimega snapshots the filter when a command is created; a later filter
    # change or clear does not alter it.
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.ok(re.compile(r"cc filter .*"), "clear cc filter")
        fake.on("cc exec-once a", [resp("h1", data=1)])
        fake.on("cc exec-once b", [resp("h1", data=2)])
        fake.on(
            "cc commands",
            [cc_commands_rows("h1", {"id": "1"}, {"id": "2"}, {"id": "3"})],
        )
        with fake.connect() as mm:
            mm.cc_filter("uuid=a")
            mm.cc_exec_once("a")
            mm.cc_filter("uuid=b")
            mm.cc_exec_once("b")
            mm.clear_cc_filter()
            listed = {c.id: c.filter for c in cc.CC(mm).commands()}
    # 3 was never created through the fake: the filter in effect now.
    assert listed == {"1": "uuid=a", "2": "uuid=b", "3": ""}


def test_fake_keeps_filters_and_ids_per_namespace():
    # Each namespace has its own filter and numbers its own commands, so the
    # same host and ID in two namespaces are two commands with two filters.
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.ok(re.compile(r"cc filter .*"), "clear cc filter")
        fake.on("cc exec-once x", [resp("h1", data=1)])
        fake.on("cc commands", [cc_commands_rows("h1", {"id": "1"})])
        with fake.connect(namespace="a") as mm_a, fake.connect(namespace="b") as mm_b:
            mm_a.cc_filter("uuid=a")
            mm_b.cc_filter("uuid=b")
            mm_a.cc_exec_once("x")
            mm_b.cc_exec_once("x")
            mm_b.clear_cc_filter()  # does not touch namespace a's filter
            assert fake.cc_filters == {"a": "uuid=a", "b": ""}
            assert [c.filter for c in cc.CC(mm_a).commands()] == ["uuid=a"]
            assert [c.filter for c in cc.CC(mm_b).commands()] == ["uuid=b"]
        # commands without a namespace use minimega's default one
        with fake.connect() as mm, fake.connect(namespace="minimega") as mm_default:
            mm.cc_filter("uuid=d")
            assert fake.cc_filters["minimega"] == "uuid=d" == fake.cc_filter
            mm_default.clear_cc_filter()
            assert fake.cc_filter == ""


def test_fake_keeps_the_filter_when_cc_filter_is_rejected():
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.ok("cc filter uuid=a")
        fake.on("cc filter bad=", [resp("h1", error="invalid filter")])
        fake.on("cc exec-once x", [resp("h1", data=1)])
        fake.on("cc commands", [cc_commands_rows("h1", {"id": "1"})])
        with fake.connect(raise_errors=False) as mm:
            mm.cc_filter("uuid=a")
            mm.cc_filter("bad=")
            mm.cc_exec_once("x")
            assert [c.filter for c in cc.CC(mm).commands()] == ["uuid=a"]


def test_exec_wait_reads_structured_output_without_header_confusion():
    # stdout that contains a line shaped like a response header
    stdout = f"before\n4/{_UUID}/stderr:\nafter"
    data = [{"ID": 3, "UUID": _UUID, "Stdout": stdout + "\n", "Stderr": "warn"}]
    text = _cc_responses_text("3", _UUID, stdout=stdout, stderr="warn")
    with FakeMinimega(hosts=["h1"]) as fake:
        _exec_wait_fake(fake, "cat x", 3, text)
        fake.on("cc responses 3", [resp("h1", response=text, data=data)])
        with fake.connect() as mm:
            result = cc.CC(mm).exec_wait("foo", "cat x")
    assert (result.stdout, result.stderr) == (stdout, "warn")


def test_exec_wait_ignores_other_hosts_responses():
    text = _cc_responses_text("3", _UUID, stdout="right")
    other = _cc_responses_text("3", _UUID, stdout="wrong")
    with FakeMinimega(hosts=["h1", "h2"]) as fake:
        _exec_wait_fake(fake, "hostname", 3, text)
        # The sibling answers last, so output read without the host check
        # would overwrite the owner's.
        fake.on(
            "cc responses 3", [resp("h1", response=text), resp("h2", response=other)]
        )
        with fake.connect() as mm:
            result = cc.CC(mm).exec_wait("foo", "hostname")
    assert result.stdout == "right"


def test_read_responses_uses_structured_data():
    data = [{"ID": 3, "UUID": _UUID, "Stdout": "out\n", "Stderr": ""}]
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc responses x", [resp("h1", response="ignored", data=data)])
        fake.on(f"cc exitcode 3 {_UUID}", [resp("h1", response="0")])
        fake.on("cc clients", [_client_resp("h1", _UUID)])
        with fake.connect() as mm:
            (result,) = cc.CC(mm).read_responses("x")
    assert (result.stdout, result.stderr, result.all_output) == (
        "out",
        "",
        "stdout:\nout",
    )


def test_wait_for_command_fails_when_a_seen_command_disappears(clock):
    seen = cc_commands_rows("h1", {"id": "5", "responses": "0"})
    gone = cc_commands_rows("h1")
    replies = iter([[seen]] + [[gone]] * 1000)
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc commands", lambda _c, _m: next(replies))
        with fake.connect() as mm:
            with pytest.raises(cc.CCError, match="disappeared"):
                cc.CC(mm).wait_for_command("5", host="h1", appear_grace=30)
    assert 30 <= clock.now <= 40


def test_wait_for_command_tolerates_a_briefly_missing_command(clock):
    seen = cc_commands_rows("h1", {"id": "5", "responses": "0"})
    gone = cc_commands_rows("h1")
    done = cc_commands_rows("h1", {"id": "5", "responses": "1"})
    replies = iter([[seen], [gone], [gone], [seen], [gone], [done]])
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc commands", lambda _c, _m: next(replies))
        with fake.connect() as mm:
            cc.CC(mm).wait_for_command("5", host="h1", appear_grace=1.5, poll=1)


def test_send_wait_accepts_a_source_found_without_the_namespace(loc_h1):
    # minimega tries "shared/tool.sh" before "exp/shared/tool.sh"
    fake, mm = loc_h1
    fake.ok("cc filter uuid=abc-1234", "clear cc filter")
    fake.on("cc send shared/tool.sh", [resp("h1", data=4)])
    fake.on(
        "cc commands",
        [
            cc_commands_rows(
                "h1", {"id": "4", "responses": "1", "sent": "[shared/tool.sh]"}
            )
        ],
    )
    cc.CC(mm).send_wait("vm", "shared/tool.sh", "exp", grace=5)


def test_a_failed_mount_clear_is_retried_on_a_new_connection(tmp_path, monkeypatch):
    # The mount succeeded; the connection then times out while clearing it.
    src = tmp_path / "f"
    src.write_text("x")
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    mounts = set()

    def on_mount(cmd, _m):
        mounts.add(_operand(cmd, -1))
        return [resp("h1")]

    def on_clear(cmd, _m):
        path = _operand(cmd, -1)
        mounts.discard(path)
        # unmounting takes the guest's files out of the directory
        for child in Path(path).iterdir():
            child.unlink()
        return [resp("h1")]

    with FakeMinimega(hosts=["h1"]) as fake:
        _located(fake)
        fake.on(re.compile(r"cc mount abc-1234 .*"), on_mount)
        fake.on(re.compile(r"clear cc mount .*"), on_clear)
        with fake.connect(timeout=5) as mm:
            real_run = mm._run

            attempts = []

            def run(*args):
                if args[:3] == ("clear", "cc", "mount"):
                    attempts.append(args)
                    mm.close()  # what _get_response does on a timeout
                    raise TimeoutError("timed out")
                return real_run(*args)

            monkeypatch.setattr(mm, "_run", run)
            cc.CC(mm).mount_send("vm", src, "/x", mount_root=mount_root)
    assert len(attempts) == 1  # once on the original connection
    assert mounts == set()
    assert len(fake.calls(re.compile(r"clear cc mount .*"))) == 1
    assert list(mount_root.iterdir()) == []


def test_a_mount_clear_that_fails_everywhere_is_reported(tmp_path, loc_h1):
    src = tmp_path / "f"
    src.write_text("x")
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    fake, mm = loc_h1
    fake.ok(re.compile(r"cc mount abc-1234 .*"))

    def unmounted_then_failed(cmd, _m):
        MOUNTED.discard(_operand(cmd, -1))  # unmounted, but the reply failed
        return [resp("h1", error="no such mount")]

    fake.on(re.compile(r"clear cc mount .*"), unmounted_then_failed)
    with pytest.raises(cc.CCError, match=r"clear cc mount .*mounts"):
        cc.CC(mm).mount_send("vm", src, "/x", mount_root=mount_root)
    # tried on this connection and on a new one
    assert len(fake.calls(re.compile(r"clear cc mount .*"))) == 2


def test_an_unexpected_error_while_clearing_a_mount_is_not_disguised(
    tmp_path, loc_h1, monkeypatch
):
    # Only minimega and socket errors count as a failed clear; anything else
    # (a bug) propagates as itself, not as a CCError or a retry.
    src = tmp_path / "f"
    src.write_text("x")
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    fake, mm = loc_h1
    fake.ok(re.compile(r"cc mount abc-1234 .*"), re.compile(r"clear cc mount .*"))
    monkeypatch.setattr(cc._responses, "raise_for_errors", Mock(side_effect=TypeError))
    with pytest.raises(TypeError):
        cc.CC(mm).mount_send("vm", src, "/x", mount_root=mount_root)
    assert len(fake.calls(re.compile(r"clear cc mount .*"))) == 1


def test_mount_recv_never_writes_through_a_link_in_the_destination(tmp_path, loc_h1):
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    outside = tmp_path / "outside"
    outside.mkdir()
    dst = tmp_path / "out"
    dst.mkdir()
    fake, mm = loc_h1

    def on_mount(cmd, _m):
        guest = _mount_dir(cmd)
        # d1/x is a link out of dst; d2/x is a directory with a file in it.
        (guest / "d1").mkdir()
        (guest / "d1" / "x").symlink_to(outside)
        (guest / "d2" / "x").mkdir(parents=True)
        (guest / "d2" / "x" / "passwd").write_text("owned")
        return [resp("h1")]

    fake.on(re.compile(r"cc mount abc-1234 .*"), on_mount)
    fake.ok(re.compile(r"clear cc mount .*"))
    with pytest.raises(ValueError, match="is a link"):
        cc.CC(mm).mount_recv("vm", ["/d1", "/d2"], str(dst), mount_root=mount_root)
    assert (dst / "x").is_symlink()
    assert list(outside.iterdir()) == []


def test_stream_recv_rejects_a_destination_in_its_response_directory(tmp_path):
    with FakeMinimega(hosts=["h1"]) as fake:
        files_dir, resp_dir = _stream_recv_common(fake, tmp_path)
        fake.on("cc commands", _write_response(resp_dir, "file", b"data"))
        mm = fake.connect(namespace="exp")
        dst = resp_dir / "7" / "abc-1234" / "kept"
        with pytest.raises(ValueError, match="inside the response directory"):
            cc.CC(mm).stream_recv("vm", "/file", dst, files_dir=files_dir)


def test_kill_process_puts_a_leading_hyphen_pattern_after_double_dash():
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.ok("cc filter uuid=a", "clear cc filter", re.compile(r"cc exec-once .*"))
        with fake.connect() as mm:
            cc.CC(mm).kill_process("uuid=a", "-x")
    assert fake.calls(re.compile(r"cc exec-once .*")) == ["cc exec-once pkill -- -x"]


def test_send_wait_sends_a_path_with_spaces_as_one_operand(loc_h1):
    fake, mm = loc_h1
    fake.ok("cc filter uuid=abc-1234", "clear cc filter")
    fake.on('cc send "exp/my tool.sh"', [resp("h1", data=4)])
    row = cc_commands_rows(
        "h1", {"id": "4", "responses": "1", "sent": "[exp/my tool.sh]"}
    )
    fake.on("cc commands", [row])
    cc.CC(mm).send_wait("vm", "exp/my tool.sh", "exp", grace=5)
    assert 'cc send "exp/my tool.sh"' in fake.commands


def test_a_mount_root_with_spaces_is_one_argument_to_mount_and_clear(tmp_path, loc_h1):
    src = tmp_path / "f"
    src.write_text("x")
    mount_root = tmp_path / "my mounts"
    mount_root.mkdir()
    fake, mm = loc_h1
    fake.ok(re.compile(r"cc mount abc-1234 .*"), re.compile(r"clear cc mount .*"))
    cc.CC(mm).mount_send("vm", src, "/x", mount_root=mount_root)
    (mount,) = fake.calls(re.compile(r"cc mount abc-1234 .*"))
    (clear,) = fake.calls(re.compile(r"clear cc mount .*"))
    assert re.fullmatch(
        rf'cc mount abc-1234 "{re.escape(str(mount_root))}/[^"]+"', mount
    )
    assert clear == "clear " + mount.replace(" abc-1234 ", " ", 1)


def test_waits_never_sleep_past_their_timeout(clock):
    # poll=4 with timeout=10: the last sleep is cut to 2, so the wait ends at
    # exactly 10s instead of 12s.
    def rows(responses):
        return [
            cc_commands_rows("h1", {"id": "5", "responses": responses, "prefix": "p"})
        ]

    with FakeMinimega(hosts=["h1"]) as fake:
        # Answered after more polls than the timeout allows.
        fake.on("cc commands", _cmd_reply_after(10, rows("1"), rows("0")))
        with fake.connect() as mm:
            with pytest.raises(cc.CCTimeout):
                cc.CC(mm).wait_for_command("5", host="h1", timeout=10, poll=4)
            assert clock.sleeps == [4, 4, 2]
            clock.sleeps.clear()
            start = clock.now
            fake.on("cc commands", _cmd_reply_after(10, rows("1"), rows("0")))
            with pytest.raises(cc.CCTimeout):
                cc.CC(mm).wait_for_prefix("p", 1, timeout=10, poll=4)
            assert clock.sleeps == [4, 4, 2] and clock.now - start == 10


def test_an_unbounded_wait_keeps_its_full_poll(clock):
    seen = cc_commands_rows("h1", {"id": "5", "responses": "0"})
    done = cc_commands_rows("h1", {"id": "5", "responses": "1"})
    replies = iter([[seen], [seen], [done]])
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc commands", lambda _c, _m: next(replies))
        with fake.connect() as mm:
            cc.CC(mm).wait_for_command("5", host="h1", poll=4)
    assert clock.sleeps == [4, 4]


def test_locate_client_finds_a_vm_recreated_during_the_grace(clock):
    # The VM is relaunched with a new UUID while the helper waits for the
    # client of the old one; the new UUID is looked up on the next poll.
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on(
            "vm info summary",
            [_vm_resp("h1", "foo", "old-0000")],
            [_vm_resp("h1", "foo", "new-1111")],
        )
        fake.on(
            "cc clients",
            [resp("h1")],
            [_client_resp("h1", "new-1111", "foo")],
        )
        with fake.connect() as mm:
            assert cc.CC(mm).locate_client("foo", grace=60.0) == ("new-1111", "h1")


def test_locate_client_keeps_the_last_uuid_when_the_vm_is_briefly_unlisted(clock):
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("vm info summary", [_vm_resp("h1", "foo", "abc-1234")], [resp("h1")])
        fake.on("cc clients", [resp("h1")], [_client_resp("h1", "abc-1234", "foo")])
        with fake.connect() as mm:
            assert cc.CC(mm).locate_client("foo", grace=60.0) == ("abc-1234", "h1")


@pytest.mark.parametrize("path", ["/tmp/*.log", "c:/tmp/a?.txt"])
def test_delete_file_windows_refuses_wildcards_without_glob(path):
    with FakeMinimega(hosts=["h1"]) as fake:
        with fake.connect() as mm:
            with pytest.raises(ValueError, match="wildcard"):
                cc.CC(mm).delete_file("uuid=a", path, os_type="windows")
    assert fake.calls(re.compile(r"cc .*")) == []


def test_read_responses_keeps_files_other_than_stdout_and_stderr():
    # Data carries only stdout and stderr; result.json comes from the text.
    stdout = f"line\n3/{_UUID}/fake:\nnot a file"
    data = [{"ID": 3, "UUID": _UUID, "Stdout": stdout + "\n", "Stderr": ""}]
    # minimega prints each file's contents, as stored, then a newline
    text = f'3/{_UUID}/result.json:\n{{"ok": true}}\n3/{_UUID}/stdout:\n{stdout}\n\n'
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc responses x", [resp("h1", response=text, data=data)])
        fake.on(f"cc exitcode 3 {_UUID}", [resp("h1", response="0")])
        fake.on("cc clients", [_client_resp("h1", _UUID)])
        with fake.connect() as mm:
            (result,) = cc.CC(mm).read_responses("x")
    assert result.stdout == stdout
    assert result.all_output == f'stdout:\n{stdout}\nresult.json:\n{{"ok": true}}'


@pytest.mark.parametrize("raise_errors", [True, False])
def test_mount_send_does_not_copy_when_the_mount_is_refused(tmp_path, raise_errors):
    src = tmp_path / "payload.txt"
    src.write_text("hello")
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    with FakeMinimega(hosts=["h1"]) as fake:
        _located(fake)
        fake.on(
            re.compile(r"cc mount abc-1234 .*"), [resp("h1", error="already connected")]
        )
        fake.ok(re.compile(r"clear cc mount .*"))
        with fake.connect(raise_errors=raise_errors) as mm:
            with pytest.raises(minimega.Error, match="already connected"):
                cc.CC(mm).mount_send(
                    "vm", src, "/opt/payload.txt", mount_root=mount_root
                )
        # the refused mount is cleared by its path, in case it was made
        assert len(fake.calls(re.compile(r"clear cc mount .*"))) == 1
    assert list(mount_root.iterdir()) == []


def test_mount_send_reports_a_clear_that_returns_an_error_row(tmp_path):
    src = tmp_path / "payload.txt"
    src.write_text("hello")
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    with FakeMinimega(hosts=["h1"]) as fake:
        _located(fake)
        fake.ok(re.compile(r"cc mount abc-1234 .*"))

        def unmounted_then_failed(cmd, _m):
            MOUNTED.discard(_operand(cmd, -1))
            return [resp("h1", error="no such mount")]

        fake.on(re.compile(r"clear cc mount .*"), unmounted_then_failed)
        with fake.connect(raise_errors=False) as mm:
            with pytest.raises(cc.CCError, match="no such mount"):
                cc.CC(mm).mount_send("vm", src, "/payload.txt", mount_root=mount_root)
        # retried once on a new connection
        assert len(fake.calls(re.compile(r"clear cc mount .*"))) == 2


def test_filtered_vm_raises_when_minimega_rejects_the_filter(loc_h1):
    fake, _ = loc_h1
    fake.on("cc filter uuid=abc-1234", [resp("h1", error="bad filter")])
    fake.ok("clear cc filter")
    with fake.connect(raise_errors=False) as mm:
        with pytest.raises(minimega.Error, match="bad filter"):
            with cc.CC(mm).filtered_vm("vm"):
                pytest.fail("the block ran under a rejected filter")


def test_other_files_never_come_from_inside_stdout_or_stderr():
    # stderr holds an exact copy of the stdout section, then a header-shaped
    # line naming a file that does not exist.
    stdout = "out"
    # minimega prints stdout's file ("out\n") followed by a newline
    fake_section = f"3/{_UUID}/stdout:\n{stdout}\n\n3/{_UUID}/ghost.txt:\nboo"
    data = [{"ID": 3, "UUID": _UUID, "Stdout": stdout + "\n", "Stderr": fake_section}]
    text = (
        f"3/{_UUID}/real.txt:\nkept\n"
        f"3/{_UUID}/stderr:\n{fake_section}\n"
        f"3/{_UUID}/stdout:\n{stdout}\n\n"  # the file holds "out\n"
    )
    files = cc._response_outputs({"Response": text, "Data": data})[("3", _UUID)]
    assert files == {"stdout": "out", "stderr": fake_section, "real.txt": "kept"}


def test_other_files_with_header_shaped_lines_are_kept_unsplit(caplog):
    # "notes" holds a line shaped like a stdout header: it cannot be told from
    # the start of another file, so the run is kept verbatim, not split.
    data = [{"ID": 3, "UUID": _UUID, "Stdout": "out\n", "Stderr": ""}]
    run = f"3/{_UUID}/notes:\nline\n3/{_UUID}/stdout:\nnot really"
    text = f"{run}\n3/{_UUID}/stdout:\nout\n\n"
    with caplog.at_level("WARNING", logger="minimega.cc"):
        files = cc._response_outputs({"Response": text, "Data": data})[("3", _UUID)]
    assert files == {"stdout": "out", cc.UNPARSED: run}
    assert any("kept unsplit" in r.message for r in caplog.records)


def test_two_other_files_are_kept_unsplit():
    # Two files, or one file with a header-shaped line? It cannot be known.
    data = [{"ID": 3, "UUID": _UUID, "Stdout": "out\n", "Stderr": ""}]
    run = f"3/{_UUID}/a.txt:\nx\n3/{_UUID}/b.txt:\ny"
    text = f"{run}\n3/{_UUID}/stdout:\nout\n\n"
    files = cc._response_outputs({"Response": text, "Data": data})[("3", _UUID)]
    assert files == {"stdout": "out", cc.UNPARSED: run}


def test_a_stdio_section_out_of_step_with_data_drops_the_other_files(caplog):
    data = [{"ID": 3, "UUID": _UUID, "Stdout": "out\n", "Stderr": ""}]
    text = f"3/{_UUID}/stdout:\nsomething else\n\n3/{_UUID}/notes:\nn\n"
    with caplog.at_level("WARNING", logger="minimega.cc"):
        files = cc._response_outputs({"Response": text, "Data": data})[("3", _UUID)]
    assert files == {"stdout": "out"}
    assert any("does not match" in r.message for r in caplog.records)


def test_read_responses_raises_when_every_host_failed():
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc responses x", [resp("h1", error="permission denied")])
        with fake.connect() as mm:
            with pytest.raises(cc.CCError, match="permission denied"):
                cc.CC(mm).read_responses("x")


def test_read_responses_keeps_other_hosts_and_treats_no_responses_as_empty(caplog):
    text = _cc_responses_text("3", _UUID, stdout="ok")
    with FakeMinimega(hosts=["h1", "h2", "h3"]) as fake:
        fake.on(
            "cc responses 3",
            [
                resp("h1", response=text),
                resp("h2", error="no responses for 3"),
                resp("h3", error="disk failure"),
            ],
        )
        fake.on(f"cc exitcode 3 {_UUID}", [resp("h1", response="0")])
        fake.on("cc clients", [_client_resp("h1", _UUID)])
        with fake.connect() as mm, caplog.at_level("WARNING", logger="minimega.cc"):
            (result,) = cc.CC(mm).read_responses("3")
    assert result.stdout == "ok"
    messages = [r.message for r in caplog.records]
    assert any("disk failure" in m for m in messages)
    assert not any("no responses for" in m for m in messages)
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc responses 9", [resp("h1", error="no responses for 9")])
        with fake.connect() as mm:
            assert cc.CC(mm).read_responses("9") == []


def test_the_default_namespace_keeps_responses_at_the_top(tmp_path):
    (tmp_path / "miniccc_responses").mkdir()
    (tmp_path / "exp" / "miniccc_responses").mkdir(parents=True)
    with FakeMinimega() as fake:
        with fake.connect(namespace="minimega") as mm:
            assert cc.CC(mm).responses_dir(tmp_path) == tmp_path / "miniccc_responses"
        with fake.connect(namespace="exp") as mm:
            assert cc.CC(mm).responses_dir(tmp_path) == (
                tmp_path / "exp" / "miniccc_responses"
            )


@pytest.mark.parametrize(
    ("src", "names"),
    [
        ("tool.sh", ["tool.sh", "exp/tool.sh"]),
        # "exp/tool.sh" may be the store's top-level exp/ or exp/exp/tool.sh
        ("exp/tool.sh", ["exp/tool.sh", "exp/exp/tool.sh"]),
    ],
)
def test_sent_names_include_the_namespace_directory(src, names):
    assert cc._sent_names(src, "exp") == names
    assert cc._sent_names(src, "minimega") == names[:1]


def test_mount_send_refuses_a_mount_this_process_cannot_see(tmp_path, monkeypatch):
    src = tmp_path / "f"
    src.write_text("x")
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    with FakeMinimega(hosts=["h1"]) as fake:
        _located(fake)
        fake.ok(re.compile(r"cc mount abc-1234 .*"), re.compile(r"clear cc mount .*"))
        monkeypatch.setattr(cc.os.path, "ismount", lambda _p: False)
        with fake.connect() as mm:
            with pytest.raises(cc.CCError, match="not a mount point here"):
                cc.CC(mm).mount_send("vm", src, "/x", mount_root=mount_root)
        assert len(fake.calls(re.compile(r"clear cc mount .*"))) == 1
    assert list(mount_root.iterdir()) == []  # nothing copied into the empty dir


def test_a_failed_setup_reports_a_mount_still_in_place(tmp_path, monkeypatch, caplog):
    src = tmp_path / "f"
    src.write_text("x")
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    with FakeMinimega(hosts=["h1"]) as fake:
        _located(fake)
        fake.on(re.compile(r"cc mount abc-1234 .*"), [resp("h1", error="mount failed")])
        fake.ok(re.compile(r"clear cc mount .*"))
        monkeypatch.setattr(cc.os.path, "ismount", lambda _p: True)
        with fake.connect() as mm, caplog.at_level("ERROR", logger="minimega.cc"):
            with pytest.raises(minimega.Error, match="mount failed") as info:
                cc.CC(mm).mount_send("vm", src, "/x", mount_root=mount_root)
    assert any("still mounted" in r.message for r in caplog.records)
    if hasattr(info.value, "__notes__"):
        assert "unmount it" in info.value.__notes__[0]


# --- review follow-ups (2) ----------------------------------------------------


def test_read_responses_does_not_wait_for_an_exit_code_a_recv_never_records(clock):
    text = _cc_responses_text("4", _UUID, **{"tmp/log.txt": "data"})
    rows = cc_commands_rows(
        "h1", {"id": "4", "command": "[]", "received": "[/tmp/log.txt]"}
    )
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc responses 4", [resp("h1", response=text)])
        fake.on("cc clients", [_client_resp("h1", _UUID)])
        fake.on("cc commands", [rows])
        with fake.connect() as mm:
            (result,) = cc.CC(mm).read_responses("4")
    assert result.exitcode is None and "tmp/log.txt:\ndata" in result.all_output
    assert fake.calls(re.compile(r"cc exitcode .*")) == [] and clock.now == 0


def test_read_responses_waits_for_the_exit_code_of_a_foreground_exec():
    text = _cc_responses_text("3", _UUID, stdout="ok")
    rows = cc_commands_rows("h1", {"id": "3", "command": "[hostname]"})
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc responses 3", [resp("h1", response=text)])
        fake.on("cc clients", [_client_resp("h1", _UUID)])
        fake.on("cc commands", [rows])
        fake.on(f"cc exitcode 3 {_UUID}", [resp("h1", response="5")])
        with fake.connect() as mm:
            (result,) = cc.CC(mm).read_responses("3")
    assert result.exitcode == 5


def test_exec_wait_reports_the_vm_hosts_responses_error():
    with FakeMinimega(hosts=["h1", "h2"]) as fake:
        _exec_wait_fake(fake, "true", 3, "")
        fake.on(
            "cc responses 3",
            [resp("h1", error="permission denied"), resp("h2", error="no such id")],
        )
        with fake.connect() as mm:
            with pytest.raises(cc.CCError, match="h1.*permission denied"):
                cc.CC(mm).exec_wait("foo", "true")


def test_exec_wait_treats_no_responses_on_the_vm_host_as_silence():
    with FakeMinimega(hosts=["h1", "h2"]) as fake:
        _exec_wait_fake(fake, "true", 3, "")
        fake.on(
            "cc responses 3",
            [resp("h1", error="no responses for 3"), resp("h2", error="disk failure")],
        )
        with fake.connect() as mm:
            result = cc.CC(mm).exec_wait("foo", "true")
    assert (result.exitcode, result.stdout, result.stderr) == (0, "", "")


def test_exec_wait_timeout_bounds_the_whole_call(clock):
    # The command is answered, but its exit code never arrives: the exit-code
    # wait gets only what is left of the timeout, not its own grace.
    with FakeMinimega(hosts=["h1"]) as fake:
        _exec_wait_fake(fake, "true", 3, "")
        fake.on(f"cc exitcode 3 {_UUID}", [resp("h1", error="not yet")])
        with fake.connect() as mm:
            with pytest.raises(cc.CCTimeout):
                cc.CC(mm).exec_wait("foo", "true", timeout=4, exitcode_grace=60)
    assert clock.now <= 6


def test_check_filter_raises_when_the_hosts_listing_fails():
    with FakeMinimega(hosts=["h1"]) as fake:
        _exec_wait_fake(fake, "true", 3, "")
        fake.on("cc commands", [resp("h1", error="namespace busy")])
        with fake.connect() as mm:
            with pytest.raises(cc.CCError, match="namespace busy"):
                cc.CC(mm).exec_wait("foo", "true")
    assert "clear cc filter" in fake.commands


def test_stream_recv_keeps_a_published_file_when_staging_cleanup_fails(
    tmp_path, monkeypatch, caplog
):
    dst = tmp_path / "result"
    with FakeMinimega(hosts=["h1"]) as fake:
        files_dir, resp_dir = _stream_recv_common(fake, tmp_path)
        fake.on("cc commands", _write_response(resp_dir, "data.log", b"complete"))
        real_replace, real_unlink = Path.replace, Path.unlink

        def cross_device(self, target):
            if resp_dir in self.parents:
                raise OSError(errno.EXDEV, "cross-device link")
            return real_replace(self, target)

        def busy(self, *args, **kwargs):
            if resp_dir in self.parents:
                raise OSError(errno.EBUSY, "busy")
            return real_unlink(self, *args, **kwargs)

        monkeypatch.setattr(Path, "replace", cross_device)
        monkeypatch.setattr(Path, "unlink", busy)
        with fake.connect(namespace="exp") as mm:
            with caplog.at_level("WARNING", logger="minimega.cc"):
                out = cc.CC(mm).stream_recv("vm", "/data.log", dst, files_dir=files_dir)
    assert out == dst and dst.read_bytes() == b"complete"
    assert any("staging copy" in r.message for r in caplog.records)
    assert not (resp_dir / "7" / "abc-1234").exists()  # the rest still ran


def test_mount_recv_refuses_a_destination_that_is_a_link(tmp_path):
    target = tmp_path / "elsewhere"
    target.mkdir()
    link = tmp_path / "out"
    link.symlink_to(target)
    with FakeMinimega() as fake:
        with fake.connect() as mm:
            with pytest.raises(ValueError, match="is a link"):
                cc.CC(mm).mount_recv("vm", "/f", str(link), mount_root=tmp_path)
    assert fake.commands == ["version"]


def test_send_wait_uses_the_connections_namespace():
    with FakeMinimega(hosts=["h1"]) as fake:
        _located(fake)
        fake.ok("cc filter uuid=abc-1234", "clear cc filter")
        fake.on("cc send tool.sh", [resp("h1", data=4)])
        row = {"id": "4", "responses": "1", "sent": "[exp/tool.sh]"}
        fake.on("cc commands", [cc_commands_rows("h1", row)])
        with fake.connect(namespace="exp") as mm:
            cc.CC(mm).send_wait("vm", "tool.sh", grace=5)
            with pytest.raises(ValueError, match="runs commands in 'exp'"):
                cc.CC(mm).send_wait("vm", "tool.sh", "other", grace=5)
    assert fake.calls("cc send tool.sh") == ["cc send tool.sh"]


# --- review follow-ups (3) ----------------------------------------------------


def test_exec_wait_sends_nothing_once_finding_the_client_used_the_timeout(clock):
    with FakeMinimega(hosts=["h1"]) as fake:
        _exec_wait_fake(fake, "true", 3, "")
        late = [_client_resp("h1", _UUID, "foo")]
        fake.on("cc clients", [resp("h1")], [resp("h1")], late)
        with fake.connect() as mm:
            with pytest.raises(cc.CCTimeout):
                cc.CC(mm).exec_wait("foo", "true", timeout=4)
    assert "cc exec-once true" not in fake.commands
    # the deadline is checked before the filter is set, too
    assert not fake.calls(re.compile(r"cc filter .*"))


def test_send_wait_without_a_bound_namespace_runs_in_the_one_named():
    with FakeMinimega(hosts=["h1"]) as fake:
        _located(fake)
        fake.ok("cc filter uuid=abc-1234", "clear cc filter")
        fake.on("cc send tool.sh", [resp("h1", data=4)])
        row = {"id": "4", "responses": "1", "sent": "[exp/tool.sh]"}
        fake.on("cc commands", [cc_commands_rows("h1", row)])
        with fake.connect() as mm:
            cc.CC(mm).send_wait("vm", "tool.sh", "exp", grace=5)
    sent = [r for r in fake.requests if r.command != "version"]
    assert sent and all(r.namespace == "exp" for r in sent)


def test_read_responses_of_a_cleared_command_does_not_wait_for_its_exit_code(clock):
    texts = _cc_responses_text("3", _UUID, stdout="a") + _cc_responses_text(
        "4", _UUID, stdout="b"
    )
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc responses all", [resp("h1", response=texts)])
        fake.on("cc clients", [_client_resp("h1", _UUID)])
        fake.on("cc commands", [cc_commands_rows("h1")])  # both cleared
        fake.on(f"cc exitcode 3 {_UUID}", [resp("h1", response="0")])
        fake.on(f"cc exitcode 4 {_UUID}", [resp("h1", error="no exit code")])
        with fake.connect() as mm:
            # the responses outlive the cleared commands in the store
            results = cc.CC(mm).read_responses("all")
    assert [(r.id, r.exitcode) for r in results] == [("3", 0), ("4", None)]
    assert clock.now == 0


def test_a_command_gone_before_its_filter_is_checked_is_an_error():
    with FakeMinimega(hosts=["h1"]) as fake:
        _exec_wait_fake(fake, "true", 3, "")
        fake.on("cc commands", [cc_commands_rows("h1")])  # cleared already
        with fake.connect() as mm:
            with pytest.raises(cc.CCError, match="disappeared .* filter"):
                cc.CC(mm).exec_wait("foo", "true")


def test_wait_for_exitcode_never_sleeps_past_its_grace(clock):
    # A code arrives only after more polls than the grace allows, so a wait
    # that overruns returns it (and fails) instead of stalling.
    not_yet = [resp("h1", error="not yet")]
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc exitcode 3 abc", *[not_yet] * 5, [resp("h1", response="0")])
        with fake.connect() as mm:
            with pytest.raises(cc.CCTimeout):
                cc.CC(mm).wait_for_exitcode("3", "abc", grace=5, poll=4, host="h1")
    assert clock.sleeps == [4, 1]


@pytest.mark.parametrize(
    "call",
    [
        lambda c: c.kill_process("uuid=a", "x"),
        lambda c: c.delete_file("uuid=a", "/tmp/x"),
        lambda c: c.delete_file("uuid=a", "/tmp/x", glob=True),
        lambda c: c.delete_file("uuid=a", "/tmp/x", os_type="windows"),
    ],
)
def test_a_rejected_kill_or_delete_raises_with_errors_as_rows(call):
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.ok("cc filter uuid=a", "clear cc filter")
        fake.on(re.compile(r"cc exec-once .*"), [resp("h1", error="no clients")])
        with fake.connect(raise_errors=False) as mm:
            with pytest.raises(minimega.Error, match="no clients"):
                call(cc.CC(mm))
    assert fake.commands[-1] == "clear cc filter"


def test_mount_recv_of_several_files_creates_a_directory(tmp_path, loc_h1):
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    dst = tmp_path / "out"
    fake, mm = loc_h1

    def on_mount(cmd, _m):
        for name in ("a", "b"):
            (_mount_dir(cmd) / name).write_text(name)
        return [resp("h1")]

    fake.on(re.compile(r"cc mount abc-1234 .*"), on_mount)
    fake.ok(re.compile(r"clear cc mount .*"))
    cc.CC(mm).mount_recv("vm", ["/a", "/b"], str(dst), mount_root=mount_root)
    assert (dst / "a").read_text() == "a" and (dst / "b").read_text() == "b"
    (tmp_path / "file").write_text("x")
    with pytest.raises(ValueError, match="must be a directory"):
        cc.CC(mm).mount_recv(
            "vm", ["/a", "/b"], str(tmp_path / "file"), mount_root=mount_root
        )


# --- review follow-ups (4) ----------------------------------------------------


def test_a_run_naming_several_clients_is_given_to_none(caplog):
    other = _OTHER_UUID
    data = [
        {"ID": 3, "UUID": _UUID, "Stdout": "out\n", "Stderr": ""},
        {"ID": 3, "UUID": other, "Stdout": "o2\n", "Stderr": ""},
    ]
    run = f"3/{_UUID}/a.txt:\nx\n3/{other}/b.txt:\ny"
    text = f"{run}\n3/{_UUID}/stdout:\nout\n\n3/{other}/stdout:\no2\n\n"
    with caplog.at_level("WARNING", logger="minimega.cc"):
        out = cc._response_outputs({"Response": text, "Data": data})
    assert out == {("3", _UUID): {"stdout": "out"}, ("3", other): {"stdout": "o2"}}
    assert any("several clients" in r.message for r in caplog.records)


def test_several_unsplit_runs_of_one_client_are_all_kept():
    data = [{"ID": 3, "UUID": _UUID, "Stdout": "out\n", "Stderr": "err\n"}]
    run1 = f"3/{_UUID}/a:\n1\n3/{_UUID}/b:\n2"
    run2 = f"3/{_UUID}/c:\n3\n3/{_UUID}/d:\n4"
    text = f"{run1}\n3/{_UUID}/stderr:\nerr\n\n{run2}\n3/{_UUID}/stdout:\nout\n\n"
    files = cc._response_outputs({"Response": text, "Data": data})[("3", _UUID)]
    assert files[cc.UNPARSED] == f"{run1}\n{run2}"


def test_read_responses_waits_for_the_code_when_the_listing_failed():
    text = _cc_responses_text("3", _UUID, stdout="ok")
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc responses 3", [resp("h1", response=text)])
        fake.on("cc clients", [_client_resp("h1", _UUID)])
        fake.on("cc commands", [resp("h1", error="busy")])
        not_yet = [resp("h1", error="not yet")]
        fake.on(f"cc exitcode 3 {_UUID}", not_yet, not_yet, [resp("h1", response="4")])
        with fake.connect() as mm:
            (result,) = cc.CC(mm).read_responses("3")
    assert result.exitcode == 4  # not given up after one try


def test_exec_wait_needs_a_reply_from_the_vms_host():
    with FakeMinimega(hosts=["h1", "h2"]) as fake:
        _exec_wait_fake(fake, "true", 3, "")
        fake.on("cc responses 3", [resp("h2", error="no responses for 3")])
        with fake.connect() as mm:
            with pytest.raises(cc.CCError, match="no reply from h1"):
                cc.CC(mm).exec_wait("foo", "true")


def test_exec_wait_reads_no_output_once_the_timeout_passed(clock):
    with FakeMinimega(hosts=["h1"]) as fake:
        _exec_wait_fake(fake, "true", 3, "")
        not_yet = [resp("h1", error="not yet")]
        # the exit code arrives on the poll that reaches the deadline
        fake.on(f"cc exitcode 3 {_UUID}", not_yet, not_yet, [resp("h1", response="0")])
        with fake.connect() as mm:
            with pytest.raises(cc.CCTimeout):
                cc.CC(mm).exec_wait("foo", "true", timeout=4, poll=2)
    assert "cc responses 3" not in fake.commands


def test_mount_recv_refuses_two_files_with_one_name(tmp_path, loc_h1):
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    fake, mm = loc_h1

    def on_mount(cmd, _m):
        for sub in ("a", "b"):
            (_mount_dir(cmd) / sub).mkdir()
            (_mount_dir(cmd) / sub / "log").write_text(sub)
        return [resp("h1")]

    fake.on(re.compile(r"cc mount abc-1234 .*"), on_mount)
    fake.ok(re.compile(r"clear cc mount .*"))
    dst = tmp_path / "out"
    with pytest.raises(ValueError, match="named \\['log'\\]"):
        cc.CC(mm).mount_recv(
            "vm", ["/a/log", "/b/log"], str(dst), mount_root=mount_root
        )
    assert list(dst.iterdir()) == []


def test_stream_recv_reports_a_filter_race_before_stale_responses(tmp_path):
    with FakeMinimega(hosts=["h1"]) as fake:
        files_dir, resp_dir = _stream_recv_common(fake, tmp_path)
        (resp_dir / "7" / "abc-1234").mkdir(parents=True)
        row = {"id": "7", "filter": "os=linux"}
        fake.on("cc commands", [cc_commands_rows("h1", row)])
        with fake.connect(namespace="exp") as mm:
            with pytest.raises(cc.FilterRaceError):
                cc.CC(mm).stream_recv("vm", "/f", tmp_path / "out", files_dir=files_dir)


def test_stream_recv_replaces_a_destination_link_into_staging(tmp_path):
    # replace() swaps the link itself; nothing is written through it.
    with FakeMinimega(hosts=["h1"]) as fake:
        files_dir, resp_dir = _stream_recv_common(fake, tmp_path)
        fake.on("cc commands", _write_response(resp_dir, "file", b"data"))
        dst = tmp_path / "out"
        dst.symlink_to(resp_dir / "7" / "abc-1234" / "file")
        with fake.connect(namespace="exp") as mm:
            out = cc.CC(mm).stream_recv("vm", "/file", dst, files_dir=files_dir)
    assert out == dst and not dst.is_symlink() and dst.read_bytes() == b"data"


@pytest.mark.parametrize(
    ("src", "namespace", "match"),
    [("tool.sh", "", "non-empty namespace"), ("exp/*.sh", None, "pattern")],
)
def test_send_wait_refuses_an_empty_namespace_or_a_pattern(src, namespace, match):
    with FakeMinimega(hosts=["h1"]) as fake:
        with fake.connect() as mm:
            with pytest.raises(ValueError, match=match):
                cc.CC(mm).send_wait("vm", src, namespace)
    assert fake.commands == ["version"]


# --- review follow-ups (5) ----------------------------------------------------


def test_read_responses_with_no_responses_and_a_failed_host_is_empty(caplog):
    with FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on(
            "cc responses 3",
            [resp("h1", error="no responses for 3"), resp("h2", error="disk failure")],
        )
        with fake.connect() as mm, caplog.at_level("WARNING", logger="minimega.cc"):
            assert cc.CC(mm).read_responses("3") == []
    assert any("disk failure" in r.message for r in caplog.records)


def test_read_responses_of_a_prefix_keeps_a_hosts_answered_commands():
    # minimega answers the whole prefix with "no responses for 5" while 5 is
    # pending, hiding 4's answer: 4 is read on its own.
    text = _cc_responses_text("4", _UUID, stdout="done")
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc responses scan", [resp("h1", error="no responses for 5")])
        fake.on("cc responses 4", [resp("h1", response=text)])
        fake.on("cc responses 5", [resp("h1", error="no responses for 5")])
        fake.on(
            "cc commands",
            [
                cc_commands_rows(
                    "h1",
                    {"id": "4", "prefix": "scan", "responses": "1", "command": "[x]"},
                    {"id": "5", "prefix": "scan", "responses": "0", "command": "[x]"},
                )
            ],
        )
        fake.on("cc clients", [_client_resp("h1", _UUID)])
        fake.on(f"cc exitcode 4 {_UUID}", [resp("h1", response="0")])
        with fake.connect() as mm:
            (result,) = cc.CC(mm).read_responses("scan")
    assert (result.id, result.stdout, result.exitcode) == ("4", "done", 0)
    # 5 is asked too: its count of 0 may lag files already written
    assert fake.calls("cc responses 5") == ["cc responses 5"]


def test_read_responses_keeps_a_hosts_answer_beside_its_failed_one(caplog):
    # Read command by command, one host answers 4 but fails 5: 4 is kept.
    text = _cc_responses_text("4", _UUID, stdout="done")
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc responses scan", [resp("h1", error="no responses for 5")])
        fake.on("cc responses 4", [resp("h1", response=text)])
        fake.on("cc responses 5", [resp("h1", error="disk failure")])
        fake.on(
            "cc commands",
            [
                cc_commands_rows(
                    "h1",
                    {"id": "4", "prefix": "scan", "responses": "1", "command": "[x]"},
                    {"id": "5", "prefix": "scan", "responses": "1", "command": "[x]"},
                )
            ],
        )
        fake.on("cc clients", [_client_resp("h1", _UUID)])
        fake.on(f"cc exitcode 4 {_UUID}", [resp("h1", response="0")])
        with fake.connect() as mm, caplog.at_level("WARNING", logger="minimega.cc"):
            (result,) = cc.CC(mm).read_responses("scan")
    assert (result.id, result.stdout) == ("4", "done")
    assert any("disk failure" in r.message for r in caplog.records)


def test_exec_wait_does_not_check_the_filter_once_late(clock):
    with FakeMinimega(hosts=["h1"]) as fake:
        _exec_wait_fake(fake, "true", 3, "")

        def slow_exec(_cmd, _m):
            clock.now += 10  # the submission used up the timeout
            return [resp("h1", data=3)]

        fake.on("cc exec-once true", slow_exec)
        with fake.connect() as mm:
            with pytest.raises(cc.CCTimeout):
                cc.CC(mm).exec_wait("foo", "true", timeout=5)
    assert "cc commands" not in fake.commands
    assert fake.commands[-1] == "clear cc filter"


def test_send_wait_without_any_namespace_runs_in_the_default_one():
    with FakeMinimega(hosts=["h1"]) as fake:
        _located(fake)
        fake.ok("cc filter uuid=abc-1234", "clear cc filter")
        fake.on("cc send tool.sh", [resp("h1", data=4)])
        row = {"id": "4", "responses": "1", "sent": "[tool.sh]"}
        fake.on("cc commands", [cc_commands_rows("h1", row)])
        with fake.connect() as mm:
            cc.CC(mm).send_wait("vm", "tool.sh", grace=5)
    sent = [r for r in fake.requests if r.command != "version"]
    assert sent and all(r.namespace == "minimega" for r in sent)


def test_exec_wait_inside_a_cc_filtered_block_is_refused(loc_h1):
    fake, mm = loc_h1
    fake.ok(re.compile(r"cc filter .*"), "clear cc filter")
    with mm.cc_filtered("os=linux"):
        with pytest.raises(RuntimeError, match="do not nest"):
            cc.CC(mm).exec_wait("vm", "true")
    assert not fake.calls(re.compile(r"cc exec.*"))


# --- review follow-ups (6) ----------------------------------------------------


def test_exec_wait_raises_timeout_when_overall_deadline_expires_during_discovery(
    clock,
):
    """
    Regression: when the overall exec_wait timeout expires while locate_client
    is polling for a VM that is not yet listed, CCTimeout must be raised, not
    CCError("does not exist").
    """
    with FakeMinimega(hosts=["h1"]) as fake:
        # VM never appears in the listing.
        fake.on("vm info summary", [resp("h1")])
        with fake.connect() as mm:
            with pytest.raises(cc.CCTimeout):
                # client_grace > timeout: left() cuts the grace to 4 s, so
                # locate_client exhausts that budget and raises CCError; but
                # the overall deadline also expired, so CCTimeout is raised.
                cc.CC(mm).exec_wait("vm", "true", timeout=4, client_grace=10)
    assert "cc exec-once true" not in fake.commands


def test_exec_wait_preserves_ccerror_for_a_nonexistent_vm_within_budget(clock):
    """
    Regression: when client_grace elapses before the overall timeout, the VM
    truly does not exist, so CCError (not CCTimeout) must propagate.
    """
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("vm info summary", [resp("h1")])
        with fake.connect() as mm:
            with pytest.raises(cc.CCError) as exc_info:
                # timeout=100 is not reached; client_grace=4 expires first.
                cc.CC(mm).exec_wait("vm", "true", timeout=100, client_grace=4)
        assert not isinstance(exc_info.value, cc.CCTimeout), (
            "CCError should not be promoted to CCTimeout when the overall "
            "deadline has not expired"
        )
    assert "cc exec-once true" not in fake.commands


def test_read_responses_of_a_prefix_with_empty_listing_beside_an_error(caplog):
    """
    Regression: when one host's cc commands succeeds but lists no commands
    with the requested prefix, and another host has a real error, the result
    must be empty (not CCError).
    """
    with FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on(
            "cc responses scan",
            [resp("h1", error="no responses for 5"), resp("h2", error="disk failure")],
        )
        # h1 responds to cc commands but lists no commands at all.
        fake.on("cc commands", [cc_commands_rows("h1")])
        with fake.connect() as mm, caplog.at_level("WARNING", logger="minimega.cc"):
            result = cc.CC(mm).read_responses("scan")
    assert result == []
    assert any("disk failure" in r.message for r in caplog.records)


def test_per_command_queries_a_shared_id_only_once():
    """
    Regression: when multiple pending hosts share a command ID, cc responses
    for that ID must be fetched once, not once per host.
    """
    text1 = _cc_responses_text("7", _UUID, stdout="h1-result")
    text2 = _cc_responses_text("7", _OTHER_UUID, stdout="h2-result")
    with FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on(
            "cc responses scan",
            [
                resp("h1", error="no responses for 7"),
                resp("h2", error="no responses for 7"),
            ],
        )
        fake.on(
            "cc responses 7",
            [resp("h1", response=text1), resp("h2", response=text2)],
        )
        fake.on(
            "cc commands",
            [
                cc_commands_rows("h1", {"id": "7", "prefix": "scan", "command": "[x]"}),
                cc_commands_rows("h2", {"id": "7", "prefix": "scan", "command": "[x]"}),
            ],
        )
        fake.on(
            "cc clients",
            [_client_resp("h1", _UUID), _client_resp("h2", _OTHER_UUID)],
        )
        fake.on(f"cc exitcode 7 {_UUID}", [resp("h1", response="0")])
        fake.on(f"cc exitcode 7 {_OTHER_UUID}", [resp("h2", response="0")])
        with fake.connect() as mm:
            results = cc.CC(mm).read_responses("scan")
    assert len(results) == 2
    assert fake.calls("cc responses 7") == ["cc responses 7"]  # once only


def test_per_command_keeps_each_hosts_replies_together_in_host_order():
    # h1 has commands 7 and 9, h2 only 7: one read of 7, and h1's answers
    # come before h2's, as when every host was read on its own.
    def text(cmd_id, uuid, out):
        return _cc_responses_text(cmd_id, uuid, stdout=out)

    with FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on(
            "cc responses scan",
            [resp(h, error="no responses for scan") for h in ("h1", "h2")],
        )
        fake.on(
            "cc responses 7",
            [
                resp("h2", response=text("7", _OTHER_UUID, "h2-7")),
                resp("h1", response=text("7", _UUID, "h1-7")),
            ],
        )
        fake.on("cc responses 9", [resp("h1", response=text("9", _UUID, "h1-9"))])
        rows = {"prefix": "scan", "command": "[x]"}
        fake.on(
            "cc commands",
            [
                cc_commands_rows("h1", {"id": "7", **rows}, {"id": "9", **rows}),
                cc_commands_rows("h2", {"id": "7", **rows}),
            ],
        )
        fake.on(
            "cc clients", [_client_resp("h1", _UUID), _client_resp("h2", _OTHER_UUID)]
        )
        for cmd_id, uuid, host in (
            ("7", _UUID, "h1"),
            ("9", _UUID, "h1"),
            ("7", _OTHER_UUID, "h2"),
        ):
            fake.on(f"cc exitcode {cmd_id} {uuid}", [resp(host, response="0")])
        with fake.connect() as mm:
            results = cc.CC(mm).read_responses("scan")
    assert [r.stdout for r in results] == ["h1-7", "h1-9", "h2-7"]
    assert fake.calls("cc responses 7") == ["cc responses 7"]


def test_a_prefix_host_that_cannot_list_its_commands_is_an_error():
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc responses scan", [resp("h1", error="no responses for 5")])
        fake.on("cc commands", [resp("h1", error="busy")])
        with fake.connect() as mm:
            with pytest.raises(
                cc.CCError, match="could not be read command by command"
            ):
                cc.CC(mm).read_responses("scan")


def test_locate_client_never_sleeps_past_its_grace(clock):
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("vm info summary", [_vm_resp("h1", "foo", "abc-1234")])
        fake.on("cc clients", [resp("h1")])
        with fake.connect() as mm:
            with pytest.raises(cc.CCTimeout):
                cc.CC(mm).locate_client("foo", grace=5, poll=2)
    assert clock.sleeps == [2, 2, 1]


def test_stream_recv_reports_a_staging_directory_it_could_not_remove(
    tmp_path, monkeypatch, caplog
):
    with FakeMinimega(hosts=["h1"]) as fake:
        files_dir, resp_dir = _stream_recv_common(fake, tmp_path)
        fake.on("cc commands", _write_response(resp_dir, "f", b"data"))
        monkeypatch.setattr(cc.shutil, "rmtree", lambda *_a, **_k: None)
        with fake.connect(namespace="exp") as mm:
            with caplog.at_level("WARNING", logger="minimega.cc"):
                out = cc.CC(mm).stream_recv(
                    "vm", "/f", tmp_path / "out", files_dir=files_dir
                )
    assert out.read_bytes() == b"data"
    assert any("staging directory" in r.message for r in caplog.records)


def test_mounts_on_an_unbound_connection_use_one_namespace(tmp_path):
    src = tmp_path / "f"
    src.write_text("x")
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    with FakeMinimega(hosts=["h1"]) as fake:
        _located(fake)
        fake.ok(re.compile(r"cc mount abc-1234 .*"), re.compile(r"clear cc mount .*"))
        with fake.connect() as mm:
            cc.CC(mm).mount_send("vm", src, "/x", mount_root=mount_root)
    sent = [r for r in fake.requests if r.command != "version"]
    assert sent and all(r.namespace == "minimega" for r in sent)


def test_multi_request_helpers_stay_in_one_namespace_without_one_bound():
    # Each of these sends several requests (filter, command, clear); on a
    # connection without a namespace they all go to minimega's default one,
    # whatever its active namespace becomes in between.
    text = _cc_responses_text("3", _UUID, stdout="ok")
    with FakeMinimega(hosts=["h1"]) as fake:
        _exec_wait_fake(fake, "true", 3, text, vm="vm")
        fake.ok("cc exec-once pkill -- iperf3", "cc exec-once rm -f -- /tmp/x")
        with fake.connect() as mm:
            cc.CC(mm).exec_wait("vm", "true")
            cc.CC(mm).kill_process("os=linux", "iperf3")
            cc.CC(mm).delete_file("os=linux", "/tmp/x")
    sent = [r for r in fake.requests if r.command != "version"]
    assert sent and {r.namespace for r in sent} == {cc.DEFAULT_NAMESPACE}
