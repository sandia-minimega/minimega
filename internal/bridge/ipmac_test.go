// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/gopacket/gopacket/pcap"
	"github.com/gopacket/gopacket/pcapgo"
)

func serialize(t testing.TB, l ...gopacket.SerializableLayer) []byte {
	t.Helper()

	buf := gopacket.NewSerializeBuffer()
	opts := gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}
	if err := gopacket.SerializeLayers(buf, opts, l...); err != nil {
		t.Fatalf("serialize: %v", err)
	}

	return buf.Bytes()
}

var snoopMAC = net.HardwareAddr{0x00, 0x11, 0x22, 0x33, 0x44, 0x55}

// arpFrame returns an ARP request of mac with the sender address src, of any
// length, inside the given VLAN tags.
func arpFrame(t testing.TB, mac net.HardwareAddr, src []byte, vlans ...uint16) []byte {
	t.Helper()

	eth := &layers.Ethernet{SrcMAC: mac, DstMAC: layers.EthernetBroadcast, EthernetType: layers.EthernetTypeARP}
	l := []gopacket.SerializableLayer{eth}
	for i, v := range vlans {
		eth.EthernetType = layers.EthernetTypeDot1Q
		tag := &layers.Dot1Q{VLANIdentifier: v, Type: layers.EthernetTypeDot1Q}
		if i == len(vlans)-1 {
			tag.Type = layers.EthernetTypeARP
		}
		l = append(l, tag)
	}

	return serialize(t, append(l, &layers.ARP{
		AddrType:          layers.LinkTypeEthernet,
		Protocol:          layers.EthernetTypeIPv4,
		HwAddressSize:     6,
		ProtAddressSize:   uint8(len(src)),
		Operation:         layers.ARPRequest,
		SourceHwAddress:   mac,
		SourceProtAddress: src,
		DstHwAddress:      make([]byte, 6),
		DstProtAddress:    make([]byte, len(src)),
	})...)
}

// neighborFrame returns a Neighbor Solicitation of mac from the address src.
func neighborFrame(t testing.TB, mac net.HardwareAddr, src net.IP) []byte {
	t.Helper()

	ip6 := &layers.IPv6{Version: 6, NextHeader: layers.IPProtocolICMPv6, HopLimit: 255, SrcIP: src, DstIP: net.ParseIP("ff02::1:ff00:1")}
	icmp6 := &layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(layers.ICMPv6TypeNeighborSolicitation, 0)}
	if err := icmp6.SetNetworkLayerForChecksum(ip6); err != nil {
		t.Fatal(err)
	}

	return serialize(t,
		&layers.Ethernet{SrcMAC: mac, DstMAC: layers.EthernetBroadcast, EthernetType: layers.EthernetTypeIPv6},
		ip6,
		icmp6,
		gopacket.Payload(make([]byte, 20)),
	)
}

// tcp6Frame returns a TCP SYN of mac from the address src.
func tcp6Frame(t testing.TB, mac net.HardwareAddr, src net.IP) []byte {
	t.Helper()

	ip6 := &layers.IPv6{Version: 6, NextHeader: layers.IPProtocolTCP, HopLimit: 64, SrcIP: src, DstIP: net.ParseIP("fd00::1")}
	tcp := &layers.TCP{SrcPort: 1000, DstPort: 80, SYN: true}
	if err := tcp.SetNetworkLayerForChecksum(ip6); err != nil {
		t.Fatal(err)
	}

	return serialize(t,
		&layers.Ethernet{SrcMAC: mac, DstMAC: layers.EthernetBroadcast, EthernetType: layers.EthernetTypeIPv6},
		ip6,
		tcp,
	)
}

func TestSnoopParser(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		ip   string
	}{
		{"arp", arpFrame(t, snoopMAC, []byte{10, 0, 0, 7}), "10.0.0.7"},
		{"tagged arp", arpFrame(t, snoopMAC, []byte{10, 0, 0, 8}, 101), "10.0.0.8"},
		// a guest sends an ARP probe before it uses an address
		{"arp probe", arpFrame(t, snoopMAC, make([]byte, 4)), ""},
		// parse took a sender address of any length as an IP
		{"arp address of 0 bytes", arpFrame(t, snoopMAC, nil), ""},
		{"arp address of 3 bytes", arpFrame(t, snoopMAC, make([]byte, 3)), ""},
		{"arp address of 16 bytes", arpFrame(t, snoopMAC, net.ParseIP("fd00::8")), ""},
		{"neighbor solicitation", neighborFrame(t, snoopMAC, net.ParseIP("fd00::7")), "fd00::7"},
		{"duplicate address detection", neighborFrame(t, snoopMAC, net.IPv6unspecified), ""},
		{"tcp", tcp6Frame(t, snoopMAC, net.ParseIP("fd00::9")), ""},
		{"garbage", []byte{1, 2, 3}, ""},
	}

	p := newSnoopParser()

	for _, tc := range tests {
		gotMAC, gotIP := p.parse(tc.data)

		if tc.ip == "" {
			if gotIP != nil {
				t.Errorf("%s: got IP %v, want none", tc.name, gotIP)
			}
			continue
		}

		if gotMAC != snoopMAC.String() || !gotIP.Equal(net.ParseIP(tc.ip)) {
			t.Errorf("%s: got %v %v, want %v %v", tc.name, gotMAC, gotIP, snoopMAC, tc.ip)
		}
	}
}

// updateIP stored "<nil>" for each IPv6 address.
func TestUpdateIP(t *testing.T) {
	mac := net.HardwareAddr{0x00, 0x11, 0x22, 0x33, 0x44, 0x55}.String()

	b := newTestBridge(&fakeReaper{})
	b.taps["vm"] = &Tap{Name: "vm", MAC: mac}

	for _, ip := range []string{"10.0.0.7", "fd00::7", "fe80::7"} {
		b.updateIP(mac, net.ParseIP(ip))
	}
	if tap := b.taps["vm"]; tap.IP4 != "10.0.0.7" || tap.IP6 != "fd00::7" {
		t.Errorf("IP4 %q and IP6 %q, want 10.0.0.7 and fd00::7", tap.IP4, tap.IP6)
	}
}

func TestSnooper(t *testing.T) {
	defunctMAC := net.HardwareAddr{2, 0, 0, 0, 0, 9}

	path := filepath.Join(t.TempDir(), "snoop.pcap")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := pcapgo.NewWriter(f)
	if err := w.WriteFileHeader(1600, layers.LinkTypeEthernet); err != nil {
		t.Fatal(err)
	}
	for _, frame := range [][]byte{
		arpFrame(t, snoopMAC, []byte{10, 0, 0, 7}, 101),
		arpFrame(t, snoopMAC, make([]byte, 4), 101),
		neighborFrame(t, snoopMAC, net.ParseIP("fd00::7")),
		{1, 2, 3},
		tcp6Frame(t, snoopMAC, net.ParseIP("fd00::9")),
		arpFrame(t, snoopMAC, []byte{169, 254, 1, 1}),
		arpFrame(t, defunctMAC, []byte{10, 0, 0, 9}),
	} {
		if err := w.WritePacket(gopacket.CaptureInfo{Timestamp: time.Unix(1, 0), CaptureLength: len(frame), Length: len(frame)}, frame); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	b := newTestBridge(&fakeReaper{})
	b.taps["vm"] = &Tap{Name: "vm", MAC: snoopMAC.String()}
	b.taps["other"] = &Tap{Name: "other", MAC: "02:00:00:00:00:01"}
	b.taps["gone"] = &Tap{Name: "gone", MAC: defunctMAC.String(), Defunct: true}

	b.handle, err = pcap.OpenOffline(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.handle.Close()

	polltest.Within(t, "the snooper on a file", b.snooper)

	for name, want := range map[string][2]string{"vm": {"10.0.0.7", "fd00::7"}, "other": {}, "gone": {}} {
		if tap := b.taps[name]; tap.IP4 != want[0] || tap.IP6 != want[1] {
			t.Errorf("%v has IP4 %q and IP6 %q, want %q", name, tap.IP4, tap.IP6, want)
		}
	}
}

// FuzzSnoopParser checks that a guest frame gives no address or a valid one.
func FuzzSnoopParser(f *testing.F) {
	arp := arpFrame(f, snoopMAC, []byte{10, 0, 0, 7})
	for _, frame := range [][]byte{
		arp,
		arp[:len(arp)-9],
		arpFrame(f, snoopMAC, []byte{10, 0, 0, 7}, 101),
		arpFrame(f, snoopMAC, []byte{10, 0, 0, 7}, 101, 102),
		arpFrame(f, snoopMAC, make([]byte, 4)),
		arpFrame(f, snoopMAC, nil),
		arpFrame(f, snoopMAC, make([]byte, 3)),
		arpFrame(f, snoopMAC, net.ParseIP("fd00::7")),
		neighborFrame(f, snoopMAC, net.ParseIP("fd00::7")),
		neighborFrame(f, snoopMAC, net.IPv6unspecified),
		tcp6Frame(f, snoopMAC, net.ParseIP("fd00::9")),
		{1, 2, 3},
	} {
		f.Add(frame)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		mac, ip := newSnoopParser().parse(data)
		if ip != nil && len(ip) != net.IPv4len && len(ip) != net.IPv6len {
			t.Fatalf("IP %v has %d bytes", ip, len(ip))
		}
		if ip.IsUnspecified() {
			t.Fatalf("the unspecified address %v", ip)
		}

		b := newTestBridge(&fakeReaper{})
		tap := &Tap{Name: "vm", MAC: mac}
		b.taps["vm"] = tap
		b.updateIP(mac, ip)

		for _, s := range []string{tap.IP4, tap.IP6} {
			if s != "" && net.ParseIP(s) == nil {
				t.Fatalf("the tap has the address %q", s)
			}
		}
	})
}
