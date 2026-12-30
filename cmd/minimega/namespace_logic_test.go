// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
	"pgregory.net/rapid"
)

// nsTRegistry gives the test its own namespaces, folders, and mesh with no
// peers, and host tools that fail.
func nsTRegistry(t *testing.T) {
	t.Helper()
	setTestHostname()

	base, iomBase, node, table := *f_base, *f_iomBase, meshageNode, vlans.Default
	*f_base = t.TempDir()
	*f_iomBase = filepath.Join(*f_base, "files")
	meshageNode = &meshage.Node{}
	vlans.Default = vlans.NewVLANs()
	t.Cleanup(func() { *f_base, *f_iomBase, meshageNode, vlans.Default = base, iomBase, node, table })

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

// nsTSaved returns the state path and the disks that a launch script gives, and
// checks that each line compiles.
func nsTSaved(t *testing.T, dir string) (state string, disks []string) {
	t.Helper()

	b, err := os.ReadFile(filepath.Join(dir, "launch.mm"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		c, err := minicli.Compile(line)
		if err != nil {
			t.Errorf("%q does not compile: %v", line, err)
		}
		if c == nil {
			continue
		}
		// a later line replaces the values
		if strings.HasPrefix(line, "vm config state ") {
			state = c.StringArgs["value"]
		} else if strings.HasPrefix(line, "vm config disks ") {
			disks = c.ListArgs["diskspec"]
		}
	}
	return state, disks
}

// nsTShellPath returns the path that the shell gives to cat for an exec URI.
func nsTShellPath(t *testing.T, uri, prefix string) string {
	t.Helper()

	arg, ok := strings.CutPrefix(uri, prefix)
	if !ok {
		t.Fatalf("URI = %q, want the start %q", uri, prefix)
	}
	out, err := exec.Command("/bin/sh", "-c", "printf '%s|' "+arg).Output()
	if err != nil {
		t.Fatalf("%q: %v", uri, err)
	}
	return strings.TrimSuffix(string(out), "|")
}

// Bug: "ns save" of a name with a space gave a script that does not load and a
// state file at a different path. It refused a character that %q escapes.
func TestSaveNameLoads(t *testing.T) {
	ns := nsTNew(t, "saved")
	useEmptyMesh(t)

	for i, name := range []string{"plain", "a b", "it's", "\\", "a;b&c|d>e", "a*(b)[c]", "a\u200bb", "\U0001f468\u200d\U0001f4bb", "a#b", "a?b", "a\x01b"} {
		for _, abs := range []bool{false, true} {
			t.Run(fmt.Sprint(strconv.QuoteToASCII(name), " ", abs), func(t *testing.T) {
				vm, rec := nsTKVM(t, ns, i, "x", VM_RUNNING, nsTBlockHandler(i))
				cfTSnapshots(t, vm, DiskConfig{Path: "/one.qc2", Interface: "ahci"}, DiskConfig{Path: "/two disks.qc2", Cache: "none"})
				t.Cleanup(func() { ns.VMs.m = map[int]VM{} })

				arg, dir := name, filepath.Join(*f_iomBase, "saved", name)
				written := "file:saved/" + name
				if abs {
					dir = filepath.Join(t.TempDir(), name)
					arg, written = dir, dir
				}
				runCmdOK(t, ns, "ns save "+quoteMinicli(arg))

				got := rec.executed("migrate")
				if len(got) != 1 {
					t.Fatalf("the VM got %d migrate commands, want 1", len(got))
				}
				uri := got[0]["arguments"].(map[string]interface{})["uri"].(string)
				if got, want := nsTShellPath(t, uri, "exec:cat > "), dir+"/x.state"; got != want {
					t.Errorf("%q writes to %q, want %q", uri, got, want)
				}
				if want := "exec:cat > " + dir + "/x.state"; name == "plain" && uri != want {
					t.Errorf("URI = %q, want %q", uri, want)
				}

				state, disks := nsTSaved(t, dir)
				if want := written + "/x.state"; state != want {
					t.Errorf("state = %q, want %q", state, want)
				}
				if diff := cmp.Diff([]string{written + "/x.hdd,ahci", "/two disks.qc2,none"}, disks); diff != "" {
					t.Fatalf("disks (-want +got):\n%s", diff)
				}

				// load the saved VM, as the script does
				runCmdOK(t, ns, "vm config state "+quoteArg(state))
				runCmdOK(t, ns, "vm config disks "+quoteArg(disks[0]))
				t.Cleanup(func() { ns.vmConfig = NewVMConfig() })

				args, err := ns.vmConfig.applyQemuOverrides(ns.vmConfig.qemuArgs(1, "/i"))
				if err != nil {
					t.Fatal(err)
				}
				incoming := args[slices.Index(args, "-incoming")+1]
				if got, want := nsTShellPath(t, incoming, "exec:cat "), dir+"/x.state"; got != want {
					t.Errorf("%q reads from %q, want %q", incoming, got, want)
				}
				if want := "exec:cat " + dir + "/x.state"; name == "plain" && incoming != want {
					t.Errorf("-incoming %q, want %q", incoming, want)
				}
				if !slices.ContainsFunc(args, func(s string) bool { return strings.Contains(s, "file="+dir+"/x.hdd,") }) {
					t.Errorf("no argument has the disk %q: %q", dir+"/x.hdd", args)
				}
			})
		}
	}
}

// The save of a VM that came from "ns save" of a name with a space gave a script
// that does not load, because it has the old state path with no quotes.
func TestSaveLoadedVM(t *testing.T) {
	ns := nsTNew(t, "saved")
	useEmptyMesh(t)

	for i, disks := range []DiskConfigs{{{Path: "/one.qc2"}, {Path: "/two disks.qc2", Interface: "ide"}}, nil} {
		t.Run(fmt.Sprint(len(disks), " disks"), func(t *testing.T) {
			vm, rec := nsTKVM(t, ns, i, "x", VM_RUNNING, nsTBlockHandler(i))
			t.Cleanup(func() { ns.VMs.m = map[int]VM{} })
			cfTSnapshots(t, vm, disks...)
			vm.Memory, vm.CPU = 4096, "cpu1"

			first := fmt.Sprint("a b", i)
			runCmdOK(t, ns, fmt.Sprintf("ns save %q", first))
			state, specs := nsTSaved(t, filepath.Join(*f_iomBase, "saved", first))

			// a VM with no disk has a state file only
			if n := len(rec.executed("drive-backup")); n != len(disks) {
				t.Errorf("the save made %d disk copies, want %d", n, len(disks))
			}
			if got := rec.executed("migrate"); len(got) != 1 {
				t.Errorf("the save made %d state files, want 1", len(got))
			} else if uri := got[0]["arguments"].(map[string]interface{})["uri"].(string); !strings.HasSuffix(uri, "/x.state'") {
				t.Errorf("the state goes to %q, want x.state", uri)
			}

			// load the script into the VM
			t.Cleanup(func() { ns.vmConfig = NewVMConfig() })
			runCmdOK(t, ns, "vm config state "+quoteArg(state))
			for j, s := range specs {
				specs[j] = quoteArg(s)
			}
			runCmdOK(t, ns, "vm config disks "+strings.Join(specs, " "))
			cfTSnapshots(t, vm, ns.vmConfig.Disks...)
			vm.MigratePath = ns.vmConfig.MigratePath
			if want := filepath.Join(*f_iomBase, "saved", first, "x.state"); vm.MigratePath != want || len(vm.Disks) != len(disks) {
				t.Fatalf("the loaded VM has the state %q and the disks %v, want %q and %d disks", vm.MigratePath, vm.Disks, want, len(disks))
			}

			second := fmt.Sprint("second", i)
			runCmdOK(t, ns, "ns save "+second)
			dir := filepath.Join(*f_iomBase, "saved", second)
			state, specs = nsTSaved(t, dir)
			if want := "file:saved/" + second + "/x.state"; state != want {
				t.Errorf("state = %q, want %q", state, want)
			}
			var want []string
			if disks != nil {
				want = []string{"file:saved/" + second + "/x.hdd", "/two disks.qc2,ide"}
			}
			if !slices.Equal(specs, want) {
				t.Errorf("disks = %q, want %q", specs, want)
			}

			b, err := os.ReadFile(filepath.Join(dir, "launch.mm"))
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range []string{"vm config state ", "vm config disks ", "vm config memory 4096\n", "vm config cpu cpu1\n"} {
				if n := strings.Count(string(b), "\n"+line); n != 1 {
					t.Errorf("the script has %d lines %q, want 1:\n%s", n, line, b)
				}
			}
			if vm.MigratePath == "" || len(vm.Disks) != len(disks) {
				t.Error("the save changed the configuration of the VM")
			}
		})
	}
}

// Bug: the networks of a VM with a disconnected interface did not load from the
// script of "ns save", so the VM had no interfaces.
func TestSaveDisconnectedLoads(t *testing.T) {
	ns := nsTNew(t, "saved")
	useEmptyMesh(t)

	vm, _ := nsTKVM(t, ns, 1, "x", VM_RUNNING, nsTBlockHandler(1))
	vm.Networks = NetConfigs{
		{VLAN: DisconnectedVLAN, MAC: "00:00:00:00:00:0a", Driver: DefaultKVMDriver},
		{Alias: "100", VLAN: 100, Bridge: DefaultBridge, MAC: "00:00:00:00:00:0b", Driver: DefaultKVMDriver},
		{VLAN: DisconnectedVLAN, MAC: "00:00:00:00:00:0c", Driver: DefaultKVMDriver, QinQ: true},
	}
	runCmdOK(t, ns, "ns save one")

	b, err := os.ReadFile(filepath.Join(*f_iomBase, "saved", "one", "launch.mm"))
	if err != nil {
		t.Fatal(err)
	}
	ns.vmConfig.QemuPath = vmcTFakeQEMU(t)
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "vm config networks ") {
			runCmdOK(t, ns, line)
		}
	}
	if diff := cmp.Diff(vm.Networks, ns.vmConfig.Networks); diff != "" {
		t.Errorf("networks from the script (-want +got):\n%s", diff)
	}
}

// "ns save" gave a script that does not load for these names.
func TestSaveNameRefused(t *testing.T) {
	ns := nsTNew(t, "saved")
	vm, rec := nsTKVM(t, ns, 1, "x", VM_RUNNING, nil)
	vm.Disks = DiskConfigs{{Path: "/one.qc2"}}
	vms := []VM{nsTVM(2, ns.Name, "ct"), vm}

	for _, name := range []string{`a"b`, "a,b", "a  b", "a\tb", "a\u00a0b", "/x/a,b"} {
		if got, want := runCmdErr(t, ns, "ns save "+forceQuoteArg(name)), fmt.Sprintf("invalid name %q", name); !strings.HasPrefix(got, want) {
			t.Errorf("error = %q, want %q", got, want)
		}
		if _, err := os.Stat(filepath.Join(*f_iomBase, "saved", name)); err == nil {
			t.Errorf("a refused save made the folder %q", name)
		}
	}
	// the command line expands these variables, so call the check
	for _, name := range []string{"a$b", "a${b}c"} {
		if err := checkSaveName(name, vms); err == nil {
			t.Errorf("checkSaveName accepted %q", name)
		}
	}
	for _, name := range []string{"/x/a#b?c", "a$", "a$.b"} {
		if err := checkSaveName(name, vms); err != nil {
			t.Error(err)
		}
	}
	if n := len(rec.executed("stop")); n != 0 {
		t.Errorf("the VM got %d stop commands, want 0", n)
	}

	// the script has no disk path
	vm.Disks = nil
	runCmdOK(t, ns, `ns save "a,b"`)
	if got, _ := nsTSaved(t, filepath.Join(*f_iomBase, "saved", "a,b")); got != "file:saved/a,b/x.state" {
		t.Errorf("state = %q, want file:saved/a,b/x.state", got)
	}
}

// "ns save" refused these names also for containers and Android VMs, whose
// script has no saved path.
func TestSaveNameNoPaths(t *testing.T) {
	ns := nsTNew(t, "saved")
	ns.VMs.m[1] = nsTVM(1, ns.Name, "ct")
	ns.VMs.m[2] = &AndroidVM{
		BaseVM:        &BaseVM{ID: 2, Name: "phone", Namespace: ns.Name, Host: hostname, Type: ANDROID, State: VM_QUIT, BaseConfig: nsTBase()},
		AndroidConfig: testAndroidConfig().AndroidConfig,
	}

	for _, name := range []string{"a,b", "a#b", "a  b", "a$", "a?b", `a"b`} {
		runCmdOK(t, ns, "ns save "+forceQuoteArg(name))
		nsTSaved(t, filepath.Join(*f_iomBase, "saved", name))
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
			if err := ns.schedule(assignment, nil, func() {}); err != nil {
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

// nsTLog returns the log text from the given level up until the test ends.
func nsTLog(t *testing.T, level log.Level) *syncBuffer {
	t.Helper()

	buf := &syncBuffer{}
	name := "nsTLog:" + t.Name()
	log.AddLogger(name, buf, level, false)
	t.Cleanup(func() { log.DelLogger(name) })
	return buf
}

// nsTActive returns the namespaces that "namespace" shows as active.
func nsTActive(t *testing.T) []string {
	t.Helper()

	var res []string
	for _, row := range runCmdOK(t, nil, "namespace")[0].Tabular {
		if row[2] == "true" {
			res = append(res, row[0])
		}
	}
	return res
}

func TestNamespaceCommand(t *testing.T) {
	nsTRegistry(t)
	t.Cleanup(func() { vlans.Delete("foo", "") })
	if err := vlans.SetRange("foo", 200, 300); err != nil {
		t.Fatal(err)
	}

	check := func(active string, names ...string) {
		t.Helper()
		if diff := cmp.Diff([]string{active}, nsTActive(t)); diff != "" {
			t.Errorf("active namespaces (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff(names, ListNamespaces()); diff != "" {
			t.Errorf("namespaces (-want +got):\n%s", diff)
		}
	}
	check(DefaultNamespace, DefaultNamespace)

	runCmdOK(t, nil, "namespace foo")
	check("foo", "foo", DefaultNamespace)

	// the active namespace again
	runCmdOK(t, nil, "namespace foo")
	check("foo", "foo", DefaultNamespace)

	runCmdOK(t, nil, "namespace bar ns load netcommit")
	check("foo", "bar", "foo", DefaultNamespace)
	if got := runCmdOK(t, nil, "namespace bar ns load")[0].Response; got != "netcommit" {
		t.Errorf("load of bar = %q, want netcommit", got)
	}
	if got := runCmdOK(t, nil, "ns load")[0].Response; got != "cpucommit" {
		t.Errorf("load of foo = %q, want cpucommit", got)
	}

	if got := runCmdErr(t, nil, "namespace a/b"); got != validNameErr.Error() {
		t.Errorf("error = %q, want %q", got, validNameErr)
	}
	if err := SetNamespace(""); err == nil {
		t.Error("SetNamespace of an empty name succeeded")
	}
	check("foo", "bar", "foo", DefaultNamespace)

	// a namespace with no range of its own shows none, but the default one does
	rows := [][]string{{"bar", "", "false"}, {"foo", "200-300", "true"}, {DefaultNamespace, "101-4096", "false"}}
	// a prefix does not change the active namespace that the list shows
	for _, cmd := range []string{"namespace", "namespace bar namespace"} {
		if diff := cmp.Diff(rows, runCmdOK(t, nil, cmd)[0].Tabular); diff != "" {
			t.Errorf("%q: namespace, vlans, active (-want +got):\n%s", cmd, diff)
		}
	}

	for _, name := range []string{Wildcard, ".", ".."} {
		script := filepath.Join(t.TempDir(), "ns.mm")
		if err := os.WriteFile(script, []byte("namespace "+name+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		want := fmt.Sprintf("`%s` is a reserved word -- cannot use for namespace name", name)
		for _, cmd := range []string{"namespace " + name, "namespace " + name + " ns load", "read " + script} {
			if r := runCmd(t, nil, cmd); len(r) != 1 || r[0].Error != want {
				t.Errorf("%v: responses = %v, want the error %q", cmd, r, want)
			}
			check("foo", "bar", "foo", DefaultNamespace)
		}

		got := meshageExec(meshageCommand{Command: minicli.Command{Original: "echo hi", Namespace: name}})
		if want := fmt.Sprintf("invalid namespace from mesh: `%s`", name); got.Error != want {
			t.Errorf("error over the mesh = %q, want %q", got.Error, want)
		}
		check("foo", "bar", "foo", DefaultNamespace)
	}
}

// A recovery can bring back a namespace "all" that an older version made. Each
// command in it was refused, so its VMs were out of reach.
func TestNamespaceReservedNameExists(t *testing.T) {
	nsTRegistry(t)
	ns := GetOrCreateNamespace(Wildcard)

	runCmdOK(t, nil, "namespace all ns load netcommit")
	if got := runCmdOK(t, ns, "ns load")[0].Response; got != "netcommit" {
		t.Errorf("load of all = %q, want netcommit", got)
	}

	got := meshageExec(meshageCommand{Command: minicli.Command{Original: "ns load", Namespace: Wildcard}})
	if got.Error != "" || got.Response.Response != "netcommit" {
		t.Errorf("over the mesh: response %q, error %q; want netcommit", got.Response.Response, got.Error)
	}

	script := filepath.Join(t.TempDir(), "ns.mm")
	if err := os.WriteFile(script, []byte("namespace all\nns load memcommit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCmdOK(t, nil, "read "+script)
	if got := GetNamespace(); got != ns {
		t.Errorf("active namespace = %v, want all", got)
	}
	if got := runCmdOK(t, nil, "ns load")[0].Response; got != "memcommit" {
		t.Errorf("load of all after the script = %q, want memcommit", got)
	}

	GetOrCreateNamespace("foo")
	runCmdOK(t, nil, "clear namespace all")
	if diff := cmp.Diff([]string{DefaultNamespace}, ListNamespaces()); diff != "" {
		t.Errorf("namespaces after the clear (-want +got):\n%s", diff)
	}
	if got := runCmdErr(t, nil, "namespace all"); !strings.Contains(got, "reserved word") {
		t.Errorf("error after the clear = %q, want one about a reserved word", got)
	}
}

func TestNamespaceListSorted(t *testing.T) {
	nsTRegistry(t)
	for _, name := range []string{"h", "g", "f", "e", "d", "c", "b", "a"} {
		GetOrCreateNamespace(name)
	}

	var got []string
	for _, row := range runCmdOK(t, nil, "namespace")[0].Tabular {
		got = append(got, row[0])
	}
	want := []string{"a", "b", "c", "d", "e", "f", "g", "h", DefaultNamespace}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("namespaces (-want +got):\n%s", diff)
	}
}

func TestClearNamespace(t *testing.T) {
	// setup makes foo active, with a VLAN, and bar
	setup := func(t *testing.T) *Namespace {
		nsTRegistry(t)
		GetOrCreateNamespace("bar")
		runCmdOK(t, nil, "namespace foo")
		if err := vlans.AddAlias("foo", "lan", 150); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { vlans.Delete("foo", "") })
		return GetNamespace()
	}
	hasVLAN := func() bool {
		_, err := vlans.GetVLAN("foo", "lan")
		return err == nil
	}

	for _, tc := range []struct {
		name, cmd string
		want      []string
		vlan      bool
	}{
		{"no name", "clear namespace", []string{"bar", "foo", DefaultNamespace}, true},
		{"active", "clear namespace foo", []string{"bar", DefaultNamespace}, false},
		{"all", "clear namespace all", []string{DefaultNamespace}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			runCmdOK(t, nil, tc.cmd)

			if diff := cmp.Diff([]string{DefaultNamespace}, nsTActive(t)); diff != "" {
				t.Errorf("active namespaces (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.want, ListNamespaces()); diff != "" {
				t.Errorf("namespaces (-want +got):\n%s", diff)
			}
			if got := hasVLAN(); got != tc.vlan {
				t.Errorf("foo has its VLAN = %v, want %v", got, tc.vlan)
			}
		})
	}

	t.Run("scheduler runs", func(t *testing.T) {
		ns := setup(t)
		ns.scheduleStats = []*scheduleStat{{state: SchedulerRunning}}

		if got, want := runCmdErr(t, nil, "clear namespace foo"), "scheduler still running for namespace"; got != want {
			t.Errorf("error = %q, want %q", got, want)
		}
		if GetNamespace() != ns || !hasVLAN() {
			t.Error("foo changed after an error")
		}
	})

	t.Run("mirror with no tap", func(t *testing.T) {
		setup(t).Mirrors["gone"] = true
		logs := nsTLog(t, log.ERROR)

		runCmdOK(t, nil, "clear namespace foo")
		if got := logs.String(); got != "" {
			t.Errorf("errors in the log: %q, want none for a mirror that is gone", got)
		}
	})
}

// nsTKillVM is a paused container that ends in the state after, and gives err, when
// it is killed.
type nsTKillVM struct {
	*ContainerVM
	after VMState
	err   error
}

func (v *nsTKillVM) Kill() error {
	v.State = v.after
	return v.err
}

func nsTAddKillVM(t *testing.T, ns *Namespace, after VMState, err error) *nsTKillVM {
	t.Helper()

	vm := &nsTKillVM{ContainerVM: nsTVM(1, ns.Name, "ct"), after: after, err: err}
	vm.instancePath = filepath.Join(t.TempDir(), "1")
	ns.VMs.m[1] = vm
	return vm
}

// Bug: "clear namespace" removed a namespace with a container that refused the
// kill, so no command could reach the container.
func TestClearNamespaceKillRefused(t *testing.T) {
	ns := nsTNew(t, "stuck")
	if err := SetNamespace(ns.Name); err != nil {
		t.Fatal(err)
	}
	if err := vlans.AddAlias(ns.Name, "lan", 150); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { vlans.Delete("stuck", "") })
	vm := nsTAddKillVM(t, ns, VM_PAUSED, errors.New("unable to thaw container"))

	for i := range 2 {
		if got, want := runCmdErr(t, nil, "clear namespace stuck"), "unable to kill all VMs: unable to thaw container"; got != want {
			t.Errorf("error = %q, want %q", got, want)
		}
		if got := GetNamespace(); got != ns {
			t.Fatalf("active namespace = %v, want stuck", got)
		}
		if ns.FindVM("ct") == nil {
			t.Error("the namespace lost its VM")
		}
		if _, err := vlans.GetVLAN("stuck", "lan"); err != nil {
			t.Errorf("the namespace lost its VLAN: %v", err)
		}
		// a stopped counter gives only 0
		if got := []int{ns.vmID.Next(), ns.counter.Next()}; !slices.Equal(got, []int{i, i}) {
			t.Errorf("VM and capture counters = %v, want %v of each", got, i)
		}
	}

	// the thaw works now
	vm.after, vm.err = VM_QUIT, nil
	runCmdOK(t, nil, "clear namespace stuck")
	if got := ListNamespaces(); !slices.Equal(got, []string{DefaultNamespace}) {
		t.Errorf("namespaces = %v, want only %v", got, DefaultNamespace)
	}
	if got := nsTActive(t); !slices.Equal(got, []string{DefaultNamespace}) {
		t.Errorf("active namespaces = %v, want %v", got, DefaultNamespace)
	}
}

// The kill of a VM that exits at the same time gives an error, but the VM is dead.
func TestClearNamespaceVMExits(t *testing.T) {
	ns := nsTNew(t, "exits")
	nsTAddKillVM(t, ns, VM_QUIT, errors.New("invalid VM state to kill"))

	runCmdOK(t, nil, "clear namespace exits")
	if got := ListNamespaces(); slices.Contains(got, "exits") {
		t.Errorf("namespaces = %v, want no exits", got)
	}
}

// Bug: one namespace that could not be destroyed kept the namespaces after it.
func TestDestroyAllNamespacesErrors(t *testing.T) {
	nsTRegistry(t)
	for _, name := range []string{"a", "b", "c", "d"} {
		GetOrCreateNamespace(name)
	}
	nsTAddKillVM(t, GetOrCreateNamespace("a"), VM_PAUSED, errors.New("unable to thaw container"))
	GetOrCreateNamespace("c").scheduleStats = []*scheduleStat{{state: SchedulerRunning}}
	if err := SetNamespace("b"); err != nil {
		t.Fatal(err)
	}

	err := DestroyNamespace(Wildcard)
	for _, want := range []string{"namespace a: unable to kill all VMs: unable to thaw container", "namespace c: scheduler still running"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want one with %q", err, want)
		}
	}
	if got, want := ListNamespaces(), []string{"a", "c", DefaultNamespace}; !slices.Equal(got, want) {
		t.Errorf("namespaces = %v, want %v", got, want)
	}
	if got := nsTActive(t); !slices.Equal(got, []string{DefaultNamespace}) {
		t.Errorf("active namespaces = %v, want %v", got, DefaultNamespace)
	}
}

// nsTNoDisconnect is a VM that cannot leave cc.
type nsTNoDisconnect struct{ VM }

func (nsTNoDisconnect) Disconnect(*ron.Server) error { return errors.New("stuck") }

// A VM that minimega cannot flush does not keep its namespace. A VM that cannot
// leave cc also loses its files.
func TestClearNamespaceFlushError(t *testing.T) {
	for _, tc := range []struct {
		name       string
		disconnect bool // the disconnect fails, and not the flush
		want       string
	}{
		{"flush", false, "clogged vm 1: "},
		{"disconnect", true, "unable to disconnect to cc for vm 1: stuck"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := nsTNew(t, "a")
			vm := testFlushableKVM(t, 1, "vm0", ns.Name, VM_QUIT)
			alias := filepath.Join(*f_base, "namespaces", ns.Name, vm.UUID)
			ns.VMs.m[1] = vm
			if tc.disconnect {
				ns.VMs.m[1] = nsTNoDisconnect{vm}
			} else {
				// the flush cannot remove an alias that is a folder with a file
				if err := os.Remove(alias); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(alias, "x"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			logs := nsTLog(t, log.ERROR)

			runCmdOK(t, nil, "clear namespace a")
			if got := ListNamespaces(); slices.Contains(got, "a") {
				t.Errorf("namespaces = %v, want no a", got)
			}
			if got := logs.String(); !strings.Contains(got, tc.want) {
				t.Errorf("errors in the log: %q, want %q", got, tc.want)
			}
			if tc.disconnect {
				for _, path := range []string{vm.instancePath, alias} {
					if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("%v after the end of the namespace: %v, want it gone", path, err)
					}
				}
			}
		})
	}
}

func TestDestroyUnknownNamespace(t *testing.T) {
	nsTRegistry(t)

	if err := DestroyNamespace("x"); err == nil || err.Error() != "unknown namespace: x" {
		t.Errorf("error = %v, want unknown namespace: x", err)
	}
}

func TestQueueUUID(t *testing.T) {
	ns := nsTNew(t, "uuid")
	vm := nsTVM(1, ns.Name, "launched")
	ns.VMs.m[1] = vm

	queued := NewVMConfig()
	queued.UUID = generateUUID()
	if _, _, err := ns.Queue("queued", KVM, queued); err != nil {
		t.Fatal(err)
	}
	launched := NewVMConfig()
	launched.UUID = vm.UUID

	for _, tc := range []struct {
		name, arg string
		config    VMConfig
		want      string
	}{
		{"two names", "a[1-2]", queued, "cannot launch multiple VMs with a pre-configured UUID"},
		{"launched VM", "a", launched, fmt.Sprintf("vm already exists with UUID `%s`", launched.UUID)},
		{"queued VM", "a", queued, fmt.Sprintf("vm already queued with UUID `%s`", queued.UUID)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := ns.Queue(tc.arg, KVM, tc.config); err == nil || err.Error() != tc.want {
				t.Errorf("error = %v, want %v", err, tc.want)
			}
			if got := ns.queued(); len(got) != 1 || !slices.Equal(got[0].Names, []string{"queued"}) {
				t.Errorf("queue has %d entries after an error, want only queued", len(got))
			}
		})
	}
}

// No VM is lost or doubled, and each moved VM is on its new host.
func TestRescheduleRules(t *testing.T) {
	hosts := []string{"h0", "h1", "h2"}

	rapid.Check(t, func(t *rapid.T) {
		ns := &Namespace{Hosts: map[string]bool{"h0": true, "h1": true, "h2": true}, assignment: map[string][]*QueuedVMs{}}
		want := map[string]string{}
		var all []string
		for _, host := range hosts {
			for range rapid.IntRange(0, 3).Draw(t, "entries") {
				q := &QueuedVMs{}
				for range rapid.IntRange(1, 3).Draw(t, "names") {
					name := fmt.Sprintf("v%d", len(all))
					q.Names = append(q.Names, name)
					all = append(all, name)
					want[name] = host
				}
				ns.assignment[host] = append(ns.assignment[host], q)
			}
		}
		if len(all) == 0 {
			t.Skip("no VMs")
		}

		for range rapid.IntRange(1, 4).Draw(t, "moves") {
			mv := rapid.SliceOfNDistinct(rapid.SampledFrom(all), 1, len(all), rapid.ID[string]).Draw(t, "vms")
			dst := rapid.SampledFrom(hosts).Draw(t, "dst")
			if err := ns.Reschedule(strings.Join(mv, ","), dst); err != nil {
				t.Fatal(err)
			}
			for _, name := range mv {
				want[name] = dst
			}

			got := map[string]string{}
			for host, qs := range ns.assignment {
				for _, q := range qs {
					for _, name := range q.Names {
						if got[name] != "" {
							t.Fatalf("%v is on %v and %v", name, got[name], host)
						}
						got[name] = host
					}
				}
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Fatalf("assignment (-want +got):\n%s", diff)
			}
		}
	})
}

func TestScheduleFails(t *testing.T) {
	ns := nsTNew(t, "android")
	q := nsTQueue(ns, "")
	q.VMType = ANDROID
	for i := range MaxAndroidVMsPerHost + 1 {
		q.Names = append(q.Names, fmt.Sprintf("a%d", i))
	}

	if got, want := runCmdErr(t, ns, "ns schedule"), fmt.Sprintf("cannot schedule %d Android VMs", len(q.Names)); !strings.HasPrefix(got, want) {
		t.Errorf("error = %q, want %q", got, want)
	}
	if got := ns.queued(); len(got) != 1 || got[0] != q {
		t.Errorf("queue has %d entries, want the entry that failed", len(got))
	}
	if got := runCmdOK(t, ns, "ns schedule status")[0].Tabular; len(got) != 0 {
		t.Errorf("status = %v, want no row", got)
	}
}

func TestScheduleNames(t *testing.T) {
	ns := nsTNew(t, "names")
	ns.vmConfig.QemuPath = "/no/such/qemu"

	// the VMs stay in the namespace, in the error state
	runCmd(t, ns, "vm launch kvm 2")

	var got []string
	for _, vm := range ns.VMs.m {
		got = append(got, vm.GetName())
	}
	slices.Sort(got)
	if diff := cmp.Diff([]string{"vm-0", "vm-1"}, got); diff != "" {
		t.Errorf("VMs (-want +got):\n%s", diff)
	}
	if rows := runCmdOK(t, ns, "ns schedule status")[0].Tabular; len(rows) != 1 || rows[0][2] != SchedulerCompleted || rows[0][5] != "2" {
		t.Errorf("status = %v, want 1 completed row with a total of 2", rows)
	}
	if got := runCmdOK(t, ns, "ns queue")[0].Response; got != "" {
		t.Errorf("queue = %q, want an empty queue", got)
	}
}

// The IDs of the VMs have the order of the launch commands, also for a large
// entry after a small one.
func TestScheduleIDs(t *testing.T) {
	ns := nsTNew(t, "ids")
	ns.vmConfig.QemuPath = "/no/such/qemu"

	// the VMs stay in the namespace, in the error state
	for _, cmd := range []string{"ns queueing true", "vm launch kvm c", "vm launch kvm b[1-3]", "vm launch kvm a[1-2]", "vm launch"} {
		runCmdOK(t, ns, cmd)
	}

	var got []string
	for _, id := range slices.Sorted(maps.Keys(ns.VMs.m)) {
		got = append(got, ns.VMs.m[id].GetName())
	}
	if diff := cmp.Diff([]string{"c", "b1", "b2", "b3", "a1", "a2"}, got); diff != "" {
		t.Errorf("VMs in the order of their IDs (-want +got):\n%s", diff)
	}
}

// A VM that is colocated with a launched VM goes to its host, and the queue
// does not change.
func TestScheduleColocateLaunched(t *testing.T) {
	ns := nsTNew(t, "colocated")
	ns.VMs.m[1] = nsTVM(1, ns.Name, "ct")
	nsTQueue(ns, "ct", "a")

	runCmdOK(t, ns, "ns schedule dry-run")

	assigned := ns.assignment[hostname]
	if len(assigned) != 1 {
		t.Fatalf("assignment = %v, want a on %v", ns.assignment, hostname)
	}
	a := assigned[0]
	if a.Schedule != hostname || a.Colocate != "" {
		t.Errorf("assignment has the schedule %q and the colocate %q, want only the schedule %q", a.Schedule, a.Colocate, hostname)
	}
	if q := ns.queued()[0]; q.Schedule != "" || q.Colocate != "ct" {
		t.Errorf("queued VM has the schedule %q and the colocate %q, want only the colocate ct", q.Schedule, q.Colocate)
	}

	// "ns save" writes the configuration of the VM to its script
	var b strings.Builder
	if err := a.BaseConfig.WriteConfig(&b); err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(b.String()), "\n") {
		runCmdOK(t, ns, line)
	}
}

// Each VM goes to the host of "ns schedule mv" or to the host of the VM that it is
// colocated with, and the names are unique across the hosts.
func TestScheduleOnHosts(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmds []string
		want map[string][]string // the VMs of each host
	}{
		{"moved", []string{
			"ns queueing true",
			"vm config schedule kn1", "vm launch kvm aa,bb",
			"vm config schedule localhost", "vm launch kvm cc",
			"ns schedule dry-run", "ns schedule mv aa kn2", "ns schedule",
		}, map[string][]string{"this": {"cc"}, "kn1": {"bb"}, "kn2": {"aa"}}},
		{"colocated with a launched VM", []string{
			"vm config schedule kn2", "vm launch kvm aa",
			"clear vm config schedule", "vm config colocate aa", "vm launch kvm bb",
			"vm config colocate bb", "vm launch kvm cc",
		}, map[string][]string{"this": nil, "kn1": nil, "kn2": {"aa", "bb", "cc"}}},
		{"generated names", []string{
			"vm config schedule kn1", "vm launch kvm 2",
			"vm config schedule kn2", "vm launch kvm 2",
		}, map[string][]string{"this": nil, "kn1": {"vm-0", "vm-1"}, "kn2": {"vm-2", "vm-3"}}},
		// Bug: a VM with no name got the name of a VM on a different host.
		{"generated names and a launched VM", []string{
			"vm config schedule kn1", "vm launch kvm vm-0,VM-2",
			"vm config schedule kn2", "vm launch kvm 3",
		}, map[string][]string{"this": nil, "kn1": {"VM-2", "vm-0"}, "kn2": {"vm-1", "vm-3", "vm-4"}}},
		{"generated names and a queued VM", []string{
			"vm config schedule kn1", "vm launch kvm vm-0", "ns queueing true", "vm launch kvm vm-2",
			"vm config schedule kn2", "vm launch kvm 2", "ns schedule dry-run", "ns schedule",
		}, map[string][]string{"this": nil, "kn1": {"vm-0", "vm-2"}, "kn2": {"vm-1", "vm-3"}}},
		{"generated names and a host that is new after the dry run", []string{
			"vm config schedule kn1", "vm launch kvm vm-0", "ns del-hosts kn1", "ns queueing true",
			"vm config schedule kn2", "vm launch kvm 1", "ns schedule dry-run", "ns add-hosts kn1", "ns schedule",
		}, map[string][]string{"this": nil, "kn1": {"vm-0"}, "kn2": {"vm-1"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := nsTNew(t, "schedulehosts")
			net := meshTStart(t)
			hosts := map[string]*Namespace{"this": ns, "kn1": meshTHost(t, net, ns, "kn1"), "kn2": meshTHost(t, net, ns, "kn2")}

			// the VMs stay in the namespace, in the error state
			ns.vmConfig.QemuPath = "/no/such/qemu"
			for _, cmd := range tc.cmds {
				runCmdOK(t, ns, cmd)
			}

			got := map[string][]string{}
			for host, ns := range hosts {
				got[host] = nil
				for _, vm := range ns.VMs.m {
					got[host] = append(got[host], vm.GetName())
				}
				slices.Sort(got[host])
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("VMs of each host (-want +got):\n%s", diff)
			}
		})
	}
}

// Bug: a VM with no name got the name of a VM of a different launch that still
// waited for its files.
func TestScheduleNamesInFlight(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cmds   []string // the last one waits for the file slow
		during []string // while it waits
		want   map[string][]string
	}{
		{"name of an earlier launch", []string{
			"vm config schedule localhost", "vm config kernel slow", "vm launch kvm vm-0",
		}, []string{
			// the end of a launch with the same name does not free the name
			"vm config schedule kn1", "vm config kernel bad", "vm launch kvm VM-0",
			"clear vm config kernel", "vm launch kvm 1",
		}, map[string][]string{"this": {"vm-0"}, "kn1": {"vm-1"}}},
		{"name of a later launch", []string{
			"ns queueing true", "vm config schedule localhost", "vm config kernel slow", "vm launch kvm a",
			"clear vm config kernel", "vm launch kvm 1", "ns queueing false", "vm launch",
		}, []string{
			"vm config schedule kn1", "vm launch kvm vm-0",
		}, map[string][]string{"this": {"a", "vm-1"}, "kn1": {"vm-0"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := nsTNew(t, "inflight")
			net := meshTStart(t)
			hosts := map[string]*Namespace{"this": ns, "kn1": meshTHost(t, net, ns, "kn1")}

			waits, arrived := make(chan struct{}), make(chan struct{})
			old := getFile
			t.Cleanup(func() { getFile = old })
			getFile = func(file, _ string) (string, error) {
				if filepath.Base(file) == "bad" {
					return "", errors.New("no such file")
				}
				close(waits)
				<-arrived
				return "", nil
			}

			// the VMs stay in the namespace, in the error state
			ns.vmConfig.QemuPath = "/no/such/qemu"
			last := len(tc.cmds) - 1
			for _, cmd := range tc.cmds[:last] {
				runCmdOK(t, ns, cmd)
			}
			launched := make(chan struct{})
			go func() {
				defer close(launched)
				runCmd(t, ns, tc.cmds[last])
			}()
			<-waits
			for _, cmd := range tc.during {
				runCmdOK(t, ns, cmd)
			}
			close(arrived)
			<-launched

			got := map[string][]string{}
			for host, ns := range hosts {
				for _, vm := range ns.VMs.m {
					got[host] = append(got[host], vm.GetName())
				}
				slices.Sort(got[host])
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("VMs of each host (-want +got):\n%s", diff)
			}
			if len(ns.launchNames) != 0 {
				t.Errorf("%d launches still have names", len(ns.launchNames))
			}
		})
	}
}

// The counter of a namespace that ends gives only 0.
func TestNextVMNameStopped(t *testing.T) {
	ns := nsTNew(t, "stopped")
	ns.vmID.Stop()

	polltest.Within(t, "a name", func() {
		if got := ns.nextVMName(map[string]bool{"vm-0": true}); got != "vm-0" {
			t.Errorf("name = %q, want vm-0", got)
		}
	})
}

// Two launches at the same time launched each queued VM two times.
func TestScheduleTwoAtOnce(t *testing.T) {
	ns := nsTNew(t, "two")
	q := nsTQueue(ns, "", "", "", "", "", "")
	q.QemuPath = "/no/such/qemu"

	// a launch stops after it copies the queue, when it gets the VMs
	unlock := lockVMs(t, ns)

	errs := make(chan error, 2)
	for range 2 {
		go func() { errs <- ns.Schedule(false) }()
	}
	polltest.Until(t, "a launch to start", func() bool { return launchingCount(ns) > 0 })

	copies := func() int {
		ns.configLock.Lock()
		defer ns.configLock.Unlock()
		return ns.launching[q]
	}
	// give the other launch the time to copy the queue too
	for i := 0; i < 100 && copies() < 2; i++ {
		time.Sleep(time.Millisecond)
	}
	unlock()

	var got []error
	for range 2 {
		if err := <-errs; err != nil {
			got = append(got, err)
		}
	}
	if len(got) != 1 || got[0] != errEmptyQueue {
		t.Errorf("errors = %v, want %v from one launch", got, errEmptyQueue)
	}

	// the VMs stay in the namespace, in the error state
	names := []string{}
	for _, vm := range ns.VMs.m {
		names = append(names, vm.GetName())
	}
	slices.Sort(names)
	if diff := cmp.Diff([]string{"vm-0", "vm-1", "vm-2", "vm-3", "vm-4"}, names); diff != "" {
		t.Errorf("VMs (-want +got):\n%s", diff)
	}
	if got := len(ns.scheduleStatus()); got != 1 {
		t.Errorf("%d launches ran, want 1", got)
	}
}

// The lock of Schedule is free after each way to return, and a launch uses the
// assignment of a dry run, also with a second host.
func TestScheduleDryRunThenLaunch(t *testing.T) {
	ns := nsTNew(t, "dry")
	ns.Hosts["gone"] = true

	run := func(dryRun bool, want string) {
		t.Helper()
		polltest.Within(t, "Schedule", func() {
			if err := ns.Schedule(dryRun); fmt.Sprint(err) != want {
				t.Errorf("Schedule(%v) = %v, want %v", dryRun, err, want)
			}
		})
	}
	run(false, errEmptyQueue.Error())

	bad := nsTQueue(ns, "")
	bad.VMType, bad.Names = ANDROID, make([]string, MaxAndroidVMsPerHost+1)
	if err := ns.Schedule(false); err == nil {
		t.Error("Schedule of too many Android VMs succeeded")
	}
	ns.queue = nil

	q := nsTQueue(ns, "", "a", "b", "c")
	q.QemuPath = "/no/such/qemu"
	run(true, "<nil>")
	run(true, "<nil>")
	if err := ns.Reschedule("c", "gone"); err != nil {
		t.Fatal(err)
	}
	run(false, "<nil>")
	run(false, errEmptyQueue.Error())

	names := []string{}
	for _, vm := range ns.VMs.m {
		names = append(names, vm.GetName())
	}
	slices.Sort(names)
	if diff := cmp.Diff([]string{"a", "b"}, names); diff != "" {
		t.Errorf("VMs on this host (-want +got):\n%s", diff)
	}
	if got := ns.scheduleStatus(); len(got) != 1 || got[0].total != 3 {
		t.Errorf("status = %+v, want one launch of 3 VMs", got)
	}
}

// nsTHostHook makes "host" call fn until the test ends.
func nsTHostHook(t *testing.T, fn func()) {
	t.Helper()

	old := hostQemu
	hostQemu = &versionCache{probe: func() ([]int, error) {
		fn()
		return nil, errors.New("no version")
	}}
	t.Cleanup(func() { hostQemu = old })
}

// A launch lost a VM that was queued during a dry run: it used the assignment of
// the dry run, which did not have the VM, and removed the VM from the queue.
func TestScheduleQueuedDuringDryRun(t *testing.T) {
	ns := nsTNew(t, "during")
	ns.vmConfig.QemuPath = "/no/such/qemu"
	add := func(name string) {
		if _, _, err := ns.Queue(name, KVM, ns.vmConfig.Copy()); err != nil {
			t.Error(err)
		}
	}
	add("a")

	// the dry run gets the stats of the host after it copies the queue
	runs := 0
	nsTHostHook(t, func() {
		if runs++; runs == 1 {
			add("b")
		}
	})
	if err := ns.Schedule(true); err != nil {
		t.Fatal(err)
	}
	if runs != 2 {
		t.Errorf("the dry run made %d assignments, want 2", runs)
	}
	if diff := cmp.Diff(map[string]string{"a": hostname, "b": hostname}, nsTDump(t, ns)); diff != "" {
		t.Errorf("assignment (-want +got):\n%s", diff)
	}

	if err := ns.Schedule(false); err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, vm := range ns.VMs.m {
		names = append(names, vm.GetName())
	}
	slices.Sort(names)
	if diff := cmp.Diff([]string{"a", "b"}, names); diff != "" || len(ns.queued()) != 0 {
		t.Errorf("%d entries in the queue, and VMs (-want +got):\n%s", len(ns.queued()), diff)
	}
}

// A dry run stored an assignment with a host that "ns del-hosts" removed in the
// meantime.
func TestScheduleHostsDuringDryRun(t *testing.T) {
	ns := nsTNew(t, "hostsduring")
	ns.setHosts(map[string]bool{hostname: true, "h2": true})
	nsTQueue(ns, "", "aa")

	// the dry run gets the stats of this host after it reads the hosts
	runs := 0
	nsTHostHook(t, func() {
		if runs++; runs == 1 {
			c := &minicli.Command{StringArgs: map[string]string{"hostname": "h2"}}
			if err := cliNamespaceDelHost(ns, c, nil); err != nil {
				t.Error(err)
			}
		}
	})
	if err := ns.Schedule(true); err != nil {
		t.Fatal(err)
	}
	if runs != 2 {
		t.Errorf("the dry run made %d assignments, want 2", runs)
	}
	if diff := cmp.Diff(map[string]string{"aa": hostname}, nsTDump(t, ns)); diff != "" {
		t.Errorf("assignment (-want +got):\n%s", diff)
	}
}

// A dry run that ends while "vm launch" checks the names of the new VM stored an
// assignment without it, and the next launch lost the VM.
func TestQueueClearsAssignment(t *testing.T) {
	ns := nsTNew(t, "clears")
	nsTQueue(ns, "", "aa")

	// Queue stops when it gets the VMs, after its first invalidation
	unlock := lockVMs(t, ns)
	ns.assignment = map[string][]*QueuedVMs{}

	queued := make(chan error, 1)
	go func() {
		_, _, err := ns.Queue("bb", KVM, NewVMConfig())
		queued <- err
	}()
	assigned := func() bool {
		ns.configLock.Lock()
		defer ns.configLock.Unlock()
		return ns.assignment != nil
	}
	polltest.Until(t, "Queue to start", func() bool { return !assigned() })

	// a dry run stores its assignment
	ns.swapAssignment(map[string][]*QueuedVMs{hostname: ns.queued()})
	unlock()

	if err := <-queued; err != nil {
		t.Fatal(err)
	}
	if assigned() {
		t.Error("the assignment without the new VM stays")
	}
}

// "vm launch" with a name returned before its VM existed when a different launch
// took the VM from the queue.
func TestLaunchTakenByOther(t *testing.T) {
	for _, tc := range []struct {
		name string
		more bool // the queue has a new VM when the command looks at it
	}{{"empty queue", false}, {"new VM in the queue", true}} {
		t.Run(tc.name, func(t *testing.T) {
			ns := nsTNew(t, "taken")
			ns.vmConfig.QemuPath = "/no/such/qemu"

			ns.scheduleMu.Lock()
			unlockSchedule := sync.OnceFunc(ns.scheduleMu.Unlock)
			t.Cleanup(unlockSchedule)

			done := make(chan string, 1)
			go func() {
				var got string
				for _, r := range runCmd(t, ns, "vm launch kvm aa") {
					got += r.Error
				}
				done <- got
			}()
			polltest.Until(t, "a queued VM", func() bool { return len(ns.queued()) == 1 })

			// a different launch takes the VM and stops before the VM exists
			block := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(block) })
			t.Cleanup(unblock)
			queue, end := ns.queuedLaunching()
			go func() {
				defer end()
				if err := ns.schedule(map[string][]*QueuedVMs{hostname: queue}, queue, func() {
					if tc.more {
						q := &QueuedVMs{Names: []string{"bb"}, VMType: KVM, VMConfig: NewVMConfig()}
						q.QemuPath = "/no/such/qemu"
						ns.configLock.Lock()
						ns.queue = append(ns.queue, q)
						ns.configLock.Unlock()
					}
					unlockSchedule()
					<-block
				}); err != nil {
					t.Error(err)
				}
			}()

			select {
			case <-done:
				t.Error("the command returned before its VM exists")
				done <- ""
			case <-time.After(100 * time.Millisecond):
			}
			unblock()

			if got := <-done; got != "" {
				t.Errorf("error = %q, want none", got)
			}
			if ns.FindVM("aa") == nil {
				t.Error("the VM does not exist at the return of the command")
			}
			if found := ns.FindVM("bb") != nil; found != tc.more {
				t.Errorf("the other VM exists = %v, want %v", found, tc.more)
			}

			if got, want := runCmdErr(t, ns, "vm launch"), errEmptyQueue.Error(); got != want {
				t.Errorf("error with an empty queue = %q, want %q", got, want)
			}
		})
	}
}

// A "vm launch" that the scheduler refused left its VMs in the queue, so the
// next launch failed or launched them too.
func TestLaunchFailsUnqueues(t *testing.T) {
	ns := nsTNew(t, "unqueue")
	old := nsTQueue(ns, "", "old")
	phones := fmt.Sprintf("vm launch android phone[1-%d]", MaxAndroidVMsPerHost+1)
	tooMany := fmt.Sprintf("cannot schedule %d Android VMs", MaxAndroidVMsPerHost+1)
	const noHosts = "namespace must contain at least one host to launch VMs"

	for _, tc := range []struct {
		name, cmd string
		hosts     map[string]bool
		want      string
	}{
		{"scheduler", phones, map[string]bool{hostname: true}, tooMany},
		{"no hosts", "vm launch kvm aa", map[string]bool{}, noHosts},
		{"count", "vm launch kvm 3", map[string]bool{}, noHosts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns.setHosts(tc.hosts)

			// the second launch gives the same error
			for range 2 {
				if got := runCmdErr(t, ns, tc.cmd); !strings.HasPrefix(got, tc.want) {
					t.Errorf("error = %q, want %q", got, tc.want)
				}
				if got := ns.queued(); len(got) != 1 || got[0] != old {
					t.Errorf("the queue has %d entries after an error, want only old", len(got))
				}
			}
		})
	}

	t.Run("queueing", func(t *testing.T) {
		ns.setHosts(map[string]bool{hostname: true})
		ns.queue = []*QueuedVMs{old}
		runCmdOK(t, ns, "ns queueing true")
		runCmdOK(t, ns, phones)

		if got := runCmdErr(t, ns, "vm launch"); !strings.HasPrefix(got, tooMany) {
			t.Errorf("error = %q, want %q", got, tooMany)
		}
		if n := len(ns.queued()); n != 2 {
			t.Errorf("the queue has %d entries after an error, want 2", n)
		}
	})
}

func TestUnqueueTaken(t *testing.T) {
	ns := nsTNew(t, "unqueuetaken")
	q := nsTQueue(ns, "", "aa")
	ns.assignment = map[string][]*QueuedVMs{hostname: {q}}

	// a different launch took this entry
	ns.unqueue(&QueuedVMs{Names: []string{"aa"}})
	if got := ns.queued(); len(got) != 1 || got[0] != q || ns.assignment == nil {
		t.Errorf("the queue has %d entries and the assignment is %v, want no change", len(got), ns.assignment)
	}

	// a launch or a dry run holds scheduleMu while it has a copy of the queue
	ns.scheduleMu.Lock()
	unlock := sync.OnceFunc(ns.scheduleMu.Unlock)
	t.Cleanup(unlock)

	done := make(chan struct{})
	go func() {
		defer close(done)
		ns.unqueue(q)
	}()
	select {
	case <-done:
		t.Error("unqueue did not wait for the launch")
	case <-time.After(100 * time.Millisecond):
	}
	unlock()
	<-done

	if n := len(ns.queued()); n != 0 || ns.assignment != nil {
		t.Errorf("the queue has %d entries and the assignment is %v, want none", n, ns.assignment)
	}
}

func TestHostStats(t *testing.T) {
	ns := nsTNew(t, "stats")
	ct := nsTVM(1, ns.Name, "ct")
	ct.VCPUs, ct.Memory = 2, 100
	ns.VMs.m[1] = ct
	ns.VMs.m[2] = &AndroidVM{BaseVM: &BaseVM{ID: 2, Name: "phone", Type: ANDROID, State: VM_RUNNING, BaseConfig: nsTBase()}}
	ns.VMs.m[2].(*AndroidVM).VCPUs, ns.VMs.m[2].(*AndroidVM).Memory = 1, 50
	ns.Hosts["h["] = true

	for _, tc := range []struct {
		coschedule int64
		limit      int
	}{{-1, -1}, {0, 1}} {
		ct.Coschedule = tc.coschedule

		got := ns.hostStats()
		if len(got) != 1 {
			t.Fatalf("got the stats of %d hosts, want only this host", len(got))
		}

		type stats struct {
			Name                   string
			VMs, AndroidVMs, Limit int
			CPU, Mem               uint64
		}
		h := got[0]
		if diff := cmp.Diff(stats{hostname, 2, 1, tc.limit, 3, 150}, stats{h.Name, h.VMs, h.AndroidVMs, h.Limit, h.CPUCommit, h.MemCommit}); diff != "" {
			t.Errorf("coschedule %d: stats (-want +got):\n%s", tc.coschedule, diff)
		}
	}
}

func TestVMConfigSpecs(t *testing.T) {
	ns := nsTNew(t, "specs")

	runCmdOK(t, ns, "vm config disks /old")
	for _, disks := range []string{"/a /a", "/a,virtio /a"} {
		if got := runCmdErr(t, ns, "vm config disks "+disks); got != "disk conflict: /a" {
			t.Errorf("%v: error = %q, want a disk conflict", disks, got)
		}
	}
	if got := ns.vmConfig.Disks; len(got) != 1 || got[0].Path != "/old" {
		t.Errorf("disks after an error = %v, want /old", got)
	}

	logs := nsTLog(t, log.WARN)
	runCmdOK(t, ns, "vm config disks /a,ide /b,ide /c,ide")
	if got := logs.String(); strings.Contains(got, "too many IDE devices") {
		t.Errorf("3 IDE disks gave the warning %q", got)
	}
	runCmdOK(t, ns, "vm config disks /a,ide /b,ide /c,ide /d,ide")
	if got := logs.String(); !strings.Contains(got, "too many IDE devices, one for cdrom and 4 for disks") {
		t.Errorf("warnings = %q, want too many IDE devices", got)
	}
	if got := len(ns.vmConfig.Disks); got != 4 {
		t.Errorf("the configuration has %d disks, want 4", got)
	}

	const bond = "0,1,balance-tcp,active,no-lacp-fallback,qinq"
	runCmdOK(t, ns, "vm config bonds "+bond)
	if got := ns.vmConfig.Bonds; len(got) != 1 || got[0].Raw != bond {
		t.Errorf("bonds = %v, want %v", got, bond)
	}

	ns.vmConfig.QemuPath = filepath.Join(t.TempDir(), "qemu")
	if err := os.WriteFile(ns.vmConfig.QemuPath, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := runCmdErr(t, ns, "vm config networks 100"); !strings.Contains(got, "unable to determine valid QEMU nics") {
		t.Errorf("error = %q, want an error of QEMU", got)
	}
	if got := len(ns.vmConfig.Networks); got != 0 {
		t.Errorf("the configuration has %d networks after an error, want 0", got)
	}
}

// nsTBlockHandler is a QMP handler for a VM with the snapshots of two disks in
// its folder. Each command in fail gets an error.
func nsTBlockHandler(id int, fail ...string) func(map[string]interface{}) interface{} {
	return func(cmd map[string]interface{}) interface{} {
		name, _ := cmd["execute"].(string)
		switch {
		case slices.Contains(fail, name):
			return map[string]interface{}{"error": map[string]interface{}{"class": "GenericError", "desc": "failed"}}
		case name == "query-block":
			var devs []interface{}
			for i := range 2 {
				devs = append(devs, map[string]interface{}{
					"device":   fmt.Sprintf("drive%d", i),
					"inserted": map[string]interface{}{"file": fmt.Sprintf("%s/%d/disk-%d.qcow2", *f_base, id, i)},
				})
			}
			return ret(devs)
		case name == "query-block-jobs":
			return ret([]interface{}{})
		}
		return ret(map[string]interface{}{})
	}
}

func TestSave(t *testing.T) {
	ns := nsTNew(t, "save")
	vm, rec := nsTKVM(t, ns, 1, "vm-k", VM_RUNNING, nsTBlockHandler(1))
	cfTSnapshots(t, vm, DiskConfig{Path: "/one.qc2"}, DiskConfig{Path: "/two.qc2"})
	ns.VMs.m[2] = nsTVM(2, ns.Name, "vm-c")
	ns.VMs.m[3] = &AndroidVM{
		BaseVM:        &BaseVM{ID: 3, Name: "vm-a", Namespace: ns.Name, Host: hostname, Type: ANDROID, State: VM_QUIT, BaseConfig: nsTBase()},
		AndroidConfig: testAndroidConfig().AndroidConfig,
	}
	ns.QueueVMs = true

	abs, slash := filepath.Join(t.TempDir(), "abs"), filepath.Join(t.TempDir(), "slash")
	for _, tc := range []struct {
		name, arg, dir, prefix string
	}{
		{"relative", "rel", filepath.Join(*f_iomBase, "saved", "rel"), "file:saved/rel/"},
		{"absolute", abs, abs, abs + "/"},
		{"slash at the end", slash + "/", slash, slash + "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backups, migrates := len(rec.executed("drive-backup")), len(rec.executed("migrate"))
			runCmdOK(t, ns, "ns save "+tc.arg)

			b, err := os.ReadFile(filepath.Join(tc.dir, "launch.mm"))
			if err != nil {
				t.Fatal(err)
			}

			var launched, disks []string
			var state string
			for _, line := range strings.Split(string(b), "\n") {
				c, err := minicli.Compile(line)
				if err != nil {
					t.Errorf("%q does not compile: %v", line, err)
				}
				if c == nil {
					continue
				}
				switch {
				case strings.HasPrefix(line, "vm config state "):
					state = c.StringArgs["value"]
				case strings.HasPrefix(line, "vm config disks "):
					// a later line replaces the disks
					disks = c.ListArgs["diskspec"]
				case strings.HasPrefix(line, "vm launch "):
					launched = append(launched, strings.TrimPrefix(line, "vm launch "))
				}
			}

			slices.Sort(launched)
			if diff := cmp.Diff([]string{`android "vm-a"`, `container "vm-c"`, `kvm "vm-k"`}, launched); diff != "" {
				t.Errorf("launched VMs (-want +got):\n%s", diff)
			}
			if want := tc.prefix + "vm-k.state"; state != want {
				t.Errorf("state = %q, want %q", state, want)
			}
			if diff := cmp.Diff([]string{tc.prefix + "vm-k.hdd", "/two.qc2"}, disks); diff != "" {
				t.Errorf("disks (-want +got):\n%s", diff)
			}
			// the VMs are queued, so a launch with no name must follow
			if !strings.Contains(string(b), "\nns queueing true\n") || !strings.Contains(string(b), "\nvm launch\nvm start all\n") {
				t.Errorf("the script does not launch the queued VMs:\n%s", b)
			}

			if n := len(rec.executed("drive-backup")) - backups; n != 2 {
				t.Errorf("the save made %d disk copies, want 2", n)
			}
			if n := len(rec.executed("migrate")) - migrates; n != 1 {
				t.Errorf("the save made %d state copies, want 1", n)
			}

			if got := runCmdErr(t, ns, "ns save "+tc.arg); !strings.Contains(got, "already exists") {
				t.Errorf("error of the second save = %q, want already exists", got)
			}
		})
	}
}

// "ns save" of a namespace with no hosts failed and left an empty launch script.
func TestSaveNoHosts(t *testing.T) {
	ns := nsTNew(t, "nohosts")
	ns.setHosts(map[string]bool{})

	runCmdOK(t, ns, "ns save one")

	b, err := os.ReadFile(filepath.Join(*f_iomBase, "saved", "one", "launch.mm"))
	if err != nil {
		t.Fatal(err)
	}
	if s := string(b); !strings.HasPrefix(s, "namespace \"nohosts\"\n") || !strings.HasSuffix(s, "\nvm start all\n") {
		t.Errorf("the launch script is not complete:\n%s", s)
	}
}

// nsTCloseError is a file that reports its write error at the close.
type nsTCloseError struct{ io.Writer }

func (nsTCloseError) Close() error { return errors.New("close failed") }

// A save of a VM with "snapshot false" names the disk that it does not copy.
func TestSaveNoSnapshot(t *testing.T) {
	ns := nsTNew(t, "nosnap")
	for i, name := range []string{"a", "b"} {
		vm, _ := nsTKVM(t, ns, i+1, name, VM_PAUSED, nsTBlockHandler(i+1))
		vm.Snapshot, vm.Disks = false, DiskConfigs{{Path: "/" + name + ".qc2"}}
	}

	resp := runCmd(t, ns, "ns save s")[0]
	saved := filepath.Join(*f_iomBase, "saved", "s")
	got := strings.Split(resp.Response, "\n")
	slices.Sort(got)
	want := []string{
		"disk /a.qc2 of VM a is not a snapshot, so vm save does not copy it: copy it to " + saved + "/a.hdd while the VM is paused",
		"disk /b.qc2 of VM b is not a snapshot, so vm save does not copy it: copy it to " + saved + "/b.hdd while the VM is paused",
	}
	if diff := cmp.Diff(want, got); diff != "" || resp.Error != "" {
		t.Errorf("error %q, warnings (-want +got):\n%s", resp.Error, diff)
	}
	if b, err := os.ReadFile(filepath.Join(saved, "launch.mm")); err != nil || !strings.Contains(string(b), "vm config disks file:saved/s/a.hdd") {
		t.Errorf("the script does not name the copy: %v\n%s", err, b)
	}
}

func TestSaveErrors(t *testing.T) {
	ns := nsTNew(t, "saveerr")
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	saved := filepath.Join(*f_iomBase, "saved")
	if err := os.MkdirAll(filepath.Join(saved, "old"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(saved, "old", "launch.mm"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, arg string
		setup     func(t *testing.T)
		want      string
	}{
		{"folder exists", "old", func(*testing.T) {}, "saved VM with this name already exists"},
		// only Mkdir finds this one, as for a folder that another save just made
		{"folder exists after Stat", saved + "/nosuch/../old", func(*testing.T) {}, "saved VM with this name already exists"},
		{"parent is a file", file + "/x", func(*testing.T) {}, "not a directory"},
		{"no launch file", "create", func(t *testing.T) {
			nsTLaunchFile(t, func(string) (io.WriteCloser, error) { return nil, errors.New("create failed") })
		}, "create failed"},
		{"close", "close", func(t *testing.T) {
			nsTLaunchFile(t, func(string) (io.WriteCloser, error) { return nsTCloseError{io.Discard}, nil })
		}, "close failed"},
		{"mesh error", "mesh", func(*testing.T) { ns.Hosts["h["] = true }, "unterminated '['"},
		{"unknown VM type", "type", func(*testing.T) {
			vm := nsTVM(1, ns.Name, "x")
			vm.Type = VMType(99)
			ns.VMs.m[1] = vm
		}, "namespace save does not support VM type"},
		{"disk copy", "disk", func(t *testing.T) {
			vm, _ := nsTKVM(t, ns, 1, "x", VM_PAUSED, nsTBlockHandler(1, "drive-backup"))
			cfTSnapshots(t, vm, DiskConfig{Path: "/one.qc2"})
		}, "error in qmp SaveDisk"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup(t)
			t.Cleanup(func() { ns.VMs.m = map[int]VM{}; delete(ns.Hosts, "h[") })

			// the second save gives the same error
			for range 2 {
				if got := runCmdErr(t, ns, "ns save "+tc.arg); !strings.Contains(got, tc.want) {
					t.Errorf("error = %q, want %q", got, tc.want)
				}

				entries, err := os.ReadDir(saved)
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, e := range entries {
					got = append(got, e.Name())
				}
				if diff := cmp.Diff([]string{"old"}, got); diff != "" {
					t.Errorf("saved folders (-want +got):\n%s", diff)
				}
				if _, err := os.Stat(filepath.Join(saved, "old", "launch.mm")); err != nil {
					t.Errorf("the save removed a file of an older save: %v", err)
				}
			}
		})
	}
}

func TestStart(t *testing.T) {
	for _, tc := range []struct {
		name    string
		state   VMState
		target  string
		taskset string // affinity is on when it is not empty
		fail    []string
		cont    int
		want    VMState
		wantErr string
	}{
		{"building", VM_BUILDING, "x", "", nil, 1, VM_RUNNING, ""},
		{"paused, all", VM_PAUSED, Wildcard, "", nil, 1, VM_RUNNING, ""},
		{"running", VM_RUNNING, "x", "", nil, 0, VM_RUNNING, "vm is already running"},
		{"running, all", VM_RUNNING, Wildcard, "", nil, 0, VM_RUNNING, ""},
		{"quit, all", VM_QUIT, Wildcard, "", nil, 0, VM_QUIT, ""},
		{"error, all", VM_ERROR, Wildcard, "", nil, 0, VM_ERROR, ""},
		{"affinity", VM_BUILDING, "x", "exit 0", nil, 1, VM_RUNNING, ""},
		{"affinity fails", VM_BUILDING, "x", "echo bad mask; exit 1", nil, 0, VM_BUILDING, "bad mask"},
		{"cont fails", VM_PAUSED, "x", "", []string{"cont"}, 1, VM_PAUSED, "unable to start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := nsTNew(t, "start")
			vm, rec := nsTKVM(t, ns, 1, "x", tc.state, nsTBlockHandler(1, tc.fail...))
			vm.Pid = 1001
			if tc.taskset != "" {
				nsTTaskset(t, tc.taskset)
				ns.affinityEnabled = true
				ns.affinityCPUSets = map[string][]int{"0": {}}
			}

			err := ns.Start(tc.target)
			if tc.wantErr != "" {
				wantErr(t, err, tc.wantErr)
			} else if err != nil {
				t.Errorf("Start: %v", err)
			}

			if got := vm.GetState(); got != tc.want {
				t.Errorf("state = %v, want %v", got, tc.want)
			}
			if got := len(rec.executed("cont")); got != tc.cont {
				t.Errorf("the VM got %d cont commands, want %d", got, tc.cont)
			}
			if tc.taskset != "" && tc.wantErr == "" && !slices.Equal(ns.affinityCPUSets["0"], []int{1001}) {
				t.Errorf("PIDs of CPU 0 = %v, want [1001]", ns.affinityCPUSets["0"])
			}
		})
	}
}

// nsTNoConnect is a VM that cannot connect to cc.
type nsTNoConnect struct{ VM }

func (nsTNoConnect) Connect(*ron.Server) error { return errors.New("no serial port") }

func TestStartConnectError(t *testing.T) {
	ns := nsTNew(t, "connect")
	vm, _ := nsTKVM(t, ns, 1, "x", VM_PAUSED, nil)
	ns.VMs.m[1] = nsTNoConnect{vm}
	logs := nsTLog(t, log.WARN)

	if err := ns.Start("x"); err != nil {
		t.Errorf("Start: %v", err)
	}
	if got := vm.GetState(); got != VM_RUNNING {
		t.Errorf("state = %v, want %v", got, VM_RUNNING)
	}
	if got := logs.String(); !strings.Contains(got, "unable to connect to cc for vm 1: no serial port") {
		t.Errorf("warnings = %q, want the error of the connection", got)
	}
}

func TestClearCCMount(t *testing.T) {
	ns := nsTNew(t, "mounts")
	vm := nsTVM(1, ns.Name, "local")
	ns.VMs.m[1] = vm

	const busyD, busyE = "unable to unmount /d: device or resource busy", "unable to unmount /e: device or resource busy"
	for _, tc := range []struct {
		name, arg string
		d, e      error // of the unmount of /d and /e
		unmounts  []string
		gone      []string
		want      []string // lines of the error
	}{
		{"UUID", "uuid-a", nil, nil, nil, []string{"uuid-a"}, nil},
		{"name", "name-b", nil, nil, nil, []string{"uuid-b"}, nil},
		{"local VM", "local", nil, nil, nil, []string{vm.UUID}, nil},
		{"no match", "nothing", nil, nil, nil, nil, nil},
		{"path", "/d", nil, nil, []string{"/d"}, []string{"uuid-d"}, nil},
		{"not mounted", "/d", syscall.EINVAL, nil, []string{"/d"}, []string{"uuid-d"}, nil},
		{"no folder", "/d", syscall.ENOENT, nil, []string{"/d"}, []string{"uuid-d"}, nil},
		{"busy", "/d", syscall.EBUSY, nil, []string{"/d"}, nil, []string{busyD}},
		{"all, one busy", "", syscall.EBUSY, nil, []string{"/d", "/e"}, []string{"uuid-a", "uuid-b", vm.UUID, "uuid-e"}, []string{busyD}},
		{"all, two busy", "", syscall.EBUSY, syscall.EBUSY, []string{"/d", "/e"}, []string{"uuid-a", "uuid-b", vm.UUID}, []string{busyD, busyE}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns.ccMounts = map[string]ccMount{
				"uuid-a": {Name: "name-a"},
				"uuid-b": {Name: "name-b"},
				vm.UUID:  {Name: "local"},
				"uuid-d": {Name: "name-d", Path: "/d"},
				"uuid-e": {Name: "name-e", Path: "/e"},
			}
			want := maps.Clone(ns.ccMounts)
			for _, uuid := range tc.gone {
				delete(want, uuid)
			}
			var unmounts []string
			nsTUnmount(t, func(path string) error {
				unmounts = append(unmounts, path)
				return map[string]error{"/d": tc.d, "/e": tc.e}[path]
			})

			var got []string
			if err := ns.clearCCMount(tc.arg); err != nil {
				got = strings.Split(err.Error(), "\n")
			}
			slices.Sort(got)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("errors (-want +got):\n%s", diff)
			}
			slices.Sort(unmounts)
			if diff := cmp.Diff(tc.unmounts, unmounts); diff != "" {
				t.Errorf("unmounts (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(want, ns.ccMounts); diff != "" {
				t.Errorf("mounts (-want +got):\n%s", diff)
			}
		})
	}
}

// nsTUnmount replaces unmount until the test ends.
func nsTUnmount(t *testing.T, fn func(path string) error) {
	t.Helper()

	old := unmount
	unmount = func(path string, _ int) error { return fn(path) }
	t.Cleanup(func() { unmount = old })
}

// "clear cc mount" reported success for a mount that stayed.
func TestClearCCMountCommand(t *testing.T) {
	ns := nsTNew(t, "mountcmd")
	unmounts := 0
	var unmountErr error
	nsTUnmount(t, func(string) error {
		unmounts++
		return unmountErr
	})

	// the error of the fan out comes back too
	for _, cmd := range []string{"clear cc mount", "clear cc"} {
		ns.setHosts(map[string]bool{"h[": true})
		ns.ccMounts = map[string]ccMount{"uuid-a": {Name: "a", Path: "/m"}}

		if got, want := runCmd(t, ns, cmd)[0].Error, "unterminated '['"; !strings.Contains(got, want) {
			t.Errorf("%v: error = %q, want %q", cmd, got, want)
		}
		if len(ns.ccMounts) != 0 {
			t.Errorf("%v: mounts = %v, want none", cmd, ns.ccMounts)
		}
	}

	unmountErr = syscall.EBUSY
	for _, hosts := range []map[string]bool{{hostname: true}, {}} {
		for _, cmd := range []string{"clear cc mount", "clear cc"} {
			unmounts = 0
			ns.setHosts(hosts)
			ns.ccMounts = map[string]ccMount{"uuid-a": {Name: "a", Addr: hostname + ":1", Path: "/m"}}
			ns.ccPrefix = "p"

			if got, want := runCmd(t, ns, cmd)[0].Error, "unable to unmount /m: device or resource busy"; got != want {
				t.Errorf("hosts %v, %v: error = %q, want %q", hosts, cmd, got, want)
			}
			if len(ns.ccMounts) != 1 {
				t.Errorf("hosts %v, %v: mounts = %v, want the mount that failed", hosts, cmd, ns.ccMounts)
			}
			// the command still runs on the hosts of the namespace
			if want := 1 + len(hosts); unmounts != want {
				t.Errorf("hosts %v, %v: %d unmounts, want %d", hosts, cmd, unmounts, want)
			}
			if cmd == "clear cc" && hosts[hostname] && ns.ccPrefix != "" {
				t.Errorf("prefix after clear cc = %q, want none", ns.ccPrefix)
			}
		}
	}

	runCmdOK(t, nil, "clear namespace mountcmd")
	if got := ListNamespaces(); slices.Contains(got, "mountcmd") {
		t.Errorf("namespaces = %v, want no mountcmd", got)
	}
}

// After a failed unmount, the fan out made the host of the VM close the
// connection of the mount that stayed.
func TestClearCCMountRemote(t *testing.T) {
	ns := nsTNew(t, "mountremote")
	ns.setHosts(map[string]bool{"busy": true, "free": true})
	nsTUnmount(t, func(path string) error {
		if path == "/a" {
			return syscall.EBUSY
		}
		return nil
	})

	// the commands to the other hosts are not in the history
	var mu sync.Mutex
	var sent []string
	old := minicli.Preprocessor
	minicli.Preprocessor = func(c *minicli.Command) error {
		if strings.HasPrefix(c.Original, "mesh send") {
			mu.Lock()
			defer mu.Unlock()
			sent = append(sent, c.Original)
		}
		return old(c)
	}
	t.Cleanup(func() { minicli.Preprocessor = old })

	const (
		toBusy = `mesh send "busy" namespace "mountremote" `
		toFree = `mesh send "free" namespace "mountremote" `
	)
	for _, tc := range []struct {
		cmd  string
		want []string
	}{
		{"clear cc mount", []string{toBusy + "clear cc mount uuid-b", toFree + "clear cc mount"}},
		{"clear cc mount a", []string{toFree + "clear cc mount a"}},
		{"clear cc mount uuid-a", []string{toFree + "clear cc mount uuid-a"}},
		{"clear cc", []string{
			toBusy + "clear cc commands",
			toBusy + "clear cc filter",
			toBusy + "clear cc mount uuid-b",
			toBusy + "clear cc prefix",
			toBusy + "clear cc responses",
			toFree + "clear cc",
		}},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			sent = nil
			ns.ccMounts = map[string]ccMount{
				"uuid-a": {Name: "a", Addr: "busy:1", Path: "/a"},
				"uuid-b": {Name: "b", Addr: "busy:2", Path: "/b"},
				"uuid-c": {Name: "c", Addr: "free:1", Path: "/c"},
			}

			if got, want := runCmd(t, ns, tc.cmd)[0].Error, "unable to unmount /a: device or resource busy"; got != want {
				t.Errorf("error = %q, want %q", got, want)
			}
			if _, ok := ns.ccMounts["uuid-a"]; !ok {
				t.Errorf("mounts = %v, want uuid-a in it", ns.ccMounts)
			}
			slices.Sort(sent)
			if diff := cmp.Diff(tc.want, sent); diff != "" {
				t.Errorf("commands (-want +got):\n%s", diff)
			}
		})
	}

	// the mount of a that stays has no effect on a command for a different mount
	t.Run("other", func(t *testing.T) {
		ns.setHosts(map[string]bool{"busy": true})
		for _, cmd := range []string{"clear cc mount b", "clear cc filter"} {
			sent = nil
			runCmdOK(t, ns, cmd)
			if diff := cmp.Diff([]string{toBusy + cmd}, sent); diff != "" {
				t.Errorf("commands (-want +got):\n%s", diff)
			}
		}
	})
}
