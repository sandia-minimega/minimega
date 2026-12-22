// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"errors"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// bridgesWith returns a Bridges that manages brs and starts no goroutine.
func bridgesWith(brs ...*Bridge) Bridges {
	b := Bridges{bridges: map[string]*Bridge{}, captureIDs: map[string]*int{}}
	for _, br := range brs {
		b.bridges[br.Name] = br
	}

	return b
}

// CreateTap returned the name and no error when it could not create the device.
func TestCreateTapFails(t *testing.T) {
	useFakeCommands(t)

	const name = "this_name_is_too_long"
	b := newTestBridge(ovsReaper{})

	got, err := b.CreateTap(name, "", 5)
	if err == nil || got != "" {
		t.Errorf("CreateTap(%v) = %q, %v, want no name and an error", name, got, err)
	}
	if tap, err := bridgesWith(b).FindTap(name); err == nil {
		t.Errorf("FindTap(%v) = %+v after a failed create", name, tap)
	}
}

// CreateTap returned the name and no error when a device had the name.
func TestCreateTapTakenName(t *testing.T) {
	testenv.NetNS(t)
	requireNetAdmin(t)
	useFakeCommands(t)

	const name = "mmtdup"
	cleanupLinks(t, name)

	if err := createTap(name); err != nil {
		t.Fatal(err)
	}

	b := newTestBridge(ovsReaper{})
	if got, err := b.CreateTap(name, "", 5); !errors.Is(err, errAlreadyExists) || got != "" {
		t.Errorf("CreateTap(%v) = %q, %v, want no name and %v", name, got, err, errAlreadyExists)
	}
	if !linkExists(t, name) {
		t.Error("CreateTap deleted a device that it did not make")
	}
}
