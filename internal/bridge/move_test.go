// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"errors"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// moveBridge returns a bridge with the taps on an ovsModel.
func moveBridge(t *testing.T, taps ...string) (*Bridge, *ovsModel) {
	t.Helper()

	m := useOVSModel(t, "test_bridge")
	b := newTestBridge(ovsReaper{})
	for _, tap := range taps {
		if err := b.AddTap(tap, "", 5, false); err != nil {
			t.Fatal(err)
		}
	}

	return b, m
}

// Bug: a tap that left its bridge left a mirror that gets no frames, and that
// blocked a new mirror to its destination.
func TestRemoveTapDropsMirrors(t *testing.T) {
	setup := func(t *testing.T) (*Bridge, *ovsModel) {
		b, m := moveBridge(t, "src", "dst", "dst2", "all", "other")
		for dst, src := range map[string]string{"dst": "src", "dst2": "src", "all": "", "other": "dst"} {
			if err := b.CreateMirror(src, dst, "exp"); err != nil {
				t.Fatal(err)
			}
		}
		return b, m
	}

	for _, tc := range []struct {
		tap  string
		want []string
	}{
		{"src", []string{"mirror-all", "mirror-other"}},
		{"dst", []string{"mirror-all", "mirror-dst2"}},
		{"all", []string{"mirror-dst", "mirror-dst2", "mirror-other"}},
	} {
		t.Run(tc.tap, func(t *testing.T) {
			b, m := setup(t)
			lines := recordLog(t, log.WARN)
			if err := b.RemoveTap(tc.tap); err != nil {
				t.Fatal(err)
			}
			if got := m.mirrorNames(); !slices.Equal(got, tc.want) || len(b.mirrors) != len(tc.want) {
				t.Errorf("mirrors %v in Open vSwitch, %v on the bridge, want %v", got, b.mirrors, tc.want)
			}
			if got := lines("the port of tap " + tc.tap + " "); len(got) != 4-len(tc.want) {
				t.Errorf("warnings %q, want one for each mirror that is gone", got)
			}
		})
	}

	t.Run("refused", func(t *testing.T) {
		b, m := setup(t)
		m.fail = func(cmd []string) bool { return strings.HasPrefix(strings.Join(cmd, " "), "get mirror") }
		if err := b.RemoveTap("dst"); err != nil {
			t.Errorf("RemoveTap = %v, want nil", err)
		}
		m.fail = nil
		if err := b.ReapTaps(); err != nil {
			t.Fatal(err)
		}
		if got, want := m.mirrorNames(), []string{"mirror-all", "mirror-dst2"}; !slices.Equal(got, want) {
			t.Errorf("mirrors after the reap %v, want %v", got, want)
		}
	})

	t.Run("row is gone", func(t *testing.T) {
		b, m := setup(t)
		delete(m.mirrors, "mirror-dst")
		if err := b.RemoveTap("dst"); err != nil {
			t.Fatal(err)
		}
		if b.mirrors["dst"] {
			t.Error("the bridge has the mirror that is gone")
		}
		lines := recordLog(t, log.WARN)
		if err := b.RemoveTap("src"); err != nil {
			t.Fatal(err)
		}
		if got := lines("its mirror to dst\n"); len(got) != 0 {
			t.Errorf("warnings about the mirror that is gone: %q", got)
		}
	})

	t.Run("mirror again", func(t *testing.T) {
		b, _ := setup(t)
		if err := b.RemoveTap("dst"); err != nil {
			t.Fatal(err)
		}
		if err := b.AddTap("dst", "", 6, false); err != nil {
			t.Fatal(err)
		}
		if err := b.CreateMirror("src", "dst", "exp"); err != nil {
			t.Errorf("CreateMirror after the move: %v", err)
		}
		if err := b.DestroyMirror("dst"); err != nil {
			t.Error(err)
		}
		if _, ok := b.tapMirrors["dst"]; ok {
			t.Error("the bridge has the record of a mirror that is gone")
		}
	})
}

// Bug: the mirror from a tap that was destroyed stayed with no source, and it
// blocked a new mirror to its destination.
func TestDestroyTapDropsMirrors(t *testing.T) {
	b, m := moveBridge(t, "src", "dst", "dst2", "all", "other")
	for dst, src := range map[string]string{"dst": "src", "dst2": "src", "all": "", "other": "dst"} {
		if err := b.CreateMirror(src, dst, "exp"); err != nil {
			t.Fatal(err)
		}
	}

	if err := b.DestroyTap("src"); err != nil {
		t.Fatal(err)
	}
	if got, want := m.mirrorNames(), []string{"mirror-all", "mirror-other"}; !slices.Equal(got, want) || len(b.mirrors) != len(want) {
		t.Errorf("mirrors %v in Open vSwitch, %v on the bridge, want %v", got, b.mirrors, want)
	}

	if err := b.AddTap("src", "", 5, false); err != nil {
		t.Fatal(err)
	}
	if err := b.CreateMirror("src", "dst", "exp"); err != nil {
		t.Errorf("CreateMirror from a new tap with the name = %v, want nil", err)
	}

	// Open vSwitch refuses the delete, and the reaper tries it again
	m.fail = func(cmd []string) bool { return strings.HasPrefix(strings.Join(cmd, " "), "get mirror") }
	if err := b.DestroyTap("src"); err != nil {
		t.Errorf("DestroyTap = %v, want nil", err)
	}
	m.fail = nil
	if err := b.ReapTaps(); err != nil {
		t.Fatal(err)
	}
	if got, want := m.mirrorNames(), []string{"mirror-all", "mirror-other"}; !slices.Equal(got, want) {
		t.Errorf("mirrors after the reap %v, want %v", got, want)
	}
}

// Bug: a bond took the ports of its taps off the bridge and left the mirrors from
// and to them, which get no frames and block a new mirror.
func TestBondDropsMirrors(t *testing.T) {
	b, m := moveBridge(t, "src", "dst", "src2", "dst2", "all")
	mirror := func() {
		t.Helper()
		for dst, src := range map[string]string{"dst": "src", "dst2": "src2"} {
			if err := b.CreateMirror(src, dst, "exp"); err != nil {
				t.Errorf("CreateMirror(%v, %v) = %v, want nil", src, dst, err)
			}
		}
	}
	mirror()
	if err := b.CreateMirror("", "all", "exp"); err != nil {
		t.Fatal(err)
	}
	// bond makes a bond of the source of one mirror and the destination of the other
	bond := func() error {
		_, err := b.AddBond("bond0", "active-backup", "off", false, map[string]int{"src": 5, "dst2": 5}, 40)
		return err
	}

	m.fail = func(cmd []string) bool { return cmd[0] == "add-bond" }
	if err := bond(); err == nil {
		t.Fatal("AddBond did not fail")
	}
	if got, want := m.mirrorNames(), []string{"mirror-all", "mirror-dst", "mirror-dst2"}; !slices.Equal(got, want) {
		t.Errorf("mirrors after a refused bond %v, want %v", got, want)
	}

	m.fail = nil
	if err := bond(); err != nil {
		t.Fatal(err)
	}
	if got, want := m.mirrorNames(), []string{"mirror-all"}; !slices.Equal(got, want) || len(b.mirrors) != 1 {
		t.Errorf("mirrors after the bond %v in Open vSwitch, %v on the bridge, want %v", got, b.mirrors, want)
	}

	if err := b.DeleteBond("bond0"); err != nil {
		t.Fatal(err)
	}
	mirror()
}

// A recovered mirror goes away with its source tap too.
func TestRemoveTapDropsRecoveredMirror(t *testing.T) {
	self, err := selfOwner()
	if err != nil {
		t.Fatal(err)
	}
	dead := self
	dead.pid = 999999999

	cmds := fakeOVSDB(t, map[string]string{
		"Bridge": `{"data":[["test_bridge",["set",[["uuid","m1"],["uuid","m2"]]]]],"headings":["name","mirrors"]}`,
		"Mirror": `{"data":[` +
			`[["uuid","m1"],"mirror-dst",["uuid","p2"],["uuid","p1"],` + tapMirrorMap(dead) + `],` +
			`[["uuid","m2"],"mirror-all",["uuid","p3"],["set",[]],` + tapMirrorMap(dead) + `]` +
			`],"headings":["_uuid","name","output_port","select_src_port","external_ids"]}`,
		"Port": `{"data":[[["uuid","p1"],"src"],[["uuid","p2"],"dst"],[["uuid","p3"],"all"]],"headings":["_uuid","name"]}`,
	}, 0)

	b := newTestBridge(ovsReaper{})
	for _, tap := range []string{"src", "dst", "all"} {
		if err := b.RecoverTap(tap, "", 5, false); err != nil {
			t.Fatal(err)
		}
	}
	bs := bridgesWith(b)
	if _, err := bs.RecoverMirrors(); err != nil {
		t.Fatal(err)
	}
	if owner, ok := bs.MirrorOwner("dst"); !ok || owner != "exp" {
		t.Errorf("MirrorOwner(dst) = %q, %v, want exp", owner, ok)
	}
	if want := "--columns=_uuid,name,output_port,select_src_port,external_ids list Mirror"; !cmds.has(want) {
		t.Errorf("missing %q in %q", want, cmds.cmds)
	}

	if err := b.RemoveTap("src"); err != nil {
		t.Fatal(err)
	}
	if b.mirrors["dst"] || !b.mirrors["all"] || !cmds.has("get mirror mirror-dst") {
		t.Errorf("mirrors %v after the source left, want only all: %q", b.mirrors, cmds.cmds)
	}
}

func TestMirrorOwner(t *testing.T) {
	b, m := moveBridge(t, "src", "dst", "dst2", "cap")
	bs := bridgesWith(b)
	for dst, namespace := range map[string]string{"dst": "exp", "dst2": "other"} {
		if err := b.CreateMirror("src", dst, namespace); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.createMirror("src", "cap", MirrorTags{Namespace: "exp", Kind: MirrorKindBridge}); err != nil {
		t.Fatal(err)
	}
	// check wants the owner of each mirror, or "none" for a tap with no mirror
	check := func(step string, want map[string]string) {
		t.Helper()
		for tap, want := range want {
			got, ok := bs.MirrorOwner(tap)
			if !ok {
				got = "none"
			}
			if got != want {
				t.Errorf("%v: MirrorOwner(%v) = %q, want %q", step, tap, got, want)
			}
		}
	}

	check("three mirrors", map[string]string{"src": "none", "dst": "exp", "dst2": "other", "cap": ""})

	// the reaper still has to remove the mirror of dst
	m.fail = func(cmd []string) bool { return strings.HasPrefix(strings.Join(cmd, " "), "get mirror") }
	if err := b.DestroyTap("dst"); err == nil {
		t.Fatal("DestroyTap did not fail")
	}
	check("a mirror that stays", map[string]string{"dst": "none", "dst2": "other"})

	b.setDestroyed()
	check("destroyed bridge", map[string]string{"dst2": "none"})
}

// keepQos makes keptQos have only a QoS of the tap until the test ends.
func keepQos(t *testing.T, tap string) {
	t.Helper()

	old := keptQos
	t.Cleanup(func() { keptQos = old })
	keptQos = map[string]*qos{tap: {Loss: "5"}}
}

// Bug: a tap that moved to another bridge or VLAN lost its QoS.
func TestRestoreQos(t *testing.T) {
	var out string
	var fail error
	b, cmds := qosBridge(t, &out, &fail)
	keepQos(t, "other")

	const (
		tbf   = "tc qdisc replace root dev vm tbf rate 1mbit burst 10.000kbit latency 20ms"
		netem = "tc qdisc replace root dev vm netem delay 10ms loss 5"
	)
	move := func() error {
		t.Helper()
		if err := b.RemoveTap("vm"); err != nil {
			t.Fatal(err)
		}
		if err := b.AddTap("vm", "", 5, false); err != nil {
			t.Fatal(err)
		}
		cmds.cmds = nil
		return b.RestoreQos("vm")
	}

	for _, tc := range []struct {
		ops  []QosOption
		want string
	}{
		{[]QosOption{{Rate, "1mbit"}}, tbf},
		{[]QosOption{{Loss, "5"}, {Delay, "10ms"}}, netem},
	} {
		for _, op := range tc.ops {
			if err := b.UpdateQos("vm", op); err != nil {
				t.Fatal(err)
			}
		}
		if err := move(); err != nil {
			t.Fatal(err)
		}
		if got := b.GetQos("vm"); !slices.Equal(got, tc.ops) || !slices.Equal(cmds.cmds, []string{tc.want}) {
			t.Errorf("after the move: QoS %v and commands %q, want %v and %q", got, cmds.cmds, tc.ops, tc.want)
		}
	}

	// the second RemoveTap finds a tap with no QoS and keeps the one of the first
	if err := b.RemoveTap("vm"); err != nil {
		t.Fatal(err)
	}
	if err := b.AddTap("vm", "", 5, false); err != nil {
		t.Fatal(err)
	}
	if err := move(); err != nil || b.GetQos("vm") == nil {
		t.Errorf("RestoreQos after two moves = %v with the QoS %v, want the QoS", err, b.GetQos("vm"))
	}

	// tc refuses the QoS, so the state of the device is not known
	out, fail = "refused", exec.ErrNotFound
	if err := move(); err == nil || err.Error() != "unable to restore the qos of tap vm: refused" {
		t.Errorf("RestoreQos = %v, want the output of tc", err)
	}
	fail, cmds.cmds = nil, nil
	if got := b.GetQos("vm"); got != nil {
		t.Errorf("QoS after a refused tc: %v, want none", got)
	}
	if err := b.RemoveQos("vm"); err != nil || !slices.Equal(cmds.cmds, []string{"tc qdisc del dev vm root"}) {
		t.Errorf("RemoveQos = %v with the commands %q, want one delete", err, cmds.cmds)
	}

	// nothing to restore
	cmds.cmds = nil
	for _, tap := range []string{"vm", "other"} {
		if err := b.RestoreQos(tap); err != nil || len(cmds.cmds) != 0 {
			t.Errorf("RestoreQos(%v) = %v with the commands %q, want neither", tap, err, cmds.cmds)
		}
	}
	if keptQos["other"] == nil {
		t.Error("RestoreQos of a tap that is not on the bridge forgot its QoS")
	}
}

// RemoveKeptQos drops only the QoS of its tap.
func TestRemoveKeptQos(t *testing.T) {
	keepQos(t, "vm")
	keptQos["other"] = &qos{Loss: "5"}

	for _, want := range []bool{true, false} {
		if got := bridgesWith().RemoveKeptQos("vm"); got != want {
			t.Errorf("RemoveKeptQos = %v, want %v", got, want)
		}
	}
	if keptQos["vm"] != nil || keptQos["other"] == nil {
		t.Errorf("kept QoS %v, want only the QoS of other", keptQos)
	}
}

// A new device must not get the QoS of an old one with its name.
func TestKeptQosForgotten(t *testing.T) {
	const name = "mmtkept"

	check := func(t *testing.T) {
		t.Helper()
		if q := keptQos[name]; q != nil {
			t.Errorf("the QoS %+v of %v stays", *q, name)
		}
	}

	t.Run("CreateTap and DestroyTap", func(t *testing.T) {
		testenv.NetNS(t)
		requireNetAdmin(t)
		useFakeCommands(t)
		cleanupLinks(t, name)

		keepQos(t, name)
		if _, err := newTestBridge(ovsReaper{}).CreateTap(name, "", 5); err != nil {
			t.Fatal(err)
		}
		check(t)

		// the device of the failed create is not the one of the QoS
		keepQos(t, name)
		if _, err := newTestBridge(ovsReaper{}).CreateTap(name, "", 5); err == nil || keptQos[name] == nil {
			t.Errorf("CreateTap with a taken name = %v and the QoS %v, want an error and the QoS", err, keptQos[name])
		}

		if err := DestroyTap(name); err != nil {
			t.Fatal(err)
		}
		check(t)
	})

	t.Run("CreateContainerTap", func(t *testing.T) {
		useFakeCommands(t)
		keepQos(t, name)
		if _, err := newTestBridge(ovsReaper{}).CreateContainerTap(name, "ns", "00:11:22:33:44:55", 5, 0); err != nil {
			t.Fatal(err)
		}
		check(t)
	})
}

// TestOVSMoveTap checks the queue discipline and the mirrors of a real tap that
// moves. Open vSwitch deletes the queue discipline of a device that it adds.
func TestOVSMoveTap(t *testing.T) {
	testenv.RequirePrivileged(t, "ovs-vsctl", "ovs-ofctl", "tc")

	const name = "mmtmv"
	_, br := newOVSBridge(t, name)

	var taps []string
	for range 3 {
		tap, err := br.CreateTap("", "", 5)
		if err != nil {
			t.Fatal(err)
		}
		cleanupLinks(t, tap)
		taps = append(taps, tap)
	}
	tap := taps[0]
	wantQdisc := func(step string) {
		t.Helper()
		out, err := exec.Command("tc", "qdisc", "show", "dev", tap).CombinedOutput()
		if err != nil {
			t.Fatalf("tc qdisc show: %v: %s", err, out)
		}
		if !strings.Contains(string(out), "tbf") {
			t.Errorf("%v: queue disciplines %q, want tbf", step, out)
		}
	}

	if err := br.UpdateQos(tap, QosOption{Rate, "1mbit"}); err != nil {
		t.Fatal(err)
	}
	if err := br.CreateMirror(tap, taps[1], "exp"); err != nil {
		t.Fatal(err)
	}
	wantQdisc("new QoS")

	if err := br.RemoveTap(tap); err != nil {
		t.Fatal(err)
	}
	if err := br.AddTap(tap, "", 6, false); err != nil {
		t.Fatal(err)
	}
	if err := br.RestoreQos(tap); err != nil {
		t.Error(err)
	}
	wantQdisc("move")
	noMirror := func(step string) {
		t.Helper()
		if got, err := ListMirrors(name); err != nil || len(got) != 0 {
			t.Errorf("ListMirrors after the %v = %+v, %v, want none", step, got, err)
		}
	}
	noMirror("move")
	if err := br.CreateMirror(tap, taps[1], "exp"); err != nil {
		t.Fatal(err)
	}

	// a bond and its delete add the ports of its taps again
	bond, err := br.AddBond("", "active-backup", "off", false, map[string]int{tap: 6, taps[2]: 5}, 40)
	if err != nil {
		t.Fatal(err)
	}
	wantQdisc("bond")
	noMirror("bond")
	if err := br.CreateMirror(tap, taps[1], "exp"); err == nil {
		t.Error("CreateMirror from a tap in a bond = nil, want an error")
	}
	if err := br.DeleteBond(bond); err != nil {
		t.Fatal(err)
	}
	wantQdisc("delete of the bond")
	if err := br.CreateMirror(tap, taps[1], "exp"); err != nil {
		t.Errorf("CreateMirror after the delete of the bond: %v", err)
	}
}

// Bug: a bond and its delete dropped the queue disciplines of the taps, while
// GetQos still gave their QoS.
func TestBondKeepsQos(t *testing.T) {
	const replace = "tc qdisc replace root dev t0 netem loss 5"
	b, m := moveBridge(t, "t0", "t1")
	var refuse bool
	processExec = func(args []string) (string, error) {
		m.cmds.add(strings.Join(args, " "))
		if refuse {
			return "refused", exec.ErrNotFound
		}
		return "", nil
	}
	steps := []struct {
		name string
		run  func() error
	}{
		{"bond", func() error {
			_, err := b.AddBond("bond0", "active-backup", "off", false, map[string]int{"t0": 5, "t1": 5}, 40)
			return err
		}},
		{"delete of the bond", func() error { return b.DeleteBond("bond0") }},
	}

	for _, refuse = range []bool{false, true} {
		for _, step := range steps {
			b.taps["t0"].qos = &qos{Loss: "5"}
			lines := recordLog(t, log.ERROR)
			m.cmds.cmds = nil
			if err := step.run(); err != nil {
				t.Fatalf("%v: %v", step.name, err)
			}
			if n := len(m.cmds.cmds); n != 2 || m.cmds.cmds[1] != replace {
				t.Errorf("%v: commands %q, want %q at the end", step.name, m.cmds.cmds, replace)
			}

			want, errs := []QosOption{{Loss, "5"}}, 0
			if refuse {
				want, errs = nil, 1
			}
			if got := b.GetQos("t0"); !slices.Equal(got, want) {
				t.Errorf("%v, tc refuses %v: QoS %v, want %v", step.name, refuse, got, want)
			}
			if got := lines("unable to restore the qos of tap t0: refused"); len(got) != errs {
				t.Errorf("%v, tc refuses %v: errors in the log %q, want %d", step.name, refuse, got, errs)
			}
		}
	}
}

// Bug: a host tap with the name of a trunk, tunnel, or bond port took the port off
// the bridge and reported success.
func TestHostTapOnTrunk(t *testing.T) {
	b, m := moveBridge(t, "t0", "t1")
	b.tapChan = testTapChan()
	if err := b.AddTrunk("eth1"); err != nil {
		t.Fatal(err)
	}
	if err := b.AddTunnel(TunnelGRE, "10.0.0.1", ""); err != nil {
		t.Fatal(err)
	}

	if _, err := b.AddBond("bond0", "active-backup", "off", false, map[string]int{"t0": 5, "t1": 5}, 40); err != nil {
		t.Fatal(err)
	}

	for _, port := range []string{"eth1", "mega_tap42", "bond0"} {
		want := port + " is a trunk, tunnel, or bond port of bridge test_bridge"
		if got, err := b.CreateHostTap(port, 5); err == nil || err.Error() != want || got != "" {
			t.Errorf("CreateHostTap(%v) = %q, %v, want %q", port, got, err, want)
		}
	}
	checkTags(t, m, map[string]int{"eth1": 0, "mega_tap42": 0, "bond0": 40})
	if p, _ := m.port("bond0"); len(p.ifaces) != 2 {
		t.Errorf("interfaces of the bond %v, want t0 and t1", p.ifaces)
	}
	if !b.trunks["eth1"] || !b.tunnels["mega_tap42"] || len(b.taps) != 2 {
		t.Errorf("trunks %v, tunnels %v, and taps %v, want no change", b.trunks, b.tunnels, tapNames(b))
	}
}

// Bug: after a recovery, a host tap with the name of a trunk, tunnel, or bond port
// took the port off the bridge and reported success.
func TestHostTapOnOldPort(t *testing.T) {
	const notHost = " already exists and is not a host tap"

	for _, tc := range []struct {
		port string
		host bool
		err  string // empty when the tap takes the place of the port
	}{
		{"lo", true, "port lo" + notHost},
		{"mega_tap42", true, "port mega_tap42" + notHost},
		{"bond0", true, `port bond0 already exists: get interface type failed: ovs cmd failed: ` +
			`[get Interface bond0 type] ovs-vsctl: no row "bond0" in table Interface: exit status 1`},
		{"host0", true, ""},
		{"gone0", true, ""}, // the tap of a VM, with no device after a reboot
		{"lo", false, ""},
	} {
		old, m := moveBridge(t, "t0", "t1")
		old.tapChan = testTapChan()
		_, bondErr := old.AddBond("bond0", "active-backup", "off", false, map[string]int{"t0": 5, "t1": 5}, 40)
		_, tapErr := old.CreateHostTap("host0", 7)
		if err := errors.Join(old.AddTrunk("lo"), old.AddTap("gone0", "", 5, false), old.AddTunnel(TunnelGRE, "10.0.0.1", ""), bondErr, tapErr); err != nil {
			t.Fatal(err)
		}
		before, _ := m.port(tc.port)

		// the next minimega has no record of the ports
		b := newTestBridge(ovsReaper{})
		err := b.AddTap(tc.port, "", 9, tc.host)
		after, _ := m.port(tc.port)

		if tc.err == "" {
			if err != nil || after.tag != 9 || b.taps[tc.port] == nil {
				t.Errorf("AddTap(%v, host %v) = %v with the port %+v, want a new port on VLAN 9", tc.port, tc.host, err, after)
			}
			continue
		}
		if err == nil || err.Error() != tc.err {
			t.Errorf("AddTap(%v, host %v) = %v, want %v", tc.port, tc.host, err, tc.err)
		}
		if after.tag != before.tag || after.typ != before.typ || !slices.Equal(after.ifaces, before.ifaces) || len(b.taps) != 0 {
			t.Errorf("AddTap(%v, host %v) left the port %+v and the taps %v, want %+v and none", tc.port, tc.host, after, tapNames(b), before)
		}
	}
}
