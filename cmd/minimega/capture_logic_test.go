// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"slices"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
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

// capTBlocked is a capture whose stop and row close called and then wait for
// release.
type capTBlocked struct{ called, release chan struct{} }

func (c capTBlocked) Type() string { return "pcap" }

func (c capTBlocked) Stop() error {
	close(c.called)
	<-c.release
	return nil
}

func (c capTBlocked) Row(int) []string {
	close(c.called)
	<-c.release
	return nil
}

// A capture that waits for a drain or a disk does not block the other commands of
// its namespace.
func TestCaptureBlockedCapture(t *testing.T) {
	for name, use := range map[string]func(*captures){
		"stop": func(c *captures) { c.StopAll() },
		"rows": func(c *captures) { c.Rows() },
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCaptures(t)
			blocked := capTBlocked{make(chan struct{}), make(chan struct{})}
			c.addCapture(blocked)

			done := make(chan struct{})
			go func() {
				defer close(done)
				use(c)
			}()
			defer func() {
				close(blocked.release)
				<-done
			}()

			polltest.Within(t, "the call of the capture", func() { <-blocked.called })
			polltest.Within(t, "the start of another capture", func() { c.addCapture(&pcapBridgeCapture{}) })
		})
	}
}

// Bug: the commands used the capture settings of a namespace with no lock.
func TestCaptureConfigConcurrent(t *testing.T) {
	ns := capTNamespace(t, "capture-config-concurrent")
	ns.VMs.m = map[int]VM{0: captureTestVM("vm0")}
	runCmdOK(t, ns, "capture pcap snaplen 100")

	check := func(who string, snaplen uint32) {
		if snaplen != 100 && snaplen != 200 {
			t.Errorf("%v uses the snaplen %v, want 100 or 200", who, snaplen)
		}
	}

	oldVM, oldBridge := captureVM, captureBridge
	t.Cleanup(func() { captureVM, captureBridge = oldVM, oldBridge })
	captureVM = func(_ *captures, _ VM, _ int, _ string, c bridge.CaptureConfig) (int, error) {
		check("a VM capture", c.SnapLen)
		return 0, nil
	}
	captureBridge = func(_ *captures, _, _ string, c bridge.CaptureConfig) (int, error) {
		check("a bridge capture", c.SnapLen)
		return 0, nil
	}

	run := func(want string, cmds ...string) func(int) {
		return func(i int) {
			cmd := cmds[i%len(cmds)]
			r := runCmd(t, ns, cmd)[0]
			if r.Error != want || (r.Response != "" && !slices.Contains([]string{"100", "200", "raw", "ascii"}, r.Response)) {
				t.Errorf("%v: %q, error %q", cmd, r.Response, r.Error)
			}
		}
	}
	nsTRace(
		run("", "capture pcap snaplen 100", "capture pcap snaplen 200"),
		run("", "capture netflow mode raw", "capture netflow mode ascii"),
		run("", "capture pcap snaplen", "capture netflow mode"),
		run("", "capture pcap vm vm0 0 f", "capture pcap bridge br f"),
		run(`bridge "capt_none" does not exist`, "capture netflow bridge capt_none f", "capture netflow bridge capt_none udp 127.0.0.1:1"),
		func(int) {
			o, err := parseNSCaptureOptions(ns, nil, false)
			if err != nil {
				t.Error(err)
			}
			check("a namespace capture", o.snaplen)
		},
	)
}
