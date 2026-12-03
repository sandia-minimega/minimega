# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.
"""
The package split must not change what ``import minimega`` provides: every
public name the generated bindings define is re-exported, as the same object,
and the client's constructor and connect() keep their positional parameters.
The generated methods themselves come straight from minimega's command
definitions, so they are whatever the minimega being built defines.
"""

import inspect
import subprocess
import sys
from pathlib import Path
from typing import Final

import pytest

import minimega
from minimega import _bindings

LIB: Final[Path] = Path(__file__).resolve().parents[1]


def _public(module):
    return set(module.__all__)


def test_all_lists_every_public_binding():
    # Everything the bindings define themselves, minus what they import.
    defined = {
        name
        for name, value in vars(_bindings).items()
        if (not name.startswith("_") or name in ("__version__", "__date__"))
        and getattr(value, "__module__", _bindings.__name__) == _bindings.__name__
        and not inspect.ismodule(value)
    }
    defined.discard("Arg")  # an alias, which has no __module__ of its own
    assert defined <= _public(_bindings)


def test_every_public_binding_is_re_exported_unchanged():
    names = _public(_bindings)
    assert {"connect", "minimega", "Error", "as_dict", "print_rows", "discard"} <= names
    # Monkeypatch targets such as minimega.connect must be the real objects.
    assert {
        n for n in names if getattr(minimega, n, None) is not vars(_bindings)[n]
    } == set()


def test_submodules_do_not_shadow_bindings():
    assert minimega._SUBMODULES.isdisjoint(_public(_bindings))


def test_client_methods_are_the_generated_ones():
    assert minimega.minimega.vm_info is _bindings.minimega.vm_info
    assert len([n for n, f in vars(minimega.minimega).items() if callable(f)]) > 300


def _params(func):
    return [p.name for p in inspect.signature(func).parameters.values()]


def test_init_and_connect_keep_positional_order():
    assert _params(minimega.minimega.__init__)[:5] == [
        "self",
        "path",
        "raise_errors",
        "debug",
        "namespace",
    ]
    assert _params(minimega.connect)[:4] == [
        "path",
        "raise_errors",
        "debug",
        "namespace",
    ]


def test_import_minimega_loads_only_the_bindings():
    code = (
        "import sys, minimega\n"
        "mods = sorted(m for m in sys.modules if m.startswith('minimega.'))\n"
        "print(mods)\n"
    )
    out = subprocess.run(
        [
            sys.executable,
            "-I",
            "-c",
            f"import sys; sys.path.insert(0, {str(LIB)!r})\n{code}",
        ],
        capture_output=True,
        text=True,
        check=True,
    ).stdout
    assert out.strip() == "['minimega._bindings']"


def test_submodules_load_lazily_as_attributes():
    from minimega import cc

    assert minimega.cc is cc
    assert {"cc", "files", "vms", "testing"} <= set(dir(minimega))
    with pytest.raises(AttributeError):
        minimega.not_a_module  # noqa: B018


def test_hand_written_modules_use_only_declared_dependencies():
    allowed_prefixes = ("minimega", ".")
    # The standard library, plus lib/pyproject.toml's [project] dependencies.
    stdlib = set(sys.stdlib_module_names) | {"loguru", "pydantic"}
    offenders = {}
    for path in (LIB / "minimega").glob("*.py"):
        if path.name == "_bindings.py":
            continue
        tree = __import__("ast").parse(path.read_text())
        for node in __import__("ast").walk(tree):
            names = []
            if node.__class__.__name__ == "Import":
                names = [a.name for a in node.names]
            elif node.__class__.__name__ == "ImportFrom" and node.level == 0:
                names = [node.module]
            for name in names:
                top = name.split(".")[0]
                if top not in stdlib and not name.startswith(allowed_prefixes):
                    offenders.setdefault(path.name, []).append(name)
    assert offenders == {}


def test_unknown_attributes_raise_attribute_error():
    with pytest.raises(AttributeError):
        minimega.not_a_module  # noqa: B018
    assert "connect" in dir(minimega)
