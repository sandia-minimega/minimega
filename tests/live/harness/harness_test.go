// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package harness

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/gopacket/gopacket/pcapgo"
)

// These tests need no deployment: run them with `go test ./tests/live/...`.

func writeResponse(t *testing.T, dir, uuid string, files map[string]string) {
	t.Helper()
	path := filepath.Join(dir, uuid)
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(path, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReadResponses(t *testing.T) {
	dir := t.TempDir()
	writeResponse(t, dir, "uuid-a", map[string]string{"exitcode": "3", "stdout": "out\n", "stderr": "err\n"})
	writeResponse(t, dir, "uuid-b", map[string]string{"stdout": "sent"})
	writeResponse(t, dir, "uuid-c", map[string]string{"exitcode": "0\n"})

	got, err := readResponses(dir, map[string]string{"uuid-a": "host-a", "uuid-b": "host-b"})
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]CCResult{
		"host-a": {Stdout: "out\n", Stderr: "err\n", ExitCode: 3},
		"host-b": {Stdout: "sent", ExitCode: noExitCode},
		"uuid-c": {ExitCode: 0},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d responses %v, want %d", len(got), got, len(want))
	}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("%v: got %+v, want %+v", name, got[name], w)
		}
	}
}

func TestReadResponsesNoDirectory(t *testing.T) {
	got, err := readResponses(filepath.Join(t.TempDir(), "missing"), nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v; want no responses and no error", got, err)
	}
}

func TestReadResponsesBadExitCode(t *testing.T) {
	dir := t.TempDir()
	writeResponse(t, dir, "uuid-a", map[string]string{"exitcode": "not a number"})

	if got, err := readResponses(dir, nil); err == nil {
		t.Fatalf("got %v, want an error for an unparsable exit code", got)
	}
}

func TestMissingNeed(t *testing.T) {
	passed := map[string]bool{"Version": true, "Inventory": true}
	for _, c := range []struct {
		needs []string
		want  string
	}{
		{nil, ""},
		{[]string{"Version", "Inventory"}, ""},
		{[]string{"Inventory", "CCClients"}, "CCClients"},
	} {
		if got := missingNeed(c.needs, passed); got != c.want {
			t.Errorf("missingNeed(%v) = %q, want %q", c.needs, got, c.want)
		}
	}
}

func TestCheckPhases(t *testing.T) {
	noop := func(*testing.T) {}
	ok := []Phase{{"A", noop, nil}, {"B", noop, []string{"A"}}}
	if err := checkPhases(ok); err != nil {
		t.Errorf("valid phases: %v", err)
	}
	for name, bad := range map[string][]Phase{
		"later need":   {{"A", noop, []string{"B"}}, {"B", noop, nil}},
		"unknown need": {{"A", noop, []string{"Nope"}}},
	} {
		if err := checkPhases(bad); err == nil {
			t.Errorf("%v: want an error", name)
		}
	}
}

func writePcap(t *testing.T, pkts ...[]byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "x.pcap")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := pcapgo.NewWriter(f)
	if err := w.WriteFileHeader(65535, layers.LinkTypeEthernet); err != nil {
		t.Fatal(err)
	}
	for _, p := range pkts {
		ci := gopacket.CaptureInfo{CaptureLength: len(p), Length: len(p)}
		if err := w.WritePacket(ci, p); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func icmpPacket(t *testing.T, dst string, typ uint8) []byte {
	t.Helper()
	buf := gopacket.NewSerializeBuffer()
	err := gopacket.SerializeLayers(buf, gopacket.SerializeOptions{FixLengths: true},
		&layers.Ethernet{SrcMAC: net.HardwareAddr{0, 0, 0, 0, 0, 1}, DstMAC: net.HardwareAddr{0, 0, 0, 0, 0, 2}, EthernetType: layers.EthernetTypeIPv4},
		&layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolICMPv4, SrcIP: net.ParseIP("10.10.1.119"), DstIP: net.ParseIP(dst)},
		&layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(typ, 0)},
	)
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestCountICMPEcho(t *testing.T) {
	path := writePcap(t,
		icmpPacket(t, "10.10.1.1", layers.ICMPv4TypeEchoRequest),
		icmpPacket(t, "10.10.1.1", layers.ICMPv4TypeEchoRequest),
		icmpPacket(t, "10.10.1.1", layers.ICMPv4TypeEchoReply),
		icmpPacket(t, "10.10.2.1", layers.ICMPv4TypeEchoRequest),
	)
	n, err := CountICMPEcho(path, "10.10.1.1")
	if err != nil || n != 2 {
		t.Fatalf("countICMPEcho = %d, %v; want 2 echo requests to 10.10.1.1", n, err)
	}
}

func TestDistinctColors(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	encode := func() []byte {
		var b bytes.Buffer
		if err := png.Encode(&b, img); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	if n, err := DistinctColors(encode()); err != nil || n != 1 {
		t.Errorf("blank image: %d colors, %v; want 1", n, err)
	}
	img.Set(1, 1, color.White)
	if n, err := DistinctColors(encode()); err != nil || n != 2 {
		t.Errorf("one white pixel: %d colors, %v; want 2", n, err)
	}
	if _, err := DistinctColors([]byte("not a png")); err == nil {
		t.Error("garbage: want an error")
	}
}

func TestCropPNG(t *testing.T) {
	encode := func(img image.Image) []byte {
		var b bytes.Buffer
		if err := png.Encode(&b, img); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	img := image.NewRGBA(image.Rect(0, 0, 20, 10))
	draw.Draw(img, img.Bounds(), image.Black, image.Point{}, draw.Src)
	if _, err := CropPNG(encode(img)); err == nil {
		t.Error("black image: want an error")
	}

	// the color of a pixel is its place, and two corners give the box
	at := func(x, y int) color.RGBA { return color.RGBA{uint8(x), uint8(y), 7, 255} }
	for _, p := range []image.Point{{5, 8}, {9, 3}, {7, 6}} {
		img.Set(p.X, p.Y, at(p.X, p.Y))
	}
	b, err := CropPNG(encode(img))
	if err != nil {
		t.Fatal(err)
	}
	got, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if want := image.Rect(0, 0, 5, 6); got.Bounds() != want {
		t.Fatalf("box = %v, want %v", got.Bounds(), want)
	}
	for _, p := range []image.Point{{5, 8}, {9, 3}, {7, 6}} {
		if c := color.RGBAModel.Convert(got.At(p.X-5, p.Y-3)); c != at(p.X, p.Y) {
			t.Errorf("pixel %v = %v, want %v", p, c, at(p.X, p.Y))
		}
	}

	if _, err := CropPNG([]byte("not a png")); err == nil {
		t.Error("garbage: want an error")
	}
}

func TestExecResult(t *testing.T) {
	res := map[string]CCResult{
		"ok":   {ExitCode: 0},
		"fail": {ExitCode: 1},
		"none": {Stdout: "partial", ExitCode: noExitCode},
		"sig":  {ExitCode: -1}, // killed by a signal: a real result
	}
	for _, vm := range []string{"ok", "fail", "sig"} {
		if r, err := execResult(res, vm); err != nil || r != res[vm] {
			t.Errorf("%v: got %+v, %v", vm, r, err)
		}
	}
	for _, vm := range []string{"none", "missing"} {
		if _, err := execResult(res, vm); err == nil {
			t.Errorf("%v: want an error", vm)
		}
	}
}

func TestProcCPU(t *testing.T) {
	stat := "1234 (mini mega) S 1 1234 1234 0 -1 4194560 2526 0 0 0 150 50 0 0 20 0 9 0 5182 1270 4 18"
	if d, err := ProcCPU(stat); err != nil || d != 2*time.Second {
		t.Errorf("ProcCPU = %v, %v; want 2s", d, err)
	}
	for _, bad := range []string{"", "1234 (minimega) S 1", "1 (x) S 1 1 1 0 -1 0 0 0 0 0 a b 0 0"} {
		if _, err := ProcCPU(bad); err == nil {
			t.Errorf("ProcCPU(%q): want an error", bad)
		}
	}
}
