// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package iomeshage

import (
	"errors"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/meshage"
)

// TestNotFoundWrapsErrNotFound checks that callers can match a file no node
// has with errors.Is, whatever the error text says.
func TestNotFoundWrapsErrNotFound(t *testing.T) {
	iom, err := New(t.TempDir(), &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := iom.Stream("missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Stream: got %v, want ErrNotFound", err)
	}
	if _, err := iom.whoHas("missing", 0); !errors.Is(err, ErrNotFound) {
		t.Errorf("whoHas: got %v, want ErrNotFound", err)
	}
}
