package bridge

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"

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

// Bug: AddBond of one tap failed, so a VM did not launch with a bond whose
// other interfaces left it before the save of its configuration.
func TestAddBondOneTap(t *testing.T) {
	b, m, vlans := bondModel(t)
	add := func() error {
		_, err := b.AddBond("bond0", "active-backup", "active", true, map[string]int{"t0": 10}, 40)
		return err
	}

	m.fail = func(cmd []string) bool { return cmd[0] == "set" }
	if err := add(); err == nil {
		t.Fatal("AddBond did not fail")
	}
	checkTags(t, m, vlans)
	if len(b.bonds) != 0 || b.taps["t0"].Bond != "" {
		t.Errorf("after a failed AddBond: bonds %v, t0 %+v", b.bonds, b.taps["t0"])
	}
	m.fail = nil

	if err := add(); err != nil {
		t.Fatal(err)
	}
	checkTags(t, m, map[string]int{"bond0": 40, "t1": 20, "t2": 30})
	if p, _ := m.port("bond0"); !slices.Equal(p.ifaces, []string{"t0"}) || b.taps["t0"].Bond != "bond0" {
		t.Errorf("interfaces of bond0: %v, t0 %+v, want t0 in bond0", p.ifaces, b.taps["t0"])
	}
	if want := "-- set port bond0 tag=40 lacp=active other_config:lacp-fallback-ab=true bond_mode=active-backup"; !m.cmds.has(want) {
		t.Errorf("missing %q in %q", want, m.cmds.cmds)
	}

	if err := b.DeleteBond("bond0"); err != nil {
		t.Fatal(err)
	}
	checkTags(t, m, vlans)

	// the tap takes the bond with it
	if err := add(); err != nil {
		t.Fatal(err)
	}
	if err := b.RemoveTap("t0"); err != nil {
		t.Fatal(err)
	}
	checkTags(t, m, map[string]int{"t1": 20, "t2": 30})
	if len(b.bonds) != 0 {
		t.Errorf("bonds after the last tap left: %v", b.bonds)
	}

	// Bug: ovs-vsctl refused such a name with no quotes
	for _, name := range []string{"a:b", "a=b", "a[b"} {
		b, m, _ := bondModel(t)
		if err := b.AddTap("t"+name, "", 5, false); err != nil {
			t.Fatal(err)
		}
		if _, err := b.AddBond(name, "active-backup", "off", false, map[string]int{"t" + name: 5}, 40); err != nil {
			t.Errorf("bond %v: %v", name, err)
			continue
		}
		checkTags(t, m, map[string]int{name: 40, "t0": 10, "t1": 20, "t2": 30})
	}
}

// A DeleteBond that failed after del-port lost the taps, and a retry failed.
func TestDeleteBondRetry(t *testing.T) {
	b, m, vlans := bondModel(t)
	if err := b.AddTap("t3", "", 0, false); err != nil {
		t.Fatal(err)
	}
	vlans["t3"] = 0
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
	if m.cmds.has("tag=0") {
		t.Errorf("a tap with VLAN 0 got a tag: %q", m.cmds.cmds)
	}
	for name, tap := range b.taps {
		if tap.Bond != "" {
			t.Errorf("tap %v still names the bond %v", name, tap.Bond)
		}
	}
	if err := b.DeleteBond("bond0"); err == nil {
		t.Error("DeleteBond of a bond that is gone did not fail")
	}
}

// RemoveTap left the tap in the bond port of Open vSwitch.
func TestRemoveTapFromBond(t *testing.T) {
	b, m, _ := bondModel(t)
	if _, err := b.AddBond("bond0", "active-backup", "off", false, map[string]int{"t0": 10, "t1": 20}, 40); err != nil {
		t.Fatal(err)
	}

	m.fail = func(cmd []string) bool { return cmd[0] == "remove" && strings.EqualFold(cmd[1], "port") }
	if err := b.RemoveTap("t0"); err == nil {
		t.Error("RemoveTap did not return the error of ovs-vsctl")
	}
	if _, ok := b.bonds["bond0"]["t0"]; !ok || b.taps["t0"] == nil {
		t.Errorf("after a failed RemoveTap: bonds %v, taps %v, want t0 in both", b.bonds, tapNames(b))
	}

	m.fail = nil
	if err := b.RemoveTap("t0"); err != nil {
		t.Fatal(err)
	}
	if p, _ := m.port("bond0"); !reflect.DeepEqual(p.ifaces, []string{"t1"}) {
		t.Errorf("interfaces of bond0: %v, want [t1]", p.ifaces)
	}
	if err := b.AddTap("t0", "", 5, false); err != nil {
		t.Fatalf("AddTap after RemoveTap: %v", err)
	}
	checkTags(t, m, map[string]int{"bond0": 40, "t0": 5, "t2": 30})

	// the last tap takes the bond with it
	if err := b.RemoveTap("t1"); err != nil {
		t.Fatal(err)
	}
	checkTags(t, m, map[string]int{"t0": 5, "t2": 30})
	if len(b.bonds) != 0 {
		t.Errorf("bonds after the last tap left: %v", b.bonds)
	}
}

// RemoveTap of the last tap forgot the tap when the delete of the bond failed.
func TestRemoveLastBondedTapFails(t *testing.T) {
	b, m, _ := bondModel(t)
	if _, err := b.AddBond("bond0", "active-backup", "off", false, map[string]int{"t0": 10, "t1": 20}, 40); err != nil {
		t.Fatal(err)
	}
	if err := b.RemoveTap("t0"); err != nil {
		t.Fatal(err)
	}

	m.fail = func(cmd []string) bool { return cmd[0] == "del-port" }
	if err := b.RemoveTap("t1"); err == nil || !strings.Contains(err.Error(), "injected") {
		t.Errorf("RemoveTap = %v, want the error of ovs-vsctl", err)
	}
	if vlan, ok := b.bonds["bond0"]["t1"]; !ok || vlan != 20 || b.taps["t1"] == nil {
		t.Errorf("after a failed RemoveTap: bonds %v, taps %v, want t1 with VLAN 20 in both", b.bonds, tapNames(b))
	}

	m.fail = nil
	if err := b.RemoveTap("t1"); err != nil {
		t.Fatalf("second RemoveTap: %v", err)
	}
	if err := b.AddTap("t1", "", 5, false); err != nil {
		t.Fatalf("AddTap after RemoveTap: %v", err)
	}
	checkTags(t, m, map[string]int{"t1": 5, "t2": 30})
}

// The ports of a bond can be gone, for example after a delete with ovs-vsctl. The
// commands of a bond then failed for good.
func TestBondPortsGone(t *testing.T) {
	// lose deletes a port in Open vSwitch only
	lose := func(m *ovsModel, port string) {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.ports, port)
	}
	bond := func(t *testing.T) (*Bridge, *ovsModel) {
		b, m, _ := bondModel(t)
		if _, err := b.AddBond("bond0", "active-backup", "off", false, map[string]int{"t0": 10, "t1": 20}, 40); err != nil {
			t.Fatal(err)
		}
		return b, m
	}

	t.Run("add", func(t *testing.T) {
		b, m, _ := bondModel(t)
		lose(m, "t0")
		if _, err := b.AddBond("bond0", "active-backup", "off", false, map[string]int{"t0": 10, "t1": 20}, 40); err != nil {
			t.Fatal(err)
		}
		checkTags(t, m, map[string]int{"bond0": 40, "t2": 30})
	})
	t.Run("delete", func(t *testing.T) {
		b, m := bond(t)
		lose(m, "bond0")
		if err := b.DeleteBond("bond0"); err != nil {
			t.Fatal(err)
		}
		checkTags(t, m, map[string]int{"t0": 10, "t1": 20, "t2": 30})
	})
	t.Run("remove the taps", func(t *testing.T) {
		b, m := bond(t)
		lose(m, "bond0")
		for _, tap := range []string{"t0", "t1"} {
			if err := b.RemoveTap(tap); err != nil {
				t.Fatal(err)
			}
		}
		checkTags(t, m, map[string]int{"t2": 30})
		if len(b.bonds) != 0 {
			t.Errorf("bonds after the last tap left: %v", b.bonds)
		}
	})
}

// RecoverBond changed the bridge without bridgeLock.
func TestRecoverBondLocks(t *testing.T) {
	b := newTestBridge(&fakeReaper{})
	b.taps["t0"] = &Tap{Name: "t0"}

	done := make(chan error, 1)

	bridgeLock.Lock()
	go func() { done <- b.RecoverBond("bond0", map[string]int{"t0": 10}) }()

	select {
	case <-done:
		bridgeLock.Unlock()
		t.Fatal("RecoverBond returned while the test held bridgeLock")
	case <-time.After(100 * time.Millisecond):
	}
	bridgeLock.Unlock()

	polltest.Within(t, "RecoverBond", func() {
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}

// RecoverBond marked some taps before it found an unknown one.
func TestRecoverBond(t *testing.T) {
	b := newTestBridge(&fakeReaper{})
	vlans := map[string]int{}
	for i := range 8 {
		name := fmt.Sprintf("t%d", i)
		b.taps[name] = &Tap{Name: name}
		vlans[name] = i
	}
	brs := bridgesWith(b)

	bad := maps.Clone(vlans)
	bad["missing"] = 1
	// the order of a map is random: one call can find the unknown tap first
	for range 50 {
		if err := b.RecoverBond("bond0", bad); err == nil || !strings.Contains(err.Error(), "missing") {
			t.Fatalf("RecoverBond with an unknown tap: %v", err)
		}
	}
	if bonds := brs.Info()[0].Bonds; len(bonds) != 0 {
		t.Errorf("bonds after a failed RecoverBond: %v", bonds)
	}
	for name, tap := range b.taps {
		if tap.Bond != "" {
			t.Errorf("tap %v is in bond %v after a failed RecoverBond", name, tap.Bond)
		}
	}

	if err := b.RecoverBond("bond0", vlans); err != nil {
		t.Fatal(err)
	}
	if got := brs.Info()[0].Bonds["bond0"]; len(got) != len(vlans) {
		t.Errorf("taps of bond0: %v, want the taps in %v", got, vlans)
	}
	if tap, err := brs.FindTap("t0"); err != nil || tap.Bond != "bond0" {
		t.Errorf("t0 = %+v, %v, want bond0", tap, err)
	}
}

func TestAddBondOptions(t *testing.T) {
	b, m, vlans := bondModel(t)
	b.bondChan = make(chan string, 1)
	b.bondChan <- "mega_bond7"

	name, err := b.AddBond("", "balance-tcp", "active", true, vlans, 40)
	if err != nil || name != "mega_bond7" {
		t.Fatalf("AddBond = %q, %v, want mega_bond7", name, err)
	}
	if want := "-- set port mega_bond7 tag=40 lacp=active other_config:lacp-fallback-ab=true bond_mode=balance-tcp"; !m.cmds.has(want) {
		t.Errorf("missing %q in %q", want, m.cmds.cmds)
	}
	for _, tap := range b.taps {
		if tap.Bond != name {
			t.Errorf("tap %v is in bond %q, want %v", tap.Name, tap.Bond, name)
		}
	}

	if _, err := b.AddBond(name, "active-backup", "off", false, map[string]int{}, 1); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("AddBond with a taken name: %v", err)
	}
}

// Bug: the counter of the bond names starts again after a restart, so AddBond took
// the name of a recovered bond and failed.
func TestAddBondSkipsUsedNames(t *testing.T) {
	for _, tc := range []struct {
		name string
		use  func(b, other *Bridge) error // mega_bond0
	}{
		{"bond", func(b, _ *Bridge) error { return b.RecoverBond("mega_bond0", map[string]int{"t0": 10}) }},
		{"bond of a second bridge", func(_, other *Bridge) error { return other.RecoverBond("mega_bond0", map[string]int{"x0": 10}) }},
		{"tap", func(b, _ *Bridge) error { return b.RecoverTap("mega_bond0", "", 5, true) }},
		{"tap of a second bridge", func(_, other *Bridge) error { return other.RecoverTap("mega_bond0", "", 5, true) }},
		{"trunk", func(b, _ *Bridge) error { b.trunks["mega_bond0"] = true; return nil }},
		{"trunk of a second bridge", func(_, other *Bridge) error { other.trunks["mega_bond0"] = true; return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, m, vlans := bondModel(t)
			other := newTestBridge(ovsReaper{})
			other.Name = "other"
			other.taps["x0"] = &Tap{Name: "x0"}
			bridgesWith(b, other)
			b.bondChan = make(chan string, 2)
			b.bondChan <- "mega_bond0"
			b.bondChan <- "mega_bond1"
			if err := tc.use(b, other); err != nil {
				t.Fatal(err)
			}

			got, err := b.AddBond("", "active-backup", "off", false, vlans, 40)
			if err != nil || got != "mega_bond1" {
				t.Errorf("AddBond = %q, %v, want mega_bond1", got, err)
			}
			if p, ok := m.port("mega_bond1"); !ok || len(p.ifaces) != len(vlans) {
				t.Errorf("port mega_bond1 = %+v, %v, want the taps %v", p, ok, vlans)
			}
		})
	}
}

// Destroy of a bond member keeps the bond until its last tap goes.
func TestDestroyBondedTaps(t *testing.T) {
	b, m, _ := bondModel(t)
	if _, err := b.AddBond("bond0", "active-backup", "off", false, map[string]int{"t0": 10, "t1": 20}, 40); err != nil {
		t.Fatal(err)
	}

	lines := recordLog(t, log.ERROR)
	for i, want := range []map[string]int{{"bond0": 40, "t2": 30}, {"t2": 30}} {
		if err := b.DestroyTap(fmt.Sprintf("t%d", i)); err != nil {
			t.Fatal(err)
		}
		if err := b.ReapTaps(); err != nil {
			t.Fatal(err)
		}
		checkTags(t, m, want)
	}
	if len(b.bonds) != 0 {
		t.Errorf("bonds after the last tap: %v", b.bonds)
	}
	if got := lines(""); len(got) != 0 {
		t.Errorf("errors in the log: %q", got)
	}
}

// DestroyTap left the interface of the tap in the bond port of Open vSwitch.
func TestDestroyTapLeavesBond(t *testing.T) {
	b, m, vlans := bondModel(t)
	if _, err := b.AddBond("bond0", "active-backup", "off", false, vlans, 40); err != nil {
		t.Fatal(err)
	}

	if err := b.DestroyTap("t0"); err != nil {
		t.Fatal(err)
	}
	if p, _ := m.port("bond0"); len(p.ifaces) != 2 || slices.Contains(p.ifaces, "t0") {
		t.Errorf("interfaces of bond0: %v, want t1 and t2", p.ifaces)
	}
	if err := b.AddTap("t0", "", 5, false); err != nil {
		t.Errorf("AddTap of a new tap with the same name: %v", err)
	}

	// the tap goes away even when Open vSwitch fails
	m.fail = func(cmd []string) bool { return cmd[0] == "remove" }
	if err := b.DestroyTap("t1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.bonds["bond0"]["t1"]; ok || !b.taps["t1"].Defunct {
		t.Errorf("after DestroyTap: bonds %v, t1 %+v", b.bonds, b.taps["t1"])
	}
}

// A bond whose delete fails when its last tap goes stays, and DeleteBond works.
func TestDestroyLastBondedTapFails(t *testing.T) {
	b, m, _ := bondModel(t)
	if _, err := b.AddBond("bond0", "active-backup", "off", false, map[string]int{"t0": 10, "t1": 20}, 40); err != nil {
		t.Fatal(err)
	}

	m.fail = func(cmd []string) bool { return cmd[0] == "del-port" && cmd[2] == "bond0" }
	for _, tap := range []string{"t0", "t1"} {
		if err := b.DestroyTap(tap); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := bridgesWith(b).Info()[0].Bonds["bond0"]; !ok {
		t.Error("the bridge forgot a bond that Open vSwitch still has")
	}

	m.fail = nil
	if err := b.DeleteBond("bond0"); err != nil {
		t.Fatal(err)
	}
	checkTags(t, m, map[string]int{"t2": 30})
}

// A port that the bridge does not know as a tap can join and leave a bond.
func TestBondWithUnknownTap(t *testing.T) {
	b, m, _ := bondModel(t)
	m.ports["stray"] = modelPort{tag: 3, ifaces: []string{"stray"}}

	if _, err := b.AddBond("bond0", "active-backup", "off", false, map[string]int{"t0": 10, "stray": 3}, 40); err != nil {
		t.Fatal(err)
	}
	checkTags(t, m, map[string]int{"bond0": 40, "t1": 20, "t2": 30})
	if err := b.DeleteBond("bond0"); err != nil {
		t.Fatal(err)
	}
	checkTags(t, m, map[string]int{"t0": 10, "t1": 20, "t2": 30, "stray": 3})
}
