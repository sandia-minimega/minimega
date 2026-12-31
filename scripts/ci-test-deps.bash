#!/bin/bash
#
# Install the packages that the tests need on an Ubuntu CI runner, and start
# Open vSwitch. The Build Binaries, Test, and Live Tests workflows run it. When a
# test needs a new command, add its package to PACKAGES and the command to
# COMMANDS.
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
    dosfstools         # mkfs.fat
    e2fsprogs          # mkfs.ext4
    fdisk              # sfdisk
    findutils          # find
    gzip               # gzip, zcat
    iproute2           # ip, tc
    iptables
    iputils-ping       # ping
    isc-dhcp-client    # dhclient
    kmod               # lsmod, modprobe
    mount
    openssh-client     # ssh-keygen
    openvswitch-switch # ovs-vsctl
    python3
    qemu-system-x86    # qemu-system-x86_64
    qemu-utils         # qemu-img, qemu-nbd
    util-linux         # blockdev, nsenter, taskset, unshare
)

# The commands that the tests look up through the tool gate of internal/testenv.
COMMANDS=(
    bash bird bird6 blockdev cat cp cpio dhclient dnsmasq find gzip ip ip6tables
    ip6tables-restore iptables iptables-restore ls lsmod mkfs.ext4 mkfs.fat
    modprobe mount nsenter ovs-vsctl ping python3 qemu-img qemu-nbd
    qemu-system-x86_64 sfdisk sh sleep ssh-keygen taskset tc umount unshare zcat
)

"${SUDO[@]}" apt-get update
"${SUDO[@]}" env DEBIAN_FRONTEND=noninteractive apt-get install -y "${PACKAGES[@]}"

# The router images have BIRD 1.x, which Ubuntu releases after 24.04 do not
# package. Extract only the two programs: the package would start services.
echo "deb [signed-by=/usr/share/keyrings/ubuntu-archive-keyring.gpg] http://archive.ubuntu.com/ubuntu noble universe" |
    "${SUDO[@]}" tee /etc/apt/sources.list.d/noble-bird.list >/dev/null
"${SUDO[@]}" apt-get update
bird=$(mktemp -d)
(cd "$bird" && apt-get download bird/noble && dpkg-deb -x bird_*.deb .)
"${SUDO[@]}" install -m 755 "$bird/usr/sbin/bird" "$bird/usr/sbin/bird6" /usr/local/sbin/
"${SUDO[@]}" rm /etc/apt/sources.list.d/noble-bird.list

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
