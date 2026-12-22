// Copyright 2019-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package vnc

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStringParse(t *testing.T) {
	vals := []fmt.Stringer{
		&KeyEvent{
			DownFlag: 0, Key: 0xff08,
		},
		&KeyEvent{
			DownFlag: 1, Key: 0x0030,
		},
		&KeyEvent{
			DownFlag: 1, Key: 0x0041,
		},
		&KeyEvent{
			DownFlag: 1, Key: 0xffe1,
		},
		&PointerEvent{
			ButtonMask: 0, XPosition: 100, YPosition: 200,
		},
		&PointerEvent{
			ButtonMask: 0, XPosition: 105, YPosition: 200,
		},
		&PointerEvent{
			ButtonMask: 1, XPosition: 105, YPosition: 205,
		},
	}

	for _, want := range vals {
		got, err := parseEvent(want.String())

		if err != nil {
			t.Errorf("parse failed -- %v", err)
			continue
		}

		if s := got.(fmt.Stringer).String(); s != want.String() {
			t.Errorf("parse %q gives %q", want.String(), s)
		}

		var gotWire, wantWire bytes.Buffer
		if err := got.(Event).Write(&gotWire); err != nil {
			t.Fatal(err)
		}
		if err := want.(Event).Write(&wantWire); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotWire.Bytes(), wantWire.Bytes()) {
			t.Errorf("%v: wire bytes = %x, want %x", want, gotWire.Bytes(), wantWire.Bytes())
		}
	}
}

// A 9-bit PointerEvent mask parses with bit size 16, and playback sends
// mask & 0x7f in a 6-byte PointerEvent.
func TestParsePointerEventMask(t *testing.T) {
	tests := []struct {
		line string
		wire []byte
	}{
		{"PointerEvent,0,1,2", []byte{TypePointerEvent, 0x00, 0, 1, 0, 2}},
		{"PointerEvent,127,1,2", []byte{TypePointerEvent, 0x7f, 0, 1, 0, 2}},
		{"PointerEvent,129,3,4", []byte{TypePointerEvent, 0x01, 0, 3, 0, 4}},
		{"PointerEvent,256,5,6", []byte{TypePointerEvent, 0x00, 0, 5, 0, 6}},
		{"PointerEvent,511,65535,0", []byte{TypePointerEvent, 0x7f, 0xff, 0xff, 0, 0}},
	}

	for _, tt := range tests {
		e, err := parseEvent(tt.line)
		if err != nil {
			t.Errorf("parse %q: %v", tt.line, err)
			continue
		}
		if s := e.(fmt.Stringer).String(); s != tt.line {
			t.Errorf("parse %q gives %q", tt.line, s)
		}

		var b bytes.Buffer
		if err := e.(Event).Write(&b); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(b.Bytes(), tt.wire) {
			t.Errorf("%q: wire bytes = %x, want %x", tt.line, b.Bytes(), tt.wire)
		}
	}

	if _, err := parseEvent("PointerEvent,65536,1,2"); err == nil {
		t.Error("parse of a 17-bit mask gave no error")
	}
}

// ClickIt and ClickItEvent parse as a click. WaitForIt does not click. The
// source of a base64 template is cut to 32 characters.
func TestParseClickIt(t *testing.T) {
	tmpl := b64PNG(t, noiseImage(3, 2, 1))

	for name, click := range map[string]bool{"ClickIt": true, "ClickItEvent": true, "WaitForIt": false} {
		e, err := parseEvent(name + ",2s," + tmpl)
		if err != nil {
			t.Errorf("parse %v: %v", name, err)
			continue
		}
		w, ok := e.(*WaitForItEvent)
		if !ok {
			t.Errorf("parse %v gives %T", name, e)
			continue
		}
		if w.Click != click || w.Timeout != 2*time.Second || w.Template.Bounds() != image.Rect(0, 0, 3, 2) {
			t.Errorf("parse %v = click %v, timeout %v, bounds %v", name, w.Click, w.Timeout, w.Template.Bounds())
		}
		if want := tmpl[:29] + "..."; w.Source != want {
			t.Errorf("parse %v = source %q, want %q", name, w.Source, want)
		}
	}
}

// A template path that is also valid base64 opens the file first.
func TestParseTemplatePathFirst(t *testing.T) {
	t.Chdir(t.TempDir())

	var b bytes.Buffer
	if err := png.Encode(&b, noiseImage(5, 4, 2)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("abcd", b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	e, err := parseEvent("WaitForIt,1s,abcd")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	w := e.(*WaitForItEvent)
	if w.Template.Bounds() != image.Rect(0, 0, 5, 4) || w.Source != "abcd" {
		t.Errorf("template %v from %q, want 5x4 from abcd", w.Template.Bounds(), w.Source)
	}

	if _, err := parseEvent("WaitForIt,1s,missing.png"); err == nil || !strings.Contains(err.Error(), "missing.png") {
		t.Errorf("parse of a missing file: %v, want an error that names the file", err)
	}
}

// pngHeader returns a PNG whose header has the size w x h, with the pixels of
// a 2x2 image.
func pngHeader(t *testing.T, w, h uint32) []byte {
	t.Helper()

	b, err := base64.StdEncoding.DecodeString(b64PNG(t, noiseImage(2, 2, 1)))
	if err != nil {
		t.Fatal(err)
	}
	binary.BigEndian.PutUint32(b[16:], w)
	binary.BigEndian.PutUint32(b[20:], h)
	binary.BigEndian.PutUint32(b[29:], crc32.ChecksumIEEE(b[12:29]))

	return b
}

// jpegHeader returns a JPEG whose header has the size w x h, with the pixels
// of a 2x2 image.
func jpegHeader(t *testing.T, w, h uint16) []byte {
	t.Helper()

	var b bytes.Buffer
	if err := jpeg.Encode(&b, noiseImage(2, 2, 1), nil); err != nil {
		t.Fatal(err)
	}
	// the size comes after the SOF0 marker, the length, and the precision
	i := bytes.Index(b.Bytes(), []byte{0xff, 0xc0})
	if i < 0 {
		t.Fatal("JPEG has no SOF0 marker")
	}
	binary.BigEndian.PutUint16(b.Bytes()[i+5:], h)
	binary.BigEndian.PutUint16(b.Bytes()[i+7:], w)

	return b.Bytes()
}

// A template at the limit of the width, the height, or the pixels decodes.
func TestDecodeTemplateLimit(t *testing.T) {
	enc := png.Encoder{CompressionLevel: png.NoCompression}

	for _, size := range []image.Point{{65535, 1}, {1, 65535}, {4096, 4096}} {
		var b bytes.Buffer
		if err := enc.Encode(&b, image.NewGray(image.Rectangle{Max: size})); err != nil {
			t.Fatal(err)
		}

		img, err := decodeTemplate(b.Bytes())
		if err != nil {
			t.Errorf("template of %v: %v", size, err)
			continue
		}
		if got := img.Bounds().Size(); got != size {
			t.Errorf("template of %v decodes as %v", size, got)
		}
	}
}

// parseEvent names what is wrong in a line.
func TestParseEventErrors(t *testing.T) {
	dir := t.TempDir()
	text := filepath.Join(dir, "text.png")
	if err := os.WriteFile(text, []byte("not an image"), 0o600); err != nil {
		t.Fatal(err)
	}

	wait := func(b []byte) string { return "WaitForIt,1s," + base64.StdEncoding.EncodeToString(b) }

	tests := []struct{ name, line, want string }{
		{"key values", "KeyEvent,true", "expected 2 values for KeyEvent, got 1"},
		{"pointer values", "PointerEvent,1,2,3,4", "expected 3 values for PointerEvent, got 4"},
		{"load values", "LoadFile", "expected 1 values for LoadFile, got 0"},
		{"wait values", "WaitForIt,1s", "expected 2 values for WaitForIt, got 1"},
		{"click values", "ClickIt,1s,a,b", "expected 2 values for ClickIt, got 3"},
		{"bool", "KeyEvent,down,a", `invalid KeyEvent: strconv.ParseBool: parsing "down"`},
		{"key", "KeyEvent,true,NoSuchKey", "unknown key: `NoSuchKey`"},
		{"mask", "PointerEvent,m,1,2", `invalid PointerEvent: strconv.ParseUint: parsing "m"`},
		{"x", "PointerEvent,0,x,2", `invalid PointerEvent: strconv.ParseUint: parsing "x"`},
		{"y", "PointerEvent,0,1,65536", `invalid PointerEvent: strconv.ParseUint: parsing "65536"`},
		{"timeout", "ClickIt,soon,abcd", "invalid timeout for ClickIt"},
		{"template folder", "WaitForIt,1s," + dir, "is a directory"},
		{"template file", "WaitForIt,1s," + text, "template " + text + ": image: unknown format"},
		{"template base64", "WaitForIt,1s,abcd", "base64 template: image: unknown format"},
		{"template size", wait(pngHeader(t, 4097, 4096)), "image size 4097x4096 is not supported"},
		{"template width", wait(pngHeader(t, 65536, 1)), "image size 65536x1 is not supported"},
		{"template height", wait(pngHeader(t, 1, 65536)), "image size 1x65536 is not supported"},
		{"template with no width", wait(jpegHeader(t, 0, 2)), "image size 0x2 is not supported"},
		{"template with no height", wait(jpegHeader(t, 2, 0)), "image size 2x0 is not supported"},
		{"event", "Scroll,1", "invalid event specified"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, err := parseEvent(tt.line)
			if e != nil || err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("parseEvent = %#v, %v; want an error with %q", e, err, tt.want)
			}
		})
	}
}

// GetDuration parses each delta as a duration and skips comments.
func TestGetDuration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "steps.kb")
	lines := "1s:KeyEvent,true,a\n500ms:KeyEvent,false,a\n#: comment: with a colon\n# another: comment\n250000000:KeyEvent,true,b\n\n"
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	if d := getDuration(f); d != 1750*time.Millisecond {
		t.Errorf("getDuration = %v, want 1.75s", d)
	}
	if off, _ := f.Seek(0, io.SeekCurrent); off != 0 {
		t.Errorf("file offset after getDuration = %d, want 0", off)
	}
}

// The kb parser does not panic on any line.
func FuzzParseEvent(f *testing.F) {
	tmpl := b64PNG(f, noiseImage(2, 2, 1))
	for _, s := range []string{
		"KeyEvent,true,a", "KeyEvent,false,U+1F600", "KeyEvent,1,Shift_L", "KeyEvent,true",
		"PointerEvent,511,65535,0", "PointerEvent,65536,1,2", "PointerEvent,-1,0,0",
		"LoadFile,foo.kb", "LoadFile,",
		"WaitForIt,1s," + tmpl, "ClickIt,10ms," + tmpl, "ClickItEvent,1000," + tmpl,
		"WaitForIt,1s,abcd", "ClickIt,x,y", "WaitForIt,1s,iVBORw0KGgo=",
		"", ",", "KeyEvent,,", "Bogus,1,2",
	} {
		f.Add(s)
	}

	// A relative template path names a file in an empty directory.
	f.Chdir(f.TempDir())

	f.Fuzz(func(t *testing.T, line string) {
		// Do not open a file outside that directory. No base64 template
		// contains "..", and few start with "/".
		if fields := strings.Split(line, ","); len(fields) == 3 &&
			(strings.HasPrefix(fields[2], "/") || strings.Contains(fields[2], "..")) {
			return
		}

		e, err := parseEvent(line)
		if err != nil {
			return
		}

		if s, ok := e.(fmt.Stringer); ok {
			again, err := parseEvent(s.String())
			if err != nil {
				t.Fatalf("parse %q gives %q, which does not parse: %v", line, s, err)
			}
			if got := again.(fmt.Stringer).String(); got != s.String() {
				t.Fatalf("parse %q gives %q, then %q", line, s, got)
			}
		}
	})
}
