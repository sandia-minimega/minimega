# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government
# retains certain rights in this software.

import logging
from collections.abc import Iterator

import pytest
from loguru import logger

from minimega import testing


@pytest.fixture(autouse=True)
def clock() -> Iterator[testing.FakeClock]:
    """
    Run every test on a fake clock, so polling helpers never sleep. Request
    ``clock`` to check the time they waited.
    """
    with testing.fake_time() as fake:
        yield fake


@pytest.fixture(autouse=True)
def caplog(caplog: pytest.LogCaptureFixture) -> Iterator[pytest.LogCaptureFixture]:
    """
    Make pytest's ``caplog`` see the package's loguru messages. Each record is
    passed to the :mod:`logging` logger named after the module that logged it
    (for example ``minimega.cc``), so ``caplog.at_level(..., logger=...)``
    works as with :mod:`logging`.
    """

    class Propagate(logging.Handler):
        def emit(self, record: logging.LogRecord) -> None:
            logging.getLogger(record.name).handle(record)

    logger.enable("minimega")
    handler_id = logger.add(Propagate(), format="{message}", level=0)
    yield caplog
    logger.remove(handler_id)
    logger.disable("minimega")
