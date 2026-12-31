// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"image"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

type Rectangle struct {
	*image.RGBA
	EncodingType int32
}

type FramebufferUpdate struct {
	// The recording time of the first byte of the update
	Elapsed time.Duration
	// The rectangles that should be updated
	Rectangles []Rectangle
}

var (
	f_port = flag.Int("port", 9004, "port to start rfbplay webservice (directory mode only)")
)

func usage() {
	fmt.Println("Usage:")
	fmt.Println("\trfbplay [OPTION] <input> <output>")
	fmt.Println("\trfbplay [OPTION] <directory>")
	flag.PrintDefaults()
}

// readFile decodes the gzip recording in f and sends each update on the first
// channel. It closes that channel at the end of the recording, on an error, or
// when ctx is canceled; the second channel then has the error, if any. It does
// not close f.
func readFile(ctx context.Context, f io.Reader) (<-chan *FramebufferUpdate, <-chan error, error) {
	gzipReader, err := gzip.NewReader(f)
	if err != nil {
		return nil, nil, err
	}
	reader := NewRecordingReader(bufio.NewReader(gzipReader))
	output := make(chan *FramebufferUpdate)
	failed := make(chan error, 1)

	go func() {
		defer close(output)

		for {
			update, err := readUpdate(reader)
			if err != nil {
				if reader.err == io.EOF {
					// a stopped recording can cut the last message
					log.Debugln("end of the recording:", err)
					return
				}
				log.Errorln("error decoding recording:", err)
				failed <- err
				return
			}

			select {
			case output <- update:
			case <-ctx.Done():
				return
			}
		}
	}()

	return output, failed, nil
}

// readUpdate reads the next framebuffer update, skipping other server
// messages. It returns io.EOF at the end of the recording.
func readUpdate(reader *RecordingReader) (*FramebufferUpdate, error) {
	for {
		// Decode the message type
		var mType uint8
		if err := binary.Read(reader, binary.BigEndian, &mType); err != nil {
			if err == io.EOF {
				return nil, err // No more updates
			}
			return nil, errors.New("unable to decode message type")
		}

		log.Debugln("message type:", mType)

		if mType == 0 {
			break
		}
		if err := skipMessage(reader, mType); err != nil {
			return nil, err
		}
	}

	update := &FramebufferUpdate{Elapsed: reader.Elapsed()}

	// Skip the one byte of padding
	if _, err := io.ReadFull(reader, make([]byte, 1)); err != nil {
		return nil, errors.New("unable to skip padding")
	}

	// Decode the number of rectangles
	var numRects uint16
	if err := binary.Read(reader, binary.BigEndian, &numRects); err != nil {
		return nil, errors.New("unable to decode number of rectangles")
	}

	log.Debugln("number of rectangles:", numRects)

	// Read all the rectangles
	pixels := maxUpdatePixels
	for len(update.Rectangles) < int(numRects) {
		var err error

		rect, err := ReadRectangle(reader, pixels)
		if err != nil {
			return nil, err
		}
		if rect.EncodingType != DesktopSize {
			pixels -= rect.Rect.Dx() * rect.Rect.Dy()
		}

		switch rect.EncodingType {
		case RawEncoding:
			err = DecodeRawEncoding(reader, &rect)
		case TightEncoding:
			err = DecodeTightEncoding(reader, &rect)
		case DesktopSize:
			err = DecodeDesktopSizeEncoding(reader, &rect)
		default:
			err = fmt.Errorf("unaccepted encoding: %d", rect.EncodingType)
		}

		if err == io.EOF {
			err = io.ErrUnexpectedEOF // io.EOF is only for an end between messages
		}
		if err != nil {
			return nil, err
		}

		update.Rectangles = append(update.Rectangles, rect)
	}

	return update, nil
}

// maxCutText is the longest cut text. A longer one means damaged data, not a
// recording that ends mid-message.
const maxCutText = 16 << 20

// skipMessage reads the rest of a server message that is not an update.
func skipMessage(reader io.Reader, mType uint8) error {
	var n int64
	switch mType {
	case 1: // SetColourMapEntries: 6 bytes for each color
		var h struct {
			_            uint8
			First, Count uint16
		}
		if err := binary.Read(reader, binary.BigEndian, &h); err != nil {
			return errors.New("unable to decode color map")
		}
		n = 6 * int64(h.Count)
	case 2: // Bell
	case 3: // ServerCutText: the length is negative in the extended form
		var h struct {
			_      [3]uint8
			Length int32
		}
		if err := binary.Read(reader, binary.BigEndian, &h); err != nil {
			return errors.New("unable to decode cut text")
		}
		n = max(int64(h.Length), -int64(h.Length))
		if n > maxCutText {
			return fmt.Errorf("cut text of %v bytes", n)
		}
	default:
		return fmt.Errorf("unable to decode, found unknown message type %d", mType)
	}

	if _, err := io.CopyN(io.Discard, reader, n); err != nil {
		return fmt.Errorf("unable to skip message type %d: %w", mType, err)
	}
	return nil
}

// serveTranscode serves the recordings in dir on ln and then calls run with
// the URL of the recording name and out. The listener is ready before run
// starts. serveTranscode closes ln when run returns. It returns an error when
// it could not read the recording to its end.
func serveTranscode(ln net.Listener, dir, name, out string, run func(src, out string) error) error {
	failed := make(chan error, 1)
	srv := &http.Server{Handler: &playbackServer{root: http.Dir(dir), failed: func(err error) {
		select {
		case failed <- err:
		default: // keep only the first error
		}
	}}}
	defer srv.Close()

	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Error("serve recordings: %v", err)
		}
	}()

	src := &url.URL{Scheme: "http", Host: ln.Addr().String(), Path: "/" + name}

	if err := run(src.String(), out); err != nil {
		return err
	}

	select {
	case err := <-failed:
		return fmt.Errorf("%v has only the recording before this error: %w", out, err)
	default:
		return nil
	}
}

// transcodeFile serves the recording in on a free loopback port and calls
// serveTranscode with run.
func transcodeFile(in, out string, run func(src, out string) error) error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}

	return serveTranscode(ln, filepath.Dir(in), filepath.Base(in), out, run)
}

func main() {
	flag.Usage = usage
	flag.Parse()

	if flag.NArg() != 1 && flag.NArg() != 2 {
		usage()
		os.Exit(1)
	}

	log.Init()

	switch flag.NArg() {
	case 1: // just serve a directory and mjpeg streams
		// Ensure that the first arg is an existent directory
		if fi, err := os.Stat(flag.Arg(0)); err != nil || !fi.IsDir() {
			fmt.Print("Invalid argument: must be an existent directory\n\n")
			usage()
			os.Exit(1)
		}
		addr := ":" + strconv.Itoa(*f_port)
		log.Info("serving recordings from %s on %s", flag.Arg(0), addr)

		http.Handle("/", &playbackServer{root: http.Dir(flag.Arg(0))})
		log.Fatalln(http.ListenAndServe(addr, nil))
	case 2: // transcode with ffmpeg
		in := flag.Arg(0)
		out := flag.Arg(1)
		log.Debug("transcoding %v to %v", in, out)

		if err := transcodeFile(in, out, transcode); err != nil {
			log.Fatalln(err)
		}
	}
}
