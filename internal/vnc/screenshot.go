// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package vnc

import (
	"image"
	"image/draw"
	"time"
)

// Screenshot requests a full desktop update using the shared VNC connection.
func Screenshot(address string) (image.Image, error) {
	conn, err := Dial(address)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(handshakeTimeout)); err != nil {
		return nil, err
	}

	for {
		width, height := conn.size()
		request := FramebufferUpdateRequest{Width: width, Height: height}
		if err := request.Write(conn); err != nil {
			return nil, err
		}
		for {
			message, err := conn.ReadMessage()
			if err != nil {
				return nil, err
			}
			update, ok := message.(*FramebufferUpdate)
			if !ok {
				continue
			}
			newWidth, newHeight := conn.size()
			if width != newWidth || height != newHeight {
				break
			}
			frame := image.NewRGBA(image.Rect(0, 0, int(width), int(height)))
			painted := false
			for _, rect := range update.Rectangles {
				if rect.RGBA == nil {
					continue
				}
				bounds := rect.RGBA.Bounds()
				draw.Draw(frame, bounds, rect.RGBA, bounds.Min, draw.Src)
				painted = true
			}
			if painted {
				return frame, nil
			}
			break
		}
	}
}
