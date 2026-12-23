#!/bin/bash
#
# Run Go tests as root with the privileged gate set, and write one cover
# profile.
#
#   scripts/test-privileged.bash <profile> [package dir]...
#   scripts/test-privileged.bash --list
#
# With no package dir, it runs each package that has a test that calls the
# privileged gate of internal/testenv. --list prints those packages.
#
# Each test binary builds as the calling user with -race -cover (mode atomic)
# and runs under sudo in its package folder, as go test runs it. sudo keeps CI
# and MM_TEST_PRIVILEGED, so a missing privilege or tool fails the test. sudo
# keeps PATH too, so the tests find the same tools as the unprivileged run.
# The profile also has the counters of each process that a test starts from its
# own binary, as with "go test". A process that ends with an exec writes none.
# A test that the privileged gate skips fails the run: the gate variable did
# not reach it.

SCRIPT_DIR="$( cd "$( dirname "${BASH_SOURCE[0]}" )" && pwd )"
ROOT_DIR="$( cd "${SCRIPT_DIR}/.." && pwd )"

set -eo pipefail

privileged_packages() {
    git -C "$ROOT_DIR" grep -l --untracked -E '(^|[^A-Za-z0-9_.])(testenv\.)?(RequirePrivileged|NetNS)\(' -- '*_test.go' |
        sed 's:/[^/]*$::' | sort -u
}

# Print each "--- SKIP" line of a verbose test log whose message names
# MM_TEST_PRIVILEGED, with that message.
privileged_skips() {
    awk '
    /^=== (RUN|CONT|NAME|PAUSE) / { name = $3; next }
    /^ *--- SKIP: / {
        if (msg[$3] ~ /MM_TEST_PRIVILEGED/) {
            print
            printf "%s", msg[$3]
        }
        next
    }
    /^ *--- / { next }
    name != "" { msg[name] = msg[name] $0 "\n" }
    ' "$1"
}

if [[ $1 == --list ]]; then
    privileged_packages
    exit 0
fi

PROFILE=${1:?usage: $0 <profile> [package dir]... | --list}
shift

PACKAGES=("$@")
if [[ ${#PACKAGES[@]} -eq 0 ]]; then
    while IFS= read -r pkg; do
        PACKAGES+=("$pkg")
    done < <(privileged_packages)
fi
if [[ ${#PACKAGES[@]} -eq 0 ]]; then
    echo "test-privileged: no package to test" >&2
    exit 1
fi
echo "privileged packages: ${PACKAGES[*]}"

# set the version from the repo
"$SCRIPT_DIR/version.bash"

mkdir -p "$(dirname "$PROFILE")"
PROFILE="$(cd "$(dirname "$PROFILE")" && pwd)/$(basename "$PROFILE")"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

RUN=()
if [[ $(id -u) != 0 ]]; then
    RUN=(sudo "--preserve-env=CI,GITHUB_ACTIONS,MM_TEST_PRIVILEGED" env "PATH=$PATH")
fi
export MM_TEST_PRIVILEGED=1

echo "mode: atomic" > "$PROFILE"
status=0
n=0
for pkg in "${PACKAGES[@]}"; do
    pkg=${pkg%/}
    pkg=${pkg#./}
    n=$((n + 1))
    bin="$WORK/$n.test"
    (cd "$ROOT_DIR" && go test -c -race -cover -o "$bin" "./$pkg")
    # go test makes no binary for a package with no test files, and the floor
    # check does not see a package that the profile leaves out
    if [[ ! -f $bin ]]; then
        echo "test-privileged: $pkg has no tests" >&2
        status=1
        continue
    fi
    echo "TESTING $pkg (privileged)"
    mkdir "$WORK/$n.cover"
    if ! (cd "$ROOT_DIR/$pkg" && "${RUN[@]}" env GOCOVERDIR="$WORK/$n.cover" \
        "$bin" -test.v -test.shuffle=on -test.timeout=10m \
        -test.gocoverdir="$WORK/$n.cover" -test.coverprofile="$WORK/$n.out" 2>&1 | tee "$WORK/$n.log"); then
        status=1
    fi
    if [[ -f $WORK/$n.out ]]; then
        tail -n +2 "$WORK/$n.out" >> "$PROFILE"
    fi
    privileged_skips "$WORK/$n.log" >> "$WORK/skips"
done

if [[ -s $WORK/skips ]]; then
    echo "test-privileged: the privileged gate skipped these tests:" >&2
    cat "$WORK/skips" >&2
    status=1
fi
exit "$status"
