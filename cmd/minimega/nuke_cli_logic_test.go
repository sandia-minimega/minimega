// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/vishvananda/netlink"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

func TestNukeBridgeNames(t *testing.T) {
	setupClearVLANsBlacklist(t)
	logs := nsTLog(t, log.WARN)
	if got := nukeBridgeNames(true); got != nil {
		t.Errorf("no file: %q", got)
	}

	path := cliTWrite(t, *f_base, "bridges", "Bridge Existed VLANs\nb0 false 1\nb1 true 2\nx\nb2 false 3\n")
	if diff := cmp.Diff([]string{"b0", "b2"}, nukeBridgeNames(false)); diff != "" {
		t.Errorf("new bridges (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"b0", "b1", "b2"}, nukeBridgeNames(true)); diff != "" {
		t.Errorf("all bridges (-want +got):\n%s", diff)
	}

	// Bug: nukeBridgeNames left the bridges file open.
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range fds {
		if dst, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name())); err == nil && dst == path {
			t.Errorf("descriptor %v of %v is open", fd.Name(), path)
		}
	}
	if got := logs.String(); got != "" {
		t.Errorf("log = %q", got)
	}

	// Bug: a line that is too long ended the list with no error.
	cliTWrite(t, *f_base, "bridges", "Bridge Existed VLANs\nb0 false 1\nb1 false "+strings.Repeat("x", 1<<16)+"\nb2 false 2\n")
	nukeBridgeNames(false)
	if want := "unable to read all of the bridges file: "; !strings.Contains(logs.String(), want) {
		t.Errorf("log = %q, want %q", logs, want)
	}
}

// Each step of nuke runs also after an error of an earlier step.
func TestNukeCommandErrors(t *testing.T) {
	nsTRegistry(t)
	ctrTNukeSeams(t)
	sysTShutdown(t)
	logs := nsTLog(t, log.ERROR)

	dir := nukeNetDir
	t.Cleanup(func() { nukeNetDir = dir })
	nukeNetDir = filepath.Join(t.TempDir(), "none")

	GetOrCreateNamespace("busy").scheduleStats = []*scheduleStat{{state: SchedulerRunning}}
	if err := os.Symlink("bridges", filepath.Join(*f_base, "bridges")); err != nil {
		t.Fatal(err)
	}
	// os.RemoveAll refuses a path that ends with a dot
	*f_base += "/."

	go cliNuke(nil, nil, nil)
	polltest.Within(t, "the shutdown", func() { <-shutdown })
	for _, want := range []string{
		"unable to destroy all namespaces: namespace busy: scheduler still running for namespace",
		"bridges: too many levels of symbolic links",
		"open " + nukeNetDir + ": no such file or directory",
		"RemoveAll " + *f_base + ": invalid argument",
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log has no %q:\n%s", want, logs)
		}
	}
}

func TestNukeCommand(t *testing.T) {
	testenv.RequirePrivileged(t)
	nsTRegistry(t)
	ctrTNukeSeams(t)
	sysTShutdown(t)
	logs := nsTLog(t, log.ERROR)

	calls := filepath.Join(t.TempDir(), "calls")
	nsTTool(t, "ovs-vsctl", `echo "$*" >> `+calls+`; case "$*" in *"del-br b1") exit 1; esac`)

	// only the links in this folder, which this test made
	dir := nukeNetDir
	t.Cleanup(func() { nukeNetDir = dir })
	nukeNetDir = t.TempDir()
	netTLink(t, "mega_tapsysT0", "sysTother")
	for _, name := range []string{"mega_tapsysT0", "mega_tapsysT1", "sysTother"} {
		cliTWrite(t, nukeNetDir, name, "")
	}

	GetOrCreateNamespace("lab")
	cliTWrite(t, *f_base, "bridges", "Bridge Existed VLANs\nb0 false 1\nb1 false 2\nb2 true 3\n")
	cliTWrite(t, *f_base, "minimega", "")

	go cliNuke(nil, nil, nil)
	polltest.Within(t, "the shutdown", func() { <-shutdown })

	if _, err := os.Stat(*f_base); !os.IsNotExist(err) {
		t.Errorf("base folder: %v", err)
	}
	if got := ListNamespaces(); len(got) != 1 || got[0] != DefaultNamespace {
		t.Errorf("namespaces = %q", got)
	}
	for name, want := range map[string]bool{"mega_tapsysT0": false, "sysTother": true} {
		if _, err := netlink.LinkByName(name); (err == nil) != want {
			t.Errorf("link %v: %v, want it to exist: %v", name, err, want)
		}
	}
	b, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"b0": true, "b1": true, "b2": false} {
		if got := strings.Contains(string(b), "del-br "+name+"\n"); got != want {
			t.Errorf("del-br %v ran: %v, want %v; calls:\n%s", name, got, want, b)
		}
	}
	for _, want := range []string{"b1 -- ", "mega_tapsysT1 -- "} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log has no %q:\n%s", want, logs)
		}
	}
}
