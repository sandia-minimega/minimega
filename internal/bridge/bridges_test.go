// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"errors"
	"sort"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestBridgesQueries(t *testing.T) {
	b0, b1 := newTestBridge(&fakeReaper{}), newTestBridge(&fakeReaper{})
	b0.Name, b1.Name = "b0", "b1"
	b1.preExist = false

	b0.trunks = map[string]bool{"eth3": true, "eth1": true, "eth2": true}
	b0.tunnels = map[string]bool{"tun3": true, "tun1": true, "tun2": true}
	b0.mirrors = map[string]bool{"m3": true, "m1": true, "m2": true}
	b0.config["fail-mode"] = "secure"
	b0.taps = map[string]*Tap{
		"host": {Name: "host", VLAN: 30, Host: true},
		"vm0":  {Name: "vm0", VLAN: 20, Bond: "bond0"},
		"vm1":  {Name: "vm1", VLAN: 10, Bond: "bond0"},
		"vm2":  {Name: "vm2", VLAN: 10, Bond: "bond0"},
		"vm3":  {Name: "vm3", VLAN: 10, Bond: "bond0"},
		"gone": {Name: "gone", VLAN: 99, Host: true, Defunct: true},
	}
	b0.bonds["bond0"] = map[string]int{"vm2": 10, "vm0": 20, "vm3": 10, "vm1": 10}
	b1.taps["far"] = &Tap{Name: "far", VLAN: 5}

	bs := bridgesWith(b0, b1)
	bs.Default = "b1"

	names := bs.Names()
	sort.Strings(names)
	if d := cmp.Diff([]string{"b0", "b1"}, names); d != "" {
		t.Errorf("Names (-want +got):\n%s", d)
	}

	for name, want := range map[string]*Bridge{"": b1, "b0": b0, "b2": nil} {
		if got, ok := bs.Lookup(name); got != want || ok != (want != nil) {
			t.Errorf("Lookup(%q) = %p, %v, want %p", name, got, ok, want)
		}
	}

	if got := bs.HostTaps(); len(got) != 1 || got[0].Name != "host" {
		t.Errorf("HostTaps() = %+v, want only host", got)
	}

	for name, want := range map[string]bool{"far": true, "vm0": true, "gone": false, "none": false} {
		if tap, err := bs.FindTap(name); (err == nil) != want || want && tap.Name != name {
			t.Errorf("FindTap(%v) = %+v, %v, want found %v", name, tap, err, want)
		}
	}

	infos := bs.Info()
	sort.Slice(infos, func(i, j int) bool { return infos[i].Name < infos[j].Name })
	want := []BridgeInfo{
		{
			Name:     "b0",
			PreExist: true,
			VLANs:    []int{10, 20, 30},
			Trunks:   []string{"eth1", "eth2", "eth3"},
			Tunnels:  []string{"tun1", "tun2", "tun3"},
			Mirrors:  []string{"m1", "m2", "m3"},
			Bonds:    map[string][]string{"bond0": {"vm0", "vm1", "vm2", "vm3"}},
			Config:   map[string]string{"fail-mode": "secure"},
		},
		{Name: "b1", VLANs: []int{5}, Bonds: map[string][]string{}, Config: map[string]string{}},
	}
	if d := cmp.Diff(want, infos); d != "" {
		t.Errorf("Info (-want +got):\n%s", d)
	}
}

func TestNamespaceTaps(t *testing.T) {
	b0, b1 := newTestBridge(&fakeReaper{}), newTestBridge(&fakeReaper{})
	b0.Name, b1.Name = "b0", "b1"
	b0.taps = map[string]*Tap{
		"vm0":  {Name: "vm0", Namespace: "exp", Owner: "vm"},
		"gone": {Name: "gone", Namespace: "exp", Owner: "vm", Defunct: true},
		"none": {Name: "none"},
	}
	b1.taps = map[string]*Tap{
		"host": {Name: "host", Namespace: "exp", Host: true},
		"far":  {Name: "far", Namespace: "exp2", Owner: "vm"},
	}
	bs := bridgesWith(b0, b1)

	for namespace, want := range map[string][]string{"exp": {"host", "vm0"}, "exp2": {"far"}, "other": nil} {
		got := bs.NamespaceTaps(namespace)
		sort.Strings(got)
		if d := cmp.Diff(want, got); d != "" {
			t.Errorf("NamespaceTaps(%v) (-want +got):\n%s", namespace, d)
		}
	}
}

func TestNewBridgesNames(t *testing.T) {
	// %.0d prints nothing for 0, so the first tap name is lo, which exists
	bs := NewBridges("", "lo%.0d", "mmtbond%v")

	var taps, bonds []string
	for range 3 {
		taps = append(taps, <-bs.tapChan)
		bonds = append(bonds, <-bs.bondChan)
	}
	if d := cmp.Diff([]string{"lo1", "lo2", "lo3"}, taps); d != "" {
		t.Errorf("tap names (-want +got):\n%s", d)
	}
	if d := cmp.Diff([]string{"mmtbond0", "mmtbond1", "mmtbond2"}, bonds); d != "" {
		t.Errorf("bond names (-want +got):\n%s", d)
	}
}

func TestBridgesDestroyErrors(t *testing.T) {
	r := &fakeReaper{bridgeErr: errors.New("ovs down")}
	b := newTestBridge(r)
	b.preExist = false
	bs := bridgesWith(b)

	if err := bs.DestroyBridge("none"); err == nil || !strings.Contains(err.Error(), "none") {
		t.Errorf("DestroyBridge of an unknown bridge: %v", err)
	}
	if err := bs.Destroy(); !errors.Is(err, r.bridgeErr) {
		t.Errorf("Destroy = %v, want %v", err, r.bridgeErr)
	}
	if got := bs.Names(); len(got) != 1 {
		t.Errorf("bridges after a failed Destroy: %v, want %v", got, b.Name)
	}

	r.bridgeErr = nil
	if err := bs.Destroy(); err != nil {
		t.Fatal(err)
	}
	if got := bs.Names(); len(got) != 0 {
		t.Errorf("bridges after Destroy: %v, want none", got)
	}
}

func TestNewBridgeFailures(t *testing.T) {
	// 16 bytes, one more than a link name can have, so no link has it
	const name = "mmtnobridge_long"

	for step, tc := range map[string]struct {
		fail  []string // the commands that fail, each with its own text as output
		want  string
		delBr bool
	}{
		"add-br":                {[]string{"add-br"}, "add-br", false},
		"up interface":          {[]string{"up interface"}, "up interface", true},
		"up of an old bridge":   {[]string{"already exists", "up interface"}, "up interface", false},
		"ovs-ofctl":             {[]string{"ovs-ofctl"}, "ovs-ofctl", true},
		"pcap":                  {nil, "", true},
		"pcap of an old bridge": {[]string{"already exists"}, "", false},
		"clean-up":              {[]string{"up interface", "del-br"}, "up interface", true},
	} {
		t.Run(step, func(t *testing.T) {
			cmds := useFakeCommands(t)
			run := func(cmd string) (string, error) {
				cmds.add(cmd)
				for _, f := range tc.fail {
					if f == "already exists" && strings.Contains(cmd, "add-br") {
						return f, exitStatus(1) // br-exists then succeeds
					}
					if strings.Contains(cmd, f) {
						return f + " is broken", errors.New(f + " is broken")
					}
				}
				return "", nil
			}
			ovsExec = func(args []string) (string, error) { return run("ovs-vsctl " + strings.Join(args, " ")) }
			processExec = func(args []string) (string, error) { return run(strings.Join(args, " ")) }
			upInterface = func(name string, _ bool) error {
				_, err := run("up interface " + name)
				return err
			}

			bs := bridgesWith()
			br, err := bs.Get(name)
			if err == nil || br != nil {
				t.Fatalf("Get = %v, %v, want an error", br, err)
			}
			if tc.want != "" && !strings.Contains(err.Error(), tc.want+" is broken") {
				t.Errorf("Get error %q, want the failure of %v", err, tc.want)
			}
			if got := bs.Names(); len(got) != 0 {
				t.Errorf("bridges after a failed Get: %v", got)
			}
			if got := cmds.has("del-br " + name); got != tc.delBr {
				t.Errorf("del-br ran: %v, want %v: %q", got, tc.delBr, cmds.cmds)
			}
		})
	}
}

func TestGetExisting(t *testing.T) {
	scriptOVS(t, "exit 2") // no bridge in Open vSwitch

	b := newTestBridge(&fakeReaper{})
	bs := bridgesWith(b)
	bs.Default = b.Name

	for _, name := range []string{"", b.Name} {
		if got, err := bs.GetExisting(name); err != nil || got != b {
			t.Errorf("GetExisting(%q) = %p, %v, want %p", name, got, err, b)
		}
		if got, err := bs.Get(name); err != nil || got != b {
			t.Errorf("Get(%q) = %p, %v, want %p", name, got, err, b)
		}
	}
	if got, err := bs.GetExisting("other"); !errors.Is(err, ErrNotExist) {
		t.Errorf("GetExisting(other) = %v, %v, want the error %q", got, err, ErrNotExist)
	}

	// Bug: with Open vSwitch down, each bridge did not exist
	scriptOVS(t, "echo no database >&2; exit 1")
	if got, err := bs.GetExisting("other"); err == nil || errors.Is(err, ErrNotExist) || !strings.Contains(err.Error(), "no database") {
		t.Errorf("GetExisting(other) with no database = %v, %v, want the error of ovs-vsctl", got, err)
	}
}
