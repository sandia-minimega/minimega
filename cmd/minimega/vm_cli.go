// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

var vmCLIHandlers = []minicli.Handler{
	{ // vm info
		HelpShort: "print information about VMs",
		HelpLong: `
Print information about VMs in tabular form. The .filter and .columns commands
can be used to subselect a set of rows and/or columns. See the help pages for
.filter and .columns, respectively, for their usage. Columns returned by VM
info include:

- id*        : the VM ID, as an integer
- name*      : the VM name, if it exists
- state*     : one of (building, running, paused, quit, error)
- uptime     : amount of time since the VM was launched
- type*      : one of (kvm, container, android, firecracker)
- uuid*      : QEMU system uuid
- cc_active* : true if a miniccc client for the VM is connected (see cc clients)
- vcpus      : the number of allocated CPUs
- memory     : allocated memory, in megabytes
- snapshot   : true if the VM runs in snapshot mode
- vlan*      : vlan alias and ID, or disconnected
- bridge     : bridge name
- tap        : tap name
- mac        : mac address
- ip         : IPv4 address
- ip6        : IPv6 address
- qos        : quality-of-service constraints on network interfaces
- qinq       : taps and bonds that use QinQ, with the outer vlan ID
- bond       : network bonds, with the taps of each bond
- tags       : any additional information attached to the VM

Additional fields are available for KVM-based VMs:

- append        : kernel command line string
- cdrom         : cdrom image
- disks         : disk images
- kernel        : kernel image
- initrd        : initrd image
- save          : state file that the VM starts from
- pid           : pid of qemu process
- serial-ports  : number of serial ports
- virtio-ports  : virtio ports, as a number or as port names
- vnc_port      : port for VNC shim
- usb-use-xhci  : usb controller (true = xhci; false = ehci)
- tpm-socket	: path of emulated tpm socket
- bidirectional-copy-paste : true if VNC clipboard text goes to qemu-vdagent
- vga           : graphics card that QEMU emulates (for example, std or virtio)

Additional fields are available for container-based VMs:

- filesystem   : root filesystem for the container
- hostname     : hostname of the container
- init	       : process to invoke as init
- preinit      : process to invoke at container launch before isolation
- pid          : pid of container's init process
- fifo         : number of fifo devices
- volume       : volumes mounted in the container
- console_port : port for console shim

Additional fields are available for Android VMs:

- android_avd          : Android Virtual Device name
- android_console_port : Android emulator console port (auto-assigned; hint via android-console-base-port)
- android_adb_port     : Android emulator adb port (console port + 1)
- android_serial       : adb serial name, e.g. emulator-5554
- pid                  : pid of Android emulator process
- android_grpc_port    : Android emulator gRPC control port (auto-assigned; hint via android-grpc-base-port)

Additional fields are available for Firecracker VMs:

- append : kernel command line string
- disks  : disk images
- kernel : kernel image
- initrd : initrd image
- pid    : pid of the Firecracker VMM process

For Firecracker VMs, vnc_port is empty.

The optional summary flag limits the columns to those denoted with a '*'.

Examples:

Display a list of all IPs for all VMs:
	.columns ip,ip6 vm info

Display information about all VMs:
	vm info`,
		Patterns: []string{
			"vm info [summary,]",
		},
		Call: wrapBroadcastCLI(cliVMInfo),
	},
	{ // vm launch
		HelpShort: "launch virtual machines in a paused state",
		HelpLong: `
Launch virtual machines in a paused state, using the parameters defined leading
up to the launch command. Any changes to the VM parameters after launching will
have no effect on launched VMs.

When you launch a VM, you supply the type of VM in the launch command. The
supported VM types are:

- kvm : QEMU-based vms
- container: Linux containers
- android : Android emulator-based VMs
- firecracker : Firecracker microVM under the jailer (minifire)

If you supply a name instead of a number of VMs, one VM with that name will be
launched. You may also supply a range expression to launch VMs with a specific
naming scheme:

	vm launch kvm foo[0-9]

Note: VM names cannot be integers or reserved words (e.g. "all").

A VM name usually becomes the host name of the guest. Use a valid host name
(RFC 1123): one or more labels separated by dots, where each label
has 1 to 63 letters, digits and hyphens and does not start or end with a
hyphen. The full name has 2 to 253 characters. For example, "web-1", "a.b" and
"web1.example.com" are valid, and "a", "web_1", "-web" and "web." are not.
minimega rejects a name with characters other than letters, digits, hyphens,
underscores and dots. For another name that is not a valid host name, minimega
launches the VM with a warning. minimega 4.0.0 will reject these names.
Namespace names are not host names, so this rule does not apply to them.

Host names are not case-sensitive (RFC 4343). Thus, minimega warns about a new
VM name that differs only in letter case from another VM name in the
namespace, such as "WEB1" and "web1". minimega 4.0.0 will reject such a name.

Users may specify a saved config explicitly rather than use the current one, for
example:

	vm config save endpoint
	[other commands]
	vm launch kvm 5 endpoint

If queueing is enabled (see "ns"), VMs will be queued for launching until "vm
launch" is called with no additional arguments. This allows the scheduler to
better allocate resources across the cluster. With queueing, minimega checks
the names and UUIDs of the queued VMs against the VMs in the namespace when the
queue launches.

Android VMs use host-side emulator console/ADB port pairs. minimega currently
uses 64 valid port pairs per host, so each host can run at most 64 Android VMs
concurrently, and fewer if some of those ports are already in use.`,
		Patterns: []string{
			"vm launch",
			"vm launch <kvm,> <name or count> [config]",
			"vm launch <container,> <name or count> [config]",
			"vm launch <android,> <name or count> [config]",
			"vm launch <firecracker,> <name or count> [config]",
		},
		Call: wrapSimpleCLI(cliVMLaunch),
	},
	{ // vm kill
		HelpShort: "kill running virtual machines",
		HelpLong: `
Kill one or more running virtual machines. See "vm start" for a full
description of allowable targets.`,
		Patterns: []string{
			"vm <kill,> <vm target>",
		},
		Call:    wrapVMTargetCLI(cliVMApply),
		Suggest: wrapVMSuggest(VM_ANY_STATE, true),
	},
	{ // vm start
		HelpShort: "start paused virtual machines",
		HelpLong: fmt.Sprintf(`
Start one or more paused virtual machines. VMs may be selected by name, range, or
wildcard. For example,

To start vm foo:

		vm start foo

To start vms foo and bar:

		vm start foo,bar

To start vms foo0, foo1, foo2, and foo5:

		vm start foo[0-2,5]

There is also a wildcard (%[1]s) which allows the user to specify all VMs:

		vm start %[1]s

Note that including the wildcard in a list of VMs results in the wildcard
behavior (although a message will be logged).

Calling "vm start" on a specific list of VMs will cause them to be started if
they are in the building, paused, quit, or error states. When used with the
wildcard, only vms in the building or paused state will be started.`, Wildcard),
		Patterns: []string{
			"vm <start,> <vm target>",
		},
		Call:    wrapVMTargetCLI(cliVMApply),
		Suggest: wrapVMSuggest(^VM_RUNNING, true),
	},
	{ // vm stop
		HelpShort: "stop/pause virtual machines",
		HelpLong: `
Stop one or more running virtual machines. See "vm start" for a full
description of allowable targets.

Calling stop will put VMs in a paused state. Use "vm start" to restart them.`,
		Patterns: []string{
			"vm <stop,> <vm target>",
		},
		Call:    wrapVMTargetCLI(cliVMApply),
		Suggest: wrapVMSuggest(VM_RUNNING, true),
	},
	{ // vm flush
		HelpShort: "discard information about quit or failed VMs",
		HelpLong: `
Flush one or more virtual machines. Discard information about VMs that
have either quit or encountered an error. This will remove VMs with a state of
"quit" or "error" from vm info. Names of VMs that have been flushed may be
reused.

Note running without arguments results in the same behavior as using the "all"
target. See "vm start" for a full description of allowable targets.`,
		Patterns: []string{
			"vm <flush,>",
			"vm <flush,> <vm target>",
		},
		Call:    wrapBroadcastCLI(cliVMApply),
		Suggest: wrapVMSuggest((VM_QUIT | VM_ERROR), true),
	},
	{ // vm hotplug
		HelpShort: "add and remove USB drives",
		HelpLong: `
Add and remove USB drives to a launched VM.

To view currently attached media, call vm hotplug with the 'show' argument and
a VM name. To add a device, use the 'add' argument followed by the VM
name, and the name of the file to add. For example, to add foo.img to VM foo:

	vm hotplug add foo foo.img

The add command will assign a disk ID, shown in "vm hotplug". The optional
parameter allows you to specify whether the drive will appear on the 1.1 or 2.0
USB bus. For USB 1.1:

	vm hotplug add foo foo.img 1.1

For USB 2.0:

	vm hotplug add foo foo.img 2.0

To remove media, use the 'remove' argument with the VM name and the disk ID.
For example, to remove the drive added above, named 0:

	vm hotplug remove foo 0

To remove all hotplug devices, use ID "all" for the disk ID.

Firecracker VMs do not support vm hotplug. For a Firecracker VM that you name
in the target, vm hotplug returns an error. A wildcard target skips Firecracker
VMs.

See "vm start" for a full description of allowable targets.`,
		Patterns: []string{
			"vm hotplug",
			"vm hotplug <add,> <vm target> <filename> [version]",
			"vm hotplug <add,> <vm target> <filename> serial <serial> [version]",
			"vm hotplug <remove,> <vm target> <disk id or all>",
		},
		Call:    wrapVMTargetCLI(cliVMHotplug),
		Suggest: wrapVMSuggest(VM_ANY_STATE, true),
	},
	{ // vm net
		HelpShort: "add, disconnect, or move network connections",
		HelpLong: `
Add, disconnect, or move existing network connections for one or more VMs. See "vm
start" for a full description of allowable targets.

To add a network connection, you can specify the same options as you do when you add
connections via vm config when launching VMs. See "vm config net" for more details.

You will need to specify the VLAN of which the interface is a member. Optionally, you may
specify the bridge the interface will be connected on. You may also specify a MAC address for
the interface. Finally, you may also specify the network device for qemu to use. By default,
"e1000" is used for KVM and "virtio-net-pci" is used for Android VMs. The order is:

	<bridge>,<VLAN>,<MAC>,<driver>

So to add an interface to a vm called vm-0 that is a member of VLAN 100, with a specified MAC
address, you can use:

	vm net add vm-0 100,00:00:00:00:00:00

Network connections are indicated by their position in vm net (same order in vm
info) and are zero indexed. For example, to disconnect the first network
connection from a VM named vm-0:

	vm net disconnect vm-0 0

To disconnect the second interface:

	vm net disconnect vm-0 1

To move a connection, specify the interface number, the new VLAN tag and
optional bridge:

	vm net vm-0 0 100 mega_bridge

If the bridge name is omitted, the interface will be reconnected to the same
bridge that it is already on. If the interface is not connected to a bridge, it
will be connected to the default bridge, "mega_bridge".

For Android VMs, vm net connect/disconnect operates on the host-side minimega
tap attached to the Android Emulator backend NIC. It does not configure Android
guest IP addresses, policy routing, or firewall rules.

For runtime Android NIC hot-add, the host-side tap and QEMU device are added by
minimega, but the Android guest may not automatically enumerate the new PCI
device. A guest-side PCI rescan and interface configuration may be required,
for example writing 1 to /sys/bus/pci/rescan and then configuring the new
interface.

To create a bond comprised of two or more interfaces on a VM, use 'vm net bond'.
For example, to create an 'active-backup' bond with interfaces 1 and 2 on VM foo
with LACP set to active:

	vm net bond foo 1,2 active-backup active

There are three bond modes supported: active-backup, balance-slb, and
balance-tcp, and three LACP modes supported: active, passive, and off. To
disable the bond if LACP negotiation fails instead of falling back to
active-backup mode, provide the 'no-lacp-fallback' option.

Bonds can also be configured in "dot1q-tunnel" mode (QinQ) in OVS with the
"qinq" option. If configured in "dot1q-tunnel" mode, the outer VLAN tag will be
set to the VLAN the bonded interfaces originally belonged to. Note that a bond
will also be configured in "dot1q-tunnel" mode if at least one of the bonded
interfaces was configured in "dot1q-tunnel" mode, even without the "qinq"
option.

For Firecracker VMs, vm net connect and disconnect operate on the host end of
the veth pair of the NIC. vm net add and vm net bond return an error for
Firecracker VMs: Firecracker VMs get all their NICs at launch, and do not
support bonds.`,
		Patterns: []string{
			"vm net <add,> <vm target> [netspec]...",
			"vm net <connect,> <vm target> <tap position> <vlan> [bridge]",
			"vm net <disconnect,> <vm target> <tap position>",
			"vm net <bond,> <vm target> <interface indexes> <active-backup,balance-slb,balance-tcp> <active,passive,off> [qinq,]",
			"vm net <bond,> <vm target> <interface indexes> <active-backup,balance-slb,balance-tcp> <active,passive,off> name <name> [qinq,]",
			"vm net <bond,> <vm target> <interface indexes> <active-backup,balance-slb,balance-tcp> <active,passive> <no-lacp-fallback,> [qinq,]",
			"vm net <bond,> <vm target> <interface indexes> <active-backup,balance-slb,balance-tcp> <active,passive> <no-lacp-fallback,> name <name> [qinq,]",
		},
		Call: wrapVMTargetCLI(cliVMNetMod),
		Suggest: wrapSuggest(func(ns *Namespace, val, prefix string) []string {
			if val == "vm" {
				return cliVMSuggest(ns, prefix, VM_ANY_STATE, false)
			} else if val == "vlan" {
				return cliVLANSuggest(ns, prefix)
			} else if val == "bridge" {
				return cliBridgeSuggest(ns, prefix)
			}
			return nil
		}),
	},
	{ // vm qmp
		HelpShort: "issue a JSON-encoded QMP command",
		HelpLong: `
Issue a JSON-encoded QMP command. This is a convenience function for accessing
the QMP socket of a VM via minimega. vm qmp takes two arguments, a VM name,
and a JSON string, and returns the JSON encoded response. For example:

	vm qmp 0 '{ "execute": "query-status" }'
	{"return":{"running":false,"singlestep":false,"status":"prelaunch"}}`,
		Patterns: []string{
			"vm qmp <vm name> <qmp command>",
		},
		Call:    wrapVMTargetCLI(cliVMQmp),
		Suggest: wrapVMSuggest(VM_ANY_STATE, false),
	},
	{ // vm serial
		HelpShort: "read a bounded snapshot from a VM serial port",
		HelpLong: `
Connect to a VM's QEMU serial socket and return output for a bounded interval.
This is intended for firmware and recovery consoles that do not expose VNC.
The default port is 0, the default read interval is 750 milliseconds, and the
default output limit is 65536 bytes. The maximum interval is 5000 milliseconds
and the maximum output is 1048576 bytes.

Examples:

	vm serial freertos
	vm serial freertos 0 1500 131072

Firecracker VMs have one serial port, port 0. For a Firecracker VM, vm serial
returns the last part of the console log of the VM, with the output limit as
its size. The default size is 64 KiB. The read interval has no effect. Other
port numbers are an error.`,
		Patterns: []string{
			"vm serial <vm name>",
			"vm serial <vm name> <port>",
			"vm serial <vm name> <port> <milliseconds>",
			"vm serial <vm name> <port> <milliseconds> <bytes>",
		},
		Call:    wrapVMTargetCLI(cliVMSerial),
		Suggest: wrapVMSuggest(VM_ANY_STATE, false),
	},
	{ // vm screenshot
		HelpShort: "take a screenshot of a running vm",
		HelpLong: `
Take a screenshot of the framebuffer of a running VM. The screenshot is saved
in PNG format as "screenshot.png" in the VM's runtime directory (by default
/tmp/minimega/<vm id>/screenshot.png).

An optional argument sets the maximum dimensions in pixels, while keeping the
aspect ratio. For example, to set either maximum dimension of the output image
to 100 pixels:

	vm screenshot foo 100

The screenshot can be saved elsewhere like this:

        vm screenshot foo file /tmp/foo.png

You can also specify the maximum dimension:

        vm screenshot foo file /tmp/foo.png 100`,
		Patterns: []string{
			"vm screenshot <vm name> [maximum dimension]",
			"vm screenshot <vm name> file <filename> [maximum dimension]",
		},
		Call:    wrapVMTargetCLI(cliVMScreenshot),
		Suggest: wrapVMSuggest(VM_ANY_STATE, false),
	},
	{ // vm save
		HelpShort: "write VM state (e.g., memory) and disk to file",
		HelpLong: `
Save runtime state and disk of a VM to files, which can later be booted with 'vm config
state ...' and 'vm config disk ...', respectively. The state file will likely have a
dependency with the corresponding disk snapshot image.

State/RAM and disk files are written to the files directory based on the name of the VM
or as specified with <filename>.
State files will have ".state" appended to filename, while drive(s) will have ".hdd" appended to the
filename provided. If no filename is provided, the state and disk image will be saved in the default
"files" directory within the "saved" directory.
On success, a call to 'vm save' a VM will return immediately. You can check the
status of in-flight saves by invoking 'vm save' with no arguments.

Note: This will overwrite any prior saved files. A save of a Firecracker VM
fails when it would replace a writable disk of that VM.

For a Firecracker VM, the VM must be in the running or paused state. minimega
pauses the VM, Firecracker writes a full snapshot, and minimega copies the
writable disks. The VM stays paused, as a KVM VM does after vm save. Use "vm
start" to resume it. minimega then writes these files in the background, each
to a temporary name that it renames into place:

- <filename>.state: the Firecracker state file
- <filename>.mem: the guest memory, as large as the memory of the VM
- <filename>.hdd: disk 0 if it is writable, raw. Other writable disks go to
  <filename>.hdd<N>, where N is the disk index, and the scratch disk goes to
  <filename>.scratch.
- <filename>.json: the VM type, the Firecracker and snapshot format versions,
  the host CPU model and kernel, the vCPUs, the memory, the devices, the NIC
  MACs, and the memory regions. minimega writes it last.

minimega does not copy a disk with option ro. <filename>.json records its
path. The snapshot resets the vsock connections of the guest, so cc commands,
file transfers, and tunnels in progress fail. Only one save to a filename can
run at a time. A clone that does not have its identity cannot be saved.

To restore a Firecracker VM, use the same vm config as the saved VM, set "vm
config firecracker-snapshot <filename>", and then use "vm launch firecracker".
In "vm config disk", keep the disk order and each ro disk, and replace each
writable disk with its saved file. See "vm config firecracker-snapshot" for
the limits. A KVM VM cannot load a Firecracker snapshot, and a Firecracker VM
cannot load a KVM snapshot.

Note: vm save is supported for KVM and Firecracker VMs. Android VM save is not
supported because Android Emulator snapshot/AVD state is managed separately
from minimega's KVM migration state. For other VM types, vm save returns the
error "vm save is not supported for "<name>" (type <type>)". The old names vm
snapshot and vm migrate do the same as vm save.`,
		Patterns: []string{
			"vm save",
			"vm save <vm name>",
			"vm save <vm name> <filename>",
		},
		Call:    wrapVMTargetCLI(cliVMSave),
		Suggest: wrapVMSuggest(VM_ANY_STATE, false),
	},
	{ // **DEPRECATED** vm snapshot
		HelpShort: "**DEPRECATED**: Use 'vm save' - write VM state and disk to file",
		HelpLong: `
**DEPRECATED**: Use 'vm save' - Write VM state (migrate) and disk to file, which can later be booted with 'vm config
migrate ...' and 'vm config disk ...', respectively.
Saved migrate and disk files are written to the files directory as specified with
-filepath. On success, a call to snapshot a VM will return immediately. You can
check the status of in-flight snapshots by invoking vm snapshot with no arguments.`,
		Patterns: []string{
			"vm snapshot",
			"vm snapshot <vm name> <state filename> <disk filename>",
		},
		Call:    wrapVMTargetCLI(cliVMSave),
		Suggest: wrapVMSuggest(VM_ANY_STATE, false),
	},
	{ // **DEPRECATED** vm migrate
		HelpShort: "**DEPRECATED**: Use 'vm save' - write VM state to disk",
		HelpLong: `
**DEPRECATED**: Use 'vm save' - Migrate runtime state of a VM to disk, which can later
be booted with vm config migrate.
Migration files are written to the files directory as specified with -filepath.
On success, a call to migrate a VM will return immediately. You can check the
status of in-flight migrations by invoking vm migrate with no arguments.`,
		Patterns: []string{
			"vm migrate",
			"vm migrate <vm name> <filename>",
		},
		Call:    wrapVMTargetCLI(cliVMSave),
		Suggest: wrapVMSuggest(VM_ANY_STATE, false),
	},
	{ // vm shutdown
		HelpShort: "ask the guest of running VMs to shut down",
		HelpLong: `
Ask the guest of one or more running VMs to shut down. See "vm start" for a
full description of allowable targets.

The command returns immediately. The guest decides when to power off or
reboot, and it can ignore the request. Use "vm info" to see the VM state.

For KVM VMs, minimega sends the QMP command system_powerdown, which is an ACPI
power button event.

For Firecracker VMs, minimega sends Ctrl-Alt-Del. Firecracker has no ACPI
power-off, so the guest reboots. With reboot=k, the reboot stops the VMM and
the VM goes to the quit state. The guest kernel must have CONFIG_SERIO_I8042
and CONFIG_KEYBOARD_ATKBD.

Other VM types do not support vm shutdown.`,
		Patterns: []string{
			"vm shutdown <vm target>",
		},
		Call:    wrapVMTargetCLI(cliVMShutdown),
		Suggest: wrapVMSuggest(VM_RUNNING, true),
	},
	{ // vm reset-disk
		HelpShort: "build the disks of quit Firecracker VMs again",
		HelpLong: `
Build the disks of one or more Firecracker VMs again from their configuration,
the same way that "vm launch" built them. The VM must be in the quit or error
state. The next "vm start" boots the new disks. After a failed restore, it
copies the disks of the snapshot again and loads the snapshot. All changes that
the guest made to its disks are lost. See "vm start" for a full description of allowable
targets.

If the configuration has "vm config inject" entries, minimega injects the
files again.

The VM must have snapshot true. With snapshot false, the disk is the shared
source image, and vm reset-disk returns an error.

Other VM types do not support vm reset-disk.`,
		Patterns: []string{
			"vm reset-disk <vm target>",
		},
		Call:    wrapVMTargetCLI(cliVMResetDisk),
		Suggest: wrapVMSuggest(VM_QUIT|VM_ERROR, true),
	},
	{ // vm export-disk
		HelpShort: "write the disk of a Firecracker VM to a file",
		HelpLong: `
Write the first disk of a Firecracker VM to a qcow2 or raw image file. The
default format is qcow2. The VM must be in the running, paused, or quit state.

A relative destination path is relative to the files directory (-filepath).
minimega creates the parent directories. The destination must not exist.

For a running VM, minimega pauses the VM, takes a fast copy of the disk, and
resumes the VM. The log shows the pause duration. A fast copy is possible only
when the disk is a device-mapper snapshot or -firecracker-dir supports
reflink. Otherwise, minimega refuses the export of a running VM. Pause or stop
the VM first. The result is
crash-consistent: data that the guest did not write to its disk is not in the
image.

The command returns after the copy. minimega then writes the image in the
background. To see the progress of the exports, use vm export-disk with no
arguments. The output has the same columns and status values as "vm save"
with no arguments. For qcow2, the complete column is the percent that
"qemu-img convert -p" reports. For raw, it is the percent of the disk that is
copied.

Only one export of a VM can run at a time.

Other VM types do not support vm export-disk.`,
		Patterns: []string{
			"vm export-disk",
			"vm export-disk <vm name> <dst> [raw,qcow2]",
		},
		Call:    wrapVMTargetCLI(cliVMExportDisk),
		Suggest: wrapVMSuggest(VM_RUNNING|VM_PAUSED|VM_QUIT, false),
	},
	{ // vm cdrom
		HelpShort: "eject or change an active VM's cdrom",
		HelpLong: `
Eject or change an active VM's cdrom image.

Eject VM 0's cdrom:

        vm cdrom eject 0

Eject all VM cdroms:

        vm cdrom eject all

If the cdrom is "locked" by the guest, the force option can be used to override
the lock:

        vm cdrom eject 0 force

Change a VM to use a new ISO:

        vm cdrom change 0 /tmp/debian.iso

"vm cdrom change" ejects the current ISO, if there is one.

Firecracker VMs do not have a cdrom. For a Firecracker VM that you name in the
target, vm cdrom returns an error. A wildcard target skips Firecracker VMs.

See "vm start" for a full description of allowable targets.`,
		Patterns: []string{
			"vm cdrom <eject,> <vm target> [force,]",
			"vm cdrom <change,> <vm target> <path> [force,]",
		},
		Call:    wrapVMTargetCLI(cliVMCdrom),
		Suggest: wrapVMSuggest(VM_ANY_STATE, true),
	},
	{ // vm tag
		HelpShort: "display or set a tag for the specified VM",
		HelpLong: `
Display or set a tag for one or more virtual machines. See "vm start" for a
full description of allowable targets.

Tags are key-value pairs. A VM can have any number of tags associated with it.
They can be used to attach additional information to a virtual machine, for
example specifying a VM "group", or the correct rendering color for some
external visualization tool.

To set a tag "foo" to "bar" for VM 2:

        vm tag 2 foo bar

To read a tag:

        vm tag <vm target> <key or all>`,
		Patterns: []string{
			"vm tag <vm target> [key or all]",  // get
			"vm tag <vm target> <key> <value>", // set
		},
		Call:    wrapVMTargetCLI(cliVMTag),
		Suggest: wrapVMSuggest(VM_ANY_STATE, true),
	},
	{ // clear vm tag
		HelpShort: "remove tags from a VM",
		HelpLong: `
Clears one, many, or all tags from a virtual machine.

Clear the tag "foo" from VM 0:

        clear vm tag 0 foo

Clear the tag "foo" from all VMs:

        clear vm tag all foo

Clear all tags from VM 0:

        clear vm tag 0

Clear all tags from all VMs:

        clear vm tag all`,
		Patterns: []string{
			"clear vm tag",
			"clear vm tag <vm target> [tag]",
		},
		Call:    wrapVMTargetCLI(cliClearVMTag),
		Suggest: wrapVMSuggest(VM_ANY_STATE, true),
	},
	{ // clear vm net bond
		HelpShort: "remove net bonds from a VM",
		Patterns: []string{
			"clear vm net bond <vm target> [name]",
		},
		Call:    wrapVMTargetCLI(cliClearVMNetBond),
		Suggest: wrapVMSuggest(VM_ANY_STATE, true),
	},
	{ // vm top
		HelpShort: "view vm resource utilization",
		HelpLong: fmt.Sprintf(`
View system resource utilization per VM. This is measured from the host and may
differ from what is reported by the guest.

The optional duration specifies the length of the sampling window in seconds.
The command will block for at least this long while it measures usage. The
default duration is one second.

Returned columns include:
- name      : name of the VM
- namespace : namespace of the VM (when not in a namespace)
- virt      : virtual memory size (MB)
- res       : resident memory size (MB)
- shr       : shared memory size (MB)
- cpu       : host CPU usage (%%)
- vcpu      : guest CPU usage (%%) (KVM and Firecracker only)
- time      : total CPU time
- procs     : number of processes inspected (limited to %d)
- rx        : total received data rate (MB/s)
- tx        : total transmitted data rate (MB/s)`, ProcLimit),
		Patterns: []string{
			"vm top [duration]",
		},
		Call: wrapBroadcastCLI(cliVMTop),
	},
}

func init() {
	// Register these so we can serialize the VMs
	gob.Register(VMs{})
	gob.Register(&KvmVM{})
	gob.Register(&ContainerVM{})
	gob.Register(&AndroidVM{})
	gob.Register(&FirecrackerVM{})
}

func cliVMApply(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	switch {
	case c.BoolArgs["start"]:
		return ns.Start(c.StringArgs["vm"])
	case c.BoolArgs["stop"]:
		return ns.VMs.Stop(c.StringArgs["vm"])
	case c.BoolArgs["kill"]:
		return ns.VMs.Kill(c.StringArgs["vm"])
	case c.BoolArgs["flush"]:
		if len(c.StringArgs["vm"]) == 0 {
			return ns.VMs.FlushAll(ns.ccServer)
		} else {
			return ns.VMs.Flush(c.StringArgs["vm"], ns.ccServer)
		}
	}

	return unreachable()
}

func cliVMInfo(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	fields := vmInfo
	if c.BoolArgs["summary"] {
		fields = vmInfoLite
	}

	ns.VMs.Info(fields, resp)
	return nil
}

func cliVMCdrom(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	force := c.BoolArgs["force"]
	target := c.StringArgs["vm"]

	if c.BoolArgs["eject"] {
		return ns.VMs.Apply(target, func(vm VM, wild bool) (bool, error) {
			kvm, ok := vm.(*KvmVM)
			if !ok {
				return vmUnsupported(vm, wild, "vm cdrom")
			}

			err := kvm.EjectCD(force)
			if wild && err != nil && err.Error() == "no cdrom inserted" {
				// suppress error if more than one target
				err = nil
			}

			return true, err
		})
	} else if c.BoolArgs["change"] {
		f := c.StringArgs["path"]
		if _, err := os.Stat(f); os.IsNotExist(err) {
			return err
		}

		return ns.VMs.Apply(target, func(vm VM, wild bool) (bool, error) {
			kvm, ok := vm.(*KvmVM)
			if !ok {
				return vmUnsupported(vm, wild, "vm cdrom")
			}

			return true, kvm.ChangeCD(f, force)
		})
	}

	return unreachable()
}

func cliVMTag(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	target := c.StringArgs["vm"]

	key := c.StringArgs["key"]
	if key == "" {
		// If they didn't specify a key then they probably want all the tags
		// for a given VM
		key = Wildcard
	}

	value, write := c.StringArgs["value"]
	if write {
		if key == Wildcard {
			return errors.New("cannot assign to wildcard")
		}

		return ns.VMs.Apply(target, func(vm VM, wild bool) (bool, error) {
			vm.SetTag(key, value)

			return true, nil
		})
	}

	if key == Wildcard {
		resp.Header = []string{"name", "tag", "value"}
	} else {
		resp.Header = []string{"name", "value"}
	}

	// synchronizes appends to resp.Tabular
	var mu sync.Mutex

	return ns.VMs.Apply(target, func(vm VM, wild bool) (bool, error) {
		mu.Lock()
		defer mu.Unlock()

		name := vm.GetName()

		if key == Wildcard {
			for k, v := range vm.GetTags() {
				resp.Tabular = append(resp.Tabular, []string{
					name, k, v,
				})
			}

			return true, nil
		}

		// TODO: return false if tag not set?
		resp.Tabular = append(resp.Tabular, []string{
			name, vm.Tag(key),
		})

		return true, nil
	})
}

func cliClearVMTag(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	// Get the specified tag name or use Wildcard if not provided
	key, ok := c.StringArgs["tag"]
	if !ok {
		key = Wildcard
	}

	// Get the specified VM target or use Wildcard if not provided
	target, ok := c.StringArgs["vm"]
	if !ok {
		target = Wildcard
	}

	return ns.VMs.Apply(target, func(vm VM, wild bool) (bool, error) {
		vm.ClearTag(key)

		return true, nil
	})
}

func cliClearVMNetBond(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	var (
		target = c.StringArgs["vm"]
		name   = c.StringArgs["name"]
	)

	return ns.VMs.Apply(target, func(vm VM, _ bool) (bool, error) {
		if name == "" { // clear all VM bonds
			for _, bond := range vm.GetBonds() {
				if err := vm.ClearBond(bond.Name); err != nil {
					return true, err
				}
			}
		} else { // clear VM bond by name
			if err := vm.ClearBond(name); err != nil {
				return true, err
			}
		}

		log.Debug("vm bonds: %v", vm.GetBonds())

		if err := writeVMConfig(vm); err != nil {
			// don't propagate this error
			log.Warn("unable to update vm config for %v: %v", vm.GetID(), err)
		}

		return true, nil
	})
}

func cliVMLaunch(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	// HAX: prevent running as a subcommand
	if c.Source == SourceMeshage {
		return fmt.Errorf("cannot run `%s` via meshage", c.Original)
	}

	// adding VM to queue
	if len(c.StringArgs) > 0 {
		vmType, err := findVMType(c.BoolArgs)
		if err != nil {
			return err
		}

		// create a local copy of the current or specified VMConfig
		vmConfig, done, err := ns.copyVMConfig(c.StringArgs["config"])
		if err != nil {
			return err
		}

		warnings, err := ns.Queue(c.StringArgs["name"], vmType, vmConfig)
		done()

		if err == nil && !ns.QueueVMs {
			// no error queueing and user has disabled queueing -- launch now!
			// Queue gave the warnings for the names of this command.
			warnings, err = ns.scheduleResponse(false, warnings)
		}

		resp.Response = strings.Join(warnings, "\n")

		return err
	}

	// With queueing, the names in the queue were not compared with the VMs in
	// the namespace: the warnings for them come now.
	warnings, err := ns.scheduleResponse(false, nil)
	resp.Response = strings.Join(warnings, "\n")

	return err
}

func cliVMQmp(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	vm, err := ns.FindKvmVM(c.StringArgs["vm"])
	if err != nil {
		return err
	}

	var m map[string]interface{}
	if err := json.Unmarshal([]byte(c.StringArgs["qmp"]), &m); err != nil {
		return fmt.Errorf("invalid JSON: %v", err)
	}

	out, err := vm.QMPRaw(c.StringArgs["qmp"])
	if err != nil {
		return err
	}

	resp.Response = out
	return nil
}

// serialArgs returns the port, read interval, and output limit of a vm serial
// command.
func serialArgs(c *minicli.Command) (port, milliseconds, limit int, err error) {
	port, milliseconds, limit = 0, 750, 65536
	for key, target := range map[string]*int{
		"port":         &port,
		"milliseconds": &milliseconds,
		"bytes":        &limit,
	} {
		if value := c.StringArgs[key]; value != "" {
			parsed, perr := strconv.Atoi(value)
			if perr != nil {
				return 0, 0, 0, fmt.Errorf("invalid serial %s: %q", key, value)
			}
			*target = parsed
		}
	}

	return port, milliseconds, limit, nil
}

func checkSerialLimits(milliseconds, limit int) error {
	if milliseconds < 1 || milliseconds > 5000 {
		return errors.New("serial read interval must be between 1 and 5000 milliseconds")
	}
	if limit < 1 || limit > 1048576 {
		return errors.New("serial output limit must be between 1 and 1048576 bytes")
	}

	return nil
}

func cliVMSerial(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if fc, ok := ns.FindVM(c.StringArgs["vm"]).(*FirecrackerVM); ok {
		port, milliseconds, limit, err := serialArgs(c)
		if err != nil {
			return err
		}
		if port != 0 {
			return errors.New("firecracker VMs have one serial port: 0")
		}
		if err := checkSerialLimits(milliseconds, limit); err != nil {
			return err
		}

		out, err := fcSerialTail(fc, limit)
		if err != nil {
			return err
		}
		resp.Response = string(out)
		return nil
	}

	vm, err := ns.FindKvmVM(c.StringArgs["vm"])
	if err != nil {
		return err
	}

	port, milliseconds, limit, err := serialArgs(c)
	if err != nil {
		return err
	}
	if port < 0 || uint64(port) >= vm.SerialPorts {
		return fmt.Errorf("serial port %d is not configured for VM %s", port, vm.GetName())
	}
	if err := checkSerialLimits(milliseconds, limit); err != nil {
		return err
	}

	path := filepath.Join(vm.GetInstancePath(), fmt.Sprintf("serial%d", port))
	out, err := readUnixSocketSnapshot(
		path,
		time.Duration(milliseconds)*time.Millisecond,
		limit,
	)
	if err != nil {
		return fmt.Errorf("unable to read serial port %d for VM %s: %v", port, vm.GetName(), err)
	}
	resp.Response = string(out)
	return nil
}

func readUnixSocketSnapshot(path string, duration time.Duration, limit int) ([]byte, error) {
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	if err := conn.SetReadDeadline(time.Now().Add(duration)); err != nil {
		return nil, err
	}
	result := make([]byte, 0, limit)
	buffer := make([]byte, 4096)
	for len(result) < limit {
		remaining := limit - len(result)
		if remaining < len(buffer) {
			buffer = buffer[:remaining]
		}
		count, readErr := conn.Read(buffer)
		if count > 0 {
			result = append(result, buffer[:count]...)
		}
		if readErr == nil {
			continue
		}
		if errors.Is(readErr, io.EOF) {
			return result, nil
		}
		if netErr, ok := readErr.(net.Error); ok && netErr.Timeout() {
			return result, nil
		}
		return result, readErr
	}
	return result, nil
}

func cliVMScreenshot(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	file := c.StringArgs["filename"]

	var max int

	if arg := c.StringArgs["maximum"]; arg != "" {
		v, err := strconv.Atoi(arg)
		if err != nil {
			return err
		}
		max = v
	}

	vm := ns.FindVM(c.StringArgs["vm"])
	if vm == nil {
		return vmNotFound(c.StringArgs["vm"])
	}

	data, err := vm.Screenshot(max)
	if err != nil {
		return err
	}

	path := filepath.Join(*f_base, strconv.Itoa(vm.GetID()), "screenshot.png")
	if file != "" {
		path = file
	}

	// add user data in case this is going across meshage
	err = ioutil.WriteFile(path, data, os.FileMode(0644))
	if err != nil {
		return err
	}

	resp.Data = data

	return nil
}

func cliVMSave(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if _, ok := c.StringArgs["vm"]; !ok { // report current status of saved VMs
		resp.Header = []string{"id", "name", "status", "complete (%)"}

		for _, vm := range ns.FindKvmVMs() {
			status, complete, err := vm.QueryMigrate()
			if err != nil {
				// one VM that cannot answer must not hide the other VMs
				if vm.GetState()&(VM_QUIT|VM_ERROR) == 0 {
					log.Warn("vm %v: unable to get the migration status: %v", vm.GetID(), err)
				}
				continue
			}
			if status == "" {
				continue
			}

			resp.Tabular = append(resp.Tabular, []string{
				fmt.Sprintf("%v", vm.GetID()),
				vm.GetName(),
				status,
				fmt.Sprintf("%.2f", complete)})
		}

		if rows := fcSaves.table(ns.Name); len(rows) > 0 {
			resp.Tabular = append(resp.Tabular, rows...)
			sort.SliceStable(resp.Tabular, func(i, j int) bool {
				a, _ := strconv.Atoi(resp.Tabular[i][0])
				b, _ := strconv.Atoi(resp.Tabular[j][0])
				return a < b
			})
		}

		return nil
	}

	target := c.StringArgs["vm"]

	found := ns.FindVM(target)
	if found == nil {
		return vmNotFound(target)
	}

	vm, isKVM := found.(*KvmVM)
	saver, isSaver := found.(vmSaver)
	if !isKVM && !isSaver {
		return fmt.Errorf("vm save is not supported for %q (type %v)", found.GetName(), found.GetType())
	}

	fname := c.StringArgs["filename"]
	if c.StringArgs["filename"] == "" {
		// Default to the VM name
		fname = filepath.Join("saved", found.GetName())
	}

	if !filepath.IsAbs(fname) {
		fname = filepath.Join(*f_iomBase, fname)
	}

	if _, err := os.Stat(filepath.Dir(fname)); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}

	if !isKVM {
		log.Info("Saving VM %v to %s", found.GetName(), fname)
		return saver.Save(fname)
	}

	// Saving disk
	disk_name := fmt.Sprintf("%s.hdd", fname)
	log.Info("Saving disk to file %s", disk_name)
	if err := vm.Save(disk_name); err != nil {
		return err
	}

	// Saving memory/state
	state_name := fmt.Sprintf("%s.state", fname)

	log.Info("Saving state to file %s", state_name)

	return vm.Migrate(state_name)
}

// vmSaver is a VM type other than KVM that vm save supports. Save writes the
// files of the VM with the path prefix dst. KVM VMs have their own path in
// cliVMSave.
type vmSaver interface {
	Save(dst string) error
}

// vmUnsupported is the vmApplyFunc result for a VM that a command does not
// support: an error when the target names a Firecracker VM, else a skip.
func vmUnsupported(vm VM, wild bool, cmd string) (bool, error) {
	if vm.GetType() == FIRECRACKER && !wild {
		return true, fmt.Errorf("%v is not supported for firecracker VMs", cmd)
	}

	return false, nil
}

// vmShutdown asks the guest of vm to shut down.
func vmShutdown(vm VM) error {
	switch vm := vm.(type) {
	case *KvmVM:
		return vm.Shutdown()
	case *FirecrackerVM:
		return vm.Shutdown()
	}

	return fmt.Errorf("vm shutdown is not supported for %v VMs", vm.GetType())
}

func cliVMShutdown(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	return ns.VMs.Apply(c.StringArgs["vm"], func(vm VM, wild bool) (bool, error) {
		if wild {
			switch vm.(type) {
			case *KvmVM, *FirecrackerVM:
			default:
				return false, nil
			}
			if vm.GetState() != VM_RUNNING {
				return false, nil
			}
		}

		return true, vmShutdown(vm)
	})
}

func cliVMResetDisk(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	var mu sync.Mutex
	var targets []*FirecrackerVM

	// Collect the VMs, then reset them without vms.mu, because a reset copies
	// disks.
	err := ns.VMs.Apply(c.StringArgs["vm"], func(vm VM, wild bool) (bool, error) {
		fc, ok := vm.(*FirecrackerVM)
		if !ok {
			if wild {
				return false, nil
			}
			return true, fmt.Errorf("vm reset-disk is not supported for %v VMs", vm.GetType())
		}
		if wild && vm.GetState()&(VM_QUIT|VM_ERROR) == 0 {
			return false, nil
		}

		mu.Lock()
		defer mu.Unlock()
		targets = append(targets, fc)

		return true, nil
	})
	if err != nil {
		return err
	}

	errs := make([]error, len(targets))

	var wg sync.WaitGroup
	for i, vm := range targets {
		wg.Add(1)
		go func(i int, vm *FirecrackerVM) {
			defer wg.Done()
			errs[i] = vm.ResetDisk()
		}(i, vm)
	}
	wg.Wait()

	var res []error
	for _, err := range errs {
		if err != nil {
			res = append(res, err)
		}
	}

	return makeErrSlice(res)
}

func cliVMExportDisk(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	target, ok := c.StringArgs["vm"]
	if !ok {
		resp.Header = append([]string(nil), fcExportHeader...)
		resp.Tabular = fcExports.table(ns.Name)
		return nil
	}

	found := ns.FindVM(target)
	if found == nil {
		return vmNotFound(target)
	}

	vm, ok := found.(*FirecrackerVM)
	if !ok {
		return fmt.Errorf("vm export-disk is not supported for %v VMs", found.GetType())
	}

	format := "qcow2"
	if c.BoolArgs["raw"] {
		format = "raw"
	}

	dst := c.StringArgs["dst"]
	if !filepath.IsAbs(dst) {
		dst = filepath.Join(*f_iomBase, dst)
	}

	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("%v already exists", dst)
	} else if !os.IsNotExist(err) {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}

	log.Info("exporting disk of VM %v to %v as %v", vm.GetID(), dst, format)

	return vm.ExportDisk(dst, format)
}

func cliVMHotplug(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	target := c.StringArgs["vm"]

	if c.BoolArgs["add"] {
		f := c.StringArgs["filename"]
		if _, err := os.Stat(f); os.IsNotExist(err) {
			return err
		}

		version := c.StringArgs["version"]
		serial := c.StringArgs["serial"]

		return ns.VMs.Apply(target, func(vm VM, wild bool) (bool, error) {
			if kvm, ok := vm.(*KvmVM); ok {
				return true, kvm.Hotplug(f, version, serial)
			}

			return vmUnsupported(vm, wild, "vm hotplug")
		})
	} else if c.BoolArgs["remove"] {
		disk := c.StringArgs["disk"]

		id, err := strconv.Atoi(disk)
		if err != nil && disk != Wildcard {
			return fmt.Errorf("invalid disk: `%v`", disk)
		}

		return ns.VMs.Apply(target, func(vm VM, wild bool) (bool, error) {
			kvm, ok := vm.(*KvmVM)
			if !ok {
				return vmUnsupported(vm, wild, "vm hotplug")
			}

			if disk == Wildcard {
				err := kvm.HotplugRemoveAll()
				if wild && err != nil && err.Error() == "no hotplug devices to remove" {
					// suppress error if more than one target
					err = nil
				}
				return true, err
			}

			err := kvm.HotplugRemove(id)
			if wild && err != nil && err.Error() == "no such hotplug device" {
				// suppress error if more than one target
				err = nil
			}

			return true, err
		})
	}

	resp.Header = []string{"name", "id", "file", "version"}

	// synchronizes appends to resp.Tabular
	var mu sync.Mutex

	return ns.VMs.Apply(Wildcard, func(vm VM, wild bool) (bool, error) {
		kvm, ok := vm.(*KvmVM)
		if !ok {
			return false, nil
		}

		name := vm.GetName()
		res := kvm.HotplugInfo()

		mu.Lock()
		defer mu.Unlock()

		for k, v := range res {
			resp.Tabular = append(resp.Tabular, []string{
				name, strconv.Itoa(k), v.Disk, v.Version,
			})
		}

		return true, nil
	})
}

func cliVMNetMod(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if c.BoolArgs["add"] || c.BoolArgs["connect"] {
		// Use the VLAN until the VMs store it, see vlanUseLock
		done := vlanUseLock.Use()
		defer done()
	}

	target := c.StringArgs["vm"]

	var fn vmApplyFunc

	if c.BoolArgs["add"] {
		// parse once, outside Apply's concurrent callbacks
		nics, err := ns.parseVMNets(c.ListArgs["netspec"])
		if err != nil {
			return err
		}

		// this will do the work of adding the interface to the vm
		fn = func(vm VM, wild bool) (bool, error) {
			if vm.GetType() == FIRECRACKER {
				if wild {
					return false, nil
				}
				return true, errors.New("adding NICs to a launched firecracker VM is not supported")
			}

			type nicAdder interface {
				AddNIC(NetConfig) error
			}

			adder, ok := vm.(nicAdder)
			if !ok {
				return true, fmt.Errorf("VM type does not support adding NICs: %v", vm.GetType())
			}

			// stop at the first failure, but still write the config below so
			// that it has the NICs added before it
			var err error
			for _, n := range nics {
				if err = adder.AddNIC(n); err != nil {
					break
				}
			}

			log.Debug("vm networks: %v", vm.GetNetworks())

			if err := writeVMConfig(vm); err != nil {
				// don't propagate this error
				log.Warn("unable to update vm config for %v: %v", vm.GetID(), err)
			}

			return true, err
		}
	} else if c.BoolArgs["connect"] {
		pos, err := strconv.Atoi(c.StringArgs["tap"])
		if err != nil {
			return err
		}

		vlan, err := lookupVLAN(ns.Name, c.StringArgs["vlan"])
		if err != nil {
			return err
		}

		bridge := c.StringArgs["bridge"]

		fn = func(vm VM, _ bool) (bool, error) {
			if err := vm.NetworkConnect(pos, vlan, bridge); err != nil {
				return true, err
			}

			log.Debug("vm networks: %v", vm.GetNetworks())

			if err := writeVMConfig(vm); err != nil {
				// don't propagate this error
				log.Warn("unable to update vm config for %v: %v", vm.GetID(), err)
			}

			return true, nil
		}
	} else if c.BoolArgs["disconnect"] {
		pos, err := strconv.Atoi(c.StringArgs["tap"])
		if err != nil {
			return err
		}

		fn = func(vm VM, _ bool) (bool, error) {
			if err := vm.NetworkDisconnect(pos); err != nil {
				return true, err
			}

			log.Debug("vm networks: %v", vm.GetNetworks())

			if err := writeVMConfig(vm); err != nil {
				// don't propagate this error
				log.Warn("unable to update vm config for %v: %v", vm.GetID(), err)
			}

			return true, nil
		}
	} else if c.BoolArgs["bond"] {
		log.Debug("adding bond for VM %s", target)

		var (
			name       = c.StringArgs["name"]
			qinq       = c.BoolArgs["qinq"]
			noFallback = c.BoolArgs["no-lacp-fallback"]
			ifaces     []int
		)

		for _, i := range strings.Split(c.StringArgs["interface"], ",") {
			idx, err := strconv.Atoi(i)
			if err != nil {
				return fmt.Errorf("invalid interface index: %s", i)
			}

			ifaces = append(ifaces, idx)
		}

		fn = func(vm VM, wild bool) (bool, error) {
			if vm.GetType() == FIRECRACKER {
				if wild {
					return false, nil
				}
				return true, errors.New("firecracker VMs do not support bonds")
			}

			bond := &BondConfig{
				Name:       name,
				Fallback:   !noFallback,
				QinQ:       qinq,
				Interfaces: ifaces,
			}

			if c.BoolArgs["active-backup"] {
				bond.Mode = "active-backup"

				if c.BoolArgs["active"] {
					bond.LACP = "active"
				} else if c.BoolArgs["passive"] {
					bond.LACP = "passive"
				} else if c.BoolArgs["off"] {
					bond.LACP = "off"
				} else { // we should never get here...
					return true, fmt.Errorf("unknown LACP mode specified")
				}
			} else if c.BoolArgs["balance-slb"] {
				bond.Mode = "balance-slb"

				if c.BoolArgs["active"] {
					bond.LACP = "active"
				} else if c.BoolArgs["passive"] {
					bond.LACP = "passive"
				} else if c.BoolArgs["off"] {
					bond.LACP = "off"
				} else { // we should never get here...
					return true, fmt.Errorf("unknown LACP mode specified")
				}
			} else if c.BoolArgs["balance-tcp"] {
				bond.Mode = "balance-tcp"

				if c.BoolArgs["active"] {
					bond.LACP = "active"
				} else if c.BoolArgs["passive"] {
					bond.LACP = "passive"
				} else if c.BoolArgs["off"] {
					return true, fmt.Errorf("LACP mode must be set to active or passive for balance-tcp bond mode")
				} else { // we should never get here...
					return true, fmt.Errorf("unknown LACP mode specified")
				}
			} else { // we should never get here...
				return true, fmt.Errorf("unknown bond mode specified")
			}

			if err := vm.AddBond(bond); err != nil {
				return true, err
			}

			log.Debug("vm bonds: %v", vm.GetBonds())

			if err := writeVMConfig(vm); err != nil {
				// don't propagate this error
				log.Warn("unable to update vm config for %v: %v", vm.GetID(), err)
			}

			return true, nil
		}
	}

	return ns.VMs.Apply(target, fn)
}

func cliVMTop(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	d := time.Second
	if c.StringArgs["duration"] != "" {
		v, err := strconv.Atoi(c.StringArgs["duration"])
		if err != nil {
			return err
		}

		d = time.Duration(v) * time.Second
	}

	resp.Header = []string{
		"name",
		"virt",
		"res",
		"shr",
		"cpu",
		"vcpu",
		"time",
		"procs",
		"rx",
		"tx",
	}

	fmtMB := func(i uint64) string {
		return strconv.FormatUint(i/(uint64(1)<<20), 10)
	}

	for _, s := range ns.ProcStats(d) {
		row := []string{
			s.Name,
			fmtMB(s.Size()),
			fmtMB(s.Resident()),
			fmtMB(s.Share()),
			fmt.Sprintf("%.2f", s.CPU()*100),
			fmt.Sprintf("%.2f", s.GuestCPU()*100),
			s.Time().String(),
			strconv.Itoa(s.Count()),
			fmt.Sprintf("%.2f", s.RxRate),
			fmt.Sprintf("%.2f", s.TxRate),
		}

		resp.Tabular = append(resp.Tabular, row)
	}

	return nil
}

// cliVMSuggest takes a prefix that could be the start of a VM name
// and makes suggestions for VM names that have a common prefix. mask
// can be used to only complete for VMs that are in a particular state (e.g.
// running). Returns a list of suggestions.
func cliVMSuggest(ns *Namespace, prefix string, mask VMState, wild bool) []string {
	res := []string{}

	if strings.HasPrefix(Wildcard, prefix) && wild {
		res = append(res, Wildcard)
	}

	for _, vm := range globalVMs(ns) {
		if vm.GetState()&mask == 0 {
			continue
		}

		if strings.HasPrefix(vm.GetName(), prefix) {
			res = append(res, vm.GetName())
		}
	}

	return res
}
