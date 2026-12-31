// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// vmcTCalls records the calls to the VMs of vmcTStates.
type vmcTCalls struct {
	mu    sync.Mutex
	calls []string
}

// vmcTVM is a VM that records the calls to it and does nothing.
type vmcTVM struct {
	*KvmVM
	rec  *vmcTCalls
	fail error // the result of each call
}

func (v *vmcTVM) record(call string) error {
	v.rec.mu.Lock()
	defer v.rec.mu.Unlock()

	v.rec.calls = append(v.rec.calls, call+" "+v.Name)
	return v.fail
}

func (v *vmcTVM) Start() error                 { return v.record("start") }
func (v *vmcTVM) Stop() error                  { return v.record("stop") }
func (v *vmcTVM) Kill() error                  { return v.record("kill") }
func (v *vmcTVM) Flush() error                 { return v.record("flush") }
func (v *vmcTVM) Connect(*ron.Server) error    { return nil }
func (v *vmcTVM) Disconnect(*ron.Server) error { return nil }

// vmcTStates returns a namespace with one VM for each state. The IDs start at
// 1, and the name of each VM is its state.
func vmcTStates(t *testing.T) (*Namespace, *vmcTCalls) {
	t.Helper()

	rec := &vmcTCalls{}
	var vms []VM
	for i, state := range []VMState{VM_BUILDING, VM_RUNNING, VM_PAUSED, VM_QUIT, VM_ERROR} {
		vm := testVM(KVM, state).(*KvmVM)
		vm.ID, vm.Name = i+1, strings.ToLower(state.String())
		vm.instancePath = t.TempDir() // a start writes the configuration
		vms = append(vms, &vmcTVM{KvmVM: vm, rec: rec})
	}

	return vmcTNamespace(t, vms...), rec
}

// vmcTIDs returns the sorted IDs of the VMs of ns.
func vmcTIDs(ns *Namespace) []int {
	return slices.Sorted(maps.Keys(ns.VMs.m))
}

// vmcTLog returns the log messages from now on, at level and above.
func vmcTLog(t *testing.T, level log.Level) *log.Ring {
	t.Helper()

	ring := log.NewRing(256)
	log.AddLogRing(t.Name(), ring, level)
	t.Cleanup(func() { log.DelLogger(t.Name()) })

	return ring
}

// vmcTStrings returns the texts of errs.
func vmcTStrings(errs []error) []string {
	var res []string
	for _, err := range errs {
		res = append(res, err.Error())
	}

	return res
}

func TestVMCommandTargets(t *testing.T) {
	all := []int{1, 2, 3, 4, 5}

	for _, tc := range []struct {
		cmd, err string
		calls    []string // sorted
		stay     []int
	}{
		{"vm start all", "", []string{"start building", "start paused"}, all},
		{"vm start building", "", []string{"start building"}, all},
		{"vm start 4", "", []string{"start quit"}, all},
		{"vm start error", "", []string{"start error"}, all},
		{"vm start running", "vm is already running", nil, all},
		{"vm start building,quit,error", "", []string{"start building", "start error", "start quit"}, all},
		{"vm stop all", "", []string{"stop running"}, all},
		{"vm stop paused", "VM state error: paused", nil, all},
		{"vm stop building,running", "", []string{"stop running"}, all},
		{"vm stop 2", "", []string{"stop running"}, all},
		{"vm kill all", "", []string{"kill building", "kill paused", "kill running"}, all},
		{"vm kill quit", "VM state error: quit", nil, all},
		{"vm kill nosuch", "vm not found: nosuch", nil, all},
		{"vm kill 99", "vm not found: 99", nil, all},
		{"vm kill nosuch,99", "", nil, all},
		{"vm kill nosuch,running", "", []string{"kill running"}, all},
		{"vm kill foo[", "unterminated '['", nil, all},
		{"vm flush", "", []string{"flush error", "flush quit"}, []int{1, 2, 3}},
		{"vm flush all", "", []string{"flush error", "flush quit"}, []int{1, 2, 3}},
		{"vm flush running", "VM state error: running", nil, all},
		{"vm flush [4-5]", "", []string{"flush error", "flush quit"}, []int{1, 2, 3}},
		{`vm start ""`, "vm not found: ", nil, all},
		{`vm stop ""`, "vm not found: ", nil, all},
		{`vm kill ""`, "vm not found: ", nil, all},
		{`vm flush ""`, "vm not found: ", nil, all},
		{`vm tag "" a b`, "vm not found: ", nil, all},
		{`clear vm tag ""`, "vm not found: ", nil, all},
		{`clear vm net bond ""`, "vm not found: ", nil, all},
		{`vm cdrom eject ""`, "vm not found: ", nil, all},
		{"vm start 004", "vm not found: 004", nil, all},
		{"vm kill +2", "vm not found: +2", nil, all},
		{"vm stop 002,3", "", nil, all},
		{"vm qmp 4 x", "vm not KVM: 4", nil, all},
		{"vm qmp 004 x", "vm not found: 004", nil, all},
		{"vm save 004 x", "vm not found: 004", nil, all},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			ns, rec := vmcTStates(t)

			got := ""
			for _, r := range runCmd(t, ns, tc.cmd) {
				got += r.Error
			}
			if got != tc.err {
				t.Errorf("error %q, want %q", got, tc.err)
			}

			slices.Sort(rec.calls)
			if !slices.Equal(rec.calls, tc.calls) {
				t.Errorf("calls %q, want %q", rec.calls, tc.calls)
			}
			if ids := vmcTIDs(ns); !slices.Equal(ids, tc.stay) {
				t.Errorf("VMs that stay = %v, want %v", ids, tc.stay)
			}
		})
	}
}

// "vm stop", "vm kill", and "vm flush" reach the VMs of each host, and a host
// without the VM gives no error.
func TestVMCommandsOnHosts(t *testing.T) {
	all := [2][]int{{1, 2}, {1, 2}}
	for _, tc := range []struct {
		cmd   string
		resps []string
		calls map[string][]string // of each host
		stay  [2][]int            // on kn1 and on kn2
	}{
		{"vm stop run1", []string{"kn1||"}, map[string][]string{"kn1": {"stop run1"}}, all},
		{"vm kill run2", []string{"kn2||"}, map[string][]string{"kn2": {"kill run2"}}, all},
		{"vm stop all", []string{"kn1||", "kn2||"}, map[string][]string{"kn1": {"stop run1"}, "kn2": {"stop run2"}}, all},
		{"vm kill run[1-2]", []string{"kn1||", "kn2||"}, map[string][]string{"kn1": {"kill run1"}, "kn2": {"kill run2"}}, all},
		{"vm flush", []string{"kn1||", "kn2||"}, map[string][]string{"kn1": {"flush quit1"}, "kn2": {"flush quit2"}}, [2][]int{{1}, {1}}},
		// Bug: each host without the VM gave the error "vm not found".
		{"vm flush quit1", []string{"kn1||"}, map[string][]string{"kn1": {"flush quit1"}}, [2][]int{{1}, {1, 2}}},
		{"vm flush nosuch", []string{"me||vm not found: nosuch"}, nil, all},
		{"vm kill nosuch", []string{"me||vm not found: nosuch"}, nil, all},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			meshTHostname(t, "me")
			ns := nsTNew(t, "vmhosts")
			ns.setHosts(map[string]bool{}) // this node has no VM
			net := meshTStart(t)

			hosts, recs := map[string]*Namespace{}, map[string]*vmcTCalls{}
			for i, host := range []string{"kn1", "kn2"} {
				hosts[host], recs[host] = meshTHost(t, net, ns, host), &vmcTCalls{}
				for j, state := range []VMState{VM_RUNNING, VM_QUIT} {
					vm := testVM(KVM, state).(*KvmVM)
					vm.ID, vm.Name = j+1, fmt.Sprintf("%v%d", []string{"run", "quit"}[j], i+1)
					hosts[host].VMs.m[vm.ID] = &vmcTVM{KvmVM: vm, rec: recs[host]}
				}
			}

			if diff := cmp.Diff(tc.resps, meshTRows(runCmd(t, ns, tc.cmd))); diff != "" {
				t.Errorf("responses (-want +got):\n%s", diff)
			}
			for i, host := range []string{"kn1", "kn2"} {
				if diff := cmp.Diff(tc.calls[host], recs[host].calls); diff != "" {
					t.Errorf("calls to the VMs of %v (-want +got):\n%s", host, diff)
				}
				if diff := cmp.Diff(tc.stay[i], vmcTIDs(hosts[host])); diff != "" {
					t.Errorf("VMs that stay on %v (-want +got):\n%s", host, diff)
				}
			}
		})
	}
}

// "vm info", "vm start all", "vm kill all", and "vm flush" see and change only
// the VMs of their namespace, also when another one has VMs with the same names.
func TestVMCommandsOwnNamespace(t *testing.T) {
	other, otherRec := vmcTStates(t)
	other.Name = "vmc-other"
	addTestNamespace(t, other)
	ns, rec := vmcTStates(t)

	check := func(when string, ns *Namespace, want ...string) {
		t.Helper()

		var got []string
		for _, row := range runCmdOK(t, ns, ".columns name vm info")[0].Tabular {
			got = append(got, row[0])
		}
		slices.Sort(got)
		if d := cmp.Diff(want, got); d != "" {
			t.Errorf("VMs of %v %v (-want +got):\n%s", ns.Name, when, d)
		}
	}
	all := []string{"building", "error", "paused", "quit", "running"}
	check("before the commands", ns, all...)

	for _, tc := range []struct {
		cmd   string
		calls []string // sorted
	}{
		{"vm start all", []string{"start building", "start paused"}},
		{"vm kill all", []string{"kill building", "kill paused", "kill running"}},
		{"vm flush", []string{"flush error", "flush quit"}},
	} {
		rec.calls = nil
		runCmdOK(t, ns, tc.cmd)

		slices.Sort(rec.calls)
		if !slices.Equal(rec.calls, tc.calls) || len(otherRec.calls) != 0 {
			t.Errorf("%v: calls %q, and %q in the other namespace, want %q and none", tc.cmd, rec.calls, otherRec.calls, tc.calls)
		}
	}
	check("after the flush", ns, "building", "paused", "running")
	check("after the flush of vmc-test", other, all...)

	// a name of the other namespace is free
	runCmdOK(t, ns, "ns queueing true")
	runCmdOK(t, ns, "vm launch kvm quit")
}

// Each launched VM has a copy of the configured tags.
func TestVMLaunchTags(t *testing.T) {
	ns := nsTNew(t, "tags")
	ns.vmConfig.QemuPath = "/no/such/qemu" // each VM exists, with the tag "error"

	want := map[string]string{"vm0 color": "red", "vm0 shape": "square", "vm1 color": "red", "vm1 shape": "square"}
	check := func(when string) {
		t.Helper()

		got := map[string]string{}
		for _, row := range runCmdOK(t, ns, "vm tag all")[0].Tabular {
			if row[1] != "error" {
				got[row[0]+" "+row[1]] = row[2]
			}
		}
		if d := cmp.Diff(want, got); d != "" {
			t.Errorf("tags after %v (-want +got):\n%s", when, d)
		}
	}

	runCmdOK(t, ns, "vm config tag color red")
	runCmdOK(t, ns, "vm config tag shape square")
	runCmdOK(t, ns, "vm launch kvm vm[0-1]")
	check("the launch")
	runCmdOK(t, ns, "clear vm config tag color")
	check("the clear of one configured tag")

	runCmdOK(t, ns, "vm tag vm1 color blue")
	want["vm1 color"] = "blue"
	check("a change of vm1")

	runCmdOK(t, ns, "vm launch kvm vm2")
	want["vm2 shape"] = "square"
	runCmdOK(t, ns, "clear vm config tag")
	check("the clear of all configured tags")
}

// An error of a VM is the error of the command.
func TestVMCommandErrors(t *testing.T) {
	for _, tc := range []struct{ cmd, call string }{
		{"vm stop all", "stop running"},
		{"vm kill running", "kill running"},
		{"vm kill all", "kill running"},
		{"vm start building", "start building"},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			ns, rec := vmcTStates(t)
			_, name, _ := strings.Cut(tc.call, " ")
			ns.VMs.findVM(name).(*vmcTVM).fail = errors.New("no luck")

			if got := runCmdErr(t, ns, tc.cmd); got != "no luck" {
				t.Errorf("error %q, want %q", got, "no luck")
			}
			if !slices.Contains(rec.calls, tc.call) {
				t.Errorf("calls %q, want %q", rec.calls, tc.call)
			}
		})
	}
}

// Bug: the conflict check compared each name with each name, and a count had no limit.
func TestExpandLaunchNamesLarge(t *testing.T) {
	const limit = 1 << 20

	for _, tc := range []struct {
		arg  string
		want int
		err  string
	}{
		{arg: strconv.Itoa(limit), want: limit},
		{arg: "a[1-100000]", want: 100000},
		{arg: strconv.Itoa(limit + 1), err: "invalid number of vms (must be <= 1048576)"},
	} {
		var names []string
		var err error
		polltest.Within(t, "expandLaunchNames("+tc.arg+")", func() {
			names, _, err = expandLaunchNames(tc.arg)
		})

		got := ""
		if err != nil {
			got = err.Error()
		}
		if got != tc.err {
			t.Errorf("%v: error %q, want %q", tc.arg, got, tc.err)
		}
		if len(names) != tc.want {
			t.Errorf("%v: %v names, want %v", tc.arg, len(names), tc.want)
		}
	}
}

// Bug: "vm flush" reported no error when it could not flush a VM, and dropped the VM.
func TestVMFlushReportsError(t *testing.T) {
	for _, cmd := range []string{"vm flush", "vm flush all"} {
		t.Run(cmd, func(t *testing.T) {
			ns := vmcTNamespace(t)
			for i, name := range []string{"good", "bad"} {
				ns.VMs.m[i] = testFlushableKVM(t, i, name, ns.Name, VM_QUIT)
			}

			// the flush cannot remove an alias that is a folder with a file
			alias := filepath.Join(*f_base, "namespaces", ns.Name, ns.VMs.m[1].GetUUID())
			if err := os.Remove(alias); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(alias, "x"), 0o755); err != nil {
				t.Fatal(err)
			}

			got := ""
			for _, r := range runCmd(t, ns, cmd) {
				got += r.Error
			}
			if !strings.Contains(got, "directory not empty") {
				t.Errorf("error %q, want %q", got, "directory not empty")
			}
			if ids := vmcTIDs(ns); !slices.Equal(ids, []int{1}) {
				t.Errorf("VMs that stay = %v, want only 1", ids)
			}

			// a second flush works after the cause is gone
			if err := os.RemoveAll(alias); err != nil {
				t.Fatal(err)
			}
			runCmdOK(t, ns, cmd)
			if ids := vmcTIDs(ns); len(ids) != 0 {
				t.Errorf("VMs after the second flush = %v, want none", ids)
			}
		})
	}
}

// The names stay in their order. Two names that differ only in letter case
// give a warning, and two equal names give an error.
func TestExpandLaunchNamesRules(t *testing.T) {
	name := rapid.SampledFrom([]string{"a", "A", "b", "B", "ab", "Ab", "aB", "web-1"})

	rapid.Check(t, func(t *rapid.T) {
		names := rapid.SliceOfN(name, 1, 6).Draw(t, "names")

		equal := false
		var want []string
		for i, a := range names {
			for _, b := range names[i+1:] {
				if a == b {
					equal = true
				} else if strings.EqualFold(a, b) {
					want = append(want, caseConflictWarning(fmt.Sprintf("`%s` and `%s` conflict in VMs to launch", a, b)))
				}
			}
		}

		got, warnings, err := expandLaunchNames(strings.Join(names, ","))
		if equal {
			if err == nil || !strings.Contains(err.Error(), "is specified twice in VMs to launch") {
				t.Fatalf("%q: error %v, want a name that is specified twice", names, err)
			}
			return
		}

		if err != nil || !slices.Equal(got, names) {
			t.Fatalf("got %q and error %v, want %q", got, err, names)
		}
		if !slices.Equal(warnings, want) {
			t.Fatalf("%q: warnings %q, want %q", names, warnings, want)
		}
	})
}

// Bug: a list with an empty part, such as "a,,b", gave a VM with no name.
func TestExpandLaunchNamesForms(t *testing.T) {
	for _, tc := range []struct {
		arg  string
		want []string
		err  string
	}{
		{"3", []string{"", "", ""}, ""},
		{"foo[1-3],bar", []string{"foo1", "foo2", "foo3", "bar"}, ""},
		{"web[08-10]", []string{"web08", "web09", "web10"}, ""},
		{"0", nil, "invalid number of vms (must be > 0)"},
		{"-1", nil, "invalid number of vms (must be > 0)"},
		{"", nil, "no VMs to launch"},
		{"foo[", nil, "unterminated '['"},
		{"a,,b", nil, "invalid list of vm names `a,,b`: a name is empty"},
		{",a", nil, "invalid list of vm names `,a`: a name is empty"},
		{"a,", []string{"a"}, ""},
		{"a,,", nil, "invalid list of vm names `a,,`: a name is empty"},
		{",", nil, "invalid list of vm names `,`: a name is empty"},
		{"a[1-2],,b", nil, "invalid list of vm names `a[1-2],,b`: a name is empty"},
		{"3,,", nil, "invalid list of vm names `3,,`: a name is empty"},
		{"a[1,,2]", nil, `strconv.Atoi: parsing "": invalid syntax`},
		{"all", nil, "invalid vm name, `all` is a reserved word"},
		{"a,all", nil, "invalid vm name, `all` is a reserved word"},
		{"[5]", nil, "invalid vm name, `5` is an integer"},
		{"vince", []string{"vince"}, ""},
	} {
		t.Run(tc.arg, func(t *testing.T) {
			ring := vmcTLog(t, log.WARN)

			got, _, err := expandLaunchNames(tc.arg)
			if tc.err != "" && (err == nil || err.Error() != tc.err) || tc.err == "" && err != nil {
				t.Errorf("error %v, want %q", err, tc.err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("names %q, want %q", got, tc.want)
			}

			warned := strings.Contains(strings.Join(ring.Dump(), ""), "vince is unstoppable")
			if warned != (tc.arg == "vince") {
				t.Errorf("warning about vince = %v", warned)
			}
		})
	}
}

func FuzzExpandLaunchNames(f *testing.F) {
	for _, s := range []string{"3", "a,b", "foo[1-3]", "A,a", "all", "[0]", ",", "a,,b", "0", "-1", "foo["} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		// each range can give 1048576 names, so more of them take long
		if len(s) > 64 || strings.Count(s, "-") > 2 {
			t.Skip()
		}

		names, _, err := expandLaunchNames(s)
		if err != nil {
			if names != nil {
				t.Fatalf("%v names with the error %v", len(names), err)
			}
			return
		}

		if len(names) == 0 || len(names) > maxLaunchVMs {
			t.Fatalf("%v names, want 1 to %v", len(names), maxLaunchVMs)
		}

		seen := map[string]bool{}
		for _, name := range names {
			if name == "" && strings.ContainsFunc(s, unicode.IsLetter) {
				t.Fatalf("%q gives a VM with no name", s)
			}
			if name != "" && seen[name] {
				t.Fatalf("the name %q is there twice", name)
			}
			if isReserved(name) {
				t.Fatalf("the name %q is reserved", name)
			}
			seen[name] = true
		}
	})
}

// Bug: a container with a host name above 64 characters failed at its start with
// only "container shim exited during setup".
func TestVMLaunchContainerHostname(t *testing.T) {
	name64 := strings.Repeat("a", 31) + "." + strings.Repeat("b", 32)
	name65 := name64 + "b"
	tooLong := "invalid hostname `" + name65 + "`: length is 65, max 64 for a container"

	for _, tc := range []struct {
		name, hostname, launch, want string
	}{
		{"name with 64 characters", "", "container " + name64, ""},
		{"name with 65 characters", "", "container web," + name65, tooLong},
		{"short hostname", "web", "container " + name65, ""},
		{"hostname with 65 characters", name65, "container 2", tooLong},
		{"KVM", name65, "kvm " + name65, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := vmcTNamespace(t)
			ns.QueueVMs = true
			ns.vmConfig.Hostname = tc.hostname

			if got := runCmd(t, ns, "vm launch "+tc.launch)[0].Error; got != tc.want {
				t.Errorf("error %q, want %q", got, tc.want)
			}
			if got := len(ns.queued()); (got == 0) != (tc.want != "") {
				t.Errorf("%d entries in the queue after the error %q", got, tc.want)
			}
		})
	}
}

func TestVMLaunchQueue(t *testing.T) {
	ns := vmcTNamespace(t)

	if got, want := runCmdErr(t, ns, "vm launch"), "namespace must contain at least one queued VM to launch VMs"; got != want {
		t.Errorf("empty queue: error %q, want %q", got, want)
	}

	for _, cmd := range []string{
		"ns queueing true",
		"vm config memory 777",
		"vm config save big",
		"vm config memory 512",
		"vm launch kvm b[1-3],web",
		"vm config memory 1024",
		"vm config tags k v",
		"vm launch container c1 big",
	} {
		runCmdOK(t, ns, cmd)
	}

	// a refused launch adds nothing to the queue
	if got, want := runCmdErr(t, ns, "vm launch kvm d1 nosuch"), "config nosuch does not exist"; got != want {
		t.Errorf("unknown config: error %q, want %q", got, want)
	}
	runCmdOK(t, ns, "vm config uuid u-1")
	if got, want := runCmdErr(t, ns, "vm launch kvm 2"), "cannot launch multiple VMs with a pre-configured UUID"; got != want {
		t.Errorf("two VMs with one UUID: error %q, want %q", got, want)
	}

	type entry struct {
		Names  []string
		Type   VMType
		Memory uint64
		Tags   int
	}
	var got []entry
	for _, q := range ns.queued() {
		got = append(got, entry{q.Names, q.VMType, q.Memory, len(q.Tags)})
	}
	want := []entry{
		{[]string{"b1", "b2", "b3", "web"}, KVM, 512, 0},
		{[]string{"c1"}, CONTAINER, 777, 0},
	}
	if d := cmp.Diff(want, got); d != "" {
		t.Errorf("queue (-want +got):\n%s", d)
	}

	ns.Hosts = map[string]bool{}
	if got, want := runCmdErr(t, ns, "vm launch"), "namespace must contain at least one host to launch VMs"; got != want {
		t.Errorf("no hosts: error %q, want %q", got, want)
	}

	// with queueing off, a launch does not wait for a "vm launch"
	runCmdOK(t, ns, "clear vm config")
	runCmdOK(t, ns, "ns queueing false")
	if got, want := runCmdErr(t, ns, "vm launch kvm e1"), "namespace must contain at least one host to launch VMs"; got != want {
		t.Errorf("no queueing and no hosts: error %q, want %q", got, want)
	}
}

// Each VM of these launches has a conflict, so that no QEMU starts.
func TestNamespaceLaunchConflict(t *testing.T) {
	for _, tc := range []struct {
		name  string
		names []string
		typ   VMType
		set   func(c *VMConfig)
		want  []string
	}{
		{"name", []string{"quit", "paused"}, KVM, func(*VMConfig) {},
			[]string{"duplicate VM name: quit", "duplicate VM name: paused"}},
		{"UUID", []string{"a"}, KVM, func(c *VMConfig) { c.UUID = "u-1" },
			[]string{"duplicate VM UUID: u-1"}},
		{"disk", []string{"a", "b"}, KVM, func(c *VMConfig) {
			c.Disks = DiskConfigs{{Path: "/d.qc2"}}
			c.Snapshot = false
		}, []string{"disk conflict with vm running: /d.qc2", "disk conflict with vm running: /d.qc2"}},
		{"no AVD", []string{"a"}, ANDROID, func(*VMConfig) {},
			[]string{"unable to create android VM without a configured android-avd"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns, _ := vmcTStates(t)
			vm := ns.VMs.m[2].(*vmcTVM)
			vm.UUID, vm.Disks, vm.Snapshot = "u-1", DiskConfigs{{Path: "/d.qc2"}}, true

			q := &QueuedVMs{Names: tc.names, VMType: tc.typ, VMConfig: NewVMConfig()}
			tc.set(&q.VMConfig)

			if got := vmcTStrings(ns.Launch("", q)); !slices.Equal(got, tc.want) {
				t.Errorf("errors %q, want %q", got, tc.want)
			}
			if ids := vmcTIDs(ns); !slices.Equal(ids, []int{1, 2, 3, 4, 5}) {
				t.Errorf("VMs after the launch = %v, want 1 to 5", ids)
			}
		})
	}
}

func TestVMsCapacity(t *testing.T) {
	for _, tc := range []struct {
		coschedule []int64
		want       int
	}{
		{nil, -1},
		{[]int64{-1}, -1},
		{[]int64{-1, -1}, -1},
		{[]int64{3, -1}, 3},
		{[]int64{5, 3}, 3},
		{[]int64{-1, 3, 0}, 0},
	} {
		vms := &VMs{m: map[int]VM{}}
		for i, v := range tc.coschedule {
			vm := testVM(KVM, VM_RUNNING).(*KvmVM)
			vm.Coschedule = v
			vms.m[i] = vm
		}

		// Limit visits the VMs in a random order
		for range 50 {
			if got := vms.Limit(); got != tc.want {
				t.Errorf("limit of %v = %v, want %v", tc.coschedule, got, tc.want)
				break
			}
		}
	}

	a, b := testVM(KVM, VM_RUNNING).(*KvmVM), testVM(CONTAINER, VM_QUIT).(*ContainerVM)
	a.VCPUs, a.Memory, a.Networks = 2, 100, NetConfigs{{}, {}}
	b.VCPUs, b.Memory, b.Networks = 1, 50, NetConfigs{{}}
	vms := &VMs{m: map[int]VM{1: a, 2: b}}
	if cpu, mem, net := vms.Commit(); cpu != 3 || mem != 150 || net != 3 {
		t.Errorf("commit = %v CPUs, %v MB, %v NICs, want 3, 150, 3", cpu, mem, net)
	}
}

// vmcTExitingVM is a VM whose process ends after the first statistics.
type vmcTExitingVM struct {
	*KvmVM
	calls int
}

func (v *vmcTExitingVM) ProcStats() (map[int]*ProcStats, error) {
	v.calls++
	if v.calls > 1 {
		return nil, errors.New("no process")
	}
	return map[int]*ProcStats{}, nil
}

// A VM with no process has no statistics, and the other VMs still have them.
func TestVMsProcStats(t *testing.T) {
	self, gone := testVM(KVM, VM_RUNNING).(*KvmVM), testVM(KVM, VM_RUNNING).(*KvmVM)
	self.ID, self.Name, self.Pid = 1, "self", os.Getpid()
	self.Networks = NetConfigs{{RxRate: 1, TxRate: 1}} // no tap, so its rates go to 0
	gone.ID, gone.Name, gone.Pid = 2, "gone", 1<<30    // above the largest PID of Linux
	exiting := &vmcTExitingVM{KvmVM: testVM(KVM, VM_RUNNING).(*KvmVM)}
	exiting.ID, exiting.Name = 3, "exiting"
	vms := &VMs{m: map[int]VM{1: self, 2: gone, 3: exiting}}

	got := vms.ProcStats(1)
	if len(got) != 1 || got[0].Name != "self" {
		t.Fatalf("got %+v, want one result, of the VM self", got)
	}
	if got[0].A[self.Pid] == nil || got[0].B[self.Pid] == nil {
		t.Errorf("got A %v and B %v, want the statistics of the process", got[0].A, got[0].B)
	}
	if exiting.calls != 2 {
		t.Errorf("%v reads of the VM exiting, want 2", exiting.calls)
	}
	if got[0].RxRate != 0 || got[0].TxRate != 0 {
		t.Errorf("rates %v and %v, want 0", got[0].RxRate, got[0].TxRate)
	}
}

// seamTSampledVM is a VM that calls sample when ProcStats reads its process.
type seamTSampledVM struct {
	*KvmVM
	sample func()
}

func (v *seamTSampledVM) ProcStats() (map[int]*ProcStats, error) {
	v.sample()
	return map[int]*ProcStats{}, nil
}

// Bug: vm top wrote the rates of a VM while the launch of a VM of a different
// type read its interfaces, which was a data race.
func TestVMsProcStatsDuringLaunch(t *testing.T) {
	k, c := testVM(KVM, VM_RUNNING).(*KvmVM), testVM(CONTAINER, VM_BUILDING).(*ContainerVM)
	k.ID, k.Name, k.UUID = 1, "k1", "u-k"
	k.Networks = NetConfigs{{MAC: "02:00:00:00:00:01"}}
	c.ID, c.Name, c.UUID = 2, "c1", "u-c"
	c.Networks = NetConfigs{{MAC: "02:00:00:00:00:02"}}

	vms := &VMs{m: map[int]VM{}}
	var wg sync.WaitGroup
	vms.m[1] = &seamTSampledVM{k, func() {
		// Launch does this for each VM that exists
		wg.Add(1)
		go func() {
			defer wg.Done()
			vms.mu.Lock()
			defer vms.mu.Unlock()
			if err := k.Conflicts(c); err != nil {
				t.Error(err)
			}
		}()
	}}

	if got := vms.ProcStats(0); len(got) != 1 {
		t.Errorf("%v results, want 1", len(got))
	}
	wg.Wait()
}

func TestQueuedVMsGetFiles(t *testing.T) {
	ns := vmcTNamespace(t)
	in := func(name string) string { return filepath.Join(*f_iomBase, name) }

	var calls []string
	var fail error
	old := getFile
	getFile = func(file, updatee string) (string, error) {
		calls = append(calls, updatee+" "+file)
		return "", fail
	}
	t.Cleanup(func() { getFile = old })

	q := &QueuedVMs{Names: []string{"a"}, VMType: KVM, VMConfig: NewVMConfig()}
	q.KernelPath, q.InitrdPath, q.CdromPath = in("kernel"), "/other/initrd", in("cdrom")
	q.MigratePath, q.Preinit = in("state"), in("preinit")
	// Bug: a launch also fetched the files of a folder such as "files2".
	q.Disks = DiskConfigs{{Path: in("disk")}, {Path: "/other/disk"}, {Path: *f_iomBase + "2/disk"}}

	if err := q.GetFiles("node"); err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, name := range []string{"cdrom", "disk", "kernel", "preinit", "state"} {
		want = append(want, "node "+in(name))
	}
	slices.Sort(calls)
	if !slices.Equal(calls, want) {
		t.Errorf("fetched %q, want %q", calls, want)
	}

	calls, fail = nil, errors.New("no such file")
	if got := vmcTStrings(ns.Launch("node", q)); !slices.Equal(got, []string{"no such file"}) {
		t.Errorf("launch errors %q, want the error of the first file", got)
	}
	if len(calls) != 1 {
		t.Errorf("fetched %q, want a stop at the first error", calls)
	}
	if len(ns.VMs.m) != 0 {
		t.Errorf("the launch made the VMs %v, want none", vmcTIDs(ns))
	}
}

func TestMeshageVMReply(t *testing.T) {
	ns, _ := vmcTStates(t)

	got := meshageVMReply(&meshage.Message{Source: "head", Body: meshageVMLaunch{
		QueuedVMs: &QueuedVMs{Names: []string{"quit", "error"}, VMType: KVM, VMConfig: NewVMConfig()},
		Namespace: ns.Name,
		TID:       42,
	}})

	want := meshageVMResponse{TID: 42, Errors: []string{"duplicate VM name: quit", "duplicate VM name: error"}}
	if d := cmp.Diff(want, got); d != "" {
		t.Errorf("reply (-want +got):\n%s", d)
	}
}
