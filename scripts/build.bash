#!/bin/bash

SCRIPT_DIR="$( cd "$( dirname "${BASH_SOURCE[0]}" )" && pwd )"
ROOT_DIR="$( cd ${SCRIPT_DIR}/.. && pwd )"

. $SCRIPT_DIR/env.bash

# the release number, for the Go programs and the Python package
# shellcheck source=VERSION
source "$ROOT_DIR/VERSION" || exit $?
printf '%s\n' "$VERSION" > "$ROOT_DIR/lib/VERSION" || exit $?
LDFLAGS="-s -w -X github.com/sandia-minimega/minimega/v2/internal/version.Version=$VERSION"

DIRECTORY_ARRAY=("$ROOT_DIR/cmd" "$ROOT_DIR/cmd/plumbing")

# build packages with race detection
#echo "BUILD RACE PACKAGES (linux)"
#echo "protonuke"
#go install -race protonuke
#mv $ROOT_DIR/bin/protonuke $ROOT_DIR/bin/protonuke_race
#echo "minimega"
#go install -race minimega
#mv $ROOT_DIR/bin/minimega $ROOT_DIR/bin/minimega_race
#echo "miniccc"
#go install -race miniccc
#mv $ROOT_DIR/bin/miniccc $ROOT_DIR/bin/miniccc_race
#echo "vmbetter"
#go install -race vmbetter
#mv $ROOT_DIR/bin/vmbetter $ROOT_DIR/bin/vmbetter_race
#echo

# build packages
echo "BUILD PACKAGES (linux)"
for i in "${DIRECTORY_ARRAY[@]}"; do
    for path in "$i"/*/; do
        j=$(basename "$path")
        [[ $j == *plumbing* ]] && continue
        echo "$j"
        go install -ldflags="$LDFLAGS" $i/$j
        if [[ $? != 0 ]]; then
            exit 1
        fi
    done
done

# build windows packages
echo "BUILD PACKAGES (windows)"
for i in "${DIRECTORY_ARRAY[@]}"; do
    for path in "$i"/*/; do
        j=$(basename "$path")
        [[ $j =~ protonuke|miniccc ]] || continue
        echo "$j"
        GOOS=windows go build -ldflags="$LDFLAGS" -o $ROOT_DIR/bin/$j.exe $i/$j
        if [[ $? != 0 ]]; then
            exit 1
        fi
    done
done
echo

"$SCRIPT_DIR/licenses.bash" || exit $?

# Build Python bindings
$ROOT_DIR/bin/pyapigen -out $ROOT_DIR/lib/minimega.py $ROOT_DIR/bin/minimega

# If python is installed, build a source distribution for the
# minimega Python bindings.
py_path=$(command -v python3)
if [ -z "$py_path" ]; then
    py_path=$(command -v python)
fi
if [ ! -z "$py_path" ]; then
    echo "BUILD PYTHON DIST"
    $py_path -m pip install build
    pushd "$ROOT_DIR/lib" || exit 1
    $py_path -m build
    popd || exit 1
fi

unset GOOS
