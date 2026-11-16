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
#   1. pull the minimega and miniweb images (the ones CI published, by default)
#   2. build the KVM guest kernel/initrd with the image's vmbetter (tests/live/image/live.conf)
#   3. unpack the initrd as the filesystem of the containers, if the group has any
#   4. start minimega and miniweb from the images exactly as docker/README.md documents
#   5. load tests/live/$LIVE_GROUP/topology.mm with "mm read" (the CLI path)
#      after sourcing tests/live/$LIVE_GROUP/setup.sh, if the group has one
#   6. run the Go tests in tests/live/$LIVE_GROUP over the command socket (the phenix path)
#   7. collect diagnostics, tear the experiment down, and stop the containers
#
# Requirements: Linux, root, Docker, /dev/kvm (not with LIVE_QEMU), the
# openvswitch kernel module, and Go (unless LIVE_TEST_BIN points at a prebuilt test binary).
# A group with containers also needs cpio and gzip.
#
# Environment:
#   LIVE_GROUP            test group, a directory under tests/live with a
#                         topology.mm and the group's Go tests (default: core)
#   LIVE_IMAGE            image to test (default: first argument, then
#                         ghcr.io/sandia-minimega/minimega:master)
#   LIVE_MINIWEB_IMAGE    miniweb image to test (default: the minimega image
#                         with the name miniweb, e.g. ghcr.io/sandia-minimega/miniweb:master;
#                         required when the minimega image is given by digest)
#   LIVE_PULL=0           use local images without pulling
#   LIVE_CONTAINER        container name (default: minimega); the miniweb
#                         container gets the same name with a "-miniweb" suffix
#   LIVE_MM_BASE          minimega base dir, same path on host and in the
#                         container (default: /tmp/minimega)
#   LIVE_ARTIFACTS        output directory (default: ./live-artifacts)
#   LIVE_TEST_BIN         prebuilt "go test -c -tags live" binary
#   LIVE_DOCS_DIR         documentation source with the example scripts that
#                         the core group runs (default: doc/content; empty
#                         skips those scripts). The scripts name
#                         /tmp/minimega and start KVM guests, so the default
#                         is empty with a different LIVE_MM_BASE, or with
#                         LIVE_QEMU or LIVE_CPU
#   LIVE_TEST_ARGS        extra arguments for the test binary (e.g. -test.run)
#   LIVE_LOGLEVEL         minimega log level (default: info, or debug for a
#                         group with containers)
#   LIVE_KEEP=1           leave the experiment and containers running
#   LIVE_FORCE=1          replace an existing container and delete a non-empty
#                         base directory
#   LIVE_COVERDIR         host directory for the coverage counters of minimega
#                         and miniweb in images built with COVERAGE=1 (both
#                         containers get it as GOCOVERDIR); absolute, empty or
#                         missing, and outside LIVE_MM_BASE, which this script
#                         deletes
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
MINIWEB_IMAGE="${LIVE_MINIWEB_IMAGE:-$(sed -E 's#(^|/)minimega([:@]|$)#\1miniweb\2#' <<<"${IMAGE}")}"
CONTAINER="${LIVE_CONTAINER:-minimega}"
MINIWEB_CONTAINER="${CONTAINER}-miniweb"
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
[[ "${MINIWEB_IMAGE}" != "${IMAGE}" ]] || die "unable to derive the miniweb image from ${IMAGE}; set LIVE_MINIWEB_IMAGE"
# a digest names one image, so the miniweb image has a different digest
[[ -n "${LIVE_MINIWEB_IMAGE:-}" || "${IMAGE}" != *@* ]] || die "unable to derive the miniweb image from the digest reference ${IMAGE}; set LIVE_MINIWEB_IMAGE"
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

COVERDIR="${LIVE_COVERDIR:-}"
COVER_ARGS=()
if [[ -n "${COVERDIR}" ]]; then
    case "${COVERDIR}" in
    *//* | */ | */.. | */../* | */. | */./* | *:* | *,*) die "LIVE_COVERDIR must be a normalized path without ':' or ',', got '${COVERDIR}'" ;;
    /*) ;;
    *) die "LIVE_COVERDIR must be an absolute path, got '${COVERDIR}'" ;;
    esac
    # compare the physical paths: a symlink can put COVERDIR inside MM_BASE
    cover_real="$(realpath -m -- "${COVERDIR}")" || die "unable to resolve LIVE_COVERDIR ${COVERDIR}"
    base_real="$(realpath -m -- "${MM_BASE}")" || die "unable to resolve LIVE_MM_BASE ${MM_BASE}"
    case "${cover_real}/" in
    "${base_real}/"*) die "LIVE_COVERDIR must be outside LIVE_MM_BASE (${MM_BASE}), which this script deletes" ;;
    esac
    [[ -z "$(ls -A "${COVERDIR}" 2>/dev/null)" ]] || die "LIVE_COVERDIR ${COVERDIR} is not empty"
    mkdir -p "${COVERDIR}" || die "unable to create ${COVERDIR}"
    COVER_ARGS=(-v "${COVERDIR}:${COVERDIR}" -e GOCOVERDIR="${COVERDIR}")
fi

if docker inspect "${CONTAINER}" >/dev/null 2>&1 || docker inspect "${MINIWEB_CONTAINER}" >/dev/null 2>&1 || [[ -S "${MM_BASE}/minimega" ]]; then
    [[ "${LIVE_FORCE:-0}" == "1" ]] || die "container ${CONTAINER}, container ${MINIWEB_CONTAINER}, or ${MM_BASE}/minimega exists; set LIVE_FORCE=1 to replace it"
    docker rm -f "${MINIWEB_CONTAINER}" "${CONTAINER}" >/dev/null 2>&1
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
    for img in "${IMAGE}" "${MINIWEB_IMAGE}"; do
        log "pulling ${img}"
        docker pull -q "${img}" || die "unable to pull ${img}"
    done
fi
for img in "${IMAGE}" "${MINIWEB_IMAGE}"; do
    docker image inspect "${img}" --format "${img} {{.Id}} created {{.Created}}" || die "image ${img} not found"
done > "${ARTIFACTS}/image.txt"
cat "${ARTIFACTS}/image.txt"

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

TEST_BIN="${LIVE_TEST_BIN:-}"
if [[ -z "${TEST_BIN}" ]]; then
    command -v go >/dev/null || die "go not found; set LIVE_TEST_BIN"
    TEST_BIN="$(mktemp -d)/live.test"
    log "compiling tests"
    (cd "${ROOT_DIR}" && go test -c -tags live -o "${TEST_BIN}" "./tests/live/${GROUP}") || die "compile failed"
fi

# --- start minimega ----------------------------------------------------------

# docker stop sends SIGTERM to miniweb, and to minimega through the init process
# of its container, and waits for each; a coverage build writes its counters as
# it exits. The teardown took 1 s after a passed run (the "stopped" lines below
# log it). The timeout leaves room for a failed run that still has VMs.
STOP_TIMEOUT=60

cleanup() {
    if [[ "${LIVE_KEEP:-0}" == "1" ]]; then
        log "LIVE_KEEP=1: leaving ${CONTAINER} and ${MINIWEB_CONTAINER} running"
        return
    fi
    # a group's setup.sh may define group_cleanup for what it started
    declare -F group_cleanup >/dev/null && group_cleanup
    # miniweb first, because it is in the network namespace of ${CONTAINER}
    for name in "${MINIWEB_CONTAINER}" "${CONTAINER}"; do
        docker inspect "${name}" >/dev/null 2>&1 || continue
        stop_start=$(date +%s)
        docker stop -t "${STOP_TIMEOUT}" "${name}" >/dev/null 2>&1 || true
        log "stopped ${name} in $(( $(date +%s) - stop_start ))s"
    done
    docker logs "${MINIWEB_CONTAINER}" > "${ARTIFACTS}/logs/miniweb-container.log" 2>&1 || true
    docker logs "${CONTAINER}" > "${ARTIFACTS}/logs/container.log" 2>&1 || true
    docker rm -f "${MINIWEB_CONTAINER}" "${CONTAINER}" >/dev/null 2>&1 || true
    if [[ -n "${COVERDIR}" ]]; then
        log "coverage counters: $(ls "${COVERDIR}" | wc -l) files in ${COVERDIR}"
    fi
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
    --init \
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
    ${COVER_ARGS[@]+"${COVER_ARGS[@]}"} \
    --health-cmd "mm version" \
    "${IMAGE}" >/dev/null || die "unable to start container"

for _ in $(seq 1 60); do
    mm version >/dev/null 2>&1 && break
    sleep 2
done
mm version || { docker logs "${CONTAINER}" | tail -50; die "minimega did not start"; }

# miniweb shares the network namespace of the minimega container, which
# publishes port 9001, and reaches minimega over the socket in MM_BASE.
log "starting ${MINIWEB_CONTAINER}"
docker run -d \
    --name "${MINIWEB_CONTAINER}" \
    --network "container:${CONTAINER}" \
    -v "${MM_BASE}:${MM_BASE}" \
    -e MINIWEB_BASE="${MM_BASE}" \
    ${COVER_ARGS[@]+"${COVER_ARGS[@]}"} \
    "${MINIWEB_IMAGE}" >/dev/null || die "unable to start miniweb"

# --- group setup -------------------------------------------------------------

# A group can prepare more than these containers (e.g. mesh peers) in an
# optional setup.sh, sourced here with this script's variables and helpers.
if [[ -f "${SCRIPT_DIR}/${GROUP}/setup.sh" ]]; then
    log "running ${GROUP}/setup.sh"
    # shellcheck source=/dev/null
    source "${SCRIPT_DIR}/${GROUP}/setup.sh" || die "${GROUP}/setup.sh failed"
fi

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
# the documentation scripts that core/docs_test.go runs. They name
# /tmp/minimega and take no QEMU or CPU override
DOCS_DIR="${ROOT_DIR}/doc/content"
if [[ "${MM_BASE}" != "/tmp/minimega" || -n "${LIVE_QEMU:-}" || -n "${LIVE_CPU:-}" ]]; then
    DOCS_DIR=""
fi
export LIVE_DOCS_DIR="${LIVE_DOCS_DIR-${DOCS_DIR}}"
[[ -n "${LIVE_DOCS_DIR}" ]] || log "skipping the documentation scripts"

log "running tests"
# shellcheck disable=SC2086
"${TEST_BIN}" -test.v -test.timeout 60m -test.skip 'TestLive/ClearNamespace$' ${LIVE_TEST_ARGS:-} \
    2>&1 | tee "${ARTIFACTS}/live-test.log"
status=${PIPESTATUS[0]}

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
    "${TEST_BIN}" -test.v -test.run 'TestLive/ClearNamespace$' 2>&1 | tee -a "${ARTIFACTS}/live-test.log"
    [[ ${PIPESTATUS[0]} -eq 0 ]] || status=1
fi

# Markdown summary of every test (and the GitHub job summary in CI)
{
    echo "### minimega live tests: $([[ ${status} -eq 0 ]] && echo passed || echo FAILED)"
    echo
    echo "Image: \`${IMAGE}\`"
    echo
    echo "| result | test | time |"
    echo "|---|---|---|"
    grep -E '^\s*--- (PASS|FAIL|SKIP): TestLive/' "${ARTIFACTS}/live-test.log" |
        sed -E 's/^\s*--- (PASS|FAIL|SKIP): TestLive\/(\S+) \(([^)]*)\).*/| \1 | \2 | \3 |/' |
        sed -e 's/^| PASS/| ✅ pass/' -e 's/^| FAIL/| ❌ fail/' -e 's/^| SKIP/| ⏭️ skip/'
    echo
    echo "Totals: $(grep -cE '^\s*--- PASS: TestLive/' "${ARTIFACTS}/live-test.log") passed," \
        "$(grep -cE '^\s*--- FAIL: TestLive/' "${ARTIFACTS}/live-test.log") failed," \
        "$(grep -cE '^\s*--- SKIP: TestLive/' "${ARTIFACTS}/live-test.log") skipped"
} > "${ARTIFACTS}/summary.md"
[[ -n "${GITHUB_STEP_SUMMARY:-}" ]] && cat "${ARTIFACTS}/summary.md" >> "${GITHUB_STEP_SUMMARY}"

if [[ ${status} -eq 0 ]]; then
    log "PASS"
else
    log "FAIL (see ${ARTIFACTS})"
fi
exit "${status}"
