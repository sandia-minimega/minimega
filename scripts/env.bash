# shellcheck shell=bash
# Source this file; do not run it.
GOBIN="$( cd "$( dirname "${BASH_SOURCE[0]}" )/.." && pwd )/bin"
export GOBIN

# Go stops the build when Git cannot read the checkout, for example when a
# different user owns it. Build without the revision instead.
if ! git -C "${GOBIN%/bin}" status --porcelain >/dev/null 2>&1; then
    echo "warning: Git metadata unavailable; using unknown revision" >&2
    export GOFLAGS="${GOFLAGS:-} -buildvcs=false"
fi
