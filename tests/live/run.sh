#!/usr/bin/env bash
# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
# rights in this software.
#
# Run the minimega live integration tests against a Docker image.
#
#   sudo tests/live/run.sh [image]
#
# Steps:
#   1. pull the image (the one CI published, by default)
#   2. build the KVM guest kernel/initrd with the image's vmbetter (tests/live/image/live.conf)
#   3. unpack the initrd as the filesystem of the containers, if the group has any
#   4. start minimega from the image exactly as docker/README.md documents
#   5. load tests/live/$LIVE_GROUP/topology.mm with "mm read" (the CLI path)
#   6. run the tests in tests/live/$LIVE_GROUP over the command socket: Go
#      tests (the phenix path), or pytest for a group with a conftest.py (the
#      Python API: the checkout's lib/minimega, with bindings generated from
#      the image's command definitions)
#   7. collect diagnostics, tear the experiment down, and stop the container
#
# Requirements: Linux, root, Docker, /dev/kvm (not with LIVE_QEMU), the
# openvswitch kernel module, and Go (unless LIVE_TEST_BIN points at a prebuilt test binary).
# A group with containers also needs cpio and gzip. A Python group also needs
# Python 3.10 or newer with pytest, pydantic and loguru (the package's
# dependencies).
#
# Environment:
#   LIVE_GROUP            test group, a directory under tests/live with a
#                         topology.mm and the group's Go tests (default: core)
#   LIVE_IMAGE            image to test (default: first argument, then
#                         ghcr.io/sandia-minimega/minimega:master)
#   LIVE_PULL=0           use a local image without pulling
#   LIVE_CONTAINER        container name (default: minimega)
#   LIVE_MM_BASE          minimega base dir, same path on host and in the
#                         container (default: /tmp/minimega)
#   LIVE_ARTIFACTS        output directory (default: ./live-artifacts)
#   LIVE_TEST_BIN         prebuilt "go test -c -tags live" binary
#   LIVE_TEST_ARGS        extra arguments for the test binary (e.g. -test.run),
#                         or for pytest in a Python group (e.g. -k exec)
#   LIVE_LOGLEVEL         minimega log level (default: info, or debug for a
#                         group with containers)
#   LIVE_PYTHON           Python with pytest for a Python group (default: python3)
#   LIVE_KEEP=1           leave the experiment and container running
#   LIVE_FORCE=1          replace an existing container and delete a non-empty
#                         base directory
#   LIVE_GUEST_DIR        directory with a prebuilt live.kernel and live.initrd
#                         to use instead of building them in the image (e.g.
#                         x86 guests on an arm64 host)
#   LIVE_GUEST_AGENTS=1   with LIVE_GUEST_DIR, replace miniccc, minirouter,
#                         and protonuke in that initrd with the ones in the
#                         image (the guest and the image must share an
#                         architecture)
#   LIVE_QEMU, LIVE_CPU   "vm config qemu" and "vm config cpu" for every VM
#                         (e.g. /usr/bin/qemu-system-x86_64 and qemu64 to run
#                         x86 guests without KVM)

set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/../.." && pwd)"

IMAGE="${1:-${LIVE_IMAGE:-ghcr.io/sandia-minimega/minimega:master}}"
CONTAINER="${LIVE_CONTAINER:-minimega}"
MM_BASE="${LIVE_MM_BASE:-/tmp/minimega}"
MM_FILES="${MM_BASE}/files"
STAGE="${MM_FILES}/live"
ARTIFACTS="$(mkdir -p "${LIVE_ARTIFACTS:-${PWD}/live-artifacts}" && cd "${LIVE_ARTIFACTS:-${PWD}/live-artifacts}" && pwd)"
NAMESPACE=live

log() { echo "==> [$(date +%H:%M:%S)] $*"; }
die() { echo "ERROR: $*" >&2; exit 1; }
# MM_TIMEOUT bounds each command in seconds (0: no limit)
mm() { timeout "${MM_TIMEOUT:-0}" docker exec -i "${CONTAINER}" minimega -e "$@"; }

# --- preflight ---------------------------------------------------------------

GROUP="${LIVE_GROUP:-core}"
[[ "${GROUP}" =~ ^[A-Za-z0-9_-]+$ ]] || die "LIVE_GROUP must be a plain directory name, got '${GROUP}'"
[[ -f "${SCRIPT_DIR}/${GROUP}/topology.mm" ]] || die "no test group ${GROUP}: ${SCRIPT_DIR}/${GROUP}/topology.mm not found"

[[ "$(id -u)" == "0" ]] || die "run as root (the minimega socket and KVM need it)"
command -v docker >/dev/null || die "docker not found"
# an explicit QEMU override (e.g. TCG guests) does not need the KVM device
[[ -n "${LIVE_QEMU:-}" || -c /dev/kvm ]] || die "/dev/kvm not found; KVM is required (or set LIVE_QEMU to run without it)"
# a group with containers ("vm config filesystem") unpacks the initrd for them
CONTAINERS=0
if grep -q '^vm config filesystem ' "${SCRIPT_DIR}/${GROUP}/topology.mm"; then
    CONTAINERS=1
    command -v cpio >/dev/null && command -v gzip >/dev/null || die "cpio and gzip are required for the containers of group ${GROUP}"
fi
# minimega logs why a container failed to launch at the debug level only
LOGLEVEL="${LIVE_LOGLEVEL:-$([[ "${CONTAINERS}" == "1" ]] && echo debug || echo info)}"

# The script runs as root and deletes MM_BASE, so never accept a path that
# could be a system or home directory.
case "${MM_BASE}" in
*//* | */ | */.. | */../* | */. | */./*) die "LIVE_MM_BASE must be a normalized path, got '${MM_BASE}'" ;;
/*/*) ;;
*) die "LIVE_MM_BASE must be an absolute path at least two levels deep, got '${MM_BASE}'" ;;
esac
SUDO_HOME="$(getent passwd "${SUDO_USER:-root}" | cut -d: -f6)"
case "${MM_BASE}" in
"${HOME:-/}" | "${SUDO_HOME:-/}" | /home/* | /usr/* | /var/lib | /var/log | /var/tmp | /etc/* | /opt/* | /root/* | /boot/* | /dev/* | /proc/* | /sys/*)
    # one level under /home, /opt, ... is a user or product directory; deeper is fine
    [[ "${MM_BASE}" =~ ^/(home|opt|usr|etc|root|boot|dev|proc|sys)/[^/]+/.+ ]] \
        || die "refusing LIVE_MM_BASE=${MM_BASE}: too close to a system or home directory"
    ;;
esac

if docker inspect "${CONTAINER}" >/dev/null 2>&1 || [[ -S "${MM_BASE}/minimega" ]]; then
    [[ "${LIVE_FORCE:-0}" == "1" ]] || die "container ${CONTAINER} or ${MM_BASE}/minimega exists; set LIVE_FORCE=1 to replace it"
    docker rm -f "${CONTAINER}" >/dev/null 2>&1
fi
# a leftover base directory (even without a socket) is only removed on request
if [[ -n "$(ls -A "${MM_BASE}" 2>/dev/null)" ]]; then
    [[ "${LIVE_FORCE:-0}" == "1" ]] || die "${MM_BASE} is not empty; set LIVE_FORCE=1 to delete it"
fi
rm -rf "${MM_BASE}"
mkdir -p "${STAGE}" "${ARTIFACTS}/logs"

# kvm/openvswitch must be loadable on the host; the container shares the kernel
modprobe openvswitch 2>/dev/null || true
lsmod | grep -q '^openvswitch' || log "warning: openvswitch module not loaded; Open vSwitch may fail to start"

# --- image -------------------------------------------------------------------

if [[ "${LIVE_PULL:-1}" == "1" ]]; then
    log "pulling ${IMAGE}"
    docker pull -q "${IMAGE}" || die "unable to pull ${IMAGE}"
fi
docker image inspect "${IMAGE}" --format 'image {{.Id}} created {{.Created}}' | tee "${ARTIFACTS}/image.txt"

if [[ -n "${LIVE_GUEST_DIR:-}" ]]; then
    log "using guest image from ${LIVE_GUEST_DIR}"
    cp "${LIVE_GUEST_DIR}/live.kernel" "${LIVE_GUEST_DIR}/live.initrd" "${STAGE}/" || die "no guest image in ${LIVE_GUEST_DIR}"
    if [[ "${LIVE_GUEST_AGENTS:-0}" == "1" ]]; then
        # repack the initrd the way vmbetter packs it, with the agents under test
        log "replacing the guest agents with the ones in ${IMAGE}"
        docker run --rm -v "${STAGE}:/guest" "${IMAGE}" bash -euxo pipefail -c '
            mkdir /tmp/rootfs && cd /tmp/rootfs
            zcat /guest/live.initrd | cpio -id --quiet
            cp /opt/minimega/bin/miniccc /opt/minimega/bin/minirouter /opt/minimega/bin/protonuke usr/bin/
            find . -print0 | cpio --quiet --null -o --format=newc | gzip -9 > /guest/live.initrd.new
            mv /guest/live.initrd.new /guest/live.initrd
        ' > "${ARTIFACTS}/logs/guest-agents.log" 2>&1 \
            || { tail -20 "${ARTIFACTS}/logs/guest-agents.log"; die "unable to replace the guest agents"; }
    fi
else
    # Build with the vmbetter that ships in the image, against a staged copy of
    # the overlay holding the image's own agents (so the guest runs the binaries
    # under test). debootstrap needs root and mounts, hence --privileged.
    log "building guest image with vmbetter"
    BUILD_DIR="$(mktemp -d)"
    cp -r "${SCRIPT_DIR}/image/live.conf" "${SCRIPT_DIR}/image/overlay" "${BUILD_DIR}/"
    build_start=$(date +%s)
    docker run --rm --privileged -v "${BUILD_DIR}:/build" -w /build "${IMAGE}" bash -euxc '
        export DEBIAN_FRONTEND=noninteractive
        apt-get update -qq
        apt-get install -y -qq --no-install-recommends debootstrap debian-archive-keyring ca-certificates cpio gzip xz-utils >/dev/null
        mkdir -p overlay/usr/bin
        cp /opt/minimega/bin/miniccc /opt/minimega/bin/minirouter /opt/minimega/bin/protonuke overlay/usr/bin/
        /opt/minimega/bin/vmbetter -branch bookworm -mirror https://deb.debian.org/debian -debootstrap-append=--keyring=/usr/share/keyrings/debian-archive-keyring.gpg -O live live.conf
    ' > "${ARTIFACTS}/logs/guest-build.log" 2>&1 \
        || { tail -50 "${ARTIFACTS}/logs/guest-build.log"; rm -rf "${BUILD_DIR}"; die "guest image build failed"; }
    mv "${BUILD_DIR}/live.kernel" "${BUILD_DIR}/live.initrd" "${STAGE}/" || die "vmbetter produced no live.kernel/live.initrd"
    rm -rf "${BUILD_DIR}"
    grep -E 'unpacked rootfs|bundled' "${ARTIFACTS}/logs/guest-build.log"
    log "guest image built in $(( $(date +%s) - build_start ))s: $(du -h "${STAGE}/live.initrd" | cut -f1) initrd, $(du -h "${STAGE}/live.kernel" | cut -f1) kernel"
fi
# keep the guest as an artifact, for LIVE_GUEST_DIR runs on hosts that cannot build it
mkdir -p "${ARTIFACTS}/guest" && cp "${STAGE}/live.kernel" "${STAGE}/live.initrd" "${ARTIFACTS}/guest/"

# The containers run the guest image too: its initrd, unpacked, is their
# filesystem (live/rootfs in the files directory).
if [[ "${CONTAINERS}" == "1" ]]; then
    log "unpacking the guest image for containers"
    mkdir -p "${STAGE}/rootfs"
    gzip -dc "${STAGE}/live.initrd" | (cd "${STAGE}/rootfs" && cpio -idm --no-absolute-filenames --quiet) || die "unable to unpack ${STAGE}/live.initrd"
fi

# Host overrides go into the common VM configuration, right after the first
# "clear vm config", so every VM inherits them.
overrides=""
[[ -n "${LIVE_QEMU:-}" ]] && overrides+="vm config qemu ${LIVE_QEMU}\n"
[[ -n "${LIVE_CPU:-}" ]] && overrides+="vm config cpu ${LIVE_CPU}\n"
awk -v add="${overrides}" '{ print } !done && $0 == "clear vm config" { printf "%s", add; done = 1 }' \
    "${SCRIPT_DIR}/${GROUP}/topology.mm" > "${STAGE}/topology.mm"
cp "${STAGE}/topology.mm" "${ARTIFACTS}/topology.mm"

# --- test binary -------------------------------------------------------------

# A group with a conftest.py is a pytest suite for the Python API; the others
# are Go tests.
PY_GROUP=0
[[ -f "${SCRIPT_DIR}/${GROUP}/conftest.py" ]] && PY_GROUP=1
PYTHON="${LIVE_PYTHON:-python3}"

TEST_BIN="${LIVE_TEST_BIN:-}"
if [[ "${PY_GROUP}" == "1" ]]; then
    # The package's own requirements, read from lib/pyproject.toml.
    requires="$(sed -n '/^dependencies = \[/,/^\]/p' "${ROOT_DIR}/lib/pyproject.toml" \
        | grep -o '"[^"]*"' | tr -d '"' | paste -sd' ')"
    # shellcheck disable=SC2086
    "${PYTHON}" - ${requires} <<'PY' \
        || die "${PYTHON} needs Python 3.10 or newer with pytest and ${requires}; set LIVE_PYTHON"
import re, sys
from importlib.metadata import PackageNotFoundError, version

assert sys.version_info >= (3, 10), "Python 3.10 or newer"
import pytest  # noqa: F401

def ints(text):
    return tuple(int(n) for n in re.findall(r"\d+", text)[:3])

for req in sys.argv[1:]:
    name, _, minimum = req.partition(">=")
    try:
        have = version(name)
    except PackageNotFoundError:
        sys.exit(f"{name} is not installed (need {req})")
    if minimum and ints(have) < ints(minimum):
        sys.exit(f"{name} {have} is installed (need {req})")
PY
    command -v go >/dev/null || die "go not found; the Python group builds pyapigen"
elif [[ -z "${TEST_BIN}" ]]; then
    command -v go >/dev/null || die "go not found; set LIVE_TEST_BIN"
    TEST_BIN="$(mktemp -d)/live.test"
    log "compiling tests"
    (cd "${ROOT_DIR}" && go test -c -tags live -o "${TEST_BIN}" "./tests/live/${GROUP}") || die "compile failed"
fi

# --- start minimega ----------------------------------------------------------

PY_DIR=""
cleanup() {
    # the Python group's staging copy, whatever LIVE_KEEP says (it keeps the
    # container, not this)
    [[ -n "${PY_DIR}" ]] && rm -rf "${PY_DIR}"
    if [[ "${LIVE_KEEP:-0}" == "1" ]]; then
        log "LIVE_KEEP=1: leaving ${CONTAINER} running"
        return
    fi
    docker logs "${CONTAINER}" > "${ARTIFACTS}/logs/container.log" 2>&1 || true
    docker rm -f "${CONTAINER}" >/dev/null 2>&1 || true
    # this run created MM_BASE and the artifacts are copied out of it; remove
    # it so the stale socket does not block the next run
    rm -rf "${MM_BASE}"
}
trap cleanup EXIT

# Same flags as docker/README.md, plus the hostname topology.mm schedules on
# and a host-visible log file.
# -hashfiles (MM_APPEND) is on so the tests exercise file hashing.
# The private cgroup namespace puts the cgroups of the containers where the
# tests look for them, also when the Docker daemon defaults to the host one.
log "starting ${CONTAINER}"
docker run -d \
    --name "${CONTAINER}" \
    --hostname minimega \
    --privileged \
    --cap-add ALL \
    --cgroupns private \
    -p 9000:9000/udp \
    -p 9001:9001 \
    -v /dev:/dev \
    -v /lib/modules:/lib/modules:ro \
    -v "${ARTIFACTS}/logs:/var/log/minimega" \
    -v "${MM_BASE}:${MM_BASE}" \
    -e MM_BASE="${MM_BASE}" \
    -e MM_FILEPATH="${MM_FILES}" \
    -e MM_LOGFILE=/var/log/minimega/minimega.log \
    -e MM_LOGLEVEL="${LOGLEVEL}" \
    -e MM_APPEND="-hashfiles" \
    --health-cmd "mm version" \
    "${IMAGE}" >/dev/null || die "unable to start container"

for _ in $(seq 1 60); do
    mm version >/dev/null 2>&1 && break
    sleep 2
done
mm version || { docker logs "${CONTAINER}" | tail -50; die "minimega did not start"; }

# --- load the topology through the CLI ---------------------------------------

log "loading topology.mm"
start=$(date +%s)
mm read "${STAGE}/topology.mm" 2>&1 | tee "${ARTIFACTS}/logs/topology-read.log"
if grep -q '^Error' "${ARTIFACTS}/logs/topology-read.log"; then
    mm namespace "${NAMESPACE}" .columns name,state,tags vm info || true
    die "topology.mm reported errors"
fi
log "topology loaded in $(( $(date +%s) - start ))s"

# --- run the tests -----------------------------------------------------------

export LIVE_MM_BASE="${MM_BASE}" LIVE_MM_FILES="${MM_FILES}" LIVE_CONTAINER="${CONTAINER}"
export LIVE_NAMESPACE="${NAMESPACE}" LIVE_ARTIFACTS="${ARTIFACTS}"

log "running tests"
if [[ "${PY_GROUP}" == "1" ]]; then
    # Test the checkout's Python package, never code taken from the image:
    # this runs as root on the host. The bindings are generated here by
    # pyapigen from the "minimega -cli" command definitions of the minimega
    # under test (JSON, read as data), so they match it. The minimega binary
    # is reached through the container.
    PY_DIR="$(mktemp -d)"
    cp -r "${ROOT_DIR}/lib/minimega" "${PY_DIR}/minimega"
    rm -f "${PY_DIR}/minimega/_bindings.py"
    printf '#!/bin/sh\nexec docker exec -i %s minimega "$@"\n' "${CONTAINER}" > "${PY_DIR}/minimega-bin"
    chmod +x "${PY_DIR}/minimega-bin"
    # pyapigen imports internal/version, which is generated (not checked in)
    "${ROOT_DIR}/scripts/version.bash" >/dev/null || die "unable to generate internal/version"
    # This runs as root: give the files version.bash wrote to the checkout's
    # owner, so they do not stay root-owned in the checkout.
    chown "$(stat -c %u:%g "${ROOT_DIR}")" "${ROOT_DIR}/internal/version" \
        "${ROOT_DIR}/internal/version/version.go" "${ROOT_DIR}/lib/VERSION" \
        || die "unable to give internal/version back to the checkout's owner"
    (cd "${ROOT_DIR}" && go build -o "${PY_DIR}/pyapigen" ./cmd/pyapigen) || die "unable to build pyapigen"
    # "minimega 3.4.0 <revision> <date>": the bindings report the image's revision
    revision="$(docker exec "${CONTAINER}" minimega -version 2>/dev/null | awk '{print $3}')"
    [[ -n "${revision}" ]] || die "unable to read the image's minimega revision"
    (cd "${PY_DIR}/minimega" && "${PY_DIR}/pyapigen" -revision "${revision}" "${PY_DIR}/minimega-bin") \
        || die "unable to generate the Python bindings from the image's minimega"
    # The summary reads this report: never one left by an earlier run.
    rm -f "${ARTIFACTS}/live-test.xml"
    # shellcheck disable=SC2086
    PYTHONPATH="${PY_DIR}" \
        timeout 60m "${PYTHON}" -m pytest -v -rs "${SCRIPT_DIR}/${GROUP}" \
        --junitxml="${ARTIFACTS}/live-test.xml" ${LIVE_TEST_ARGS:-} \
        2>&1 | tee "${ARTIFACTS}/live-test.log"
    status=${PIPESTATUS[0]}
else
    # shellcheck disable=SC2086
    "${TEST_BIN}" -test.v -test.timeout 60m -test.skip 'TestLive/ClearNamespace$' ${LIVE_TEST_ARGS:-} \
        2>&1 | tee "${ARTIFACTS}/live-test.log"
    status=${PIPESTATUS[0]}
fi

# --- diagnostics -------------------------------------------------------------

log "collecting diagnostics"
# a wedged minimega is the likely reason to be here, so do not wait on it
MM_TIMEOUT=30
{
    echo "## vm info"; mm namespace "${NAMESPACE}" .columns name,state,cc_active,vlan,ip,tap,qos,tags vm info
    echo "## cc clients"; mm namespace "${NAMESPACE}" cc clients
    echo "## vlans"; mm namespace "${NAMESPACE}" vlans
    echo "## taps"; mm namespace "${NAMESPACE}" tap
    for router in $(awk '$1 == "router" { print $2 }' "${STAGE}/topology.mm" | sort -u); do
        echo "## router ${router}"; mm namespace "${NAMESPACE}" router "${router}"
    done
    echo "## host"; mm host
    echo "## ovs"; timeout 30 docker exec "${CONTAINER}" ovs-vsctl show
    echo "## disk"; df -h / "${MM_BASE}"
    if [[ "${CONTAINERS}" == "1" ]]; then
        echo "## cgroups"; timeout 30 docker exec "${CONTAINER}" sh -c \
            'stat -f -c %T /sys/fs/cgroup; cat /proc/self/cgroup; find /sys/fs/cgroup -type d -path "*/minimega*"'
    fi
} > "${ARTIFACTS}/diagnostics.txt" 2>&1
cp -r "${MM_FILES}/${NAMESPACE}/miniccc_responses" "${ARTIFACTS}/" 2>/dev/null || true

if [[ "${LIVE_KEEP:-0}" != "1" ]]; then
    log "tearing down"
    if [[ "${PY_GROUP}" == "1" ]]; then
        # The Python bindings have no "clear namespace"; use the CLI. minimega
        # -e exits 0 even when the command fails, so check that the
        # namespace is gone too.
        mm clear namespace "${NAMESPACE}" 2>&1 | tee -a "${ARTIFACTS}/live-test.log"
        [[ ${PIPESTATUS[0]} -eq 0 ]] || status=1
        # Only a valid listing (with its header) that lacks the namespace
        # counts as a clean teardown; a failed query is a failed teardown.
        if ! listing="$(mm .columns namespace namespace 2>&1)" \
            || ! head -n1 <<<"${listing}" | grep -qw namespace; then
            { echo "teardown failed: could not list namespaces:"; echo "${listing}"; } \
                | tee -a "${ARTIFACTS}/live-test.log"
            status=1
        elif awk -F'|' 'NR > 1 { gsub(/ /, "", $2); print $2 }' <<<"${listing}" | grep -qx "${NAMESPACE}"; then
            echo "teardown failed: namespace ${NAMESPACE} still exists" | tee -a "${ARTIFACTS}/live-test.log"
            status=1
        fi
    else
        "${TEST_BIN}" -test.v -test.run 'TestLive/ClearNamespace$' 2>&1 | tee -a "${ARTIFACTS}/live-test.log"
        [[ ${PIPESTATUS[0]} -eq 0 ]] || status=1
    fi
fi

# Markdown summary of every test (and the GitHub job summary in CI)
{
    echo "### minimega live tests: $([[ ${status} -eq 0 ]] && echo passed || echo FAILED)"
    echo
    echo "Image: \`${IMAGE}\`"
    echo
    if [[ "${PY_GROUP}" == "1" ]]; then
        # From the JUnit report, not the console: LIVE_TEST_ARGS may change
        # pytest's output (-q), but not the report.
        "${PYTHON}" - "${ARTIFACTS}/live-test.xml" <<'PY' || echo "(no test report: pytest did not finish)"
import sys
import xml.etree.ElementTree as ET

counts = {"pass": 0, "fail": 0, "skip": 0}
print("| result | test |")
print("|---|---|")
for case in ET.parse(sys.argv[1]).iter("testcase"):
    if case.find("failure") is not None:
        mark, key = "❌ fail", "fail"
    elif case.find("error") is not None:
        mark, key = "❌ error", "fail"
    elif case.find("skipped") is not None:
        mark, key = "⏭️ skip", "skip"
    else:
        mark, key = "✅ pass", "pass"
    counts[key] += 1
    name = case.get("name", "").replace("|", "\\|")
    print(f"| {mark} | {name} |")
print()
print(
    f"Totals: {counts['pass']} passed, {counts['fail']} failed, "
    f"{counts['skip']} skipped"
)
PY
    else
        echo "| result | test | time |"
        echo "|---|---|---|"
        grep -E '^\s*--- (PASS|FAIL|SKIP): TestLive/' "${ARTIFACTS}/live-test.log" |
            sed -E 's/^\s*--- (PASS|FAIL|SKIP): TestLive\/(\S+) \(([^)]*)\).*/| \1 | \2 | \3 |/' |
            sed -e 's/^| PASS/| ✅ pass/' -e 's/^| FAIL/| ❌ fail/' -e 's/^| SKIP/| ⏭️ skip/'
        echo
        echo "Totals: $(grep -cE '^\s*--- PASS: TestLive/' "${ARTIFACTS}/live-test.log") passed," \
            "$(grep -cE '^\s*--- FAIL: TestLive/' "${ARTIFACTS}/live-test.log") failed," \
            "$(grep -cE '^\s*--- SKIP: TestLive/' "${ARTIFACTS}/live-test.log") skipped"
    fi
} > "${ARTIFACTS}/summary.md"
[[ -n "${GITHUB_STEP_SUMMARY:-}" ]] && cat "${ARTIFACTS}/summary.md" >> "${GITHUB_STEP_SUMMARY}"

if [[ ${status} -eq 0 ]]; then
    log "PASS"
else
    log "FAIL (see ${ARTIFACTS})"
fi
exit "${status}"
