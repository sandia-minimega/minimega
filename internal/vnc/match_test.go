// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package vnc

import (
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"runtime"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// MatchTemplate finds a template at each corner and edge of an image,
// and it gives the center in screen coordinates.
func TestMatchTemplate(t *testing.T) {
	const w, h, tw, th = 40, 30, 6, 5

	full := noiseImage(w+10, h+10, 3)
	screens := map[string]*image.RGBA{
		"origin": noiseImage(w, h, 3),
		"offset": full.SubImage(image.Rect(10, 10, 10+w, 10+h)).(*image.RGBA),
	}

	for name, img := range screens {
		b := img.Bounds()
		for _, pos := range []image.Point{
			{0, 0}, {w - tw, 0}, {0, h - th}, {w - tw, h - th},
			{w / 2, 0}, {0, h / 2}, {w - tw, h / 2}, {w / 2, h - th},
			{w / 3, h / 3},
		} {
			t.Run(fmt.Sprintf("%s %v", name, pos), func(t *testing.T) {
				at := b.Min.Add(pos)
				tmpl := cropCopy(img, image.Rectangle{Min: at, Max: at.Add(image.Pt(tw, th))})

				got := matchTemplate(img, tmpl, nil)
				want := &PointerEvent{ButtonMask: 1, XPosition: uint16(at.X + tw/2), YPosition: uint16(at.Y + th/2)}
				if got == nil || *got != *want {
					t.Errorf("matchTemplate = %+v, want %+v", got, want)
				}
			})
		}
	}

	if got := matchTemplate(screens["origin"], noiseImage(tw, th, 99), nil); got != nil {
		t.Errorf("matchTemplate of an absent template = %+v, want nil", got)
	}
	if got := matchTemplate(screens["origin"], noiseImage(w+1, h, 3), nil); got != nil {
		t.Errorf("matchTemplate of a template larger than the image = %+v, want nil", got)
	}
	if got := matchTemplate(screens["origin"], screens["origin"], nil); got == nil {
		t.Error("matchTemplate of the full image gave no match")
	}
}

// The mean difference of a match is at most 20 gray levels, for a template
// that is lighter or darker than the image.
func TestMatchTemplateLimit(t *testing.T) {
	uniform := func(w, h int, y uint8) *image.RGBA {
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		draw.Draw(img, img.Rect, image.NewUniform(color.Gray{Y: y}), image.Point{}, draw.Src)
		return img
	}
	screen := uniform(40, 30, 100)

	for gray, found := range map[uint8]bool{79: false, 80: true, 120: true, 121: false} {
		// each place gives the same difference, so the first one matches
		want := &PointerEvent{ButtonMask: 1, XPosition: 3, YPosition: 2}
		if !found {
			want = nil
		}
		if diff := cmp.Diff(want, matchTemplate(screen, uniform(6, 5, gray), nil)); diff != "" {
			t.Errorf("template of gray %d in an image of gray 100 (-want +got):\n%s", gray, diff)
		}
	}
}

// The first place of a template in row order matches, also when two
// goroutines search the rows.
func TestMatchTemplateFirstPlace(t *testing.T) {
	const w, h, tw, th = 40, 30, 6, 5

	// two goroutines search the 26 rows: one from row 0, and one from row 13
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(2))

	for _, tt := range []struct {
		name   string
		places []image.Point // in row order
	}{
		{"same row", []image.Point{{4, 3}, {20, 3}}},
		{"later row to the left", []image.Point{{20, 3}, {4, 9}}},
		{"later row to the right", []image.Point{{4, 3}, {20, 9}}},
		{"two goroutines", []image.Point{{w - tw, 12}, {0, 13}}},
		{"one place in the second goroutine", []image.Point{{0, 13}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			screen, tmpl := noiseImage(w, h, 3), noiseImage(tw, th, 99)
			for _, at := range tt.places {
				draw.Draw(screen, tmpl.Rect.Add(at), tmpl, image.Point{}, draw.Src)
			}

			first := tt.places[0]
			want := &PointerEvent{ButtonMask: 1, XPosition: uint16(first.X + tw/2), YPosition: uint16(first.Y + th/2)}
			// the order of the two goroutines changes from run to run
			for range 20 {
				if diff := cmp.Diff(want, matchTemplate(screen, tmpl, nil)); diff != "" {
					t.Fatalf("match (-want +got):\n%s", diff)
				}
			}
		})
	}
}

// A closed stop channel ends the search with no result, also for a
// template that is in the image.
func TestMatchTemplateStop(t *testing.T) {
	img := noiseImage(40, 30, 3)
	stop := make(chan struct{})
	close(stop)

	if got := matchTemplate(img, img, stop); got != nil {
		t.Errorf("matchTemplate after stop = %+v, want nil", got)
	}
}

// cropCopy returns a copy of r of img with its bounds at 0,0, as a decoded
// template file has.
func cropCopy(img *image.RGBA, r image.Rectangle) *image.RGBA {
	res := image.NewRGBA(image.Rect(0, 0, r.Dx(), r.Dy()))
	for y := 0; y < r.Dy(); y++ {
		for x := 0; x < r.Dx(); x++ {
			res.SetRGBA(x, y, img.RGBAAt(r.Min.X+x, r.Min.Y+y))
		}
	}
	return res
}
