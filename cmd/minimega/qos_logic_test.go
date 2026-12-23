// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"strings"
	"testing"
)

// Bug: an interface that moved to another VLAN lost its QoS, while its device
// kept no queue discipline either.
func TestNetConnectKeepsQos(t *testing.T) {
	o := vmTNewOVS(t)
	ns, vm := vmTOnBridge(t, o, 2)
	// tc writes to the log of ovs-vsctl, so that the log has the order
	nsTTool(t, "tc", `echo "tc $*" >> `+o.log+`
if [ -s `+o.bad+` ] && echo "tc $*" | grep -qf `+o.bad+`; then echo refused; exit 1; fi`)

	const replace = "tc qdisc replace root dev vmt1 netem delay 10ms loss 5"
	check := func(step string) {
		t.Helper()
		if _, after, ok := strings.Cut(o.calls(t), "add-port lo vmt1 "); !ok || !strings.Contains(after, replace) {
			t.Errorf("%v: %q after the port is added, want %q", step, after, replace)
		}
		if got, err := vm.Info("qos"); got != "[1: loss 5 delay 10ms]" || err != nil {
			t.Errorf("%v: qos column %q, error %v", step, got, err)
		}
	}
	clear := func(step string) {
		t.Helper()
		runCmdOK(t, ns, "clear qos vm0 1")
		if got := o.calls(t); got != "tc qdisc del dev vmt1 root\n" {
			t.Errorf("%v: commands of clear qos %q, want one delete", step, got)
		}
	}
	add := func() {
		t.Helper()
		runCmdOK(t, ns, "qos add vm0 1 loss 5")
		runCmdOK(t, ns, "qos add vm0 1 delay 10ms")
		o.calls(t)
	}

	add()
	runCmdOK(t, ns, "vm net connect vm0 1 lan2")
	check("connect")
	clear("connect")

	add()
	runCmdOK(t, ns, "vm net disconnect vm0 1")
	runCmdOK(t, ns, "vm net connect vm0 1 lan1 lo")
	check("disconnect and connect")

	o.fail(t, "tc qdisc replace")
	if got, want := runCmdErr(t, ns, "vm net connect vm0 1 lan2"), "unable to restore the qos of tap vmt1: refused\n"; got != want {
		t.Errorf("error %q, want %q", got, want)
	}
	o.fail(t, "")
	o.calls(t)
	if got, err := vm.Info("qos"); got != "[]" || err != nil {
		t.Errorf("qos column after a refused tc %q, error %v, want none", got, err)
	}
	if nic := vm.Networks[1]; nic.VLAN != 102 || nic.Bridge != "lo" {
		t.Errorf("interface on VLAN %v of the bridge %q after a refused tc, want 102 of lo", nic.VLAN, nic.Bridge)
	}
	clear("refused tc")
}
