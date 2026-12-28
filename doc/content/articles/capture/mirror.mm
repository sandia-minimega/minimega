# Two VMs talk on "lan". A third VM receives a copy of everything that the
# first VM sends and receives.
vm config kernel miniccc.kernel
vm config initrd miniccc.initrd
# 3072 MB: the image unpacks into RAM, and 2048 MB is not enough
vm config memory 3072
vm config net lan
vm launch kvm vm-A
vm launch kvm vm-B

# The monitor needs a port on the same bridge. VLAN 0 gives it a port with
# no tag.
vm config net 0
vm launch kvm monitor
vm start all

# Address vm-A and vm-B through the cc channel. The image contains miniccc.
cc filter name=vm-A
cc exec ip addr add 10.0.0.1/24 dev eth0
cc filter name=vm-B
cc exec ip addr add 10.0.0.2/24 dev eth0
clear cc filter

# Mirror interface 0 of vm-A to interface 0 of monitor.
tap mirror vm-A 0 monitor 0
