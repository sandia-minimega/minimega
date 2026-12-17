# minimega live test topology for the Python API smoke tests
#
# Three KVM VMs with no network interfaces: miniccc talks to minimega over the
# virtio-serial "cc" port, so the tests need neither Open vSwitch nor VLANs.
# tests/live/python drives the experiment with the minimega Python package.
#
#   py-1, py-2  tag role=web
#   py-3        tag role=db, one extra virtio-serial port (virtio-serial0)
#
# Requirements (staged by tests/live/run.sh):
#   - live.kernel and live.initrd in the minimega files directory (-filepath),
#     under live/
#
# Load it with:
#   mm read /tmp/minimega/files/live/topology.mm
#
# Remove everything it creates with:
#   clear namespace live

namespace live

clear vm config
vm config kernel live/live.kernel
vm config initrd live/live.initrd
vm config memory 384
vm config vcpus 1
vm config snapshot true

vm config tags role web
vm config append live.hostname=py-1
vm launch kvm py-1
vm config append live.hostname=py-2
vm launch kvm py-2

vm config tags role db
vm config virtio-ports 1
vm config append live.hostname=py-3
vm launch kvm py-3

vm start all
