#!/bin/bash
#
# Install the packages that the tests need on an Ubuntu CI runner, and start
# Open vSwitch. The Test and Live Tests workflows run it. When a test needs a
# new command, add its package to PACKAGES and the command to COMMANDS.
#
# Run it as root, or as a user with sudo.

set -eo pipefail

SUDO=()
if [[ $(id -u) != 0 ]]; then
    SUDO=(sudo)
fi

PACKAGES=(
    build-essential    # cgo
    libpcap-dev        # gopacket
    bash
    cpio
    dnsmasq-base       # dnsmasq
    e2fsprogs          # mkfs.ext4
    fdisk              # sfdisk
    findutils          # find
    gzip               # gzip, zcat
    iproute2           # ip, tc
    kmod               # lsmod, modprobe
    mount
    openssh-client     # ssh-keygen
    openvswitch-switch # ovs-vsctl
    python3
    qemu-system-x86    # qemu-system-x86_64
    qemu-utils         # qemu-img, qemu-nbd
    util-linux         # blockdev, taskset
)

# The commands that the tests look up through the tool gate of internal/testenv.
COMMANDS=(
    bash blockdev cpio dnsmasq find gzip ip lsmod mkfs.ext4 modprobe mount
    ovs-vsctl python3 qemu-img qemu-nbd qemu-system-x86_64 sfdisk ssh-keygen
    taskset tc zcat
)

"${SUDO[@]}" apt-get update
"${SUDO[@]}" env DEBIAN_FRONTEND=noninteractive apt-get install -y "${PACKAGES[@]}"

if [[ -d /run/systemd/system ]]; then
    "${SUDO[@]}" systemctl start openvswitch-switch
else
    "${SUDO[@]}" /usr/share/openvswitch/scripts/ovs-ctl start
fi
"${SUDO[@]}" ovs-vsctl show

missing=()
for c in "${COMMANDS[@]}"; do
    command -v "$c" >/dev/null || missing+=("$c")
done
if [[ ${#missing[@]} -gt 0 ]]; then
    echo "ci-test-deps: missing commands: ${missing[*]}" >&2
    exit 1
fi
