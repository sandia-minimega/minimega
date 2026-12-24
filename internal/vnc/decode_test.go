// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package vnc

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

// The decoder gives pixel data only for Raw rectangles, and a DesktopSize
// rectangle changes the size of the connection.
func TestDecodePseudoRectangles(t *testing.T) {
	reply := fbUpdate(
		rect(0, 0, 800, 600, DesktopSizePseudoEncoding),
		rawRect(0, 0, 2, 2, 0x00ff0000),
	)
	reply = append(reply, TypeBell)

	f := &fakeRFB{width: 640, height: 480, pf: clientFormat}
	f.handle = func(c net.Conn, m ClientMessage) error {
		if _, ok := m.(*SetEncodings); ok {
			_, err := c.Write(reply)
			return err
		}
		return nil
	}

	c, err := Dial(f.listen(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })

	msg, err := c.ReadMessage()
	if err != nil {
		t.Fatalf("read update: %v", err)
	}
	u, ok := msg.(*FramebufferUpdate)
	if !ok || len(u.Rectangles) != 2 {
		t.Fatalf("message = %#v, want an update with 2 rectangles", msg)
	}

	if r := u.Rectangles[0]; r.EncodingType != DesktopSizePseudoEncoding || r.RGBA != nil {
		t.Errorf("rectangle 0: encoding %d, has pixels %v; want DesktopSize and no pixels", r.EncodingType, r.RGBA != nil)
	}
	if r := u.Rectangles[1]; r.RGBA == nil || r.RGBA.Rect != image.Rect(0, 0, 2, 2) {
		t.Errorf("raw rectangle = %#v, want pixels at (0,0)-(2,2)", r)
	} else if px := r.RGBAAt(1, 1); px.R != 0xff || px.G != 0 || px.B != 0 {
		t.Errorf("raw pixel = %v, want red", px)
	}

	if w, h := c.size(); w != 800 || h != 600 {
		t.Errorf("size = %dx%d, want 800x600", w, h)
	}

	msg, err = c.ReadMessage()
	if err != nil {
		t.Fatalf("read bell: %v", err)
	}
	if _, ok := msg.(*Bell); !ok {
		t.Fatalf("message = %#v, want Bell", msg)
	}
}

// A Raw rectangle outside the desktop gives an error before the decoder
// allocates its pixels.
func TestDecodeRectOutsideDesktop(t *testing.T) {
	tests := []struct {
		name string
		rect []byte
	}{
		{"wide", rawRect(0, 0, 5, 1, 0)},
		{"tall", rawRect(0, 0, 1, 5, 0)},
		{"offset", rawRect(3, 3, 2, 1, 0)},
		{"huge", rect(0, 0, 0xffff, 0xffff, RawEncoding)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reply := append(fbUpdate(tt.rect), TypeBell)

			f := &fakeRFB{width: 4, height: 4, pf: clientFormat}
			f.handle = func(c net.Conn, m ClientMessage) error {
				if _, ok := m.(*SetEncodings); ok {
					_, err := c.Write(reply)
					return err
				}
				return nil
			}

			c, err := Dial(f.listen(t))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { c.Close() })

			msg, err := c.ReadMessage()
			if err == nil || !strings.Contains(err.Error(), "outside the 4 x 4 desktop") {
				t.Fatalf("ReadMessage = %#v, %v; want an outside the desktop error", msg, err)
			}
		})
	}
}

// countingConn counts the Read calls of a net.Conn.
type countingConn struct {
	net.Conn
	reads atomic.Int32
}

func (c *countingConn) Read(b []byte) (int, error) {
	c.reads.Add(1)
	return c.Conn.Read(b)
}

// The decoder reads the pixels through a buffer, not one pixel for each
// Read call.
func TestDecodeBufferedReads(t *testing.T) {
	const w, h = 64, 64
	reply := fbUpdate(rawRect(0, 0, w, h, 0x00ff0000))

	f := &fakeRFB{width: w, height: h, pf: clientFormat}
	f.handle = func(c net.Conn, m ClientMessage) error {
		if _, ok := m.(*SetEncodings); ok {
			_, err := c.Write(reply)
			return err
		}
		return nil
	}

	client, server := net.Pipe()
	served := make(chan struct{})
	go func() {
		defer close(served)
		defer server.Close()
		_ = f.serve(server)
	}()
	t.Cleanup(func() {
		client.Close()
		<-served
	})

	cc := &countingConn{Conn: client}
	c, err := newConn(cc, time.Now().Add(testTimeout))
	if err != nil {
		t.Fatal(err)
	}

	cc.reads.Store(0)
	msg, err := c.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if u, ok := msg.(*FramebufferUpdate); !ok || len(u.Rectangles) != 1 || u.Rectangles[0].RGBAAt(w-1, h-1).R != 0xff {
		t.Fatalf("message = %#v, want one red rectangle", msg)
	}
	if n := cc.reads.Load(); n > 64 {
		t.Errorf("%d Read calls for %d pixels, want at most 64", n, w*h)
	}
}

// A ServerCutText above maxCutText gives an error before the decoder
// allocates the text. A ServerCutText at the limit is read.
func TestDecodeServerCutTextLimit(t *testing.T) {
	cutText := func(n uint32) []byte {
		return binary.BigEndian.AppendUint32([]byte{TypeServerCutText, 0, 0, 0}, n)
	}
	atLimit := append(cutText(maxCutText), make([]byte, maxCutText)...)

	f := &fakeRFB{width: 4, height: 4, pf: clientFormat}
	f.handle = func(c net.Conn, m ClientMessage) error {
		if _, ok := m.(*SetEncodings); ok {
			_, err := c.Write(append(atLimit, cutText(maxCutText+1)...))
			return err
		}
		return nil
	}

	c, err := Dial(f.listen(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })

	err = within(t, "read", func() error {
		msg, err := c.ReadMessage()
		if err != nil {
			return err
		}
		if ct, ok := msg.(*ServerCutText); !ok || len(ct.Text) != maxCutText {
			return fmt.Errorf("message = %T, want ServerCutText with %d bytes", msg, maxCutText)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("read cut text at the limit: %v", err)
	}

	err = within(t, "read", func() error {
		_, err := c.ReadMessage()
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("read cut text above the limit = %v, want a limit error", err)
	}
}

// bytesConn returns a Conn that reads the server stream b, with a desktop of
// w x h.
func bytesConn(b []byte, w, h uint16) *Conn {
	return &Conn{
		r:  bufio.NewReader(bytes.NewReader(b)),
		s:  Server{Width: w, Height: h},
		pf: clientFormat,
	}
}

// The decoder allocated each Raw rectangle that fits the desktop, so a server
// with a large desktop could make it allocate 17 GB.
func TestDecodeUpdatePixelLimit(t *testing.T) {
	tests := []struct {
		name  string
		limit int
		rects [][]byte
		want  string // empty means no error
	}{
		{"8K limit", maxUpdatePixels, [][]byte{rect(0, 0, 8192, 8193, RawEncoding)}, "raw rectangle 8192 x 8193 is above the limit of 67108864 pixels"},
		{"largest QEMU screen", maxUpdatePixels, [][]byte{rect(0, 0, 5120, 2160, RawEncoding)}, "error reading pixel row 0"},
		{"at the limit", 12, [][]byte{rawRect(0, 0, 3, 4, 0)}, ""},
		{"sum above the limit", 12, [][]byte{rawRect(0, 0, 2, 4, 0), rawRect(2, 0, 2, 4, 0)}, "raw rectangle 2 x 4 is above the limit of 12 pixels"},
		{"desktop size is not counted", 12, [][]byte{rect(0, 0, 4, 4, DesktopSizePseudoEncoding), rawRect(0, 0, 2, 2, 0)}, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			old := maxUpdatePixels
			maxUpdatePixels = tt.limit
			t.Cleanup(func() { maxUpdatePixels = old })

			msg, err := bytesConn(fbUpdate(tt.rects...), 0xffff, 0xffff).ReadMessage()
			if tt.want != "" {
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("ReadMessage error = %v, want %q", err, tt.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if u, ok := msg.(*FramebufferUpdate); !ok || len(u.Rectangles) != len(tt.rects) {
				t.Fatalf("message = %#v, want %d rectangles", msg, len(tt.rects))
			}
		})
	}
}

// The decoder took a Tight rectangle as read and left its pixels in the
// stream.
func TestReadMessageErrors(t *testing.T) {
	tests := []struct {
		name string
		in   []byte
		want string
	}{
		{"unknown message", []byte{9}, "unhandled message type: 9"},
		{"unknown encoding", fbUpdate(rect(0, 0, 2, 2, 99)), "unaccepted encoding: 99"},
		{"tight", fbUpdate(rect(0, 0, 2, 2, TightEncoding)), "unaccepted encoding: 7"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg, err := bytesConn(tt.in, 4, 4).ReadMessage()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ReadMessage = %#v, %v; want an error with %q", msg, err, tt.want)
			}
		})
	}
}

type streamField struct {
	b    []byte
	want string // error when the stream ends in the field
}

type serverMessage struct {
	name   string
	fields []streamField
	msg    any
}

func (m serverMessage) stream() []byte {
	var b []byte
	for _, f := range m.fields {
		b = append(b, f.b...)
	}
	return b
}

func serverMessages() []serverMessage {
	img := image.NewRGBA(image.Rect(1, 1, 3, 3))
	img.SetRGBA(1, 1, color.RGBA{0x11, 0x22, 0x33, 0xff})
	img.SetRGBA(2, 1, color.RGBA{0x44, 0x55, 0x66, 0xff})
	img.SetRGBA(1, 2, color.RGBA{0x77, 0x88, 0x99, 0xff})
	img.SetRGBA(2, 2, color.RGBA{0xaa, 0xbb, 0xcc, 0xff})

	return []serverMessage{
		{
			"update",
			[]streamField{
				{[]byte{TypeFramebufferUpdate}, "message type"},
				{[]byte{0}, "padding"},
				{[]byte{0, 1}, "num rectangles"},
				{[]byte{0, 1}, "rect X pos"},
				{[]byte{0, 1}, "rect Y pos"},
				{[]byte{0, 2}, "rect width"},
				{[]byte{0, 2}, "rect height"},
				{[]byte{0, 0, 0, RawEncoding}, "rect encoding type"},
				{[]byte{0x33, 0x22, 0x11, 0, 0x66, 0x55, 0x44, 0}, "pixel row 1"},
				{[]byte{0x99, 0x88, 0x77, 0, 0xcc, 0xbb, 0xaa, 0}, "pixel row 2"},
			},
			&FramebufferUpdate{NumRectangles: 1, Rectangles: []*Rectangle{
				{X: 1, Y: 1, Width: 2, Height: 2, EncodingType: RawEncoding, RGBA: img},
			}},
		},
		{
			"color map",
			[]streamField{
				{[]byte{TypeSetColorMapEntries}, "message type"},
				{[]byte{0}, "padding"},
				{[]byte{0, 7}, "first color"},
				{[]byte{0, 2}, "num colors"},
				{[]byte{0, 1, 0, 2, 0, 3, 0, 4, 0, 5, 0, 6}, "read colors"},
			},
			&SetColorMapEntries{FirstColor: 7, NumColors: 2, Colors: []Color{{1, 2, 3}, {4, 5, 6}}},
		},
		{
			"cut text",
			[]streamField{
				{[]byte{TypeServerCutText}, "message type"},
				{[]byte{0, 0, 0}, "padding"},
				{[]byte{0, 0, 0, 3}, "cut text length"},
				{[]byte("abc"), "decode cut text:"},
			},
			&ServerCutText{Length: 3, Text: []byte("abc")},
		},
	}
}

// ReadMessage decodes each field of a message, and names the field in which
// the stream ends.
func TestReadMessageTruncated(t *testing.T) {
	for _, tt := range serverMessages() {
		t.Run(tt.name, func(t *testing.T) {
			stream := tt.stream()

			msg, err := bytesConn(stream, 4, 4).ReadMessage()
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tt.msg, msg); diff != "" {
				t.Errorf("message (-want +got):\n%s", diff)
			}

			n := 0
			for _, f := range tt.fields {
				for range f.b {
					msg, err := bytesConn(stream[:n], 4, 4).ReadMessage()
					if msg != nil || err == nil || !strings.Contains(err.Error(), f.want) {
						t.Errorf("%d bytes: ReadMessage = %#v, %v; want an error with %q", n, msg, err, f.want)
					}
					n++
				}
			}
		})
	}
}

// The client does not panic on any server stream, and it limits what the
// server can make it allocate.
func FuzzServerStream(f *testing.F) {
	old := maxUpdatePixels
	maxUpdatePixels = 1 << 16
	f.Cleanup(func() { maxUpdatePixels = old })

	hello := serverHello(4, 4)
	huge := serverHello(0xffff, 0xffff)
	raw := rawRect(0, 0, 2, 2, 0x00ff0000)

	f.Add(serverRefusal())
	f.Add(hello)
	for _, m := range serverMessages() {
		f.Add(append(bytes.Clone(hello), m.stream()...))
	}
	many := make([][]byte, 4096)
	for i := range many {
		many[i] = rect(0, 0, 0xffff, 0xffff, RawEncoding)
	}
	for _, update := range [][]byte{
		fbUpdate(rect(0, 0, 0xffff, 0xffff, RawEncoding)),
		fbUpdate(many...),
		{TypeFramebufferUpdate, 0, 0xff, 0xff},
	} {
		f.Add(append(bytes.Clone(huge), update...))
	}
	for _, update := range [][]byte{
		fbUpdate(rect(0, 0, 0, 0, DesktopSizePseudoEncoding), raw),
		fbUpdate(rect(0, 0, 0xffff, 0xffff, DesktopSizePseudoEncoding), raw),
		fbUpdate(rect(0, 0, 0, 5, RawEncoding)),
		fbUpdate(rect(0, 0, 0, 4, RawEncoding)),
		fbUpdate(rect(0, 0, 2, 2, TightEncoding)),
	} {
		f.Add(append(bytes.Clone(hello), update...))
	}

	f.Fuzz(func(t *testing.T, in []byte) {
		sc := &scriptConn{r: bytes.NewReader(in)}
		c, err := newConn(sc, time.Now().Add(testTimeout))
		if err != nil {
			if sc.closed != 1 {
				t.Fatalf("connection closed %d times after a failed handshake, want 1", sc.closed)
			}
			return
		}

		for {
			msg, err := c.ReadMessage()
			if err != nil {
				return
			}

			switch msg := msg.(type) {
			case *FramebufferUpdate:
				pixels := 0
				for _, r := range msg.Rectangles {
					if r.RGBA == nil {
						continue
					}
					n := int(r.Width) * int(r.Height)
					if len(r.Pix) != 4*n {
						t.Fatalf("rectangle %d x %d has %d bytes of pixels, want %d", r.Width, r.Height, len(r.Pix), 4*n)
					}
					pixels += n
				}
				if pixels > maxUpdatePixels {
					t.Fatalf("update has %d pixels, limit is %d", pixels, maxUpdatePixels)
				}
			case *ServerCutText:
				if len(msg.Text) > maxCutText {
					t.Fatalf("cut text has %d bytes, limit is %d", len(msg.Text), maxCutText)
				}
			}
		}
	})
}
