# minimega live integration test topology: the documentation group
#
# The documentation's example scripts launch their own VMs in their own
# namespaces (see docs_test.go). This file launches the VMs that the fragments
# of the user guide name.
#
# Requirements (staged by tests/live/run.sh):
#   - live/live.kernel and live/live.initrd in the files directory (-filepath)
#   - setup.sh for the programs and kernel modules that the examples need
#
# Remove everything it creates with:
#   clear namespace live

namespace live

ns queueing true

clear vm config
vm config kernel live/live.kernel
vm config initrd live/live.initrd
vm config append "console=tty1 live.dhcp=0"
vm config memory 384

vm config net lan

# the articles about vnc and cc
vm launch kvm desktop
vm launch kvm kiosk
vm launch kvm client0
vm launch kvm server
vm launch kvm webserver
vm launch kvm workstation

vm launch
vm start all
