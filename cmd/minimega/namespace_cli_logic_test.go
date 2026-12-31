// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// Two commands at the same time wrote the map of the bridges.
func TestNamespaceBridgeRace(t *testing.T) {
	ns := nsTNew(t, "bridges")
	ns.Hosts = map[string]bool{}
	for i := range 200 {
		ns.Bridges[fmt.Sprintf("old%d", i)] = 1
	}

	nsTRace(
		func(i int) { runCmdOK(t, ns, fmt.Sprintf("ns bridge a%d", i)) },
		func(i int) { runCmdOK(t, ns, fmt.Sprintf("ns bridge b%d", i)) },
		func(i int) { runCmdOK(t, ns, fmt.Sprintf("ns del-bridge old%d", i)) },
	)

	if n := len(ns.Bridges); n != 400 {
		t.Errorf("the namespace has %d bridges, want 400", n)
	}
	if _, ok := ns.Bridges["old0"]; ok {
		t.Error("the namespace has a bridge that del-bridge removed")
	}
}

// "clear namespace" read the map of the bridges while "ns bridge" wrote it.
func TestClearNamespaceBridgeRace(t *testing.T) {
	ns := nsTNew(t, "clearrace")
	ns.Hosts = map[string]bool{}
	// the namespace stays, so that each clear reads its map
	ns.scheduleStats = []*scheduleStat{{state: SchedulerRunning}}

	clearNS := func(int) {
		if got, want := runCmdErr(t, nil, "clear namespace clearrace"), "scheduler still running for namespace"; got != want {
			t.Errorf("error = %q, want %q", got, want)
		}
	}
	nsTRace(clearNS, func(i int) {
		runCmdOK(t, nil, fmt.Sprintf("namespace clearrace ns bridge b%d", i))
	})

	clearNS(0)
	if len(ns.Bridges) != 0 {
		t.Errorf("bridges after a clear = %v, want none", ns.Bridges)
	}
}

// "ns bridge" read the hosts while "ns add-hosts" and "ns del-hosts" changed them.
func TestNamespaceBridgeHostsRace(t *testing.T) {
	ns := nsTNew(t, "bridgehosts")
	ns.Hosts = map[string]bool{}

	// "ns add-hosts" accepts only hosts of the mesh
	nsTRace(
		func(int) {
			// a set is much faster than a command
			for i := range 1000 {
				ns.setHosts([]map[string]bool{{"192.0.2.1": true, "192.0.2.2": true}, {}}[i%2])
			}
		},
		func(int) { runCmdOK(t, ns, "ns bridge br") },
	)
}

// "ns add-hosts" and "ns del-hosts" changed the hosts while each broadcast
// command read them.
func TestNamespaceHostsRace(t *testing.T) {
	ns := nsTNew(t, "hosts")

	nsTRace(
		func(i int) { runCmdOK(t, ns, []string{"ns del-hosts localhost", "ns add-hosts localhost"}[i%2]) },
		func(int) { runCmdOK(t, ns, "vm info") },
		// the result of these depends on the hosts at that time
		func(int) { runCmd(t, ns, "cc mount") },
		func(int) { runCmd(t, ns, "vm config schedule localhost") },
		func(int) { runCmd(t, ns, "ns schedule") },
		func(int) {
			if err := ns.schedule(nil, nil, func() {}); err != nil {
				t.Error(err)
			}
		},
		func(int) {
			if got := runCmdOK(t, ns, "ns hosts")[0].Response; got != "" && got != hostname {
				t.Errorf("hosts = %q, want %q or no host", got, hostname)
			}
		},
	)

	if got := runCmdOK(t, ns, "ns hosts")[0].Response; got != hostname {
		t.Errorf("hosts = %q, want %q", got, hostname)
	}
}

// "ns queueing" and "ns load" read the setting while the same command set it.
func TestNamespaceSettingsRace(t *testing.T) {
	ns := nsTNew(t, "settings")

	for _, tc := range []struct{ cmd, value, old string }{
		{"ns queueing", "true", "false"},
		{"ns load", "netcommit", "cpucommit"},
	} {
		t.Run(strings.Fields(tc.cmd)[1], func(t *testing.T) {
			nsTRace(
				func(int) { runCmdOK(t, ns, tc.cmd+" "+tc.value) },
				func(int) {
					if got := runCmdOK(t, ns, tc.cmd)[0].Response; got != tc.value && got != tc.old {
						t.Errorf("%v = %q, want %q or %q", tc.cmd, got, tc.value, tc.old)
					}
				},
			)
			if got := runCmdOK(t, ns, tc.cmd)[0].Response; got != tc.value {
				t.Errorf("%v = %q, want %q", tc.cmd, got, tc.value)
			}
		})
	}
}

// "vm launch" read the queueing setting while "ns queueing" set it.
func TestLaunchQueueingRace(t *testing.T) {
	ns := nsTNew(t, "launchrace")
	ns.QueueVMs = true // so that no VM launches

	nsTRace(
		func(i int) { runCmd(t, ns, fmt.Sprintf("vm launch kvm a%d", i)) },
		func(int) { runCmdOK(t, ns, "ns queueing true") },
	)

	if n := len(ns.queued()); n != 200 {
		t.Errorf("the queue has %d entries, want 200", n)
	}
}

// A "vm launch" that fails changes the queue while "ns queue" reads it.
func TestLaunchFailsUnqueuesRace(t *testing.T) {
	ns := nsTNew(t, "unqueuerace")
	ns.setHosts(map[string]bool{}) // so that each launch fails

	nsTRace(
		func(i int) {
			want := "namespace must contain at least one host to launch VMs"
			if r := runCmd(t, ns, fmt.Sprintf("vm launch kvm a%d", i)); len(r) != 1 || r[0].Error != want {
				t.Errorf("responses = %v, want the error %q", r, want)
			}
		},
		func(int) { runCmdOK(t, ns, "ns queue") },
	)

	if n := len(ns.queued()); n != 0 {
		t.Errorf("the queue has %d entries, want 0", n)
	}
}

func TestCCMountList(t *testing.T) {
	ns := nsTNew(t, "mountlist")
	ns.ccMounts = map[string]ccMount{"uuid-a": {Name: "a", Addr: "addr", Path: "/no/such/mount"}}
	t.Cleanup(func() { ns.ccMounts = nil })

	for _, hosts := range []map[string]bool{{hostname: true}, {}} {
		ns.setHosts(hosts)

		// this host answers one time, also when it is not in the namespace
		r := runCmdOK(t, ns, "cc mount")
		if len(r) != 1 {
			t.Fatalf("hosts %v: got %d responses, want 1", hosts, len(r))
		}
		if diff := cmp.Diff([][]string{{"a", "uuid-a", "addr", "/no/such/mount"}}, r[0].Tabular); diff != "" {
			t.Errorf("hosts %v: mounts (-want +got):\n%s", hosts, diff)
		}
	}
}

func TestNamespaceHosts(t *testing.T) {
	ns := nsTNew(t, "hosts")

	for _, tc := range []struct{ cmd, want, err string }{
		{"ns add-hosts localhost", hostname, ""},
		{"ns add-hosts nosuch", hostname, "unknown host: `nosuch`"},
		{"ns add-hosts h[", hostname, "invalid hosts -- "},
		{"ns del-hosts h[", hostname, "invalid hosts -- "},
		{"ns del-hosts nosuch", hostname, ""},
		{"ns del-hosts localhost", "", ""},
		{"ns add-hosts localhost,nosuch", "", "unknown host: `nosuch`"},
		{"ns add-hosts all", "", ""}, // the mesh has no peers
		{"ns add-hosts " + hostname, hostname, ""},
		{"ns del-hosts all", "", ""},
		{"ns add-hosts localhost,all", hostname, ""},
		{"ns del-hosts all", "", ""},
		{"ns add-hosts all,localhost", hostname, ""},
		{"ns del-hosts all", "", ""},
		{"ns add-hosts all,nosuch", "", "unknown host: `nosuch`"},
	} {
		if tc.err == "" {
			runCmdOK(t, ns, tc.cmd)
		} else if got := runCmdErr(t, ns, tc.cmd); !strings.HasPrefix(got, tc.err) {
			t.Errorf("%v: error = %q, want %q", tc.cmd, got, tc.err)
		}
		if got := runCmdOK(t, ns, "ns hosts")[0].Response; got != tc.want {
			t.Errorf("hosts after %q = %q, want %q", tc.cmd, got, tc.want)
		}
	}
}

// A new namespace has each peer and not this node. A range adds each of its
// hosts, and "ns hosts" prints ranges.
func TestNamespaceHostRanges(t *testing.T) {
	meshTHostname(t, "mm4")
	nsTRegistry(t)
	net := meshTStart(t)
	for _, name := range []string{"mm1", "mm2", "mm3"} {
		net.Join(name, nil)
	}
	ns := GetOrCreateNamespace("ranges")

	for _, tc := range []struct{ cmd, want string }{
		{"ns hosts", "mm[1-3]"},
		{"ns del-hosts mm2", "mm[1,3]"},
		{"ns del-hosts all", ""},
		{"ns add-hosts mm[1-2]", "mm[1-2]"},
		{"ns add-hosts localhost", "mm[1-2,4]"},
	} {
		runCmdOK(t, ns, tc.cmd)
		if got := runCmdOK(t, ns, "ns hosts")[0].Response; got != tc.want {
			t.Errorf("hosts after %q = %q, want %q", tc.cmd, got, tc.want)
		}
	}
}

func TestAddHostsList(t *testing.T) {
	setTestHostname()
	peers := map[string]bool{"p1": true, "p2": true}

	for _, tc := range []struct {
		names string
		want  []string
		err   string
	}{
		{"p1", []string{"p1"}, ""},
		{"localhost", []string{hostname}, ""},
		{"all", []string{"p1", "p2"}, ""},
		{"localhost,all", []string{hostname, "p1", "p2"}, ""},
		{"all,localhost", []string{hostname, "p1", "p2"}, ""},
		{"all,nosuch", nil, "unknown host: `nosuch`"},
	} {
		t.Run(tc.names, func(t *testing.T) {
			got, err := addHostsList(strings.Split(tc.names, ","), peers)
			if (err != nil || tc.err != "") && fmt.Sprint(err) != tc.err {
				t.Errorf("error = %v, want %q", err, tc.err)
			}
			slices.Sort(got)
			slices.Sort(tc.want)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("hosts (-want +got):\n%s", diff)
			}
		})
	}
}

func TestNamespaceSettings(t *testing.T) {
	ns := nsTNew(t, "settings")
	logs := nsTLog(t, log.WARN)

	for _, tc := range []struct{ cmd, value string }{
		{"ns load", "memcommit"},
		{"ns load", "netcommit"},
		{"ns load", "cpucommit"},
		{"ns queueing", "true"},
		{"ns queueing", "false"},
	} {
		runCmdOK(t, ns, tc.cmd+" "+tc.value)
		if got := runCmdOK(t, ns, tc.cmd)[0].Response; got != tc.value {
			t.Errorf("%v = %q, want %q", tc.cmd, got, tc.value)
		}
	}

	const warning = "queueing behavior changed when VMs already queued"
	if got := logs.String(); strings.Contains(got, warning) {
		t.Errorf("an empty queue gave the warning %q", got)
	}
	nsTQueue(ns, "", "a")
	runCmdOK(t, ns, "ns queueing true")
	if got := logs.String(); !strings.Contains(got, warning) {
		t.Errorf("warnings = %q, want %q", got, warning)
	}
}

func TestQueueCommand(t *testing.T) {
	ns := nsTNew(t, "queue")
	runCmdOK(t, ns, "ns queueing true")
	runCmdOK(t, ns, "vm launch kvm vm-[1-3]")
	runCmdOK(t, ns, "vm launch container 2")
	if got, want := runCmdErr(t, ns, "vm launch kvm x nosuch"), "config nosuch does not exist"; got != want {
		t.Errorf("error = %q, want %q", got, want)
	}
	if n := len(ns.queued()); n != 2 {
		t.Errorf("the queue has %d entries after an error, want 2", n)
	}

	got := runCmdOK(t, ns, "ns queue")[0].Response
	for _, want := range []string{
		"VMs: 3\nNames: vm-[1-3]\nVM Type: kvm\n",
		"VMs: 2\nNames: \nVM Type: container\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("queue = %q, want %q in it", got, want)
		}
	}

	runCmdOK(t, ns, "ns flush")
	if got := runCmdOK(t, ns, "ns queue")[0].Response; got != "" {
		t.Errorf("queue after a flush = %q, want an empty queue", got)
	}
}

func TestScheduleCommand(t *testing.T) {
	ns := nsTNew(t, "schedule")
	fails := func(cmd, want string) {
		t.Helper()
		if got := runCmdErr(t, ns, cmd); got != want {
			t.Errorf("%v: error = %q, want %q", cmd, got, want)
		}
	}

	runCmdOK(t, ns, "ns del-hosts all")
	fails("ns schedule", "namespace must contain at least one host to launch VMs")
	runCmdOK(t, ns, "ns add-hosts localhost")
	fails("ns schedule", "namespace must contain at least one queued VM to launch VMs")
	fails("ns schedule dry-run", "namespace must contain at least one queued VM to launch VMs")
	fails("ns schedule dump", "must run dry-run first")
	fails("ns schedule mv vm-1 "+hostname, "must run dry-run first")

	runCmdOK(t, ns, "ns queueing true")
	runCmdOK(t, ns, "vm launch kvm vm-[1-2]")

	want := [][]string{{"vm-1", hostname}, {"vm-2", hostname}}
	for _, cmd := range []string{"ns schedule dry-run", "ns schedule dump"} {
		r := runCmdOK(t, ns, cmd)[0]
		if diff := cmp.Diff([]string{"vm", "dst"}, r.Header); diff != "" {
			t.Errorf("%v: header (-want +got):\n%s", cmd, diff)
		}
		if diff := cmp.Diff(want, r.Tabular); diff != "" {
			t.Errorf("%v: rows (-want +got):\n%s", cmd, diff)
		}
	}

	fails("ns schedule mv nosuch "+hostname, "reassign nosuch: vm not found")
	fails("ns schedule mv vm-1 nosuch", "new dst host is not in namespace")
	fails("ns schedule mv v[ "+hostname, "unterminated '['")
	fails(`ns schedule mv "" `+hostname, "vm not found: ")
	if diff := cmp.Diff(want, runCmdOK(t, ns, "ns schedule dump")[0].Tabular); diff != "" {
		t.Errorf("schedule after the errors (-want +got):\n%s", diff)
	}

	ns.setHosts(map[string]bool{hostname: true, "h2": true})
	runCmdOK(t, ns, "ns schedule mv vm-1 h2")
	fails("ns schedule mv vm-2,nosuch h2", "reassign nosuch: vm not found")
	if diff := cmp.Diff(map[string]string{"vm-1": "h2", "vm-2": hostname}, nsTDump(t, ns)); diff != "" {
		t.Errorf("schedule after an unknown VM (-want +got):\n%s", diff)
	}
	runCmdOK(t, ns, "ns schedule mv vm-1 localhost")
	if diff := cmp.Diff(map[string]string{"vm-1": hostname, "vm-2": hostname}, nsTDump(t, ns)); diff != "" {
		t.Errorf("schedule after a move to localhost (-want +got):\n%s", diff)
	}

	// a new queue entry makes the schedule invalid
	runCmdOK(t, ns, "vm launch kvm vm-3")
	fails("ns schedule dump", "must run dry-run first")
}

// "ns flush" and "ns del-hosts" kept the assignment of a dry run, and the next
// launch used it.
func TestScheduleClearsAssignment(t *testing.T) {
	for _, tc := range []struct {
		cmd    string
		clears bool
		queued int
	}{
		{"ns flush", true, 0},
		{"ns del-hosts localhost", true, 1},
		{"ns del-hosts nosuch", false, 1},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			ns := nsTNew(t, "clears")
			ns.setHosts(map[string]bool{hostname: true, "h2": true})
			nsTQueue(ns, "", "aa")
			runCmdOK(t, ns, "ns schedule dry-run")

			runCmdOK(t, ns, tc.cmd)
			if n := len(ns.queued()); n != tc.queued {
				t.Errorf("the queue has %d entries, want %d", n, tc.queued)
			}
			if !tc.clears {
				if got := nsTDump(t, ns); len(got) != 1 {
					t.Errorf("dump = %v, want aa", got)
				}
				return
			}

			for _, cmd := range []string{"ns schedule dump", "ns schedule mv aa h2"} {
				if got, want := runCmd(t, ns, cmd)[0].Error, "must run dry-run first"; got != want {
					t.Errorf("%v: error = %q, want %q", cmd, got, want)
				}
			}
		})
	}
}

// nsTMeshSent returns the "mesh send" commands of the history, sorted.
func nsTMeshSent() []string {
	var res []string
	for _, line := range strings.Split(minicli.History(), "\n") {
		if strings.HasPrefix(line, "mesh send") {
			res = append(res, line)
		}
	}
	slices.Sort(res)
	return res
}

func TestNamespaceBridge(t *testing.T) {
	ns := nsTNew(t, "bridge")
	twoHosts := func() map[string]bool { return map[string]bool{"192.0.2.1": true, "192.0.2.2": true} }

	for _, tc := range []struct{ name, args, tunnel string }{
		{"default", "", "gre"},
		{"gre", " gre", "gre"},
		{"vxlan", " vxlan", "vxlan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns.setHosts(twoHosts())
			minicli.ClearHistory()
			t.Cleanup(minicli.ClearHistory)

			runCmdOK(t, ns, "ns bridge br-"+tc.name+tc.args)

			key, ok := ns.Bridges["br-"+tc.name]
			if !ok {
				t.Fatalf("bridges = %v, want br-%v", ns.Bridges, tc.name)
			}

			// each host gets the bridge and a tunnel to the other host
			var want []string
			for host, peer := range map[string]string{"192.0.2.1": "192.0.2.2", "192.0.2.2": "192.0.2.1"} {
				want = append(want,
					fmt.Sprintf(`mesh send %q bridge config "br-%v" rstp_enable=true`, host, tc.name),
					fmt.Sprintf(`mesh send %q bridge tunnel %v "br-%v" %v %v`, host, tc.tunnel, tc.name, peer, key))
			}
			slices.Sort(want)
			if diff := cmp.Diff(want, nsTMeshSent()); diff != "" {
				t.Errorf("commands (-want +got):\n%s", diff)
			}
		})
	}

	t.Run("key", func(t *testing.T) {
		ns.setHosts(twoHosts())
		t.Cleanup(minicli.ClearHistory)

		// VXLAN sends 24 bits of the key
		for range 20 {
			runCmdOK(t, ns, "ns bridge br-vxlan vxlan")
			if key := ns.Bridges["br-vxlan"]; key < 1 || key >= 1<<24 {
				t.Fatalf("key = %#x, want 1 to 0xffffff", key)
			}
		}
	})

	t.Run("one host", func(t *testing.T) {
		ns.setHosts(map[string]bool{"192.0.2.1": true})
		minicli.ClearHistory()
		t.Cleanup(minicli.ClearHistory)

		runCmd(t, ns, "ns bridge one")
		if got := nsTMeshSent(); len(got) != 0 {
			t.Errorf("commands = %q, want none", got)
		}
	})

	for _, tc := range []struct{ name, cmd, host, want string }{
		{"loopback", "ns bridge new", "127.0.0.1", "host has no non-loopback IP"},
		{"lookup", "ns bridge new", "h[", "failure looking up h["},
		{"empty name", `ns bridge ""`, "", "bridge name must not be empty string"},
		{"delete empty name", `ns del-bridge ""`, "", "bridge name must not be empty string"},
		{"delete unknown", "ns del-bridge new", "", "bridge is not associated with namespace"},
		{"delete fails", "ns del-bridge br-gre", "h[", "unterminated '['"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hosts := twoHosts()
			if tc.host != "" {
				hosts[tc.host] = true
			}
			ns.setHosts(hosts)

			if got := runCmdErr(t, ns, tc.cmd); !strings.Contains(got, tc.want) {
				t.Errorf("error = %q, want %q", got, tc.want)
			}
			if _, ok := ns.Bridges["br-gre"]; !ok || len(ns.Bridges) != 3 {
				t.Errorf("bridges after an error = %v, want the same 3", ns.Bridges)
			}
		})
	}

	ns.setHosts(twoHosts())
	runCmdOK(t, ns, "ns del-bridge br-gre")
	if _, ok := ns.Bridges["br-gre"]; ok || len(ns.Bridges) != 2 {
		t.Errorf("bridges after del-bridge = %v, want no br-gre", ns.Bridges)
	}
}

func TestClearNamespaceBridges(t *testing.T) {
	ns := nsTNew(t, "clearbr")
	ns.Bridges["br"] = 1
	ns.setHosts(map[string]bool{"192.0.2.1": true, "h[": true})

	if got := runCmdErr(t, nil, "clear namespace clearbr"); !strings.Contains(got, "unterminated '['") {
		t.Errorf("error = %q, want the error of del-bridge", got)
	}
	if !slices.Contains(ListNamespaces(), "clearbr") || len(ns.Bridges) != 1 {
		t.Errorf("namespaces %v, bridges %v after an error, want no change", ListNamespaces(), ns.Bridges)
	}

	ns.setHosts(map[string]bool{"192.0.2.1": true})
	runCmdOK(t, nil, "clear namespace clearbr")
	if slices.Contains(ListNamespaces(), "clearbr") || len(ns.Bridges) != 0 {
		t.Errorf("namespaces %v, bridges %v, want no clearbr and no bridge", ListNamespaces(), ns.Bridges)
	}

	// "all" does the same for each namespace
	twoHosts := map[string]bool{"192.0.2.1": true, "192.0.2.2": true}
	a, b := GetOrCreateNamespace("clear-a"), GetOrCreateNamespace("clear-b")
	a.setHosts(map[string]bool{"192.0.2.1": true, "h[": true})
	b.setHosts(twoHosts)
	a.Bridges["br-a"], b.Bridges["br-b"] = 1, 2

	if r := runCmd(t, nil, "clear namespace all"); len(r) != 1 || !strings.Contains(r[0].Error, "unterminated '['") {
		t.Errorf("responses = %v, want the error of del-bridge", r)
	}
	if got := ListNamespaces(); !slices.Contains(got, "clear-a") || !slices.Contains(got, "clear-b") {
		t.Errorf("namespaces after an error = %v, want clear-a and clear-b in it", got)
	}

	a.setHosts(twoHosts)
	b.Bridges["br-b"] = 2 // the command with the error can delete it
	minicli.ClearHistory()
	t.Cleanup(minicli.ClearHistory)

	runCmdOK(t, nil, "clear namespace all")
	want := []string{
		`mesh send "192.0.2.1" bridge destroy "br-a"`,
		`mesh send "192.0.2.1" bridge destroy "br-b"`,
		`mesh send "192.0.2.2" bridge destroy "br-a"`,
		`mesh send "192.0.2.2" bridge destroy "br-b"`,
	}
	if diff := cmp.Diff(want, nsTMeshSent()); diff != "" {
		t.Errorf("commands (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{DefaultNamespace}, ListNamespaces()); diff != "" {
		t.Errorf("namespaces (-want +got):\n%s", diff)
	}
}

func TestNamespaceRun(t *testing.T) {
	ns := nsTNew(t, "run")

	r := runCmdOK(t, ns, "ns run echo hi")
	if len(r) != 1 || r[0].Response != "hi" || r[0].Host != hostname {
		t.Errorf("responses = %v, want hi from %v", r, hostname)
	}

	ns.QueueVMs = true // so that no VM launches
	script := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(script, []byte("echo hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, cmd := range []string{
		"read f", "mesh send all echo hi", "ns run echo hi", "vm launch",
		// short forms
		"rea " + script, "mes send all echo hi", "ns ru echo hi", "vm lau kvm xx",
	} {
		for _, cmd := range []string{cmd, "namespace x " + cmd} {
			want := fmt.Sprintf("cannot run `%s` using `ns run`", cmd)
			if r := runCmd(t, ns, "ns run "+cmd); len(r) != 1 || r[0].Error != want {
				t.Errorf("ns run %v: responses = %v, want the error %q", cmd, r, want)
			}
		}
	}
	if n := len(ns.queued()); n != 0 {
		t.Errorf("the queue has %d entries, want 0", n)
	}
	if got := ListNamespaces(); slices.Contains(got, "x") {
		t.Errorf("namespaces = %v, want no x", got)
	}

	got := meshageExec(meshageCommand{Command: minicli.Command{Original: "ns run echo hi", Source: SourceMeshage}})
	if want := "cannot run `ns run echo hi` via meshage"; got.Error != want {
		t.Errorf("error over the mesh = %q, want %q", got.Error, want)
	}
}

func TestNamespaceSaveStatus(t *testing.T) {
	ns := nsTNew(t, "status")
	for id, status := range map[int]string{1: "completed", 2: "active"} {
		nsTKVM(t, ns, id, fmt.Sprintf("vm-%d", id), VM_PAUSED, func(map[string]interface{}) interface{} {
			return ret(map[string]interface{}{"status": status})
		})
	}

	r := runCmdOK(t, ns, "ns save")[0]
	if diff := cmp.Diff([]string{"completed", "total"}, r.Header); diff != "" {
		t.Errorf("header (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([][]string{{"1", "2"}}, r.Tabular); diff != "" {
		t.Errorf("status (-want +got):\n%s", diff)
	}

	ns.Hosts["h["] = true
	if got := runCmdErr(t, ns, "ns save"); got != "unterminated '['" {
		t.Errorf("error = %q, want the mesh error", got)
	}
}

func TestNewHostCCAutoUpdate(t *testing.T) {
	ns := nsTNew(t, "autoupdate")

	if err := ns.sendCCAutoUpdate([]string{"h["}); err != nil {
		t.Errorf("with no setting: %v", err)
	}

	ns.ccAutoUpdate.Store(ccAutoUpdateTrue)
	wantErr(t, ns.sendCCAutoUpdate([]string{"h["}), "unable to set cc auto-update on new hosts: ")
	if err := ns.sendCCAutoUpdate(nil); err != nil {
		t.Errorf("with no new host: %v", err)
	}
}

func TestNamespaceSuggest(t *testing.T) {
	nsTNew(t, "alpha")
	GetOrCreateNamespace("beta")

	for _, tc := range []struct {
		input string
		want  []string
	}{
		{"namespace a", []string{"alpha"}},
		{"namespace ", []string{"alpha", "beta", DefaultNamespace}},
		{"clear namespace a", []string{"all", "alpha"}},
		{"clear namespace b", []string{"beta"}},
		{"ns add-hosts l", []string{"localhost"}},
		{"ns add-hosts a", []string{"all"}},
		{"ns bridge a", nil}, // only the hostname has suggestions
	} {
		got := minicli.Suggest(tc.input)
		slices.Sort(got)
		if diff := cmp.Diff(tc.want, got, cmpopts.EquateEmpty()); diff != "" {
			t.Errorf("suggestions for %q (-want +got):\n%s", tc.input, diff)
		}
	}
}

// A host of the namespace can have no such bridge, for example after "ns add-hosts".
func TestNamespaceDelBridgeGone(t *testing.T) {
	ns := nsTNew(t, "delbridge")
	ns.setHosts(map[string]bool{hostname: true})
	cmds := []string{"ns del-bridge br", "clear namespace delbridge"}

	// Bug: with Open vSwitch down, the namespace forgot a bridge that exists
	nsTTool(t, "ovs-vsctl", "echo no database >&2; exit 1")
	for _, cmd := range cmds {
		ns.Bridges["br"] = 1
		if got := runCmdErr(t, ns, cmd); !strings.Contains(got, "no database") || len(ns.Bridges) != 1 {
			t.Errorf("%q with no database: error %q and bridges %v, want the error of ovs-vsctl and br", cmd, got, ns.Bridges)
		}
	}

	nsTTool(t, "ovs-vsctl", "exit 2")
	for _, cmd := range cmds {
		ns.Bridges["br"] = 1
		runCmdOK(t, ns, cmd)
		if len(ns.Bridges) != 0 {
			t.Errorf("bridges after %q = %v, want none", cmd, ns.Bridges)
		}
	}
}
