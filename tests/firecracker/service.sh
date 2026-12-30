#!/usr/bin/env bash
#
# Check that the Firecracker VMs of a minimega systemd service stop with the
# service: when minimega is killed, and when the service stops.
#
# Usage: sudo -E service.sh <workdir>
#
# The script starts minimega as the transient unit mmfc-test.service, with the
# settings of misc/daemon/minimega.service that stop the VMs. No other minimega
# can run at the same time. The script leaves the unit stopped, and keeps the
# base directory.
#
# <workdir> holds vmlinux and rootfs.qcow2 from prepare-guest.sh.
#
# Environment:
#   MM       minimega binary (default: bin/minimega)
#   MM_BASE  minimega -base (default: /tmp/mm)
#   MM_LOG   minimega -logfile (default: /tmp/mm-service.log)
#   FC_DIR   minimega -firecracker-dir (default: /var/lib/mmfc)
#
# Requirements: root, KVM, Open vSwitch, systemd 244 or later, and cgroup v2.

set -euo pipefail

if [[ $# -ne 1 ]]; then
    echo "usage: $0 <workdir>" >&2
    exit 2
fi

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root_dir="$(cd "${script_dir}/../.." && pwd)"

WORKDIR="$(cd "$1" && pwd)"
MM="${MM:-${root_dir}/bin/minimega}"
MM_BASE="${MM_BASE:-/tmp/mm}"
MM_LOG="${MM_LOG:-/tmp/mm-service.log}"
FC_DIR="${FC_DIR:-/var/lib/mmfc}"

KERNEL="${WORKDIR}/vmlinux"
QCOW2="${WORKDIR}/rootfs.qcow2"

UNIT=mmfc-test.service
CGROUP=/sys/fs/cgroup
VLAN=LAN
BRIDGE=mega_bridge
HOST_TAP=""

TMP="$(mktemp -d)"

# Set when the script starts the unit, so that cleanup stops only that unit.
STARTED=""

# The PIDs of the VMMs of the last launch.
VMMS=()

# shellcheck source=tests/firecracker/lib.sh
source "${script_dir}/lib.sh"

cleanup() {
    local rc=$?

    if [[ -n "$STARTED" ]]; then
        if [[ $rc -ne 0 ]]; then
            echo
            echo "==== ${UNIT}"
            systemctl status --no-pager "$UNIT" || true
            echo
            echo "==== last 50 lines of ${MM_LOG}"
            tail -n 50 "$MM_LOG" || true
        fi
        timeout 60 systemctl stop "$UNIT" 2>/dev/null || true
    fi

    rm -rf "$TMP"
    exit "$rc"
}
trap cleanup EXIT

unit_property() {
    systemctl show -p "$1" --value "$UNIT"
}

unit_stopped() {
    local s
    s="$(unit_property ActiveState)"
    [[ "$s" == inactive || "$s" == failed ]]
}

# proc_cgroup prints the cgroup v2 path of process $1.
proc_cgroup() {
    sed -n 's/^0:://p' "/proc/$1/cgroup"
}

# start_service starts the unit and waits for the command socket of minimega.
start_service() {
    STARTED=1
    timeout 30 systemd-run --quiet --collect --unit="$UNIT" \
        -p Delegate=yes -p KillMode=control-group -p TimeoutStopSec=5 \
        -p Restart=on-success -p LimitNOFILE=1024000 -p TasksMax=infinity \
        "$MM" -nostdin -force -base "$MM_BASE" -firecracker-dir "$FC_DIR" \
        -level debug -logfile "$MM_LOG" ||
        fail "systemd-run did not start ${UNIT}"

    if ! wait_for_quiet 60 mm_answers; then
        journalctl --no-pager -n 50 -u "$UNIT" >&2 || true
        fail "minimega does not answer 60s after the start of ${UNIT}"
    fi
}

# launch_vms launches and starts VMs svc1 to svc$1. It makes sure that each VMM
# is below the cgroup of the unit, and puts the PIDs of the VMMs in VMMS.
launch_vms() {
    local n=$1 i id main pid top cgroup

    base_config
    mm "vm config memory 128"
    mm "vm config net ${VLAN}"
    mm "vm launch firecracker svc[1-${n}]"
    for i in $(seq 1 "$n"); do
        wait_state "svc${i}" BUILDING 60
    done
    mm "vm start all"

    top="$(unit_property ControlGroup)"
    [[ "$top" == /*/"$UNIT" ]] || fail "${UNIT} has the cgroup '${top}'"
    main="$(unit_property MainPID)"
    cgroup="$(proc_cgroup "$main")"
    [[ "$cgroup" == "${top}/init" ]] || fail "minimega (${main}) is in ${cgroup}, not in ${top}/init"

    VMMS=()
    for i in $(seq 1 "$n"); do
        wait_state "svc${i}" RUNNING 30
        id="$(vm_id "svc${i}")"
        pid="$(vm_field "svc${i}" pid)"
        [[ "$pid" =~ ^[1-9][0-9]*$ ]] || fail "no PID for svc${i}: '${pid}'"
        cgroup="$(proc_cgroup "$pid")"
        [[ "$cgroup" == "${top}"/minimega-fc-*/"vm${id}" ]] ||
            fail "the VMM of svc${i} (${pid}) is in ${cgroup}, not below ${top}"
        VMMS+=("$pid")
        echo "svc${i} is RUNNING in ${cgroup}"
    done
}

path_gone() {
    [[ ! -e "$1" ]]
}

vmms_gone() {
    local pid
    for pid in "${VMMS[@]}"; do
        proc_gone "$pid" || return 1
    done
}

[[ $EUID -eq 0 ]] || fail "run $0 as root"
for f in "$MM" "$KERNEL" "$QCOW2"; do
    [[ -s "$f" ]] || fail "$f is missing or empty"
done
MM="$(readlink -f "$MM")"
[[ -d /run/systemd/system ]] || fail "systemd is not running"
[[ "$(stat -f -c %T "$CGROUP")" == cgroup2fs ]] || fail "${CGROUP} is not cgroup v2"
unit_stopped || fail "${UNIT} already runs"
if mm_answers; then
    fail "a minimega already runs with -base ${MM_BASE}"
fi

# ---------------------------------------------------------------------------
step "1. launch VMs in a service"

start_service
launch_vms 3

# ---------------------------------------------------------------------------
step "2. kill minimega"

top="$(unit_property ControlGroup)"
main="$(unit_property MainPID)"
# kill sends a PID of 0 to the process group of this script
[[ "$main" =~ ^[1-9][0-9]*$ ]] || fail "${UNIT} has no main PID: '${main}'"
kill -KILL "$main"
wait_for 30 "the VMMs of the killed minimega (${VMMS[*]}) are gone" vmms_gone
wait_for 30 "${UNIT} is not active" unit_stopped
wait_for 30 "the cgroup ${top} is gone" path_gone "${CGROUP}${top}"
if mm_answers; then
    fail "minimega runs again after SIGKILL, so this check proves nothing"
fi
if no_leftovers; then
    fail "the killed minimega left no host objects, so the next check proves nothing"
fi
echo "systemd stopped the VMMs. The killed minimega left these objects:"
leftovers

# ---------------------------------------------------------------------------
step "3. start the service again"

start_service
check_clean
launch_vms 1

# ---------------------------------------------------------------------------
step "4. stop the service"

timeout 60 systemctl stop "$UNIT" || fail "systemctl stop ${UNIT} failed, or did not end in 60s"
wait_for 30 "the VMMs of the stopped service (${VMMS[*]}) are gone" vmms_gone
wait_for 30 "${UNIT} is not active" unit_stopped
echo "the VMMs stopped with the service"

echo
echo "PASS: the Firecracker VMs stop with the minimega service"
