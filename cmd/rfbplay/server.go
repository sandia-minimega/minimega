// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"image"
	"image/draw"
	"image/jpeg"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"path"
	"strings"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// frameInterval is the time between two images while the screen does not
// change. transcode tells ffmpeg this rate.
const frameInterval = 100 * time.Millisecond

// playbackServer is heavily based on http.FileServer. If the requested file is
// a directory, it will list the contents. Otherwise, it will try to stream
// JPEG images to the client that it reads from a recording.
type playbackServer struct {
	root http.FileSystem
}

func (s *playbackServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	upath := r.URL.Path
	if !strings.HasPrefix(upath, "/") {
		upath = "/" + upath
		r.URL.Path = upath
	}

	serveFile(w, r, s.root, path.Clean(upath))
}

func serveFile(w http.ResponseWriter, r *http.Request, fs http.FileSystem, name string) {
	f, err := fs.Open(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	d, err1 := f.Stat()
	if err1 != nil {
		http.NotFound(w, r)
		return
	}

	if d.IsDir() {
		// Directory, list the contents
		dirList(w, f)
	} else {
		// Actually playback a recording
		offset := time.Duration(0)
		formOffset := r.FormValue("offset")
		if formOffset != "" {
			offset, err = time.ParseDuration(formOffset)
			if err != nil {
				log.Error("parse offset: %v: %v", err, r.FormValue("offset"))
				offset = time.Duration(0)
			}
		}

		streamRecording(r.Context(), w, f, offset)
	}
}

// dirList writes an html page that provides links to all the files in a
// directory. This is copied from Go's net/http/fs.go file.
func dirList(w http.ResponseWriter, f http.File) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, "<pre>\n")
	for {
		dirs, err := f.Readdir(100)
		if err != nil || len(dirs) == 0 {
			break
		}

		for _, d := range dirs {
			name := d.Name()
			if d.IsDir() {
				name += "/"
			}
			// name may contain '?' or '#', which must be escaped to remain
			// part of the URL path, and not indicate the start of a query
			// string or fragment.
			url := url.URL{Path: name}
			fmt.Fprintf(w, "<a href=\"%s\">%s</a>\n", url.String(), html.EscapeString(name))
		}
	}
	fmt.Fprintf(w, "</pre>\n")
}

// streamRecording sends the recording in f as a stream of JPEG images, with
// the recorded delays between them. It skips the images before start. If the
// first update after start comes frameInterval or more later, the stream begins
// with the screen at start. If no update comes after start, the stream is one
// image of the last screen. It returns when the recording ends, when the client
// disconnects, or when ctx is canceled, and it stops the reader of f before it
// returns. It repeats the last image every frameInterval while the screen does
// not change, because ffmpeg gives each image the same time. It keeps the last
// image until the time of an update with no rectangles, which marks the stop of
// a recording.
func streamRecording(ctx context.Context, w http.ResponseWriter, f io.Reader, start time.Duration) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	updates, err := readFile(ctx, f)
	if err != nil {
		log.Error("unable to read recording: %v", err)
		http.Error(w, "unable to read recording", http.StatusInternalServerError)
		return
	}
	defer func() {
		cancel()
		for range updates {
		}
	}()

	mh := make(textproto.MIMEHeader)
	mh.Set("Content-Type", "image/jpeg")

	m := multipart.NewWriter(w)
	defer m.Close()

	h := w.Header()
	boundary := m.Boundary()
	h.Set("Content-type", fmt.Sprintf("multipart/x-mixed-replace; boundary=%s", boundary))

	var (
		canvas = image.NewRGBA(image.Rectangle{})
		buf    bytes.Buffer  // the last image
		images int           // images sent
		first  time.Duration // recording time of the first image
		begin  time.Time     // wall time of the first image
	)

	// send sends the image in buf at recording time at. It returns false when
	// the stream ends.
	send := func(at time.Duration) bool {
		if !sleepUntil(ctx, begin.Add(at-first)) {
			return false
		}

		mh.Set("Content-length", fmt.Sprintf("%d", buf.Len()))
		fm, err := m.CreatePart(mh)
		if err != nil {
			log.Error("unable to create multipart: %v", err)
			return false
		}
		if _, err := fm.Write(buf.Bytes()); err != nil {
			log.Error("unable to write multipart: %v", err)
			return false
		}

		images++
		return true
	}

	// show sends the canvas as a new image at recording time at. It returns
	// false when the stream ends.
	show := func(at time.Duration) bool {
		buf.Reset()

		log.Debug("writing image: %v", canvas.Bounds())
		if err := jpeg.Encode(&buf, canvas, nil); err != nil {
			log.Error("unable to encode jpeg: %v", err)
			return false
		}

		if images == 0 {
			first, begin = at, time.Now()
		}
		return send(at)
	}

	for update := range updates {
		elapsed := update.Elapsed

		// send the screen at start before this update changes it
		if images == 0 && !canvas.Rect.Empty() && elapsed-start >= frameInterval {
			if !show(start) {
				return
			}
		}

		// repeat the last image while the screen does not change
		if images > 0 {
			for due := int((elapsed - first) / frameInterval); images < due; {
				if !send(first + time.Duration(images)*frameInterval) {
					return
				}
			}
		}

		// the recording stopped here, or the update is empty
		if len(update.Rectangles) == 0 && images > 0 {
			if !sleepUntil(ctx, begin.Add(elapsed-first)) {
				return
			}
			continue
		}

		canvas = applyUpdate(canvas, update)

		// fast forward to start
		if elapsed < start || canvas.Rect.Empty() {
			continue
		}

		if !show(elapsed) {
			return
		}
	}

	// no update follows start
	if images == 0 && !canvas.Rect.Empty() {
		show(0)
	}
}

// applyUpdate draws the rectangles of u on canvas. A DesktopSize rectangle
// sets the framebuffer size. With no DesktopSize rectangle, the canvas grows
// to hold each rectangle. It returns the canvas, which is new when the size
// changes.
func applyUpdate(canvas *image.RGBA, u *FramebufferUpdate) *image.RGBA {
	for _, r := range u.Rectangles {
		if r.EncodingType == DesktopSize {
			canvas = resize(canvas, image.Rect(0, 0, r.Rect.Dx(), r.Rect.Dy()))
			continue
		}

		if !r.Rect.In(canvas.Rect) {
			b := image.Rect(0, 0, max(canvas.Rect.Max.X, r.Rect.Max.X), max(canvas.Rect.Max.Y, r.Rect.Max.Y))
			canvas = resize(canvas, b)
		}

		log.Debug("drawing in rectangle at %#v\n", r.Rect)
		draw.Draw(canvas, r.Rect, r, r.Rect.Min, draw.Src)
	}

	return canvas
}

// resize returns a canvas of bounds b with the pixels of canvas.
func resize(canvas *image.RGBA, b image.Rectangle) *image.RGBA {
	if b == canvas.Rect {
		return canvas
	}

	n := image.NewRGBA(b)
	draw.Draw(n, canvas.Rect, canvas, canvas.Rect.Min, draw.Src)
	return n
}

// sleepUntil waits until t. It returns false if ctx is canceled first.
func sleepUntil(ctx context.Context, t time.Time) bool {
	d := time.Until(t)
	if d <= 0 {
		return ctx.Err() == nil
	}

	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
