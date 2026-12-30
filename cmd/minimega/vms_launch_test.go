// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// blockingVM is a VM whose Launch waits until release is closed. Launch changes
// the NICs first, as the real launches do.
type blockingVM struct {
	*KvmVM
	release <-chan struct{}
}

func (vm *blockingVM) Launch() error {
	defer vm.lock.Unlock()

	for i := range vm.Networks {
		vm.Networks[i].Tap = "mega_tap0"
		vm.Networks[i].MAC = "02:00:00:00:00:01"
	}

	<-vm.release

	return os.MkdirAll(vm.instancePath, 0700)
}

func (vm *blockingVM) Kill() error {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	vm.State = VM_QUIT

	return nil
}

func (vm *blockingVM) Flush() error { return nil }

func (vm *blockingVM) Disconnect(*ron.Server) error { return nil }

func (vm *blockingVM) copyNoLock() VM {
	return &blockingVM{KvmVM: vm.KvmVM.copyNoLock().(*KvmVM), release: vm.release}
}

// Conflicts takes the lock of vm, the same as the real VM types.
func (vm *blockingVM) Conflicts(vm2 VM) error {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	return vm.conflictsNoLock(vm2)
}

func (vm *blockingVM) conflictsNoLock(vm2 VM) error {
	if vm2, ok := vm2.(*blockingVM); ok {
		return vm.BaseVM.conflicts(vm2.BaseVM)
	}

	return errors.New("unknown VM type")
}

func testLaunchVMs(t *testing.T, release <-chan struct{}) *VMs {
	t.Helper()

	oldBase, oldNewVM := *f_base, newVM
	t.Cleanup(func() { *f_base, newVM = oldBase, oldNewVM })

	*f_base = t.TempDir()
	newVM = func(name, namespace string, _ VMType, config VMConfig) (VM, error) {
		kvm, err := NewKVM(name, namespace, config)
		if err != nil {
			return nil, err
		}

		return &blockingVM{KvmVM: kvm, release: release}, nil
	}

	return &VMs{m: map[int]VM{}}
}

func testLaunchQueue(names ...string) *QueuedVMs {
	return &QueuedVMs{Names: names, VMType: KVM, VMConfig: NewVMConfig()}
}

func launchInfoNames(vms *VMs) []string {
	resp := &minicli.Response{}
	vms.Info([]string{"name"}, resp)

	names := []string{}
	for _, row := range resp.Tabular {
		names = append(names, row[0])
	}
	sort.Strings(names)

	return names
}

func waitLaunchCount(t *testing.T, vms *VMs, want int) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for vms.Count() != want {
		if time.Now().After(deadline) {
			t.Fatalf("Count() = %v, want %v", vms.Count(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

func drainLaunchErrs(errs <-chan error) []error {
	var res []error
	for err := range errs {
		res = append(res, err)
	}

	return res
}

func TestVMsLaunchDoesNotBlockInfo(t *testing.T) {
	release := make(chan struct{})
	vms := testLaunchVMs(t, release)

	errs := vms.Launch("", DefaultNamespace, testLaunchQueue("slow"))
	waitLaunchCount(t, vms, 1)

	done := make(chan []string)
	go func() { done <- launchInfoNames(vms) }()

	select {
	case names := <-done:
		if len(names) != 0 {
			t.Errorf("Info() during launch = %v, want no VMs", names)
		}
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("Info() blocked while a VM is launching")
	}

	close(release)

	if got := drainLaunchErrs(errs); len(got) != 0 {
		t.Fatalf("Launch() errors = %v", got)
	}

	if got, want := launchInfoNames(vms), []string{"slow"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Info() after launch = %v, want %v", got, want)
	}
	if got := vms.Count(); got != 1 {
		t.Errorf("Count() after launch = %v, want 1", got)
	}
}

func TestVMsLaunchConflictInBatch(t *testing.T) {
	release := make(chan struct{})
	close(release)
	vms := testLaunchVMs(t, release)

	got := drainLaunchErrs(vms.Launch("", DefaultNamespace, testLaunchQueue("dup", "dup")))
	if len(got) != 1 || !strings.Contains(got[0].Error(), "duplicate VM name") {
		t.Fatalf("Launch() errors = %v, want one duplicate VM name error", got)
	}

	if got, want := launchInfoNames(vms), []string{"dup"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Info() = %v, want %v", got, want)
	}
}

func TestVMsLaunchConflictWithPending(t *testing.T) {
	release := make(chan struct{})
	vms := testLaunchVMs(t, release)

	first := vms.Launch("", DefaultNamespace, testLaunchQueue("a"))
	waitLaunchCount(t, vms, 1)

	got := drainLaunchErrs(vms.Launch("", DefaultNamespace, testLaunchQueue("a")))
	if len(got) != 1 || !strings.Contains(got[0].Error(), "duplicate VM name") {
		close(release)
		t.Fatalf("second Launch() errors = %v, want one duplicate VM name error", got)
	}

	close(release)

	if got := drainLaunchErrs(first); len(got) != 0 {
		t.Fatalf("first Launch() errors = %v", got)
	}
	if got, want := launchInfoNames(vms), []string{"a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Info() = %v, want %v", got, want)
	}
}

func TestVMsFlushAllWaitsForLaunches(t *testing.T) {
	release := make(chan struct{})
	vms := testLaunchVMs(t, release)

	errs := vms.Launch("", DefaultNamespace, testLaunchQueue("slow"))
	waitLaunchCount(t, vms, 1)

	done := make(chan struct{})
	go func() {
		vms.FlushAll(nil)
		close(done)
	}()

	select {
	case <-done:
		close(release)
		t.Fatal("FlushAll() returned while a VM is launching")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("FlushAll() did not return after the launch")
	}

	if got := drainLaunchErrs(errs); len(got) != 0 {
		t.Fatalf("Launch() errors = %v", got)
	}
	if got, want := launchInfoNames(vms), []string{"slow"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Info() = %v, want %v", got, want)
	}
}

// TestVMsConflictsWithLaunchingKVM checks the conflict test against KVM VMs
// that are launching. NewKVM returns a locked VM, and the lock stays held until
// the launch of the VM returns.
func TestVMsConflictsWithLaunchingKVM(t *testing.T) {
	oldBase := *f_base
	t.Cleanup(func() { *f_base = oldBase })
	*f_base = t.TempDir()

	shared := NewVMConfig()
	shared.Snapshot = false
	shared.Disks = DiskConfigs{{Path: "shared.qcow2"}}

	tests := []struct {
		name         string
		pending, new string
		config       VMConfig
		want         string
	}{
		{"no conflict", "a", "b", NewVMConfig(), ""},
		{"same name", "a", "a", NewVMConfig(), "duplicate VM name"},
		{"same disk", "a", "b", shared, "disk conflict"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pending, err := NewKVM(tt.pending, DefaultNamespace, tt.config)
			if err != nil {
				t.Fatal(err)
			}
			vm, err := NewKVM(tt.new, DefaultNamespace, tt.config)
			if err != nil {
				t.Fatal(err)
			}

			vms := &VMs{m: map[int]VM{}, pending: map[int]VM{pending.GetID(): pending.copyNoLock()}}

			done := make(chan error, 1)
			go func() { done <- vms.conflicts(vm) }()

			select {
			case err := <-done:
				if tt.want == "" && err != nil {
					t.Errorf("conflicts() = %v, want nil", err)
				}
				if tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
					t.Errorf("conflicts() = %v, want an error with %q", err, tt.want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("conflicts() waits for the lock of a VM that is launching")
			}
		})
	}
}

// TestVMsConflictsLocksLaunchedKVM checks that the conflict test takes the
// lock of a launched VM, because commands change its fields under that lock.
func TestVMsConflictsLocksLaunchedKVM(t *testing.T) {
	oldBase := *f_base
	t.Cleanup(func() { *f_base = oldBase })
	*f_base = t.TempDir()

	// NewKVM returns each VM with its lock held
	launched, err := NewKVM("a", DefaultNamespace, NewVMConfig())
	if err != nil {
		t.Fatal(err)
	}
	vm, err := NewKVM("b", DefaultNamespace, NewVMConfig())
	if err != nil {
		t.Fatal(err)
	}

	vms := &VMs{m: map[int]VM{launched.GetID(): launched}}

	done := make(chan error, 1)
	go func() { done <- vms.conflicts(vm) }()

	select {
	case err := <-done:
		t.Fatalf("conflicts() = %v without the lock of the launched VM", err)
	case <-time.After(100 * time.Millisecond):
	}

	launched.lock.Unlock()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("conflicts() = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("conflicts() did not return after the launched VM was unlocked")
	}
}

func TestVMsLaunchBatch(t *testing.T) {
	release := make(chan struct{})
	close(release)
	vms := testLaunchVMs(t, release)

	errs := vms.Launch("", DefaultNamespace, testLaunchQueue("a", "b", "c"))

	done := make(chan []error, 1)
	go func() { done <- drainLaunchErrs(errs) }()

	select {
	case got := <-done:
		if len(got) != 0 {
			t.Fatalf("Launch() errors = %v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Launch() of a batch did not return")
	}

	if got, want := launchInfoNames(vms), []string{"a", "b", "c"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Info() = %v, want %v", got, want)
	}
}

// TestVMsConflictsWithLaunchChange checks that the conflict test reads no field
// that the launch of a pending VM changes. Run it with -race.
func TestVMsConflictsWithLaunchChange(t *testing.T) {
	release := make(chan struct{})
	vms := testLaunchVMs(t, release)

	nic := func(names ...string) *QueuedVMs {
		q := testLaunchQueue(names...)
		q.Networks = NetConfigs{{VLAN: 100}}
		return q
	}

	first := vms.Launch("", DefaultNamespace, nic("a"))
	waitLaunchCount(t, vms, 1)
	second := vms.Launch("", DefaultNamespace, nic("b"))
	waitLaunchCount(t, vms, 2)

	close(release)

	if got := append(drainLaunchErrs(first), drainLaunchErrs(second)...); len(got) != 0 {
		t.Fatalf("Launch() errors = %v", got)
	}
}

// TestVMsLaunchResources checks that the resources of a launching VM count.
func TestVMsLaunchResources(t *testing.T) {
	release := make(chan struct{})
	vms := testLaunchVMs(t, release)

	q := testLaunchQueue("slow")
	q.VCPUs = 3
	q.Memory = 512
	q.Coschedule = 2
	q.Networks = NetConfigs{{VLAN: 100}}

	errs := vms.Launch("", DefaultNamespace, q)
	waitLaunchCount(t, vms, 1)

	check := func(when string) {
		t.Helper()

		if cpu, mem, net := vms.Commit(); cpu != 3 || mem != 512 || net != 1 {
			t.Errorf("Commit() %v the launch = %v, %v, %v, want 3, 512, 1", when, cpu, mem, net)
		}
		if got := vms.Limit(); got != 2 {
			t.Errorf("Limit() %v the launch = %v, want 2", when, got)
		}
	}

	check("during")
	close(release)

	if got := drainLaunchErrs(errs); len(got) != 0 {
		t.Fatalf("Launch() errors = %v", got)
	}

	check("after")
}

// TestVMsLaunchGetFilesError checks that a failed file fetch counts as a
// failure of all the VMs of the entry.
func TestVMsLaunchGetFilesError(t *testing.T) {
	vms := testLaunchVMs(t, nil)

	oldGet := getFile
	t.Cleanup(func() { getFile = oldGet })
	getFile = func(string, string) (string, error) { return "", errors.New("no such file") }

	q := testLaunchQueue("a", "b", "c")
	q.KernelPath = *f_iomBase + "/vmlinuz"

	errs := drainLaunchErrs(vms.Launch("", DefaultNamespace, q))
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "no such file") {
		t.Fatalf("Launch() errors = %v, want one file error", errs)
	}
	if got := launchedCount(len(q.Names), errs); got != 0 {
		t.Errorf("launchedCount() = %v, want 0", got)
	}
	if got := vms.Count(); got != 0 {
		t.Errorf("Count() = %v, want 0", got)
	}
}

// TestVMsApplyLaunching checks that a command waits for the matching VMs that
// are launching, and only for them.
func TestVMsApplyLaunching(t *testing.T) {
	release := make(chan struct{})
	vms := testLaunchVMs(t, release)

	idle, err := newVM("idle", DefaultNamespace, KVM, NewVMConfig())
	if err != nil {
		t.Fatal(err)
	}
	idle.(*blockingVM).lock.Unlock()
	vms.m[idle.GetID()] = idle

	errs := vms.Launch("", DefaultNamespace, testLaunchQueue("slow"))
	waitLaunchCount(t, vms, 2)

	vms.mu.Lock()
	var id int
	for _, vm := range vms.pending {
		id = vm.GetID()
	}
	vms.mu.Unlock()

	// a command for another VM does not wait
	polltest.Within(t, "a command for a VM that is not launching", func() {
		if err := vms.Apply("idle", func(VM, bool) (bool, error) { return true, nil }); err != nil {
			t.Errorf("Apply(idle) = %v", err)
		}
	})

	type result struct {
		target string
		slow   bool
		err    error
	}

	targets := []string{Wildcard, "slow", "idle,slow", strconv.Itoa(id)}
	results := make(chan result, len(targets)+1)
	for _, target := range targets {
		go func() {
			var found atomic.Bool
			err := vms.Apply(target, func(vm VM, _ bool) (bool, error) {
				if vm.GetName() == "slow" {
					found.Store(true)
				}
				return true, nil
			})
			results <- result{target, found.Load(), err}
		}()
	}

	// a flush of the VM also waits: the VM is then in a state to keep
	go func() {
		err := vms.Flush("slow", nil)
		if err != nil && strings.Contains(err.Error(), "VM state error") {
			err = nil
		}
		results <- result{"flush slow", true, err}
	}()

	select {
	case r := <-results:
		t.Errorf("command for %q returned %v during the launch", r.target, r.err)
		results <- r
	case <-time.After(50 * time.Millisecond):
	}

	// the commands that wait do not block vm info
	polltest.Within(t, "vm info during the launch", func() {
		if got, want := launchInfoNames(vms), []string{"idle"}; !reflect.DeepEqual(got, want) {
			t.Errorf("Info() during the launch = %v, want %v", got, want)
		}
	})

	close(release)

	if got := drainLaunchErrs(errs); len(got) != 0 {
		t.Fatalf("Launch() errors = %v", got)
	}

	for range len(targets) + 1 {
		if r := <-results; r.err != nil || !r.slow {
			t.Errorf("command for %q: reached the launched VM %v, error %v, want true and no error", r.target, r.slow, r.err)
		}
	}
}

// destroyTestNamespace returns a namespace from NewNamespace whose VMs launch
// when release is closed. The test must destroy the namespace.
func destroyTestNamespace(t *testing.T, release <-chan struct{}) *Namespace {
	t.Helper()

	fakeHostTaps(t)
	testLaunchVMs(t, release)

	oldFiles := *f_iomBase
	t.Cleanup(func() { *f_iomBase = oldFiles })
	*f_iomBase = t.TempDir()

	return NewNamespace(DefaultNamespace)
}

// TestNamespaceDestroyWaitsForLaunches checks that a destroy also kills and
// flushes a VM that is launching.
func TestNamespaceDestroyWaitsForLaunches(t *testing.T) {
	release := make(chan struct{})
	ns := destroyTestNamespace(t, release)

	launched := make(chan []error, 1)
	go func() { launched <- ns.Launch("", testLaunchQueue("slow")) }()
	waitLaunchCount(t, &ns.VMs, 1)

	destroyed := make(chan error, 1)
	go func() { destroyed <- ns.Destroy() }()

	select {
	case err := <-destroyed:
		t.Errorf("Destroy() = %v during the launch", err)
		destroyed <- err
	case <-time.After(50 * time.Millisecond):
	}

	close(release)

	if errs := <-launched; len(errs) != 0 {
		t.Errorf("Launch() errors = %v", errs)
	}
	if err := <-destroyed; err != nil {
		t.Errorf("Destroy() = %v", err)
	}
	if got := ns.VMs.Count(); got != 0 {
		t.Errorf("Count() after the destroy = %v, want 0", got)
	}
}

// TestNamespaceDestroyDuringGetFiles checks that a launch that still fetches
// files does not delay a destroy, and launches no VM after it.
func TestNamespaceDestroyDuringGetFiles(t *testing.T) {
	released := make(chan struct{})
	close(released)
	ns := destroyTestNamespace(t, released)

	oldGet := getFile
	t.Cleanup(func() { getFile = oldGet })

	fetching, fetched := make(chan struct{}), make(chan struct{})
	getFile = func(string, string) (string, error) {
		close(fetching)
		<-fetched
		return "", nil
	}

	q := testLaunchQueue("a", "b")
	q.KernelPath = *f_iomBase + "/vmlinuz"

	launched := make(chan []error, 1)
	go func() { launched <- ns.Launch("", q) }()
	<-fetching

	polltest.Within(t, "the destroy", func() {
		if err := ns.Destroy(); err != nil {
			t.Errorf("Destroy() = %v", err)
		}
	})

	close(fetched)

	errs := <-launched
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "was destroyed") || launchedCount(len(q.Names), errs) != 0 {
		t.Errorf("Launch() errors = %v, want one error for all the VMs", errs)
	}
	if got := ns.VMs.Count(); got != 0 {
		t.Errorf("Count() after the destroy = %v, want 0", got)
	}
}

// TestHostLaunchLocalCounts checks the counts of a launch on this node.
func TestHostLaunchLocalCounts(t *testing.T) {
	released := make(chan struct{})
	close(released)
	testLaunchVMs(t, released)

	ns := &Namespace{Name: "test", VMs: VMs{m: map[int]VM{}}}

	res := ns.hostLaunch(hostname, testLaunchQueue("a", "b", "a"))
	if res.host != hostname || res.launched != 2 || res.failed != 1 || !strings.Contains(res.err, "duplicate VM name") {
		t.Errorf("hostLaunch() = %+v, want 2 launched and 1 failed with a duplicate VM name", res)
	}
}

func TestNewMeshageVMResponse(t *testing.T) {
	cmd := meshageVMLaunch{QueuedVMs: testLaunchQueue("a", "b", "c"), TID: 7}

	got := newMeshageVMResponse(cmd, []error{errors.New("vm failed")})
	want := meshageVMResponse{Errors: []string{"vm failed"}, Launched: 2, TID: 7}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("newMeshageVMResponse() = %+v, want %+v", got, want)
	}
}
