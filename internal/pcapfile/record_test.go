// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package pcapfile

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/pcapgo"
)

// Each format, with a reader for its files.
var formats = []struct {
	name string
	new  func(io.Writer) (Writer, error)
	read func(io.Reader) (gopacket.PacketDataSource, error)
}{
	{FormatPcap, func(w io.Writer) (Writer, error) { return NewClassic(w, 1600) },
		func(r io.Reader) (gopacket.PacketDataSource, error) { return pcapgo.NewReader(r) }},
	{FormatPcapng, func(w io.Writer) (Writer, error) { return NewNg(w, Section{}) },
		func(r io.Reader) (gopacket.PacketDataSource, error) {
			return pcapgo.NewNgReader(r, pcapgo.DefaultNgReaderOptions)
		}},
}

// A writer refuses a record and writes nothing, or a reader gets the same packet from the file.
func FuzzWriteRecord(f *testing.F) {
	rec := AppendRecord(nil, time.Unix(1762351353, 123456789), 7, []byte("abc"))
	f.Add(rec, "a comment")
	f.Add(rec[:len(rec)-1], "")
	f.Add(rec, strings.Repeat("x", ngMaxValue+1)) // the writer cuts it
	f.Add(AppendRecord(nil, time.Unix(1, 0), 0, nil), "")
	f.Fuzz(func(t *testing.T, rec []byte, comment string) {
		for _, format := range formats {
			var file bytes.Buffer
			w, err := format.new(&file)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.AddInterface(Interface{Name: "eth0"}); err != nil {
				t.Fatal(err)
			}
			size := w.Size()
			opt := RecordOptions{Comment: comment}
			if err := w.WriteRecord(0, rec, opt); err != nil {
				if !errors.Is(err, ErrBadRecord) || w.Size() != size {
					t.Errorf("%v: %v and %d bytes, want %v and none", format.name, err, w.Size()-size, ErrBadRecord)
				}
				continue
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			if got, want := w.Size()-size, int64(RecordSize(format.name, len(rec)-RecordHeaderLen, opt)); got != want || int64(file.Len()) != w.Size() {
				t.Errorf("%v: a record of %d bytes in a file of %d, want %d", format.name, got, file.Len(), want)
			}

			h, err := ParseRecordHeader(rec)
			if err != nil {
				t.Fatal(err)
			}
			r, err := format.read(&file)
			if err != nil {
				t.Fatal(err)
			}
			data, ci, err := r.ReadPacketData()
			if err != nil || !bytes.Equal(data, rec[RecordHeaderLen:]) || !ci.Timestamp.Equal(h.Time) || ci.Length != int(h.OrigLen) {
				t.Errorf("%v: packet %x, %+v, %v, want %x at %v", format.name, data, ci, err, rec[RecordHeaderLen:], h.Time)
			}
			if _, _, err := r.ReadPacketData(); err != io.EOF {
				t.Errorf("%v: %v after the packet, want %v", format.name, err, io.EOF)
			}
		}
	})
}

func TestWriterErrors(t *testing.T) {
	for _, format := range formats {
		t.Run(format.name, func(t *testing.T) {
			if _, err := format.new(&failWriter{}); err == nil {
				t.Error("no error for a file that takes no header")
			}

			var file bytes.Buffer
			w, err := format.new(&file)
			if err != nil {
				t.Fatal(err)
			}
			if got := w.Format(); got != format.name {
				t.Errorf("Format() = %q, want %q", got, format.name)
			}
			if _, err := w.AddInterface(Interface{}); err != nil {
				t.Fatal(err)
			}
			// the time of a record has at most 999999999 ns
			rec := AppendRecord(nil, time.Unix(1, 0), 0, nil)
			copy(rec[4:], []byte{0x00, 0xca, 0x9a, 0x3b})
			if err := w.WriteRecord(0, rec, RecordOptions{}); !errors.Is(err, ErrBadRecord) {
				t.Errorf("WriteRecord with 1000000000 ns = %v, want %v", err, ErrBadRecord)
			}

			// only Flush gives a small record to a reader of the growing file
			before := file.Len()
			if err := w.WriteRecord(0, AppendRecord(nil, time.Unix(1, 0), 0, nil), RecordOptions{}); err != nil {
				t.Fatal(err)
			}
			if file.Len() != before {
				t.Error("the record is in the file before the flush")
			}
			if err := w.Flush(); err != nil || int64(file.Len()) != w.Size() {
				t.Errorf("Flush = %v, %d bytes in the file, want %d", err, file.Len(), w.Size())
			}
			if err := errors.Join(w.Close(), w.Close()); err != nil {
				t.Errorf("a second Close: %v", err)
			}
		})
	}
}
