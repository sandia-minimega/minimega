#!/bin/bash
# Build minimega and pyapigen, then generate lib/minimega/_bindings.py.
# scripts/build.bash does this as part of a full build; use this script when
# only the Python package is needed, for example to run lib/tests.

set -e

ROOT_DIR="$( cd "$( dirname "${BASH_SOURCE[0]}" )/.." && pwd )"

"$ROOT_DIR/scripts/version.bash"
mkdir -p "$ROOT_DIR/bin"
(cd "$ROOT_DIR" && go build -o bin/minimega ./cmd/minimega && go build -o bin/pyapigen ./cmd/pyapigen)
"$ROOT_DIR/bin/pyapigen" -out "$ROOT_DIR/lib/minimega/_bindings.py" "$ROOT_DIR/bin/minimega"
