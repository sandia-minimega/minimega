// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/vishvananda/netlink"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// vmTOVS is a fake Open vSwitch. Its one bridge is the loopback interface.
type vmTOVS struct {
	br       *bridge.Bridge
	log, bad string
}

// vmTNewOVS puts fake Open vSwitch tools first on PATH and makes the bridge lo.
func vmTNewOVS(t *testing.T) *vmTOVS {
	t.Helper()
	testenv.RequirePrivileged(t)

	dir := t.TempDir()
	o := &vmTOVS{log: filepath.Join(dir, "log"), bad: filepath.Join(dir, "bad")}
	nsTTool(t, "ovs-ofctl", "exit 0")
	nsTTool(t, "tc", "exit 0")
	// br-exists exits with 2 for a bridge that does not exist
	have := filepath.Join(dir, "have")
	nsTTool(t, "ovs-vsctl", `a="$*"; echo "$a" >> `+o.log+`
# a bridge that add-br refuses does not exist, unless del-br did not remove it
if [ "$1" = br-exists ] && [ -s `+o.bad+` ] && echo "add-br $2" | grep -qf `+o.bad+` && ! grep -qsx "$2" `+have+`; then exit 2; fi
if [ -s `+o.bad+` ] && echo "$a" | grep -qf `+o.bad+`; then echo refused; [ "$1" = br-exists ] && exit 2; exit 1; fi
case "$a" in
*"add-br "*) echo "${a##*add-br }" >> `+have+` ;;
*"del-br "*) [ ! -e `+have+` ] || sed -i "/^${a##*del-br }\$/d" `+have+` ;;
esac`)

	br, err := bridges.Get("lo")
	if err != nil {
		t.Fatal(err)
	}
	o.br = br
	t.Cleanup(func() {
		o.fail(t, "")
		if err := bridges.DestroyBridge("lo"); err != nil {
			t.Errorf("destroy the bridge: %v", err)
		}
	})

	return o
}

// fail makes each ovs-vsctl command with the text s fail. The empty text ends that.
func (o *vmTOVS) fail(t *testing.T, s string) {
	t.Helper()
	if err := os.WriteFile(o.bad, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// calls returns the ovs-vsctl commands since the last call.
func (o *vmTOVS) calls(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(o.log)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(o.log, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// vmTOnBridge returns a VM with n interfaces on VLAN 101 (lan1) of the bridge lo.
func vmTOnBridge(t *testing.T, o *vmTOVS, n int) (*Namespace, *KvmVM) {
	t.Helper()

	vm := vmTKVM(t, 1, "vm0")
	for i := range n {
		tap := "vmt" + string(rune('0'+i))
		if err := o.br.RecoverTap(tap, "", 101, true); err != nil {
			t.Fatal(err)
		}
		vm.Networks = append(vm.Networks, NetConfig{Alias: "lan1", VLAN: 101, Bridge: "lo", Tap: tap, Driver: DefaultKVMDriver})
	}
	ns := vmcTNamespace(t, vm)
	vmTVLANs(t)
	for alias, vlan := range map[string]int{"vmc-test//lan1": 101, "vmc-test//lan2": 102, "other//lan": 103} {
		if err := vlans.Default.AddAlias("", alias, vlan); err != nil {
			t.Fatal(err)
		}
	}
	o.calls(t)

	return ns, vm
}

// Bug: "clear namespace" destroys the bridges of "ns bridge" before it flushes the
// VMs, and the flush made each bridge again. The network commands did the same.
func TestBridgeDestroyedBeforeVM(t *testing.T) {
	for name, gone := range map[string]string{
		"bridge of minimega":           "br-exists lo",
		"bridge that is older than it": "",
	} {
		t.Run(name, func(t *testing.T) {
			o := vmTNewOVS(t)
			ns, vm := vmTOnBridge(t, o, 2)
			runCmdOK(t, ns, "vm net bond vm0 0,1 active-backup active name b0")
			other := vmTOtherBridge(t)
			ct := ctrTContainer(t, VM_QUIT)
			ct.Networks = NetConfigs{{VLAN: 101, Bridge: "lo", Tap: "vmtct"}}
			droid := &AndroidVM{BaseVM: &BaseVM{instancePath: t.TempDir(), Namespace: ns.Name, BaseConfig: BaseConfig{Networks: ct.Networks}}}

			if err := bridges.DestroyBridge("lo"); err != nil {
				t.Fatal(err)
			}
			o.fail(t, gone)
			o.calls(t)
			logs := vmcTLog(t, log.ERROR)

			if gone != "" {
				for _, cmd := range []string{
					"vm net disconnect vm0 0",
					"vm net connect vm0 0 lan2 " + other.Name,
					"vm net connect vm0 0 lan2",
					"vm net connect vm0 0 lan2 lo",
					"vm net bond vm0 0,1 active-backup active name b1",
				} {
					if got := runCmdErr(t, ns, cmd); !strings.Contains(got, `bridge "lo" does not exist`) {
						t.Errorf("%q: error %q, want one about the bridge", cmd, got)
					}
				}
			}
			runCmdOK(t, ns, "clear vm net bond vm0 b0")
			if err := errors.Join(vm.Flush(), droid.Flush()); err != nil {
				t.Errorf("flush: %v", err)
			}
			ct.launchCleanup(ct.Networks)

			if got := o.calls(t); strings.Contains(got, "add-br lo") {
				t.Errorf("minimega runs\n%v\nwant no add-br lo", got)
			}
			if _, ok := bridges.Lookup("lo"); ok {
				t.Error("minimega manages the bridge again")
			}
			if got := logs.Dump(); len(got) != 0 {
				t.Errorf("errors in the log: %q", got)
			}

			// the clean-up of the test destroys the bridge
			o.fail(t, "")
			if _, err := bridges.Get("lo"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A bridge that Open vSwitch does not delete stays, with the taps of the VMs.
func TestFlushAfterFailedBridgeDestroy(t *testing.T) {
	o := vmTNewOVS(t)
	ns, vm := vmTOnBridge(t, o, 2)
	runCmdOK(t, ns, "vm net bond vm0 0,1 active-backup active name b0")
	droid := &AndroidVM{BaseVM: &BaseVM{instancePath: t.TempDir(), BaseConfig: BaseConfig{Networks: NetConfigs{{VLAN: 101, Bridge: "lo", Tap: "vmtdroid"}}}}}

	o.fail(t, "del-br")
	if err := bridges.DestroyBridge("lo"); err == nil {
		t.Fatal("the destroy of the bridge succeeded")
	}
	if got := runCmdErr(t, ns, "clear vm net bond vm0 b0"); !strings.Contains(got, "bridge lo is not destroyed yet") || len(vm.Bonds) != 1 {
		t.Errorf("error %q and bonds %v, want one about the bridge and the bond b0", got, vm.Bonds)
	}
	wantErr(t, vm.Flush(), "bridge lo is not destroyed yet")
	wantErr(t, droid.Flush(), "unable to clean android tap vmtdroid: bridge lookup failed")
}

// Bug: after a failed "vm net connect", the interface was on no bridge, and each
// later connect and disconnect failed with "unknown tap".
func TestNetConnectAfterFailure(t *testing.T) {
	o := vmTNewOVS(t)
	ns, vm := vmTOnBridge(t, o, 1)
	vm.Networks = append(vm.Networks, NetConfig{Alias: "lan1", VLAN: 101, Bridge: "nosuch", Tap: "vmt1"})

	for _, tc := range []struct{ cmd, fail, err, saved string }{
		{"vm net connect vm0 0 lan2", "del-port", "remove port failed", ""},
		{"vm net disconnect vm0 0", "del-port", "remove port failed", "lo,lan1"},
		{"vm net connect vm0 0 lan2 lo", "add-port", "add port", `""`},
		{"vm net disconnect vm0 0", "", "", `""`},
		{"vm net connect vm0 0 lan2 lo", "", "", "lo,lan2"},
		{"vm net connect vm0 0 other//lan", "", "", "lo,other//lan"},
		{"vm net connect vm0 0 123", "", "", "lo,123"},
		{"vm net disconnect vm0 0", "", "", `""`},
		{"vm net connect vm0 1 lan2 lo", "add-br", `bridge "nosuch" does not exist`, `"" nosuch,lan1`},
	} {
		o.fail(t, tc.fail)
		if got := runCmd(t, ns, tc.cmd)[0].Error; (got == "") != (tc.err == "") || !strings.Contains(got, tc.err) {
			t.Errorf("%q: error %q, want %q", tc.cmd, got, tc.err)
		}
		if tc.saved == "" {
			tc.saved = "lo,lan1"
		}
		if config, _ := savedBonds(t, vm.instancePath); !strings.Contains(config, "vm config networks "+tc.saved) {
			t.Errorf("%q: saved configuration %q, want the network %v", tc.cmd, config, tc.saved)
		}
		if nic := vm.Networks[0]; nic.VLAN == DisconnectedVLAN && (nic.Bridge != "" || nic.Alias != "") {
			t.Errorf("%q: disconnected interface has bridge %q and alias %q", tc.cmd, nic.Bridge, nic.Alias)
		}
	}
}

// The target all changes the interface of each VM, and a connect with no bridge
// puts a disconnected interface on the default bridge.
func TestNetTargetAll(t *testing.T) {
	fakeHostTaps(t)
	ct := nsTVM(3, "vmc-test", "c0")
	ct.State, ct.instancePath = VM_RUNNING, t.TempDir()
	k0, k1 := vmTKVM(t, 1, "k0"), vmTKVM(t, 2, "k1")
	ns := vmcTNamespace(t, k0, k1, ct)
	cfTVLANs(t, ns)

	br, err := bridges.Get("br1")
	if err != nil {
		t.Fatal(err)
	}
	for _, vm := range []*BaseVM{k0.BaseVM, k1.BaseVM, ct.BaseVM} {
		for i := range 2 {
			tap := fmt.Sprintf("%v-%d", vm.Name, i)
			if err := br.RecoverTap(tap, "", 101, false); err != nil {
				t.Fatal(err)
			}
			vm.Networks = append(vm.Networks, NetConfig{Alias: "lan1", VLAN: 101, Bridge: "br1", Tap: tap})
		}
	}

	for _, tc := range []struct{ cmd, vlan, bridge string }{
		{"vm net disconnect all 1", "[lan1 (101), disconnected]", "[br1, ]"},
		{"vm net connect all 1 lan2", "[lan1 (101), lan2 (102)]", "[br1, " + DefaultBridge + "]"},
	} {
		runCmdOK(t, ns, tc.cmd)

		var want [][]string
		for _, name := range []string{"c0", "k0", "k1"} {
			want = append(want, []string{name, tc.vlan, tc.bridge})
		}
		got := runCmdOK(t, ns, ".columns name,vlan,bridge vm info")[0].Tabular
		slices.SortFunc(got, slices.Compare[[]string])
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("VMs after %q (-want +got):\n%s", tc.cmd, diff)
		}
	}
}

// A connect that fails after the interface left its bond reports both errors.
func TestNetConnectBondErrors(t *testing.T) {
	o := vmTNewOVS(t)
	ns, vm := vmTOnBridge(t, o, 2)
	runCmdOK(t, ns, "vm net bond vm0 0,1 active-backup active name b0")

	blockBondsFile(t, vm.instancePath)
	o.fail(t, "add-port")
	got := runCmdErr(t, ns, "vm net connect vm0 0 lan2")
	for _, want := range []string{"add port", "unable to write bonds"} {
		if !strings.Contains(got, want) {
			t.Errorf("error %q, want one with %q", got, want)
		}
	}
}

// Bug: a bond whose QinQ failed counted as a good bond.
func TestBondErrorsOnBridge(t *testing.T) {
	o := vmTNewOVS(t)
	ns, vm := vmTOnBridge(t, o, 2)

	const add = "vm net bond vm0 0,1 active-backup active name b0"
	for _, tc := range []struct{ cmd, fail, err, info string }{
		{add, "add-bond", "add bond failed", "[]"},
		{add + " qinq", "dot1q", "configuring port b0 as QinQ", "[]"},
		{add + " qinq", "", "", "[b0 (101)]"},
		{"clear vm net bond vm0", "del-port", "failed to delete bond b0", "[b0 (101)]"},
		{"clear vm net bond vm0 b0", "", "", "[]"},
	} {
		o.fail(t, tc.fail)
		if got := runCmd(t, ns, tc.cmd)[0].Error; (got == "") != (tc.err == "") || !strings.Contains(got, tc.err) {
			t.Errorf("%q: error %q, want %q", tc.cmd, got, tc.err)
		}
		if got, err := vm.Info("qinq"); got != tc.info || err != nil {
			t.Errorf("%q: qinq column %q, error %v, want %q", tc.cmd, got, err, tc.info)
		}
		for _, info := range bridges.Info() {
			if _, ok := info.Bonds["b0"]; info.Name == "lo" && ok != (tc.info != "[]") {
				t.Errorf("%q: bonds of the bridge %v", tc.cmd, info.Bonds)
			}
		}
	}

	// a bond with a QinQ interface is QinQ, and each interface gets its QinQ
	// back, also when the bond fails
	vm.Networks[0].QinQ = true
	vm.Networks[1].VLAN = 102
	o.calls(t)
	o.fail(t, "port b0 vlan_mode")
	if got := runCmdErr(t, ns, add); !strings.Contains(got, "configuring port b0 as QinQ") {
		t.Errorf("error %q, want one about the QinQ of b0", got)
	}
	if _, got, _ := strings.Cut(o.calls(t), "del-port lo b0"); !strings.Contains(got, "set port vmt0 vlan_mode=dot1q-tunnel tag=101") || strings.Contains(got, "set port vmt1") {
		t.Errorf("commands after the bond is gone %q, want QinQ for vmt0 only", got)
	}
	o.fail(t, "")
	runCmdOK(t, ns, add)
	if !strings.Contains(o.calls(t), "set port b0 vlan_mode=dot1q-tunnel tag=101") {
		t.Error("the bond is not QinQ on VLAN 101")
	}
	o.fail(t, "dot1q")
	if got := runCmdErr(t, ns, "clear vm net bond vm0"); !strings.Contains(got, "configuring port vmt0 as QinQ") {
		t.Errorf("error %q, want one about the QinQ of vmt0", got)
	}
	if got, _ := vm.Info("qinq"); got != "[vmt0 (101)]" {
		t.Errorf("qinq column %q, want the interface vmt0", got)
	}

	// the bonds file cannot be written
	o.fail(t, "")
	blockBondsFile(t, vm.instancePath)
	for _, cmd := range []string{add, "clear vm net bond vm0"} {
		vm.Tags, vm.State = map[string]string{}, VM_RUNNING
		if got := runCmdErr(t, ns, cmd); !strings.Contains(got, "unable to write bonds") || vm.State != VM_RUNNING {
			t.Errorf("%q: error %q and state %v", cmd, got, vm.State)
		}
	}
}

// Bug: "clear vm net bond" failed for a container that does not run, because
// its stop takes the bond off the bridge.
func TestClearBondOfStoppedContainer(t *testing.T) {
	o := vmTNewOVS(t)
	ns, vm := vmTOnBridge(t, o, 2)
	vm.Networks[0].QinQ = true
	for _, nic := range vm.Networks {
		// the exit of a container deletes its taps, so they are not host taps
		if err := o.br.RecoverTap(nic.Tap, "", nic.VLAN, false); err != nil {
			t.Fatal(err)
		}
	}
	ct := &ContainerVM{BaseVM: vm.BaseVM}
	ct.Type = CONTAINER
	ns.VMs.m[1] = ct

	runCmdOK(t, ns, "vm net bond vm0 0,1 active-backup active name b0")
	other := vmTOtherBridge(t)
	ct.launchCleanup(ct.Networks)
	ct.State = VM_QUIT
	// a tap that is gone cannot get its QinQ back
	o.fail(t, "dot1q")

	runCmdOK(t, ns, "clear vm net bond vm0 b0")
	names, err := os.ReadFile(ct.path("bonds"))
	if _, saved := savedBonds(t, ct.instancePath); saved != "" || len(names) != 0 || err != nil || len(ct.Bonds) != 0 {
		t.Errorf("bonds %v, saved bonds %q, bonds file %q, error %v, want none", ct.Bonds, saved, names, err)
	}
	if !vmTHasBond(other.Name, "b0") {
		t.Error("the bond b0 of the other bridge is gone")
	}
}

// vmTOtherBridge makes a second bridge that has a bond b0 of no VM of the test.
// Its tap has the name of a tap of vm0: a restart of minimega uses names again.
func vmTOtherBridge(t *testing.T) *bridge.Bridge {
	t.Helper()

	// the fake Open vSwitch makes no device for the bridge
	link := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "vmtbr1"}}
	if err := netlink.LinkAdd(link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { netlink.LinkDel(link) })

	br, err := bridges.Get(link.Name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := bridges.DestroyBridge(link.Name); err != nil {
			t.Errorf("destroy the bridge: %v", err)
		}
	})
	if err := br.RecoverTap("vmt0", "", 101, true); err != nil {
		t.Fatal(err)
	}
	if err := br.RecoverBond("b0", map[string]int{"vmt0": 101}); err != nil {
		t.Fatal(err)
	}

	return br
}

// vmTHasBond returns true if the bridge has the bond.
func vmTHasBond(name, bond string) bool {
	for _, info := range bridges.Info() {
		if _, ok := info.Bonds[bond]; ok && info.Name == name {
			return true
		}
	}
	return false
}

// Bug: "clear vm net bond" of a VM whose launch failed because the name of its
// bond was in use deleted the bond of the other VM.
func TestClearBondOfOtherVM(t *testing.T) {
	o := vmTNewOVS(t)
	ns, _ := vmTOnBridge(t, o, 2)
	runCmdOK(t, ns, "vm net bond vm0 0,1 active-backup active name b0")

	vm := vmTKVM(t, 2, "vm1")
	for _, tap := range []string{"vmt2", "vmt3"} {
		if err := o.br.RecoverTap(tap, "", 101, true); err != nil {
			t.Fatal(err)
		}
		vm.Networks = append(vm.Networks, NetConfig{Alias: "lan1", VLAN: 101, Bridge: "lo", Tap: tap})
	}
	vm.Bonds = BondConfigs{{Name: "b0", Mode: "active-backup", LACP: "active", Fallback: true, Interfaces: []int{0, 1}}}
	ns.VMs.m[2] = vm
	wantErr(t, vm.createBonds(), "bond b0 already exists on bridge lo")

	runCmdOK(t, ns, "clear vm net bond vm1")
	if len(vm.Bonds) != 0 {
		t.Errorf("bonds of vm1 %v, want none", vm.Bonds)
	}
	if !vmTHasBond("lo", "b0") {
		t.Error("the bond b0 of vm0 is gone")
	}
}

// A stopped container records no bond with the name of a bond on its bridge,
// because the next start could not make it.
func TestStoppedContainerBondNameInUse(t *testing.T) {
	o := vmTNewOVS(t)
	ns, _ := vmTOnBridge(t, o, 2)
	runCmdOK(t, ns, "vm net bond vm0 0,1 active-backup active name b0")

	nic := NetConfig{Alias: "lan1", VLAN: 101, Bridge: "lo", Tap: "vmt2"}
	ct := &ContainerVM{BaseVM: vmTKVM(t, 2, "ct0", nic).BaseVM}
	ct.Type, ct.State = CONTAINER, VM_QUIT
	ns.VMs.m[2] = ct

	got := runCmdErr(t, ns, "vm net bond ct0 0 active-backup active name b0")
	if want := "bond b0 already exists on bridge lo"; !strings.Contains(got, want) || len(ct.Bonds) != 0 {
		t.Errorf("error %q and bonds %v, want %q and none", got, ct.Bonds, want)
	}
	runCmdOK(t, ns, "vm net bond ct0 0 active-backup active name b1")
}

func TestQosCommands(t *testing.T) {
	o := vmTNewOVS(t)
	ns, vm := vmTOnBridge(t, o, 2)

	runCmdOK(t, ns, "qos add vm0 1 loss 0.50")
	runCmdOK(t, ns, "qos add vm0 1 delay 10ms")
	if got, err := vm.Info("qos"); got != "[1: loss 0.50 delay 10ms]" || err != nil {
		t.Errorf("qos column %q, error %v", got, err)
	}
	runCmdOK(t, ns, "qos add vm0 0 rate 2 mbit")
	if got, err := vm.Info("qos"); got != "[0: rate 2mbit, 1: loss 0.50 delay 10ms]" || err != nil {
		t.Errorf("qos column with a rate %q, error %v", got, err)
	}
	runCmdOK(t, ns, "clear qos vm0 0")
	if got, err := vm.Info("qos"); got != "[1: loss 0.50 delay 10ms]" || err != nil {
		t.Errorf("qos column after the clear of interface 0 %q, error %v", got, err)
	}
	runCmdOK(t, ns, "clear qos vm0 1")
	if got, err := vm.Info("qos"); got != "[]" || err != nil {
		t.Errorf("qos column after the clear %q, error %v", got, err)
	}
}
