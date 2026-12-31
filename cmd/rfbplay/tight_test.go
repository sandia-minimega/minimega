// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"compress/zlib"
	"image"
	"image/color"
	"math/rand"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// tightEncoder makes Tight rectangles by the text of the RFB protocol
// specification (rfbproto, "Tight Encoding").
type tightEncoder struct {
	data [4]bytes.Buffer
	zlib [4]*zlib.Writer
}

// tightLength is the compact representation of a length.
func tightLength(n int) []byte {
	switch {
	case n < 1<<7:
		return []byte{byte(n)}
	case n < 1<<14:
		return []byte{byte(n) | 0x80, byte(n >> 7)}
	default:
		return []byte{byte(n) | 0x80, byte(n>>7) | 0x80, byte(n >> 14)}
	}
}

// basic returns a rectangle with BasicCompression in the zlib stream. filter
// is the filter ID and palette, or empty.
func (e *tightEncoder) basic(r image.Rectangle, stream int, reset bool, filter, filtered []byte) []byte {
	control := byte(stream) << 4
	if reset {
		control |= 1 << stream
		e.zlib[stream] = nil
	}
	if filter != nil {
		control |= 0x40
	}
	b := append(rectHeader(r.Min.X, r.Min.Y, r.Dx(), r.Dy(), TightEncoding), control)
	b = append(b, filter...)
	if len(filtered) < 12 {
		return append(b, filtered...)
	}

	z := &e.data[stream]
	if e.zlib[stream] == nil {
		z.Reset()
		e.zlib[stream] = zlib.NewWriter(z)
	}
	e.zlib[stream].Write(filtered)
	e.zlib[stream].Flush()
	b = append(b, tightLength(z.Len())...)
	b = append(b, z.Bytes()...)
	z.Reset()
	return b
}

// encode returns img as a Tight rectangle: 1 color as a fill, up to 256 colors
// with a palette when palette is true, and else with no filter.
func (e *tightEncoder) encode(img *image.RGBA, stream int, reset, palette bool) []byte {
	var colors []color.RGBA
	index := make(map[color.RGBA]int)
	for y := img.Rect.Min.Y; y < img.Rect.Max.Y; y++ {
		for x := img.Rect.Min.X; x < img.Rect.Max.X; x++ {
			c := img.RGBAAt(x, y)
			if _, ok := index[c]; !ok {
				index[c] = len(colors)
				colors = append(colors, c)
			}
		}
	}

	if palette && len(colors) == 1 {
		b := rectHeader(img.Rect.Min.X, img.Rect.Min.Y, img.Rect.Dx(), img.Rect.Dy(), TightEncoding)
		control := byte(0x80)
		if reset {
			control |= 1 << stream
			e.zlib[stream] = nil
		}
		return append(b, control, colors[0].R, colors[0].G, colors[0].B)
	}
	palette = palette && len(colors) <= 256

	var filter, filtered []byte
	if palette {
		filter = []byte{1, byte(len(colors) - 1)}
		for _, c := range colors {
			filter = append(filter, c.R, c.G, c.B)
		}
	}
	for y := img.Rect.Min.Y; y < img.Rect.Max.Y; y++ {
		bits := 0
		for x := img.Rect.Min.X; x < img.Rect.Max.X; x++ {
			c := img.RGBAAt(x, y)
			switch {
			case !palette:
				filtered = append(filtered, c.R, c.G, c.B)
			case len(colors) == 2:
				if bits%8 == 0 { // each row starts at a byte
					filtered = append(filtered, 0)
				}
				filtered[len(filtered)-1] |= byte(index[c]) << (7 - bits%8)
				bits++
			default:
				filtered = append(filtered, byte(index[c]))
			}
		}
	}
	return e.basic(img.Rect, stream, reset, filter, filtered)
}

// Bug: rfbplay decoded no Tight rectangle per the specification: the pixel
// size, stream, reset bits, row padding, and 256-color palette were wrong.
func TestTightImages(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		var e tightEncoder
		var want []*image.RGBA
		var rects [][]byte
		for i := range rapid.IntRange(1, 6).Draw(t, "rectangles") {
			w, h := rapid.IntRange(1, 40).Draw(t, "width"), rapid.IntRange(1, 20).Draw(t, "height")
			img := image.NewRGBA(image.Rect(i, 2*i, i+w, 2*i+h))
			colors := rapid.SampledFrom([]int{1, 2, 3, 255, 256, 1000}).Draw(t, "colors")
			for n := range w * h {
				k := n * 7 % colors
				img.SetRGBA(i+n%w, 2*i+n/w, color.RGBA{byte(k), byte(k>>8) + 100, byte(i), 255})
			}
			want = append(want, img)
			rects = append(rects, e.encode(img, rapid.IntRange(0, 3).Draw(t, "stream"), rapid.Bool().Draw(t, "reset"), rapid.Bool().Draw(t, "palette")))
		}

		// the streams continue in the next update
		n := rapid.IntRange(0, len(rects)).Draw(t, "update")
		r := updateReader(append(fbUpdate(rects[:n]...), fbUpdate(rects[n:]...)...))
		var got []Rectangle
		for range 2 {
			u, err := readUpdate(r)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, u.Rectangles...)
		}
		for i, img := range want {
			if got[i].Rect != img.Rect || !bytes.Equal(got[i].Pix, img.Pix) {
				t.Fatalf("rectangle %d of %d is not the image", i, len(want))
			}
		}
	})
}

// Bug: a bad zlib header, a color that is not in the palette, and a palette of 256 colors
// ended rfbplay with a panic.
func TestTightErrors(t *testing.T) {
	r := image.Rect(0, 0, 4, 4)
	raw := func(b ...byte) []byte { return append(rectHeader(0, 0, 4, 4, TightEncoding), b...) }
	basic := func(r image.Rectangle, filter, filtered []byte) []byte {
		return new(tightEncoder).basic(r, 0, false, filter, filtered)
	}
	black := make([]byte, 4*4*3)
	noise := make([]byte, 60000) // it does not get smaller
	rand.New(rand.NewSource(1)).Read(noise)
	var e tightEncoder

	for name, tc := range map[string]struct {
		rects [][]byte
		want  string
	}{
		"bad zlib header": {[][]byte{raw(0, 2, 1, 2)}, "zlib: invalid header"},
		"no zlib data":    {[][]byte{raw(0, 0)}, "unable to decompress"},
		"color index":     {[][]byte{basic(r, []byte{1, 2, 1, 1, 1, 2, 2, 2, 3, 3, 3}, bytes.Repeat([]byte{3}, 16))}, "color 3 of a palette of 3"},
		"one color":       {[][]byte{basic(image.Rect(0, 0, 1, 1), []byte{1, 0, 1, 1, 1}, []byte{1})}, "color 1 of a palette of 1"},
		"short data":      {[][]byte{basic(r, nil, black[:20])}, "unable to read the pixels"},
		"cut data":        {[][]byte{basic(r, nil, black)[:20]}, "unable to read the compressed data"},
		"too much data": {[][]byte{
			e.basic(r, 1, false, nil, noise), e.basic(r, 1, false, nil, black),
		}, "bytes of compressed data are left"},
		"gradient filter": {[][]byte{basic(r, []byte{2}, black)}, "the gradient filter is not implemented"},
		"unknown filter":  {[][]byte{basic(r, []byte{3}, black)}, "unknown filter 3"},
		"jpeg":            {[][]byte{raw(0x90)}, "JPEG compression is not implemented"},
		"unknown control": {[][]byte{raw(0xa0)}, "unknown compression control 0xa0"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := readUpdate(updateReader(fbUpdate(tc.rects...))); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("readUpdate = %v, want %q", err, tc.want)
			}
		})
	}
}
