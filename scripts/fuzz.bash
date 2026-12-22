#!/bin/bash

# Runs each native Go fuzz target in cmd/, internal/, and pkg/ for FUZZTIME
# (default 2m), one after another, and fails after the last one if any failed.
# Go saves each failing input in testdata/fuzz/ of the package of the target.
# By default, Go works up to 60s to make each new input smaller, which can use
# most of FUZZTIME. -fuzzminimizetime limits that work to 10 runs.

set -eo pipefail

SCRIPT_DIR="$( cd "$( dirname "${BASH_SOURCE[0]}" )" && pwd )"
ROOT_DIR="$( cd "$SCRIPT_DIR/.." && pwd )"

FUZZTIME="${FUZZTIME:-2m}"

cd "$ROOT_DIR"

# set the version from the repo
"$SCRIPT_DIR/version.bash"

failed=()
count=0

while IFS= read -r file; do
    pkg="./$(dirname "$file")"

    while IFS= read -r target; do
        count=$((count + 1))
        echo "::group::$target ($pkg, $FUZZTIME)"
        if ! go test -run '^$' -fuzz "^$target\$" -fuzztime "$FUZZTIME" -fuzzminimizetime 10x "$pkg"; then
            failed+=("$target ($pkg)")
        fi
        echo "::endgroup::"
    done < <(sed -n 's/^func \(Fuzz[A-Za-z0-9_]*\)(.*/\1/p' "$file")
done < <(git grep -l --untracked -e '^func Fuzz' -- 'cmd/*_test.go' 'internal/*_test.go' 'pkg/*_test.go' | sort)

# No target means the search failed, for example outside a Git checkout.
if [ "$count" -eq 0 ]; then
    echo "No fuzz targets found" >&2
    exit 1
fi

echo "Ran $count fuzz targets for $FUZZTIME each"

if [ "${#failed[@]}" -gt 0 ]; then
    echo "Fuzz targets that failed:" >&2
    printf '  %s\n' "${failed[@]}" >&2
    exit 1
fi
