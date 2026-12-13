# Minimal KVM command file for minimega.
#
# The daemon opens this file, so give an absolute path that exists where the
# daemon runs (inside the container, for Docker).
#   minimega -e read /path/to/minimal-kvm.mm check   # check the syntax only
#   minimega -e read /path/to/minimal-kvm.mm         # run it
# Add -base=<path> before -e when the daemon uses another base.
#
# ubuntu.qcow2 must be a bootable disk image under the -filepath of the daemon
# (default /tmp/minimega/files). Use an absolute path for an image elsewhere.

# One namespace for the experiment. Remove it all with: clear namespace example
namespace example

# vm config stays set between launches, so start from a known state.
clear vm config
vm config memory 1024
vm config vcpus 1
vm config disk ubuntu.qcow2
vm config net LAN

# vm launch makes the VM in the BUILDING state. vm start boots it.
vm launch kvm node1
vm start node1

.columns name,state vm info
