#!/bin/bash

set -e

ROOT_DIR="$( cd "$( dirname "${BASH_SOURCE[0]}" )/.." && pwd )"

mkdir -p "$ROOT_DIR/internal/version"

# shellcheck source=VERSION
source "$ROOT_DIR/VERSION"
if ! REVISION="$(git -C "$ROOT_DIR" rev-parse HEAD 2>/dev/null)"; then
    echo "warning: Git metadata unavailable; using unknown revision" >&2
    REVISION="unknown"
fi
DATE="$(date +%F)"

printf '%s\n' "$VERSION" > "$ROOT_DIR/lib/VERSION"

# The generated Go code is indented with tabs, as gofmt requires.
# editorconfig-checker-disable
cat > "$ROOT_DIR/internal/version/version_generated.go" <<EOF
package version

func init() {
	Version = "$VERSION"
	Revision = "$REVISION"
	Date = "$DATE"
}
EOF
# editorconfig-checker-enable
