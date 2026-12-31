// Copyright 2016-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/sandia-minimega/minimega/v2/internal/gonetflow"
)

var (
	f_gunzip = flag.Bool("gunzip", false, "gunzip input file(s)")
)

// readPacket reads one packet, or returns io.EOF at the end of the file.
// minimega 2.2 did not write the last byte of a packet.
func readPacket(r *bufio.Reader) (*gonetflow.Packet, error) {
	b := make([]byte, gonetflow.NETFLOW_HEADER_LEN)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, err
	}
	p := &gonetflow.Packet{Header: gonetflow.DecodeHeader(b)}
	if p.Header.Version != 5 {
		return nil, fmt.Errorf("not a netflow v5 packet: version %d", p.Header.Version)
	}

	for i := 1; i <= p.Header.Count; i++ {
		b := make([]byte, gonetflow.NETFLOW_RECORD_LEN)
		if i == p.Header.Count {
			b = b[:len(b)-1]
		}
		if _, err := io.ReadFull(r, b); err == io.EOF {
			return nil, io.ErrUnexpectedEOF
		} else if err != nil {
			return nil, err
		}
		p.Records = append(p.Records, gonetflow.DecodeRecord(b))
	}

	// Either the last byte of the packet, or already the version of the next
	// header. A read error comes back at the next read.
	last, _ := r.Peek(2)
	if len(last) > 0 && !bytes.Equal(last, []byte{0, 5}) {
		r.Discard(1)
	}

	return p, nil
}

func cat(fname string) error {
	f, err := os.Open(fname)
	if err != nil {
		return err
	}
	defer f.Close()

	var r io.Reader = f

	if *f_gunzip {
		r2, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer r2.Close()
		r = r2
	}

	r2 := bufio.NewReader(r)
	for {
		p, err := readPacket(r2)
		if err == io.EOF {
			break
		} else if err != nil {
			return err
		}

		if _, err := fmt.Printf("%#v", p); err != nil {
			return err
		}
	}

	return nil
}

func main() {
	flag.Parse()

	if flag.NArg() < 1 {
		fmt.Fprintf(os.Stderr, "USAGE: %v [OPTIONS] FILE...\n", os.Args[0])
		os.Exit(1)
	}

	for _, v := range flag.Args() {
		if err := cat(v); err != nil {
			fmt.Fprintf(os.Stderr, "unable to read %v: %v\n", v, err)
			os.Exit(1)
		}
	}
}
