# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.

from typing import Any, Final

import pytest

import minimega
from minimega import responses
from minimega.testing import resp


def test_rows_zips_header_with_each_row():
    r = resp("h", ["a", "b"], [["1", "2"], ["3", "4"]])
    assert responses.rows(r) == [{"a": "1", "b": "2"}, {"a": "3", "b": "4"}]


@pytest.mark.parametrize(
    "r",
    [
        resp("h"),
        {"Host": "h", "Header": None, "Tabular": None, "Error": ""},
        {"Host": "h", "Error": ""},
        resp("h", [], [["x"]]),
        resp("h", ["a"], []),
    ],
)
def test_rows_tolerates_missing_or_empty_tables(r):
    assert responses.rows(r) == []


def test_rows_fills_short_rows_and_ignores_extra_cells():
    r = {"Header": ["a", "b", "c"], "Tabular": [["1"], ["1", "2", "3", "4"]]}
    assert responses.rows(r) == [
        {"a": "1", "b": "", "c": ""},
        {"a": "1", "b": "2", "c": "3"},
    ]


def test_by_host_skips_hosts_without_rows():
    resps = [resp("h1", ["a"], [["1"]]), resp("h2", ["a"], []), resp("h3")]
    assert responses.by_host(resps) == {"h1": [{"a": "1"}]}


def test_first_row():
    assert responses.first_row([resp("h1"), resp("h2", ["size"], [["3"]])]) == {
        "size": "3"
    }
    assert responses.first_row([resp("h1")]) == {}


def test_all_rows_can_add_the_host():
    resps = [resp("h1", ["a"], [["1"]]), resp("h2", ["a", "host"], [["2", "x"]])]
    assert responses.all_rows(resps, with_host="host") == [
        {"a": "1", "host": "h1"},
        {"a": "2", "host": "x"},
    ]


def test_column():
    assert responses.column(["a", "b"], "b") == 1
    assert responses.column(["a"], "b") is None
    assert responses.column(None, "a") is None


def test_errors_and_raise_for_errors():
    resps = [resp("h1"), resp("h2", error="boom"), resp("h3", error="bang")]
    assert responses.errors(resps) == {"h2": "boom", "h3": "bang"}
    with pytest.raises(minimega.Error, match="h2: boom; h3: bang"):
        responses.raise_for_errors(resps)
    ok = [resp("h1")]
    assert responses.raise_for_errors(ok) is ok


def test_responses_text():
    assert responses.responses_text([resp("h1", response="x"), resp("h2")]) == {
        "h1": "x",
        "h2": "",
    }


# Ported from sceptre-phenix-apps' test_utils.py (revision 2117be4), in
# src/python/phenix_apps/common/tests/ of
# https://github.com/sandialabs/sceptre-phenix-apps
_SPLIT_IDS: Final[list[dict[str, Any]]] = [
    {"Host": "gibson1336", "Data": 21, "Error": ""},
    {"Host": "gibson1337", "Data": 20, "Error": ""},
]


def test_command_ids_maps_every_host_to_its_own_id():
    assert responses.command_ids(_SPLIT_IDS) == {"gibson1336": "21", "gibson1337": "20"}


def test_command_id_for_host_picks_the_owning_hosts_id():
    assert responses.command_id_for_host(_SPLIT_IDS, "gibson1337") == "20"


def test_command_id_for_host_raises_when_that_host_never_created_it():
    with pytest.raises(responses.CommandIdError, match="never created its own copy"):
        responses.command_id_for_host(_SPLIT_IDS, "gibson1338")


def test_command_id_missing_data_raises():
    with pytest.raises(RuntimeError, match="no command id"):
        responses.command_ids([{"Host": "headnode", "Data": None, "Error": ""}])
    # Also a minimega.Error, so callers can catch either.
    with pytest.raises(minimega.Error):
        responses.command_ids([])


def test_rows_with_an_empty_header_has_no_rows():
    assert responses.rows({"Header": [], "Tabular": [["x"]]}) == []
