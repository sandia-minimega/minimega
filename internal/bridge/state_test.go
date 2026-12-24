// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"maps"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"
)

// checkModel fails t unless Open vSwitch has what the bridge says it has.
func checkModel(t *rapid.T, m *ovsModel, bs Bridges) {
	t.Helper()

	info := bs.Info()[0]

	want, got := map[string]int{}, map[string]int{}
	for _, name := range stateTaps {
		if tap, err := bs.FindTap(name); err == nil && tap.Bond == "" {
			want[name] = tap.VLAN
		}
	}
	for bond, taps := range info.Bonds {
		p, ok := m.port(bond)
		want[bond] = p.tag
		for _, name := range taps {
			if tap, err := bs.FindTap(name); err == nil && (!ok || tap.Bond != bond || !slices.Contains(p.ifaces, name)) {
				t.Errorf("tap %+v is a member of %v, whose port has the interfaces %v", tap, bond, p.ifaces)
			}
		}
	}
	for _, name := range m.portNames() {
		p, _ := m.port(name)
		got[name] = p.tag
	}
	if d := cmp.Diff(want, got); d != "" {
		t.Errorf("tags of the ports (-bridge +Open vSwitch):\n%s", d)
	}

	mirrors := []string{}
	for _, name := range info.Mirrors {
		mirrors = append(mirrors, "mirror-"+name)
	}
	if d := cmp.Diff(mirrors, append([]string{}, m.mirrorNames()...)); d != "" {
		t.Errorf("mirrors (-bridge +Open vSwitch):\n%s", d)
	}
}

var (
	stateTaps  = []string{"t0", "t1", "t2", "t3", "t4"}
	stateBonds = []string{"bond0", "bond1"}
)

// TestBridgeStateMachine runs random operations, some of which fail, and
// checks after each reap that the bridge and Open vSwitch agree.
func TestBridgeStateMachine(t *testing.T) {
	m := useOVSModel(t, "test_bridge")

	rapid.Check(t, func(t *rapid.T) {
		m.ports, m.mirrors, m.fail = map[string]modelPort{}, map[string]string{}, nil
		b := newTestBridge(ovsReaper{})
		bs := bridgesWith(b)

		tap := func(t *rapid.T) string { return rapid.SampledFrom(stateTaps).Draw(t, "tap") }
		bond := func(t *rapid.T) string { return rapid.SampledFrom(stateBonds).Draw(t, "bond") }
		vlan := func(t *rapid.T) int { return rapid.IntRange(1, 9).Draw(t, "vlan") }

		reap := func(t *rapid.T) {
			m.fail = nil
			if err := bs.ReapTaps(); err != nil {
				t.Errorf("ReapTaps: %v", err)
			}
			checkModel(t, m, bs)
		}

		// an operation can fail, for example for an unknown tap: only the state
		// after it matters
		t.Repeat(map[string]func(*rapid.T){
			"CreateHostTap": func(t *rapid.T) { b.CreateHostTap(tap(t), vlan(t)) },
			"DestroyTap":    func(t *rapid.T) { b.DestroyTap(tap(t)) },
			"RemoveTap": func(t *rapid.T) {
				name := tap(t)
				_, live := bs.FindTap(name)
				if err := b.RemoveTap(name); err != nil || live != nil || m.fail != nil {
					return
				}
				for _, port := range m.portNames() {
					if p, _ := m.port(port); slices.Contains(p.ifaces, name) {
						t.Errorf("RemoveTap left %v in the port %v", name, port)
					}
				}
			},
			"AddTap": func(t *rapid.T) { b.AddTap(tap(t), "", vlan(t), false) },
			"CreateMirror": func(t *rapid.T) {
				b.CreateMirror(rapid.SampledFrom(append([]string{""}, stateTaps...)).Draw(t, "src"), tap(t), "exp")
			},
			"DestroyMirror": func(t *rapid.T) { b.DestroyMirror(tap(t)) },
			"AddBond": func(t *rapid.T) {
				// only live VM taps with no bond can be bonded
				free := map[string]int{}
				for _, name := range stateTaps {
					if v, err := bs.FindTap(name); err == nil && v.Bond == "" && !v.Host {
						free[name] = v.VLAN
					}
				}
				if len(free) == 0 {
					t.Skip("no free tap")
				}
				names := slices.Sorted(maps.Keys(free))
				n := rapid.IntRange(1, len(names)).Draw(t, "members")
				for _, name := range rapid.Permutation(names).Draw(t, "order")[n:] {
					delete(free, name)
				}
				b.AddBond(bond(t), "active-backup", "off", false, free, vlan(t))
			},
			"DeleteBond": func(t *rapid.T) { b.DeleteBond(bond(t)) },
			"failNext": func(t *rapid.T) {
				// Open vSwitch fails from this part on, until the next reap
				n := rapid.IntRange(0, 3).Draw(t, "part")
				m.fail = func([]string) bool {
					n--
					return n < 0
				}
			},
			"ReapTaps": reap,
		})
		reap(t)
	})
}
