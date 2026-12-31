// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"testing"
)

func TestDecodeCLength(t *testing.T) {
	for _, tc := range []struct {
		in   []byte
		want uint
		ok   bool
	}{
		{[]byte{0x7f}, 127, true},
		{[]byte{0x90, 0x4e}, 10000, true}, // the example of the specification
		{[]byte{0xff, 0x7f}, 16383, true},
		// Bug: the third byte has 8 bits.
		{[]byte{0xff, 0xff, 0xff}, 4194303, true},
		{[]byte{0x80, 0x80, 0x80, 0x01}, 0x80 << 14, true},
		{[]byte{0x80}, 0, false},
		{nil, 0, false},
	} {
		if got, err := DecodeCLength(bytes.NewReader(tc.in)); got != tc.want || (err == nil) != tc.ok {
			t.Errorf("DecodeCLength(% x) = %d, %v, want %d", tc.in, got, err, tc.want)
		}
	}
}
