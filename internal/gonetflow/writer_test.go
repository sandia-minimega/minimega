// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package gonetflow

import (
	"bytes"
	"compress/gzip"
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
	for _, compress := range []bool{false, true} {
		nf := newTestNetflow(t)
		if err := nf.NewFileWriter("/dev/full", RAW, compress); err != nil {
			t.Fatal(err)
		}
		sendPackets(t, nf, testPacket(1))
		if err := nf.RemoveWriter("/dev/full"); !errors.Is(err, syscall.ENOSPC) {
			t.Errorf("compress %v: RemoveWriter = %v, want the write error", compress, err)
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
