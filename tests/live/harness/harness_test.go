// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package harness

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/gopacket/gopacket/pcapgo"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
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

func TestCCWithFilter(t *testing.T) {
	tests := []struct {
		name, filter, command, want string
	}{
		{"one pair", "name=host-a1", "exec hostname", "cc with-filter name=host-a1 exec hostname"},
		{"no filter is every client", "", "exec hostname", "cc with-filter all exec hostname"},
		{"blank filter is every client", "  ", "recv /tmp/x", "cc with-filter all recv /tmp/x"},
		{"pairs are one argument", "role=server lan=c", "exec true", `cc with-filter "role=server lan=c" exec true`},
		{"command keeps its quotes", "name=host-a1", `exec sh -c "exit 3"`, `cc with-filter name=host-a1 exec sh -c "exit 3"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CCWithFilter(tt.filter, tt.command)
			if got != tt.want {
				t.Errorf("CCWithFilter(%q, %q) = %q, want %q", tt.filter, tt.command, got, tt.want)
			}
			// minimega splits the command as minicli does: the filter must
			// stay the third field
			fields, err := minicli.Fields(got)
			if err != nil {
				t.Fatalf("minicli.Fields(%q): %v", got, err)
			}
			wantFilter := "all"
			if f := tt.filter; len(f) > 0 && f != "  " {
				wantFilter = f
			}
			if len(fields) < 4 || fields[2] != wantFilter {
				t.Errorf("fields of %q = %q, want filter %q as the third", got, fields, wantFilter)
			}
		})
	}
}

func TestCommandID(t *testing.T) {
	tests := []struct {
		name    string
		resps   minicli.Responses
		want    int
		wantErr bool
	}{
		{"decoded from JSON", minicli.Responses{{Host: "a", Data: float64(7)}}, 7, false},
		{"int", minicli.Responses{{Host: "a", Data: 3}}, 3, false},
		{"first host with an ID", minicli.Responses{{Host: "a"}, {Host: "b", Data: float64(12)}}, 12, false},
		{"no data", minicli.Responses{{Host: "a", Response: "ok"}}, 0, true},
		{"not a whole number", minicli.Responses{{Host: "a", Data: 1.5}}, 0, true},
		{"other data", minicli.Responses{{Host: "a", Data: "7"}}, 0, true},
		{"no responses", nil, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := commandID(tt.resps)
			if (err != nil) != tt.wantErr {
				t.Fatalf("commandID() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && got != tt.want {
				t.Errorf("commandID() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestSortFilter(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", ""},
		{"name=host-a1", "name=host-a1"},
		{"role=server && lan=c", "lan=c && role=server"},
		{"uuid=abc && role=server && lan=c", "lan=c && role=server && uuid=abc"},
	}
	for _, tt := range tests {
		if got := sortFilter(tt.in); got != tt.want {
			t.Errorf("sortFilter(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
