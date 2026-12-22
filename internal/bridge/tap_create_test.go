// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"errors"
	"reflect"
	"strings"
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

// CreateContainerTap returned the name and no error when ip link add failed.
func TestCreateContainerTapFails(t *testing.T) {
	const name = "mmtnolink"

	for step, cmd := range map[string]string{
		"veth": "ip link add " + name,
		"MAC":  "ip netns exec",
		"port": "add-port test_bridge " + name,
	} {
		t.Run(step, func(t *testing.T) {
			useFakeCommands(t)

			exec := func(args []string) (string, error) {
				if strings.HasPrefix(strings.Join(args, " "), cmd) {
					return step + " is broken", errors.New("exit status 1")
				}
				return "", nil
			}
			ovsExec, processExec = exec, exec

			b := newTestBridge(ovsReaper{})

			got, err := b.CreateContainerTap(name, "ns", "00:11:22:33:44:55", 5, 0)
			if err == nil || !strings.Contains(err.Error(), step+" is broken") || got != "" {
				t.Errorf("CreateContainerTap = %q, %v, want no name and the output of the command", got, err)
			}
			if len(b.taps) != 0 {
				t.Errorf("taps after a failed create: %v", tapNames(b))
			}
		})
	}
}

// A device that took a name after NewBridges made it broke the create.
func TestTapNameSkipsDevice(t *testing.T) {
	useFakeCommands(t)

	names := func() chan string {
		ch := make(chan string, 2)
		ch <- "lo"
		ch <- "mega_tap42"
		return ch
	}

	b := newTestBridge(ovsReaper{})

	b.tapChan = names()
	if got := b.CreateTapName(); got != "mega_tap42" {
		t.Errorf("CreateTapName() = %v, want mega_tap42", got)
	}

	b.tapChan = names()
	if got, err := b.CreateHostTap("", 5); err != nil || got != "mega_tap42" {
		t.Errorf("CreateHostTap() = %v, %v, want mega_tap42", got, err)
	}
}

// RemoveTap of a destroyed tap forgot the tap, so nothing deleted its device.
func TestRemoveTapAfterDestroy(t *testing.T) {
	useFakeCommands(t)

	r := &fakeReaper{}
	b := newTestBridge(r)
	b.taps["vm"] = &Tap{Name: "vm"}

	if err := b.DestroyTap("vm"); err != nil {
		t.Fatal(err)
	}
	if err := b.RemoveTap("vm"); err != nil {
		t.Errorf("RemoveTap of a destroyed tap: %v", err)
	}
	if err := b.ReapTaps(); err != nil {
		t.Fatal(err)
	}
	if want := [][]string{{"vm"}}; !reflect.DeepEqual(r.links, want) {
		t.Errorf("deleted devices: %v, want %v", r.links, want)
	}
	if err := b.RemoveTap("vm"); err == nil {
		t.Error("RemoveTap of an unknown tap did not fail")
	}
}
