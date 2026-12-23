// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"slices"
	"strings"
	"testing"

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
