// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/vnc"
)

const testTimeout = 5 * time.Second

// fbFrames is the number of updates that fakeFBServer sends.
const fbFrames = 5

// fakeFBServer accepts one connection, completes an RFB 3.3 handshake, and
// answers each FramebufferUpdateRequest with a 4x3 Raw update whose pixels
// have the value of the update number. After fbFrames updates, it closes the
// connection inside the next update and then closes done.
func fakeFBServer(t *testing.T) (string, <-chan struct{}) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	done := make(chan struct{})
	go func() {
		defer close(done)

		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()

		if _, err := io.WriteString(c, "RFB 003.003\n"); err != nil {
			return
		}
		if _, err := io.ReadFull(c, make([]byte, 12)); err != nil {
			return
		}
		if err := binary.Write(c, binary.BigEndian, uint32(1)); err != nil {
			return
		}
		if _, err := io.ReadFull(c, make([]byte, 1)); err != nil {
			return
		}

		init := struct {
			Width, Height uint16
			PixelFormat   vnc.PixelFormat
			NameLength    uint32
		}{Width: 640, Height: 480}
		if err := binary.Write(c, binary.BigEndian, &init); err != nil {
			return
		}

		for n := 1; n <= fbFrames; {
			m, err := vnc.ReadClientMessage(c)
			if err != nil {
				return
			}
			if _, ok := m.(*vnc.FramebufferUpdateRequest); !ok {
				continue
			}

			b := []byte{0, 0, 0, 1}
			b = binary.BigEndian.AppendUint16(b, 0)
			b = binary.BigEndian.AppendUint16(b, 0)
			b = binary.BigEndian.AppendUint16(b, 4)
			b = binary.BigEndian.AppendUint16(b, 3)
			b = binary.BigEndian.AppendUint32(b, vnc.RawEncoding)
			for i := 0; i < 4*3; i++ {
				b = binary.LittleEndian.AppendUint32(b, uint32(n))
			}
			if _, err := c.Write(b); err != nil {
				return
			}
			n++
		}
		c.Write(fbUpdate(rawRect(0, 0, 4, 3, testColor(1)))[:40])
	}()

	return ln.Addr().String(), done
}

// gzipComplete reports whether path holds a complete gzip stream.
func gzipComplete(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	zr, err := gzip.NewReader(f)
	if err != nil {
		return false
	}
	_, err = io.Copy(io.Discard, zr)
	return err == nil
}

// Rfbplay reads every frame of an fb recording that minimega made. The end of
// the VM cuts the last update, and that is not an error.
func TestReadFBRecording(t *testing.T) {
	addr, done := fakeFBServer(t)
	path := filepath.Join(t.TempDir(), "fb")

	rec := vnc.NewRecorder()
	if err := rec.RecordFB("vm", addr, path); err != nil {
		t.Fatal(err)
	}

	select {
	case <-done:
	case <-time.After(testTimeout):
		t.Fatal("timeout waiting for the server to send all frames")
	}

	// the recorder reads to EOF after the server closes, then ends the file
	polltest.Until(t, "the end of the recording", func() bool { return len(rec.Info()) == 0 })
	if !gzipComplete(path) {
		t.Fatal("the fb file is not a complete gzip stream")
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	updates, failed, err := readFile(context.Background(), f)
	if err != nil {
		t.Fatalf("readFile: %v", err)
	}

	n := 0
	timeout := time.After(testTimeout)
	for {
		select {
		case u, ok := <-updates:
			if !ok {
				if n != fbFrames {
					t.Errorf("read %d frames, want %d", n, fbFrames)
				}
				select {
				case err := <-failed:
					t.Errorf("error of the recording: %v", err)
				default:
				}
				return
			}

			n++
			if len(u.Rectangles) != 1 {
				t.Fatalf("frame %d has %d rectangles, want 1", n, len(u.Rectangles))
			}
			r := u.Rectangles[0]
			if r.Rect != image.Rect(0, 0, 4, 3) {
				t.Errorf("frame %d bounds = %v, want (0,0)-(4,3)", n, r.Rect)
			}
			if got, want := r.RGBAAt(3, 2), (color.RGBA{0, 0, uint8(n), 255}); got != want {
				t.Errorf("frame %d pixel = %v, want %v", n, got, want)
			}
		case <-timeout:
			t.Fatal("timeout reading frames")
		}
	}
}

// ReadRectangle refuses a rectangle that ends outside maxRectDim, before it
// allocates the image.
func TestReadRectangleLimit(t *testing.T) {
	tests := []struct {
		x, y, w, h uint16
		ok         bool
	}{
		{0xffff, 0xffff, 0xffff, 0xffff, false},
		{0, 0, 0xffff, 1, false},
		{0, 0, 1, 0xffff, false},
		{maxRectDim, 0, 1, 1, false},
		{0, maxRectDim, 1, 1, false},
		{maxRectDim - 1, maxRectDim - 1, 1, 1, true},
	}

	for _, tt := range tests {
		b := binary.BigEndian.AppendUint16(nil, tt.x)
		b = binary.BigEndian.AppendUint16(b, tt.y)
		b = binary.BigEndian.AppendUint16(b, tt.w)
		b = binary.BigEndian.AppendUint16(b, tt.h)
		b = binary.BigEndian.AppendUint32(b, uint32(RawEncoding))

		rect, err := ReadRectangle(bytes.NewReader(b), maxUpdatePixels)
		if tt.ok && err != nil {
			t.Errorf("%dx%d at (%d, %d): %v", tt.w, tt.h, tt.x, tt.y, err)
		}
		if !tt.ok && (err == nil || rect.RGBA != nil) {
			t.Errorf("%dx%d at (%d, %d): got no error", tt.w, tt.h, tt.x, tt.y)
		}
	}
}

// updateReader returns a RecordingReader of a recording with one chunk of
// data.
func updateReader(data []byte) *RecordingReader {
	var b bytes.Buffer
	fmt.Fprintf(&b, "0 %d\r\n%s\r\n", len(data), data)
	return NewRecordingReader(bufio.NewReader(&b))
}

// A small crafted update does not allocate large images. A rectangle outside
// the limit gives an error, and DesktopSize rectangles get no pixels.
func TestReadUpdateAllocation(t *testing.T) {
	tests := map[string]struct {
		data    []byte
		wantErr bool
	}{
		"rectangle outside the limit": {fbUpdate(rectHeader(0, 0, 16384, 16384, RawEncoding)), true},
		"DesktopSize rectangles": {fbUpdate(
			rectHeader(0, 0, 8000, 8000, DesktopSize),
			rectHeader(0, 0, 8000, 8000, DesktopSize),
			rectHeader(0, 0, 8000, 8000, DesktopSize),
			rectHeader(0, 0, 8000, 8000, DesktopSize),
		), false},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)

			_, err := readUpdate(updateReader(tt.data))

			runtime.ReadMemStats(&after)
			if (err != nil) != tt.wantErr {
				t.Errorf("readUpdate error = %v, want error %v", err, tt.wantErr)
			}
			if n := after.TotalAlloc - before.TotalAlloc; n > 64<<20 {
				t.Errorf("readUpdate allocated %d MiB", n>>20)
			}
		})
	}
}

// readUpdate refuses an update when the rectangles with pixels have a total
// area larger than maxUpdatePixels. DesktopSize rectangles do not count.
func TestReadUpdateAreaLimit(t *testing.T) {
	old := maxUpdatePixels
	maxUpdatePixels = 8
	defer func() { maxUpdatePixels = old }()

	fill := func(x, y, w, h int) []byte {
		return append(rectHeader(x, y, w, h, TightEncoding), 0x80, 1, 2, 3)
	}

	u, err := readUpdate(updateReader(fbUpdate(rectHeader(0, 0, 100, 100, DesktopSize), fill(0, 0, 2, 2), fill(2, 0, 2, 2))))
	if err != nil || len(u.Rectangles) != 3 {
		t.Fatalf("8 pixels: got %v, %v; want 3 rectangles", u, err)
	}

	if _, err := readUpdate(updateReader(fbUpdate(fill(0, 0, 2, 2), fill(2, 0, 2, 2), fill(4, 0, 1, 1)))); err == nil {
		t.Fatal("9 pixels: readUpdate gave no error")
	}
}

// A chunk header with a length above maxChunk gives an error before the
// reader buffers the chunk. A chunk at the limit is read.
func TestReadChunkLimit(t *testing.T) {
	data := bytes.Repeat([]byte{'x'}, maxChunk)
	r := updateReader(data)
	if got, err := io.ReadAll(r); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read chunk at the limit: %d bytes, %v; want %d bytes", len(got), err, len(data))
	}

	for _, n := range []int64{maxChunk + 1, 1 << 32} {
		r := NewRecordingReader(bufio.NewReader(strings.NewReader(fmt.Sprintf("0 %d\r\n", n))))
		if err := r.readChunk(); err == nil || !strings.Contains(err.Error(), "chunk too long") {
			t.Errorf("chunk header with length %d: %v, want a chunk too long error", n, err)
		}
		if l := r.buf.Len(); l != 0 {
			t.Errorf("chunk header with length %d: buffered %d bytes, want 0", n, l)
		}
	}
}

// Bug: all playbacks used the same zlib streams for Tight rectangles, so two clients at the
// same time were a data race.
func TestPlaybacksHaveOwnStreams(t *testing.T) {
	rect := new(tightEncoder).basic(image.Rect(0, 0, 4, 4), 0, false, nil, make([]byte, 4*4*3))

	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := readUpdate(updateReader(fbUpdate(rect))); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
}

// Bug: a playback ended at the first server message that is not an update.
func TestReadUpdateOtherMessages(t *testing.T) {
	r := updateReader(slices.Concat(
		[]byte{2},                                // Bell
		[]byte{3, 0, 0, 0, 0, 0, 0, 2, 'h', 'i'}, // ServerCutText
		[]byte{3, 0, 0, 0, 0xff, 0xff, 0xff, 0xfc, 0, 0, 0, 1},       // the extended form, 4 bytes
		[]byte{1, 0, 0, 5, 0, 2, 1, 1, 1, 1, 1, 1, 2, 2, 2, 2, 2, 2}, // SetColourMapEntries, 2 colors
		fbUpdate(rawRect(0, 0, 2, 2, testColor(1))),
		[]byte{2},
	))
	if u, err := readUpdate(r); err != nil || len(u.Rectangles) != 1 {
		t.Fatalf("readUpdate = %v, %v, want the update", u, err)
	}
	if _, err := readUpdate(r); err != io.EOF {
		t.Errorf("at the end: %v, want %v", err, io.EOF)
	}

	for name, data := range map[string][]byte{
		"unknown type":   {4},
		"cut cut text":   {3, 0, 0, 0, 0, 0, 0, 2, 'h'},
		"no length":      {3, 0, 0},
		"cut color map":  {1, 0, 0, 5, 0, 2, 1},
		"no color count": {1, 0},
	} {
		if _, err := readUpdate(updateReader(data)); err == nil || err == io.EOF {
			t.Errorf("%v: %v, want an error", name, err)
		}
	}

	// the error shows that this is not a message that the end of the recording cuts
	if _, err := readUpdate(updateReader([]byte{3, 0, 0, 0, 0x7f, 0xff, 0xff, 0xff})); fmt.Sprint(err) != "cut text of 2147483647 bytes" {
		t.Errorf("very long cut text: %v", err)
	}
}

// readUpdate gives io.EOF only between messages. The stop of a recording can cut a message
// at each byte, so readFile gives no error.
func TestReadUpdateCut(t *testing.T) {
	var e tightEncoder
	r := image.Rect(0, 0, 4, 4)
	fill := append(rectHeader(0, 0, 2, 2, TightEncoding), 0x80, 1, 2, 3)
	var data []byte
	ends := map[int]bool{0: true}
	for _, m := range [][]byte{
		fbUpdate(rawRect(0, 0, 2, 2, testColor(1)), rectHeader(0, 0, 4, 4, DesktopSize)),
		{1, 0, 0, 0, 0, 1, 1, 1, 1, 1, 1, 1},
		{2},
		{3, 0, 0, 0, 0, 0, 0, 1, 'x'},
		fbUpdate(fill, e.basic(r, 0, false, nil, make([]byte, 48)), e.basic(r, 1, false, []byte{1, 1, 1, 1, 1, 2, 2, 2}, make([]byte, 4))),
	} {
		data = append(data, m...)
		ends[len(data)] = true
	}

	for n := range len(data) + 1 {
		reader := updateReader(data[:n])
		var err error
		for err == nil {
			_, err = readUpdate(reader)
		}
		if (err == io.EOF) != ends[n] {
			t.Errorf("cut at byte %d of %d: %v, want the end of the recording: %v", n, len(data), err, ends[n])
		}

		var file bytes.Buffer
		zw := gzip.NewWriter(&file)
		fmt.Fprintf(zw, "0 %d\r\n%s\r\n", n, data[:n])
		zw.Close()
		updates, failed, err := readFile(context.Background(), &file)
		if err != nil {
			t.Fatal(err)
		}
		for range updates {
		}
		select {
		case err := <-failed:
			t.Errorf("a recording of %d bytes of %d: %v, want no error", n, len(data), err)
		default:
		}
	}
}

// No recording is a panic. Each rectangle stays inside the limit, and a canvas can show it.
func FuzzReadUpdate(f *testing.F) {
	old := maxUpdatePixels
	maxUpdatePixels = 1 << 12
	f.Cleanup(func() { maxUpdatePixels = old })

	var e tightEncoder
	r := image.Rect(1, 1, 5, 5)
	f.Add(fbUpdate(rectHeader(0, 0, 8, 8, DesktopSize), rawRect(0, 0, 2, 2, testColor(1))))
	f.Add(slices.Concat([]byte{2}, fbUpdate(e.basic(r, 0, true, nil, make([]byte, 48)), e.basic(r, 0, false, []byte{1, 2, 1, 1, 1, 2, 2, 2, 3, 3, 3}, make([]byte, 16)))))
	f.Add(slices.Concat([]byte{3, 0, 0, 0, 0, 0, 0, 1, 'x'}, fbUpdate(e.basic(r, 3, true, []byte{1, 1, 1, 1, 1, 2, 2, 2}, make([]byte, 4)))))
	f.Fuzz(func(t *testing.T, data []byte) {
		reader := updateReader(data)
		canvas := image.NewRGBA(image.Rectangle{})
		for {
			u, err := readUpdate(reader)
			if err != nil {
				return
			}
			for _, r := range u.Rectangles {
				if r.Rect.Max.X > maxRectDim || r.Rect.Max.Y > maxRectDim {
					t.Fatalf("rectangle %v", r.Rect)
				}
				if r.Rect.Max.X > 256 || r.Rect.Max.Y > 256 {
					return // a large canvas is slow
				}
			}
			canvas = applyUpdate(canvas, u)
		}
	})
}

// The reader returns only bytes of the file, and it reaches the end of any file.
func FuzzRecordingReader(f *testing.F) {
	f.Add([]byte("0 5\r\nabcde\r\n10 1\r\nf\r\n"))
	f.Add([]byte("0 0\r\n\r\n-1 -1\r\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		got, _ := io.ReadAll(NewRecordingReader(bufio.NewReader(bytes.NewReader(data))))
		if len(got) > 0 && len(got) >= len(data) {
			t.Errorf("%d bytes from a file of %d", len(got), len(data))
		}
	})
}
