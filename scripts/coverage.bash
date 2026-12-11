#!/bin/bash

# Print per-package and total statement coverage from one or more Go cover
# profiles as a Markdown table. A block that is in several profiles counts as
# covered when any of them covers it.

set -e

PROFILE=${1:?usage: $0 <coverprofile>...}
MODULE=$(go list -m) || exit $?

echo "| Package | Coverage |"
echo "| --- | ---: |"

# Profile lines are "file:start,end statements count", after a mode header.
awk -v prefix="$MODULE/" '
/^mode:/ { next }
{
    stmts[$1] = $2
    if ($3 > 0) hit[$1] = 1
}
END {
    for (b in stmts) {
        pkg = b
        sub(/\/[^\/]*:.*$/, "", pkg)
        if (index(pkg, prefix) == 1) pkg = substr(pkg, length(prefix) + 1)
        total[pkg] += stmts[b]
        if (b in hit) covered[pkg] += stmts[b]
    }
    for (p in total) printf "%s %d %d\n", p, covered[p], total[p]
}' "$@" | sort | awk '
{
    printf "| `%s` | %.1f%% |\n", $1, 100 * $2 / $3
    hit += $2
    all += $3
}
END {
    printf "| **Total** | **%.1f%%** |\n", all ? 100 * hit / all : 0
}'
