# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains
# certain rights in this software.

"""
Live smoke test of the cc filter helpers of the Python binding.

Usage: cc_filter.py <command socket> <namespace> <first VM> <second VM>

Posts cc commands from two connections that use different filters and prints,
as one line of JSON, the ID of each posted command. testCCPythonBinding in
live_test.go runs this script and checks which guests answered each command.
"""

import json
import sys

import minimega


def command_id(resps):
    """Return the ID that minimega gave the cc command it posted."""
    for resp in resps:
        if resp.get('Data') is not None:
            return int(resp['Data'])
    raise SystemExit('no cc command ID in %r' % (resps,))


def main():
    path, namespace, first, second = sys.argv[1:5]

    mm = minimega.connect(path, namespace=namespace)
    other = minimega.connect(path, namespace=namespace)

    ids = {}
    result = {'has_cc_with_filter': mm.has_cc_with_filter(), 'ids': ids}

    try:
        # Another connection sets a filter and leaves it set.
        other.cc_filter('name=' + second)

        # A client that names the filter in each cc command.
        only_first = mm.cc_with_filter('name=' + first)
        ids['with_filter'] = command_id(only_first.cc_exec('hostname'))

        # Several pairs, one for each argument: all of them must match.
        ids['with_filter_pairs'] = command_id(
            mm.cc_with_filter('role=server', 'lan=d').cc_exec('hostname'))

        # The filter of this connection, while the other connection sets its
        # own again inside the block.
        with mm.cc_filtered('name=' + first):
            other.cc_filter('name=' + second)
            ids['filtered'] = command_id(mm.cc_exec('hostname'))
            ids['other'] = command_id(other.cc_exec('hostname'))

        # cc_filtered cleared the filter of this connection. The other
        # connection still has its own.
        ids['cleared'] = command_id(mm.cc_exec('hostname'))
        ids['other_after'] = command_id(other.cc_exec('hostname'))
    finally:
        other.clear_cc_filter()
        other.close()
        mm.close()

    print(json.dumps(result))


if __name__ == '__main__':
    main()
