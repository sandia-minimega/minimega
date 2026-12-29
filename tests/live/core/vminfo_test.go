// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build live

package core

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/tests/live/harness"
)

// The "vm info" columns that apply to KVM VMs. Clients such as phenix select
// columns by these names.
var vmInfoColumns = []string{
	"id", "name", "state", "uptime", "type", "uuid", "cc_active", "pid",
	"vlan", "bridge", "tap", "mac", "ip", "ip6", "qos", "qinq", "bond",
	"memory", "vcpus", "disks", "snapshot", "initrd", "kernel", "cdrom", "save",
	"append", "serial-ports", "virtio-ports", "vnc_port", "usb-use-xhci", "vga",
	"sound", "tags",
}

// The columns of "vm info summary", in order.
var vmInfoSummaryColumns = []string{"id", "name", "state", "type", "uuid", "cc_active", "vlan"}

var (
	uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	macRe  = regexp.MustCompile(`^([0-9a-f]{2}:){5}[0-9a-f]{2}$`)
)

// header returns the column names of the first response to cmd.
func header(t *testing.T, cmd string) []string {
	t.Helper()
	resps := harness.MustRun(t, cmd)
	if len(resps) == 0 {
		t.Fatalf("%v: no response", cmd)
	}
	return resps[0].Header
}

// testVMInfoColumns checks the columns of "vm info" and the values that are
// the same kind of thing for every VM: IDs, UUIDs, PIDs, uptime, and one
// value per NIC in the network columns.
func testVMInfoColumns(t *testing.T) {
	have := map[string]bool{}
	for _, h := range header(t, "vm info") {
		have[h] = true
	}
	for _, col := range vmInfoColumns {
		if !have[col] {
			t.Errorf("vm info has no %v column", col)
		}
	}

	first := harness.VMInfo(t)

	// each of these is unique in the namespace
	seen := map[string]map[string]string{"id": {}, "uuid": {}, "pid": {}, "vnc_port": {}, "tap": {}, "mac": {}}
	unique := func(col, value, vm string) {
		t.Helper()
		if other, dup := seen[col][value]; dup {
			t.Errorf("%v and %v share %v %v", vm, other, col, value)
		}
		seen[col][value] = vm
	}

	for _, s := range topology {
		r := first[s.Name]

		for _, col := range []string{"id", "pid", "vnc_port"} {
			if n, err := strconv.Atoi(r[col]); err != nil || n < 0 || (col != "id" && n == 0) {
				t.Errorf("%v %v = %q, want a number", s.Name, col, r[col])
			}
			unique(col, r[col], s.Name)
		}
		if !uuidRe.MatchString(r["uuid"]) {
			t.Errorf("%v uuid = %q", s.Name, r["uuid"])
		}
		unique("uuid", r["uuid"], s.Name)
		if r["cc_active"] != "true" && r["cc_active"] != "false" {
			t.Errorf("%v cc_active = %q, want true or false", s.Name, r["cc_active"])
		}

		// one value for each NIC, in NIC order
		nics := len(s.VLANs)
		for _, col := range []string{"vlan", "bridge", "tap", "mac", "ip", "ip6"} {
			if !strings.HasPrefix(r[col], "[") || !strings.HasSuffix(r[col], "]") || strings.Count(r[col], ",") != nics-1 {
				t.Errorf("%v %v = %q, want a list of %d", s.Name, col, r[col], nics)
			}
		}
		for _, tap := range harness.List(r["tap"]) {
			unique("tap", tap, s.Name)
		}
		for _, mac := range harness.List(r["mac"]) {
			if !macRe.MatchString(mac) {
				t.Errorf("%v mac = %q", s.Name, mac)
			}
			unique("mac", mac, s.Name)
		}

		// nothing in topology.mm sets these
		for _, col := range []string{"qos", "qinq", "bond"} {
			if r[col] != "[]" {
				t.Errorf("%v %v = %q, want an empty list", s.Name, col, r[col])
			}
		}

		// columns of other VM types
		for _, col := range []string{"filesystem", "android_avd"} {
			if v, ok := r[col]; ok && v != "N/A" {
				t.Errorf("%v %v = %q, want N/A for a KVM VM", s.Name, col, v)
			}
		}
	}

	// uptime counts up
	time.Sleep(time.Second)
	second := harness.VMInfo(t)
	for _, s := range topology {
		a, err1 := time.ParseDuration(first[s.Name]["uptime"])
		b, err2 := time.ParseDuration(second[s.Name]["uptime"])
		if err1 != nil || err2 != nil || a <= 0 || b <= a {
			t.Errorf("%v uptime = %q then %q, want durations that increase", s.Name, first[s.Name]["uptime"], second[s.Name]["uptime"])
		}
	}

	// the summary is a subset of the same values
	if got := header(t, "vm info summary"); strings.Join(got, ",") != strings.Join(vmInfoSummaryColumns, ",") {
		t.Errorf("vm info summary columns = %v, want %v", got, vmInfoSummaryColumns)
	}
	full := harness.VMInfo(t)
	for _, r := range harness.MustTable(t, "vm info summary") {
		for _, col := range vmInfoSummaryColumns {
			// a client can connect between the two commands
			if col == "cc_active" {
				continue
			}
			if r[col] != full[r["name"]][col] {
				t.Errorf("%v: vm info summary %v = %q, vm info %v = %q", r["name"], col, r[col], col, full[r["name"]][col])
			}
		}
	}

	// InContainer skips when there is no container, so keep these checks apart
	t.Run("Host", func(t *testing.T) {
		out, err := harness.InContainer(t, "ovs-vsctl", "list-ports", "mega_bridge")
		if err != nil {
			t.Fatalf("ovs-vsctl: %v: %s", err, out)
		}
		ports := map[string]bool{}
		for _, p := range strings.Fields(out) {
			ports[p] = true
		}

		for _, s := range topology {
			r := first[s.Name]
			for _, tap := range harness.List(r["tap"]) {
				if !ports[tap] {
					t.Errorf("%v tap %v is not a port of mega_bridge", s.Name, tap)
				}
			}

			// the pid is the QEMU process of this VM
			cmdline, err := harness.InContainer(t, "cat", "/proc/"+r["pid"]+"/cmdline")
			if err != nil || !strings.Contains(cmdline, "qemu") || !strings.Contains(cmdline, r["uuid"]) {
				t.Errorf("%v pid %v is not the QEMU process with uuid %v: %v", s.Name, r["pid"], r["uuid"], err)
			}
		}
	})
}

// testVMInfoFilters checks .columns and .filter on "vm info", the way that
// scripts and phenix select VMs.
func testVMInfoFilters(t *testing.T) {
	vmInfo := " namespace " + harness.Namespace + " vm info"
	names := func(cmd string) []string {
		t.Helper()
		var out []string
		for _, r := range toRowsMust(t, cmd+vmInfo) {
			out = append(out, r["name"])
		}
		return out
	}

	var all, routers, lanB, lanE []string
	for _, s := range topology {
		all = append(all, s.Name)
		if s.Router {
			routers = append(routers, s.Name)
		}
		if s.Tags["lan"] == "b" {
			lanB = append(lanB, s.Name)
		}
		for _, v := range s.VLANs {
			if v == "lan-e" {
				lanE = append(lanE, s.Name)
			}
		}
	}

	cases := []struct {
		filters string
		want    []string
	}{
		{".filter name=host-c3", []string{"host-c3"}},
		// filters ignore letter case
		{".filter state=running", all},
		{".filter state!=running", nil},
		{".filter vcpus=2", []string{"host-b3"}},
		{".filter name!~host-", routers},
		// a list or an object matches on a substring
		{".filter tags~router", routers},
		{".filter vlan=lan-e", lanE},
		{".filter memory=352 .filter vlan~lan-b", lanB},
		{".columns name .filter vcpus=2", []string{"host-b3"}},
	}
	for _, c := range cases {
		if got := names(c.filters); !sameNames(got, c.want) {
			t.Errorf("%v vm info = %v, want %v", c.filters, got, c.want)
		}
	}

	resps, err := harness.Raw(".columns name,state" + vmInfo)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range resps {
		if strings.Join(r.Header, ",") != "name,state" {
			t.Errorf(".columns name,state header = %v", r.Header)
		}
		if len(r.Tabular) != len(topology) {
			t.Errorf(".columns name,state gave %d rows, want %d", len(r.Tabular), len(topology))
		}
		for _, row := range r.Tabular {
			if len(row) != 2 || row[1] != "RUNNING" {
				t.Errorf(".columns name,state row = %v, want a name and RUNNING", row)
			}
		}
	}

	for _, cmd := range []string{".columns nosuch", ".filter nosuch=1"} {
		if _, err := harness.Raw(cmd + vmInfo); err == nil {
			t.Errorf("%v vm info: want an error for a column that does not exist", cmd)
		}
	}
}
