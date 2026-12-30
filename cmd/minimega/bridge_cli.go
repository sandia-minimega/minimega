// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package main

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

var bridgeCLIHandlers = []minicli.Handler{
	{ // tap
		HelpShort: "control host taps for communicating between hosts and VMs",
		HelpLong: `
Control host taps on a named vlan for communicating between a host and any VMs
on that vlan.

Calling tap with no arguments will list all created taps.

To create a tap on a particular vlan, invoke tap with the create command:

	tap create <vlan>

For example, to create a host tap with ip and netmask 10.0.0.1/24 on VLAN 5:

	tap create 5 ip 10.0.0.1/24

Optionally, you can specify the bridge to create the host tap on:

	tap create <vlan> bridge <bridge> ip <ip>

You can also optionally specify the tap name, otherwise the tap will be in the
form of mega_tapX.

Additionally, you can bring the tap up with DHCP by using "dhcp" instead of a
ip/netmask:

	tap create 5 dhcp

If the address cannot be configured, the tap is removed and the error is
returned.

Tap mirror mirrors packets that traverse the source tap to the destination tap.
Both taps should already exist. You can use taps for VMs from "vm info" or host
taps. For example, to mirror traffic that traverse mega_tapX to mega_tapY on
the default bridge:

	tap mirror mega_tapX mega_tapY

Mirroring is also supported via vm names/interface indices. The VM interfaces
should already be on the same bridge. VMs must be colocated.

To delete a host tap, use the delete command and tap name from the tap list:

	tap delete <id>

To delete all host taps, use id all, or 'clear tap':

	tap delete all

Note: taps created while a namespace is active belong to that namespace and
will only be listed when that namespace is active (or no namespace is active).
Similarly, delete only applies to the taps in the active namespace. Unlike the
"vlans" API, taps with the same name cannot exist in different namespaces.`,
		Patterns: []string{
			"tap",
			"tap <create,> <vlan>",
			"tap <create,> <vlan> name <tap name>",
			"tap <create,> <vlan> <dhcp,> [tap name]",
			"tap <create,> <vlan> ip <ip> [tap name]",
			"tap <create,> <vlan> bridge <bridge>",
			"tap <create,> <vlan> bridge <bridge> name [tap name]",
			"tap <create,> <vlan> bridge <bridge> <dhcp,> [tap name]",
			"tap <create,> <vlan> bridge <bridge> ip <ip> [tap name]",
			"tap <mirror,> <src name> <dst name> [bridge]",
			"tap <delete,> <tap name or all>",
		},
		Call: wrapSimpleCLI(cliTap),
		Suggest: wrapSuggest(func(ns *Namespace, val, prefix string) []string {
			if val == "vlan" {
				return cliVLANSuggest(ns, prefix)
			} else if val == "tap" {
				return cliTapSuggest(ns, prefix)
			} else if val == "bridge" {
				return cliBridgeSuggest(ns, prefix)
			}
			return nil
		}),
	},
	{ // tap mirror vm -> vm
		HelpShort: "create vm->vm tap mirror",
		HelpLong: `
Create a mirror from one VM interface to another VM interface. The VMs must be
running on the same physical node.
		`,
		Patterns: []string{
			"tap <mirror,> <vm name> <interface index> <vm2 name> <interface2 index>",
		},
		Call: wrapVMTargetCLI(cliTapMirrorVM),
		Suggest: wrapSuggest(func(ns *Namespace, val, prefix string) []string {
			if val == "vm" || val == "vm2" {
				return cliVMSuggest(ns, prefix, VM_ANY_STATE, false)
			}
			return nil
		}),
	},
	{ // clear tap
		HelpShort: "reset tap state",
		HelpLong: `
Reset state for taps. To delete individual taps, use "tap delete".

"clear tap mirror" can be used to delete one or all mirrors. Mirrors are
identified by the destination for the mirror since a source can have multiple
mirrors. "clear tap" also deletes all mirrors.

Only affects taps on the local node.`,
		Patterns: []string{
			"clear tap",
			"clear tap <mirror,> [name]",
		},
		Call: wrapSimpleCLI(cliTapClear),
	},
	{ // clear tap mirror vm
		HelpShort: "clear tap mirror for vm->vm",
		Patterns: []string{
			"clear tap <mirror,> <vm name> <interface index or all>",
		},
		Call: wrapVMTargetCLI(cliTapClearMirrorVM),
	},
	{ // bridge
		HelpShort: "display information and modify virtual bridges",
		HelpLong: `
When called with no arguments, display information about all managed bridges.

To add a trunk interface to a specific bridge, use 'bridge trunk'. For example,
to add interface bar to bridge foo:

	bridge trunk foo bar

To create a vxlan or GRE tunnel to another bridge, use 'bridge tunnel'. For
example, to create a vxlan tunnel to another bridge with IP 10.0.0.1:

	bridge tunnel vxlan mega_bridge 10.0.0.1

'bridge trunk', 'bridge tunnel', and 'bridge config' create the bridge if it
does not exist.

To list the Open vSwitch mirrors on the bridges of this host, use 'bridge
mirrors'. The list includes mirrors that minimega did not make, with the kind
external. Open vSwitch applies at most 32 mirrors on a bridge. Tap mirrors and
captures use the same 32 mirrors. The kinds are tap-mirror, capture-bridge,
capture-namespace and external, or a kind that another tool sets:

	bridge mirrors
	bridge mirrors mega_bridge

At start and in nuke, minimega removes the mirrors and capture ports of a
minimega process on this host that no longer runs. With -recover, it keeps the
tap mirrors of the recovered taps and removes the other tap mirrors. It cannot
check a minimega process in another PID namespace, such as another container,
so it keeps the mirrors of that process.

Note: bridge is not a namespace-aware command.`,
		Patterns: []string{
			"bridge",
			"bridge <mirrors,> [bridge]",
			"bridge <config,> <bridge> <config>",
			"bridge <trunk,> <bridge> <interface>",
			"bridge <notrunk,> <bridge> <interface>",
			"bridge <tunnel,> <vxlan,gre> <bridge> <remote ip> [key]",
			"bridge <notunnel,> <bridge> <interface>",
			"bridge <destroy,> <bridge>",
		},
		Call: wrapSimpleCLI(cliBridge),
		Suggest: wrapSuggest(func(ns *Namespace, val, prefix string) []string {
			if val == "bridge" {
				return cliBridgeSuggest(ns, prefix)
			}
			return nil
		}),
	},
}

func cliTap(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	switch {
	case c.BoolArgs["create"]:
		return cliTapCreate(ns, c, resp)
	case c.BoolArgs["mirror"]:
		return cliTapMirror(ns, c, resp)
	case c.BoolArgs["delete"]:
		return cliTapDelete(ns, c, resp)
	}

	// Must be the list command
	hostTapList(ns, resp)

	return nil
}

// tapCreates holds the names of host taps whose "tap create" is still running:
// the command deletes its tap by name on error, so no other may take the name.
var tapCreates sync.Map

func cliTapCreate(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	name := c.StringArgs["tap"]
	if name != "" {
		if _, ok := tapCreates.LoadOrStore(name, true); ok {
			return fmt.Errorf("tap %v: an earlier \"tap create\" is still running", name)
		}
		defer tapCreates.Delete(name)
	}

	// Use the VLAN until the bridge stores the tap, see vlanUseLock
	done := vlanUseLock.Use()
	defer done()

	b := c.StringArgs["bridge"]

	vlan, err := lookupVLAN(ns.Name, c.StringArgs["vlan"])
	if err != nil {
		return err
	}

	tap, err := hostTapCreate(ns.Name, b, name, vlan)
	if err != nil {
		return err
	}
	if name == "" {
		tapCreates.Store(tap, true)
		defer tapCreates.Delete(tap)
	}

	// add the name now, so that "clear tap" finds the tap while dhclient runs
	ns.addName(ns.Taps, tap)

	// The bridge lists the tap in HostTaps now, so do not wait for dhclient
	done()

	if c.BoolArgs["dhcp"] {
		log.Debug("obtaining dhcp on tap %v", tap)

		var out string
		out, err = processWrapper("dhclient", tap)
		if err != nil {
			err = fmt.Errorf("dhcp error %v: `%v`", err, out)
		}
	} else if c.StringArgs["ip"] != "" {
		ip := c.StringArgs["ip"]

		log.Debug("setting ip on tap %v: %v", tap, ip)

		var out string
		out, err = processWrapper("ip", "addr", "add", "dev", tap, ip)
		if err != nil {
			err = fmt.Errorf("ip error %v: `%v`", err, out)
		}
	}

	if err != nil {
		if !ns.liveTap(tap) {
			// another command deleted the tap
			return err
		}

		// One of the above cases failed, try to clean up the tap
		br, cerr := getBridge(b)
		if cerr == nil {
			cerr = br.DestroyTap(tap)
		}
		if cerr != nil {
			// Welp, we're boned
			log.Error("zombie host tap -- %v %v", tap, cerr)
		}
		ns.delName(ns.Taps, tap)
		writeState("taps", hostTapInfo)

		// report why the tap was removed, not the result of the cleanup
		return err
	}

	resp.Response = tap

	return nil
}

func cliTapMirror(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	br, err := findBridge(c.StringArgs["bridge"])
	if err != nil {
		return err
	}

	src := c.StringArgs["src"]
	dst := c.StringArgs["dst"]

	if err := br.CreateMirror(src, dst, ns.Name); err != nil {
		return err
	}

	ns.addName(ns.Mirrors, dst)

	return nil
}

func cliTapMirrorVM(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	// getNetwork gets the NetConfig for a given VM and interface number
	getNetwork := func(svm, si string) (NetConfig, error) {
		i, err := strconv.Atoi(si)
		if err != nil {
			return NetConfig{}, fmt.Errorf("invalid interface number: `%v`", si)
		}

		vm := ns.FindVM(svm)
		if vm == nil {
			return NetConfig{}, vmNotFound(svm)
		}

		return vm.GetNetwork(i)
	}

	n1, err := getNetwork(c.StringArgs["vm"], c.StringArgs["interface"])
	n2, err2 := getNetwork(c.StringArgs["vm2"], c.StringArgs["interface2"])
	if err != nil {
		if err2 == nil && isVMNotFound(err.Error()) {
			return fmt.Errorf("vms are not colocated or invalid vm name: %v", c.StringArgs["vm"])
		}
		// unknown error
		return err
	}
	if err2 != nil {
		if err == nil && isVMNotFound(err2.Error()) {
			return fmt.Errorf("vms are not colocated or invalid vm name: %v", c.StringArgs["vm2"])
		}
		// unknown error
		return err2
	}

	if n1.Bridge != n2.Bridge {
		return fmt.Errorf("interfaces on different bridges: %v and %v", n1.Bridge, n2.Bridge)
	}

	br, err := findBridge(n1.Bridge)
	if err != nil {
		return err
	}

	// CreateMirror treats an empty name as the whole bridge
	if n1.Tap == "" {
		return errors.New("source tap is not on bridge")
	}

	if err := br.CreateMirror(n1.Tap, n2.Tap, ns.Name); err != nil {
		return err
	}

	ns.addName(ns.Mirrors, n2.Tap)

	return nil
}

func cliTapDelete(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	return hostTapDelete(ns, c.StringArgs["tap"])
}

func cliTapClear(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	switch {
	case c.BoolArgs["mirror"]:
		return cliTapClearMirror(ns, c, resp)
	}

	// must be "clear tap", still need to clear mirrors. Delete the taps even if
	// a mirror fails.
	return errors.Join(mirrorDelete(ns, Wildcard), hostTapDelete(ns, Wildcard))
}

func cliTapClearMirror(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	if c.StringArgs["name"] != "" {
		// clear mirror by name
		return mirrorDelete(ns, c.StringArgs["name"])
	}

	// clear all mirrors
	return mirrorDelete(ns, Wildcard)
}

func cliTapClearMirrorVM(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	// clear mirror by VM name (and optional index)
	return mirrorDeleteVM(ns, c.StringArgs["vm"], c.StringArgs["interface"])
}

func cliBridge(ns *Namespace, c *minicli.Command, resp *minicli.Response) error {
	iface := c.StringArgs["interface"]
	remoteIP := c.StringArgs["remote"]

	if c.BoolArgs["mirrors"] {
		mirrors, err := bridge.ListMirrors(c.StringArgs["bridge"])
		if err != nil {
			return err
		}

		resp.Header = []string{"bridge", "mirror", "output", "namespace", "kind"}
		resp.Tabular = [][]string{}

		for _, m := range mirrors {
			resp.Tabular = append(resp.Tabular, []string{m.Bridge, m.Mirror, m.Output, m.Namespace, m.Kind})
		}

		return nil
	}

	// Get the specified bridge. If we're listing the bridges, we'll get the
	// default bridge which should be fine.
	get := getBridge
	if c.BoolArgs["destroy"] || c.BoolArgs["notrunk"] || c.BoolArgs["notunnel"] {
		get = findBridge
	}

	br, err := get(c.StringArgs["bridge"])
	if err != nil {
		// DestroyBridge also finishes an earlier destroy that failed
		if _, ok := bridges.Lookup(c.StringArgs["bridge"]); !ok || !c.BoolArgs["destroy"] {
			return err
		}
	}

	if c.BoolArgs["trunk"] {
		return br.AddTrunk(iface)
	} else if c.BoolArgs["notrunk"] {
		return br.RemoveTrunk(iface)
	} else if c.BoolArgs["tunnel"] {
		t := bridge.TunnelVXLAN
		if c.BoolArgs["gre"] {
			t = bridge.TunnelGRE
		}

		return br.AddTunnel(t, remoteIP, c.StringArgs["key"])
	} else if c.BoolArgs["notunnel"] {
		return br.RemoveTunnel(iface)
	} else if c.BoolArgs["config"] {
		return br.Config(c.StringArgs["config"])
	} else if c.BoolArgs["destroy"] {
		err := bridges.DestroyBridge(c.StringArgs["bridge"])

		// the taps can be gone even if the destroy failed
		writeState("bridges", bridgeInfo)
		writeState("taps", hostTapInfo)

		return err
	}

	// Must want to list bridges
	resp.Header = []string{"bridge", "preexisting", "vlans", "trunks", "tunnels", "bonds", "config"}
	resp.Tabular = [][]string{}

	for _, info := range bridges.Info() {
		vlans := []string{}

		for _, k := range info.VLANs {
			vlans = append(vlans, printVLAN(ns.Name, k))
		}

		sort.Strings(vlans)

		bonds := []string{}
		for k, v := range info.Bonds {
			bonds = append(bonds, fmt.Sprintf("%s (%s)", k, strings.Join(v, " ")))
		}

		sort.Strings(bonds)

		row := []string{
			info.Name,
			strconv.FormatBool(info.PreExist),
			fmt.Sprintf("%v", vlans),
			fmt.Sprintf("%v", info.Trunks),
			fmt.Sprintf("%v", info.Tunnels),
			fmt.Sprintf("%v", bonds),
			marshal(info.Config),
		}

		resp.Tabular = append(resp.Tabular, row)
	}

	return nil
}

func cliTapSuggest(ns *Namespace, prefix string) []string {
	res := []string{}

	if strings.HasPrefix(Wildcard, prefix) {
		res = append(res, Wildcard)
	}

	for _, tap := range ns.listNames(ns.Taps) {
		if strings.HasPrefix(tap, prefix) {
			res = append(res, tap)
		}
	}

	return res
}

func cliBridgeSuggest(ns *Namespace, prefix string) []string {
	var res []string

	for _, v := range bridges.Info() {
		if strings.HasPrefix(v.Name, prefix) {
			res = append(res, v.Name)
		}
	}

	return res
}
