// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/gonetflow"
)

// packet returns a v5 packet with one record for each source address.
func packet(src ...[4]byte) []byte {
	b := make([]byte, gonetflow.NETFLOW_HEADER_LEN)
	b[1] = 5 // version
	binary.BigEndian.PutUint16(b[2:], uint16(len(src)))
	for _, ip := range src {
		b = append(b, ip[:]...)
		b = append(b, make([]byte, gonetflow.NETFLOW_RECORD_LEN-4)...)
	}
	return b
}

// readAll reads the packets of b. It returns the source addresses of each
// packet, and the error after the last one.
func readAll(b []byte) (sources [][]string, err error) {
	r := bufio.NewReader(bytes.NewReader(b))
	for {
		p, err := readPacket(r)
		if err != nil {
			return sources, err
		}
		var src []string
		for _, rec := range p.Records {
			src = append(src, rec.Src.String())
		}
		sources = append(sources, src)
	}
}

func TestReadPacketErrors(t *testing.T) {
	one := packet([4]byte{10, 0, 0, 1}, [4]byte{10, 0, 0, 2})
	for name, tc := range map[string]struct {
		data    []byte
		packets int
		want    error
	}{
		"empty":        {nil, 0, io.EOF},
		"whole packet": {one, 1, io.EOF},
		"no last byte": {one[:len(one)-1], 1, io.EOF},
		// Bug: this was a normal end of the file.
		"header only":     {one[:gonetflow.NETFLOW_HEADER_LEN], 0, io.ErrUnexpectedEOF},
		"one record of 2": {one[:gonetflow.NETFLOW_HEADER_LEN+gonetflow.NETFLOW_RECORD_LEN], 0, io.ErrUnexpectedEOF},
		"cut record":      {one[:len(one)-2], 0, io.ErrUnexpectedEOF},
		"cut header":      {append(slices.Clone(one), 0), 1, io.ErrUnexpectedEOF},
		"cut header of 2": {append(slices.Clone(one), 0, 5), 1, io.ErrUnexpectedEOF},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := readAll(tc.data)
			if len(got) != tc.packets || err != tc.want {
				t.Errorf("%d packets, %v, want %d and %v", len(got), err, tc.packets, tc.want)
			}
		})
	}
}

// Bug: nfcat took a record with a source address in 5.0.0.0/8 for the header of the next
// packet, and lost the rest of the file.
func TestReadPacketSources(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		// the first bytes of an address that look like the end of a packet
		b := rapid.SampledFrom([]byte{0, 1, 5, 10})
		ip := rapid.Custom(func(t *rapid.T) [4]byte {
			return [4]byte{b.Draw(t, "a"), b.Draw(t, "b"), b.Draw(t, "c"), b.Draw(t, "d")}
		})
		packets := rapid.SliceOf(rapid.SliceOfN(ip, 1, 4)).Draw(t, "packets")
		// minimega 2.2 did not write the last byte of a packet
		short := rapid.Bool().Draw(t, "short")

		var file []byte
		var want [][]string
		for _, src := range packets {
			data := packet(src...)
			if short {
				data = data[:len(data)-1]
			}
			file = append(file, data...)
			var ips []string
			for _, ip := range src {
				ips = append(ips, net.IP(ip[:]).String())
			}
			want = append(want, ips)
		}
		got, err := readAll(file)
		if diff := cmp.Diff(want, got); diff != "" || err != io.EOF {
			t.Fatalf("error %v, sources (-want +got):\n%s", err, diff)
		}
	})
}

// The files in testdata were written by minimega's raw, gzipped netflow
// capture (capture netflow gzip true; capture netflow bridge mega_bridge
// sandwich.nf.gz) in chapter 12 of the miniclass docs, on two separate runs of
// the miniclass workflow. Each holds one v5 packet of four ICMP flows between
// 10.0.0.10 and 10.0.1.10.
func TestReadPacketDocsCapture(t *testing.T) {
	for _, tc := range []struct {
		file     string
		epochSec uint32
		lasts    [4]uint32
	}{
		{"ch12-run43297321125.nf.gz", 0x6af62230, [4]uint32{0xfcf, 0xfce, 0xfce, 0xfcf}},
		{"ch12-run43276593818.nf.gz", 0x6af60653, [4]uint32{0xfa8, 0xfa8, 0xfa8, 0xfa8}},
	} {
		t.Run(tc.file, func(t *testing.T) {
			f, err := os.Open(filepath.Join("testdata", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()

			zr, err := gzip.NewReader(f)
			if err != nil {
				t.Fatal(err)
			}
			r := bufio.NewReader(zr)

			p, err := readPacket(r)
			if err != nil {
				t.Fatalf("first packet: %v", err)
			}
			if p.Header.Version != 5 || p.Header.Count != 4 || p.Header.EpochSec != tc.epochSec {
				t.Errorf("header = %+v, want version 5, count 4, epoch %#x", p.Header, tc.epochSec)
			}
			if len(p.Records) != 4 {
				t.Fatalf("got %d records, want 4", len(p.Records))
			}

			// source, destination, input and output interface of each flow
			want := [4][4]string{
				{"10.0.1.10", "10.0.0.10", "42", "40"},
				{"10.0.0.10", "10.0.1.10", "40", "42"},
				{"10.0.0.10", "10.0.1.10", "43", "41"},
				{"10.0.1.10", "10.0.0.10", "41", "43"},
			}
			for i, rec := range p.Records {
				got := [4]string{rec.Src.String(), rec.Dst.String(), itoa(rec.Input), itoa(rec.Output)}
				if got != want[i] {
					t.Errorf("record %d: %v, want %v", i, got, want[i])
				}
				if rec.Protocol != 1 || rec.NumPackets != 5 || rec.NumOctets != 490 {
					t.Errorf("record %d: proto %d, %d packets, %d octets; want ICMP, 5, 490",
						i, rec.Protocol, rec.NumPackets, rec.NumOctets)
				}
				if rec.Last != tc.lasts[i] {
					t.Errorf("record %d: last = %#x, want %#x", i, rec.Last, tc.lasts[i])
				}
			}

			if _, err := readPacket(r); err != io.EOF {
				t.Errorf("after the last packet: err = %v, want io.EOF", err)
			}
		})
	}
}

func itoa(u uint) string { return strconv.FormatUint(uint64(u), 10) }

// Bug: nfcat printed records from a file that has no netflow v5 packets.
func TestReadPacketVersion(t *testing.T) {
	text := strings.Repeat("2026-01-02T03:04:05Z\t500ms\t6\t10.0.0.1:1234\n", 4)
	later := packet([4]byte{10, 0, 0, 1})
	later[0] = 1
	for name, tc := range map[string]struct {
		data    string
		packets int
		want    string
	}{
		"text":           {text, 0, "not a netflow v5 packet: version 12848"},
		"zeros":          {string(make([]byte, 100)), 0, "not a netflow v5 packet: version 0"},
		"a later packet": {string(packet([4]byte{10, 0, 0, 1})) + string(later), 1, "not a netflow v5 packet: version 261"},
	} {
		if got, err := readAll([]byte(tc.data)); len(got) != tc.packets || err == nil || err.Error() != tc.want {
			t.Errorf("%v: %d packets, %v, want %d and %v", name, len(got), err, tc.packets, tc.want)
		}
	}
}

// Each packet has the number of records of its header, and the reader reaches the end of any
// file.
func FuzzReadPacket(f *testing.F) {
	one := packet([4]byte{5, 0, 0, 1}, [4]byte{0, 5, 0, 2})
	f.Add(slices.Concat(one, one))
	f.Add(slices.Concat(one[:len(one)-1], one))
	f.Fuzz(func(t *testing.T, data []byte) {
		r := bufio.NewReader(bytes.NewReader(data))
		size := 0
		for {
			p, err := readPacket(r)
			if err != nil {
				break
			}
			if len(p.Records) != p.Header.Count {
				t.Errorf("%d records, want %d", len(p.Records), p.Header.Count)
			}
			if size += gonetflow.NETFLOW_HEADER_LEN + len(p.Records)*gonetflow.NETFLOW_RECORD_LEN - 1; size > len(data) {
				t.Fatalf("packets of %d bytes from %d bytes", size, len(data))
			}
		}
	})
}
