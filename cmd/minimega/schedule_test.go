// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

func TestLaunchedCount(t *testing.T) {
	vmErr := errors.New("vm failed")
	batchErr := launchBatchError{errors.New("no file")}

	for _, tt := range []struct {
		total int
		errs  []error
		want  int
	}{
		{10, nil, 10},
		{10, []error{vmErr, vmErr}, 8},
		{10, []error{batchErr}, 0},
		{10, []error{vmErr, fmt.Errorf("wrapped: %w", batchErr)}, 0},
		{1, []error{vmErr, vmErr}, 0},
	} {
		if got := launchedCount(tt.total, tt.errs); got != tt.want {
			t.Errorf("launchedCount(%d, %v) = %d, want %d", tt.total, tt.errs, got, tt.want)
		}
	}
}

// stubScheduleLaunch replaces scheduleLaunch with fn for the test. A nil fn
// reports that each VM launched.
func stubScheduleLaunch(t *testing.T, fn func(n *Namespace, host string, q *QueuedVMs) scheduleResult) {
	t.Helper()

	old := scheduleLaunch
	t.Cleanup(func() { scheduleLaunch = old })

	if fn == nil {
		fn = func(_ *Namespace, host string, q *QueuedVMs) scheduleResult {
			return scheduleResult{host: host, launched: len(q.Names)}
		}
	}
	scheduleLaunch = fn
}

// TestScheduleParallel checks that each host has at most the limit of
// launches in progress, that the hosts launch at the same time, and that the
// stats count VMs.
func TestScheduleParallel(t *testing.T) {
	oldParallel := *f_firecrackerLaunchParallel
	t.Cleanup(func() { *f_firecrackerLaunchParallel = oldParallel })
	*f_firecrackerLaunchParallel = 3

	var mu sync.Mutex
	running, most := map[string]int{}, map[string]int{}

	// each launch waits until release is closed
	release := make(chan struct{})
	over := make(chan struct{}, 20)

	stubScheduleLaunch(t, func(n *Namespace, host string, q *QueuedVMs) scheduleResult {
		mu.Lock()
		running[host]++
		most[host] = max(most[host], running[host])
		if running[host] > 3 {
			over <- struct{}{}
		}
		mu.Unlock()

		<-release

		mu.Lock()
		running[host]--
		mu.Unlock()

		// the VMs with names that start with "bad" fail
		res := scheduleResult{host: host}
		for _, name := range q.Names {
			if strings.HasPrefix(name, "bad") {
				res.failed++
			} else {
				res.launched++
			}
		}
		if res.failed > 0 {
			res.err = "bad VM"
		}
		return res
	})

	assignment := map[string][]*QueuedVMs{}
	for _, host := range []string{"h1", "h2"} {
		for i := 0; i < 10; i++ {
			assignment[host] = append(assignment[host], &QueuedVMs{
				Names: []string{fmt.Sprintf("%v-a%d", host, i), fmt.Sprintf("%v-b%d", host, i)},
			})
		}
	}
	assignment["h1"][0].Names = append(assignment["h1"][0].Names, "bad1")

	n := &Namespace{Name: "test"}
	n.queue = []*QueuedVMs{{Names: make([]string, 41)}}

	scheduled := make(chan error, 1)
	go func() { scheduled <- n.schedule(assignment, n.queue) }()

	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)

	polltest.Until(t, "3 launches are in progress on each host", func() bool {
		mu.Lock()
		defer mu.Unlock()

		return running["h1"] >= 3 && running["h2"] >= 3
	})

	select {
	case <-over:
		t.Error("a host has more than 3 launches in progress")
	case <-time.After(50 * time.Millisecond):
	}

	unblock()
	if err := <-scheduled; err != nil {
		t.Fatal(err)
	}

	for _, host := range []string{"h1", "h2"} {
		if most[host] != 3 {
			t.Errorf("host %v had at most %d launches in progress, want 3", host, most[host])
		}
	}

	stats := n.scheduleStats[len(n.scheduleStats)-1]
	if stats.launched != 40 || stats.failures != 1 || stats.total != 41 {
		t.Errorf("launched %d, failures %d, total %d, want 40, 1, 41", stats.launched, stats.failures, stats.total)
	}
}

func TestMeshageVMResponseWait(t *testing.T) {
	tid1, wait1 := meshageVMResponseWait()
	tid2, wait2 := meshageVMResponseWait()
	defer meshageVMResponseDone(tid1)
	defer meshageVMResponseDone(tid2)

	if tid1 == tid2 {
		t.Fatalf("two waits got TID %d", tid1)
	}

	meshageVMResponseDeliver(meshageVMResponse{TID: tid2, Launched: 2})
	meshageVMResponseDeliver(meshageVMResponse{TID: tid1, Launched: 1})
	// a response that no launch waits for is dropped
	meshageVMResponseDeliver(meshageVMResponse{TID: tid1, Launched: 99})

	for _, tt := range []struct {
		wait <-chan meshageVMResponse
		want int
	}{{wait1, 1}, {wait2, 2}} {
		select {
		case resp := <-tt.wait:
			if resp.Launched != tt.want {
				t.Errorf("got response %d, want %d", resp.Launched, tt.want)
			}
		case <-time.After(time.Second):
			t.Fatalf("no response %d", tt.want)
		}
	}

	meshageVMResponsesLock.Lock()
	_, ok1 := meshageVMResponses[tid1]
	meshageVMResponsesLock.Unlock()
	if ok1 {
		t.Error("the wait for a delivered response is still registered")
	}
}

func TestVMConflicts(t *testing.T) {
	vms := []namespaceVM{{name: "taken", uuid: "u1"}}

	for _, tt := range []struct {
		q        *QueuedVMs
		want     string
		warnings int
	}{
		{&QueuedVMs{Names: []string{"free", ""}}, "", 0},
		{&QueuedVMs{Names: []string{"free", "taken"}}, "name `taken`", 0},
		{&QueuedVMs{Names: []string{"free"}, VMConfig: VMConfig{BaseConfig: BaseConfig{UUID: "u1"}}}, "UUID `u1`", 0},
		// a name that differs only in letter case gives a warning
		{&QueuedVMs{Names: []string{"free", "Taken"}}, "", 1},
	} {
		warnings, err := vmConflicts(vms, []*QueuedVMs{tt.q})
		if tt.want == "" && err != nil {
			t.Errorf("%v: %v, want no error", tt.q.Names, err)
		}
		if tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
			t.Errorf("%v: %v, want an error with %q", tt.q.Names, err, tt.want)
		}
		if len(warnings) != tt.warnings {
			t.Errorf("%v: warnings %q, want %d", tt.q.Names, warnings, tt.warnings)
		}
		for _, w := range warnings {
			if !strings.Contains(w, "conflicts with existing vm `taken`") {
				t.Errorf("%v: unexpected warning %q", tt.q.Names, w)
			}
		}
	}
}

// TestQueueIndex checks that queued names and UUIDs conflict with each other,
// and that the index starts again when the VMs leave the queue.
func TestQueueIndex(t *testing.T) {
	stubScheduleLaunch(t, nil)

	n := queueTestNamespace(t, nil, nil)
	n.QueueVMs = true

	withUUID := VMConfig{BaseConfig: BaseConfig{UUID: "u1"}}

	if _, err := n.Queue("a[1-3]", KVM, VMConfig{}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Queue("a2", KVM, VMConfig{}); err == nil || !strings.Contains(err.Error(), "already queued") {
		t.Errorf("Queue of a queued name = %v, want already queued", err)
	}
	if _, err := n.Queue("u1", KVM, withUUID); err != nil {
		t.Errorf("Queue of a new UUID = %v", err)
	}
	if _, err := n.Queue("u2", KVM, withUUID); err == nil || !strings.Contains(err.Error(), "already queued with UUID `u1`") {
		t.Errorf("Queue of a queued UUID = %v, want already queued with UUID", err)
	}
	if _, err := n.Queue("b1", KVM, VMConfig{}); err != nil {
		t.Errorf("Queue of a new name = %v", err)
	}
	// the index also finds a queued name that differs only in letter case
	warnings, err := n.Queue("B1", KVM, VMConfig{})
	if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0], "conflicts with queued vm `b1`") {
		t.Errorf("Queue of a name in another letter case = %q, %v, want one warning", warnings, err)
	}

	if err := cliNamespaceFlush(n, nil, &minicli.Response{}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Queue("a2", KVM, withUUID); err != nil {
		t.Errorf("Queue after ns flush = %v", err)
	}

	if err := n.Schedule(false); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Queue("a2", KVM, withUUID); err != nil {
		t.Errorf("Queue after the launch of the queue = %v", err)
	}
}

// TestScheduleConflict checks that, with queueing, the launch of the queue
// refuses the name and the UUID of a VM in the namespace.
func TestScheduleConflict(t *testing.T) {
	for _, tt := range []struct {
		name, uuid, want string
	}{
		{"web1", "", "vm already exists with name `web1`"},
		{"web2", "u1", "vm already exists with UUID `u1`"},
	} {
		ns := queueTestNamespace(t, []string{"web1"}, nil)
		ns.QueueVMs = true
		ns.VMs.m[0].(*KvmVM).UUID = "u1"

		if _, err := ns.Queue(tt.name, KVM, VMConfig{BaseConfig: BaseConfig{UUID: tt.uuid}}); err != nil {
			t.Fatal(err)
		}
		if _, err := ns.scheduleResponse(true, nil); err == nil || err.Error() != tt.want {
			t.Errorf("schedule of %q with UUID %q = %v, want %q", tt.name, tt.uuid, err, tt.want)
		}
	}
}

// TestLaunchingVMsInNamespace checks that the names, the UUIDs, and the hosts
// of the VMs that are launching count in the checks of the namespace.
// `vm info` does not report these VMs.
func TestLaunchingVMsInNamespace(t *testing.T) {
	oldHostname := hostname
	t.Cleanup(func() { hostname = oldHostname })
	hostname = "testhost"

	ns := queueTestNamespace(t, nil, nil)
	ns.vmID = NewCounter()
	t.Cleanup(ns.vmID.Stop)

	started, release := make(chan struct{}, 2), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	stubScheduleLaunch(t, func(_ *Namespace, host string, q *QueuedVMs) scheduleResult {
		started <- struct{}{}
		<-release
		return scheduleResult{host: host, launched: len(q.Names)}
	})

	// the scheduler names the second VM vm-0
	ns.queue = []*QueuedVMs{
		{Names: []string{"web"}, VMType: KVM, VMConfig: VMConfig{BaseConfig: BaseConfig{UUID: "u1"}}},
		{Names: []string{""}, VMType: KVM},
	}

	launched := make(chan error, 1)
	go func() { launched <- ns.Schedule(false) }()
	t.Cleanup(unblock)

	<-started
	<-started

	// a VM that has no name yet is not the VM of an empty colocate setting
	ns.startLaunch(map[string][]*QueuedVMs{"h2": {{Names: []string{""}}}}, nil)

	for _, queueing := range []bool{false, true} {
		ns.QueueVMs = queueing

		for _, tt := range []struct {
			name, uuid, want string
		}{
			{"web", "", "vm already exists with name `web`"},
			{"db,web", "", "vm already exists with name `web`"},
			{"vm-0", "", "vm already exists with name `vm-0`"},
			{"db", "u1", "vm already exists with UUID `u1`"},
		} {
			_, err := ns.Queue(tt.name, KVM, VMConfig{BaseConfig: BaseConfig{UUID: tt.uuid}})
			if err == nil || err.Error() != tt.want {
				t.Errorf("queueing %v: Queue(%q) with UUID %q = %v, want %q", queueing, tt.name, tt.uuid, err, tt.want)
			}
		}

		// a name that differs only in letter case gives one warning
		warnings, err := ns.Queue(fmt.Sprintf("WEB,db-%v", queueing), KVM, VMConfig{BaseConfig: BaseConfig{Colocate: "web"}})
		if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0], "existing vm `web`") {
			t.Errorf("queueing %v: warnings = %q, %v, want one for web", queueing, warnings, err)
		}

		if _, err := ns.Queue(fmt.Sprintf("free-%v", queueing), KVM, VMConfig{}); err != nil {
			t.Fatal(err)
		}

		// only the VM that is colocated with the launching VM gets its host
		if _, err := ns.scheduleResponse(true, nil); err != nil {
			t.Errorf("queueing %v: schedule = %v", queueing, err)
		}
		for i, want := range []string{hostname, ""} {
			if q := ns.queued()[i]; q.Schedule != want {
				t.Errorf("queueing %v: VMs %v scheduled on %q, want %q", queueing, q.Names, q.Schedule, want)
			}
		}

		if err := cliNamespaceFlush(ns, nil, &minicli.Response{}); err != nil {
			t.Fatal(err)
		}
	}

	// a VM that conflicts after it is in the queue fails in the schedule
	ns.queue = []*QueuedVMs{{Names: []string{"web"}, VMType: KVM}}
	if _, err := ns.scheduleResponse(true, nil); err == nil || err.Error() != "vm already exists with name `web`" {
		t.Errorf("schedule of a launching name = %v, want vm already exists", err)
	}
	ns.queue = nil

	unblock()
	if err := <-launched; err != nil {
		t.Fatal(err)
	}

	if _, err := ns.Queue("web", KVM, VMConfig{}); err != nil {
		t.Errorf("Queue after the launch = %v", err)
	}
}
