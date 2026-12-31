// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build live

package mesh

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/tests/live/harness"
)

const (
	clustersScript = "training/miniclass/scripts/20-clusters.mm"
	// the script gives its namespace and its bridge the same name
	clustersName = "sandwich"
)

// clustersVMs has the node of each VM of the script, and the start of the
// addresses that the VM shows.
var clustersVMs = map[string]struct{ host, ip string }{
	"router":   {head, "[10.0.0.1, 10.0.1.1"},
	"vm-left":  {peer, "[10.0.0."},
	"vm-right": {head, "[10.0.1."},
}

// testClusters runs the script of chapter 20 of the training course as
// written, and checks what the chapter shows.
func testClusters(t *testing.T) {
	docs := os.Getenv("LIVE_DOCS_DIR")
	if docs == "" {
		t.Skip("LIVE_DOCS_DIR not set")
	}

	harness.StageCourseImages(t)
	// an earlier run on the same nodes leaves its images on the peer
	for _, name := range []string{"miniccc.kernel", "miniccc.initrd"} {
		os.Remove(filepath.Join(peerFiles, name))
	}

	t.Cleanup(func() {
		// after a pass, ClustersClear clears the namespace and checks the nodes
		if t.Failed() {
			harness.Raw("clear namespace " + clustersName)
		}
	})

	if _, err := harness.RunScript(t, harness.Script{Path: filepath.Join(docs, clustersScript)}); err != nil {
		t.FailNow()
	}

	for _, node := range []string{head, peer} {
		tunnel := onNode(t, node, "shell ovs-vsctl --bare --columns=name find interface type=vxlan")
		if len(tunnel) != 1 {
			t.Errorf("VXLAN tunnels on %v = %v, want one", node, tunnel)
		} else if br := onNode(t, node, "shell ovs-vsctl iface-to-br "+tunnel[0]); !cmp.Equal(br, []string{clustersName}) {
			t.Errorf("VXLAN tunnel on %v is on bridge %v, want %v", node, br, clustersName)
		}
	}

	// the script does not wait for a slow guest
	harness.Eventually(t, 3*time.Minute, 3*time.Second, func() error {
		resps, err := harness.Raw("namespace " + clustersName + " vm info")
		if err != nil {
			return err
		}
		vms := map[string]harness.Row{}
		for _, row := range harness.ToRows(resps) {
			vms[row["name"]] = row
		}
		for name, want := range clustersVMs {
			vm := vms[name]
			if vm["host"] != want.host || vm["state"] != "RUNNING" || !strings.HasPrefix(vm["ip"], want.ip) {
				return fmt.Errorf("%v is %v on %q with addresses %v, want RUNNING on %v with %v...]", name, vm["state"], vm["host"], vm["ip"], want.host, want.ip)
			}
		}
		if len(vms) != len(clustersVMs) {
			return fmt.Errorf("VMs %v, want %v", harness.Keys(vms), harness.Keys(clustersVMs))
		}

		// the only command of the script is the ping from vm-left to the router
		resps, err = harness.Raw("namespace " + clustersName + " cc responses all")
		if err != nil {
			return err
		}
		if got := resps.String(); !strings.Contains(got, "3 packets received") {
			return fmt.Errorf("responses to the ping of vm-left = %q, want 3 packets received", got)
		}
		return nil
	})

	// the peer fetched the two images that vm-left needs, and no other
	for _, name := range []string{"miniccc.kernel", "miniccc.initrd"} {
		want, err := os.ReadFile(filepath.Join(harness.MMFiles, name))
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(peerFiles, name))
		if err != nil {
			t.Errorf("%v did not fetch %v: %v", peer, name, err)
		} else if !bytes.Equal(got, want) {
			t.Errorf("%v on %v has %d bytes and differs from the %d bytes on %v", name, peer, len(got), len(want), head)
		}
	}
	for _, name := range []string{"minirouter.kernel", "minirouter.initrd"} {
		if _, err := os.Stat(filepath.Join(peerFiles, name)); !os.IsNotExist(err) {
			t.Errorf("%v on %v: %v, want no such file", name, peer, err)
		}
	}
}

// clustersState is what a node holds for the script of chapter 20. The other
// VMs of this group are containers with no network.
type clustersState struct {
	Namespace, Bridge bool
	VMs, Taps, Ports  int
}

func clustersStateOn(t *testing.T, node string) clustersState {
	t.Helper()

	count := func(list []string, prefix string) (n int) {
		for _, s := range list {
			if strings.HasPrefix(s, prefix) {
				n++
			}
		}
		return n
	}

	// a VM runs as kvm, or with LIVE_QEMU as qemu-system-x86_64
	processes := onNode(t, node, "shell ps -e -o comm=")

	return clustersState{
		Namespace: count(onNode(t, node, "namespace"), clustersName) == 1,
		Bridge:    count(onNode(t, node, "shell ovs-vsctl list-br"), clustersName) == 1,
		VMs:       count(processes, "kvm") + count(processes, "qemu"),
		Taps:      count(onNode(t, node, "shell ls /sys/class/net"), "mega_tap"),
		// the taps and the tunnel
		Ports: count(onNode(t, node, "shell ovs-vsctl --bare --columns=name list interface"), "mega_tap"),
	}
}

// testClustersClear checks that a clear of the namespace on the first node
// removes the VMs, the ports, and the bridge with its tunnel on both nodes.
func testClustersClear(t *testing.T) {
	state := func() map[string]clustersState {
		return map[string]clustersState{head: clustersStateOn(t, head), peer: clustersStateOn(t, peer)}
	}

	want := map[string]clustersState{
		// router has two interfaces
		head: {Namespace: true, Bridge: true, VMs: 2, Taps: 3, Ports: 4},
		peer: {Namespace: true, Bridge: true, VMs: 1, Taps: 1, Ports: 2},
	}
	if diff := cmp.Diff(want, state()); diff != "" {
		t.Errorf("nodes before the clear (-want +got):\n%s", diff)
	}

	if _, err := harness.Raw("clear namespace " + clustersName); err != nil {
		t.Fatalf("clear namespace: %v", err)
	}

	harness.Eventually(t, time.Minute, 2*time.Second, func() error {
		if diff := cmp.Diff(map[string]clustersState{head: {}, peer: {}}, state()); diff != "" {
			return fmt.Errorf("nodes after the clear (-want +got):\n%s", diff)
		}
		return nil
	})
}

// onNode runs a command on one node and returns the words of its response, or
// the first column of a table.
func onNode(t *testing.T, node, cmd string) []string {
	t.Helper()

	if node != head {
		cmd = "mesh send " + node + " " + cmd
	}
	resps, err := harness.Raw(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if len(resps) != 1 || resps[0].Host != node {
		t.Fatalf("%q: want one response from %v, got %d: %v", cmd, node, len(resps), resps.String())
	}

	out := strings.Fields(resps[0].Response)
	for _, row := range resps[0].Tabular {
		out = append(out, row[0])
	}
	return out
}
