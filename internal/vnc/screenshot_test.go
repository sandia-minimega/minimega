// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package vnc

import (
	"encoding/binary"
	"image/color"
	"net"
	"testing"
)

func TestScreenshotDrawsOffsetRectangle(t *testing.T) {
	server := fakeRFB{
		width: 2, height: 2, pf: clientFormat,
		handle: func(conn net.Conn, message ClientMessage) error {
			if _, ok := message.(*FramebufferUpdateRequest); !ok {
				return nil
			}
			// Raw red pixel at (1, 1), using the negotiated little-endian format.
			packet := struct {
				Type, Padding       byte
				Count               uint16
				X, Y, Width, Height uint16
				Encoding            int32
				Pixel               [4]byte
			}{0, 0, 1, 1, 1, 1, 1, RawEncoding, [4]byte{0, 0, 255, 0}}
			return binary.Write(conn, binary.BigEndian, packet)
		},
	}
	frame, err := Screenshot(server.listen(t))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := frame.At(1, 1), (color.RGBA{R: 255, A: 255}); got != want {
		t.Errorf("pixel at (1, 1) = %v, want %v", got, want)
	}
}
