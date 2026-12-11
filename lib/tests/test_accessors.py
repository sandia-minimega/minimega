# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
The helper accessors on the client (``mm.vms``, ``mm.hosts``, ``mm.miniccc``)
and the "See also" lines that point the generated methods at them.
"""

import inspect
import re
from typing import Final

import pytest

import minimega
from minimega import _bindings, cc, hosts, testing, vms

ACCESSORS: Final[dict[str, type]] = {
    "vms": vms.VMs,
    "hosts": hosts.Hosts,
    "miniccc": cc.CC,
}


def test_accessors_bind_the_connection():
    with testing.FakeMinimega() as fake, fake.connect() as mm:
        for name, cls in ACCESSORS.items():
            helper = getattr(mm, name)
            assert isinstance(helper, cls)
            assert helper._mm is mm


def test_accessors_follow_namespace_copies():
    with testing.FakeMinimega() as fake, fake.connect() as mm:
        with mm.namespace("exp") as ns:
            assert ns.vms._mm is ns
            assert ns.miniccc._mm._namespace == "exp"


def test_accessors_do_not_shadow_generated_methods():
    generated = {n for n, f in vars(_bindings.minimega).items() if callable(f)}
    assert generated.isdisjoint(ACCESSORS)


def test_accessor_names_differ_from_the_raw_commands():
    # mm.vms.list() next to mm.vm_info(), not mm.vms.vm_info(): no helper
    # method on the VM and host accessors reuses a command's name.
    generated = {n for n, f in vars(_bindings.minimega).items() if callable(f)}
    for cls in (vms.VMs, hosts.Hosts):
        public = {n for n in vars(cls) if not n.startswith("_")}
        assert public.isdisjoint(generated), cls


@pytest.mark.parametrize(
    ("module", "cls"), [(cc, cc.CC), (vms, vms.VMs), (hosts, hosts.Hosts)]
)
def test_helpers_live_only_on_their_class(module, cls):
    # One name, one function: no module-level function shares a method's
    # name, and no public module function takes the connection.
    methods = {n for n in vars(cls) if not n.startswith("_")}
    assert methods
    functions = {
        n
        for n, f in vars(module).items()
        if inspect.isfunction(f) and f.__module__ == module.__name__
    }
    assert methods.isdisjoint(functions), methods & functions
    for name in functions - {n for n in functions if n.startswith("_")}:
        params = list(inspect.signature(getattr(module, name)).parameters)
        assert params[:1] != ["mm"], name


def test_vms_accessor():
    with testing.FakeMinimega(hosts=["h1", "h2"]) as fake:
        rows = testing.vm_info_rows(
            "h1", {"name": "a", "uuid": "u-1"}, {"name": "b", "uuid": "u-2"}
        )
        fake.on("vm info summary", [rows, testing.resp("h2")])
        fake.on("vm info", [rows, testing.resp("h2")])
        with fake.connect() as mm:
            assert [vm.name for vm in mm.vms.list()] == ["a", "b"]
            assert [vm.name for vm in mm.vms.list(summary=True)] == ["a", "b"]
            assert [vm.name for vm in mm.vms.list({"uuid": ("=", "u-2")})] == ["b"]
            found = mm.vms.get("b")
            assert found is not None and found.uuid == "u-2"
            assert mm.vms.get("B") is None
            assert mm.vms.get("a", summary=True).uuid == "u-1"


def test_hosts_accessor():
    host_row = {name: "0" for name in testing.HOST_HEADER}
    host_row.update(cpus="4", cpucommit="2", uptime="1s", load="0 0 0", qemu="")
    with testing.FakeMinimega(hosts=["h1"]) as fake:
        fake.on("host", [testing.table("h1", testing.HOST_HEADER, host_row)])
        fake.on(
            "mesh status",
            [testing.table("h1", testing.MESH_STATUS_HEADER, {"size": "2"})],
        )
        fake.on("history", [testing.resp("h1", response="vm info\n\nhost\n")])
        with fake.connect() as mm:
            assert [h.name for h in mm.hosts.list()] == ["h1"]
            assert mm.hosts.get("h1") is not None
            assert mm.hosts.get("h2") is None
            assert mm.hosts.get("h1").cpu_commit_ratio == 0.5
            assert mm.hosts.mesh_size() == 2
            assert mm.hosts.command_history() == {"h1": ["vm info", "host"]}


def test_miniccc_accessor_is_bound_to_the_connection(monkeypatch):
    seen = []

    def fake_exec_wait(self, vm, cmd, **kwargs):
        seen.append((self._mm, vm, cmd, kwargs))
        return cc.ExecResult(id="1", cmd=cmd, exitcode=0, stdout="h", stderr="")

    monkeypatch.setattr(cc.CC, "exec_wait", fake_exec_wait)
    with testing.FakeMinimega() as fake, fake.connect() as mm:
        assert mm.miniccc.exec_wait("router", "hostname", once=False).stdout == "h"
    ((got_mm, vm, cmd, kwargs),) = seen
    assert (got_mm, vm, cmd, kwargs) == (mm, "router", "hostname", {"once": False})


def test_miniccc_filtered_vm_is_a_context_manager():
    with testing.FakeMinimega() as fake:
        fake.on(
            "vm info summary",
            [testing.vm_info_rows("h1", {"name": "a", "uuid": "u-1"})],
        )
        fake.on(
            "cc clients",
            [testing.cc_clients_rows("h1", {"uuid": "u-1"})],
        )
        fake.ok("cc filter uuid=u-1", "clear cc filter")
        with fake.connect() as mm, mm.miniccc.filtered_vm("a") as (uuid, host):
            assert (uuid, host) == ("u-1", "h1")
        assert fake.commands[-1] == "clear cc filter"


_SEE_ALSO: Final[re.Pattern[str]] = re.compile(r"mm\.(?:(vms|hosts|miniccc)\.)?(\w+)\(")


def test_see_also_lines_name_real_helpers():
    pointed = {}
    for name, method in vars(minimega.minimega).items():
        doc = getattr(method, "__doc__", None) or ""
        if "See also:" in doc:
            line = doc.split("See also:", 1)[1].splitlines()[0]
            pointed[name] = _SEE_ALSO.findall(line)
    # At least the overlapping commands carry the pointer.
    assert {"vm_info", "host", "cc_exec", "cc_clients", "args"} <= set(pointed)
    for name, targets in pointed.items():
        assert targets, name
        for accessor, helper in targets:
            # mm.<accessor>.<helper>(), or the connection's own mm.<helper>()
            owner = ACCESSORS[accessor] if accessor else minimega.minimega
            assert callable(getattr(owner, helper, None)), (name, helper)
