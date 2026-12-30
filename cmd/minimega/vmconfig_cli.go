// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// vmconfigCLIHandlers are special cases that are not worth generating via
// vmconfiger.
var vmconfigCLIHandlers = []minicli.Handler{
	{ // vm config
		HelpShort: "display, save, or restore the current VM configuration",
		HelpLong: `
Display, save, or restore the current VM configuration. Note that saving and
restoring configuration applies to all VM configurations including KVM-based VM
configurations.

To display the current configuration, call vm config with no arguments.

List the current saved configurations with 'vm config restore'.

To save a configuration:

	vm config save <config name>

To restore a configuration:

	vm config restore <config name>

To clone the configuration of an existing VM:

	vm config clone <vm name>

Clone reparses the original network "vm config net". If the cloned VM was
configured with a static MAC, the VM config will not be launchable. Clone also
clears the UUID.

For a Firecracker VM, clone copies the base settings, the kernel, initrd,
append, and disk settings, and the Firecracker settings. It clears the
snapshot paths of the disks.

Calling clear vm config will clear all VM configuration options, but will not
remove saved configurations.

Android-related generated config fields use the following names:

	android-sdk
	android-emulator
	android-adb
	android-avd
	android-avd-dir
	android-no-window
	android-console-base-port
	android-extra-args
	android-writable-system

These refer to host-side Android emulator runtime settings, not files served
from the minimega files directory.`,
		Patterns: []string{
			"vm config",
			"vm config <save,> <name>",
			"vm config <restore,> [name]",
			"vm config <clone,> <vm name>",
		},
		Suggest: wrapVMSuggest(VM_ANY_STATE, false),
		Call:    wrapSimpleCLI(cliVMConfig),
	},
	{ // vm config disk
		HelpShort: "specify disks for VM",
		HelpLong: `Specify one or more disks to be connected to a VM. Any disk image supported by QEMU is a valid parameter.

Optionally, you may specify the drive interface for QEMU to use. By default,
"ide" is used. Supported interfaces are "ahci", "ide", "scsi", "sd", "mtd",
"floppy", "pflash", and "virtio".

Optionally, you may specify the cache mode to be used by the drive. By default,
"unsafe" is used for vms launched in snapshot mode, and "writeback" is used
otherwise. Supported cache modes are "none", "writeback", "unsafe",
"directsync", and "writethrough".

Note: although disk snapshot image files are saved in the temporary vm instance
paths, they may not be usable if the "unsafe" cache mode is used, as all flush
commands from the guest are ignored in that cache mode. For example, even if
you shut down the guest cleanly, there may still be data not yet written to the
snapshot image file. If you wish to copy and use the snapshot image file
cleanly, you can flush the disk cache manually via the QMP command socket, or
specify a different cache mode such as "writeback".

The order is:

	<path>,<interface>,<cache mode>

Examples:

To attach a disk with the default interface and cache mode:

	vm config disk linux_disk.qcow2

To attach 2 disks using the "ide" interface for the first disk and default
interface for the second disk:

	vm config disk linux_disk.qcow2,ide storage_disk.qcow2

To attach a disk using the "ide" interface with the "unsafe" cache mode:

	vm config disk linux_disk.qcow2,ide,unsafe

Disk images launched in snapshot mode may safely be used for multiple VMs.

For Firecracker VMs, you may add the option "ro" at the end of a diskspec. The
VM then gets the disk read-only. All VMs that use the image share one cached
copy of it, and the snapshot setting does not apply to the disk. Other VM types
do not support "ro". For example:

	vm config disk rootfs.squashfs,ro

Calling vm config disks with no arguments prints the current configuration.

Note: this configuration only applies to KVM-based and Firecracker-based VMs.`,
		Patterns: []string{
			"vm config disks [diskspec]...",
		},
		Call: wrapSimpleCLI(cliVMConfigDisk),
	},
	{ // vm config net
		HelpShort: "specify network interfaces for VM",
		HelpLong: `
Specify the network(s) that the VM is a member of by VLAN. A corresponding VLAN
will be created for each network. Optionally, you may specify the bridge the
interface will be connected on. If the bridge name is omitted, minimega will
use the default "mega_bridge".

You can also optionally specify the MAC address of the interface to connect to
that network. If not specified, the MAC address will be randomly generated.

You can also optionally specify a network device for qemu to use (which is
ignored by containers). By default, "e1000" is used. To see a list of valid
network devices, from run "qemu-kvm -device help".

Finally, you can also optionally specify whether the interface should be
configured in "dot1q-tunnel" mode (QinQ) in OVS. If so, the outer VLAN tag will
be set to the minimega VLAN specified as part of the netspec.

The order is:

	<bridge>,<VLAN>,<MAC>,<driver>,<qinq>

Examples:

To connect a VM to VLANs 1 and 5:

	vm config net 1 5

To connect a VM to VLANs 100, 101, and 102 with specific mac addresses:

	vm config net 100,00:00:00:00:00:00 101,00:00:00:00:01:00 102,00:00:00:00:02:00

To connect a VM to VLAN 1 on bridge0 and VLAN 2 on bridge1:

	vm config net bridge0,1 bridge1,2

To connect a VM to VLAN 100 on bridge0 with a specific mac:

	vm config net bridge0,100,00:11:22:33:44:55

To specify a specific driver, such as i82559c:

	vm config net 100,i82559c

To specify the use of "dot1q-tunnel" mode with VLAN 105 as the outer VLAN:

	vm config net 105,qinq

If you prefer, you can also use aliases for VLANs:

	vm config net DMZ CORE

These aliases will be allocated from the pool of available VLANs and is
namespace-aware (i.e. 'DMZ' in namespace 'foo' will be a different VLAN than
'DMZ' in namespace 'bar'). Internally, this is implemented by concatenating the
namespace name with the VLAN alias (e.g. 'DMZ' in namespace 'foo' becomes
'foo//DMZ'). If you wish to connect VLANs in different namespaces, you may
use/abuse this implementation detail:

	namespace bar
	vm config net foo//DMZ

For Android VMs, configured networks are attached using minimega-created
tap devices on the requested bridge/VLAN. AndroidVM automatically uses a
virtio-net-pci NIC for these tap-backed interfaces because Android Emulator's
backend QEMU does not support minimega's default e1000 NIC. The Android guest
will see the device as an additional interface, for example eth1.

minimega only creates and manages the host-side tap/bridge/VLAN plumbing. It
does not configure Android guest IP addresses, policy routing, or firewall
rules. Those must be configured inside the guest by the user or an orchestration
layer.

Calling vm config net with no arguments prints the current configuration.`,
		Patterns: []string{
			"vm config networks [netspec]...",
		},
		Call: wrapSimpleCLI(cliVMConfigNet),
	},
	{ // vm config bonds
		HelpShort: "specify network bonds for VM",
		HelpLong: `
Specify any network interface bonds for the VM. A bond can be comprised of two
or more network interfaces configured on the VM, and are referenced by interface
index.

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

If not provided, LACP mode will be 'active', LACP fallback will be enabled, QinQ
will be disabled (unless one of the interfaces being bonded is configured for
QinQ), and the bond name will be auto generated.

The order is:

	<interface indexes>,<bond mode>,<lacp mode>,<no-lacp-fallback>,<qinq>,<bond name>

where '<interface indexes>' is a comma-separated list of interface indexes. The
list of interface indexes and the bond mode are always required. The rest of the
settings are optional, but must remain in the proper order.

Note that if 'no-lacp-fallback' is provided, then the LACP mode must also be
provided.

Examples:

To create an 'active-backup' bond using interfaces 1 and 2 with LACP set to
active:

	vm config bond 1,2,active-backup

To create a 'balance-tcp' bond named 'uplink' using interfaces 0 and 1 with LACP
fallback disabled:

	vm config bond 0,1,balance-tcp,active,no-lacp-fallback,uplink

Calling vm config bonds with no arguments prints the current configuration.`,
		Patterns: []string{
			"vm config bonds [bondspec]...",
		},
		Call: wrapSimpleCLI(cliVMConfigBond),
	},
	{ // vm config qemu-override
		HelpShort: "override parts of the QEMU launch string",
		HelpLong: `
Override parts of the QEMU launch string by supplying a string to match, and a
replacement string. Overrides are applied in the order that they are defined
and do not replace earlier overrides -- if more than override share the same
"match" will later overrides will be applied to the overridden launch string.

Note: this configuration only applies to KVM-based VMs.`,
		Patterns: []string{
			"vm config qemu-override",
			"vm config qemu-override <match> <replacement>",
		},
		Call: wrapSimpleCLI(cliVMConfigQemuOverride),
	},
	{ // vm config inject
		HelpShort: "inject files into the disk of a Firecracker VM at launch",
		HelpLong: `
Inject files into the first disk of a Firecracker VM when the VM launches.
minimega changes the VM's own copy of the disk. The source image does not
change.

To copy files, give a partition and one or more src:dst pairs:

	vm config inject 1 miniccc:/usr/local/bin/miniccc

To delete files or directories, use the delete keyword:

	vm config inject delete 1 /etc/motd

The partition is a number. Partition 0 is the whole disk, for a disk that has
a filesystem and no partition table. A relative source path is relative to the
files directory (-filepath). Each destination is a path in the filesystem of
the partition. A destination that is not in that filesystem is an error.

Each call adds entries. minimega applies the entries in order. To show the
entries, call vm config inject with no arguments. To remove all entries, use
clear vm config inject.

vm config inject needs snapshot true.

Note: this configuration only applies to Firecracker-based VMs.`,
		Patterns: []string{
			"vm config inject [injectspec]...",
		},
		Call: wrapSimpleCLI(cliVMConfigInject),
	},
	{ // clear vm config tag
		HelpShort: "remove tags for newly launched VMs",
		HelpLong: `
Remove tags in the same manner as "clear vm tag".`,
		Patterns: []string{
			"clear vm config tag <key>",
		},
		Call: wrapSimpleCLI(cliClearVMConfigTag),
	},
}

func cliVMConfig(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if c.BoolArgs["save"] {
		// Save the current config
		ns.configLock.Lock()
		defer ns.configLock.Unlock()

		ns.savedVMConfig[c.StringArgs["name"]] = ns.vmConfig.Copy()

		return nil
	} else if c.BoolArgs["restore"] {
		ns.configLock.Lock()
		defer ns.configLock.Unlock()

		if name, ok := c.StringArgs["name"]; ok {
			// Try to restore an existing config
			if _, ok := ns.savedVMConfig[name]; !ok {
				return fmt.Errorf("config %v does not exist", name)
			}

			ns.vmConfig = ns.savedVMConfig[name].Copy()

			return nil
		} else if len(ns.savedVMConfig) == 0 {
			return errors.New("no vm configs saved")
		}

		// List the save configs
		for k := range ns.savedVMConfig {
			resp.Response += fmt.Sprintln(k)
		}

		return nil
	} else if c.BoolArgs["clone"] {
		// Clone the config of an existing vm, search across the namespace
		name := c.StringArgs["vm"]
		id, err := strconv.Atoi(name)

		var found VM

		for _, vm := range globalVMs(ns) {
			if err == nil && id == vm.GetID() {
				found = vm
			} else if name == vm.GetName() {
				found = vm
			}
		}

		if found == nil {
			return vmNotFound(name)
		}

		ns.configLock.Lock()

		if err := cloneVMConfig(&ns.vmConfig, found); err != nil {
			ns.configLock.Unlock()
			return err
		}

		// clear UUID since we can't launch VMs with the same UUID
		ns.vmConfig.UUID = ""

		// reprocess the network configs from their original input
		nets := []string{}
		for _, nic := range ns.vmConfig.Networks {
			nets = append(nets, nic.Raw)
		}

		// The VM can stop using its VLANs, so look up the VLANs again before use
		ns.vmConfig.Networks = NetConfigs{}

		ns.configLock.Unlock()

		if err := ns.processVMNets(nets); err != nil {
			return err
		}

		// reprocess the bond configs from their original input
		bonds := []string{}
		for _, bond := range ns.vmConfig.Bonds {
			bonds = append(bonds, bond.Raw)
		}

		return ns.processVMBonds(bonds)
	}

	// Print the config
	resp.Response = ns.vmConfig.String(ns.Name)
	return nil
}

// clearVMConfig clears the fields of the active vmConfig that match mask.
func (n *Namespace) clearVMConfig(mask string) {
	n.configLock.Lock()
	defer n.configLock.Unlock()

	n.vmConfig.Clear(mask)
}

// cloneVMConfig copies the launch configuration of vm into cfg. It clears the
// per-VM disk snapshot paths.
func cloneVMConfig(cfg *VMConfig, vm VM) error {
	switch vm := vm.(type) {
	case *KvmVM:
		cfg.BaseConfig = vm.BaseConfig.Copy()
		cfg.KVMConfig = vm.KVMConfig.Copy()

		// Clear SnapshotPaths since we can't launch VMs with the same SnapshotPath
		for i := range cfg.KVMConfig.Disks {
			cfg.KVMConfig.Disks[i].SnapshotPath = ""
		}
	case *ContainerVM:
		cfg.BaseConfig = vm.BaseConfig.Copy()
		cfg.ContainerConfig = vm.ContainerConfig.Copy()
	case *AndroidVM:
		cfg.BaseConfig = vm.BaseVM.BaseConfig.Copy()
		cfg.KVMConfig = vm.KVMConfig.Copy()
		cfg.AndroidConfig = vm.AndroidConfig.Copy()

		// Clear SnapshotPaths since we can't launch VMs with the same SnapshotPath.
		for i := range cfg.KVMConfig.Disks {
			cfg.KVMConfig.Disks[i].SnapshotPath = ""
		}
	case *FirecrackerVM:
		cfg.BaseConfig = vm.BaseConfig.Copy()
		cfg.KVMConfig = vm.KVMConfig.Copy()
		cfg.FirecrackerConfig = vm.FirecrackerConfig.Copy()

		// the identity state is of vm, not of a new VM
		delete(cfg.Tags, fcCloneTag)

		for i := range cfg.KVMConfig.Disks {
			cfg.KVMConfig.Disks[i].SnapshotPath = ""
		}
	default:
		return fmt.Errorf("vm config clone is not supported for %v VMs", vm.GetType())
	}

	return nil
}

func cliVMConfigDisk(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if len(c.ListArgs) == 0 {
		resp.Response = ns.vmConfig.DiskString(ns.Name)
		return nil
	}

	return ns.processVMDisks(c.ListArgs["diskspec"])
}

func cliVMConfigNet(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if len(c.ListArgs) == 0 {
		resp.Response = ns.vmConfig.NetworkString(ns.Name)
		return nil
	}

	return ns.processVMNets(c.ListArgs["netspec"])
}

func cliVMConfigBond(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if len(c.ListArgs) == 0 {
		resp.Response = ns.vmConfig.BondString(ns.Name)
		return nil
	}

	return ns.processVMBonds(c.ListArgs["bondspec"])
}

func cliVMConfigQemuOverride(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if len(c.StringArgs) == 0 {
		resp.Response = ns.vmConfig.qemuOverrideString()
		return nil
	}

	ns.vmConfig.QemuOverride = append(ns.vmConfig.QemuOverride, qemuOverride{
		Match: c.StringArgs["match"],
		Repl:  c.StringArgs["replacement"],
	})

	return nil
}

func cliVMConfigInject(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if len(c.ListArgs["injectspec"]) == 0 {
		if len(ns.vmConfig.Injects) == 0 {
			return nil
		}

		resp.Header = []string{"partition", "action", "src", "dst"}
		for _, i := range ns.vmConfig.Injects {
			action := "copy"
			if i.Delete {
				action = "delete"
			}
			resp.Tabular = append(resp.Tabular, []string{strconv.Itoa(i.Partition), action, i.Src, i.Dst})
		}

		return nil
	}

	injects, err := fcParseInjects(c.ListArgs["injectspec"])
	if err != nil {
		return err
	}

	ns.vmConfig.Injects = append(ns.vmConfig.Injects, injects...)

	return nil
}

func cliClearVMConfigTag(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if k := c.StringArgs["key"]; k == Wildcard {
		ns.vmConfig.Tags = nil
	} else {
		delete(ns.vmConfig.Tags, k)
	}

	return nil
}
