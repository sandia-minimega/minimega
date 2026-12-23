// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package gonetflow

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// newTestNetflow returns a netflow object that stops when the test ends.
func newTestNetflow(t *testing.T) *Netflow {
	t.Helper()

	nf, _, err := NewNetflow()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nf.Stop)

	return nf
}

// sendPackets sends the packets to nf and waits until the queue of each writer
// has them. A socket writer to this test shows that nf received them.
func sendPackets(t *testing.T, nf *Netflow, packets ...[]byte) {
	t.Helper()

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	if err := pc.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if err := nf.NewSocketWriter("udp", pc.LocalAddr().String(), RAW); err != nil {
		t.Fatal(err)
	}
	defer nf.RemoveWriter("udp:" + pc.LocalAddr().String())

	c, err := net.Dial("udp", fmt.Sprintf("127.0.0.1:%d", nf.GetPort()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	got := make([]byte, UDP_BUFFER_DEPTH)
	for _, p := range packets {
		if _, err := c.Write(p); err != nil {
			t.Fatal(err)
		}
		if n, _, err := pc.ReadFrom(got); err != nil || !bytes.Equal(got[:n], p) {
			t.Fatalf("the socket writer sent %x, %v, want %x", got[:n], err, p)
		}
	}
}

// Bug: the errors of a file writer were lost.
func TestFileWriterError(t *testing.T) {
	for _, tc := range []struct {
		compress bool
		packets  [][]byte
	}{
		{false, [][]byte{testPacket(1)}},
		{true, [][]byte{testPacket(1)}},
		{true, nil}, // the close writes the header
	} {
		nf := newTestNetflow(t)
		if err := nf.NewFileWriter("/dev/full", RAW, tc.compress); err != nil {
			t.Fatal(err)
		}
		sendPackets(t, nf, tc.packets...)
		if err := nf.RemoveWriter("/dev/full"); !errors.Is(err, syscall.ENOSPC) {
			t.Errorf("compress %v, %d packets: RemoveWriter = %v, want the write error", tc.compress, len(tc.packets), err)
		}
	}
}

// Bug: RemoveWriter returned before the file was complete.
func TestGzipFileComplete(t *testing.T) {
	const files = 50

	nf := newTestNetflow(t)
	dir := t.TempDir()
	want := bytes.Join([][]byte{testPacket(1), testPacket(2), testPacket(3)}, nil)

	bad := 0
	for i := range files {
		path := filepath.Join(dir, fmt.Sprint(i))
		if err := nf.NewFileWriter(path, RAW, true); err != nil {
			t.Fatal(err)
		}
		sendPackets(t, nf, testPacket(1), testPacket(2), testPacket(3))
		if err := nf.RemoveWriter(path); err != nil {
			t.Fatal(err)
		}
		if got, err := gunzip(path); err != nil || !bytes.Equal(got, want) {
			bad++
		}
	}
	if bad > 0 {
		t.Errorf("%d of %d files are not complete after RemoveWriter", bad, files)
	}
}

// gunzip returns the content of a compressed file.
func gunzip(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	r, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}

	return io.ReadAll(r)
}

// Bug: a removed writer to a FIFO or a socket that nobody reads never ended.
func TestRemovedWriterEnds(t *testing.T) {
	old := closeLimit
	closeLimit = 50 * time.Millisecond
	t.Cleanup(func() { closeLimit = old })

	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}

	nf := newTestNetflow(t)
	if err := nf.NewFileWriter(fifo, RAW, false); err != nil {
		t.Fatal(err)
	}
	conn, other := net.Pipe()
	defer other.Close()
	if err := nf.startWriter("socket", conn, RAW, false); err != nil {
		t.Fatal(err)
	}

	// more than a FIFO holds
	big := &Packet{Raw: make([]byte, 1<<20)}

	for _, tc := range []struct {
		name string
		want error // of RemoveWriter, which does not wait for a socket
	}{
		{fifo, os.ErrDeadlineExceeded},
		{"socket", nil},
	} {
		w := nf.writers[tc.name]
		w.c <- big

		var err error
		polltest.Within(t, "RemoveWriter "+tc.name, func() { err = nf.RemoveWriter(tc.name) })
		if !errors.Is(err, tc.want) {
			t.Errorf("RemoveWriter %v = %v, want %v", tc.name, err, tc.want)
		}
		polltest.Within(t, "the end of the writer of "+tc.name, func() { <-w.done })
		if !errors.Is(w.err, os.ErrDeadlineExceeded) {
			t.Errorf("the writer of %v ended with %v, want a timeout", tc.name, w.err)
		}
	}
}

// Bug: a second writer to the same socket replaced the first one, whose
// goroutine and connection never ended.
func TestSocketWriterTwice(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	nf := newTestNetflow(t)
	if err := nf.NewSocketWriter("tcp", ln.Addr().String(), RAW); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("netflow writer tcp:%v already exists", ln.Addr())
	if err := nf.NewSocketWriter("tcp", ln.Addr().String(), RAW); err == nil || err.Error() != want {
		t.Errorf("second writer: %v, want %v", err, want)
	}

	// two starts at the same time: the later one closes its connection
	conn, other := net.Pipe()
	defer other.Close()
	if err := nf.startWriter("tcp:"+ln.Addr().String(), conn, RAW, false); err == nil || err.Error() != want {
		t.Errorf("second startWriter: %v, want %v", err, want)
	}
	if _, err := conn.Write([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("write to the connection of the second writer = %v, want %v", err, io.ErrClosedPipe)
	}
}

// The content of the output for each mode, with and without compression.
func TestWriterModes(t *testing.T) {
	packet := flowPacket()
	start := time.Date(2026, 1, 2, 3, 4, 4, 0, time.UTC).Local().Format(time.RFC3339)
	text := start + "\t500ms\t6\t10.0.0.1:1234\t<->\t10.0.0.2:80\t7\t900\n"

	for _, tc := range []struct {
		mode     Mode
		compress bool
		want     string
	}{
		{RAW, false, string(packet) + string(packet)},
		{RAW, true, string(packet) + string(packet)},
		{ASCII, false, text + text},
		{ASCII, true, text + text},
	} {
		t.Run(fmt.Sprintf("%v, compress %v", tc.mode, tc.compress), func(t *testing.T) {
			nf := newTestNetflow(t)
			path := filepath.Join(t.TempDir(), "f")
			if err := nf.NewFileWriter(path, tc.mode, tc.compress); err != nil {
				t.Fatal(err)
			}
			sendPackets(t, nf, packet, packet)
			if err := nf.RemoveWriter(path); err != nil {
				t.Fatal(err)
			}

			read := os.ReadFile
			if tc.compress {
				read = gunzip
			}
			if got, err := read(path); err != nil || string(got) != tc.want {
				t.Errorf("content %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}

// flowPacket returns a packet with one flow, from 1 s to 0.5 s before
// 2026-01-02 03:04:05 UTC.
func flowPacket() []byte {
	b := make([]byte, NETFLOW_HEADER_LEN+NETFLOW_RECORD_LEN)
	put := binary.BigEndian.PutUint32
	b[1], b[3] = 5, 1
	put(b[4:], 10000) // uptime, in ms
	put(b[8:], uint32(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Unix()))
	r := b[NETFLOW_HEADER_LEN:]
	copy(r, []byte{10, 0, 0, 1, 10, 0, 0, 2})
	put(r[16:], 7)
	put(r[20:], 900)
	put(r[24:], 9000)
	put(r[28:], 9500)
	binary.BigEndian.PutUint16(r[32:], 1234)
	binary.BigEndian.PutUint16(r[34:], 80)
	r[38] = 6

	return b
}

func TestWriterOpenErrors(t *testing.T) {
	// a port that nothing listens on
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := ln.Addr().String()
	ln.Close()

	nf := newTestNetflow(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	if err := nf.NewFileWriter(path, RAW, false); err != nil {
		t.Fatal(err)
	}

	if err := nf.NewFileWriter(filepath.Join(dir, "nosuch", "f"), RAW, false); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("file in a folder that does not exist: %v, want %v", err, os.ErrNotExist)
	}
	if err := nf.NewSocketWriter("tcp", refused, RAW); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Errorf("socket to a closed port: %v, want %v", err, syscall.ECONNREFUSED)
	}
	want := fmt.Sprintf("netflow writer %v already exists", path)
	if err := nf.NewFileWriter(path, RAW, false); err == nil || err.Error() != want {
		t.Errorf("second writer to a file: %v, want %v", err, want)
	}

	if err := nf.RemoveWriter(path); err != nil {
		t.Error(err)
	}
	if err := nf.RemoveWriter(path); !errors.Is(err, ErrNoWriter) || err.Error() != "netflow writer "+path+" does not exist" {
		t.Errorf("RemoveWriter of a removed writer = %v", err)
	}
	if nf.HasWriter() {
		t.Error("a writer is left")
	}
}

// The reader skips a datagram that is not a netflow version 5 packet.
func TestReaderSkipsBadPackets(t *testing.T) {
	nf := newTestNetflow(t)
	path := filepath.Join(t.TempDir(), "f")
	if err := nf.NewFileWriter(path, RAW, false); err != nil {
		t.Fatal(err)
	}

	c, err := net.Dial("udp", fmt.Sprintf("127.0.0.1:%d", nf.GetPort()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	version9 := testPacket(1)
	version9[1] = 9
	for _, bad := range [][]byte{{0}, version9, testPacket(1)[:NETFLOW_HEADER_LEN+1]} {
		if _, err := c.Write(bad); err != nil {
			t.Fatal(err)
		}
	}
	sendPackets(t, nf, testPacket(2))

	if err := nf.RemoveWriter(path); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, testPacket(2)) {
		t.Errorf("the file has %x, %v, want only the good packet", got, err)
	}
}
