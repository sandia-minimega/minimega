package bridge

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// fakeOVS puts a fake ovs-vsctl on PATH that records its arguments, and
// returns a func reading the recorded commands.
func fakeOVS(t *testing.T) func() []string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	script := "#!/bin/sh\necho \"$@\" >> " + log + "\n"
	if err := os.WriteFile(filepath.Join(dir, "ovs-vsctl"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return func() []string {
		b, _ := os.ReadFile(log)
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
}

func TestAddBondInvalidKeepsTaps(t *testing.T) {
	for _, tc := range []struct{ mode, lacp string }{
		{"balance-tcp", "off"},
		{"Balance-TCP", "active"},
		{"bogus", "off"},
	} {
		cmds := fakeOVS(t)
		b := &Bridge{Name: "br0", bonds: map[string]map[string]int{}, taps: map[string]*Tap{}}

		_, err := b.AddBond("bond0", tc.mode, tc.lacp, false, map[string]int{"tap0": 1, "tap1": 1}, 1)
		if err == nil {
			t.Fatalf("%v/%v: expected error", tc.mode, tc.lacp)
		}

		// the VM's taps must still be on the bridge: nothing removed them
		for _, c := range cmds() {
			if strings.Contains(c, "del-port") {
				t.Errorf("%v/%v: taps removed from OVS despite error: %q", tc.mode, tc.lacp, c)
			}
		}
	}
}

// bondModel returns a bridge with the taps t0, t1, and t2, each with its own
// VLAN, on an ovsModel.
func bondModel(t *testing.T) (*Bridge, *ovsModel, map[string]int) {
	t.Helper()

	m := useOVSModel(t, "test_bridge")
	b := newTestBridge(ovsReaper{})
	vlans := map[string]int{"t0": 10, "t1": 20, "t2": 30}
	for tap, vlan := range vlans {
		if err := b.AddTap(tap, "", vlan, false); err != nil {
			t.Fatal(err)
		}
	}

	return b, m, vlans
}

// checkTags fails the test unless the ports of m are the taps in vlans, each
// with its VLAN as the tag.
func checkTags(t *testing.T, m *ovsModel, vlans map[string]int) {
	t.Helper()

	got := map[string]int{}
	for _, name := range m.portNames() {
		p, _ := m.port(name)
		got[name] = p.tag
	}
	if d := cmp.Diff(vlans, got); d != "" {
		t.Errorf("tags of the ports (-want +got):\n%s", d)
	}
}

// AddBond left taps off the bridge when it failed after the first del-port.
func TestAddBondFailureKeepsTaps(t *testing.T) {
	for name, newFail := range map[string]func() func([]string) bool{
		"second del-port": func() func([]string) bool {
			var n int
			return func(cmd []string) bool {
				if cmd[0] == "del-port" {
					n++
				}
				return cmd[0] == "del-port" && n == 2
			}
		},
		"add-bond and the roll-back": func() func([]string) bool {
			return func(cmd []string) bool { return cmd[0] == "add-bond" || cmd[0] == "add-port" }
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, m, vlans := bondModel(t)

			m.fail = newFail()
			if _, err := b.AddBond("bond0", "active-backup", "off", false, maps.Clone(vlans), 40); err == nil {
				t.Fatal("AddBond did not fail")
			}
			checkTags(t, m, vlans)
			if len(b.bonds) != 0 {
				t.Errorf("bonds after a failed AddBond: %v", b.bonds)
			}

			m.fail = nil
			if _, err := b.AddBond("bond0", "active-backup", "off", false, maps.Clone(vlans), 40); err != nil {
				t.Fatal(err)
			}
			checkTags(t, m, map[string]int{"bond0": 40})
		})
	}
}

// A DeleteBond that failed after del-port lost the taps, and a retry failed.
func TestDeleteBondRetry(t *testing.T) {
	b, m, vlans := bondModel(t)
	if _, err := b.AddBond("bond0", "active-backup", "off", false, maps.Clone(vlans), 40); err != nil {
		t.Fatal(err)
	}

	var n int
	m.fail = func(cmd []string) bool {
		if cmd[0] == "add-port" {
			n++
		}
		return cmd[0] == "add-port" && n == 2
	}
	if err := b.DeleteBond("bond0"); err == nil {
		t.Fatal("DeleteBond did not fail")
	}
	checkTags(t, m, map[string]int{"bond0": 40})

	m.fail = nil
	if err := b.DeleteBond("bond0"); err != nil {
		t.Fatalf("second DeleteBond: %v", err)
	}
	checkTags(t, m, vlans)
	for name, tap := range b.taps {
		if tap.Bond != "" {
			t.Errorf("tap %v still names the bond %v", name, tap.Bond)
		}
	}
	if err := b.DeleteBond("bond0"); err == nil {
		t.Error("DeleteBond of a bond that is gone did not fail")
	}
}
