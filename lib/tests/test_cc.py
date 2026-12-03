# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
Tests for minimega.cc — ported from:

  sceptre-phenix-apps: src/python/phenix_apps/common/tests/test_utils.py
  sceptre-phenix-apps: src/python/phenix_apps/common/tests/test_utils_cc_filter.py
  sceptre-phenix-apps: src/python/phenix_apps/common/tests/test_utils_cc_output.py
  sceptre-phenix-apps: src/python/phenix_apps/common/tests/test_command_helpers.py

Revision of originals: 2117be4

Name mapping (phenix → minimega.cc):
  mm_cc_client_seen     → cc.client_seen
  mm_cc_client_locate   → cc.locate_client
  mm_cc_filter          → cc.cc_filter
  mm_cc_filter_vm       → cc.filter_vm / cc.filtered_vm
  mm_wait_for_cmd       → cc.wait_for_command
  mm_wait_for_prefix    → cc.wait_for_prefix
  mm_cc_exitcode_wait   → cc.wait_for_exitcode
  mm_exec_wait          → cc.exec_wait (returns ExecResult dataclass)
  mm_cc_send_wait       → cc.send_wait
  mm_get_cc_responses   → cc.responses (returns CCResult list)
  _cc_response_files    → cc.response_files
  mm_get_cc_path        → cc.responses_dir
  mm_recv(stream)       → cc.stream_recv
  mm_kill_process       → cc.kill_process
  mm_delete_file        → cc.delete_file
  _validate_mm_token    → cc.validate_token (raises ValueError, not AppError)
  _validate_mm_filter   → cc.validate_filter (raises ValueError, not AppError)
  mm_command_ids        → minimega.responses.command_ids
  mm_command_id_for_host→ minimega.responses.command_id_for_host
  mm_cc_all_hosts       → minimega.client.errors_as_rows / call_all_hosts
  _WaitLog              → minimega.util.WaitLog

Dropped (deprecated):
  mm_command_id, mm_last_command, mm_cc_client_active
"""

import errno
import json
import re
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
    saw created, the filter in effect when the listing is read.
    """

    def __init__(self, *args, **kwargs):
        super().__init__(*args, **kwargs)
        self.cc_filter = ""
        self.recorded_filters = {}

    def _handle(self, raw):
        command = raw.split(" ", 2)[2] if raw.startswith("namespace ") else raw
        if command.startswith("cc filter "):
            self.cc_filter = command.removeprefix("cc filter ")
        elif command == "clear cc filter":
            self.cc_filter = ""
        out = super()._handle(raw)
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
                            key = (r["Host"], str(r["Data"]))
                            self.recorded_filters[key] = self.cc_filter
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
                                r.get("Host"),
                                row[id_col] if id_col is not None else None,
                            )
                            row[i] = self.recorded_filters.get(key, self.cc_filter)
            lines.append((json.dumps(msg) + "\n").encode())
        return lines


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
    return Path(cmd.split(" ", 3)[3])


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

    fake.on(re.compile(r"cc mount vm .*"), on_mount)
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
        assert cc.locate_client(mm, search_name, **kwargs) == ("abc-1234", "h1")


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
            cc.locate_client(mm, vm_name, grace=0.0)


def test_locate_client_unknown_vm_raises_after_grace(clock):
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("vm info summary", [_vm_resp("h1", "foo", "abc-1234")])
        mm = fake.connect()
        with pytest.raises(cc.CCError, match="does not exist"):
            cc.locate_client(mm, "nope", grace=30.0, poll=1.0)
        assert clock.now >= 30.0 and len(fake.calls("vm info summary")) > 1


def test_locate_client_polls_until_visible(clock):
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("vm info summary", [_vm_resp("h1", "foo", "abc-1234")])
        c2 = [_client_resp("h1", "zzz-9999", "other")]
        c3 = [_client_resp("h1", "abc-1234", "foo")]
        fake.on("cc clients", [resp("h1")], c2, c3)
        mm = fake.connect()
        cc.locate_client(mm, "foo", grace=60.0)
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
        assert cc.locate_client(mm, "foo", grace=0.0) == ("abc-1234", "h2")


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

        def first():
            with mm.cc_filtered("uuid=a"):
                inside.set()
                release.wait(5)
                mm.cc_exec_once("a")

        def second():
            with mm.namespace("exp") as ns, ns.cc_filtered("uuid=b"):
                ns.cc_exec_once("b")

        t1 = threading.Thread(target=first)
        t1.start()
        inside.wait(5)
        t2 = threading.Thread(target=second)
        t2.start()
        t2.join(0.2)
        assert t2.is_alive(), "the second block ran while the first held the filter"
        release.set()
        t1.join(5)
        t2.join(5)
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
        cc.kill_process(mm, "uuid=abc", "iperf3")
        cc.delete_file(mm, "uuid=abc", "/tmp/out.json")
        with pytest.raises(ValueError, match="unknown os_type"):
            cc.kill_process(mm, "uuid=abc", "iperf3", os_type="beos")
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
        row = cc.wait_for_exitcode(mm, "1", "foo", grace=60.0)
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
            cc.wait_for_exitcode(mm, cmd, "foo", grace=0.0)


def test_wait_for_exitcode_ignores_sibling_host(clock):
    with FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on("cc exitcode 20 foo", [resp("h1", response="0")])
        mm = fake.connect()
        with pytest.raises(cc.CCTimeout, match="timed out"):
            cc.wait_for_exitcode(mm, "20", "foo", grace=5.0, host="h2")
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
        cc.wait_for_command(mm, id_, **kw)


def test_wait_for_command_default_is_unbounded(clock):
    reply = _cmd_reply_after(400)
    with FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on("cc commands", reply)
        mm = fake.connect()
        cc.wait_for_command(mm, "7")
    assert clock.now == 400.0 and reply.state["calls"] == 401


def test_wait_for_command_live_client_waits_past_grace(clock):
    reply = _cmd_reply_after(400)
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc commands", reply)
        fake.on("cc clients", [_client_resp("h1", "abc-1234", "foo")])
        mm = fake.connect()
        cc.wait_for_command(mm, "7", client="abc-1234")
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
        with pytest.raises(cc.CCError, match=r"client abc-1234.*cc command 7"):
            cc.wait_for_command(mm, "7", client="abc-1234", client_grace=50.0)


def test_wait_for_command_tolerates_missed_liveness_poll(clock):
    reply = _cmd_reply_after(25)
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc commands", reply)
        fake.on("cc clients", [resp("h1")], [_client_resp("h1", "abc-1234", "foo")])
        mm = fake.connect()
        cc.wait_for_command(mm, "7", client="abc-1234", client_grace=15.0)
    assert len(fake.calls("cc clients")) >= 2


def test_wait_for_command_timeout_enforces_deadline(clock):
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc commands", _CMD_UNANSWERED)
        mm = fake.connect()
        with pytest.raises(cc.CCTimeout, match=r"timed out after .*timeout=100"):
            cc.wait_for_command(mm, "7", timeout=100.0)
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
            cc.wait_for_command(mm, id_, host="h2", appear_grace=30.0, **kw)
    assert clock.now >= 30.0


def test_wait_for_command_appearance_bounded_response_not(clock):
    ans = [cc_commands_rows("h1", {"id": "7", "responses": "1"})]
    unans = [cc_commands_rows("h1", {"id": "7", "responses": "0"})]
    reply = _cmd_reply_after(400, answered=ans, unanswered=unans)
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc commands", reply)
        mm = fake.connect()
        cc.wait_for_command(mm, "7", host="h1", appear_grace=30.0)
    assert clock.now == 400.0


def test_wait_reads_legacy_cc_header():
    kw = {"id": "20", "responses": "1", "sent": "[exp/ours.sh]"}
    row_cmd = cc_commands_rows("h2", kw, header=_CMD_HEADER_LEGACY)
    kw2 = {"id": "3", "prefix": "testing", "responses": "2"}
    row_pfx = cc_commands_rows("h1", kw2, header=_CMD_HEADER_LEGACY)
    with FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on("cc commands", [row_cmd, row_pfx])
        mm = fake.connect()
        cc.wait_for_command(
            mm,
            "20",
            host="h2",
            match_column="sent",
            match_value="[exp/ours.sh]",
            appear_grace=30.0,
        )
        cc.wait_for_prefix(mm, "testing", 2)


def test_wait_for_prefix_is_bounded_by_default(clock):
    row = cc_commands_rows("h1", {"id": "9", "prefix": "testing", "responses": "0"})
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc commands", [row])
        mm = fake.connect()
        with pytest.raises(cc.CCTimeout, match=r"timed out after .*timeout=300"):
            cc.wait_for_prefix(mm, "testing", 1)
    assert clock.now >= cc.SEND_GRACE == 300.0


def test_wait_for_prefix_sums_across_hosts():
    rows = [
        cc_commands_rows("h1", {"id": "9", "prefix": "testing", "responses": "2"}),
        cc_commands_rows("h2", {"id": "8", "prefix": "testing", "responses": "3"}),
    ]
    with FakeMinimega(hosts=["h1", "h2"]) as fake:
        fake.on("cc commands", rows)
        mm = fake.connect()
        cc.wait_for_prefix(mm, "testing", 5)  # 2+3=5


def test_wait_for_prefix_ignores_other_prefixes(clock):
    row = cc_commands_rows("h1", {"id": "9", "prefix": "other", "responses": "9"})
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc commands", [row])
        mm = fake.connect()
        with pytest.raises(cc.CCTimeout, match="timed out"):
            cc.wait_for_prefix(mm, "testing", 1, timeout=5.0)
    assert clock.now >= 5.0


def test_responses_one_result_per_client():
    text = _cc_responses_text(stderr="warn: x", stdout="tcp 0.0.0.0:22 sshd/1")
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc responses netstat_linux", [resp("h1", response=text)])
        fake.on(f"cc exitcode 3 {_UUID}", [resp("h1", response="0")])
        fake.on("cc clients", [_client_resp("h1", _UUID)])
        mm = fake.connect()
        (result,) = cc.read_responses(mm, "netstat_linux")
    assert (result.id, result.uuid, result.exitcode) == ("3", _UUID, 0)
    assert (result.stderr, result.stdout) == ("warn: x", "tcp 0.0.0.0:22 sshd/1")


def test_exec_wait_separates_stdout_and_stderr():
    text = _cc_responses_text("3", _UUID, stderr="warn: x", stdout="/usr/bin/ls")
    with FakeMinimega(hosts=["h1"]) as fake:
        _exec_wait_fake(fake, "which ls", 3, text)
        mm = fake.connect()
        result = cc.exec_wait(mm, "foo", "which ls")
    assert (result.stderr, result.stdout) == ("warn: x", "/usr/bin/ls")
    assert (result.exitcode, result.cmd) == (0, "which ls")


def test_exec_wait_missing_output_is_empty():
    with FakeMinimega(hosts=["h1"]) as fake:
        _exec_wait_fake(fake, "true", 7, "", vm="vm1")
        mm = fake.connect()
        result = cc.exec_wait(mm, "vm1", "true")
    assert (result.stdout, result.stderr) == ("", "")


def test_responses_dir(tmp_path):
    with FakeMinimega() as fake:
        with fake.connect() as mm_no_ns:
            with pytest.raises(ValueError, match="namespace"):
                cc.responses_dir(mm_no_ns, tmp_path)
        with fake.connect(namespace="exp") as mm:
            assert cc.responses_dir(mm, tmp_path) is None
            rdir = tmp_path / "exp" / "miniccc_responses"
            rdir.mkdir(parents=True)
            assert cc.responses_dir(mm, tmp_path) == rdir
        rdir2 = Path(fake.files_dir) / "exp" / "miniccc_responses"
        rdir2.mkdir(parents=True)
        with fake.connect(namespace="exp") as mm2:
            assert str(cc.responses_dir(mm2)) == str(rdir2)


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
        fake.on(f"cc recv {quoted}", [resp("other"), resp("node", data=7)])
        fake.ok("clear cc filter")

        def write_and_reply(cmd, m):
            response_file.parent.mkdir(parents=True, exist_ok=True)
            response_file.write_bytes(payload)
            row = cc_commands_rows("node", {"id": "7", "responses": "1"})
            return [resp("other"), row]

        fake.on("cc commands", write_and_reply)
        mm = fake.connect(namespace="exp")
        result = cc.stream_recv(mm, "vm", src, dst_dir, files_dir=files_dir, grace=5.0)
    assert (result, result.read_bytes()) == (dst_dir / 'file "name".log', payload)
    assert not response_file.exists()
    cmds = fake.commands[1:]
    assert f"cc recv {quoted}" in cmds
    assert "cc filter uuid=abc-1234" in cmds and "clear cc filter" in cmds
    assert not any(c.startswith("cc mount") for c in cmds)


def test_stream_recv_removes_response_directory(tmp_path):
    # one file per receive; cc commands is read more than once per receive
    received_files = iter([b"first", b"first", b"second", b"second"])
    dst = tmp_path / "result"
    with FakeMinimega(hosts=["h1"]) as fake:
        files_dir, resp_dir = _stream_recv_common(fake, tmp_path)
        cb = _write_response(resp_dir, "file", lambda: next(received_files))
        fake.on("cc commands", cb)
        mm = fake.connect(namespace="exp")
        cc.stream_recv(mm, "vm", "/file", dst, files_dir=files_dir)
        assert not (resp_dir / "7" / "abc-1234").exists()
        cc.stream_recv(mm, "vm", "/file", dst, files_dir=files_dir)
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
            cc.stream_recv(mm, "vm", "/large.log", dst, files_dir=files_dir)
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
        cc.stream_recv(mm, "vm", "/data.log", dst, files_dir=files_dir)
    assert dst.read_bytes() == b"complete" and not received_path[0].exists()


def test_stream_recv_rejects_stale_responses(tmp_path):
    dst = tmp_path / "result"
    dst.write_bytes(b"existing")
    with FakeMinimega(hosts=["h1"]) as fake:
        files_dir, resp_dir = _stream_recv_common(fake, tmp_path)
        stale = resp_dir / "7" / "abc-1234" / "file"
        stale.parent.mkdir(parents=True, exist_ok=True)
        stale.write_bytes(b"stale")
        mm = fake.connect(namespace="exp")
        with pytest.raises(ValueError, match="stale responses"):
            cc.stream_recv(mm, "vm", "/file", dst, files_dir=files_dir)
    assert "cc commands" not in fake.commands and dst.read_bytes() == b"existing"


@pytest.mark.parametrize(
    "src", ["relative", "/", "/one/../file", "/a*.txt", ["/one", "/two"]]
)
def test_stream_recv_rejects_ambiguous_sources(src, tmp_path):
    with FakeMinimega() as fake:
        mm = fake.connect(namespace="exp")
        with pytest.raises(ValueError, match="one absolute file path"):
            cc.stream_recv(mm, "vm", src, tmp_path / "result", files_dir=tmp_path)
    assert fake.commands == ["version"]


def test_regression_exec_wait_clears_filter():
    """
    Regression: filter must be cleared before wait calls, not left set after exec-once.
    """
    text = _cc_responses_text("3", _UUID, stdout="ok")
    with FakeMinimega(hosts=["h1"]) as fake:
        _exec_wait_fake(fake, "cmd", 3, text, vm="vm")
        mm = fake.connect()
        cc.exec_wait(mm, "vm", "cmd")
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
                cc.exec_wait(mm, "vm", "cmd")
    # the filter is still cleared
    assert "clear cc filter" in fake.commands


def test_regression_send_wait_clears_filter(loc_h1):
    """
    Regression: filter must be cleared before wait_for_command, not left set after cc
    send.
    """
    fake, mm = loc_h1
    fake.ok(re.compile(r"cc filter .*"), "clear cc filter")
    fake.on("cc send myfile.sh", [resp("h1", data=5)])
    row = cc_commands_rows(
        "h1", {"id": "5", "responses": "1", "sent": "[exp/myfile.sh]"}
    )
    fake.on("cc commands", [row])
    cc.send_wait(mm, "vm", "myfile.sh", "exp")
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
    cc.mount_send(mm, "vm", src, "/opt/app/payload.txt", mount_root=mount_root)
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
    cc.mount_send(mm, "vm", src, "/dst", mount_root=mount_root)
    assert "dst/sub/a.txt" in seen["files"]


def test_mount_send_rejects_a_missing_source_before_contacting_minimega(tmp_path):
    with FakeMinimega() as fake:
        with fake.connect() as mm:
            with pytest.raises(ValueError, match="not found locally"):
                cc.mount_send(mm, "vm", tmp_path / "nope", "/x", mount_root=tmp_path)
    assert fake.commands == ["version"]


def test_mount_send_rejects_a_destination_that_escapes_the_mount(tmp_path, loc_h1):
    src = tmp_path / "f"
    src.write_text("x")
    fake, mm = loc_h1
    with pytest.raises(ValueError, match="escapes base directory"):
        cc.mount_send(mm, "vm", src, "../../etc/passwd", mount_root=tmp_path)
    assert not any(c.startswith("cc mount") for c in fake.commands)


def test_mount_send_clears_the_mount_when_copying_fails(tmp_path, loc_h1):
    src = tmp_path / "f"
    src.write_text("x")
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    fake, mm = loc_h1
    fake.on(re.compile(r"cc mount vm .*"), RuntimeError("mount failed"))
    fake.ok(re.compile(r"clear cc mount .*"))
    with pytest.raises(minimega.Error, match="mount failed"):
        cc.mount_send(mm, "vm", src, "/x", mount_root=mount_root)
    # The VM may be mounted by someone else, so nothing is cleared by VM;
    # only this call's own path, in case minimega mounted it anyway.
    (mounted,) = [c.split()[-1] for c in fake.calls(re.compile(r"cc mount vm .*"))]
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
        mounts.add(cmd.split()[-1])
        return [resp("h1")]

    def on_clear(cmd, _m):
        mounts.discard(cmd.split()[-1])
        return [resp("h1")]

    with FakeMinimega(hosts=["h1"]) as fake:
        _located(fake)
        fake.on(re.compile(r"cc mount vm .*"), on_mount)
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
                cc.mount_send(mm, "vm", src, "/x", mount_root=mount_root)
    (mounted,) = [c.split()[-1] for c in fake.calls(re.compile(r"cc mount vm .*"))]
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
        fake.on(re.compile(r"cc mount vm .*"), RuntimeError("mount failed"))
        fake.on(re.compile(r"clear cc mount .*"), RuntimeError("clear failed"))
        with fake.connect() as mm:
            with caplog.at_level("ERROR", logger="minimega.cc"):
                with pytest.raises(minimega.Error, match="mount failed") as info:
                    cc.mount_send(mm, "vm", src, "/x", mount_root=mount_root)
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
    fake.ok(re.compile(r"cc mount vm .*"), re.compile(r"clear cc mount .*"))
    monkeypatch.setattr(cc.shutil, "copyfile", Mock(side_effect=OSError("full")))
    with pytest.raises(OSError, match="full"):
        cc.mount_send(mm, "vm", src, "/x", mount_root=mount_root)
    (mounted,) = [c.split()[-1] for c in fake.calls(re.compile(r"cc mount vm .*"))]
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
    fake.ok(re.compile(r"cc mount vm .*"), re.compile(r"clear cc mount .*"))
    monkeypatch.setattr(cc.os.path, "ismount", lambda _p: True)
    with pytest.raises(cc.CCError, match="still mounted"):
        cc.mount_send(mm, "vm", src, "/x", mount_root=mount_root)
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

    fake.on(re.compile(r"cc mount vm .*"), on_mount)
    fake.ok(re.compile(r"clear cc mount .*"))
    cc.mount_recv(
        mm, "vm", ["/var/log/syslog", "/etc/conf.d"], str(dst), mount_root=mount_root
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
            if len(self.sleeps) == 2:
                (state["dir"] / "f.txt").write_text("late")

    with (
        FakeMinimega(hosts=["h1"]) as fake,
        testing.fake_time(AppearingClock()) as clock,
    ):
        _located(fake)

        def mount_cb(cmd, _m):
            return state.update(dir=_mount_dir(cmd)) or [resp("h1")]

        fake.on(re.compile(r"cc mount vm .*"), mount_cb)
        fake.ok(re.compile(r"clear cc mount .*"))
        with fake.connect() as mm:
            cc.mount_recv(mm, "vm", "/f.txt", str(dst), mount_root=mount_root)
    assert dst.read_text() == "late" and clock.sleeps[:2] == [0.5, 0.5]


def test_mount_recv_gives_up_when_the_source_never_appears(tmp_path, clock, loc_h1):
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    fake, mm = loc_h1
    fake.ok(re.compile(r"cc mount vm .*"), re.compile(r"clear cc mount .*"))
    with pytest.raises(ValueError, match="not found in VM vm"):
        cc.mount_recv(
            mm,
            "vm",
            "/missing",
            str(tmp_path / "out"),
            mount_root=mount_root,
            appear_tries=3,
        )
    assert clock.sleeps == [0.5, 0.5, 1.0]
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
        shutil.rmtree(Path(cmd.split(" ", 3)[3]) / "etc")
        return [resp("h1")]

    fake.on(re.compile(r"cc mount vm .*"), on_mount)
    fake.on(re.compile(r"clear cc mount .*"), on_clear)
    with pytest.raises(ValueError, match="escapes"):
        cc.mount_recv(
            mm, "vm", "/etc/shadow", str(tmp_path / "out"), mount_root=mount_root
        )
    assert not (tmp_path / "out").exists()
    assert fake.commands[-1].startswith(f"clear cc mount {mount_root}")


@pytest.mark.parametrize("dst", ["relative/out", "/a//b", "/a/./b", "/a/../b"])
def test_mount_recv_rejects_unnormalized_destinations(tmp_path, dst):
    with FakeMinimega() as fake:
        with fake.connect() as mm:
            with pytest.raises(ValueError, match="invalid host destination"):
                cc.mount_recv(mm, "vm", "/f", dst, mount_root=tmp_path)
    assert fake.commands == ["version"]


def test_filter_vm_leaves_the_filter_set(loc_h1):
    fake, mm = loc_h1
    fake.ok("cc filter uuid=abc-1234")
    assert (
        cc.filter_vm(mm, "vm") == ("abc-1234", "h1")
        and fake.commands[-1] == "cc filter uuid=abc-1234"
    )


def test_filtered_vm_clears_the_filter(loc_h1):
    fake, mm = loc_h1
    fake.ok("cc filter uuid=abc-1234", "clear cc filter")
    with cc.filtered_vm(mm, "vm") as (uuid, host):
        assert (uuid, host) == ("abc-1234", "h1")
    assert fake.commands[-2:] == ["cc filter uuid=abc-1234", "clear cc filter"]


def test_kill_process_on_windows_uses_taskkill():
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.ok("cc filter os=windows", "cc exec-once taskkill -f -im iperf3.exe")
        fake.ok("clear cc filter")
        with fake.connect() as mm:
            cc.kill_process(mm, "os=windows", "iperf3.exe", os_type="windows")
    assert "cc exec-once taskkill -f -im iperf3.exe" in fake.commands


def test_delete_file_rejects_unknown_os_without_touching_the_filter():
    with FakeMinimega() as fake:
        with fake.connect() as mm:
            with pytest.raises(ValueError, match="unknown os_type"):
                cc.delete_file(mm, "uuid=a", "/tmp/x", os_type="beos")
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
            cc.delete_file(mm, "uuid=a", path, glob=True)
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
                cc.delete_file(mm, "uuid=a", f"/tmp/a{char}b", os_type="windows")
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
            cc.delete_file(mm, "uuid=a", path)
    (cmd,) = fake.calls(re.compile(r"cc exec-once .*"))
    assert cmd == f"cc exec-once {sent}"


def test_kill_process_sends_the_name_as_one_argument():
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.ok("cc filter uuid=a", "clear cc filter", re.compile(r"cc exec-once .*"))
        with fake.connect() as mm:
            cc.kill_process(mm, "uuid=a", "a #b")
            with pytest.raises(ValueError, match="process name"):
                cc.kill_process(mm, "uuid=a", "")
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
            cc.delete_file(mm, "uuid=a", path, os_type="windows", glob=glob)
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
                (result,) = cc.read_responses(mm, "x")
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
                result = cc.exec_wait(mm, "vm", "true")
    assert (result.exitcode, result.stdout) == (2, "")
    assert any(log_msg in r.message for r in caplog.records)


def test_exec_wait_runs_repeating_commands_with_cc_exec():
    text = _cc_responses_text("3", _UUID, stdout="ok")
    with FakeMinimega(hosts=["h1"]) as fake:
        _exec_wait_fake(fake, "true", 3, text, vm="vm", exitcode="2")
        fake.on("cc exec true", [resp("h1", data=3)])
        with fake.connect() as mm:
            result = cc.exec_wait(mm, "vm", "true", once=False)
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
                cc.stream_recv(mm, "vm", "/f", dst, files_dir=tmp_path)


def _stream_fake(fake, resp_dir, payload=b"data"):
    _located(fake)
    fake.ok("cc filter uuid=abc-1234", "clear cc filter")
    fake.on('cc recv "/f.bin"', [resp("h1", data=7)])
    fake.on("cc commands", _write_response(resp_dir, "f.bin", payload))


def test_stream_recv_defaults_to_minimegas_filepath(tmp_path):
    with FakeMinimega(hosts=["h1"]) as fake:
        _stream_fake(fake, Path(fake.files_dir) / "exp" / "miniccc_responses")
        with fake.connect(namespace="exp") as mm:
            out = cc.stream_recv(mm, "vm", "/f.bin", str(tmp_path / "f"))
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
                cc.stream_recv(
                    mm, "vm", "/f.bin", str(tmp_path / "f"), files_dir=files_dir
                )


def test_send_wait_matches_the_sent_column(loc_h1):
    fake, mm = loc_h1
    fake.ok("cc filter uuid=abc-1234", "clear cc filter")
    fake.on("cc send exp/tool.sh", [resp("h1", data=4)])
    row = cc_commands_rows("h1", {"id": "4", "responses": "1", "sent": "[exp/tool.sh]"})
    fake.on("cc commands", [row])
    cc.send_wait(mm, "vm", "exp/tool.sh", "exp")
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
def test_send_wait_keeps_source_directories_in_the_sent_column(loc_h1, src, sent):
    fake, mm = loc_h1
    fake.ok("cc filter uuid=abc-1234", "clear cc filter")
    fake.on(f"cc send {src}", [resp("h1", data=4)])
    fake.on(
        "cc commands",
        [cc_commands_rows("h1", {"id": "4", "responses": "1", "sent": sent})],
    )
    cc.send_wait(mm, "vm", src, "exp", grace=5)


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
                results = cc.read_responses(mm, "3")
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
            assert cc.read_responses(mm, cmd) == []
    assert "cc clients" not in fake.commands


# Ported from phenix-apps test_mm_cc_client_seen_* (2117be4).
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
            assert cc.client_seen(mm, uuid) == expected


def test_response_files_splits_on_header_lines_only():
    # Ported from test_cc_response_files_*: contents may contain "/" and ":".
    other = "11111111-2222-3333-4444-555555555555"
    text = _cc_responses_text("3", stderr="warn: x", stdout="a/b") + _cc_responses_text(
        "12", other, stdout="c: d"
    )
    assert cc.response_files(text) == {
        ("3", _UUID): {"stderr": "warn: x", "stdout": "a/b"},
        ("12", other): {"stdout": "c: d"},
    }


def test_wait_for_exitcode_without_a_host_warns(caplog):
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc exitcode 3 abc", [resp("h1", response="0")])
        with fake.connect() as mm, caplog.at_level("WARNING", logger="minimega.cc"):
            assert cc.wait_for_exitcode(mm, "3", "abc")["Response"] == "0"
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
            listed = {c.id: c.filter for c in cc.commands(mm)}
    # 3 was never created through the fake: the filter in effect now.
    assert listed == {"1": "uuid=a", "2": "uuid=b", "3": ""}


def test_exec_wait_reads_structured_output_without_header_confusion():
    # stdout that contains a line shaped like a response header
    stdout = f"before\n4/{_UUID}/stderr:\nafter"
    data = [{"ID": 3, "UUID": _UUID, "Stdout": stdout + "\n", "Stderr": "warn"}]
    text = _cc_responses_text("3", _UUID, stdout=stdout, stderr="warn")
    with FakeMinimega(hosts=["h1"]) as fake:
        _exec_wait_fake(fake, "cat x", 3, text)
        fake.on("cc responses 3", [resp("h1", response=text, data=data)])
        with fake.connect() as mm:
            result = cc.exec_wait(mm, "foo", "cat x")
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
            result = cc.exec_wait(mm, "foo", "hostname")
    assert result.stdout == "right"


def test_read_responses_uses_structured_data():
    data = [{"ID": 3, "UUID": _UUID, "Stdout": "out\n", "Stderr": ""}]
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc responses x", [resp("h1", response="ignored", data=data)])
        fake.on(f"cc exitcode 3 {_UUID}", [resp("h1", response="0")])
        fake.on("cc clients", [_client_resp("h1", _UUID)])
        with fake.connect() as mm:
            (result,) = cc.read_responses(mm, "x")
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
                cc.wait_for_command(mm, "5", host="h1", appear_grace=30)
    assert 30 <= clock.now <= 40


def test_wait_for_command_tolerates_a_briefly_missing_command(clock):
    seen = cc_commands_rows("h1", {"id": "5", "responses": "0"})
    gone = cc_commands_rows("h1")
    done = cc_commands_rows("h1", {"id": "5", "responses": "1"})
    replies = iter([[seen], [gone], [gone], [seen], [gone], [done]])
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc commands", lambda _c, _m: next(replies))
        with fake.connect() as mm:
            cc.wait_for_command(mm, "5", host="h1", appear_grace=1.5, poll=1)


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
    cc.send_wait(mm, "vm", "shared/tool.sh", "exp", grace=5)


def test_a_failed_mount_clear_is_retried_on_a_new_connection(tmp_path, monkeypatch):
    # The mount succeeded; the connection then times out while clearing it.
    src = tmp_path / "f"
    src.write_text("x")
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    mounts = set()

    def on_mount(cmd, _m):
        mounts.add(cmd.split()[-1])
        return [resp("h1")]

    def on_clear(cmd, _m):
        path = cmd.split()[-1]
        mounts.discard(path)
        # unmounting takes the guest's files out of the directory
        for child in Path(path).iterdir():
            child.unlink()
        return [resp("h1")]

    with FakeMinimega(hosts=["h1"]) as fake:
        _located(fake)
        fake.on(re.compile(r"cc mount vm .*"), on_mount)
        fake.on(re.compile(r"clear cc mount .*"), on_clear)
        with fake.connect(timeout=5) as mm:
            real_run = mm._run

            def run(*args):
                if args[:3] == ("clear", "cc", "mount"):
                    mm.close()  # what _get_response does on a timeout
                    raise TimeoutError("timed out")
                return real_run(*args)

            monkeypatch.setattr(mm, "_run", run)
            cc.mount_send(mm, "vm", src, "/x", mount_root=mount_root)
    assert mounts == set()
    assert len(fake.calls(re.compile(r"clear cc mount .*"))) == 1
    assert list(mount_root.iterdir()) == []


def test_a_mount_clear_that_fails_everywhere_is_reported(tmp_path, loc_h1):
    src = tmp_path / "f"
    src.write_text("x")
    mount_root = tmp_path / "mounts"
    mount_root.mkdir()
    fake, mm = loc_h1
    fake.ok(re.compile(r"cc mount vm .*"))
    fake.on(re.compile(r"clear cc mount .*"), RuntimeError("no such mount"))
    with pytest.raises(cc.CCError, match=r"clear cc mount .*mounts"):
        cc.mount_send(mm, "vm", src, "/x", mount_root=mount_root)
    # tried on this connection and on a new one
    assert len(fake.calls(re.compile(r"clear cc mount .*"))) == 2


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

    fake.on(re.compile(r"cc mount vm .*"), on_mount)
    fake.ok(re.compile(r"clear cc mount .*"))
    with pytest.raises(ValueError, match="is a link"):
        cc.mount_recv(mm, "vm", ["/d1", "/d2"], str(dst), mount_root=mount_root)
    assert (dst / "x").is_symlink()
    assert list(outside.iterdir()) == []


def test_stream_recv_rejects_a_destination_in_its_response_directory(tmp_path):
    with FakeMinimega(hosts=["h1"]) as fake:
        files_dir, resp_dir = _stream_recv_common(fake, tmp_path)
        fake.on("cc commands", _write_response(resp_dir, "file", b"data"))
        mm = fake.connect(namespace="exp")
        dst = resp_dir / "7" / "abc-1234" / "kept"
        with pytest.raises(ValueError, match="inside the response directory"):
            cc.stream_recv(mm, "vm", "/file", dst, files_dir=files_dir)


def test_kill_process_puts_a_leading_hyphen_pattern_after_double_dash():
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.ok("cc filter uuid=a", "clear cc filter", re.compile(r"cc exec-once .*"))
        with fake.connect() as mm:
            cc.kill_process(mm, "uuid=a", "-x")
    assert fake.calls(re.compile(r"cc exec-once .*")) == ["cc exec-once pkill -- -x"]


def test_send_wait_sends_a_path_with_spaces_as_one_operand(loc_h1):
    fake, mm = loc_h1
    fake.ok("cc filter uuid=abc-1234", "clear cc filter")
    fake.on('cc send "exp/my tool.sh"', [resp("h1", data=4)])
    row = cc_commands_rows(
        "h1", {"id": "4", "responses": "1", "sent": "[exp/my tool.sh]"}
    )
    fake.on("cc commands", [row])
    cc.send_wait(mm, "vm", "exp/my tool.sh", "exp", grace=5)
    assert 'cc send "exp/my tool.sh"' in fake.commands


def test_a_mount_root_with_spaces_is_one_argument_to_mount_and_clear(tmp_path, loc_h1):
    src = tmp_path / "f"
    src.write_text("x")
    mount_root = tmp_path / "my mounts"
    mount_root.mkdir()
    fake, mm = loc_h1
    fake.ok(re.compile(r"cc mount vm .*"), re.compile(r"clear cc mount .*"))
    cc.mount_send(mm, "vm", src, "/x", mount_root=mount_root)
    (mount,) = fake.calls(re.compile(r"cc mount vm .*"))
    (clear,) = fake.calls(re.compile(r"clear cc mount .*"))
    assert re.fullmatch(rf'cc mount vm "{re.escape(str(mount_root))}/[^"]+"', mount)
    assert clear == "clear " + mount.replace(" vm ", " ", 1)


def test_waits_never_sleep_past_their_timeout(clock):
    # poll=4 with timeout=10: the last sleep is cut to 2, so the wait ends at
    # exactly 10s instead of 12s.
    rows = [cc_commands_rows("h1", {"id": "5", "responses": "0", "prefix": "p"})]
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc commands", rows)
        with fake.connect() as mm:
            with pytest.raises(cc.CCTimeout):
                cc.wait_for_command(mm, "5", host="h1", timeout=10, poll=4)
            assert clock.sleeps == [4, 4, 2]
            clock.sleeps.clear()
            start = clock.now
            with pytest.raises(cc.CCTimeout):
                cc.wait_for_prefix(mm, "p", 1, timeout=10, poll=4)
            assert clock.sleeps == [4, 4, 2] and clock.now - start == 10


def test_an_unbounded_wait_keeps_its_full_poll(clock):
    seen = cc_commands_rows("h1", {"id": "5", "responses": "0"})
    done = cc_commands_rows("h1", {"id": "5", "responses": "1"})
    replies = iter([[seen], [seen], [done]])
    with FakeMinimega(hosts=["h1"]) as fake:
        fake.on("cc commands", lambda _c, _m: next(replies))
        with fake.connect() as mm:
            cc.wait_for_command(mm, "5", host="h1", poll=4)
    assert clock.sleeps == [4, 4]
