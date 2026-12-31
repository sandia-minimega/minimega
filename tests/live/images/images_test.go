// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build live

package images

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/tests/live/harness"
)

// sandwich is the namespace that the chapter scripts name.
const sandwich = "sandwich"

// runExample runs an example, with s.Path below doc/content, in namespace ns.
// A command error stops the test.
func runExample(t *testing.T, ns string, s harness.Script) string {
	t.Helper()

	docs := os.Getenv("LIVE_DOCS_DIR")
	if docs == "" {
		t.Fatal("LIVE_DOCS_DIR is empty: the examples need the base directory /tmp/minimega and KVM")
	}

	harness.InNamespace(t, ns)

	s.Path = filepath.Join(docs, s.Path)
	s.Clear = []string{ns}

	text, err := harness.RunScript(t, s)
	if err != nil {
		t.FailNow()
	}

	return text
}

// checkBuilt checks that a VM runs an image that vmbetter built from the named
// configuration, which writes its name to /etc/motd.
func checkBuilt(t *testing.T, vm, config string) {
	t.Helper()

	if motd := harness.CCOK(t, vm, "cat /etc/motd"); !strings.Contains(motd, config+" built with vmbetter") {
		t.Errorf("/etc/motd of %v is %q, want the text of %v.conf", vm, motd, config)
	}
}

// checkRouted checks that a VM reaches an address through a number of routers.
// Each router takes 1 from the TTL of 64 that Linux gives a reply.
func checkRouted(t *testing.T, vm, addr string, routers int) {
	t.Helper()

	out := harness.CCEventually(t, vm, "ping -c 2 -W 2 "+addr, 2*time.Minute)
	if want := fmt.Sprintf("ttl=%d ", 64-routers); !strings.Contains(out, want) {
		t.Errorf("the ping from %v to %v shows no %q:\n%v", vm, addr, want, out)
	}
}

// testChapter3 checks the router sandwich with the images of chapter 2, which
// the docs group replaces with the live guest.
func testChapter3(t *testing.T) {
	runExample(t, sandwich, harness.Script{
		Path: "training/miniclass/scripts/03-router-sandwich.mm",
		Want: []string{"router | RUNNING | [net_left", "vm-left | RUNNING | [net_left", "vm-right | RUNNING | [net_right"},
	})

	vms := waitClients(t, time.Minute, map[string]client{
		"router":   {ips: []string{"10.0.0.1", "10.0.1.1"}},
		"vm-left":  {ips: []string{"10.0.0."}},
		"vm-right": {ips: []string{"10.0.1."}},
	})

	checkBuilt(t, "router", "minirouter")
	checkBuilt(t, "vm-left", "miniccc")

	// "The ttl=63 is the proof"
	checkRouted(t, "vm-left", address(vms["vm-right"]), 1)
}

// testChapter17 checks the 100 containers next to the router sandwich.
func testChapter17(t *testing.T) {
	// the volume of the containers, with a file for "ls /scratch" to show
	const marker = "shared-with-the-host"
	scratch := filepath.Join(filepath.Dir(harness.MMFiles), "scratch")
	if err := os.MkdirAll(scratch, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, marker), nil, 0644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(scratch) })

	text := runExample(t, sandwich, harness.Script{Path: "training/miniclass/scripts/17-containers.mm"})

	for _, network := range []string{"net_left", "net_right"} {
		if got := strings.Count(text, " | container | RUNNING | ["+network+" ("); got != 50 {
			t.Errorf("the output shows %d containers that run on %v, want 50", got, network)
		}
	}

	connected, want := map[string]client{}, map[string]client{
		"router":   {ips: []string{"10.0.0.1", "10.0.1.1"}},
		"vm-left":  {ips: []string{"10.0.0."}},
		"vm-right": {ips: []string{"10.0.1."}},
	}
	for i := range 50 {
		want[fmt.Sprintf("left%d", i)] = client{ips: []string{"10.0.0."}}
		want[fmt.Sprintf("right%d", i)] = client{ips: []string{"10.0.1."}}
	}
	for name := range want {
		connected[name] = client{}
	}

	// The init of a container starts miniccc when dhclient ends. With 100
	// clients at once, dhclient can give up after a minute without an offer.
	vms := waitClients(t, 2*time.Minute, connected)
	var retried []string
	for _, name := range harness.Keys(vms) {
		if vms[name]["type"] == "container" && address(vms[name]) == "" {
			retried = append(retried, name)
			harness.CCEventually(t, name, "dhclient -1 veth0", 2*time.Minute)
		}
	}
	t.Logf("the script printed %d containers without an address, and %d had none when miniccc connected: %v",
		strings.Count(text, " | [] | "), len(retried), retried)
	vms = waitClients(t, time.Minute, want)

	leases := map[string]string{}
	for _, name := range harness.Keys(vms) {
		if other, ok := leases[vms[name]["ip"]]; ok {
			t.Errorf("%v and %v have the same address %v", other, name, vms[name]["ip"])
		}
		leases[vms[name]["ip"]] = name
	}

	// The script prints the responses 5 seconds after the commands. A slow
	// host can need longer, so ask again.
	harness.Eventually(t, time.Minute, 2*time.Second, func() error {
		out, err := harness.Text("cc responses all")
		if err != nil {
			return err
		}
		if !strings.Contains(out, marker) || !strings.Contains(out, harness.PingOK) {
			return fmt.Errorf("the responses of left0 do not show the file %v and a ping with all replies:\n%v", marker, out)
		}
		return nil
	})

	checkBuilt(t, "left0", "miniccc_container")

	// "the next cc exec runs in every client in the namespace"
	res, _ := harness.CCRun(t, "", "exec hostname", len(want), 2*time.Minute)
	for name, r := range res {
		if vms[name]["type"] == "container" && strings.TrimSpace(r.Stdout) != name {
			t.Errorf("the hostname of %v is %q", name, r.Stdout)
		}
	}
}

// testLab checks that the example of the CLI guide finds its disk images
// through a variable, and that each VM boots.
func testLab(t *testing.T) {
	if _, err := harness.Raw(".env IMAGES " + harness.MMFiles); err != nil {
		t.Fatal(err)
	}

	runExample(t, "images-lab", harness.Script{
		Path:      "articles/cli/lab.mm",
		Namespace: "images-lab",
		Want:      []string{"lab launched, check state with vm info"},
		After:     []string{`.env IMAGES ""`},
	})

	// nothing serves DHCP in this lab
	vms := waitClients(t, 3*time.Minute, map[string]client{"router": {}, "client0": {}, "client1": {}})

	for name, want := range map[string]struct{ disk, vlan string }{
		"router":  {"router.qc2", "[LAN WAN]"},
		"client0": {"client.qc2", "[LAN]"},
		"client1": {"client.qc2", "[LAN]"},
	} {
		if got := vms[name]["disks"]; !strings.Contains(got, filepath.Join(harness.MMFiles, want.disk)) {
			t.Errorf("the disk of %v is %q, want %v", name, got, want.disk)
		}
		if got := aliases(vms[name]["vlan"]); got != want.vlan {
			t.Errorf("%v is on %v, want %v", name, got, want.vlan)
		}
	}
}

// aliases removes the tags from the "vlan" column of a VM.
func aliases(column string) string {
	var names []string
	for _, vlan := range harness.List(column) {
		name, _, _ := strings.Cut(vlan, " (")
		names = append(names, name)
	}
	return fmt.Sprint(names)
}

// testDnsmasq checks that the host serves DHCP and DNS to five VMs.
func testDnsmasq(t *testing.T) {
	runExample(t, "images-dnsmasq", harness.Script{
		Path:      "articles/networking/dnsmasq.mm",
		Namespace: "images-dnsmasq",
		// "clear namespace" does not stop dnsmasq
		After: []string{"dnsmasq kill all"},
	})

	want := map[string]client{}
	for i := 1; i <= 5; i++ {
		want[fmt.Sprintf("client%d", i)] = client{ips: []string{"10.0.0."}}
	}
	vms := waitClients(t, 3*time.Minute, want)
	for name, vm := range vms {
		checkRange(t, name, vm, "10.0.0.2", "10.0.0.254")
	}

	servers := harness.MustTable(t, "dnsmasq")
	if len(servers) != 1 || servers[0]["address"] != "10.0.0.1" {
		t.Fatalf("dnsmasq lists %v, want one server with the address 10.0.0.1", servers)
	}
	harness.MustRun(t, "dnsmasq configure "+servers[0]["id"]+" dns 10.0.0.50 db.lan")

	// the lease makes the host the resolver of the client
	harness.CCEventually(t, "client1", "dig +short db.lan | grep -qx 10.0.0.50", time.Minute)
	harness.CCOK(t, "client1", "ping -c 1 -W 5 10.0.0.1")
}

// checkRange checks that the address of a VM is in a DHCP range.
func checkRange(t *testing.T, name string, vm harness.Row, low, high string) {
	t.Helper()

	addr, err := netip.ParseAddr(address(vm))
	if err != nil {
		t.Errorf("%v has the address %q", name, vm["ip"])
		return
	}
	if addr.Compare(netip.MustParseAddr(low)) < 0 || addr.Compare(netip.MustParseAddr(high)) > 0 {
		t.Errorf("%v has the address %v, want one from %v to %v", name, addr, low, high)
	}
}

// testVMTypes checks the eleven VMs of the VM types guide, which the example
// does not start. With 4 GB for each VM, the test starts only the server.
func testVMTypes(t *testing.T) {
	runExample(t, "images-vmtypes", harness.Script{Path: "articles/vmtypes/example1.mm", Namespace: "images-vmtypes"})

	vms := harness.VMInfo(t)
	if len(vms) != 11 {
		t.Errorf("the example launched %d VMs (%v), want 11", len(vms), harness.Keys(vms))
	}
	names := []string{"server"}
	for i := 1; i <= 10; i++ {
		names = append(names, fmt.Sprintf("client%d", i))
	}
	for _, name := range names {
		vm := vms[name]
		if vm["state"] != "BUILDING" || vm["memory"] != "4096" || vm["vlan"] != "[100]" || !strings.Contains(vm["disks"], "/server.qc2") {
			t.Errorf("%v has state %q, memory %q, VLAN %q, and disks %q, want BUILDING, 4096, [100], and server.qc2",
				name, vm["state"], vm["memory"], vm["vlan"], vm["disks"])
		}
	}

	harness.MustRun(t, "vm start server")
	harness.Eventually(t, 3*time.Minute, 2*time.Second, func() error {
		if vm := harness.VMInfo(t)["server"]; vm["state"] != "RUNNING" || vm["cc_active"] != "true" {
			return fmt.Errorf("server has state %q and cc_active %q", vm["state"], vm["cc_active"])
		}
		return nil
	})

	// the guest sees the memory that the example gives it, less what the
	// kernel keeps
	out := harness.CCOK(t, "server", "grep MemTotal /proc/meminfo")
	var kb int
	if _, err := fmt.Sscanf(out, "MemTotal: %d kB", &kb); err != nil || kb < 3800000 || kb > 4096*1024 {
		t.Errorf("the memory of server is %q (%v), want a little less than 4 GB", out, err)
	}
}

// testRouterBasic checks what the router guide says about a client that joins
// the LAN of the first router.
func testRouterBasic(t *testing.T) {
	const ns = "images-basic"
	runExample(t, ns, harness.Script{Path: "articles/router/router-basic.mm", Namespace: ns})

	for _, cmd := range []string{
		"clear vm config",
		"vm config filesystem " + filepath.Join(harness.MMFiles, "minicccfs"),
		"vm config net lan",
		"vm launch container client",
		// the MAC address of the static lease
		"vm config net lan,00:11:22:33:44:55",
		"vm launch container fileserver",
	} {
		harness.MustRun(t, cmd)
	}

	// The router serves DHCP when it has its addresses. "vm info" shows them only
	// after the router sends an ARP packet, so ask the router.
	harness.CCEventually(t, "r0", "ip -o addr show dev veth0 | grep ' 10.0.0.2/24 '", time.Minute)
	harness.CCEventually(t, "r0", "ip -o addr show dev veth1 | grep ' 192.168.1.1/24 '", time.Minute)
	harness.MustRun(t, "vm start all")

	vms := waitClients(t, 2*time.Minute, map[string]client{
		"r0":         {},
		"client":     {ips: []string{"192.168.1."}},
		"fileserver": {ips: []string{"192.168.1.10"}},
	})
	checkRange(t, "client", vms["client"], "192.168.1.100", "192.168.1.200")
	checkBuilt(t, "r0", "minirouter_container")

	harness.CCOK(t, "r0", "ip route show default | grep 'via 10.0.0.1 '")
	harness.CCOK(t, "client", "ip route show default | grep 'via 192.168.1.1 '")
	harness.CCOK(t, "client", "grep -x 'nameserver 192.168.1.1' /etc/resolv.conf")
	harness.CCOK(t, "client", "dig +short fileserver.lan | grep -x 192.168.1.10")
	harness.CCOK(t, "client", "ping -c 1 -W 5 fileserver.lan")
}

// testRouterStatic checks that clients of two LANs reach each other through the
// static routes of their routers.
func testRouterStatic(t *testing.T) {
	const ns = "images-static"
	runExample(t, ns, harness.Script{Path: "articles/router/router-static.mm", Namespace: ns})

	want := map[string]client{"r0": {}, "r1": {}}
	for i := 1; i <= 3; i++ {
		want[fmt.Sprintf("a%d", i)] = client{ips: []string{"192.168.1."}}
		want[fmt.Sprintf("b%d", i)] = client{ips: []string{"192.168.2."}}
	}
	vms := waitClients(t, 4*time.Minute, want)

	checkRouted(t, "a1", address(vms["b1"]), 2)
	checkRouted(t, "b3", address(vms["a3"]), 2)
}

// testRouterOSPF checks that OSPF gives each router of the triangle a route to
// the link that it is not on, and that a higher cost moves the path of routerA.
func testRouterOSPF(t *testing.T) {
	const ns = "images-ospf"
	runExample(t, ns, harness.Script{Path: "articles/router/router-ospf.mm", Namespace: ns})

	waitClients(t, 2*time.Minute, map[string]client{
		"routerA": {ips: []string{"10.0.0.1", "10.0.1.1"}},
		"routerB": {ips: []string{"10.0.0.2", "10.0.2.1"}},
		"routerC": {ips: []string{"10.0.1.2", "10.0.2.2"}},
	})

	path := harness.CCEventually(t, "routerA", "ip route show 10.0.2.0/24 | grep bird", 2*time.Minute)
	harness.CCEventually(t, "routerB", "ip route show 10.0.1.0/24 | grep bird", 2*time.Minute)
	harness.CCEventually(t, "routerC", "ip route show 10.0.0.0/24 | grep bird", 2*time.Minute)

	// The two paths have the same cost, so either one can be first. The guide
	// raises the cost of the link that OSPF chose.
	link, next := 1, "10.0.0.2"
	if strings.Contains(path, "via 10.0.0.2 ") {
		link, next = 0, "10.0.1.2"
	}
	t.Logf("the first path is %q, so raise the cost of link %d", strings.TrimSpace(path), link)
	harness.MustRun(t, fmt.Sprintf("router routerA route ospf 0 %d cost 20", link))
	harness.MustRun(t, "router routerA commit")
	harness.CCEventually(t, "routerA", "ip route show 10.0.2.0/24 | grep 'via "+next+" .*bird'", 2*time.Minute)

	// 10.0.2.1 is routerB: the next hop, or one behind routerC. OSPF can drop the
	// route for a moment after the change, so try again.
	hops := map[string]int{"10.0.0.2": 1, "10.0.1.2": 2}[next]
	trace := fmt.Sprintf("traceroute -n 10.0.2.1 | awk '{ print } END { exit NR != %d }'", hops+1)
	harness.CCEventually(t, "routerA", trace, time.Minute)
}

// testRouterOSPFLarge checks the addresses and VLANs that the router guide
// lists for the large network, and that every client reaches every other one.
func testRouterOSPFLarge(t *testing.T) {
	const ns = "images-ospf-large"
	runExample(t, ns, harness.Script{Path: "articles/router/router-ospf-large.mm", Namespace: ns})

	// the table of the guide
	vlans := map[string]string{
		"r0": "[A (1500), B (1501), B2 (1502), C (1503)]",
		"r1": "[D (1504), B (1501), B3 (1505), E (1506)]",
		"r2": "[E (1506), G (1507), G2 (1508), F (1509)]",
		"r3": "[C (1503), G3 (1510), G2 (1508), H (1511), I (1512)]",
		"r4": "[B3 (1505), K (1513), G (1507), G3 (1510), B2 (1502)]",
		"r5": "[I (1512), J (1514)]",
	}
	vms := waitClients(t, 4*time.Minute, map[string]client{
		"r0": {ips: []string{"10.1.0.1", "10.21.0.1", "10.22.0.1", "10.3.0.1"}},
		"r1": {ips: []string{"10.4.0.1", "10.21.0.2", "10.23.0.1", "10.5.0.1"}},
		"r2": {ips: []string{"10.5.0.2", "10.71.0.1", "10.72.0.1", "10.6.0.1"}},
		"r3": {ips: []string{"10.3.0.2", "10.73.0.1", "10.72.0.2", "10.8.0.1", "10.9.0.1"}},
		"r4": {ips: []string{"10.23.0.2", "10.11.0.1", "10.71.0.2", "10.73.0.2", "10.22.0.2"}},
		"r5": {ips: []string{"10.9.0.2", "10.10.0.1"}},
		"l1": {ips: []string{"10.1.0."}},
		"l2": {ips: []string{"10.4.0."}},
		"l3": {ips: []string{"10.11.0."}},
		"l4": {ips: []string{"10.6.0."}},
		"l5": {ips: []string{"10.8.0."}},
		"l6": {ips: []string{"10.10.0."}},
	})
	for name, want := range vlans {
		if got := vms[name]["vlan"]; got != want {
			t.Errorf("%v is on %v, want %v", name, got, want)
		}
	}

	clients := []string{"l1", "l2", "l3", "l4", "l5", "l6"}
	var pings []string
	for _, name := range clients {
		pings = append(pings, "ping -c 1 -W 2 "+address(vms[name]))
	}
	for _, name := range clients {
		harness.CCEventually(t, name, strings.Join(pings, " && "), 3*time.Minute)
	}
}
