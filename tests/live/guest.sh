#!/usr/bin/env bash
# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
# rights in this software.
#
# Build the KVM guest of the live tests (live.kernel and live.initrd) with a
# minimega Docker image.
#
#   sudo tests/live/guest.sh build <image> <directory>
#   sudo tests/live/guest.sh agents <image> <directory>
#
# build makes the guest from tests/live/image with the image's vmbetter. agents
# replaces miniccc, minirouter, and protonuke in the directory's live.initrd
# with the ones in the image. The guest and the image must share an
# architecture.
#
# run.sh and the Live Tests workflow call this script. Requirements: Linux,
# root, and Docker.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

die() { echo "ERROR: $*" >&2; exit 1; }

[[ $# -eq 3 ]] || die "usage: $0 build|agents <image> <directory>"
[[ "$(id -u)" == "0" ]] || die "run as root"
MODE=$1
IMAGE=$2
mkdir -p "$3"
DIR="$(cd "$3" && pwd)"

# Build with the vmbetter that ships in the image, against a staged copy of the
# overlay holding the image's own agents (so the guest runs the binaries under
# test). debootstrap needs root and mounts, hence --privileged.
build() {
    local start tmp
    start=$(date +%s)
    tmp="$(mktemp -d)"
    # shellcheck disable=SC2064
    trap "rm -rf '${tmp}'" EXIT
    cp -r "${SCRIPT_DIR}/image/live.conf" "${SCRIPT_DIR}/image/overlay" "${tmp}/"
    docker run --rm --privileged -v "${tmp}:/build" -w /build "${IMAGE}" bash -euxc '
        export DEBIAN_FRONTEND=noninteractive
        apt-get update -qq
        apt-get install -y -qq --no-install-recommends debootstrap debian-archive-keyring ca-certificates cpio gzip xz-utils >/dev/null
        mkdir -p overlay/usr/bin
        cp /opt/minimega/bin/miniccc /opt/minimega/bin/minirouter /opt/minimega/bin/protonuke overlay/usr/bin/
        /opt/minimega/bin/vmbetter -branch bookworm -mirror https://deb.debian.org/debian -debootstrap-append=--keyring=/usr/share/keyrings/debian-archive-keyring.gpg -O live live.conf
    '
    mv "${tmp}/live.kernel" "${tmp}/live.initrd" "${DIR}/"
    echo "guest image built in $(($(date +%s) - start))s: $(du -h "${DIR}/live.initrd" | cut -f1) initrd, $(du -h "${DIR}/live.kernel" | cut -f1) kernel"
}

# Repack the initrd the way vmbetter packs it, with the agents under test.
agents() {
    docker run --rm -v "${DIR}:/guest" "${IMAGE}" bash -euxo pipefail -c '
        mkdir /tmp/rootfs && cd /tmp/rootfs
        zcat /guest/live.initrd | cpio -id --quiet
        cp /opt/minimega/bin/miniccc /opt/minimega/bin/minirouter /opt/minimega/bin/protonuke usr/bin/
        find . -print0 | cpio --quiet --null -o --format=newc | gzip -9 > /guest/live.initrd.new
        mv /guest/live.initrd.new /guest/live.initrd
    '
}

case "${MODE}" in
build | agents) "${MODE}" ;;
*) die "unknown mode ${MODE}: use build or agents" ;;
esac
