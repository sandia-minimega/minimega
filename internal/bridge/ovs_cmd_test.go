// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// The error of a missing ovs-vsctl did not say that it is missing.
func TestCheckOVSMissing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	if err := CheckOVS(); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("CheckOVS() = %v, want %v", err, exec.ErrNotFound)
	}
}

// scriptOVS puts a shell script named ovs-vsctl first on PATH.
func scriptOVS(t *testing.T, script string) {
	t.Helper()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ovs-vsctl"), []byte("#!/bin/sh\n"+script+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

// A warning of ovs-vsctl on stderr broke the JSON on stdout.
func TestOVSExecWarning(t *testing.T) {
	lines := recordLog(t, log.WARN)

	scriptOVS(t, "exit 0")
	if err := CheckOVS(); err != nil {
		t.Fatal(err)
	}
	if got := lines("ovs-vsctl"); len(got) != 0 {
		t.Errorf("log of a command without a warning: %q", got)
	}

	scriptOVS(t, `echo 'ovsdb_idl|WARN|x' >&2; echo '{"headings":[],"data":[]}'`)
	if got, err := ListMirrors(""); err != nil || len(got) != 0 {
		t.Errorf("ListMirrors with a warning on stderr: %v, %v", got, err)
	}
	if len(lines("ovsdb_idl|WARN|x")) == 0 {
		t.Error("the warning is not in the log")
	}

	scriptOVS(t, "echo to-stderr >&2; echo to-stdout; exit 1")
	err := CheckOVS()
	if err == nil || !strings.Contains(err.Error(), "to-stdout") || !strings.Contains(err.Error(), "to-stderr") {
		t.Errorf("CheckOVS() = %v, want the text of stdout and stderr", err)
	}
}

// A link name has at most 15 characters.
func TestLongNameWarning(t *testing.T) {
	useFakeCommands(t)
	lines := recordLog(t, log.WARN)

	for _, tc := range []struct {
		name string
		want int
	}{{"mmt_15_letters_", 0}, {"mmt_16_letters__", 2}} {
		if _, err := ovsAddBridge(tc.name); err != nil {
			t.Fatal(err)
		}
		if err := ovsAddPort("br", tc.name, 0, false); err != nil {
			t.Fatal(err)
		}
		if got := lines("longer than 15"); len(got) != tc.want {
			t.Errorf("warnings for %v: %q, want %d", tc.name, got, tc.want)
		}
	}
}

func TestTrunk(t *testing.T) {
	const iface = "mmtnotrunk"
	m := useOVSModel(t, "test_bridge")
	b := newTestBridge(ovsReaper{})

	m.fail = func(cmd []string) bool { return cmd[0] == "add-port" }
	if err := b.AddTrunk(iface); err == nil || len(b.trunks) != 0 {
		t.Errorf("AddTrunk = %v with trunks %v, want an error and no trunk", err, b.trunks)
	}

	m.fail = nil
	if err := b.AddTrunk(iface); err != nil {
		t.Fatal(err)
	}
	checkTags(t, m, map[string]int{iface: 0})
	if err := b.AddTrunk(iface); err == nil {
		t.Error("a second AddTrunk did not fail")
	}

	m.fail = func(cmd []string) bool { return cmd[0] == "del-port" }
	if err := b.RemoveTrunk(iface); err == nil || !b.trunks[iface] {
		t.Errorf("RemoveTrunk = %v with trunks %v, want an error and the trunk", err, b.trunks)
	}

	m.fail = nil
	if err := b.RemoveTrunk(iface); err != nil {
		t.Fatal(err)
	}
	checkTags(t, m, map[string]int{})
	if err := b.RemoveTrunk(iface); err == nil {
		t.Error("RemoveTrunk of an unknown trunk did not fail")
	}

	// a name that is too long for a link gives only a warning
	const long = "mmtnotrunk_long_"
	if err := b.AddTrunk(long); err != nil {
		t.Fatal(err)
	}
	checkTags(t, m, map[string]int{long: 0})
}

func TestTunnel(t *testing.T) {
	m := useOVSModel(t, "test_bridge")
	b := newTestBridge(ovsReaper{})
	b.tapChan = testTapChan()

	for _, tc := range []struct {
		typ  TunnelType
		key  string
		port string
		want string
	}{
		{TunnelVXLAN, "0xffffff", "mega_tap42", "type=vxlan options:remote_ip=10.0.0.1 options:key=0xffffff"},
		{TunnelGRE, "", "mega_tap43", "type=gre options:remote_ip=10.0.0.1"},
		{TunnelGRE, "16777216", "mega_tap44", "options:key=16777216"},
	} {
		if err := b.AddTunnel(tc.typ, "10.0.0.1", tc.key); err != nil {
			t.Fatal(err)
		}
		if last := m.cmds.cmds[len(m.cmds.cmds)-1]; !strings.HasSuffix(last, tc.want) {
			t.Errorf("command %q, want it to end with %q", last, tc.want)
		}
		if !b.tunnels[tc.port] {
			t.Errorf("tunnels %v, want %v", b.tunnels, tc.port)
		}
	}

	// Bug: Open vSwitch took a VXLAN key of more than 24 bits and dropped each packet
	for _, key := range []string{"16777216", "0x1000000"} {
		if err := b.AddTunnel(TunnelVXLAN, "10.0.0.1", key); err == nil || len(b.tunnels) != 3 {
			t.Fatalf("AddTunnel with the key %v = %v with tunnels %v, want an error and no new tunnel", key, err, b.tunnels)
		}
	}

	m.fail = func(cmd []string) bool { return cmd[0] == "add-port" || cmd[0] == "del-port" }
	if err := b.AddTunnel(TunnelType(9), "10.0.0.1", ""); err == nil || len(b.tunnels) != 3 {
		t.Errorf("AddTunnel = %v with tunnels %v, want an error and no new tunnel", err, b.tunnels)
	}
	if !m.cmds.has("type=invalid") {
		t.Errorf("an unknown tunnel type is not marked as invalid: %q", m.cmds.cmds)
	}
	if err := b.RemoveTunnel("mega_tap42"); err == nil || !b.tunnels["mega_tap42"] {
		t.Errorf("RemoveTunnel = %v with tunnels %v, want an error and the tunnel", err, b.tunnels)
	}

	m.fail = nil
	if err := b.RemoveTunnel("mega_tap42"); err != nil {
		t.Fatal(err)
	}
	checkTags(t, m, map[string]int{"mega_tap43": 0, "mega_tap44": 0})
	if err := b.RemoveTunnel("mega_tap42"); err == nil {
		t.Error("RemoveTunnel of an unknown tunnel did not fail")
	}
}

func TestBridgeConfig(t *testing.T) {
	var fail bool
	cmds := failOVS(t, &fail, "ovs down")
	b := newTestBridge(&fakeReaper{})

	if err := b.Config("fail-mode"); err == nil || len(cmds.cmds) != 0 {
		t.Errorf("Config without = gives %v and runs %q", err, cmds.cmds)
	}
	if err := b.Config("other_config:x=a=b"); err != nil {
		t.Fatal(err)
	}
	if want := "set bridge test_bridge other_config:x=a=b"; !cmds.has(want) {
		t.Errorf("missing command %q in %q", want, cmds.cmds)
	}

	fail = true
	if err := b.Config("other_config:x=c"); err == nil || !strings.Contains(err.Error(), "ovs down") {
		t.Errorf("Config = %v, want the error of ovs-vsctl", err)
	}
	if got := b.config["other_config:x"]; got != "a=b" {
		t.Errorf("stored value %q, want a=b", got)
	}
}

func TestDestroyUnmanaged(t *testing.T) {
	var fail bool
	cmds := failOVS(t, &fail, "ovs down")

	if err := DestroyBridge("old_bridge"); err != nil || !cmds.has("del-br old_bridge") {
		t.Errorf("DestroyBridge = %v after %q", err, cmds.cmds)
	}
	fail = true
	if err := DestroyBridge("old_bridge"); err == nil || !strings.Contains(err.Error(), "ovs down") {
		t.Errorf("DestroyBridge = %v, want the error of ovs-vsctl", err)
	}

	if err := DestroyTap("mmtmissing"); !isNoDevice(err) {
		t.Errorf("DestroyTap of a missing link = %v, want no such device", err)
	}
}

func TestProcessWrapper(t *testing.T) {
	if _, err := processWrapper(); err == nil {
		t.Error("processWrapper without arguments did not fail")
	}
	if out, err := processWrapper("sh", "-c", "echo one; echo two >&2; exit 3"); err == nil || out != "one\ntwo\n" {
		t.Errorf("processWrapper = %q, %v, want both outputs and an error", out, err)
	}
}

// The JSON has the form of Open vSwitch 3.5: a port with no tag has an empty set.
func TestPortVLANs(t *testing.T) {
	fakeOVSDB(t, map[string]string{
		"Interface": `{"data":[[["uuid","i1"],"t1"],[["uuid","i2"],"t2"],[["uuid","i3"],"t3"],[["uuid","i4"],"t4"]],"headings":["_uuid","name"]}`,
		"Port":      `{"data":[[["uuid","i1"],101],[["uuid","i2"],["set",[]]],[["set",[["uuid","i3"],["uuid","i4"]]],303],[["uuid","new"],7]],"headings":["interfaces","tag"]}`,
	}, 0)

	got, err := PortVLANs()
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]int{"t1": 101, "t2": 0, "t3": 303, "t4": 303}; !maps.Equal(got, want) {
		t.Errorf("PortVLANs() = %v, want %v", got, want)
	}

	for _, tc := range []struct{ table, out, err string }{
		{"Interface", "x", "parse ovs-vsctl list Interface"},
		{"Port", "x", "parse ovs-vsctl list Port"},
		{"Port", `{"data":[[["uuid","i1"],"x"]],"headings":["interfaces","tag"]}`, "unexpected tag"},
	} {
		tables := map[string]string{"Interface": `{"data":[]}`, "Port": `{"data":[]}`}
		tables[tc.table] = tc.out
		fakeOVSDB(t, tables, 0)
		if _, err := PortVLANs(); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("list of %v is %q: error %v, want %q", tc.table, tc.out, err, tc.err)
		}
	}
}
