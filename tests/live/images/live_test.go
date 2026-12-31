// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build live

// Package images runs the examples of the documentation that need the images of
// misc/vmbetter_configs, which setup.sh builds with the vmbetter under test.
package images

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

// TestLive runs the examples that need the images that vmbetter built, one at
// a time: chapter 17 needs most of the memory of a CI runner.
func TestLive(t *testing.T) {
	p := func(name string, fn func(*testing.T), needs ...string) harness.Phase {
		return harness.Phase{Name: name, Fn: fn, Needs: needs}
	}

	harness.RunPhases(t, []harness.Phase{
		p("DiskImage", testDiskImage),
		p("ContainerFilesystem", testContainerFilesystem),

		// the initrd images and the container filesystem
		p("Chapter3", testChapter3),
		p("Chapter17", testChapter17, "ContainerFilesystem", "Chapter3"),

		// the disk image
		p("Lab", testLab, "DiskImage"),
		p("Dnsmasq", testDnsmasq, "DiskImage"),
		p("VMTypes", testVMTypes, "DiskImage"),

		// the filesystem of the router container
		p("RouterBasic", testRouterBasic, "ContainerFilesystem"),
		p("RouterOSPF", testRouterOSPF),
		p("RouterStatic", testRouterStatic, "DiskImage"),
		p("RouterOSPFLarge", testRouterOSPFLarge, "DiskImage"),

		p("ClearNamespace", testClearNamespace),
	})
}

// client is what waitClients expects of one VM.
type client struct {
	// address of each interface, in the order of the interfaces, or a start of
	// the address with a dot at its end; nil for a VM whose addresses do not matter
	ips []string
}

// waitClients waits until the namespace has exactly the VMs in want, each with
// a connected miniccc and its addresses.
func waitClients(t *testing.T, timeout time.Duration, want map[string]client) map[string]harness.Row {
	t.Helper()

	var vms map[string]harness.Row

	harness.Eventually(t, timeout, 2*time.Second, func() error {
		resps, err := harness.Run("vm info")
		if err != nil {
			return err
		}

		vms = map[string]harness.Row{}
		for _, row := range harness.ToRows(resps) {
			vms[row["name"]] = row
		}
		if len(vms) != len(want) {
			return fmt.Errorf("%d VMs (%v), want %d", len(vms), harness.Keys(vms), len(want))
		}

		// name the VMs that are not ready, and not only the first one
		var waiting []string
		for _, name := range harness.Keys(want) {
			vm := vms[name]
			if vm["state"] != "RUNNING" || vm["cc_active"] != "true" || !hasAddresses(vm["ip"], want[name].ips) {
				waiting = append(waiting, fmt.Sprintf("%v (state %q, cc_active %q, ip %q)", name, vm["state"], vm["cc_active"], vm["ip"]))
			}
		}
		if len(waiting) > 0 {
			return fmt.Errorf("%d of %d VMs are not ready: %v", len(waiting), len(want), strings.Join(waiting, ", "))
		}

		return nil
	})

	return vms
}

// hasAddresses reports whether the "ip" column of a VM has the addresses in
// want, in the same order (see client).
func hasAddresses(column string, want []string) bool {
	ips := harness.List(column)
	if len(want) > 0 && len(ips) != len(want) {
		return false
	}
	for i, addr := range want {
		if ips[i] != addr && !(strings.HasSuffix(addr, ".") && strings.HasPrefix(ips[i], addr)) {
			return false
		}
	}
	return true
}

// address returns the address of a VM with one interface.
func address(vm harness.Row) string { return strings.Trim(vm["ip"], "[]") }

// testDiskImage checks that the image of "vmbetter -disk" boots from its own
// boot loader and finds its root filesystem by UUID.
func testDiskImage(t *testing.T) {
	waitClients(t, 3*time.Minute, map[string]client{"disk": {}})

	cmdline := harness.CCOK(t, "disk", "cat /proc/cmdline")
	_, uuid, ok := strings.Cut(cmdline, "root=UUID=")
	if !ok {
		t.Fatalf("the kernel arguments %q do not name the UUID of the root filesystem", cmdline)
	}
	uuid, _, _ = strings.Cut(strings.TrimSpace(uuid), " ")

	root := strings.Fields(harness.CCOK(t, "disk", "findmnt -no SOURCE,UUID,OPTIONS /"))
	if len(root) != 3 || !strings.HasPrefix(root[0], "/dev/") || root[1] != uuid || !strings.HasPrefix(root[2], "rw") {
		t.Errorf("the root filesystem is %v, want a disk with UUID %v, mounted rw", root, uuid)
	}

	if motd := harness.CCOK(t, "disk", "cat /etc/motd"); !strings.Contains(motd, "client built with vmbetter") {
		t.Errorf("/etc/motd is %q, want the text of client.conf", motd)
	}
}

// testContainerFilesystem unpacks the filesystem that "vmbetter -rootfs" built,
// as chapter 17 does before its script.
func testContainerFilesystem(t *testing.T) {
	start := time.Now()
	harness.MustRun(t, "vm config filesystem tar:minicccfs.tar.gz")
	t.Logf("unpacked minicccfs.tar.gz in %v", time.Since(start).Round(time.Second))

	want := filepath.Join(harness.MMFiles, "minicccfs")
	if got := harness.MustText(t, "vm config filesystem"); got != want {
		t.Errorf("vm config filesystem is %q, want %q", got, want)
	}
	harness.MustRun(t, "clear vm config")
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
		if ns := row["namespace"]; ns != "minimega" {
			t.Errorf("namespace %v still exists", ns)
		}
	}
}
