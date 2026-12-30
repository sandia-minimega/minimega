// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/pcapfile"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"

	"github.com/gopacket/gopacket/layers"
	"github.com/gopacket/gopacket/pcap"
	"github.com/gopacket/gopacket/pcapgo"
	"github.com/vishvananda/netlink"
)

// TestOVSCapture runs captures on a real Open vSwitch bridge. It needs root
// and a running Open vSwitch, so it runs only with MM_TEST_PRIVILEGED=1. The
// Test workflow runs it.
func TestOVSCapture(t *testing.T) {
	testenv.RequirePrivileged(t, "ovs-vsctl")

	bs := NewBridges("mmtest_br", "mmtest_tap%v", "mmtest_bond%v")
	t.Cleanup(func() { bs.Destroy() })

	br, err := bs.Get("mmtest_br")
	if err != nil {
		t.Fatal(err)
	}

	tap1, err := br.CreateHostTap("", 101)
	if err != nil {
		t.Fatal(err)
	}
	tap2, err := br.CreateHostTap("", 101)
	if err != nil {
		t.Fatal(err)
	}
	br.SetTapOwner(tap1, "exp", "")
	br.SetTapOwner(tap2, "other", "")

	// send frames from the host out of tap; the bridge receives them on tap
	send := func(tap string, n int, v byte) {
		h, err := pcap.OpenLive(tap, 1600, false, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()

		f := make([]byte, 60)
		copy(f, layers.EthernetBroadcast)
		copy(f[6:], net.HardwareAddr{2, 0, 0, 0, 0, v})
		f[12], f[13] = 0x88, 0xb5 // local experimental ethertype
		for i := 0; i < n; i++ {
			if err := h.WritePacketData(f); err != nil {
				t.Fatal(err)
			}
		}
	}

	count := func(path string) (n int, tagged int) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		r, err := pcapgo.NewReader(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		for {
			d, _, err := r.ReadPacketData()
			if errors.Is(err, io.EOF) {
				return
			} else if err != nil {
				t.Fatal(err)
			}
			if d[6] == 2 && d[7] == 0 {
				n++
				if d[12] == 0x81 && d[13] == 0x00 {
					tagged++
				}
			}
		}
	}

	dir := t.TempDir()

	// edge capture of namespace exp: frames from tap1 only, tagged with VLAN 101
	edge := filepath.Join(dir, "edge.pcap")
	id, err := br.Capture(edge, CaptureConfig{Namespace: "exp", Ports: PortsEdge, VLANs: []int{101}})
	if err != nil {
		t.Fatal(err)
	}

	mirrors, err := ListMirrors("mmtest_br")
	if err != nil {
		t.Fatal(err)
	}
	if len(mirrors) != 1 || mirrors[0].Kind != MirrorKindBridge || mirrors[0].Namespace != "exp" {
		t.Errorf("mirrors %+v", mirrors)
	}

	time.Sleep(500 * time.Millisecond)
	send(tap1, 10, 1)
	send(tap2, 5, 2)
	time.Sleep(500 * time.Millisecond)

	// Open vSwitch updates mirror statistics every 5 s by default
	var applied bool
	for deadline := time.Now().Add(12 * time.Second); !applied && time.Now().Before(deadline); {
		time.Sleep(500 * time.Millisecond)
		applied, err = br.MirrorApplied(id)
		if err != nil {
			t.Fatal(err)
		}
	}
	if !applied {
		t.Error("Open vSwitch did not apply the edge mirror")
	}

	if err := br.StopCapture(id); err != nil {
		t.Fatal(err)
	}

	if n, tagged := count(edge); n != 10 || tagged != 10 {
		t.Errorf("edge capture has %d frames (%d tagged), want 10", n, tagged)
	}

	// an all-ports capture sees both taps and leaves no tap or mirror
	all := filepath.Join(dir, "all.pcapng")
	id, err = br.Capture(all, CaptureConfig{Format: "pcapng"})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	send(tap1, 3, 1)
	send(tap2, 4, 2)
	time.Sleep(500 * time.Millisecond)
	if err := br.StopCapture(id); err != nil {
		t.Fatal(err)
	}

	out, err := ovsCmdWrapper([]string{"list-ports", "mmtest_br"})
	if err != nil {
		t.Fatal(err)
	}
	if ports := strings.Fields(out); len(ports) != 2 {
		t.Errorf("ports after stop: %v, want only the two host taps", ports)
	}
	if mirrors, _ := ListMirrors("mmtest_br"); len(mirrors) != 0 {
		t.Errorf("mirrors after stop: %+v", mirrors)
	}

	f, err := os.Open(all)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r, err := pcapgo.NewNgReader(f, pcapgo.DefaultNgReaderOptions)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	for {
		d, _, err := r.ReadPacketData()
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if d[6] == 2 && d[7] == 0 {
			n++
		}
	}
	if n != 7 {
		t.Errorf("all-ports capture has %d frames, want 7", n)
	}

	// an edge stream writes to any pcapfile.Writer and tags its mirror
	var buf bytes.Buffer
	w, err := pcapfile.NewClassic(&buf, 1600)
	if err != nil {
		t.Fatal(err)
	}
	sel := EdgeSelector{Namespace: "exp"}
	id, err = br.StartEdgeStream(sel, CaptureConfig{SnapLen: 1600}, w, MirrorTags{Namespace: "exp", Kind: MirrorKindNamespace, Capture: "exp/head/1"})
	if err != nil {
		t.Fatal(err)
	}
	if mirrors, _ := ListMirrors("mmtest_br"); len(mirrors) != 1 || mirrors[0].Kind != MirrorKindNamespace {
		t.Errorf("stream mirrors %+v", mirrors)
	}
	time.Sleep(500 * time.Millisecond)
	send(tap1, 6, 1)
	send(tap2, 2, 2)
	time.Sleep(500 * time.Millisecond)
	if err := br.StopCapture(id); err != nil {
		t.Fatal(err)
	}
	r2, err := pcapgo.NewReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	n = 0
	for {
		d, _, err := r2.ReadPacketData()
		if err != nil {
			break
		}
		if d[6] == 2 && d[7] == 0 {
			n++
		}
	}
	if n != 6 {
		t.Errorf("edge stream has %d frames, want 6", n)
	}

	if _, err := br.StartEdgeStream(EdgeSelector{Namespace: "none"}, CaptureConfig{}, w, MirrorTags{}); !errors.Is(err, ErrNoEdgePorts) {
		t.Errorf("stream without edge ports: %v", err)
	}

	// a mirror and port of a dead minimega are removed
	self, err := selfOwner()
	if err != nil {
		t.Fatal(err)
	}
	dead := []string{"set", "Port", tap2,
		"external_ids:minimega-boot-id=" + self.boot,
		"external_ids:minimega-pid-ns=" + self.pidNS,
		"external_ids:minimega-pid=999999999",
		"external_ids:minimega-start-time=1",
	}
	if _, err := ovsCmdWrapper(dead); err != nil {
		t.Fatal(err)
	}
	if err := CleanStaleMirrors(); err != nil {
		t.Fatal(err)
	}
	out, _ = ovsCmdWrapper([]string{"list-ports", "mmtest_br"})
	if strings.Contains(out, tap2) {
		t.Errorf("stale port %v not removed: %v", tap2, out)
	}
}

// newOVSBridge returns a Bridges with the real bridge name, and destroys the
// bridge after the test. The names of its taps start with name.
func newOVSBridge(t *testing.T, name string) (*Bridges, *Bridge) {
	t.Helper()

	bs := NewBridges(name, name+"_t%v", name+"_b%v")
	t.Cleanup(func() {
		if err := bs.Destroy(); err != nil {
			t.Errorf("destroy %v: %v", name, err)
		}
	})

	br, err := bs.Get("")
	if err != nil {
		t.Fatal(err)
	}

	return bs, br
}

// ovsGet runs ovs-vsctl and returns its output without spaces at the ends.
func ovsGet(t *testing.T, args ...string) string {
	t.Helper()

	out, err := ovsExec(args)
	if err != nil {
		t.Fatalf("ovs-vsctl %v: %v: %v", args, err, out)
	}

	return strings.TrimSpace(out)
}

// wantColumns fails the test unless each "table row column" has its value.
func wantColumns(t *testing.T, want map[string]string) {
	t.Helper()

	for key, v := range want {
		if got := ovsGet(t, append([]string{"get"}, strings.Fields(key)...)...); got != v {
			t.Errorf("%v = %v, want %v", key, got, v)
		}
	}
}

// wantPorts fails the test unless bridge has exactly the ports.
func wantPorts(t *testing.T, bridge string, ports ...string) {
	t.Helper()

	got := strings.Fields(ovsGet(t, "list-ports", bridge))
	slices.Sort(got)
	slices.Sort(ports)
	if !slices.Equal(got, ports) {
		t.Errorf("ports of %v: %v, want %v", bridge, got, ports)
	}
}

// addLink makes a device for a trunk and deletes it after the test.
func addLink(t *testing.T, name string) {
	t.Helper()

	cleanupLinks(t, name)
	if err := createTap(name); err != nil {
		t.Fatal(err)
	}
}

func TestOVSBridgeAdopt(t *testing.T) {
	testenv.RequirePrivileged(t, "ovs-vsctl", "ovs-ofctl")

	const name = "mmtad"
	first, br := newOVSBridge(t, name)
	if info := first.Info(); len(info) != 1 || info[0].PreExist {
		t.Errorf("info of the new bridge: %+v", info)
	}
	keep, err := br.CreateHostTap("mmtad_keep", 5)
	if err != nil {
		t.Fatal(err)
	}

	addLink(t, "mmtad_trunk")
	second := NewBridges(name, "mmtad_u%v", "mmtad_c%v")
	t.Cleanup(func() { second.Destroy() })
	adopted, err := second.GetExisting(name)
	if err != nil {
		t.Fatal(err)
	}
	if info := second.Info(); len(info) != 1 || !info[0].PreExist {
		t.Errorf("info of the adopted bridge: %+v", info)
	}

	vm, err := adopted.CreateTap("", "00:11:22:33:44:55", 7)
	if err != nil {
		t.Fatal(err)
	}
	mirror, err := adopted.CreateHostTap("", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{
		adopted.AddTrunk("mmtad_trunk"),
		adopted.AddTunnel(TunnelVXLAN, "192.0.2.1", "7"),
		adopted.CreateMirror("", mirror, "exp"),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := len(strings.Fields(ovsGet(t, "list-ports", name))); got != 5 {
		t.Errorf("%d ports, want 5", got)
	}

	if err := second.Destroy(); err != nil {
		t.Fatal(err)
	}
	wantPorts(t, name, keep)
	wantColumns(t, map[string]string{"Bridge mmtad mirrors": "[]"})
	if linkExists(t, vm) {
		t.Errorf("%v exists after Destroy", vm)
	}

	if err := first.Destroy(); err != nil {
		t.Fatal(err)
	}
	if exists, err := ovsBridgeExists(name); exists || err != nil {
		t.Errorf("the bridge exists after Destroy by the process that made it: %v, %v", exists, err)
	}
	if _, err := first.GetExisting(name); !errors.Is(err, ErrNotExist) {
		t.Errorf("GetExisting = %v, want the error %q", err, ErrNotExist)
	}
}

// Bug: after a recovery, a host tap with the name of a trunk or tunnel port took the
// port off the bridge and reported success.
func TestOVSHostTapOnOldPort(t *testing.T) {
	testenv.RequirePrivileged(t, "ovs-vsctl", "ovs-ofctl")

	const name, trunk = "mmtop", "mmtop_trunk"
	first, br := newOVSBridge(t, name)
	addLink(t, trunk)
	if err := br.AddTrunk(trunk); err != nil {
		t.Fatal(err)
	}
	if err := br.AddTunnel(TunnelVXLAN, "192.0.2.1", "7"); err != nil {
		t.Fatal(err)
	}
	tunnel := first.Info()[0].Tunnels[0]
	host, err := br.CreateHostTap("mmtop_host", 5)
	if err != nil {
		t.Fatal(err)
	}

	// the next minimega has no record of the ports
	second := NewBridges(name, "mmtop_u%v", "mmtop_c%v")
	t.Cleanup(func() { second.Destroy() })
	adopted, err := second.GetExisting(name)
	if err != nil {
		t.Fatal(err)
	}
	for _, port := range []string{trunk, tunnel} {
		uuid := ovsGet(t, "get", "Port", port, "_uuid")
		want := "port " + port + " already exists and is not a host tap"
		if got, err := adopted.CreateHostTap(port, 6); err == nil || err.Error() != want {
			t.Errorf("CreateHostTap(%v) = %q, %v, want %q", port, got, err, want)
		}
		wantColumns(t, map[string]string{"Port " + port + " _uuid": uuid})
	}

	if _, err := adopted.CreateHostTap(host, 6); err != nil {
		t.Errorf("CreateHostTap with the name of an old host tap = %v, want nil", err)
	}
	wantColumns(t, map[string]string{"Port " + host + " tag": "6", "Interface " + host + " type": "internal"})
	wantPorts(t, name, trunk, tunnel, host)
}

func TestOVSPorts(t *testing.T) {
	testenv.RequirePrivileged(t, "ovs-vsctl", "ovs-ofctl")

	bs, br := newOVSBridge(t, "mmtpo")

	vm, err := br.CreateTap("", "00:11:22:33:44:55", 7)
	if err != nil {
		t.Fatal(err)
	}
	cleanupLinks(t, vm)
	wantColumns(t, map[string]string{"Port " + vm + " tag": "7"})
	link, err := netlink.LinkByName(vm)
	if err != nil {
		t.Fatal(err)
	}
	if link.Attrs().Flags&net.FlagUp == 0 {
		t.Errorf("%v is not up", vm)
	}
	if got, err := br.CreateTap(vm, "", 7); err == nil {
		t.Errorf("a second CreateTap = %v, want an error", got)
	}

	host, err := br.CreateHostTap("", 0)
	if err != nil {
		t.Fatal(err)
	}
	wantColumns(t, map[string]string{"Port " + host + " tag": "[]", "Interface " + host + " type": "internal"})

	if err := br.SetTapQinQ(vm, 9); err != nil {
		t.Fatal(err)
	}
	wantColumns(t, map[string]string{"Port " + vm + " vlan_mode": "dot1q-tunnel", "Port " + vm + " tag": "9"})

	if err := br.RemoveTap(vm); err != nil {
		t.Fatal(err)
	}
	wantPorts(t, br.Name, host)
	if !linkExists(t, vm) {
		t.Fatal("RemoveTap deleted the device")
	}

	if err := br.AddTap(vm, "", 8, false); err != nil {
		t.Fatal(err)
	}
	wantColumns(t, map[string]string{"Port " + vm + " tag": "8"})

	if err := br.DestroyTap(vm); err != nil {
		t.Fatal(err)
	}
	if err := bs.ReapTaps(); err != nil {
		t.Fatal(err)
	}
	wantPorts(t, br.Name, host)
	if linkExists(t, vm) {
		t.Errorf("%v exists after the reap", vm)
	}

	const trunk = "mmtpo_trunk"
	addLink(t, trunk)
	if err := br.AddTrunk(trunk); err != nil {
		t.Fatal(err)
	}
	if err := br.AddTunnel(TunnelVXLAN, "192.0.2.1", "7"); err != nil {
		t.Fatal(err)
	}
	vxlan := bs.Info()[0].Tunnels[0]
	wantColumns(t, map[string]string{
		"Port " + trunk + " tag":                    "[]",
		"Interface " + vxlan + " type":              "vxlan",
		"Interface " + vxlan + " options:remote_ip": `"192.0.2.1"`,
		"Interface " + vxlan + " options:key":       `"7"`,
	})
	if err := br.RemoveTunnel(vxlan); err != nil {
		t.Fatal(err)
	}
	if err := br.AddTunnel(TunnelGRE, "192.0.2.2", ""); err != nil {
		t.Fatal(err)
	}
	gre := bs.Info()[0].Tunnels[0]
	wantColumns(t, map[string]string{"Interface " + gre + " type": "gre", "Interface " + gre + " options": `{remote_ip="192.0.2.2"}`})
	wantPorts(t, br.Name, host, trunk, gre)
	if err := br.RemoveTrunk(trunk); err != nil {
		t.Fatal(err)
	}
	wantPorts(t, br.Name, host, gre)
	if !linkExists(t, trunk) {
		t.Error("RemoveTrunk deleted the device")
	}

	if err := br.Config("other_config:mm-test=1"); err != nil {
		t.Fatal(err)
	}
	wantColumns(t, map[string]string{"Bridge mmtpo other_config:mm-test": `"1"`})
}

func TestOVSBonds(t *testing.T) {
	testenv.RequirePrivileged(t, "ovs-vsctl", "ovs-ofctl")

	_, br := newOVSBridge(t, "mmtbo")

	vlans := map[string]int{}
	var taps []string
	for i := range 3 {
		tap, err := br.CreateTap("", "", 10+i)
		if err != nil {
			t.Fatal(err)
		}
		cleanupLinks(t, tap)
		taps = append(taps, tap)
		vlans[tap] = 10 + i
	}
	// checkTaps checks that the taps are ports with their own VLANs again
	checkTaps := func() {
		t.Helper()
		wantPorts(t, br.Name, taps...)
		for tap, vlan := range vlans {
			wantColumns(t, map[string]string{"Port " + tap + " tag": strconv.Itoa(vlan)})
		}
	}

	for _, tc := range []struct {
		mode, lacp string
		fallback   bool
		config     string
	}{
		{"active-backup", "off", false, "{}"},
		{"balance-slb", "off", false, "{}"},
		{"balance-tcp", "active", true, `{lacp-fallback-ab="true"}`},
	} {
		bond, err := br.AddBond("", tc.mode, tc.lacp, tc.fallback, maps.Clone(vlans), 40)
		if err != nil {
			t.Fatalf("%v: %v", tc.mode, err)
		}
		wantPorts(t, br.Name, bond)
		wantColumns(t, map[string]string{
			"Port " + bond + " bond_mode":    tc.mode,
			"Port " + bond + " lacp":         tc.lacp,
			"Port " + bond + " other_config": tc.config,
			"Port " + bond + " tag":          "40",
		})
		ifaces := strings.Fields(ovsGet(t, "list-ifaces", br.Name))
		slices.Sort(ifaces)
		if !slices.Equal(ifaces, taps) {
			t.Errorf("%v: members %v, want %v", tc.mode, ifaces, taps)
		}

		// one tap leaves, and the bond keeps the others
		if err := br.RemoveTap(taps[0]); err != nil {
			t.Fatal(err)
		}
		if got := strings.Fields(ovsGet(t, "list-ifaces", br.Name)); len(got) != 2 || slices.Contains(got, taps[0]) {
			t.Errorf("%v: members %v after RemoveTap of %v", tc.mode, got, taps[0])
		}
		if err := br.AddTap(taps[0], "", vlans[taps[0]], false); err != nil {
			t.Fatal(err)
		}

		if err := br.DeleteBond(bond); err != nil {
			t.Fatal(err)
		}
		checkTaps()
	}

	// a bond of one tap
	for _, tc := range []struct {
		mode, lacp string
		fallback   bool
		config     string
	}{
		{"active-backup", "active", true, `{lacp-fallback-ab="true"}`},
		{"balance-slb", "off", false, "{}"},
	} {
		one := map[string]int{taps[0]: vlans[taps[0]]}
		if _, err := br.AddBond("mmtbo_one", tc.mode, tc.lacp, tc.fallback, one, 40); err != nil {
			t.Fatalf("bond of one tap: %v", err)
		}
		if err := br.SetTapQinQ("mmtbo_one", 40); err != nil {
			t.Fatal(err)
		}
		wantPorts(t, br.Name, "mmtbo_one", taps[1], taps[2])
		wantColumns(t, map[string]string{
			"Port mmtbo_one bond_mode":        tc.mode,
			"Port mmtbo_one lacp":             tc.lacp,
			"Port mmtbo_one other_config":     tc.config,
			"Port mmtbo_one tag":              "40",
			"Port mmtbo_one vlan_mode":        "dot1q-tunnel",
			"Port mmtbo_one interfaces":       "[" + ovsGet(t, "get", "Interface", taps[0], "_uuid") + "]",
			"Interface " + taps[0] + " error": "[]",
		})
		if err := br.DeleteBond("mmtbo_one"); err != nil {
			t.Fatal(err)
		}
		checkTaps()
	}

	// Open vSwitch does not remove the port of the bridge itself
	bad := maps.Clone(vlans)
	bad[br.Name] = 5
	if _, err := br.AddBond("", "active-backup", "off", false, bad, 40); err == nil {
		t.Error("AddBond with the port of the bridge did not fail")
	}
	checkTaps()

	// the port of the bond is gone
	bond, err := br.AddBond("", "active-backup", "off", false, maps.Clone(vlans), 40)
	if err != nil {
		t.Fatal(err)
	}
	ovsGet(t, "del-port", br.Name, bond)
	for _, tap := range taps {
		if err := br.RemoveTap(tap); err != nil {
			t.Error(err)
		}
	}
	wantPorts(t, br.Name)
}

// Bug: Open vSwitch refused a bond whose generated name a bond of a second bridge
// had, as after a restart of minimega.
func TestOVSBondNameInUse(t *testing.T) {
	testenv.RequirePrivileged(t, "ovs-vsctl", "ovs-ofctl")

	bs, br := newOVSBridge(t, "mmtbn")
	other, err := bs.Get("mmtbn2")
	if err != nil {
		t.Fatal(err)
	}
	addTaps := func(b *Bridge) map[string]int {
		t.Helper()
		vlans := map[string]int{}
		for range 2 {
			tap, err := b.CreateTap("", "", 10)
			if err != nil {
				t.Fatal(err)
			}
			cleanupLinks(t, tap)
			vlans[tap] = 10
		}
		return vlans
	}

	if _, err := other.AddBond("mmtbn_b0", "active-backup", "off", false, addTaps(other), 10); err != nil {
		t.Fatal(err)
	}
	vlans := addTaps(br)
	if _, err := br.AddBond("mmtbn_b0", "active-backup", "off", false, maps.Clone(vlans), 10); err == nil {
		t.Error("a bond with the name of a bond on a second bridge did not fail")
	}
	if got, err := br.AddBond("", "active-backup", "off", false, vlans, 10); err != nil || got != "mmtbn_b1" {
		t.Errorf("AddBond = %q, %v, want mmtbn_b1", got, err)
	}
	wantPorts(t, br.Name, "mmtbn_b1")
	wantPorts(t, other.Name, "mmtbn_b0")
}

func TestOVSTapMirror(t *testing.T) {
	testenv.RequirePrivileged(t, "ovs-vsctl", "ovs-ofctl")

	const name = "mmtmi"
	_, br := newOVSBridge(t, name)

	var taps []string
	for range 3 {
		tap, err := br.CreateHostTap("", 5)
		if err != nil {
			t.Fatal(err)
		}
		taps = append(taps, tap)
	}
	src, one, all := taps[0], taps[1], taps[2]

	if err := br.CreateMirror(src, one, "exp"); err != nil {
		t.Fatal(err)
	}
	if err := br.CreateMirror("", all, "exp"); err != nil {
		t.Fatal(err)
	}

	info := func(dst string) MirrorInfo {
		return MirrorInfo{Bridge: name, Mirror: "mirror-" + dst, Output: dst, Namespace: "exp", Kind: MirrorKindTap}
	}
	check := func(want ...MirrorInfo) {
		t.Helper()
		if got, err := ListMirrors(name); err != nil || !slices.Equal(got, want) {
			t.Errorf("ListMirrors = %+v, %v, want %+v", got, err, want)
		}
	}
	check(info(one), info(all))
	uuid := ovsGet(t, "get", "Port", src, "_uuid")
	wantColumns(t, map[string]string{
		"Mirror mirror-" + one + " select_all":      "false",
		"Mirror mirror-" + one + " select_src_port": "[" + uuid + "]",
		"Mirror mirror-" + one + " select_dst_port": "[" + uuid + "]",
		"Mirror mirror-" + all + " select_all":      "true",
	})

	if err := br.DestroyTap(one); err != nil {
		t.Fatal(err)
	}
	check(info(all))
	if err := br.DestroyMirror(all); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestOVSNetflow(t *testing.T) {
	testenv.RequirePrivileged(t, "ovs-vsctl", "ovs-ofctl")

	_, br := newOVSBridge(t, "mmtnf")

	nf, err := br.NewNetflow(10)
	if err != nil {
		t.Fatal(err)
	}
	wantColumns(t, map[string]string{
		"NetFlow mmtnf targets":        fmt.Sprintf(`["127.0.0.1:%d"]`, nf.GetPort()),
		"NetFlow mmtnf active_timeout": "10",
	})

	if err := br.SetNetflowTimeout(20); err != nil {
		t.Fatal(err)
	}
	wantColumns(t, map[string]string{"NetFlow mmtnf active_timeout": "20"})

	if err := br.DestroyNetflow(); err != nil {
		t.Fatal(err)
	}
	wantColumns(t, map[string]string{"Bridge mmtnf netflow": "[]"})
}

func TestOVSContainerTap(t *testing.T) {
	testenv.RequirePrivileged(t, "ip", "ovs-vsctl", "ovs-ofctl")

	const (
		ns  = "mmtctns"
		mac = "02:00:00:00:00:07"
	)
	ip := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("ip", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("ip %v: %v: %s", args, err, out)
		}
		return string(out)
	}

	ip("netns", "add", ns)
	t.Cleanup(func() {
		if out, err := exec.Command("ip", "netns", "delete", ns).CombinedOutput(); err != nil {
			t.Errorf("ip netns delete: %v: %s", err, out)
		}
	})

	bs, br := newOVSBridge(t, "mmtct")
	tap, err := br.CreateContainerTap("", ns, mac, 5, 0)
	if err != nil {
		t.Fatal(err)
	}
	cleanupLinks(t, tap)

	wantColumns(t, map[string]string{"Port " + tap + " tag": "5"})
	if got := ip("netns", "exec", ns, "ip", "link", "show", "dev", "veth0"); !strings.Contains(got, mac) {
		t.Errorf("veth0 does not have the MAC %v: %s", mac, got)
	}

	other := newTestBridge(ovsReaper{})
	if got, err := other.CreateContainerTap(tap, ns, mac, 6, 1); err == nil || got != "" {
		t.Errorf("a second tap %v = %q, %v, want an error", tap, got, err)
	}
	if !linkExists(t, tap) {
		t.Error("the failed create deleted the device of the first tap")
	}
	wantColumns(t, map[string]string{"Port " + tap + " tag": "5"})

	const bad = "mmtct_bad"
	cleanupLinks(t, bad)
	if got, err := br.CreateContainerTap(bad, ns, "bad MAC", 5, 1); err == nil || got != "" {
		t.Errorf("CreateContainerTap with a bad MAC = %q, %v, want an error", got, err)
	}
	if linkExists(t, bad) {
		t.Errorf("%v exists after the failed create", bad)
	}

	if err := br.DestroyTap(tap); err != nil {
		t.Fatal(err)
	}
	if err := bs.ReapTaps(); err != nil {
		t.Fatal(err)
	}
	wantPorts(t, "mmtct")
	if linkExists(t, tap) {
		t.Errorf("%v exists after the reap", tap)
	}
}

func TestOVSPortVLANs(t *testing.T) {
	testenv.RequirePrivileged(t, "ovs-vsctl", "ovs-ofctl")

	_, br := newOVSBridge(t, "mmtpv")

	want := map[string]int{}
	var taps []string
	for _, vlan := range []int{101, 0, 202, 303, 303} {
		tap, err := br.CreateTap("", "", vlan)
		if err != nil {
			t.Fatal(err)
		}
		cleanupLinks(t, tap)
		taps, want[tap] = append(taps, tap), vlan
	}
	if err := br.SetTapQinQ(taps[2], 202); err != nil {
		t.Fatal(err)
	}
	if _, err := br.AddBond("mmtpvb", "active-backup", "off", false, map[string]int{taps[3]: 303, taps[4]: 303}, 303); err != nil {
		t.Fatal(err)
	}

	got, err := PortVLANs()
	if err != nil {
		t.Fatal(err)
	}
	for tap, vlan := range want {
		if v, ok := got[tap]; !ok || v != vlan {
			t.Errorf("VLAN of tap %v = %v, %v, want %v", tap, v, ok, vlan)
		}
	}
}
