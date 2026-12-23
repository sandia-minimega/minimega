#!/bin/bash

ROOT_DIR="$( cd "$( dirname "${BASH_SOURCE[0]}" )/.." && pwd )"

rm -rf "${ROOT_DIR:?}/bin"
rm -rf "${ROOT_DIR:?}/LICENSES/go"
rm -f  $ROOT_DIR/doc/content/reference/minimega.md
rm -f  $ROOT_DIR/doc/content/reference/minirouter.md
rm -f  $ROOT_DIR/lib/minimega.py
rm -rf $ROOT_DIR/site
rm -rf "${ROOT_DIR:?}/misc/social/cards"
rm -f  $ROOT_DIR/internal/version/version.go
rm -f  $ROOT_DIR/coverage.out
