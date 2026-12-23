// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"testing"
)

// capTNamespace registers a namespace with an empty list of captures.
func capTNamespace(t *testing.T, name string) *Namespace {
	t.Helper()

	ns := cliTNamespace(t, name)
	ns.captures.m = map[int]capture{}
	ns.captures.counter = NewCounter()
	t.Cleanup(ns.captures.counter.Stop)

	return ns
}

// Bug: the commands of a namespace used its list of captures with no lock.
func TestCaptureConcurrentCommands(t *testing.T) {
	noBridges(t)
	ns := capTNamespace(t, "capture-concurrent")

	deleted := 0
	nsTRace(
		func(int) { ns.addCapture(&pcapBridgeCapture{pcapCapture: pcapCapture{Bridge: "br"}}) },
		func(int) {
			if err := runCmd(t, ns, "capture")[0].Error; err != "" {
				t.Errorf("capture: %v", err)
			}
		},
		func(i int) {
			if runCmd(t, ns, fmt.Sprintf("capture pcap delete id %d", i))[0].Error == "" {
				deleted++
			}
		},
	)

	if got, want := len(runCmdOK(t, ns, "capture")[0].Tabular), 200-deleted; got != want {
		t.Errorf("%d captures after %d deletes of 200, want %d", got, deleted, want)
	}
}
