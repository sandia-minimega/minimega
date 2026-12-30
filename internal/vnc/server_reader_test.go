// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package vnc

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

// readServerMessage reads one message with sr.
func readServerMessage(sr *serverReader) ([]byte, error) {
	msgType, err := sr.readType()
	if err != nil {
		return nil, err
	}

	return sr.readBody(msgType)
}

// The reader refuses a message that it cannot frame and a message that is too
// large, and it reports a message that is cut.
func TestServerReaderErrors(t *testing.T) {
	tests := []struct {
		name string
		in   []byte
		is   error  // the error, if it is not nil
		text string // text in the error
	}{
		{name: "no message", in: nil, is: io.EOF},
		{name: "large rectangle", in: fbUpdate(rect(0, 0, 0xffff, 0xffff, RawEncoding)), text: "more than"},
		{name: "unknown type", in: []byte{9}, text: "unhandled message type"},
		{name: "unknown encoding", in: fbUpdate(rect(0, 0, 1, 1, TightEncoding)), text: "unaccepted encoding"},
		{name: "cut update", in: fbUpdate(rawRect(0, 0, 2, 2, 1))[:20], is: io.ErrUnexpectedEOF},
		{name: "cut text", in: []byte{TypeServerCutText, 0, 0, 0, 0, 0, 0, 4, 'c'}, is: io.ErrUnexpectedEOF},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sr := &serverReader{r: iotest.OneByteReader(bytes.NewReader(tt.in))}

			_, err := readServerMessage(sr)
			if err == nil {
				t.Fatal("got no error")
			}
			if tt.is != nil && !errors.Is(err, tt.is) {
				t.Errorf("error = %v, want %v", err, tt.is)
			}
			if !strings.Contains(err.Error(), tt.text) {
				t.Errorf("error = %q, want it to contain %q", err, tt.text)
			}
		})
	}
}

// The reader drops a large buffer after use.
func TestServerReaderBuffer(t *testing.T) {
	update := fbUpdate(rawRect(0, 0, 600, 600, 1))
	sr := &serverReader{r: bytes.NewReader(append(bytes.Clone(update), TypeBell))}

	got, err := readServerMessage(sr)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, update) {
		t.Fatalf("read %d bytes, want the %d bytes of the update", len(got), len(update))
	}

	if msgType, err := sr.readType(); err != nil || msgType != TypeBell {
		t.Fatalf("second message = type %d, %v; want a Bell", msgType, err)
	}
	if n := cap(sr.buf); n > maxKeptBuffer {
		t.Errorf("the reader keeps a buffer of %d bytes, want at most %d", n, maxKeptBuffer)
	}
}

// The reader gives the size of a DesktopSize rectangle until the next message.
func TestServerReaderResized(t *testing.T) {
	in := fbUpdate(rect(0, 0, 80, 60, DesktopSizePseudoEncoding))
	sr := &serverReader{r: bytes.NewReader(append(in, TypeBell))}

	if _, err := readServerMessage(sr); err != nil {
		t.Fatal(err)
	}
	if !sr.resized || sr.width != 80 || sr.height != 60 {
		t.Errorf("after the update: resized %v to %dx%d, want true to 80x60", sr.resized, sr.width, sr.height)
	}

	if _, err := readServerMessage(sr); err != nil {
		t.Fatal(err)
	}
	if sr.resized {
		t.Error("resized is true after the next message")
	}
}
