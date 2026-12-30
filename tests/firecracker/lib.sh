# shellcheck shell=bash
#
# Helpers for smoke.sh and service.sh. Before sourcing this file they set MM,
# MM_BASE, FC_DIR, KERNEL, QCOW2, BRIDGE, HOST_TAP, and TMP (a temporary
# directory).

# Timeout in seconds for one minimega command.
MM_TIMEOUT=300

fail() {
    echo "FAIL: $*" >&2
    exit 1
}

step() {
    echo
    echo "==== $*"
}

# mm runs one minimega command. minimega -e exits 0 even when the command
# fails, so mm returns 1 when the error output has an "Error (host)" line.
mm() {
    local rc=0
    local out

    out="$(timeout "$MM_TIMEOUT" "$MM" -base "$MM_BASE" -e "$*" 2>"${TMP}/mm.err")" || rc=$?
    if [[ $rc -eq 124 ]]; then
        echo "minimega command timed out after ${MM_TIMEOUT}s: $*" >&2
        return 1
    fi
    if [[ $rc -ne 0 ]] || grep -q 'Error (' "${TMP}/mm.err"; then
        [[ -n "$out" ]] && printf '%s\n' "$out" >&2
        cat "${TMP}/mm.err" >&2
        echo "minimega command failed: $*" >&2
        return 1
    fi

    [[ -n "$out" ]] && printf '%s\n' "$out"
    return 0
}

# vm_field prints vm info column $2 of VM $1.
vm_field() {
    mm ".annotate false .headers false .csv true .columns $2 .filter name=$1 vm info" | head -n 1 | tr -d '[:space:]'
}

vm_id() {
    local id
    id="$(vm_field "$1" id)"
    [[ "$id" =~ ^[0-9]+$ ]] || fail "no VM ID for $1: '$id'"
    echo "$id"
}

state_is() {
    [[ "$(vm_field "$1" state 2>/dev/null)" == "$2" ]]
}

# wait_for retries a command every second until it succeeds, and fails the
# test after $1 seconds. $2 says what it is waiting for.
wait_for() {
    local timeout=$1 desc=$2
    shift 2

    local deadline=$((SECONDS + timeout))
    until "$@"; do
        if ((SECONDS >= deadline)); then
            fail "timed out after ${timeout}s waiting for: $desc"
        fi
        sleep 1
    done
}

wait_state() {
    local name=$1 state=$2 timeout=$3
    if ! wait_for_quiet "$timeout" state_is "$name" "$state"; then
        echo "vm info for ${name}:" >&2
        mm ".filter name=${name} vm info" >&2 || true
        fail "${name} is not ${state} after ${timeout}s (state: $(vm_field "$name" state || true))"
    fi
}

# wait_for_quiet is wait_for, but returns 1 on timeout and has no description.
wait_for_quiet() {
    local timeout=$1
    shift

    local deadline=$((SECONDS + timeout))
    until "$@"; do
        if ((SECONDS >= deadline)); then
            return 1
        fi
        sleep 1
    done
}

base_config() {
    mm "clear vm config"
    mm "vm config vcpus 1"
    mm "vm config memory 256"
    mm "vm config kernel ${KERNEL}"
    mm "vm config append root=/dev/vda"
    mm "vm config disk ${QCOW2}"
    mm "vm config snapshot true"
    mm "vm config backchannel false"
}

# leftovers prints a line for each kind of host object that Firecracker VMs
# left behind.
leftovers() {
    local ns dm port
    ns="$(ip netns list | awk '{print $1}' | grep '^mm-fc-' || true)"
    [[ -z "$ns" ]] || echo "netns: ${ns//$'\n'/ }"

    dm="$(dmsetup ls 2>/dev/null | awk '{print $1}' | grep '^mm-fc-' || true)"
    [[ -z "$dm" ]] || echo "device-mapper targets: ${dm//$'\n'/ }"

    if [[ -d "${FC_DIR}/vm" ]] && [[ -n "$(find "${FC_DIR}/vm" -mindepth 1 -maxdepth 1)" ]]; then
        echo "instance directories: $(find "${FC_DIR}/vm" -mindepth 1 -maxdepth 1 | tr '\n' ' ')"
    fi

    if [[ -d "${FC_DIR}/jail" ]] && [[ -n "$(find "${FC_DIR}/jail" -mindepth 2 -maxdepth 2)" ]]; then
        echo "jails: $(find "${FC_DIR}/jail" -mindepth 2 -maxdepth 2 | tr '\n' ' ')"
    fi

    local loops
    loops="$(losetup -a | grep -F "${FC_DIR}/" || true)"
    [[ -z "$loops" ]] || echo "loop devices: ${loops//$'\n'/ }"

    local cgroups
    cgroups="$(find /sys/fs/cgroup -type d -path '*/minimega-fc-*/vm*' 2>/dev/null || true)"
    [[ -z "$cgroups" ]] || echo "cgroups: ${cgroups//$'\n'/ }"

    port="$(ovs-vsctl list-ports "$BRIDGE" 2>/dev/null | grep -vx "$HOST_TAP" || true)"
    [[ -z "$port" ]] || echo "OVS ports on ${BRIDGE}: ${port//$'\n'/ }"
}

no_leftovers() {
    [[ -z "$(leftovers)" ]]
}

check_clean() {
    if ! wait_for_quiet 30 no_leftovers; then
        leftovers >&2
        fail "flushed VMs left host objects behind"
    fi
    echo "no netns, device-mapper targets, instance directories, jails, loop devices, cgroups, or OVS ports left"
}

# proc_gone returns 0 when process $1 is gone, or is a zombie with no other
# threads. A zombie that still has threads can hold files open.
proc_gone() {
    local s
    s="$(awk '/^State:/ {s = $2} /^Threads:/ {n = $2} END {if (s != "Z" || n > 1) print s}' "/proc/$1/status" 2>/dev/null || true)"
    [[ -z "$s" ]]
}

mm_answers() {
    timeout 10 "$MM" -base "$MM_BASE" -e version >/dev/null 2>&1
}
