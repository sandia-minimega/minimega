// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package iomeshage

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/meshtest"
)

// join adds an iomeshage node to net. Its base directory is the only entry of
// its parent directory.
func join(t *testing.T, net *meshtest.Net, name string) *IOMeshage {
	t.Helper()

	node := net.Join(name, nil)
	iom, err := newIOMeshage(filepath.Join(t.TempDir(), "base"), node, "", false)
	if err != nil {
		t.Fatal(err)
	}
	node.Deliver(iom.Messages)

	return iom
}

// readStream returns the content that comes out of a stream.
func readStream(c chan []byte) string {
	var got []byte
	for data := range c {
		got = append(got, data...)
	}

	return string(got)
}

// Bug: Stream followed ".." out of the base directory.
func TestStreamStaysInBase(t *testing.T) {
	net := meshtest.New()
	a := join(t, net, "a")
	join(t, net, "b")

	mustWrite(t, filepath.Join(a.base, "..", "secret"), []byte("secret"))
	mustWrite(t, filepath.Join(a.base, "f"), []byte("data"))

	if c, err := a.Stream("../secret"); err == nil {
		t.Errorf("streamed %q from outside the base", readStream(c))
	} else if !errors.Is(err, ErrNotFound) {
		t.Errorf("got %v, want ErrNotFound", err)
	}

	for _, file := range []string{"f", "/f", "d/../f"} {
		c, err := a.Stream(file)
		if err != nil {
			t.Errorf("%v: %v", file, err)
			continue
		}
		if got := readStream(c); got != "data" {
			t.Errorf("%v: got %q", file, got)
		}
	}
}
