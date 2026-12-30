// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/vishvananda/netlink"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// Bug: recoverHostTaps left the taps file open on each call.
func TestRecoverTapsClosesFile(t *testing.T) {
	setupClearVLANsBlacklist(t)
	path := cliTWrite(t, *f_base, "taps", "Bridge Tap VLAN Namespace\n")

	for range 5 {
		if err := recoverHostTaps(); err != nil {
			t.Fatal(err)
		}
	}

	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}

	open := 0
	for _, fd := range fds {
		if dst, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name())); err == nil && dst == path {
			open++
		}
	}
	if open != 0 {
		t.Errorf("%d descriptors of %v are open, want 0", open, path)
	}
}

// netTHostTaps returns the VLAN of each host tap by "<bridge> <tap>".
func netTHostTaps() map[string]int {
	res := map[string]int{}
	for _, tap := range bridges.HostTaps() {
		res[tap.Bridge+" "+tap.Name] = tap.VLAN
	}
	return res
}

// Bug: the first bad row of the taps file ended the recovery and the daemon.
func TestRecoverTapsRows(t *testing.T) {
	nsTRegistry(t)
	o := vmTNewOVS(t)
	logged := cliTLog(t)
	for alias, vlan := range map[string]int{"lan": 101, "200": 301} {
		if err := vlans.AddAlias("ns", alias, vlan); err != nil {
			t.Fatal(err)
		}
	}

	// Bug: a VLAN with no alias, such as 300, did not resolve.
	cliTWrite(t, *f_base, "taps", "Bridge Tap VLAN Namespace\n"+
		"lo two\n"+
		"nobr nett0 ns//gone ns\n"+
		"other nett1 ns//lan ns\n"+
		"lo nett2 ns//lan ns\n"+
		"lo nett3 300 ns\n"+
		"lo nett4 ns//200 ns\n"+
		// Bug: an alias that is gone and looks like a number gave that VLAN
		"lo nett5 ns//400 ns\n")
	o.calls(t)
	o.fail(t, "add-br other")
	if err := recoverHostTaps(); err != nil {
		t.Errorf("recoverHostTaps() = %v, want nil", err)
	}

	for _, want := range []string{
		`skipping row "lo two" of the taps file: expected three or four columns in taps file: got 2`,
		`skipping row "nobr nett0 ns//gone ns" of the taps file: unable to get VLAN ID for alias ns//gone on host tap nett0: unallocated`,
		`skipping row "other nett1 ns//lan ns" of the taps file: unable to get bridge other for host tap nett1: `,
		`skipping row "lo nett5 ns//400 ns" of the taps file: unable to get VLAN ID for alias ns//400 on host tap nett5: unallocated`,
	} {
		if n := logged(want); n != 1 {
			t.Errorf("%d messages with %q, want 1", n, want)
		}
	}
	if diff := cmp.Diff(map[string]int{"lo nett2": 101, "lo nett3": 300, "lo nett4": 301}, netTHostTaps()); diff != "" {
		t.Errorf("host taps (-want +got):\n%s", diff)
	}
	if got := vlans.GetBlacklist(); !slices.Equal(got, []int{300}) {
		t.Errorf("blacklist %v, want only the VLAN 300 of nett3", got)
	}
	if got := o.calls(t); strings.Contains(got, "add-br nobr") {
		t.Errorf("a row with an unknown VLAN made its bridge: %q", got)
	}
}

// Bug: -recover skipped a host tap whose alias went away under an older minimega,
// which did not change the taps file. The tap got no owner.
func TestRecoverTapPortVLAN(t *testing.T) {
	const header = "Bridge Tap VLAN Namespace\n"

	for _, tc := range []struct {
		name, rows string
		want       map[string]int
		black      []int
		file       string // empty: no change
	}{
		{"VLAN with no alias, no namespace", "lo nett0 gone\n", map[string]int{"lo nett0": 150}, []int{150}, "lo nett0 150 \n"},
		{"VLAN with a new alias, bad namespace", "lo nett1 ns//gone a\x01b\n", map[string]int{"lo nett1": 102}, []int{}, "lo nett1 other//lan a\x01b\n"},
		{"no tag, then an alias that exists", "lo nett2 ns//gone ns\nlo nett1 other//lan ns\n", map[string]int{"lo nett1": 102, "lo nett2": 0}, []int{0},
			"lo nett2 0 ns\nlo nett1 other//lan ns\n"},
		{"alias that exists", "lo nett0 other//lan ns\n", map[string]int{"lo nett0": 102}, []int{}, ""},
		{"port is gone", "lo nett0 ns//gone ns\nlo nett3 ns//gone ns\n", map[string]int{"lo nett0": 150}, []int{150}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nsTRegistry(t)
			o := vmTNewOVS(t)
			netTPorts(t, o, map[string]string{"nett0": "150", "nett1": "102", "nett2": `["set",[]]`})
			logged := cliTLog(t)
			if err := vlans.AddAlias("other", "lan", 102); err != nil {
				t.Fatal(err)
			}
			cliTWrite(t, *f_base, "taps", header+tc.rows)
			if err := recoverHostTaps(); err != nil {
				t.Fatal(err)
			}

			if diff := cmp.Diff(tc.want, netTHostTaps()); diff != "" {
				t.Errorf("host taps (-want +got):\n%s", diff)
			}
			var names []string
			for tap := range tc.want {
				if strings.HasSuffix(tc.rows, " ns\n") {
					names = append(names, strings.TrimPrefix(tap, "lo "))
				}
			}
			slices.Sort(names)
			if ns := GetOrCreateNamespace("ns"); !slices.Equal(ns.listNames(ns.Taps), names) {
				t.Errorf("taps of the namespace %v, want %v", ns.listNames(ns.Taps), names)
			}
			if got := vlans.GetBlacklist(); !slices.Equal(got, tc.black) {
				t.Errorf("blacklist %v, want %v", got, tc.black)
			}
			want := header + tc.rows
			if tc.file != "" {
				want = header + tc.file
			}
			got := regexp.MustCompile(" +").ReplaceAllString(netTFile(t, "taps"), " ") // the columns are aligned
			if diff := cmp.Diff(netTLines(want), netTLines(got)); diff != "" {
				t.Errorf("taps file (-want +got):\n%s", diff)
			}
			noPort := logged(`unable to get VLAN ID for alias ns//gone on host tap nett3: unallocated: no port "nett3" in Open vSwitch`)
			if (noPort == 1) != (tc.name == "port is gone") {
				t.Errorf("%d messages about a port that is gone", noPort)
			}
			if n, want := logged("has no VLAN, using VLAN "), strings.Count(tc.rows, "gone")-noPort; n != want {
				t.Errorf("%d warnings about the VLAN of a port, want %d", n, want)
			}
		})
	}
}

// Bug: a row of the taps file made a namespace with a name that no command accepts.
func TestRecoverTapsBadNamespace(t *testing.T) {
	nsTRegistry(t)
	vmTNewOVS(t)
	cliTWrite(t, *f_base, "taps", "Bridge Tap VLAN Namespace\nlo nett0 300 a\x01b\nlo nett1 300\n")
	if err := recoverHostTaps(); err != nil {
		t.Fatal(err)
	}

	if diff := cmp.Diff([]string{DefaultNamespace}, ListNamespaces()); diff != "" {
		t.Errorf("namespaces (-want +got):\n%s", diff)
	}
	owners := map[string]string{}
	for _, tap := range bridges.HostTaps() {
		owners[tap.Name] = tap.Namespace
	}
	if diff := cmp.Diff(map[string]string{"nett0": "a\x01b", "nett1": ""}, owners); diff != "" {
		t.Errorf("tap owners (-want +got):\n%s", diff)
	}
}

// netTFile returns the text of a state file.
func netTFile(t *testing.T, name string) string {
	t.Helper()

	b, err := os.ReadFile(filepath.Join(*f_base, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Bug: after -recover, no namespace had the host taps, so "tap" did not list
// them and "tap delete" refused them.
func TestRecoveredHostTap(t *testing.T) {
	nsTRegistry(t)
	vmTNewOVS(t)
	cliTWrite(t, *f_base, "taps", "Bridge Tap VLAN Namespace\nlo nett0 300 owner\n")
	if err := recoverHostTaps(); err != nil {
		t.Fatal(err)
	}

	ns := GetOrCreateNamespace("owner")
	if diff := cmp.Diff([][]string{{"lo", "nett0", "300"}}, runCmdOK(t, ns, "tap")[0].Tabular); diff != "" {
		t.Errorf("host taps (-want +got):\n%s", diff)
	}
	runCmdOK(t, ns, "tap delete nett0")
	if got := runCmdOK(t, ns, "tap")[0].Tabular; len(got) != 0 {
		t.Errorf("host taps %v after the delete, want none", got)
	}
	if got := netTFile(t, "taps"); got != "" {
		t.Errorf("taps file %q after the delete, want no row", got)
	}
}

func TestRecoverTapsErrors(t *testing.T) {
	setupClearVLANsBlacklist(t)
	path := cliTWrite(t, *f_base, "taps", "Bridge Tap VLAN Namespace\n"+strings.Repeat("x", 70000))
	wantErr(t, recoverHostTaps(), "unable to process taps file: bufio.Scanner: token too long")

	*f_base = path
	wantErr(t, recoverHostTaps(), "unable to open taps file: ")
}

// netTLink makes dummy links, which take the place of the devices that Open
// vSwitch makes for host taps.
func netTLink(t *testing.T, names ...string) {
	t.Helper()

	for _, name := range names {
		link := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}
		if err := netlink.LinkAdd(link); err != nil {
			t.Fatalf("cannot add the link %v: %v", name, err)
		}
		t.Cleanup(func() { netlink.LinkDel(link) })
	}
}

// netTBridge returns the fake Open vSwitch and a namespace that has the VM vm0
// with n interfaces on the bridge lo.
func netTBridge(t *testing.T, n int) (*vmTOVS, *Namespace) {
	t.Helper()

	o := vmTNewOVS(t)
	ns, _ := vmTOnBridge(t, o, n)
	ns.Taps, ns.Mirrors = map[string]bool{}, map[string]bool{}

	return o, ns
}

// Bug: nothing locked the names of the mirrors and the host taps of a namespace,
// and "concurrent map writes" ended the daemon.
func TestMirrorNamesRace(t *testing.T) {
	ns := &Namespace{Name: "ns", Mirrors: map[string]bool{}}

	nsTRace(
		func(i int) {
			adoptMirrors([]bridge.MirrorInfo{{Output: fmt.Sprintf("mm_test_%d", i%8), Namespace: ns.Name}}, func(string) *Namespace { return ns })
		},
		// no bridge has such a mirror
		func(int) { mirrorDelete(ns, Wildcard) },
	)
}

// Each read of the names of a namespace runs at the same time as the writes.
func TestTapNamesRace(t *testing.T) {
	race := func(t *testing.T, ns *Namespace, read func(ns *Namespace)) {
		// no bridge has a tap or a mirror with such a name
		write := func(set map[string]bool) func(int) {
			return func(i int) { ns.addName(set, fmt.Sprintf("gone%d", i%8)) }
		}
		nsTRace(func(int) { read(ns) }, write(ns.Taps), write(ns.Mirrors))
	}

	for name, read := range map[string]func(ns *Namespace){
		"tap delete all":   func(ns *Namespace) { hostTapDelete(ns, Wildcard) },
		"clear tap mirror": func(ns *Namespace) { mirrorDelete(ns, "nosuch") },
		"clear namespace":  func(ns *Namespace) { ns.destroyTaps() },
		"suggestions":      func(ns *Namespace) { cliTapSuggest(ns, "x") },
	} {
		t.Run(name, func(t *testing.T) {
			setupClearVLANsBlacklist(t)
			race(t, &Namespace{Name: "ns", Taps: map[string]bool{}, Mirrors: map[string]bool{}}, read)
		})
	}

	// these reads need a host tap on a bridge, which is vmt0
	for name, read := range map[string]func(ns *Namespace){
		"tap":        func(ns *Namespace) { hostTapList(ns, &minicli.Response{}) },
		"tap delete": func(ns *Namespace) { hostTapDelete(ns, "vmt0") },
	} {
		t.Run(name, func(t *testing.T) {
			_, ns := netTBridge(t, 1)
			race(t, ns, read)
		})
	}
}

func TestHostTapsInParallel(t *testing.T) {
	o, ns := netTBridge(t, 9)

	want := map[string]bool{}
	for i := range 8 {
		netTLink(t, fmt.Sprintf("nett%d", i))
		want[fmt.Sprintf("nett%d", i)] = true
		if err := o.br.RecoverTap(fmt.Sprintf("netm%d", i), "", 101, true); err != nil {
			t.Fatal(err)
		}
	}

	run := func(format string) func(int) {
		return func(i int) {
			cmd := strings.ReplaceAll(format, "#", fmt.Sprint(i))
			if got := runCmd(t, ns, cmd)[0].Error; got != "" {
				t.Errorf("%q: error %q", cmd, got)
			}
		}
	}
	cliTParallel(8, run("tap create lan1 bridge lo name nett#"), run("tap"), run("tap mirror vmt8 netm# lo"), run("tap mirror vm0 8 vm0 #"))

	if diff := cmp.Diff(want, ns.Taps); diff != "" {
		t.Errorf("host taps of the namespace (-want +got):\n%s", diff)
	}
	if len(ns.Mirrors) != 16 {
		t.Errorf("mirrors of the namespace %v, want 16", ns.Mirrors)
	}
}

// Bug: the state files kept the rows of things that are gone, so -recover made
// them again, and nuke deleted a bridge by an old name.
func TestStateFilesFollow(t *testing.T) {
	// setup gives the bridge lo with the host taps netta and nettb on the VLAN lan1
	setup := func(t *testing.T) (*vmTOVS, *Namespace) {
		o, ns := netTBridge(t, 0)
		netTLink(t, "netta", "nettb")
		for _, tap := range []string{"netta", "nettb"} {
			runCmdOK(t, ns, "tap create lan1 bridge lo name "+tap)
		}
		return o, ns
	}
	// check compares the files with the state, and wants no text of gone in them
	check := func(t *testing.T, files map[string]func() string, gone ...string) {
		t.Helper()
		for name, info := range files {
			got := netTFile(t, name)
			if diff := cmp.Diff(netTLines(info()), netTLines(got)); diff != "" {
				t.Errorf("%v file (-want +got):\n%s", name, diff)
			}
			for _, s := range gone {
				if strings.Contains(got, s) {
					t.Errorf("%v file %q, want no %v", name, got, s)
				}
			}
		}
	}
	taps := map[string]func() string{"taps": hostTapInfo}
	vlansAndTaps := map[string]func() string{"taps": hostTapInfo, "vlans": vlanInfo}
	// remake makes the bridge again, because the clean-up destroys it
	remake := func(t *testing.T) {
		if _, err := bridges.Get("lo"); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("tap whose mirror stays", func(t *testing.T) {
		o, ns := setup(t)
		runCmdOK(t, ns, "tap mirror netta nettb lo")
		o.fail(t, "get mirror")
		if got := runCmdErr(t, ns, "tap delete nettb"); !strings.Contains(got, "delete mirror failed") {
			t.Errorf("error %q, want the error of the mirror", got)
		}
		check(t, taps, "nettb")
		if diff := cmp.Diff(map[string]bool{"netta": true}, ns.Taps); diff != "" {
			t.Errorf("host taps of the namespace (-want +got):\n%s", diff)
		}
	})

	t.Run("bridge destroy", func(t *testing.T) {
		o, ns := setup(t)
		files := map[string]func() string{"taps": hostTapInfo, "bridges": bridgeInfo}

		// the taps go away also when the bridge stays
		o.fail(t, "del-br")
		if got := runCmdErr(t, ns, "bridge destroy lo"); !strings.Contains(got, "delete bridge failed") {
			t.Errorf("error %q, want the error of the bridge", got)
		}
		check(t, files, "netta", "nettb")

		// Bug: the file kept the row of a bridge that the reaper destroyed later
		o.fail(t, "")
		reapTaps()
		check(t, files, "lo")
		remake(t)
		runCmdOK(t, ns, "bridge destroy lo")
		check(t, files, "lo")
		remake(t)
	})

	t.Run("bridge that cannot be made again", func(t *testing.T) {
		o, ns := setup(t)
		files := map[string]func() string{"bridges": bridgeInfo}

		for _, get := range []func(string) (*bridge.Bridge, error){getBridge, getExistingBridge} {
			o.fail(t, "del-br")
			runCmdErr(t, ns, "bridge destroy lo")
			// Bug: the file kept the row of a bridge that the next command destroyed
			o.fail(t, "add-br")
			if _, err := get("lo"); err == nil || !strings.Contains(err.Error(), "add bridge failed") {
				t.Errorf("error %v, want the error of add-br", err)
			}
			check(t, files, "lo")
			o.fail(t, "")
			remake(t)
		}
	})

	t.Run("all bridges", func(t *testing.T) {
		setup(t)
		if err := bridgesDestroy(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(*f_base, "taps")); !os.IsNotExist(err) {
			t.Errorf("taps file: %v, want no file", err)
		}
		remake(t)

		// nuke removes the base folder before the bridges go away
		*f_base = filepath.Join(*f_base, "gone")
		if err := bridgesDestroy(); err != nil {
			t.Errorf("with no base folder: %v", err)
		}
		remake(t)
	})

	t.Run("clear namespace", func(t *testing.T) {
		nsTRegistry(t)
		o, other := setup(t)
		ns := GetOrCreateNamespace("cleared")
		netTLink(t, "nettc", "nettd")
		if err := vlans.AddAlias(ns.Name, "lan", 150); err != nil {
			t.Fatal(err)
		}
		runCmdOK(t, ns, "tap create lan bridge lo name nettc")
		runCmdOK(t, ns, "tap create lan bridge lo name nettd")
		runCmdOK(t, ns, "tap mirror nettd nettc lo")

		// the first tap has an error, and the second goes away too
		o.fail(t, "get mirror")
		if got := runCmdErr(t, other, "clear namespace cleared"); !strings.Contains(got, "delete mirror failed") {
			t.Errorf("error %q, want the error of the mirror", got)
		}
		check(t, taps, "nettc", "nettd")

		// the tap of the other namespace is on a VLAN whose alias goes away
		o.fail(t, "")
		netTLink(t, "nette")
		runCmdOK(t, other, "tap create cleared//lan bridge lo name nette")
		runCmdOK(t, other, "clear namespace cleared")
		check(t, vlansAndTaps, "cleared//lan")
	})

	for _, cmd := range []string{"vlans blacklist 101", "clear vlans"} {
		t.Run(cmd, func(t *testing.T) {
			_, ns := setup(t)
			writeState("vlans", vlanInfo)
			runCmdOK(t, ns, cmd)
			check(t, vlansAndTaps, "lan1")
		})
	}
}

// Bug: the name of a host tap that went away with its bridge let the namespace
// list and delete a new tap of another namespace.
func TestHostTapOfOtherNamespace(t *testing.T) {
	const create = "tap create 5 bridge lo name nett0"

	_, ns := netTBridge(t, 0)
	netTLink(t, "nett0")
	other := &Namespace{Name: "other", Hosts: ns.Hosts, Taps: map[string]bool{}, Mirrors: map[string]bool{}}
	addTestNamespace(t, other)

	runCmdOK(t, ns, create)
	runCmdOK(t, ns, "bridge destroy lo")
	if _, err := bridges.Get("lo"); err != nil {
		t.Fatal(err)
	}
	runCmdOK(t, other, create)

	if got := runCmdOK(t, ns, "tap")[0].Tabular; len(got) != 0 {
		t.Errorf("host taps %v, want none", got)
	}
	command := func(cmd string) func() string {
		return func() string { return runCmd(t, ns, cmd)[0].Error }
	}
	for _, tc := range []struct {
		name string
		run  func() string
		err  string
	}{
		{"tap delete", command("tap delete nett0"), "not a host tap in active namespace"},
		{"clear tap", command("clear tap"), ""},
		{"clear namespace", func() string { return fmt.Sprint(ns.destroyTaps()) }, "<nil>"},
	} {
		ns.addName(ns.Taps, "nett0")
		if got := tc.run(); got != tc.err {
			t.Errorf("%v: error %q, want %q", tc.name, got, tc.err)
		}
		if tap, err := bridges.FindTap("nett0"); err != nil || tap.Namespace != other.Name {
			t.Fatalf("%v: tap %+v, error %v, want the tap of the other namespace", tc.name, tap, err)
		}
	}
	runCmdOK(t, other, "tap delete nett0")
}

// Bug: the name of a mirror that went away with its bridge let the namespace
// delete a new mirror of another namespace.
func TestMirrorOfOtherNamespace(t *testing.T) {
	const create, mirror = "tap create 5 bridge lo name nett0", "tap mirror vmt1 nett0 lo"

	o, ns := netTBridge(t, 1)
	netTLink(t, "nett0")
	other := &Namespace{Name: "other", Hosts: ns.Hosts, Taps: map[string]bool{}, Mirrors: map[string]bool{}}
	addTestNamespace(t, other)

	runCmdOK(t, ns, create)
	runCmdOK(t, ns, "tap mirror vmt0 nett0 lo")
	runCmdOK(t, ns, "bridge destroy lo")
	br, err := bridges.Get("lo")
	if err != nil {
		t.Fatal(err)
	}
	if err := br.RecoverTap("vmt1", "", 5, false); err != nil {
		t.Fatal(err)
	}
	runCmdOK(t, other, create)
	runCmdOK(t, other, mirror)

	// vm1 has an interface with the name of the tap
	ns.VMs.m[2] = vmTKVM(t, 2, "vm1", NetConfig{VLAN: 5, Bridge: "lo", Tap: "nett0"})
	for _, tc := range []struct{ cmd, err string }{
		{"clear tap mirror nett0", "not a valid mirror"},
		{"clear tap mirror vm1 0", "not a valid mirror"},
		{"clear tap mirror vm1 all", ""},
		{"clear tap mirror", ""},
		{"clear tap", ""},
	} {
		ns.addName(ns.Mirrors, "nett0")
		o.calls(t)
		if got := runCmd(t, ns, tc.cmd)[0].Error; got != tc.err {
			t.Errorf("%q: error %q, want %q", tc.cmd, got, tc.err)
		}
		if got := o.calls(t); strings.Contains(got, "mirror-nett0") {
			t.Errorf("%q removes the mirror of the other namespace: %q", tc.cmd, got)
		}
		if ns.hasName(ns.Mirrors, "nett0") {
			t.Errorf("%q does not forget the name of the mirror", tc.cmd)
		}
	}

	runCmdOK(t, other, "clear tap mirror nett0")
	runCmdOK(t, other, "tap delete nett0")
}

// Bug: the namespace got the name of a tap only after dhclient ended, so "clear
// namespace" before that left the tap for ever.
func TestTapDHCP(t *testing.T) {
	const create = "tap create lan1 bridge lo dhcp nett0"

	// start runs the command with a dhclient that waits for finish and then exits
	// with the status. finish returns the response and the error of the command.
	start := func(t *testing.T, ns *Namespace, cmd string, status int) (tap string, finish func() string) {
		dir := t.TempDir()
		started, end := filepath.Join(dir, "started"), filepath.Join(dir, "end")
		nsTTool(t, "dhclient", fmt.Sprintf("echo $1 > %v; while [ ! -e %v ]; do sleep 0.01; done; exit %v", started, end, status))

		got := make(chan string, 1)
		go func() {
			resp := runCmd(t, ns, cmd)[0]
			got <- resp.Response + "|" + resp.Error
		}()
		finish = sync.OnceValue(func() string {
			cliTWrite(t, dir, "end", "")
			return <-got
		})
		t.Cleanup(func() { finish() })
		polltest.Until(t, "dhclient to run", func() bool {
			b, _ := os.ReadFile(started)
			tap = strings.TrimSuffix(string(b), "\n")
			return tap != string(b)
		})
		return tap, finish
	}

	for _, tc := range []struct {
		name string
		// while runs while dhclient waits
		while func(t *testing.T, ns *Namespace)
		want  map[string]bool
	}{
		{"list", func(t *testing.T, ns *Namespace) {
			if diff := cmp.Diff([][]string{{"lo", "nett0", "lan1 (101)"}}, runCmdOK(t, ns, "tap")[0].Tabular); diff != "" {
				t.Errorf("host taps while dhclient runs (-want +got):\n%s", diff)
			}
		}, map[string]bool{"nett0": true}},
		{"clear", func(t *testing.T, ns *Namespace) {
			runCmdOK(t, ns, "clear tap")
			if _, err := bridges.FindTap("nett0"); err == nil {
				t.Error("clear tap left the tap")
			}
		}, map[string]bool{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ns := netTBridge(t, 0)
			netTLink(t, "nett0")
			_, finish := start(t, ns, create, 0)

			tc.while(t, ns)

			if res := finish(); res != "nett0|" {
				t.Errorf("%q = %q, want the name nett0 and no error", create, res)
			}
			if diff := cmp.Diff(tc.want, ns.Taps); diff != "" {
				t.Errorf("host taps of the namespace (-want +got):\n%s", diff)
			}
		})
	}

	// Bug: a "tap create" whose dhclient failed deleted a newer tap with its name
	for name, create := range map[string]string{
		"name used again":           create,
		"generated name used again": "tap create lan1 bridge lo dhcp",
	} {
		t.Run(name, func(t *testing.T) {
			_, ns := netTBridge(t, 0)
			other := &Namespace{Name: "other", Hosts: ns.Hosts, Taps: map[string]bool{}, Mirrors: map[string]bool{}}
			addTestNamespace(t, other)
			// make the device of each host tap, because the test does not know its name
			ovs, err := exec.LookPath("ovs-vsctl")
			if err != nil {
				t.Fatal(err)
			}
			nsTTool(t, "ovs-vsctl", `[ "$1" = add-port ] && ip link add "$3" type dummy; exec `+ovs+` "$@"`)

			logged := cliTLog(t)
			tap, finish := start(t, ns, create, 2)
			t.Cleanup(func() { netlink.LinkDel(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: tap}}) })

			again := "tap create 5 bridge lo name " + tap
			runCmdOK(t, ns, "clear tap")
			if got, want := runCmd(t, other, again)[0].Error, fmt.Sprintf("tap %v: an earlier \"tap create\" is still running", tap); got != want {
				t.Errorf("%q while dhclient runs: error %q, want %q", again, got, want)
			}
			if got, want := finish(), "|dhcp error exit status 2: ``"; got != want {
				t.Errorf("%q = %q, want %q", create, got, want)
			}
			if _, err := bridges.FindTap(tap); err == nil != other.hasName(other.Taps, tap) {
				t.Errorf("host taps %v of the other namespace, but the tap has the error %v", other.Taps, err)
			}
			if n := logged("zombie host tap"); n != 0 {
				t.Errorf("%d errors about a zombie, want none for a tap that is gone", n)
			}
			runCmdOK(t, other, again)
		})
	}

	t.Run("dhclient fails", func(t *testing.T) {
		_, ns := netTBridge(t, 0)
		netTLink(t, "nett0")
		nsTTool(t, "dhclient", "echo no lease; exit 2")

		if got := runCmdErr(t, ns, create); got != "dhcp error exit status 2: `no lease\n`" {
			t.Errorf("error %q, want the output of dhclient", got)
		}
		if _, err := bridges.FindTap("nett0"); err == nil || len(ns.Taps) != 0 {
			t.Errorf("host taps of the namespace %v, and the tap has the error %v, want none", ns.Taps, err)
		}
	})
}

// Bug: the mirror of a tap that moved stayed, got no frames, and blocked the
// same mirror after the move.
func TestNetConnectDropsMirror(t *testing.T) {
	const mirror = "tap mirror vm0 0 vm0 1"

	o, ns := netTBridge(t, 2)
	runCmdOK(t, ns, mirror)
	for _, cmd := range []string{"vm net connect vm0 1 lan2", "vm net connect vm0 0 lan2"} {
		o.calls(t)
		runCmdOK(t, ns, cmd)
		if got := o.calls(t); !strings.Contains(got, "get mirror mirror-vmt1 -- remove bridge lo mirrors") {
			t.Errorf("%q does not remove the mirror: %q", cmd, got)
		}
		runCmdOK(t, ns, mirror)
	}
}

// Bug: a name whose tap or mirror was gone made "clear tap" fail for ever, and
// it then deleted no host tap.
func TestClearTapForgetsGone(t *testing.T) {
	// setup gives a namespace with a host tap and a mirror that the bridge lost
	setup := func(t *testing.T) *Namespace {
		_, ns := netTBridge(t, 1)
		netTLink(t, "nett0")
		runCmdOK(t, ns, "tap create lan1 bridge lo name nett0")
		runCmdOK(t, ns, "tap mirror vmt0 nett0 lo")
		runCmdOK(t, ns, "bridge destroy lo")
		if _, err := bridges.Get("lo"); err != nil {
			t.Fatal(err)
		}
		return ns
	}
	check := func(t *testing.T, ns *Namespace) {
		t.Helper()
		if len(ns.Taps) != 0 || len(ns.Mirrors) != 0 {
			t.Errorf("host taps %v and mirrors %v, want none", ns.Taps, ns.Mirrors)
		}
	}

	t.Run("by name", func(t *testing.T) {
		ns := setup(t)
		runCmdOK(t, ns, "clear tap mirror nett0")
		for _, tc := range []struct{ cmd, err string }{
			{"clear tap mirror nett0", "not a valid mirror"},
			{"tap delete nett0", "unknown tap"},
		} {
			if got := runCmdErr(t, ns, tc.cmd); got != tc.err {
				t.Errorf("%q: error %q, want %q", tc.cmd, got, tc.err)
			}
		}
		check(t, ns)
	})

	t.Run("mirror of a VM that moved", func(t *testing.T) {
		_, ns := netTBridge(t, 2)
		for _, cmd := range []string{"clear tap mirror vmt1", "clear tap mirror vm0 all"} {
			runCmdOK(t, ns, "tap mirror vm0 0 vm0 1")
			runCmdOK(t, ns, "vm net connect vm0 1 lan2")
			runCmdOK(t, ns, cmd)
			check(t, ns)
		}
	})
}

// Bug: an error of a mirror kept "clear tap" from the host taps.
func TestClearTapGoesOn(t *testing.T) {
	o, ns := netTBridge(t, 3)
	netTLink(t, "nett0", "nett1")
	for _, cmd := range []string{
		"tap create lan1 bridge lo name nett0",
		"tap create lan1 bridge lo name nett1",
		"tap mirror vm0 0 vm0 1",
		"tap mirror vm0 0 vm0 2",
	} {
		runCmdOK(t, ns, cmd)
	}

	o.fail(t, "get mirror")
	got := runCmdErr(t, ns, "clear tap")
	for _, want := range []string{"vmt1: delete mirror failed", "vmt2: delete mirror failed"} {
		if !strings.Contains(got, want) {
			t.Errorf("error %q, want one with %q", got, want)
		}
	}
	if diff := cmp.Diff(map[string]int{"lo vmt0": 101, "lo vmt1": 101, "lo vmt2": 101}, netTHostTaps()); diff != "" || len(ns.Taps) != 0 {
		t.Errorf("host taps of the namespace %v, of the bridge (-want +got):\n%s", ns.Taps, diff)
	}
	if diff := cmp.Diff(map[string]bool{"vmt1": true, "vmt2": true}, ns.Mirrors); diff != "" {
		t.Errorf("mirrors that stay (-want +got):\n%s", diff)
	}

	// each host tap is tried, also after an error
	o.fail(t, "")
	netTLink(t, "nett2", "nett3")
	for _, cmd := range []string{
		"clear tap mirror",
		"tap create lan1 bridge lo name nett2",
		"tap create lan1 bridge lo name nett3",
	} {
		runCmdOK(t, ns, cmd)
	}
	for _, tap := range []string{"nett2", "nett3"} {
		// a mirror of another namespace, so only the delete of the tap finds it
		if err := o.br.CreateMirror("vmt0", tap, "other"); err != nil {
			t.Fatal(err)
		}
	}
	o.fail(t, "get mirror")
	got = runCmdErr(t, ns, "tap delete all")
	for _, want := range []string{"nett2: delete mirror failed", "nett3: delete mirror failed"} {
		if !strings.Contains(got, want) {
			t.Errorf("error %q, want one with %q", got, want)
		}
	}
	if len(ns.Taps) != 0 {
		t.Errorf("host taps of the namespace %v, want none", ns.Taps)
	}
}

// Bug: "clear tap mirror <vm> all" stopped at the first error.
func TestClearTapMirrorVMGoesOn(t *testing.T) {
	o, ns := netTBridge(t, 3)
	runCmdOK(t, ns, "tap mirror vm0 2 vm0 0")
	runCmdOK(t, ns, "tap mirror vm0 2 vm0 1")

	o.fail(t, "mirror-vmt0")
	if got := runCmdErr(t, ns, "clear tap mirror vm0 all"); !strings.HasPrefix(got, "delete mirror failed: ") {
		t.Errorf("error %q, want only the error of the mirror", got)
	}
	if diff := cmp.Diff(map[string]bool{"vmt0": true}, ns.Mirrors); diff != "" {
		t.Errorf("mirrors that stay (-want +got):\n%s", diff)
	}

	o.fail(t, "")
	runCmdOK(t, ns, "clear tap mirror vm0 all")
	if len(ns.Mirrors) != 0 {
		t.Errorf("mirrors %v, want none", ns.Mirrors)
	}
}

// netTErrors runs each command, and wants a part of its error or, with an empty
// text, no error.
func netTErrors(t *testing.T, ns *Namespace, cases []struct{ cmd, err string }) {
	t.Helper()

	for _, tc := range cases {
		if got := runCmd(t, ns, tc.cmd)[0].Error; (got == "") != (tc.err == "") || !strings.Contains(got, tc.err) {
			t.Errorf("%q: error %q, want %q", tc.cmd, got, tc.err)
		}
	}
}

func TestTapCommands(t *testing.T) {
	o, ns := netTBridge(t, 0)
	netTLink(t, "nett0", "nett1")
	nsTTool(t, "ip", `echo "ip $*" >> `+o.log)
	if err := o.br.RecoverTap("vmt9", "", 101, false); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ cmd, name, call string }{
		{"tap create lan1 bridge lo name nett0", "nett0", "add-port lo nett0 tag=101 -- set Interface nett0 type=internal\n"},
		{"tap create 300 bridge lo ip 10.0.0.1/24 nett1", "nett1", "ip addr add dev nett1 10.0.0.1/24\n"},
	} {
		o.calls(t)
		if got := runCmdOK(t, ns, tc.cmd)[0].Response; got != tc.name {
			t.Errorf("%q = %q, want %q", tc.cmd, got, tc.name)
		}
		if got := o.calls(t); !strings.HasSuffix(got, tc.call) {
			t.Errorf("%q runs %q, want %q at the end", tc.cmd, got, tc.call)
		}
	}
	list := func(ns *Namespace) [][]string {
		rows := runCmdOK(t, ns, "tap")[0].Tabular
		slices.SortFunc(rows, slices.Compare[[]string])
		return rows
	}
	want := [][]string{{"lo", "nett0", "lan1 (101)"}, {"lo", "nett1", "300"}}
	if diff := cmp.Diff(want, list(ns)); diff != "" {
		t.Errorf("host taps (-want +got):\n%s", diff)
	}

	o.fail(t, "add-br other")
	netTErrors(t, ns, []struct{ cmd, err string }{
		{"tap create lan1 name all", "`all` is a reserved word -- cannot use for tap name"},
		{"tap create lan1 bridge all", "`all` is a reserved word -- cannot use for bridge name"},
		{"tap create 5000 bridge lo", "invalid VLAN"},
		{"tap create lan1 bridge other", "add bridge failed"},
		{"tap create lan1 bridge lo name nett0", "tap already on bridge"},
		{"tap delete nosuch", "unknown tap"},
		{"tap delete vmt9", "not a host tap"},
	})

	other := &Namespace{Name: "other", Hosts: ns.Hosts, Taps: map[string]bool{}, Mirrors: map[string]bool{}}
	addTestNamespace(t, other)
	if got := list(other); len(got) != 0 {
		t.Errorf("host taps of the other namespace %v, want none", got)
	}
	if got, want := runCmdErr(t, other, "tap delete nett0"), "not a host tap in active namespace"; got != want {
		t.Errorf("error %q, want %q", got, want)
	}
	if diff := cmp.Diff(want, list(ns)); diff != "" {
		t.Errorf("host taps after the errors (-want +got):\n%s", diff)
	}

	// the reaper tries a port again that Open vSwitch does not remove
	logged := cliTLog(t)
	o.fail(t, "del-port")
	runCmdOK(t, ns, "tap delete all")
	if n := logged("reaping taps: reap taps failed"); n != 1 {
		t.Errorf("%d errors of the reaper in the log, want 1", n)
	}
	if got := list(ns); len(got) != 0 {
		t.Errorf("host taps after the delete %v, want none", got)
	}
	o.calls(t)
	o.fail(t, "")
	reapTaps()
	if got := o.calls(t); !strings.Contains(got, "del-port lo nett0 -- --if-exists del-port lo nett1") {
		t.Errorf("commands of the second reap %q, want one that removes both ports", got)
	}
}

func TestTapMirrorCommands(t *testing.T) {
	o, ns := netTBridge(t, 2)
	if err := o.br.RecoverTap("vmt5", "", 101, true); err != nil {
		t.Fatal(err)
	}
	ns.VMs.m[2] = vmTKVM(t, 2, "vm1", NetConfig{VLAN: 101, Bridge: "lo", Tap: "vmt5"},
		NetConfig{VLAN: 101, Bridge: "other", Tap: "vmt6"}, NetConfig{VLAN: 101, Bridge: "other", Tap: "vmt7"})

	const create = "create mirror name=mirror-%v output-port=@dst select-src-port=@src"
	mirrors := func(step string, want ...string) {
		t.Helper()
		if got := ns.listNames(ns.Mirrors); !slices.Equal(got, want) {
			t.Errorf("%v: mirrors of the namespace %v, want %v", step, got, want)
		}
		for _, info := range bridges.Info() {
			if info.Name == "lo" && !slices.Equal(info.Mirrors, want) {
				t.Errorf("%v: mirrors of the bridge %v, want %v", step, info.Mirrors, want)
			}
		}
	}

	o.fail(t, "add-br other")
	netTErrors(t, ns, []struct{ cmd, err string }{
		{"tap mirror vmt0 vmt1 other", "bridge not found: other"},
		{"tap mirror vm0 x vm1 0", "invalid interface number: `x`"},
		{"tap mirror vm0 0 vm1 x", "invalid interface number: `x`"},
		{"tap mirror vm0 9 vm1 0", "no such interface 9 for vm0"},
		{"tap mirror vm0 0 vm1 9", "no such interface 9 for vm1"},
		{"tap mirror nosuch 0 vm1 0", "vms are not colocated or invalid vm name: nosuch"},
		{"tap mirror vm0 0 nosuch 0", "vms are not colocated or invalid vm name: nosuch"},
		{"tap mirror nosuch 0 gone 0", "vm not found: nosuch"},
		{"tap mirror vm0 0 vm1 1", "interfaces on different bridges: lo and other"},
		{"tap mirror vm1 1 vm1 2", "bridge not found: other"},
	})
	o.fail(t, "create mirror")
	netTErrors(t, ns, []struct{ cmd, err string }{
		{"tap mirror vmt0 vmt1 lo", "add mirror failed"},
		{"tap mirror vm0 0 vm1 0", "add mirror failed"},
	})
	mirrors("errors")
	o.fail(t, "")

	add := func() {
		t.Helper()
		for cmd, dst := range map[string]string{"tap mirror vmt0 vmt1 lo": "vmt1", "tap mirror vm0 0 vm1 0": "vmt5"} {
			o.calls(t)
			runCmdOK(t, ns, cmd)
			got := o.calls(t)
			for _, want := range []string{"--id=@src get port vmt0 ", "--id=@dst get port " + dst + " ", fmt.Sprintf(create, dst)} {
				if !strings.Contains(got, want) {
					t.Errorf("%q runs %q, want %q", cmd, got, want)
				}
			}
		}
		mirrors("both forms", "vmt1", "vmt5")
	}

	add()
	netTErrors(t, ns, []struct{ cmd, err string }{
		{"clear tap mirror vmt0", "not a valid mirror"},
		{"clear tap mirror nosuch 0", "vm not found: nosuch"},
		{"clear tap mirror vm0 x", "invalid interface number: `x`"},
		{"clear tap mirror vm0 9", "no such interface 9 for vm0"},
		{"clear tap mirror vm0 0", "not a valid mirror"},
	})
	mirrors("errors of the clear", "vmt1", "vmt5")

	runCmdOK(t, ns, "clear tap mirror vmt1")
	mirrors("clear by name", "vmt5")
	runCmdOK(t, ns, "clear tap mirror vm1 0")
	mirrors("clear by index")
	add()
	runCmdOK(t, ns, "clear tap mirror vm1 all")
	mirrors("clear of a VM", "vmt1")
	runCmdOK(t, ns, "clear tap mirror vmt1")
	add()
	runCmdOK(t, ns, "clear tap mirror")
	mirrors("clear with no name")
}

// VMs on two hosts give one error for each of the two, and a host without a VM of
// the command gives none.
func TestTapMirrorOnHosts(t *testing.T) {
	ns := nsTNew(t, "mirrorhosts")
	net := meshTStart(t)
	for i, host := range []string{"kn1", "kn2", "kn3"} {
		vm := nsTVM(1, ns.Name, fmt.Sprint("vm", i+1))
		vm.Networks = NetConfigs{{VLAN: 101, Bridge: "lo", Tap: fmt.Sprint("t", i)}}
		meshTHost(t, net, ns, host).VMs.m[1] = vm
	}

	const notColocated = "vms are not colocated or invalid vm name: "
	for cmd, want := range map[string][]string{
		"tap mirror vm1 0 vm2 0": {"kn1||" + notColocated + "vm2", "kn2||" + notColocated + "vm1"},
		// only the host with the VM answers
		"clear tap mirror vm1 0": {"kn1||not a valid mirror"},
	} {
		if diff := cmp.Diff(want, meshTRows(runCmd(t, ns, cmd))); diff != "" {
			t.Errorf("responses to %q (-want +got):\n%s", cmd, diff)
		}
	}
}

// The mirror of two VMs of one host succeeds, with no error from the other hosts.
func TestTapMirrorOnOneOfHosts(t *testing.T) {
	nsTRegistry(t)
	_, ns := netTBridge(t, 2)
	ns.VMs.m[2] = vmTKVM(t, 2, "vm1", NetConfig{VLAN: 101, Bridge: "lo", Tap: "vmt1"})
	net := meshTStart(t)
	meshTHost(t, net, ns, "kn1").VMs.m[3] = vmTKVM(t, 3, "vm2", NetConfig{VLAN: 101, Bridge: "lo"})

	if diff := cmp.Diff([]string{hostname + "||"}, meshTRows(runCmd(t, ns, "tap mirror vm0 0 vm1 0"))); diff != "" {
		t.Errorf("responses (-want +got):\n%s", diff)
	}
	if got := ns.listNames(ns.Mirrors); !slices.Equal(got, []string{"vmt1"}) {
		t.Errorf("mirrors of the namespace %v, want vmt1", got)
	}
}

func TestBridgeSubcommands(t *testing.T) {
	o, ns := netTBridge(t, 2)
	runCmdOK(t, ns, "vm net bond vm0 0,1 active-backup active name b0")

	// "bridge" makes the default bridge
	netTLink(t, DefaultBridge)
	t.Cleanup(func() {
		if err := bridges.DestroyBridge(DefaultBridge); err != nil {
			t.Errorf("destroy the default bridge: %v", err)
		}
	})
	list := func() minicli.Response {
		resp := *runCmdOK(t, ns, "bridge")[0]
		slices.SortFunc(resp.Tabular, slices.Compare[[]string])
		return resp
	}

	run := func(cmd, format string) (port string) {
		t.Helper()
		o.calls(t)
		runCmdOK(t, ns, cmd)
		got := o.calls(t)
		if fields := strings.Fields(got); len(fields) > 2 {
			port = fields[2]
		}
		if want := strings.ReplaceAll(format, "#", port) + "\n"; got != want {
			t.Errorf("%q runs %q, want %q", cmd, got, want)
		}
		return port
	}

	run("bridge trunk lo nettrunk", "add-port lo nettrunk")
	run("bridge config lo other_config:a=b", "set bridge lo other_config:a=b")
	vxlan := run("bridge tunnel vxlan lo 10.0.0.1", "add-port lo # -- set interface # type=vxlan options:remote_ip=10.0.0.1")
	gre := run("bridge tunnel gre lo 10.0.0.2 7", "add-port lo # -- set interface # type=gre options:remote_ip=10.0.0.2 options:key=7")

	want := []string{"lo", "false", "[lan1 (101)]", "[nettrunk]", fmt.Sprintf("[%v %v]", min(vxlan, gre), max(vxlan, gre)), "[b0 (vmt0 vmt1)]", `{"other_config:a":"b"}`}
	resp := list()
	if diff := cmp.Diff([]string{"bridge", "preexisting", "vlans", "trunks", "tunnels", "bonds", "config"}, resp.Header); diff != "" {
		t.Errorf("columns (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([][]string{want, {DefaultBridge, "false", "[]", "[]", "[]", "[]", "{}"}}, resp.Tabular); diff != "" {
		t.Errorf("bridges (-want +got):\n%s", diff)
	}

	run("bridge notrunk lo nettrunk", "--if-exists del-port lo nettrunk")
	run("bridge notunnel lo "+vxlan, "--if-exists del-port lo "+vxlan)
	run("bridge notunnel lo "+gre, "--if-exists del-port lo "+gre)

	o.fail(t, "add-br other\nbr-exists other")
	netTErrors(t, ns, []struct{ cmd, err string }{
		{"bridge notrunk lo nettrunk", "unknown trunk: nettrunk"},
		{"bridge notunnel lo " + gre, "unknown tunnel: " + gre},
		{"bridge config lo x", "expected key=value"},
		// these commands make the bridge
		{"bridge trunk other nettrunk", "add bridge failed"},
		{"bridge config other a=b", "add bridge failed"},
		{"bridge tunnel vxlan other 10.0.0.1", "add bridge failed"},
	})
	if got := list().Tabular[0]; got[3] != "[]" || got[4] != "[]" {
		t.Errorf("trunks %v and tunnels %v after the delete, want none", got[3], got[4])
	}
}

func TestBridgeMirrorsCommand(t *testing.T) {
	ns := cliTNamespace(t, "mirrors")
	dir := t.TempDir()
	// the last argument is the table
	nsTTool(t, "ovs-vsctl", `cat "`+dir+`/$4"`)
	cliTWrite(t, dir, "Bridge", `{"headings":["name","mirrors"],"data":[["br1",["uuid","m2"]],["br0",["uuid","m1"]]]}`)
	cliTWrite(t, dir, "Mirror", `{"headings":["_uuid","name","output_port","external_ids"],"data":[`+
		`[["uuid","m1"],"mirror-t0",["uuid","p1"],["map",[["minimega-namespace","exp"],["minimega-kind","tap-mirror"]]]],`+
		`[["uuid","m2"],"span",["set",[]],["map",[]]]]}`)
	cliTWrite(t, dir, "Port", `{"headings":["_uuid","name"],"data":[[["uuid","p1"],"t0"]]}`)

	br0, br1 := []string{"br0", "mirror-t0", "t0", "exp", "tap-mirror"}, []string{"br1", "span", "", "", "external"}
	for cmd, want := range map[string][][]string{
		"bridge mirrors":     {br0, br1},
		"bridge mirrors br1": {br1},
	} {
		resp := runCmdOK(t, ns, cmd)[0]
		if diff := cmp.Diff([]string{"bridge", "mirror", "output", "namespace", "kind"}, resp.Header); diff != "" {
			t.Errorf("%q: columns (-want +got):\n%s", cmd, diff)
		}
		if diff := cmp.Diff(want, resp.Tabular); diff != "" {
			t.Errorf("%q: mirrors (-want +got):\n%s", cmd, diff)
		}
	}

	cliTWrite(t, dir, "Mirror", "{")
	if got := runCmdErr(t, ns, "bridge mirrors"); !strings.Contains(got, "parse ovs-vsctl list Mirror") {
		t.Errorf("error %q, want one about the table Mirror", got)
	}
}

func TestBridgesDestroy(t *testing.T) {
	o, ns := netTBridge(t, 0)
	netTLink(t, "nett0")
	runCmdOK(t, ns, "tap create lan1 bridge lo name nett0")
	file := func(name string) string { return filepath.Join(*f_base, name) }

	o.fail(t, "del-br")
	wantErr(t, bridgesDestroy(), "delete bridge failed")
	if got := netTFile(t, "bridges"); !strings.Contains(got, "\nlo ") {
		t.Errorf("bridges file %q after an error, want the row of lo", got)
	}

	o.fail(t, "")
	if err := bridgesDestroy(); err != nil {
		t.Fatal(err)
	}
	if _, ok := bridges.Lookup("lo"); ok {
		t.Error("the bridge lo is not gone")
	}
	for _, name := range []string{"bridges", "taps"} {
		if _, err := os.Stat(file(name)); !os.IsNotExist(err) {
			t.Errorf("%v file: %v, want no file", name, err)
		}
	}

	// a folder that is not empty cannot be removed
	for name, want := range map[string]string{"bridges": "could not remove bridge file", "taps": "could not remove taps file"} {
		if err := os.MkdirAll(filepath.Join(file(name), "x"), 0o755); err != nil {
			t.Fatal(err)
		}
		wantErr(t, bridgesDestroy(), want)
		if err := os.RemoveAll(file(name)); err != nil {
			t.Fatal(err)
		}
	}

	// the clean-up destroys the bridge
	if _, err := bridges.Get("lo"); err != nil {
		t.Fatal(err)
	}
}

func TestTapSuggest(t *testing.T) {
	check := func(t *testing.T, line string, want ...string) {
		t.Helper()
		if diff := cmp.Diff(want, cliTSuggest(line), cmpopts.EquateEmpty()); diff != "" {
			t.Errorf("%q: suggestions (-want +got):\n%s", line, diff)
		}
	}

	t.Run("taps and VMs", func(t *testing.T) {
		ns := vmcTNamespace(t, vmTKVM(t, 1, "web1"))
		ns.Taps = map[string]bool{"nett0": true, "nett1": true, "x": true}
		cliTActive(t, ns)
		vmTVLANs(t)
		if err := vlans.AddAlias(ns.Name, "lan1", 101); err != nil {
			t.Fatal(err)
		}

		check(t, "tap delete ", "all", "nett0", "nett1", "x")
		check(t, "tap delete nett", "nett0", "nett1")
		check(t, "tap delete a", "all")
		check(t, "tap create l", "lan1")
		check(t, "tap mirror we", "web1")
		check(t, "tap mirror web1 0 we", "web1")
		check(t, "tap mirror web1 ")
	})

	t.Run("bridges", func(t *testing.T) {
		_, ns := netTBridge(t, 0)
		cliTActive(t, ns)

		check(t, "tap create lan1 bridge l", "lo")
		check(t, "bridge destroy l", "lo")
		check(t, "bridge destroy x")
		check(t, "bridge trunk lo x")
	})
}

// Bug: these commands made the bridge of a wrong name, and "bridge destroy" then
// reported success.
func TestBridgeNotFound(t *testing.T) {
	o, ns := netTBridge(t, 2)
	ns.VMs.m[2] = vmTKVM(t, 2, "vm1", NetConfig{VLAN: 101, Bridge: "nosuch", Tap: "vmt5"}, NetConfig{VLAN: 101, Bridge: "nosuch", Tap: "vmt6"})
	o.fail(t, "br-exists nosuch\nbr-exists "+DefaultBridge)

	for cmd, name := range map[string]string{
		"bridge destroy nosuch":       "nosuch",
		"bridge notrunk nosuch eth1":  "nosuch",
		"bridge notunnel nosuch eth1": "nosuch",
		"tap mirror vmt0 vmt1 nosuch": "nosuch",
		"tap mirror vmt0 vmt1":        DefaultBridge,
		"tap mirror vm1 0 vm1 1":      "nosuch",
	} {
		// phenix reads this text
		if got, want := runCmd(t, ns, cmd)[0].Error, "bridge not found: "+name; got != want {
			t.Errorf("%q: error %q, want %q", cmd, got, want)
		}
		if got := o.calls(t); strings.Contains(got, "add-br") {
			t.Errorf("%q runs %q, want no add-br", cmd, got)
		}
	}
}

// Bug: after a failed destroy of a bridge that Open vSwitch no longer has, the next
// "bridge destroy" did not find the bridge, and "ns del-bridge" forgot it.
func TestBridgeDestroyAgain(t *testing.T) {
	o, ns := netTBridge(t, 0)
	ns.setHosts(map[string]bool{hostname: true})
	ns.Bridges = map[string]uint32{"lo": 1}

	// the error of del-br stands for each error of the clean-up
	o.fail(t, "del-br\nbr-exists lo")
	netTErrors(t, ns, []struct{ cmd, err string }{
		{"bridge destroy lo", "delete bridge failed"},
		{"bridge destroy lo", "delete bridge failed"},
		{"bridge notrunk lo eth1", "bridge not found: lo"},
		{"ns del-bridge lo", "delete bridge failed"},
	})
	if _, ok := bridges.Lookup("lo"); !ok || len(ns.Bridges) != 1 {
		t.Errorf("bridge is managed = %v, bridges of the namespace %v, want lo", ok, ns.Bridges)
	}

	o.fail(t, "br-exists lo")
	netTErrors(t, ns, []struct{ cmd, err string }{
		{"ns del-bridge lo", ""},
		{"bridge destroy lo", "bridge not found: lo"},
	})
	if len(ns.Bridges) != 0 {
		t.Errorf("bridges of the namespace after the destroy %v, want none", ns.Bridges)
	}

	// the clean-up destroys the bridge
	o.fail(t, "")
	if _, err := bridges.Get("lo"); err != nil {
		t.Fatal(err)
	}
}
