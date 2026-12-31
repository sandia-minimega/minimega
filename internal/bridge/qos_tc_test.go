// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// TestQosOnDevice checks the queue discipline that the kernel has after each
// change.
func TestQosOnDevice(t *testing.T) {
	testenv.RequirePrivileged(t, "tc", "ip")
	testenv.NetNS(t)

	const name = "mmtqos"
	cleanupLinks(t, name)
	if err := createTap(name); err != nil {
		t.Fatal(err)
	}

	b := newTestBridge(&fakeReaper{})
	if err := b.RecoverTap(name, "", 5, false); err != nil {
		t.Fatal(err)
	}

	qdisc := func() string {
		t.Helper()
		out, err := exec.Command("tc", "qdisc", "show", "dev", name).CombinedOutput()
		if err != nil {
			t.Fatalf("tc qdisc show: %v: %s", err, out)
		}
		return string(out)
	}
	update := func(typ QosType, value string, want ...string) {
		t.Helper()
		if err := b.UpdateQos(name, QosOption{typ, value}); err != nil {
			t.Fatalf("UpdateQos %v: %v", value, err)
		}
		got := qdisc()
		for _, v := range want {
			if !strings.Contains(got, v) {
				t.Errorf("after %v: no %q in %s", value, v, got)
			}
		}
	}

	update(Rate, "1mbit", "tbf", "rate 1Mbit")
	if err := b.RemoveQos(name); err != nil {
		t.Fatal(err)
	}
	if got := qdisc(); strings.Contains(got, "tbf") {
		t.Errorf("tbf after RemoveQos: %s", got)
	}

	update(Delay, "100ms", "netem", "delay 100ms")
	update(Loss, "5", "netem", "delay 100ms", "loss 5%")
	if err := b.RemoveQos(name); err != nil {
		t.Fatal(err)
	}

	if err := b.UpdateQos(name, QosOption{Rate, "0mbit"}); err == nil || err.Error() == "" {
		t.Errorf("UpdateQos with the rate 0mbit = %v, want the text of tc", err)
	}
	if got := qdisc(); strings.Contains(got, "tbf") {
		t.Errorf("tbf after a rate that tc refuses: %s", got)
	}
	if got := b.GetQos(name); got != nil {
		t.Errorf("GetQos after a rate that tc refuses: %v", got)
	}

	// a qdisc or a device that is gone counts as removed, the device goes last
	for _, args := range [][]string{
		{"tc", "qdisc", "del", "dev", name, "root"},
		{"ip", "link", "del", name},
	} {
		update(Loss, "5", "netem", "loss 5%")
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v: %s", args, err, out)
		}
		if err := b.RemoveQos(name); err != nil {
			t.Errorf("RemoveQos after %v: %v", args, err)
		}
		if got := b.GetQos(name); got != nil {
			t.Errorf("GetQos after %v: %v", args, got)
		}
	}
}
