// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/vishvananda/netlink"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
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
		"lo nett4 ns//200 ns\n")
	o.calls(t)
	o.fail(t, "add-br other")
	if err := recoverHostTaps(); err != nil {
		t.Errorf("recoverHostTaps() = %v, want nil", err)
	}

	for _, want := range []string{
		`skipping row "lo two" of the taps file: expected three or four columns in taps file: got 2`,
		`skipping row "nobr nett0 ns//gone ns" of the taps file: unable to get VLAN ID for alias ns//gone on host tap nett0: unallocated`,
		`skipping row "other nett1 ns//lan ns" of the taps file: unable to get bridge other for host tap nett1: `,
	} {
		if n := logged(want); n != 1 {
			t.Errorf("%d messages with %q, want 1", n, want)
		}
	}
	if diff := cmp.Diff(map[string]int{"lo nett2": 101, "lo nett3": 300, "lo nett4": 301}, netTHostTaps()); diff != "" {
		t.Errorf("host taps (-want +got):\n%s", diff)
	}
	if got := o.calls(t); strings.Contains(got, "add-br nobr") {
		t.Errorf("a row with an unknown VLAN made its bridge: %q", got)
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

func TestHostTapsInParallel(t *testing.T) {
	o, ns := netTBridge(t, 1)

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
	cliTParallel(8, run("tap create lan1 bridge lo name nett#"), run("tap"), run("tap mirror vmt0 netm# lo"))

	if diff := cmp.Diff(want, ns.Taps); diff != "" {
		t.Errorf("host taps of the namespace (-want +got):\n%s", diff)
	}
	if len(ns.Mirrors) != 8 {
		t.Errorf("mirrors of the namespace %v, want 8", ns.Mirrors)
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

		o.fail(t, "")
		remake(t)
		runCmdOK(t, ns, "bridge destroy lo")
		check(t, files, "lo")
		remake(t)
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

// Bug: the namespace got the name of a tap only after dhclient ended, so "clear
// namespace" before that left the tap for ever.
func TestTapDHCP(t *testing.T) {
	const create = "tap create lan1 bridge lo dhcp nett0"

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

			dir := t.TempDir()
			started, end := filepath.Join(dir, "started"), filepath.Join(dir, "end")
			nsTTool(t, "dhclient", "echo $1 > "+started+"; while [ ! -e "+end+" ]; do sleep 0.01; done")

			got := make(chan string, 1)
			go func() {
				resp := runCmd(t, ns, create)[0]
				got <- resp.Response + "|" + resp.Error
			}()
			finish := sync.OnceValue(func() string {
				cliTWrite(t, dir, "end", "")
				return <-got
			})
			t.Cleanup(func() { finish() })
			polltest.Until(t, "dhclient to run", func() bool {
				b, _ := os.ReadFile(started)
				return string(b) == "nett0\n"
			})

			tc.while(t, ns)

			if res := finish(); res != "nett0|" {
				t.Errorf("%q = %q, want the name nett0 and no error", create, res)
			}
			if diff := cmp.Diff(tc.want, ns.Taps); diff != "" {
				t.Errorf("host taps of the namespace (-want +got):\n%s", diff)
			}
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

	t.Run("all", func(t *testing.T) {
		ns := setup(t)
		runCmdOK(t, ns, "clear tap")
		check(t, ns)
	})

	t.Run("by name", func(t *testing.T) {
		ns := setup(t)
		for _, tc := range []struct{ cmd, err string }{
			{"clear tap mirror nett0", "unknown tap"},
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
		runCmdOK(t, ns, "tap mirror vm0 0 vm0 1")
		runCmdOK(t, ns, "vm net connect vm0 1 lan2")
		if got, want := runCmdErr(t, ns, "clear tap mirror vmt1"), "tap is not a mirror on bridge lo: vmt1"; got != want {
			t.Errorf("error %q, want %q", got, want)
		}
		check(t, ns)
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
