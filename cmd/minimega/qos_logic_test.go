// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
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

// Bug: "clear qos" of a disconnected interface failed and kept the QoS that the
// next connect restores.
func TestClearQosDisconnected(t *testing.T) {
	o := vmTNewOVS(t)
	ns, vm := vmTOnBridge(t, o, 2)
	for _, i := range []string{"0", "1"} {
		runCmdOK(t, ns, "qos add vm0 "+i+" rate 1 mbit")
		runCmdOK(t, ns, "vm net disconnect vm0 "+i)
	}
	o.calls(t)

	if got := runCmd(t, ns, "clear qos vm0 1")[0].Error; got != "" {
		t.Errorf("clear qos: error %q, want none", got)
	}
	if got := o.calls(t); got != "" {
		t.Errorf("commands of clear qos %q, want none", got)
	}
	// nothing is left to clear
	runCmdErr(t, ns, "clear qos vm0 1")

	for _, i := range []string{"0", "1"} {
		runCmdOK(t, ns, "vm net connect vm0 "+i+" lan1 lo")
	}
	if got, err := vm.Info("qos"); got != "[0: rate 1mbit]" || err != nil {
		t.Errorf("qos column after the connect %q, error %v, want only the QoS of interface 0", got, err)
	}
}

// Bug: the QoS commands made a destroyed bridge again.
func TestQosDestroyedBridge(t *testing.T) {
	o := vmTNewOVS(t)
	ns, _ := vmTOnBridge(t, o, 1)
	runCmdOK(t, ns, "bridge destroy lo")
	// vmTNewOVS destroys the bridge at the end
	defer bridges.Get("lo")
	o.fail(t, "br-exists")
	o.calls(t)

	for _, cmd := range []string{"qos add vm0 0 loss 5", "clear qos vm0 0", "clear qos vm0"} {
		if got, want := runCmdErr(t, ns, cmd), `bridge "lo" does not exist`; got != want {
			t.Errorf("%v: got %q, want %q", cmd, got, want)
		}
	}
	if got := o.calls(t); strings.Contains(got, "add-br") {
		t.Errorf("Open vSwitch commands %q, want no add-br", got)
	}
}

func TestParseQos(t *testing.T) {
	for args, want := range map[string]bridge.QosOption{
		"rate 1 kbit":  {Type: bridge.Rate, Value: "1kbit"},
		"rate 20 mbit": {Type: bridge.Rate, Value: "20mbit"},
		"rate 3 gbit":  {Type: bridge.Rate, Value: "3gbit"},
		"loss 0":       {Type: bridge.Loss, Value: "0"},
		"loss 99.9":    {Type: bridge.Loss, Value: "99.9"},
		"loss 0.50":    {Type: bridge.Loss, Value: "0.50"},
		"delay 7":      {Type: bridge.Delay, Value: "7ms"},
		"delay 1.5s":   {Type: bridge.Delay, Value: "1.5s"},
		"delay 100us":  {Type: bridge.Delay, Value: "100us"},
		"delay 100ns":  {Type: bridge.Delay, Value: "100ns"},
		"delay 0":      {Type: bridge.Delay, Value: "0"},
	} {
		if got, err := cliParseQos(minicli.MustCompile("qos add vm0 0 " + args)); err != nil || got != want {
			t.Errorf("qos add vm0 0 %v = %+v, %v, want %+v", args, got, err, want)
		}
	}

	vm := vmTKVM(t, 1, "vm0", NetConfig{VLAN: 101, Bridge: "lo", Tap: "vmt0"})
	netTErrors(t, vmcTNamespace(t, vm), []struct{ cmd, err string }{
		{"qos add vm0 0 rate -1 mbit", "invalid rate: `-1`"},
		{"qos add vm0 0 rate 1.5 mbit", "invalid rate: `1.5`"},
		{"qos add vm0 0 loss 100", "invalid loss: `100`"},
		{"qos add vm0 0 loss -1", "invalid loss: `-1`"},
		{"qos add vm0 0 loss x", "invalid loss: `x`"},
		// Bug: tc refused these, and the earlier QoS was lost
		{"qos add vm0 0 rate 0 mbit", "invalid rate: `0`"},
		{"qos add vm0 0 loss NaN", "invalid loss: `NaN`"},
		{"qos add vm0 0 loss +5", "invalid loss: `+5`"},
		{"qos add vm0 0 loss 1_0", "invalid loss: `1_0`"},
		{"qos add vm0 0 delay 1m", "invalid duration: `1m`: the unit must be ns, us, ms, or s"},
		{"qos add vm0 0 delay 1h", "invalid duration: `1h`: the unit"},
		{"qos add vm0 0 delay 1s500ms", "invalid duration: `1s500ms`: the unit"},
		{"qos add vm0 0 delay 1µs", "invalid duration: `1µs`: the unit"},
		{"qos add vm0 0 delay x", "invalid duration: `x`"},
		{"qos add vm0 0 delay -5ms", "delay cannot be negative"},
		{"qos add vm0 all loss 5", "wildcard qos not implemented"},
		{"qos add vm0 x loss 5", "invalid tap index x"},
		{"qos add vm0 1 loss 5", "invalid tap index specified: 1"},
		{"clear qos vm0 x", "invalid tap index x"},
		{"clear qos vm0 1", "invalid tap index specified: 1"},
	})
}

func TestClearAllQos(t *testing.T) {
	// Bug: with no index, the command failed with "invalid tap index "
	for _, cmd := range []string{"clear qos vm0 all", "clear qos vm0"} {
		t.Run(cmd, func(t *testing.T) {
			o := vmTNewOVS(t)
			ns, vm := vmTOnBridge(t, o, 2)
			runCmdOK(t, ns, "qos add vm0 0 loss 5")
			runCmdOK(t, ns, "qos add vm0 1 rate 1 mbit")

			runCmdOK(t, ns, cmd)
			if got, err := vm.Info("qos"); got != "[]" || err != nil {
				t.Errorf("qos column %q, error %v, want none", got, err)
			}
		})
	}
}

// Bug: a disconnected interface made "clear qos <vm> all" fail, and the QoS
// commands then made the default bridge.
func TestQosDisconnectedInterface(t *testing.T) {
	o := vmTNewOVS(t)
	ns, vm := vmTOnBridge(t, o, 2)
	for _, i := range []string{"0", "1"} {
		runCmdOK(t, ns, "qos add vm0 "+i+" loss 5")
	}
	runCmdOK(t, ns, "vm net disconnect vm0 0")
	o.calls(t)

	netTErrors(t, ns, []struct{ cmd, err string }{
		{"clear qos vm0 all", ""},
		{"clear qos vm0 all", ""},
		{"clear qos vm0 0", "tap vmt0 not found"},
		{"qos add vm0 0 loss 5", "tap vmt0 not found"},
	})
	if got := o.calls(t); got != "" {
		t.Errorf("Open vSwitch commands %q, want none", got)
	}

	runCmdOK(t, ns, "vm net connect vm0 0 lan1 lo")
	if got, err := vm.Info("qos"); got != "[]" || err != nil {
		t.Errorf("qos column after the connect %q, error %v, want none", got, err)
	}
}
