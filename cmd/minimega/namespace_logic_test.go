// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// nsTRegistry gives the test its own namespaces, folders, and mesh with no
// peers, and host tools that fail.
func nsTRegistry(t *testing.T) {
	t.Helper()
	setTestHostname()

	base, iomBase, node := *f_base, *f_iomBase, meshageNode
	*f_base = t.TempDir()
	*f_iomBase = filepath.Join(*f_base, "files")
	meshageNode = &meshage.Node{}
	t.Cleanup(func() { *f_base, *f_iomBase, meshageNode = base, iomBase, node })

	nsTTool(t, "ovs-vsctl", "exit 1")
	nsTTool(t, "kvm", "exit 1")

	namespaceLock.Lock()
	all, active := namespaces, namespace
	namespaces, namespace = map[string]*Namespace{}, DefaultNamespace
	namespaceLock.Unlock()

	t.Cleanup(func() {
		namespaceLock.Lock()
		defer namespaceLock.Unlock()

		for name, ns := range namespaces {
			// the kill of a fake VM panics
			ns.VMs.m = map[int]VM{}
			ns.scheduleStats = nil
			if err := ns.Destroy(); err != nil {
				t.Errorf("destroy namespace %v: %v", name, err)
			}
		}
		namespaces, namespace = all, active
	})
}

// nsTTool puts a script with the name of a host tool first on PATH.
func nsTTool(t *testing.T, name, script string) {
	t.Helper()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

// nsTTaskset puts a fake taskset first on PATH.
func nsTTaskset(t *testing.T, script string) {
	t.Helper()
	nsTTool(t, "taskset", script)
}

// nsTNew returns a new namespace in a registry of its own.
func nsTNew(t *testing.T, name string) *Namespace {
	t.Helper()
	nsTRegistry(t)

	return GetOrCreateNamespace(name)
}

// nsTVM returns a fake paused container.
func nsTVM(id int, ns, name string) *ContainerVM {
	return &ContainerVM{BaseVM: &BaseVM{
		ID:         id,
		Name:       name,
		Namespace:  ns,
		Host:       hostname,
		Type:       CONTAINER,
		State:      VM_PAUSED,
		BaseConfig: nsTBase(),
	}}
}

// nsTBase returns the default VM configuration with a UUID.
func nsTBase() BaseConfig {
	c := NewVMConfig().BaseConfig
	c.UUID = generateUUID()
	return c
}

// nsTKVM adds a VM with a fake QMP server to ns. A nil handler gives each QMP
// command an empty reply.
func nsTKVM(t *testing.T, ns *Namespace, id int, name string, state VMState, handler func(map[string]interface{}) interface{}) (*KvmVM, *qmpRecorder) {
	t.Helper()

	if handler == nil {
		handler = func(map[string]interface{}) interface{} { return ret(map[string]interface{}{}) }
	}

	vm, rec := newTestKVM(t, handler)
	vm.ID, vm.Name, vm.Namespace, vm.Host, vm.Type, vm.State = id, name, ns.Name, hostname, KVM, state
	vm.BaseConfig, vm.KVMConfig = nsTBase(), NewVMConfig().KVMConfig
	// the server would dial the serial port until the VM is flushed
	vm.Backchannel = false
	ns.VMs.m[id] = vm

	return vm, rec
}

// nsTRace runs each function 200 times, each in its own goroutine.
func nsTRace(fns ...func(i int)) {
	var wg sync.WaitGroup
	for _, fn := range fns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				fn(i)
			}
		}()
	}
	wg.Wait()
}

// "ns save" of a namespace that is not active stopped the VMs of the active one.
func TestSaveUsesItsNamespace(t *testing.T) {
	saved := nsTNew(t, "saved")
	active := GetOrCreateNamespace("active")
	if err := SetNamespace(active.Name); err != nil {
		t.Fatal(err)
	}

	vm, rec := nsTKVM(t, active, 1, "x", VM_RUNNING, nil)
	_, savedRec := nsTKVM(t, saved, 2, "y", VM_RUNNING, nil)

	if err := runCmd(t, saved, "ns save one")[0].Error; err != "" {
		t.Errorf("ns save: %v", err)
	}
	if got := vm.GetState(); got != VM_RUNNING {
		t.Errorf("state of the VM in the active namespace = %v, want %v", got, VM_RUNNING)
	}
	if n := len(rec.executed("stop")); n != 0 {
		t.Errorf("the VM in the active namespace got %d stop commands, want 0", n)
	}
	if stop, migrate := len(savedRec.executed("stop")), len(savedRec.executed("migrate")); stop != 1 || migrate != 1 {
		t.Errorf("the saved VM got %d stop and %d migrate commands, want 1 of each", stop, migrate)
	}
}

// "ns save" of a name with a space ended the process.
func TestSaveNameWithSpace(t *testing.T) {
	ns := nsTNew(t, "saved")
	_, rec := nsTKVM(t, ns, 1, "x", VM_RUNNING, nil)

	runCmdOK(t, ns, `ns save "a b"`)

	dir := filepath.Join(*f_iomBase, "saved", "a b")
	if _, err := os.Stat(filepath.Join(dir, "launch.mm")); err != nil {
		t.Error(err)
	}

	got := rec.executed("migrate")
	if len(got) != 1 {
		t.Fatalf("the VM got %d migrate commands, want 1", len(got))
	}
	if args := fmt.Sprint(got[0]["arguments"]); !strings.Contains(args, filepath.Join(dir, "x.state")) {
		t.Errorf("migrate arguments = %v, want the path %v", args, filepath.Join(dir, "x.state"))
	}
}

// "ns save" refused a path with a character that %q writes as an escape, such
// as an emoji with a joiner, after it stopped the VMs.
func TestSaveNameWithEscape(t *testing.T) {
	ns := nsTNew(t, "saved")

	for i, name := range []string{"a\u200bb", "\U0001f468\u200d\U0001f4bb", "a\x01b", `a\b"c#d`} {
		t.Run(strconv.QuoteToASCII(name), func(t *testing.T) {
			_, rec := nsTKVM(t, ns, i, "x\u200b", VM_RUNNING, nil)
			t.Cleanup(func() { ns.VMs.m = map[int]VM{} })

			runCmdOK(t, ns, "ns save "+quoteMinicli(name))

			got := rec.executed("migrate")
			if len(got) != 1 {
				t.Fatalf("the VM got %d migrate commands, want 1", len(got))
			}
			want := filepath.Join(*f_iomBase, "saved", name, "x\u200b.state")
			if args := got[0]["arguments"].(map[string]interface{}); !strings.Contains(fmt.Sprint(args), want) {
				t.Errorf("migrate arguments = %q, want the path %q", args, want)
			}
		})
	}
}

// "ns queueing" during "ns save" gave a script that queues the VMs and does
// not launch them.
func TestSaveQueueingChanges(t *testing.T) {
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprint(before), func(t *testing.T) {
			ns := nsTNew(t, "queueing")
			ns.QueueVMs = before
			nsTKVM(t, ns, 1, "x", VM_RUNNING, func(map[string]interface{}) interface{} {
				ns.configLock.Lock()
				defer ns.configLock.Unlock()
				ns.QueueVMs = !before
				return ret(map[string]interface{}{})
			})

			runCmdOK(t, ns, "ns save x")
			if ns.queueing() == before {
				t.Fatal("the setting did not change during the save")
			}

			b, err := os.ReadFile(filepath.Join(*f_iomBase, "saved", "x", "launch.mm"))
			if err != nil {
				t.Fatal(err)
			}
			queues := strings.Contains(string(b), "\nns queueing true\n")
			launches := strings.Contains(string(b), "\nvm launch\n")
			if queues != before || launches != before {
				t.Errorf("the script queues VMs = %v and launches the queue = %v, want %v for both", queues, launches, before)
			}
		})
	}
}

// "clear namespace" failed when a tap went away with its bridge, and the next
// try panicked: "close of closed channel".
func TestClearNamespaceTapGone(t *testing.T) {
	ns := nsTNew(t, "tapped")
	ns.Taps["gone"] = true

	runCmdOK(t, ns, "clear namespace tapped")

	if got := ListNamespaces(); slices.Contains(got, "tapped") {
		t.Errorf("namespaces = %v, want no tapped", got)
	}
}

// The second Destroy of a namespace panicked.
func TestDestroyNamespaceTwice(t *testing.T) {
	ns := nsTNew(t, "twice")

	for i := range 2 {
		if err := ns.Destroy(); err != nil {
			t.Errorf("Destroy call %d: %v", i+1, err)
		}
	}
}

// "clear namespace" waited for a command that holds configLock, such as "ns
// add-hosts", while that command waited for the lock of the namespaces.
func TestDestroyNamespaceWhileConfigLocked(t *testing.T) {
	ns := nsTNew(t, "locked")

	ns.configLock.Lock()
	defer ns.configLock.Unlock()

	polltest.Within(t, "DestroyNamespace", func() {
		if err := DestroyNamespace("locked"); err != nil {
			t.Error(err)
		}
	})
}

// "ns schedule" waited forever for a host that left the mesh after the dry run.
func TestScheduleHostLeftMesh(t *testing.T) {
	ns := nsTNew(t, "left")
	q := &QueuedVMs{Names: []string{"a"}, VMType: KVM}
	ns.Hosts = map[string]bool{"gone": true}
	ns.queue = []*QueuedVMs{q}
	ns.assignment = map[string][]*QueuedVMs{"gone": {q}}

	polltest.Within(t, "ns schedule", func() {
		for range runCommands(minicli.MustCompile("namespace left ns schedule")) {
		}
	})

	r := runCmdOK(t, ns, "ns schedule status")[0]
	if len(r.Tabular) != 1 {
		t.Fatalf("status = %v, want 1 row", r.Tabular)
	}
	// state, launched, failures, total, hosts
	if got, want := r.Tabular[0][2:], []string{SchedulerCompleted, "0", "1", "1", "1"}; !slices.Equal(got, want) {
		t.Errorf("status = %v, want %v", got, want)
	}

	// the launch used the assignment
	if got, want := runCmdErr(t, ns, "ns schedule dump"), "must run dry-run first"; got != want {
		t.Errorf("error of dump = %q, want %q", got, want)
	}
}

// "clear namespace x" between the two steps of "namespace x" made a namespace
// active that does not exist, and the next command with no tag panicked.
func TestSetNamespaceMakesMissing(t *testing.T) {
	nsTNew(t, "x")
	if err := DestroyNamespace("x"); err != nil {
		t.Fatal(err)
	}

	if err := SetNamespace("x"); err != nil {
		t.Fatal(err)
	}

	if ns := GetNamespace(); ns == nil || ns.Name != "x" {
		t.Errorf("active namespace = %v, want x", ns)
	}
}

// nsTLaunchFile replaces createLaunchFile until the test ends.
func nsTLaunchFile(t *testing.T, fn func(string) (io.WriteCloser, error)) {
	t.Helper()

	old := createLaunchFile
	createLaunchFile = fn
	t.Cleanup(func() { createLaunchFile = old })
}

// "ns save" on a full disk gave a short launch.mm and no error.
func TestSaveDiskFull(t *testing.T) {
	ns := nsTNew(t, "full")
	nsTLaunchFile(t, func(string) (io.WriteCloser, error) { return os.OpenFile("/dev/full", os.O_WRONLY, 0) })

	if got := runCmdErr(t, ns, "ns save x"); !strings.Contains(got, "no space left on device") {
		t.Errorf("error = %q, want no space left on device", got)
	}
}

// "ns schedule status" read the status while a launch wrote it.
func TestScheduleStatusRace(t *testing.T) {
	ns := nsTNew(t, "status")

	nsTRace(
		func(int) {
			// one launch of no VMs that succeeds and one that fails
			assignment := map[string][]*QueuedVMs{hostname: {{}}, "h[": {{}}}
			if err := ns.schedule(assignment, nil); err != nil {
				t.Error(err)
			}
		},
		func(int) { runCmd(t, ns, "ns schedule status") },
	)

	r := runCmdOK(t, ns, "ns schedule status")[0]
	if len(r.Tabular) != 200 {
		t.Fatalf("status has %d rows, want 200", len(r.Tabular))
	}
	for _, row := range r.Tabular {
		if row[1] == "" || row[2] != SchedulerCompleted || row[4] != "1" {
			t.Fatalf("row = %v, want an end time, %v, and 1 failure", row, SchedulerCompleted)
		}
	}
}

// nsTQueue queues the named VMs.
func nsTQueue(ns *Namespace, colocate string, names ...string) *QueuedVMs {
	q := &QueuedVMs{Names: names, VMType: KVM, VMConfig: NewVMConfig()}
	q.Colocate = colocate
	ns.queue = append(ns.queue, q)
	return q
}

// nsTDump returns the host of each VM that "ns schedule dump" shows.
func nsTDump(t *testing.T, ns *Namespace) map[string]string {
	t.Helper()

	res := map[string]string{}
	for _, row := range runCmdOK(t, ns, "ns schedule dump")[0].Tabular {
		if res[row[0]] != "" {
			t.Errorf("%v is on %v and %v", row[0], res[row[0]], row[1])
		}
		res[row[0]] = row[1]
	}
	return res
}

// The scheduler and "ns schedule mv" changed the queue and the assignment
// while "ns queue" and "ns schedule dump" read them.
func TestScheduleAssignmentRace(t *testing.T) {
	dryRun := func(t *testing.T, ns *Namespace) func(int) {
		return func(int) { runCmdOK(t, ns, "ns schedule dry-run") }
	}

	t.Run("queue", func(t *testing.T) {
		ns := nsTNew(t, "queue")
		ns.VMs.m[1] = nsTVM(1, ns.Name, "ct")
		nsTQueue(ns, "ct", "a", "b")

		nsTRace(dryRun(t, ns), func(int) {
			if got := runCmdOK(t, ns, "ns queue")[0].Response; !strings.Contains(got, "Names: a,b\n") {
				t.Errorf("queue = %q, want the names a,b", got)
			}
		})
	})

	t.Run("dump", func(t *testing.T) {
		ns := nsTNew(t, "dump")
		nsTQueue(ns, "", "a", "b")
		runCmdOK(t, ns, "ns schedule dry-run")

		nsTRace(dryRun(t, ns), func(int) {
			if got := nsTDump(t, ns); len(got) != 2 {
				t.Errorf("dump = %v, want 2 VMs", got)
			}
		})
	})

	t.Run("launch", func(t *testing.T) {
		ns := nsTNew(t, "launch")
		ns.QueueVMs = true

		nsTRace(
			func(i int) { runCmdOK(t, ns, fmt.Sprintf("vm launch kvm a%d", i)) },
			func(int) { runCmd(t, ns, "ns schedule dump") },
		)
		if n := len(ns.queued()); n != 200 {
			t.Errorf("the queue has %d entries, want 200", n)
		}
	})

	t.Run("mv", func(t *testing.T) {
		ns := nsTNew(t, "mv")
		ns.Hosts["h2"] = true
		ns.assignment = map[string][]*QueuedVMs{hostname: {{Names: []string{"a"}}}}

		nsTRace(
			func(i int) {
				if err := ns.Reschedule("a", []string{"h2", hostname}[i%2]); err != nil {
					t.Error(err)
				}
			},
			func(int) {
				if got := nsTDump(t, ns); len(got) != 1 {
					t.Errorf("dump = %v, want 1 VM", got)
				}
			},
		)
	})
}

// "ns load" during "ns schedule" gave the scheduler no function to sort the
// hosts, which panicked with two hosts.
func TestScheduleLoadRace(t *testing.T) {
	ns := nsTNew(t, "load")
	nsTQueue(ns, "", "a")

	nsTRace(
		func(i int) { runCmdOK(t, ns, "ns load "+[]string{"netcommit", "cpucommit"}[i%2]) },
		func(int) { runCmdOK(t, ns, "ns schedule dry-run") },
		func(int) {
			for range 100 {
				if ns.hostSortFn() == nil {
					t.Error("no function to sort the hosts")
					return
				}
			}
		},
	)
}

// "ns schedule mv" removed the VM from the queue, so a later launch lost it.
func TestRescheduleKeepsQueue(t *testing.T) {
	ns := nsTNew(t, "mvqueue")
	runCmdOK(t, ns, "ns queueing true")
	runCmdOK(t, ns, "vm launch kvm vm-[1-3]")
	runCmdOK(t, ns, "ns schedule dry-run")
	runCmdOK(t, ns, "ns schedule mv vm-1 "+hostname)

	if got, want := ns.queued()[0].Names, []string{"vm-1", "vm-2", "vm-3"}; !slices.Equal(got, want) {
		t.Errorf("queue = %v, want %v", got, want)
	}
	if got := nsTDump(t, ns); len(got) != 3 {
		t.Errorf("dump = %v, want 3 VMs", got)
	}
}

// nsTCloseError is a file that reports its write error at the close.
type nsTCloseError struct{ io.Writer }

func (nsTCloseError) Close() error { return errors.New("close failed") }
