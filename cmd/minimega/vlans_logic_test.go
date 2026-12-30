// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// netTAliases returns the sorted rows of the VLAN table, with the namespaces.
func netTAliases() [][]string {
	rows := vlans.Tabular("")
	slices.SortFunc(rows, slices.Compare[[]string])
	return rows
}

// Bug: an alias with a line break, a tab, or a space at its end came back wrong
// from the vlans file.
func TestVLANsFileRoundTrip(t *testing.T) {
	setupClearVLANsBlacklist(t)

	check := func(t rapid.TB, namespace string, aliases []string) {
		vlans.Default = vlans.NewVLANs()
		for _, alias := range aliases {
			if _, _, err := vlans.Allocate(namespace, alias); err != nil {
				t.Fatal(err)
			}
		}
		want := netTAliases()
		writeState("vlans", vlanInfo)

		vlans.Default = vlans.NewVLANs()
		if err := recoverVLANs(); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(want, netTAliases(), cmpopts.EquateEmpty()); diff != "" {
			t.Errorf("recovered aliases (-want +got):\n%s", diff)
		}
	}

	for _, alias := range []string{"a\nb", "t\tb", "a ", "it's", "a\r", "a\vb", "a\fb", `"a`, ""} {
		t.Run(alias, func(t *testing.T) { check(t, "ns", []string{alias, "plain"}) })
	}
	t.Run("any", func(t *testing.T) {
		rapid.Check(t, func(t *rapid.T) {
			check(t, rapid.SampledFrom([]string{"ns", "my ns", `"ns`}).Draw(t, "namespace"), rapid.SliceOf(rapid.String()).Draw(t, "aliases"))
		})
	})

	// an older version wrote each alias as it is
	t.Run("older version", func(t *testing.T) {
		vlans.Default = vlans.NewVLANs()
		cliTWrite(t, *f_base, "vlans", "Alias     VLAN\nns//a b   101\nns//it's  102\nns//\"q\"  103\n\"n//x     104\n\"q\"//a b  105\n")
		if err := recoverVLANs(); err != nil {
			t.Fatal(err)
		}
		want := [][]string{{`"n//x`, "104"}, {`"q"//a b`, "105"}, {`ns//"q"`, "103"}, {"ns//a b", "101"}, {"ns//it's", "102"}}
		if diff := cmp.Diff(want, netTAliases()); diff != "" {
			t.Errorf("recovered aliases (-want +got):\n%s", diff)
		}
	})
}

// Bug: a new alias got the VLAN of a row that -recover skipped, and a VM can still
// use that VLAN.
func TestRecoverVLANsSkippedRow(t *testing.T) {
	setupClearVLANsBlacklist(t)
	cliTWrite(t, *f_base, "vlans", "Alias VLAN\na//lan0 101\na//x\n       102\n101\n105\na//late 105\n")
	if err := recoverVLANs(); err != nil {
		t.Fatal(err)
	}

	if diff := cmp.Diff([][]string{{"a//lan0", "101"}, {"a//late", "105"}}, netTAliases()); diff != "" {
		t.Errorf("aliases (-want +got):\n%s", diff)
	}
	if got := vlans.GetBlacklist(); !slices.Equal(got, []int{102}) {
		t.Errorf("blacklist %v, want [102]", got)
	}
	if vlan, _, err := vlans.Allocate("victim", "new"); err != nil || vlan != 103 {
		t.Errorf("next alias: VLAN %v, %v; want 103", vlan, err)
	}
}

// netTLines returns the sorted lines of s. The rows of a state file have no order.
func netTLines(s string) []string {
	lines := strings.Split(s, "\n")
	slices.Sort(lines)
	return lines
}

// Bug: two commands wrote a state file at the same time, so that it missed the
// newest row or mixed two texts.
func TestStateFilesInParallel(t *testing.T) {
	setupClearVLANsBlacklist(t)
	ns := &Namespace{Name: "ns"}

	for i := range 100 {
		cliTParallel(8, func(n int) {
			// with a source, the command does not tell the mesh
			c := &minicli.Command{Source: ns.Name, StringArgs: map[string]string{
				"alias": fmt.Sprintf("lan%d", 8*i+n), "vlan": fmt.Sprint(8*i + n),
			}}
			if err := cliVLANsAdd(ns, c, &minicli.Response{}); err != nil {
				t.Error(err)
			}
		})

		if diff := cmp.Diff(netTLines(vlanInfo()), netTLines(netTFile(t, "vlans"))); diff != "" {
			t.Fatalf("vlans file after round %d (-want +got):\n%s", i, diff)
		}
	}
}

func TestVLANRangeCommand(t *testing.T) {
	def, ns := &Namespace{Name: DefaultNamespace}, &Namespace{Name: "ns"}
	setupClearVLANsBlacklist(t, def, ns)

	for _, tc := range []struct {
		ns        *Namespace
		args, err string
		want      [][]string // the rows after the command
	}{
		{def, "", "", [][]string{{"101", "4096", "101"}}},
		{ns, "", "", [][]string{}},
		{ns, " 200 210", "", [][]string{{"200", "210", "200"}}},
		{def, " 300 400", "", [][]string{{"300", "400", "300"}}},
		{ns, " x 210", "expected integer values for min/max", [][]string{{"200", "210", "200"}}},
		{ns, " 200 x", "expected integer values for min/max", [][]string{{"200", "210", "200"}}},
		// Bug: the error had the wrong direction
		{ns, " 130 120", "expected min < max", [][]string{{"200", "210", "200"}}},
		{ns, " 130 130", "expected min < max", [][]string{{"200", "210", "200"}}},
	} {
		if got := runCmd(t, tc.ns, "vlans range"+tc.args)[0].Error; got != tc.err {
			t.Errorf("vlans range%v in %v: error %q, want %q", tc.args, tc.ns, got, tc.err)
		}
		if diff := cmp.Diff(tc.want, runCmdOK(t, tc.ns, "vlans range")[0].Tabular); diff != "" {
			t.Errorf("ranges of %v after vlans range%v (-want +got):\n%s", tc.ns, tc.args, diff)
		}
	}
}

// Bug: "clear vlans all" dropped the range of -vlanrange and left the vlans file.
func TestClearVLANsAll(t *testing.T) {
	def, ns := &Namespace{Name: DefaultNamespace}, &Namespace{Name: "ns"}
	setupClearVLANsBlacklist(t, def, ns)
	if err := vlans.SetStartRange(500, 510); err != nil {
		t.Fatal(err)
	}
	if err := vlans.AddAlias(ns.Name, "lan", 101); err != nil {
		t.Fatal(err)
	}
	writeState("vlans", vlanInfo)
	runCmdOK(t, ns, "vlans blacklist 102")
	runCmdOK(t, ns, "vlans range 200 210")
	runCmdOK(t, def, "vlans range 300 310")

	runCmdOK(t, ns, "clear vlans all")
	if diff := cmp.Diff(map[string]vlans.Range{"": {Min: 500, Max: 510, Next: 500}}, vlans.GetRanges()); diff != "" {
		t.Errorf("ranges (-want +got):\n%s", diff)
	}
	if aliases, black := netTAliases(), vlans.GetBlacklist(); len(aliases) != 0 || len(black) != 0 {
		t.Errorf("aliases %v and blacklist %v, want none", aliases, black)
	}
	if got := netTFile(t, "vlans"); got != "" {
		t.Errorf("vlans file %q, want no alias", got)
	}
}

// The value of -vlanrange is also the range after "clear vlans all".
func TestSetStartVLANs(t *testing.T) {
	ns := &Namespace{Name: "ns"}
	setupClearVLANsBlacklist(t, ns)

	for value, want := range map[string]string{
		"500":      "invalid VLAN range provided",
		"5-6-7":    "invalid VLAN range provided",
		"x-510":    "expected integer values for VLAN range",
		"500-x":    "expected integer values for VLAN range",
		"510-500":  "expected min < max for VLAN range",
		"500-500":  "expected min < max for VLAN range",
		"500-5000": "unable to set default VLAN range to 500-5000: invalid VLAN range",
	} {
		wantErr(t, setStartVLANs(value), want)
	}

	if err := setStartVLANs("500-510"); err != nil {
		t.Fatal(err)
	}
	if err := vlans.SetRange("", 600, 610); err != nil {
		t.Fatal(err)
	}
	runCmdOK(t, ns, "clear vlans all")
	if diff := cmp.Diff(map[string]vlans.Range{"": {Min: 500, Max: 510, Next: 500}}, vlans.GetRanges()); diff != "" {
		t.Errorf("ranges (-want +got):\n%s", diff)
	}
}

// Bug: after an alias went away, the saved configuration of a VM still had it, so
// -recover put the VM on a different VLAN.
func TestVMKeepsVLANOfGoneAlias(t *testing.T) {
	for _, tc := range []struct{ cmd, saved string }{
		{"vlans", `br,lan1 br,lan2 br,other//lan br,300 "" br,204`},
		{"vlans blacklist 201", `br,201 br,lan2 br,other//lan br,300 "" br,204`},
		{"clear vlans lan1", `br,201 br,lan2 br,other//lan br,300 "" br,204`},
		{"clear vlans", `br,201 br,202 br,other//lan br,300 "" br,204`},
		{"clear vlans all", `br,201 br,202 br,203 br,300 "" br,204`},
		{"clear namespace other", `br,lan1 br,lan2 br,203 br,300 "" br,204`},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			nsTRegistry(t)
			for alias, vlan := range map[string]int{"vmc-test//lan1": 201, "vmc-test//lan2": 202, "other//lan": 203} {
				if err := vlans.AddAlias("", alias, vlan); err != nil {
					t.Fatal(err)
				}
			}
			writeState("vlans", vlanInfo)

			// the last alias went away before the VM started
			want := []int{201, 202, 203, 300, DisconnectedVLAN, 204}
			vm := vmTKVM(t, 1, "vm0")
			vm.QemuPath = "no-such-qemu"
			for i, alias := range []string{"lan1", "lan2", "other//lan", "300", "", "gone"} {
				vm.Networks = append(vm.Networks, NetConfig{Alias: alias, VLAN: want[i], Bridge: "br"})
			}
			GetOrCreateNamespace("other")
			ns := GetOrCreateNamespace(vm.Namespace)
			ns.VMs.m[vm.ID] = vm
			if err := writeVMConfig(vm); err != nil {
				t.Fatal(err)
			}

			runCmdOK(t, ns, tc.cmd)

			b, err := os.ReadFile(vm.path("config"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(b), "vm config networks "+tc.saved+"\n") {
				t.Errorf("saved configuration %q, want the networks %v", b, tc.saved)
			}

			// the next minimega starts with -recover
			vlans.Default = vlans.NewVLANs()
			if err := recoverVLANs(); err != nil {
				t.Fatal(err)
			}
			var got []int
			for _, nic := range vmcTRead(t, b).Networks {
				got = append(got, nic.VLAN)
			}
			if !slices.Equal(got, want) {
				t.Errorf("VLANs after the recovery %v, want %v", got, want)
			}
		})
	}
}

// Bug: "vm config clone" of a VM that started after its alias went away gave the
// clone a different VLAN.
func TestCloneVMOfGoneAlias(t *testing.T) {
	nsTRegistry(t)
	vm := vmTKVM(t, 1, "vm0", NetConfig{Alias: "gone", VLAN: 204, Bridge: "br", Driver: DefaultKVMDriver})
	ns := GetOrCreateNamespace(vm.Namespace)
	ns.VMs.m[vm.ID] = vm

	// the launch writes the configuration
	if err := writeVMConfig(vm); err != nil {
		t.Fatal(err)
	}
	runCmdOK(t, ns, "vm config clone vm0")

	want := NetConfigs{{Alias: "204", VLAN: 204, Bridge: "br", Driver: DefaultKVMDriver}}
	if diff := cmp.Diff(want, vm.Networks); diff != "" {
		t.Errorf("networks of the VM (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(want, NetConfigs(ns.vmConfig.Networks)); diff != "" {
		t.Errorf("networks of the clone (-want +got):\n%s", diff)
	}
	if got := netTAliases(); len(got) != 0 {
		t.Errorf("aliases %v after the clone, want none", got)
	}
}

// Bug: "clear namespace" held namespaceLock while it waited for a launch in a
// different namespace, and each command needs that lock.
func TestClearNamespaceDuringLaunch(t *testing.T) {
	nsTRegistry(t)
	GetOrCreateNamespace("cleared")
	launching := GetOrCreateNamespace("launching")
	if err := vlans.AddAlias("cleared", "lan", 101); err != nil {
		t.Fatal(err)
	}
	writeState("vlans", vlanInfo)

	// VMs.Launch holds this lock until its VMs run
	launching.VMs.mu.Lock()
	launched := sync.OnceFunc(launching.VMs.mu.Unlock)
	t.Cleanup(launched)

	done := make(chan error, 1)
	go func() { done <- DestroyNamespace("cleared") }()
	polltest.Until(t, "the alias of the namespace goes away", func() bool { return len(vlans.Tabular("cleared")) == 0 })
	polltest.Within(t, "GetNamespace", func() { GetNamespace() })

	launched()
	if err := <-done; err != nil {
		t.Error(err)
	}
	if got := netTFile(t, "vlans"); got != "" {
		t.Errorf("vlans file %q, want no alias", got)
	}
}

// Bug: the stop of minimega and "nuke" waited for a launch in a namespace that
// could not be destroyed, and a launch can hang.
func TestDestroyAllDuringLaunch(t *testing.T) {
	nsTRegistry(t)
	GetOrCreateNamespace("cleared")
	launching := GetOrCreateNamespace("launching")
	launching.scheduleStats = []*scheduleStat{{state: SchedulerRunning}}
	if err := vlans.AddAlias("cleared", "lan", 101); err != nil {
		t.Fatal(err)
	}
	writeState("vlans", vlanInfo)

	// VMs.Launch holds this lock until its VMs run
	launching.VMs.mu.Lock()
	t.Cleanup(launching.VMs.mu.Unlock)

	var err error
	polltest.Within(t, "DestroyNamespace", func() { err = DestroyNamespace(Wildcard) })
	wantErr(t, err, "namespace launching: scheduler still running for namespace")
	if got := netTFile(t, "vlans"); got != "" {
		t.Errorf("vlans file %q, want no alias", got)
	}
}

// A VM of a namespace that "clear namespace all" cannot destroy keeps its VLAN
// when the alias is one of another namespace.
func TestClearAllNamespacesKeepsVLAN(t *testing.T) {
	nsTRegistry(t)
	if err := vlans.AddAlias("other", "lan", 203); err != nil {
		t.Fatal(err)
	}
	vm := vmTKVM(t, 1, "vm0")
	vm.QemuPath = "no-such-qemu"
	vm.Networks = NetConfigs{{Alias: "other//lan", VLAN: 203, Bridge: "br"}}
	GetOrCreateNamespace("other")
	ns := GetOrCreateNamespace(vm.Namespace)
	ns.VMs.m[vm.ID] = vm
	ns.scheduleStats = []*scheduleStat{{state: SchedulerRunning}}
	if err := writeVMConfig(vm); err != nil {
		t.Fatal(err)
	}

	if got, want := runCmdErr(t, ns, "clear namespace all"), "scheduler still running for namespace"; !strings.Contains(got, want) {
		t.Errorf("error %q, want %q", got, want)
	}

	b, err := os.ReadFile(vm.path("config"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "vm config networks br,203\n"; !strings.Contains(string(b), want) {
		t.Errorf("saved configuration %q, want %q", b, want)
	}
}

// An error of one namespace does not keep the aliases of the others in the file.
func TestClearNamespacesVLANsFile(t *testing.T) {
	nsTRegistry(t)
	GetOrCreateNamespace("busy").scheduleStats = []*scheduleStat{{state: SchedulerRunning}}

	// the order of the namespaces is random: stop when "cleared" is before "busy"
	for range 100 {
		GetOrCreateNamespace("cleared")
		if err := vlans.AddAlias("cleared", "lan", 101); err != nil {
			t.Fatal(err)
		}
		writeState("vlans", vlanInfo)

		wantErr(t, DestroyNamespace(Wildcard), "scheduler still running for namespace")
		if slices.Contains(ListNamespaces(), "cleared") {
			vlans.Delete("cleared", "")
			continue
		}
		if got := netTFile(t, "vlans"); got != "" {
			t.Errorf("vlans file %q, want no alias", got)
		}
		return
	}
	t.Error("the namespace is not gone after 100 tries")
}

// A configuration that cannot be written does not stop "clear vlans".
func TestClearVLANsConfigNotWritten(t *testing.T) {
	vm := vmTKVM(t, 1, "vm0", NetConfig{Alias: "lan1", VLAN: 201, Bridge: "br"})
	vm.instancePath = filepath.Join(vm.instancePath, "gone")
	ns := vmcTNamespace(t, vm)
	vmTVLANs(t)
	logged := cliTLog(t)

	runCmdOK(t, ns, "clear vlans")
	if n := logged("unable to update the vm configs in namespace vmc-test: vm 1: open "); n != 1 {
		t.Errorf("%d warnings about the configuration, want 1", n)
	}
	if got := vm.GetNetworks()[0].Alias; got != "201" {
		t.Errorf("alias of the interface %q, want the number of the VLAN", got)
	}
}

// Bug: "clear vlans all" replaced the VLAN table with no lock.
func TestClearVLANsAllRace(t *testing.T) {
	setupClearVLANsBlacklist(t)
	ns := &Namespace{Name: "ns"}
	c := minicli.MustCompile("clear vlans all")

	nsTRace(
		func(int) {
			if err := cliClearVLANs(ns, c, &minicli.Response{}); err != nil {
				t.Error(err)
			}
		},
		func(int) { vlans.GetBlacklist() },
	)
}

// Bug: "clear vlans" in the default namespace kept its range.
func TestClearVLANsDefaultRange(t *testing.T) {
	def, ns := &Namespace{Name: DefaultNamespace}, &Namespace{Name: "ns"}
	setupClearVLANsBlacklist(t, def, ns)
	runCmdOK(t, def, "vlans range 300 310")

	for _, tc := range []struct {
		ns   *Namespace
		cmd  string
		want []string
	}{
		{def, "clear vlans x", []string{"300", "310", "300"}},
		{ns, "clear vlans", []string{"300", "310", "300"}},
		{def, "clear vlans", []string{"101", "4096", "101"}},
	} {
		runCmdOK(t, tc.ns, tc.cmd)
		if diff := cmp.Diff([][]string{tc.want}, runCmdOK(t, def, "vlans range")[0].Tabular); diff != "" {
			t.Errorf("default range after %q in %v (-want +got):\n%s", tc.cmd, tc.ns, diff)
		}
	}
}

// Bug: "clear namespace" of the default namespace kept its range.
func TestClearNamespaceDefaultRange(t *testing.T) {
	nsTRegistry(t)
	def := GetOrCreateNamespace(DefaultNamespace)
	GetOrCreateNamespace("ns")
	runCmdOK(t, def, "vlans range 300 310")

	for _, tc := range []struct {
		name string
		want vlans.Range
	}{
		{"ns", vlans.Range{Min: 300, Max: 310, Next: 300}},
		{DefaultNamespace, vlans.Range{Min: vlans.VLANStart, Max: vlans.VLANEnd, Next: vlans.VLANStart}},
	} {
		runCmdOK(t, def, "clear namespace "+tc.name)
		if diff := cmp.Diff(tc.want, vlans.GetRanges()[""]); diff != "" {
			t.Errorf("default range after the clear of %v (-want +got):\n%s", tc.name, diff)
		}
	}
}

func TestVLANBlacklistCommand(t *testing.T) {
	ns := &Namespace{Name: "ns"}
	setupClearVLANsBlacklist(t, ns)

	runCmdOK(t, ns, "vlans blacklist 200")
	runCmdOK(t, ns, "vlans blacklist 100")
	for cmd, want := range map[string]string{
		"vlans blacklist x":    "expected integer VLAN",
		"vlans blacklist 4096": "invalid VLAN (0 <= vlan < 4096)",
		"vlans add lan x":      "expected integer VLAN",
	} {
		if got := runCmdErr(t, ns, cmd); got != want {
			t.Errorf("%q: error %q, want %q", cmd, got, want)
		}
	}

	resp := runCmdOK(t, ns, "vlans blacklist")[0]
	slices.SortFunc(resp.Tabular, slices.Compare[[]string])
	if diff := cmp.Diff([][]string{{"100"}, {"200"}}, resp.Tabular); diff != "" || !slices.Equal(resp.Header, []string{"vlan"}) {
		t.Errorf("header %v, blacklist (-want +got):\n%s", resp.Header, diff)
	}
}

func TestClearVLANsPrefix(t *testing.T) {
	ns := &Namespace{Name: "ns"}
	setupClearVLANsBlacklist(t, ns)
	for i, alias := range []string{"ns//lan1", "ns//lan2", "ns//dmz", "other//lan1", "ns2//lan1"} {
		if err := vlans.AddAlias("", alias, 101+i); err != nil {
			t.Fatal(err)
		}
	}
	runCmdOK(t, ns, "vlans range 200 210")

	runCmdOK(t, ns, "clear vlans lan")
	want := [][]string{{"ns//dmz", "103"}, {"ns2//lan1", "105"}, {"other//lan1", "104"}}
	if diff := cmp.Diff(want, netTAliases()); diff != "" {
		t.Errorf("aliases (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(netTLines(vlanInfo()), netTLines(netTFile(t, "vlans"))); diff != "" {
		t.Errorf("vlans file (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([][]string{{"200", "210", "200"}}, runCmdOK(t, ns, "vlans range")[0].Tabular); diff != "" {
		t.Errorf("range (-want +got):\n%s", diff)
	}

	rows := runCmdOK(t, ns, "vlans")[0]
	if diff := cmp.Diff([][]string{{"dmz", "103"}}, rows.Tabular); diff != "" || !slices.Equal(rows.Header, []string{"alias", "vlan"}) {
		t.Errorf("header %v, vlans (-want +got):\n%s", rows.Header, diff)
	}
}

func TestClearVLANsBlacklistErrors(t *testing.T) {
	const cmd = "clear vlans blacklist 100"

	setTestHostname()
	ns := &Namespace{Name: "ns", Hosts: map[string]bool{hostname: true}, savedVMConfig: map[string]VMConfig{}}
	setupClearVLANsBlacklist(t, ns)
	cliTMesh(t)
	if err := vlans.Blacklist(100); err != nil {
		t.Fatal(err)
	}

	// only the first 10 of the sorted users are in the error
	var users []string
	for i := range 12 {
		name := fmt.Sprintf("c%02d", i)
		ns.savedVMConfig[name] = VMConfig{BaseConfig: BaseConfig{Networks: NetConfigs{{VLAN: 100}}}}
		users = append(users, "saved vm config "+name+" in namespace ns")
	}
	want := "VLAN 100 is in use by " + strings.Join(users[:10], ", ") + ", and 2 more"
	if got := runCmdErr(t, ns, cmd); got != want {
		t.Errorf("error %q, want %q", got, want)
	}

	// the VLAN can be in use on a host that does not answer
	clear(ns.savedVMConfig)
	ns.setHosts(map[string]bool{hostname: true, "gone": true})
	got := runCmdErr(t, ns, cmd)
	if !strings.HasPrefix(got, "unable to check if VLAN 100 is in use: namespace ns: ") || !strings.Contains(got, "gone: no response") {
		t.Errorf("error %q, want one about the host gone", got)
	}
	if diff := cmp.Diff([]int{100}, vlans.GetBlacklist()); diff != "" {
		t.Errorf("blacklist (-want +got):\n%s", diff)
	}

	ns.setHosts(map[string]bool{hostname: true})
	runCmdOK(t, ns, cmd)
}

// Bug: "vlans add 200 300" succeeded with no warning, but 200 is always VLAN 200.
func TestVLANsAddNumberAlias(t *testing.T) {
	setupClearVLANsBlacklist(t)
	cliTMesh(t)
	ns := cliTNamespace(t, "number")

	for cmd, want := range map[string]string{
		"vlans add 200 300":    `VLAN alias "200" is a number, so commands do not read it as an alias for VLAN 300`,
		"vlans add other//7 8": `VLAN alias "other//7" is a number, so commands do not read it as an alias for VLAN 8`,
		// Bug: the warning said that commands read it as VLAN 5000, which does not exist
		"vlans add 5000 301":    `VLAN alias "5000" is a number, so commands do not read it as an alias for VLAN 301`,
		"vlans add 302 302":     "",
		"vlans add lan 303":     "",
		"vlans add other//a1 9": "",
	} {
		t.Run(cmd, func(t *testing.T) {
			logs := nsTLog(t, log.WARN)
			runCmdOK(t, ns, cmd)
			if got := logs.String(); (got == "") != (want == "") || !strings.Contains(got, want) {
				t.Errorf("log = %q, want %q", got, want)
			}
		})
	}

	// an alias keeps its VLAN
	if got, want := runCmdErr(t, ns, "vlans add lan 304"), "alias already in use"; got != want {
		t.Errorf("a second VLAN for lan: error %q, want %q", got, want)
	}
}
