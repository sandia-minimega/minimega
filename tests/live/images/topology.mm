# minimega live integration test topology: the images group
#
# The examples of this group launch their own VMs in their own namespaces (see
# images_test.go). This file boots one VM from the disk image that setup.sh
# built with "vmbetter -disk".
#
# Requirements (staged by tests/live/images/setup.sh):
#   - client.qc2 in the files directory (-filepath)
#
# Remove everything it creates with:
#   clear namespace live

namespace live

clear vm config
vm config disks client.qc2
vm config memory 512

vm launch kvm disk
vm start disk
