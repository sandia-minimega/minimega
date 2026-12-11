#!/bin/bash

# Fails on a function in cmd/ or internal/ that no main package and no test
# reaches, and on an entry of scripts/deadcode-allow.txt that is no longer
# dead. Needs Linux with cgo and libpcap, as the build does.
#
# scripts/build.bash also builds miniccc and protonuke for Windows. A function
# in a file that those builds compile is dead only when the Windows pass finds
# it dead too.

set -eo pipefail

SCRIPT_DIR="$( cd "$( dirname "${BASH_SOURCE[0]}" )" && pwd )"
ROOT_DIR="$( cd "$SCRIPT_DIR/.." && pwd )"
ALLOWLIST="$SCRIPT_DIR/deadcode-allow.txt"

DEADCODE_VERSION=v0.42.0
FILTER='^github\.com/sandia-minimega/minimega/v2/(cmd|internal)/'
FORMAT='{{range .Funcs}}{{$.Path}} {{.Name}} {{.Position.File}}{{"\n"}}{{end}}'
WINDOWS_PACKAGES=(./cmd/miniccc ./cmd/protonuke)

cd "$ROOT_DIR"

# set the version from the repo
"$SCRIPT_DIR/version.bash"

TOOL_DIR="$(mktemp -d)"
trap 'rm -rf "$TOOL_DIR"' EXIT

# Install the tool once: GOOS of the Windows pass applies to the analysis only.
GOBIN="$TOOL_DIR" GOFLAGS=-mod=mod go install "golang.org/x/tools/cmd/deadcode@$DEADCODE_VERSION"

# Print each file path relative to the repo root. The root is a literal
# prefix, not a pattern.
relative() {
    ROOT="$ROOT_DIR/" awk '
        {
            root = ENVIRON["ROOT"]
            i = index($0, " " root)
            if (i > 0) $0 = substr($0, 1, i) substr($0, i + 1 + length(root))
            if (index($0, root) == 1) $0 = substr($0, length(root) + 1)
            print
        }'
}

linux="$("$TOOL_DIR/deadcode" -test -filter "$FILTER" -f "$FORMAT" ./cmd/... ./internal/... | relative)"
windows="$(GOOS=windows "$TOOL_DIR/deadcode" -filter "$FILTER" -f "$FORMAT" "${WINDOWS_PACKAGES[@]}" | relative)"
windows_files="$(GOOS=windows go list -deps -f '{{$dir := .Dir}}{{range .GoFiles}}{{$dir}}/{{.}}{{"\n"}}{{end}}' "${WINDOWS_PACKAGES[@]}" | relative)"
linux_files="$(go list -deps -f '{{$dir := .Dir}}{{range .GoFiles}}{{$dir}}/{{.}}{{"\n"}}{{end}}' ./cmd/... ./internal/... | relative)"

found="$(
    while read -r pkg name file; do
        [ -n "$pkg" ] || continue
        # A function in a file of the Windows builds is dead only when the
        # Windows pass finds it dead too.
        if grep -qxF "$file" <<< "$windows_files" &&
            ! grep -qxF "$pkg $name $file" <<< "$windows"; then
            continue
        fi
        printf '%s %s\n' "$pkg" "$name"
    done <<< "$linux"

    # The Linux pass does not load a file that only the Windows builds compile.
    while read -r pkg name file; do
        [ -n "$pkg" ] || continue
        grep -qxF "$file" <<< "$linux_files" || printf '%s %s\n' "$pkg" "$name"
    done <<< "$windows"
)"

allowed="$(sed -e 's/#.*//' -e 's/[[:space:]]*$//' -e '/^$/d' "$ALLOWLIST")"

dead="$(grep -vxF -f <(printf '%s\n' "$allowed") <<< "$found" || true)"
stale="$(grep -vxF -f <(printf '%s\n' "$found") <<< "$allowed" || true)"

status=0

if [ -n "$dead" ]; then
    echo "Functions that nothing reaches; remove them, or list them in scripts/deadcode-allow.txt with the open pull request that uses them:" >&2
    printf '%s\n' "$dead" | sed 's/^/  /' >&2
    status=1
fi

if [ -n "$stale" ]; then
    echo "Entries of scripts/deadcode-allow.txt that are reachable or gone; remove them:" >&2
    printf '%s\n' "$stale" | sed 's/^/  /' >&2
    status=1
fi

if [ "$status" -eq 0 ]; then
    echo "deadcode - OK"
fi

exit "$status"
