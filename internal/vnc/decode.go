// Copyright 2019-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package vnc

import (
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"io"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// maxUpdatePixels is the most pixels that the Raw rectangles of one update
// can have. It allows an 8K screen. Tests change it.
var maxUpdatePixels = 8192 * 8192

// ReadMessage reads the next server-to-client message
func (c *Conn) ReadMessage() (any, error) {
	var msgType uint8
	if err := binary.Read(c, binary.BigEndian, &msgType); err != nil {
		return nil, fmt.Errorf("unable to read message type: %v", err)
	}

	switch msgType {
	case TypeFramebufferUpdate:
		msg := FramebufferUpdate{}

		// Skip padding
		if _, err := io.ReadFull(c, make([]byte, 1)); err != nil {
			return nil, fmt.Errorf("unable to skip padding: %v", err)
		}

		// Decode up to rectangles
		if err := binary.Read(c, binary.BigEndian, &msg.NumRectangles); err != nil {
			return nil, fmt.Errorf("unable to decode num rectangles: %v", err)
		}

		log.Debugln("number of rectangles:", msg.NumRectangles)

		// Read all the rectangles
		left := maxUpdatePixels
		for len(msg.Rectangles) < int(msg.NumRectangles) {
			rect, err := c.readRectangle(left)
			if err != nil {
				return nil, err
			}
			if rect.RGBA != nil {
				left -= int(rect.Width) * int(rect.Height)
			}

			msg.Rectangles = append(msg.Rectangles, rect)
		}

		return &msg, nil
	case TypeSetColorMapEntries:
		msg := SetColorMapEntries{}

		// Skip padding
		if _, err := io.ReadFull(c, make([]byte, 1)); err != nil {
			return nil, fmt.Errorf("unable to skip padding: %v", err)
		}

		// Decode first color
		if err := binary.Read(c, binary.BigEndian, &msg.FirstColor); err != nil {
			return nil, fmt.Errorf("unable to decode first color: %v", err)
		}

		// Decode num colors
		if err := binary.Read(c, binary.BigEndian, &msg.NumColors); err != nil {
			return nil, fmt.Errorf("unable to decode num colors: %v", err)
		}

		msg.Colors = make([]Color, msg.NumColors)

		// Decode the colors
		if err := binary.Read(c, binary.BigEndian, &msg.Colors); err != nil {
			return nil, fmt.Errorf("unable to read colors: %v", err)
		}

		return &msg, nil
	case TypeServerCutText:
		msg := ServerCutText{}

		// Skip padding
		if _, err := io.ReadFull(c, make([]byte, 3)); err != nil {
			return nil, fmt.Errorf("unable to skip padding: %v", err)
		}

		// Decode cut text length
		if err := binary.Read(c, binary.BigEndian, &msg.Length); err != nil {
			return nil, fmt.Errorf("unable to decode cut text length: %v", err)
		}
		if msg.Length > maxCutText {
			return nil, fmt.Errorf("server cut text has %d bytes, limit is %d", msg.Length, maxCutText)
		}

		msg.Text = make([]uint8, msg.Length)

		// Decode the text
		if err := binary.Read(c, binary.BigEndian, &msg.Text); err != nil {
			return nil, fmt.Errorf("unable to decode cut text: %v", err)
		}

		return &msg, nil
	case TypeBell:
		return &Bell{}, nil
	}

	return nil, fmt.Errorf("unhandled message type: %v", msgType)
}

// readRectangle reads one rectangle. A Raw rectangle can have at most limit
// pixels.
func (c *Conn) readRectangle(limit int) (*Rectangle, error) {
	r := &Rectangle{}

	if err := binary.Read(c, binary.BigEndian, &r.X); err != nil {
		return nil, fmt.Errorf("unable to decode rect X pos: %v", err)
	} else if err := binary.Read(c, binary.BigEndian, &r.Y); err != nil {
		return nil, fmt.Errorf("unable to decode rect Y pos: %v", err)
	} else if err := binary.Read(c, binary.BigEndian, &r.Width); err != nil {
		return nil, fmt.Errorf("unable to decode rect width: %v", err)
	} else if err := binary.Read(c, binary.BigEndian, &r.Height); err != nil {
		return nil, fmt.Errorf("unable to decode rect height: %v", err)
	} else if err := binary.Read(c, binary.BigEndian, &r.EncodingType); err != nil {
		return nil, fmt.Errorf("unable to decode rect encoding type: %v", err)
	}

	log.Debug("rectangle: %d x %d at (%d, %d)", r.Width, r.Height, r.X, r.Y)

	var err error

	// Only Raw rectangles get pixel data. The others leave r.RGBA nil.
	switch r.EncodingType {
	case RawEncoding:
		if w, h := c.size(); int(r.X)+int(r.Width) > int(w) || int(r.Y)+int(r.Height) > int(h) {
			return nil, fmt.Errorf("raw rectangle %d x %d at (%d, %d) is outside the %d x %d desktop", r.Width, r.Height, r.X, r.Y, w, h)
		}
		if int(r.Width)*int(r.Height) > limit {
			return nil, fmt.Errorf("raw rectangle %d x %d is above the limit of %d pixels for one update", r.Width, r.Height, maxUpdatePixels)
		}

		r.RGBA = image.NewRGBA(image.Rect(int(r.X), int(r.Y), int(r.X)+int(r.Width), int(r.Y)+int(r.Height)))
		err = c.decodeRawEncoding(r)
	case DesktopSizePseudoEncoding:
		err = c.decodeDesktopSizeEncoding(r)
	default:
		err = fmt.Errorf("unaccepted encoding: %d", r.EncodingType)
	}

	if err != nil {
		return nil, err
	}

	return r, nil
}

// decodeRawEncoding reads the pixels of r one row at a time. The pixels are in
// clientFormat: 4 bytes in the order blue, green, red, and unused.
func (c *Conn) decodeRawEncoding(r *Rectangle) error {
	row := make([]byte, 4*r.Rect.Dx())
	for y := r.Rect.Min.Y; y < r.Rect.Max.Y; y++ {
		if _, err := io.ReadFull(c, row); err != nil {
			return fmt.Errorf("error reading pixel row %v: %w", y, err)
		}

		for i, x := 0, r.Rect.Min.X; x < r.Rect.Max.X; i, x = i+4, x+1 {
			r.RGBA.SetRGBA(x, y, color.RGBA{R: row[i+2], G: row[i+1], B: row[i], A: 255})
		}
	}

	return nil
}

func (c *Conn) decodeDesktopSizeEncoding(r *Rectangle) error {
	oldW, oldH := c.size()
	log.Info("new desktop size: %v x %v -> %v x %v", oldW, oldH, r.Width, r.Height)
	c.setSize(r.Width, r.Height)

	return nil
}
