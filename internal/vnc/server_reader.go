// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package vnc

import (
	"encoding/binary"
	"fmt"
	"io"
	"slices"
)

const (
	// maxServerMessage is the size of the largest FramebufferUpdate that the
	// reader accepts: 8192 x 8192 pixels, the limit of rfbplay, plus 1 MiB for
	// the rectangle headers.
	maxServerMessage = 8192*8192*4 + 1<<20

	// maxKeptBuffer is the largest buffer that the reader keeps for the next
	// message.
	maxKeptBuffer = 1 << 20
)

// serverReader frames server-to-client messages with the encodings and the
// pixel format that Dial asks for. It keeps the bytes of a FramebufferUpdate
// and skips the body of each other message.
type serverReader struct {
	r   io.Reader
	buf []byte

	// resized is true when the last message has a DesktopSize rectangle.
	// width and height are the new size.
	resized       bool
	width, height uint16
}

// readType waits for the next message and returns its type. It returns io.EOF
// only when r ends before the first byte of a message.
func (sr *serverReader) readType() (uint8, error) {
	if cap(sr.buf) > maxKeptBuffer {
		sr.buf = nil
	}
	sr.buf = sr.buf[:0]
	sr.resized = false

	b, err := sr.read(1)
	if err != nil {
		return 0, err
	}

	return b[0], nil
}

// readBody reads the rest of a message of type msgType. It returns the bytes
// of a FramebufferUpdate, with the type, and nil for each other message. The
// bytes are valid until the next readType.
func (sr *serverReader) readBody(msgType uint8) ([]byte, error) {
	be := binary.BigEndian

	switch msgType {
	case TypeFramebufferUpdate:
		b, err := sr.read(3)
		if err != nil {
			return nil, err
		}

		for n := be.Uint16(b[1:]); n > 0; n-- {
			if err := sr.readRect(); err != nil {
				return nil, err
			}
		}

		return sr.buf, nil
	case TypeSetColorMapEntries:
		b, err := sr.read(5)
		if err != nil {
			return nil, err
		}

		return nil, sr.skip(6 * int64(be.Uint16(b[3:])))
	case TypeBell:
		return nil, nil
	case TypeServerCutText:
		b, err := sr.read(7)
		if err != nil {
			return nil, err
		}

		return nil, sr.skip(int64(be.Uint32(b[3:])))
	}

	return nil, fmt.Errorf("unhandled message type: %v", msgType)
}

func (sr *serverReader) readRect() error {
	be := binary.BigEndian

	b, err := sr.read(12)
	if err != nil {
		return err
	}
	w, h := be.Uint16(b[4:]), be.Uint16(b[6:])

	switch enc := int32(be.Uint32(b[8:])); enc {
	case RawEncoding:
		_, err := sr.read(int(w) * int(h) * int(clientFormat.BitsPerPixel/8))
		return err
	case DesktopSizePseudoEncoding:
		sr.resized, sr.width, sr.height = true, w, h
		return nil
	default:
		return fmt.Errorf("unaccepted encoding: %d", enc)
	}
}

// desktopSizeRect returns a DesktopSize rectangle.
func desktopSizeRect(w, h uint16) []byte {
	be := binary.BigEndian
	enc := int32(DesktopSizePseudoEncoding)

	b := make([]byte, 4, 12)
	b = be.AppendUint16(b, w)
	b = be.AppendUint16(b, h)
	return be.AppendUint32(b, uint32(enc))
}

// prependRect returns a copy of the FramebufferUpdate msg with rect before its
// rectangles.
func prependRect(msg, rect []byte) []byte {
	be := binary.BigEndian

	b := slices.Concat(msg[:4], rect, msg[4:])
	be.PutUint16(b[2:], be.Uint16(msg[2:])+1)
	return b
}

// read appends n bytes from the stream to buf and returns them.
func (sr *serverReader) read(n int) ([]byte, error) {
	start := len(sr.buf)
	if n > maxServerMessage-start {
		return nil, fmt.Errorf("server message has more than %d bytes", maxServerMessage)
	}

	sr.buf = slices.Grow(sr.buf, n)[:start+n]
	if _, err := io.ReadFull(sr.r, sr.buf[start:]); err != nil {
		if err == io.EOF && start > 0 {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}

	return sr.buf[start:], nil
}

// skip reads and drops n bytes.
func (sr *serverReader) skip(n int64) error {
	_, err := io.CopyN(io.Discard, sr.r, n)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}

	return err
}
