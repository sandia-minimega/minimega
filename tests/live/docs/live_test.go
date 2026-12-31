// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build live

// Package docs runs the examples of the documentation in doc/content as a
// reader does (see topology.mm, docs_test.go, and fragments_test.go).
package docs

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/tests/live/harness"
)

func TestMain(m *testing.M) {
	if err := harness.Connect(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// TestLive runs every check against the topology loaded from topology.mm.
func TestLive(t *testing.T) {
	p := func(name string, fn func(*testing.T), needs ...string) harness.Phase {
		return harness.Phase{Name: name, Fn: fn, Needs: needs}
	}

	harness.RunPhases(t, []harness.Phase{
		p("Running", testRunning),
		p("Clients", testClients, "Running"),
		p("CCFragments", testCCFragments, "Clients"),
		p("VNCFragments", testVNCFragments, "Clients"),
		p("DocsScripts", testDocsScripts),
		p("ClearNamespace", testClearNamespace),
	})
}

// fixture lists the VMs of topology.mm. Keep the two in sync.
var fixture = []string{"desktop", "kiosk", "client0", "server", "webserver", "workstation"}

func testRunning(t *testing.T) {
	harness.Eventually(t, time.Minute, time.Second, func() error {
		resps, err := harness.Run(".columns name,state vm info")
		if err != nil {
			return err
		}

		state := map[string]string{}
		for _, row := range harness.ToRows(resps) {
			state[row["name"]] = row["state"]
		}
		if len(state) != len(fixture) {
			return fmt.Errorf("VMs %v, want %v", state, fixture)
		}
		for _, name := range fixture {
			if state[name] != "RUNNING" {
				return fmt.Errorf("VM %v is %q", name, state[name])
			}
		}

		return nil
	})
}

// testClients waits until the miniccc of each VM is connected.
func testClients(t *testing.T) {
	harness.Eventually(t, harness.SettleTimeout, time.Second, func() error {
		resps, err := harness.Run(".columns name,cc_active vm info")
		if err != nil {
			return err
		}
		return rows(len(fixture), harness.Row{"cc_active": "true"})(resps)
	})
}

func testClearNamespace(t *testing.T) {
	if _, err := harness.Raw("clear namespace " + harness.Namespace); err != nil {
		t.Fatalf("clear namespace: %v", err)
	}

	resps, err := harness.Raw("namespace")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range harness.ToRows(resps) {
		if row["namespace"] == harness.Namespace {
			t.Errorf("namespace %v still exists", harness.Namespace)
		}
	}
}
