// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"io"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

const (
	RawEncoding   = 0
	TightEncoding = 7
	DesktopSize   = -223
)

func DecodeRawEncoding(buf io.Reader, rect *Rectangle) error {
	for y := rect.Rect.Min.Y; y < rect.Rect.Max.Y; y++ {
		for x := rect.Rect.Min.X; x < rect.Rect.Max.X; x++ {
			pixel, err := ReadPixel(buf)
			if err != nil {
				log.Debug("error reading pixel %d, %d", x, y)
				return err
			}
			rect.Set(x, y, pixel)
		}
	}

	return nil
}

func DecodeDesktopSizeEncoding(buf io.Reader, rect *Rectangle) error {
	log.Debug("new desktop size: %d x %d", rect.Rect.Dx(), rect.Rect.Dy())

	return nil
}

// tightStream is a zlib stream of the Tight encoding. It continues across
// rectangles and updates until the server resets it.
type tightStream struct {
	data bytes.Buffer // compressed
	zlib io.Reader    // reads data, nil after a reset
}

// maxTightRest is the most compressed data that can remain after a rectangle:
// the server's flush leaves a few bytes, which belong to the stream.
const maxTightRest = 64

// next reads the compressed data of the next rectangle from buf, and returns
// the reader of the stream.
func (s *tightStream) next(buf io.Reader) (io.Reader, error) {
	if s.data.Len() > maxTightRest {
		return nil, fmt.Errorf("tight: %d bytes of compressed data are left from the last rectangle", s.data.Len())
	}

	n, err := DecodeCLength(buf)
	if err != nil {
		return nil, err
	}
	if _, err := io.CopyN(&s.data, buf, int64(n)); err != nil {
		return nil, fmt.Errorf("unable to read the compressed data: %w", err)
	}

	if s.zlib == nil {
		if s.zlib, err = zlib.NewReader(&s.data); err != nil {
			return nil, fmt.Errorf("unable to decompress: %w", err)
		}
	}
	return s.zlib, nil
}

// readTPixel reads a TPIXEL, which in the pixel format of rfbplay is one byte
// each of red, green, and blue.
func readTPixel(buf io.Reader) (color.RGBA, error) {
	var b [3]byte
	_, err := io.ReadFull(buf, b[:])
	return color.RGBA{b[0], b[1], b[2], 255}, err
}

// DecodeTightEncoding decodes a rectangle in the Tight encoding of the RFB
// protocol specification (https://github.com/rfbproto/rfbproto).
func DecodeTightEncoding(buf *RecordingReader, rect *Rectangle) error {
	// Read the reset control
	var control byte
	if err := binary.Read(buf, binary.BigEndian, &control); err != nil {
		return errors.New("unable to decode reset control")
	}

	// Figure out whether we need to reset any streams or not
	for i := range buf.tight {
		if control&(1<<i) != 0 {
			log.Debugln("reset stream", i)
			buf.tight[i] = tightStream{}
		}
	}

	switch {
	case control&0x80 == 0:
		return DecodeBasicCompression(buf, control, rect)
	case control&0xf0 == 0x80:
		return DecodeFillCompression(buf, rect)
	case control&0xf0 == 0x90:
		return errors.New("tight: JPEG compression is not implemented")
	default:
		return fmt.Errorf("tight: unknown compression control %#x", control)
	}
}

func DecodeFillCompression(buf io.Reader, rect *Rectangle) error {
	log.Debugln("decoding fill compression")

	pixel, err := readTPixel(buf)
	if err != nil {
		return err
	}
	draw.Draw(rect, rect.Rect, image.NewUniform(pixel), image.Point{}, draw.Src)

	return nil
}

func DecodeBasicCompression(buf *RecordingReader, control byte, rect *Rectangle) error {
	log.Debugln("decoding basic compression")

	// The number of bytes in each row after the filter
	width := rect.Rect.Dx()
	row := width * 3

	var palette []color.RGBA
	if control&0x40 != 0 {
		var filterID byte
		if err := binary.Read(buf, binary.BigEndian, &filterID); err != nil {
			return errors.New("unable to decode filter ID")
		}

		switch filterID {
		case 0: // no filter
		case 1:
			var err error
			if palette, err = readPalette(buf); err != nil {
				return err
			}
			row = width
			if len(palette) == 2 {
				row = (width + 7) / 8
			}
		case 2:
			return errors.New("tight: the gradient filter is not implemented")
		default:
			return fmt.Errorf("tight: unknown filter %d", filterID)
		}
	}

	// Less than 12 bytes are not compressed
	var pixels io.Reader = buf
	if row*rect.Rect.Dy() >= 12 {
		var err error
		if pixels, err = buf.tight[control>>4&0x03].next(buf); err != nil {
			return err
		}
	}

	line := make([]byte, row)
	for y := rect.Rect.Min.Y; y < rect.Rect.Max.Y; y++ {
		if _, err := io.ReadFull(pixels, line); err != nil {
			return fmt.Errorf("unable to read the pixels: %w", err)
		}
		for i := range width {
			var pixel color.RGBA
			if palette == nil {
				pixel = color.RGBA{line[3*i], line[3*i+1], line[3*i+2], 255}
			} else {
				var k byte
				if len(palette) == 2 {
					// The leftmost pixel is the most significant bit
					k = line[i/8] >> (7 - i%8) & 1
				} else {
					k = line[i]
				}
				if int(k) >= len(palette) {
					return fmt.Errorf("tight: color %d of a palette of %d", k, len(palette))
				}
				pixel = palette[k]
			}
			rect.SetRGBA(rect.Rect.Min.X+i, y, pixel)
		}
	}

	return nil
}

// readPalette reads the palette of a palette filter: one byte with the number
// of colors minus 1, then the colors.
func readPalette(buf io.Reader) ([]color.RGBA, error) {
	var n byte
	if err := binary.Read(buf, binary.BigEndian, &n); err != nil {
		return nil, errors.New("unable to decode palette filter number of colors")
	}

	palette := make([]color.RGBA, int(n)+1)
	for i := range palette {
		var err error
		if palette[i], err = readTPixel(buf); err != nil {
			return nil, err
		}
	}
	return palette, nil
}

// DecodeCLength reads a length of 1 to 3 bytes. The first two have 7 bits each,
// and the third has 8.
func DecodeCLength(buf io.Reader) (uint, error) {
	var res uint
	for i := range 3 {
		var b byte
		if err := binary.Read(buf, binary.BigEndian, &b); err != nil {
			return 0, errors.New("unable to decode compressed data length")
		}
		if i == 2 {
			return res | uint(b)<<14, nil
		}
		res |= uint(b&0x7f) << (7 * i)
		if b&0x80 == 0 {
			break
		}
	}
	return res, nil
}
