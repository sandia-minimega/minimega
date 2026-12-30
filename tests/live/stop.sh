#!/usr/bin/env bash
# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
# rights in this software.
#
# Check that the containers of minimega stop with minimega on a cgroup v2 host:
# when minimega stops, and when it is killed. Also check that a restarted
# minimega can launch containers again. minimega runs from a Docker image,
# with a private cgroup namespace or with --cgroupns host, or as the
# minimega.service of an installed deb or rpm package.
#
#   sudo tests/live/stop.sh docker [image]
#   sudo tests/live/stop.sh docker-host-cgroupns [image]
#   sudo tests/live/stop.sh systemd
#
# Each mode launches three containers, pauses one of them, and checks that
# their cgroups are below the cgroup of the Docker container or of the service.
# It then stops minimega (docker stop, systemctl stop) and checks that no
# process of a container is left and that the cgroup is gone. Then it starts
# minimega again (docker start, systemctl start) with the base directory as it
# is, and checks that minimega has no VM and launches the three containers again.
# It does the same once more with SIGKILL to minimega. A killed minimega leaves
# the folders, overlays, and network namespace links of its containers, so the
# check then runs the nuke command, as the documentation says, before it launches
# the containers again. The containers run sleep from a small filesystem copied
# from the host.
#
# Requirements: Linux with cgroup v2, root, and Docker (docker modes, which also
# need the openvswitch kernel module), or systemd and the installed package
# (systemd mode). The systemd mode starts and stops minimega.service with a
# drop-in that sets its base directory and a stop time of 5 seconds, and leaves
# it stopped. Do not start VMs with another minimega while the check runs: the
# cleanup and nuke kill every container of minimega on the host, and nuke removes
# every tap of minimega.
#
# Environment:
#   LIVE_IMAGE        image for the docker modes (default: the argument after
#                     the mode, then minimega:dev)
#   LIVE_ARTIFACTS    output directory (default: ./live-artifacts); logs go to
#                     stop-<mode> in it

set -uo pipefail

MODE="${1:-}"
IMAGE="${2:-${LIVE_IMAGE:-minimega:dev}}"
CONTAINER=minimega-stop
UNIT=minimega.service
WORK=/tmp/minimega-stop
MM_BASE="${WORK}/base"
# not in MM_BASE, which nuke deletes
ROOTFS="${WORK}/rootfs"
CGROUP=/sys/fs/cgroup

log() { echo "==> [$(date +%H:%M:%S)] $*"; }
die() { echo "ERROR: $*" >&2; exit 1; }

failed=0
# check <description> <command...> runs a check and records a failure
check() {
    if "${@:2}"; then
        echo "ok: $1"
    else
        echo "FAIL: $1"
        failed=1
    fi
}

case "${MODE}" in
docker | docker-host-cgroupns | systemd) ;;
*) die "usage: $0 docker|docker-host-cgroupns|systemd [image]" ;;
esac

[[ "$(id -u)" == "0" ]] || die "run as root"
[[ "$(stat -f -c %T "${CGROUP}")" == "cgroup2fs" ]] || die "${CGROUP} is not cgroup v2"
if [[ "${MODE}" == "systemd" ]]; then
    [[ -d /run/systemd/system ]] || die "systemd is not running"
    systemctl cat "${UNIT}" >/dev/null || die "${UNIT} is not installed"
    systemctl is-active -q "${UNIT}" && die "${UNIT} is running; stop it first"
else
    command -v docker >/dev/null || die "docker not found"
    docker inspect "${CONTAINER}" >/dev/null 2>&1 && die "container ${CONTAINER} exists"
fi

ARTIFACTS="$(mkdir -p "${LIVE_ARTIFACTS:-${PWD}/live-artifacts}" && cd "${LIVE_ARTIFACTS:-${PWD}/live-artifacts}" && pwd)/stop-${MODE}"
rm -rf "${ARTIFACTS}"
mkdir -p "${ARTIFACTS}"

if [[ "${MODE}" == "systemd" ]]; then
    mm() { minimega -base="${MM_BASE}" -e "$@"; }
else
    mm() { docker exec -i "${CONTAINER}" minimega -base="${MM_BASE}" -e "$@"; }
fi

# --- setup and teardown --------------------------------------------------------

DROPIN="/run/systemd/system/${UNIT}.d/50-stop-test.conf"
ENVFILE=/run/minimega-stop-test.env
# ExecStartPre of the unit creates it; remove it again if this run did
SAVED=/etc/minimega/saved_vms
[[ -e "${SAVED}" ]] && SAVED=""

# container_cgroups prints the cgroup of every container of minimega on the host
container_cgroups() {
    find "${CGROUP}" -path '*/minimega/[0-9]*' -name cgroup.procs -printf '%h\n' 2>/dev/null | sort
}

# reap kills the containers and removes the cgroups and overlays that minimega
# left, so that the next run starts clean
reap() {
    local d
    for d in $(container_cgroups); do
        echo 0 > "${d}/cgroup.freeze"
        xargs -r kill -KILL < "${d}/cgroup.procs"
    done
    # rmdir fails until the killed processes exit, so try for up to 10 seconds
    for _ in $(seq 1 50); do
        find "${CGROUP}" -depth -type d \( -path '*/minimega/*' -o -name minimega \) \
            -exec rmdir {} + 2>/dev/null && break
        sleep 0.2
    done
    grep "${MM_BASE}" /proc/mounts | awk '{ print $2 }' | sort -r | xargs -r umount -l
    # the network namespace links of the killed containers
    find /var/run/netns -maxdepth 1 -name 'meganet_*' -xtype l -delete 2>/dev/null
}

cleanup() {
    if [[ "${MODE}" == "systemd" ]]; then
        systemctl stop "${UNIT}" 2>/dev/null
        systemctl reset-failed "${UNIT}" 2>/dev/null
        rm -f "${DROPIN}" "${ENVFILE}"
        rmdir "$(dirname "${DROPIN}")" 2>/dev/null
        [[ -n "${SAVED}" ]] && rmdir "${SAVED}" 2>/dev/null
        systemctl daemon-reload
    else
        docker rm -f "${CONTAINER}" >/dev/null 2>&1
    fi
    reap
    rm -rf "${WORK}"
}

# Only containers of this run may be in cgroups of minimega, because reap kills
# whatever is in them.
[[ -z "$(container_cgroups)" ]] || die "containers of another minimega are running"
# Create WORK here, not with mkdir -p: the files that this script copies into
# it as root must not go to a directory that another user made.
mkdir -m 0700 "${WORK}" || die "unable to create ${WORK}"
trap cleanup EXIT

# The containers run sleep from the host: copy it, a shell, and their libraries.
mkdir -p "${ROOTFS}"/{bin,dev,etc,proc,sys,tmp}
for bin in sh sleep; do
    bin="$(command -v "${bin}")"
    cp -L "${bin}" "${ROOTFS}/bin/"
    for lib in $(ldd "${bin}" | grep -o '/[^ ]*'); do
        mkdir -p "${ROOTFS}$(dirname "${lib}")"
        cp -L "${lib}" "${ROOTFS}${lib}"
    done
done
printf '#!/bin/sh\nexec sleep 100000\n' > "${ROOTFS}/init"
chmod +x "${ROOTFS}/init"

if [[ "${MODE}" == "systemd" ]]; then
    # a second environment file overrides the settings of the first
    printf 'MM_BASE=%s\nMM_FILEPATH=%s\nMM_LOGFILE=%s\nMM_LOGLEVEL=debug\n' \
        "${MM_BASE}" "${MM_BASE}/files" "${ARTIFACTS}/minimega.log" > "${ENVFILE}"
    mkdir -p "$(dirname "${DROPIN}")"
    # A container's init ignores SIGTERM. After minimega crashes, systemd kills
    # the init only when TimeoutStopSec ends, and the unit's value outlasts the check.
    printf '[Service]\nEnvironmentFile=%s\nTimeoutStopSec=5\n' "${ENVFILE}" > "${DROPIN}"
    systemctl daemon-reload
    systemctl show -p Delegate -p KillMode "${UNIT}"
else
    log "Docker cgroup driver: $(docker info -f '{{.CgroupDriver}}')"
fi

# start_minimega starts or restarts minimega and waits until it is up
start_minimega() {
    if [[ "${MODE}" == "systemd" ]]; then
        # also resets the start rate limit
        systemctl reset-failed "${UNIT}" 2>/dev/null
        systemctl start "${UNIT}" || return 1
    elif docker inspect "${CONTAINER}" >/dev/null 2>&1; then
        # Docker does not start a container that it still sees as running
        timeout 30 docker wait "${CONTAINER}" >/dev/null
        docker start "${CONTAINER}" >/dev/null || return 1
    else
        local cgroupns=private
        [[ "${MODE}" == "docker-host-cgroupns" ]] && cgroupns=host
        # the flags of docker/README.md, without the ports
        docker run -d \
            --name "${CONTAINER}" \
            --hostname minimega \
            --privileged \
            --cap-add ALL \
            --cgroupns "${cgroupns}" \
            -v /dev:/dev \
            -v /lib/modules:/lib/modules:ro \
            -v "${ARTIFACTS}:/var/log/minimega" \
            -v "${WORK}:${WORK}" \
            -e MM_BASE="${MM_BASE}" \
            -e MM_FILEPATH="${MM_BASE}/files" \
            -e MM_LOGFILE=/var/log/minimega/minimega.log \
            -e MM_LOGLEVEL=debug \
            "${IMAGE}" >/dev/null || return 1
    fi

    wait_minimega
}

# up succeeds when minimega answers on its command socket and, with systemd, the
# unit's ExecStartPost commands have finished
up() {
    [[ "${MODE}" != "systemd" ]] || systemctl is-active -q "${UNIT}" || return 1
    mm version
}

# wait_minimega waits up to 60 seconds until minimega is up
wait_minimega() {
    for _ in $(seq 1 60); do
        up >/dev/null 2>&1 && return 0
        sleep 1
    done
    up
}

# daemon_pid prints the host PID of minimega, or of the entrypoint of its Docker container
daemon_pid() {
    if [[ "${MODE}" == "systemd" ]]; then
        systemctl show -p MainPID --value "${UNIT}"
    else
        docker inspect -f '{{.State.Pid}}' "${CONTAINER}"
    fi
}

# kill_minimega stops minimega, or kills it with SIGKILL
kill_minimega() {
    case "${MODE}:$1" in
    systemd:stop) systemctl stop "${UNIT}" ;;
    systemd:kill)
        local pid
        pid="$(daemon_pid)"
        # kill sends a PID of 0 to the process group of this script
        if [[ ! "${pid}" =~ ^[0-9]+$ || "${pid}" -le 1 ]]; then
            echo "FAIL: ${UNIT} has no main PID (${pid})"
            failed=1
            return 1
        fi
        kill -KILL "${pid}"
        ;;
    *:stop) docker stop -t 30 "${CONTAINER}" >/dev/null ;;
    *:kill) docker exec "${CONTAINER}" sh -c "kill -KILL \$(cat ${MM_BASE}/minimega.pid)" ;;
    esac
}

# gone <path...> waits up to 30 seconds until no path exists
gone() {
    local p left
    for _ in $(seq 1 30); do
        left=""
        for p in "$@"; do
            [[ -e "${p}" ]] && left+="${p} "
        done
        [[ -z "${left}" ]] && return 0
        sleep 1
    done
    echo "still there: ${left}"
    return 1
}

# frozen <count> <cgroup...> waits up to 30 seconds until count of the cgroups
# are frozen: the kernel freezes a cgroup after the write to cgroup.freeze returns
frozen() {
    local want=$1 n d
    shift
    for _ in $(seq 1 30); do
        n=0
        for d in "$@"; do
            grep -q '^frozen 1' "${d}/cgroup.events" && n=$((n + 1))
        done
        [[ "${n}" == "${want}" ]] && return 0
        sleep 1
    done
    echo "frozen: ${n}, want ${want}"
    return 1
}

# --- run ---------------------------------------------------------------------

# launch <name> launches three containers, pauses one of them, and checks their
# processes and cgroups. It sets top, the cgroup of the service or the Docker
# container, and pids, the processes of the containers. <name> goes into the
# log file names.
launch() {
    local name=$1 pid own dirs d

    log "${MODE}: launching containers"
    mm vm config filesystem "${ROOTFS}" &&
        mm vm launch container stop[0-2] &&
        mm vm start all &&
        mm vm stop stop2 || die "unable to launch the containers"
    mm .columns id,name,state vm info | tee "${ARTIFACTS}/vm-info-${name}.txt"

    # the cgroup of the service or the Docker container
    if [[ "${MODE}" == "systemd" ]]; then
        top="${CGROUP}$(systemctl show -p ControlGroup --value "${UNIT}")"
    else
        top="${CGROUP}$(sed -n 's/^0:://p' "/proc/$(daemon_pid)/cgroup")"
        top="${top%/init}"
    fi
    # minimega (at its first container) or the entrypoint moved to a child cgroup init
    pid="$(daemon_pid)"
    own="${CGROUP}$(sed -n 's/^0:://p' "/proc/${pid}/cgroup")"
    check "${pid} is in ${top}/init" test "${own}" == "${top}/init"

    # the containers are in cgroups of their own below it
    dirs="$(container_cgroups)"
    check "three container cgroups" test "$(grep -c . <<< "${dirs}")" == 3
    check "the container cgroups are in ${top}/minimega" \
        test "$(grep -c "^${top}/minimega/[0-9]*$" <<< "${dirs}")" == 3
    pids="$(for d in ${dirs}; do cat "${d}/cgroup.procs"; done)"
    check "every container has a process" test "$(wc -w <<< "${pids}")" == 3
    # shellcheck disable=SC2086
    check "one container is frozen" frozen 1 ${dirs}
    find "${top}" -name cgroup.procs -exec grep -H . {} + > "${ARTIFACTS}/cgroups-${name}.txt"
}

# no_overlay succeeds when no overlay of a container is mounted on this host
no_overlay() { ! grep -q "^megamount_.* ${MM_BASE}/" /proc/mounts; }

# run <stop|kill> launches containers, stops minimega with it, checks, and then
# restarts minimega and launches the containers again
run() {
    local how=$1 top pids

    log "${MODE}: starting minimega"
    start_minimega || die "minimega did not start"
    launch "${how}"

    log "${MODE}: minimega ${how}"
    check "minimega ${how} succeeds" kill_minimega "${how}"

    # without a PID, printf gives /proc/, and the check above already failed
    if [[ -n "${pids}" ]]; then
        # shellcheck disable=SC2046
        check "no process of a container is left after ${how}" gone $(printf '/proc/%s ' ${pids})
    fi
    check "the cgroup ${top} is gone after ${how}" gone "${top}"
    if [[ "${MODE}" == "systemd" ]]; then
        systemctl status --no-pager "${UNIT}" > "${ARTIFACTS}/status-${how}.txt" 2>&1
    fi

    log "${MODE}: restarting minimega after ${how}"
    start_minimega || die "minimega did not restart after ${how}"
    check "minimega has no VM after ${how}" test -z "$(mm .headers false vm info)"
    if [[ "${how}" == "kill" ]]; then
        # nuke also ends minimega
        mm nuke
        start_minimega || die "minimega did not start again after nuke"
        # in Docker, the mounts end with the container of minimega
        [[ "${MODE}" != "systemd" ]] || check "no overlay of a container is left after nuke" no_overlay
    fi
    launch "after-${how}"

    if [[ "${MODE}" == "systemd" ]]; then
        systemctl stop "${UNIT}"
    else
        docker logs "${CONTAINER}" > "${ARTIFACTS}/container-${how}.log" 2>&1
        docker rm -f "${CONTAINER}" >/dev/null
    fi
    reap
    rm -rf "${MM_BASE}"
}

run stop
run kill

if [[ ${failed} -eq 0 ]]; then
    log "PASS"
else
    log "FAIL (see ${ARTIFACTS})"
fi
exit "${failed}"
