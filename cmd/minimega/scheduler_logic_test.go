// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"
)

// nsTQueued returns a queue entry. A coschedule of -1 is no limit.
func nsTQueued(host, colocate string, coschedule int64, names ...string) *QueuedVMs {
	q := &QueuedVMs{Names: names, VMType: KVM, VMConfig: NewVMConfig()}
	q.Schedule, q.Colocate, q.Coschedule = host, colocate, coschedule
	return q
}

// nsTTwoHosts returns the empty hosts h1 and h2.
func nsTTwoHosts() []*HostStats {
	return []*HostStats{androidSchedulerHost("h1", 0, 0), androidSchedulerHost("h2", 0, 0)}
}

// nsTPlacement checks one random schedule: each VM is placed one time, on its
// pinned host, with its colocated VM, and within the limits of the host.
func nsTPlacement(t *rapid.T) {
	var hosts []*HostStats
	before, android := map[string]int{}, map[string]int{}
	numHosts := rapid.IntRange(2, 5).Draw(t, "hosts")
	for i := range numHosts {
		h := androidSchedulerHost(
			fmt.Sprintf("h%d", i),
			uint64(rapid.IntRange(0, 3).Draw(t, "commit")),
			rapid.SampledFrom([]int{0, MaxAndroidVMsPerHost - 1, MaxAndroidVMsPerHost}).Draw(t, "android"),
		)
		h.VMs = h.AndroidVMs
		before[h.Name], android[h.Name] = h.VMs, h.AndroidVMs
		hosts = append(hosts, h)
	}

	var queue []*QueuedVMs
	var names []string
	want := map[string]*QueuedVMs{}
	canFail := false
	for i := range rapid.IntRange(1, 8).Draw(t, "entries") {
		q := nsTQueued("", "", -1)
		for j := range rapid.IntRange(1, 3).Draw(t, "names") {
			q.Names = append(q.Names, fmt.Sprintf("v%d-%d", i, j))
		}
		switch rapid.IntRange(0, 2).Draw(t, "place") {
		case 1:
			q.Schedule = fmt.Sprintf("h%d", rapid.IntRange(0, numHosts-1).Draw(t, "pin"))
		case 2:
			if len(names) > 0 {
				q.Colocate = rapid.SampledFrom(names).Draw(t, "peer")
			}
		}
		if rapid.IntRange(0, 4).Draw(t, "limited") == 0 {
			q.Coschedule = int64(rapid.IntRange(0, 5).Draw(t, "coschedule"))
			canFail = true
		}
		if rapid.IntRange(0, 2).Draw(t, "type") == 0 {
			q.VMType = ANDROID
			canFail = true
		}
		for _, name := range q.Names {
			want[name] = q
		}
		names = append(names, q.Names...)
		queue = append(queue, q)
	}
	by := rapid.SampledFrom([]string{"cpucommit", "memcommit", "netcommit"}).Draw(t, "sort")

	res, err := schedule(queue, hosts, hostSortByFns[by])
	if err != nil {
		if !canFail {
			t.Fatalf("no limit and no Android VM, but schedule failed: %v", err)
		}
		return
	}

	at := map[string]string{}
	for host, qs := range res {
		vms, limit := before[host], -1
		for _, q := range qs {
			for _, name := range q.Names {
				if at[name] != "" {
					t.Fatalf("%v is on %v and %v", name, at[name], host)
				}
				at[name] = host
				vms++
				if q.VMType == ANDROID {
					android[host]++
				}
			}
			if c := int(q.Coschedule); c != -1 && (limit == -1 || c+1 < limit) {
				limit = c + 1
			}
		}
		if limit != -1 && vms > limit {
			t.Fatalf("%v has %d VMs, limit %d", host, vms, limit)
		}
		if android[host] > MaxAndroidVMsPerHost {
			t.Fatalf("%v has %d Android VMs, limit %d", host, android[host], MaxAndroidVMsPerHost)
		}
	}

	if len(at) != len(want) {
		t.Fatalf("placed %d VMs, want %d", len(at), len(want))
	}
	for name, q := range want {
		if q.Schedule != "" && at[name] != q.Schedule {
			t.Fatalf("%v is on %v, want its pin %v", name, at[name], q.Schedule)
		}
		if q.Colocate != "" && at[name] != at[q.Colocate] {
			t.Fatalf("%v is on %v, its peer %v is on %v", name, at[name], q.Colocate, at[q.Colocate])
		}
	}
}

func TestSchedulePlacementRules(t *testing.T) { rapid.Check(t, nsTPlacement) }

func FuzzSchedulePlacement(f *testing.F) { f.Fuzz(rapid.MakeFuzz(nsTPlacement)) }

func TestScheduleErrors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		hosts []*HostStats
		queue []*QueuedVMs
		want  string
	}{
		{"no hosts", nil, []*QueuedVMs{nsTQueued("", "", -1, "a")}, "no hosts to schedule VMs on"},
		{"unknown pin", nsTTwoHosts(), []*QueuedVMs{nsTQueued("h9", "", -1, "a")}, "VM scheduled on unknown host: `h9`"},
		{"colocated with each other", nsTTwoHosts(), []*QueuedVMs{nsTQueued("", "b", -1, "a"), nsTQueued("", "a", -1, "b")}, "nonexistent colocate VMs: [a, b]"},
		{"colocated with no VM", nsTTwoHosts(), []*QueuedVMs{nsTQueued("", "", -1, "a"), nsTQueued("", "foo", -1, "b")}, "nonexistent colocate VMs: [foo]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := schedule(tc.queue, tc.hosts, cpuCommit)
			wantErr(t, err, tc.want)
			if res != nil {
				t.Errorf("schedule = %v, want nil", res)
			}
		})
	}
}

func TestSchedulePinLocalhost(t *testing.T) {
	setTestHostname()

	// the other host has less load
	hosts := []*HostStats{androidSchedulerHost(hostname, 5, 0), androidSchedulerHost("h2", 0, 0)}
	res, err := schedule([]*QueuedVMs{nsTQueued(Localhost, "", -1, "a")}, hosts, cpuCommit)
	if err != nil {
		t.Fatal(err)
	}
	if !scheduledVMNames(res[hostname])["a"] || len(res) != 1 {
		t.Errorf("schedule = %v, want a on %v only", res, hostname)
	}
}

// The lowest coschedule value of the VMs on a host is the limit of the host.
func TestScheduleLowersLimit(t *testing.T) {
	queue := func() []*QueuedVMs {
		return []*QueuedVMs{nsTQueued("h1", "", 3, "a"), nsTQueued("", "a", 1, "b")}
	}

	res, err := schedule(queue(), nsTTwoHosts(), cpuCommit)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(map[string]bool{"a": true, "b": true}, scheduledVMNames(res["h1"])); diff != "" {
		t.Errorf("VMs on h1 (-want +got):\n%s", diff)
	}

	_, err = schedule(append(queue(), nsTQueued("", "a", -1, "c")), nsTTwoHosts(), cpuCommit)
	wantErr(t, err, "too many VMs scheduled on h1")
}

// The scheduler sorts the queue in the order that QueuedVMs.Less documents.
func TestQueueOrder(t *testing.T) {
	want := []string{"pin-limit", "pin", "limit-low", "limit-high", "peers", "group-1", "single"}
	r := rand.New(rand.NewSource(1))

	for range 50 {
		queue := []*QueuedVMs{
			nsTQueued("h1", "", 30, "pin-limit"),
			nsTQueued("h1", "", -1, "pin"),
			nsTQueued("", "", 20, "limit-low"),
			nsTQueued("", "", 25, "limit-high"),
			nsTQueued("", "", -1, "peers"),
			nsTQueued("", "peers", -1, "floating-1"),
			nsTQueued("", "peers", -1, "floating-2"),
			nsTQueued("", "", -1, "group-1", "group-2"),
			nsTQueued("", "", -1, "single"),
		}
		r.Shuffle(len(queue), func(i, j int) { queue[i], queue[j] = queue[j], queue[i] })

		if _, err := schedule(queue, nsTTwoHosts(), cpuCommit); err != nil {
			t.Fatal(err)
		}

		var got []string
		for _, q := range queue {
			// these are placed with their peer, so their order does not matter
			if !strings.HasPrefix(q.Names[0], "floating") {
				got = append(got, q.Names[0])
			}
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatalf("queue order (-want +got):\n%s", diff)
		}
	}
}
