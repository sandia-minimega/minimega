// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// meshTBadVM is a container that does not know its IP address.
type meshTBadVM struct{ *ContainerVM }

func (vm meshTBadVM) Info(field string) (string, error) {
	if field == "ip" {
		return "", errors.New("no ip")
	}
	return vm.ContainerVM.Info(field)
}

// Copy keeps the type, because vm info copies each VM.
func (vm meshTBadVM) Copy() VM { return vm }

func TestViz(t *testing.T) {
	meshTHostname(t, "me")
	net := meshTStart(t)
	ns := cliTNamespace(t, "mesh-viz")
	ns.setHosts(map[string]bool{"me": true, "kn1": true})
	logged := cliTLog(t)

	vms := map[int]VM{}
	add := func(id int, name string, state VMState, nets ...NetConfig) *ContainerVM {
		vm := nsTVM(id, ns.Name, name)
		vm.State, vm.Networks = state, nets
		vms[id] = vm
		return vm
	}
	add(1, "building", VM_BUILDING)
	add(2, "running", VM_RUNNING, NetConfig{VLAN: 101, IP4: "10.0.0.2", IP6: "fe80::2"}, NetConfig{VLAN: 102})
	add(3, "paused", VM_PAUSED, NetConfig{VLAN: 101, IP4: "10.0.0.3"})
	add(4, "quit", VM_QUIT)
	add(5, "error", VM_ERROR)
	// Bug: a node -1 joined all the disconnected interfaces
	add(7, "unplugged", VM_RUNNING, NetConfig{VLAN: DisconnectedVLAN})
	vms[6] = meshTBadVM{add(6, "bad", VM_RUNNING, NetConfig{VLAN: 103})}
	ns.VMs = VMs{m: vms}

	meshTPeer(t, net, "kn1", func(m *meshage.Message) interface{} {
		vm := nsTVM(1, ns.Name, "remote")
		vm.Host, vm.State, vm.Networks = "kn1", VM_RUNNING, NetConfigs{{VLAN: 104}}
		resp := meshageResponse{TID: m.Body.(meshageCommand).TID}
		resp.Host, resp.Data = "kn1", []VM{vm}
		return resp
	})

	path := filepath.Join(t.TempDir(), "viz.dot")
	runCmdOK(t, ns, "viz "+path)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	head, body, ok := strings.Cut(string(b), "overlap=false;\n")
	body, closed := strings.CutSuffix(body, "\n}")
	if want := "graph minimega {\nsize=\"8,11\";\n"; !ok || !closed || head != want {
		t.Fatalf("the file does not start with %q or does not end with a bracket:\n%s", want, b)
	}
	got := strings.Split(body, "\n") // the VMs and the VLANs have no order
	slices.Sort(got)
	want := []string{
		`"kn1:remote:1:[]:[]" -- 104`,
		`"kn1:remote:1:[]:[]" [style=filled, color=green];`,
		`"me:building:1:[]:[]" [style=filled, color=yellow];`,
		`"me:error:5:[]:[]" [style=filled, color=red];`,
		`"me:paused:3:[10.0.0.3]:[]" -- 101`,
		`"me:paused:3:[10.0.0.3]:[]" [style=filled, color=yellow];`,
		`"me:quit:4:[]:[]" [style=filled, color=blue];`,
		`"me:running:2:[10.0.0.2, ]:[fe80::2, ]" -- 101`,
		`"me:running:2:[10.0.0.2, ]:[fe80::2, ]" -- 102`,
		`"me:running:2:[10.0.0.2, ]:[fe80::2, ]" [style=filled, color=green];`,
		`"me:unplugged:7:[]:[]" [style=filled, color=green];`,
		"101;",
		"102;",
		"104;",
	}
	slices.Sort(want)
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("lines of the VMs and the VLANs (-want +got):\n%s", diff)
	}
	if n := logged("bad VM info for me:6: no ip"); n != 1 {
		t.Errorf("the VM with no IP address was logged %d times, want 1", n)
	}

	if got, want := runCmdErr(t, ns, "viz /nonexistent/x"), "open /nonexistent/x: no such file or directory"; got != want {
		t.Errorf("viz to a bad path: error %q, want %q", got, want)
	}
}

// Bug: viz only logged the error of a host, and succeeded with a file that has
// no VMs of the host.
func TestVizHostError(t *testing.T) {
	meshTHostname(t, "me")
	net := meshTStart(t)
	ns := cliTNamespace(t, "mesh-viz-error")
	ns.VMs = VMs{m: map[int]VM{1: nsTVM(1, ns.Name, "local")}}
	for _, resp := range []minicli.Response{{Host: "kn1", Error: "broken"}, {Host: "kn4", Data: "no VMs"}} {
		meshTPeer(t, net, resp.Host, func(m *meshage.Message) interface{} {
			return meshageResponse{TID: m.Body.(meshageCommand).TID, Response: resp}
		})
	}

	path := filepath.Join(t.TempDir(), "viz.dot")
	check := func(when, want string, hosts ...string) {
		t.Helper()

		set := map[string]bool{"me": true}
		for _, host := range hosts {
			set[host] = true
		}
		ns.setHosts(set)
		if got := runCmdErr(t, ns, "viz "+path); got != want {
			t.Errorf("%s: error = %q, want %q", when, got, want)
		}
		if b, err := os.ReadFile(path); err != nil || !strings.Contains(string(b), `"me:local:1:`) || !strings.HasSuffix(string(b), "}") {
			t.Errorf("%s: the file = %q, %v; want the graph with the VM of this host", when, b, err)
		}
	}

	check("error of a host", "no VMs from kn1: broken", "kn1")
	check("other data from a host", "unknown data field in `vm info` from kn4", "kn4")
	// Bug: the mesh skips such a host, so it gave no error
	check("hosts with no route", "no VMs from kn1: broken\nno VMs from kn2\nno VMs from kn3", "kn3", "kn2", "kn1")
	// Bug: the error was "no VMs from me", but only the VMs of the others are missing
	net.SetHook(func(_, to string, _ interface{}) (bool, error) { return false, errors.New("no ACK from " + to) })
	check("failed send", "no ACK from kn1\nno VMs from kn1\nno VMs from kn2", "kn1", "kn2")
}
