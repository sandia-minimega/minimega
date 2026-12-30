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
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/vnc"
)

const testTimeout = 5 * time.Second

// fakeFBServer accepts one connection, completes an RFB 3.3 handshake, and
// calls answer for each FramebufferUpdateRequest. It sends the bytes that
// answer returns, if there are any. It closes the connection when end is true
// or when the client closes it, and then it closes the returned channel.
func fakeFBServer(t *testing.T, answer func(req *vnc.FramebufferUpdateRequest) (b []byte, end bool)) (string, <-chan struct{}) {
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

		for {
			m, err := vnc.ReadClientMessage(c)
			if err != nil {
				return
			}
			req, ok := m.(*vnc.FramebufferUpdateRequest)
			if !ok {
				continue
			}

			b, end := answer(req)
			if len(b) > 0 {
				if _, err := c.Write(b); err != nil {
					return
				}
			}
			if end {
				return
			}
		}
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

// Rfbplay reads every frame of an fb recording that minimega made.
func TestReadFBRecording(t *testing.T) {
	const fbFrames = 5

	// each frame has pixels with the value of the frame number
	sent := 0
	addr, done := fakeFBServer(t, func(*vnc.FramebufferUpdateRequest) ([]byte, bool) {
		sent++
		return fbUpdate(rawRect(0, 0, 4, 3, color.RGBA{0, 0, uint8(sent), 255})), sent == fbFrames
	})
	path := filepath.Join(t.TempDir(), "fb")

	rec := vnc.NewRecorder()
	if err := rec.RecordFB("vm", addr, path, 0); err != nil {
		t.Fatal(err)
	}

	select {
	case <-done:
	case <-time.After(testTimeout):
		t.Fatal("timeout waiting for the server to send all frames")
	}

	// the recorder reads to EOF after the server closes, then ends the file
	polltest.Until(t, "a complete fb file", func() bool { return gzipComplete(path) })
	if err := rec.StopFB("vm"); err != nil {
		t.Fatalf("StopFB: %v", err)
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	updates, err := readFile(context.Background(), f)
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

// readUpdates returns the updates that path holds. The recording can be in
// progress.
func readUpdates(t *testing.T, path string) []*FramebufferUpdate {
	t.Helper()

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	// the file is empty until the recorder writes the first update
	updates, err := readFile(context.Background(), f)
	if err != nil {
		return nil
	}

	var us []*FramebufferUpdate
	for u := range updates {
		us = append(us, u)
	}
	return us
}

// Rfbplay draws a recording that holds only the changes between two full
// frames, also when the screen size changes.
func TestPlayRecordedChanges(t *testing.T) {
	const anyRequest = -1
	red, green, blue := color.RGBA{255, 0, 0, 255}, color.RGBA{0, 255, 0, 255}, color.RGBA{0, 0, 255, 255}

	// the server sends b for the first request that matches incremental
	phases := []struct {
		incremental int
		b           []byte
	}{
		{0, fbUpdate(rawRect(0, 0, 8, 6, red))},
		{1, fbUpdate(rawRect(3, 2, 2, 2, green))},
		{anyRequest, fbUpdate(rectHeader(0, 0, 16, 10, DesktopSize))},
		{0, fbUpdate(rawRect(0, 0, 16, 10, blue))},
	}
	phase := 0
	addr, done := fakeFBServer(t, func(req *vnc.FramebufferUpdateRequest) ([]byte, bool) {
		if phase == len(phases) {
			return nil, false
		}
		p := phases[phase]
		if p.incremental != anyRequest && p.incremental != int(req.Incremental) {
			return nil, false
		}
		phase++
		return p.b, false
	})
	path := filepath.Join(t.TempDir(), "fb")

	rec := vnc.NewRecorder()
	if err := rec.RecordFB("vm", addr, path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rec.Clear)

	polltest.Until(t, "4 updates in the fb file", func() bool { return len(readUpdates(t, path)) == 4 })
	if err := rec.StopFB("vm"); err != nil {
		t.Fatalf("StopFB: %v", err)
	}
	wait(t, done, "the server")

	updates := readUpdates(t, path)
	if len(updates) != 5 {
		t.Fatalf("read %d updates, want 4 and the stop marker", len(updates))
	}
	if marker, last := updates[4], updates[3]; len(marker.Rectangles) != 0 || marker.Elapsed < last.Elapsed {
		t.Errorf("last update has %d rectangles at %v, want 0 rectangles at %v or later", len(marker.Rectangles), marker.Elapsed, last.Elapsed)
	}

	small, large := image.Rect(0, 0, 8, 6), image.Rect(0, 0, 16, 10)
	want := []struct {
		bounds image.Rectangle
		pixels map[image.Point]color.RGBA
	}{
		{small, map[image.Point]color.RGBA{{X: 0, Y: 0}: red, {X: 3, Y: 2}: red}},
		{small, map[image.Point]color.RGBA{{X: 0, Y: 0}: red, {X: 3, Y: 2}: green}},
		{large, map[image.Point]color.RGBA{{X: 0, Y: 0}: red, {X: 3, Y: 2}: green}},
		{large, map[image.Point]color.RGBA{{X: 0, Y: 0}: blue, {X: 15, Y: 9}: blue}},
		{large, map[image.Point]color.RGBA{{X: 0, Y: 0}: blue, {X: 15, Y: 9}: blue}},
	}
	canvas := image.NewRGBA(image.Rectangle{})
	for i, u := range updates {
		canvas = applyUpdate(canvas, u)
		if canvas.Rect != want[i].bounds {
			t.Errorf("canvas after update %d = %v, want %v", i+1, canvas.Rect, want[i].bounds)
		}
		for p, c := range want[i].pixels {
			if got := canvas.RGBAAt(p.X, p.Y); got != c {
				t.Errorf("pixel %v after update %d = %v, want %v", p, i+1, got, c)
			}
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
		return append(rectHeader(x, y, w, h, TightEncoding), 0x80, 1, 2, 3, 0)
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
