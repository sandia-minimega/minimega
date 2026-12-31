package main

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func testVM(vmType VMType, state VMState) VM {
	base := &BaseVM{
		Type:  vmType,
		State: state,
	}

	switch vmType {
	case KVM:
		return &KvmVM{BaseVM: base}
	case CONTAINER:
		return &ContainerVM{BaseVM: base}
	case ANDROID:
		return &AndroidVM{BaseVM: base}
	default:
		panic("unknown VM type")
	}
}

func TestVMsCountTypeStateEmpty(t *testing.T) {
	vms := &VMs{
		m: map[int]VM{},
	}

	if got := vms.CountTypeState(ANDROID, VM_KILLABLE); got != 0 {
		t.Fatalf("expected 0 Android VMs, got %d", got)
	}
}

func TestVMsCountTypeState(t *testing.T) {
	vms := &VMs{
		m: map[int]VM{
			1: testVM(ANDROID, VM_BUILDING),
			2: testVM(ANDROID, VM_RUNNING),
			3: testVM(ANDROID, VM_PAUSED),
			4: testVM(ANDROID, VM_QUIT),
			5: testVM(ANDROID, VM_ERROR),

			6: testVM(KVM, VM_RUNNING),
			7: testVM(CONTAINER, VM_RUNNING),
		},
		pending: map[int]VM{
			8: testVM(ANDROID, VM_BUILDING),
		},
	}

	tests := []struct {
		name   string
		vmType VMType
		mask   VMState
		want   int
	}{
		{
			name:   "active android vms",
			vmType: ANDROID,
			mask:   VM_KILLABLE,
			want:   4,
		},
		{
			name:   "quit or error android vms",
			vmType: ANDROID,
			mask:   VM_QUIT | VM_ERROR,
			want:   2,
		},
		{
			name:   "all android vms",
			vmType: ANDROID,
			mask:   VM_ANY_STATE,
			want:   6,
		},
		{
			name:   "running kvm vms",
			vmType: KVM,
			mask:   VM_RUNNING,
			want:   1,
		},
		{
			name:   "running container vms",
			vmType: CONTAINER,
			mask:   VM_RUNNING,
			want:   1,
		},
		{
			name:   "zero mask matches nothing",
			vmType: ANDROID,
			mask:   0,
			want:   0,
		},
		{
			name:   "android running excludes paused",
			vmType: ANDROID,
			mask:   VM_RUNNING,
			want:   1,
		},
		{
			name:   "kvm does not count android",
			vmType: KVM,
			mask:   VM_KILLABLE,
			want:   1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := vms.CountTypeState(tt.vmType, tt.mask)
			if got != tt.want {
				t.Fatalf("expected %d, got %d", tt.want, got)
			}
		})
	}
}

// Flush and FlushAll remove the VMs in the QUIT and ERROR states and keep
// the others. They flush the VMs in parallel, and they change the map only
// after the flushes, so the race detector finds no map access in parallel.
func TestVMsFlush(t *testing.T) {
	for _, all := range []bool{false, true} {
		name := "Flush"
		if all {
			name = "FlushAll"
		}

		t.Run(name, func(t *testing.T) {
			originalBase := *f_base
			*f_base = t.TempDir()
			t.Cleanup(func() { *f_base = originalBase })

			states := []VMState{VM_QUIT, VM_ERROR, VM_RUNNING, VM_PAUSED}
			vms := &VMs{m: map[int]VM{}}
			want := map[int]bool{}
			for i := 0; i < 16; i++ {
				state := states[i%len(states)]
				vms.m[i] = testFlushableKVM(t, i, fmt.Sprintf("vm-%d", i), "test", state)
				if state&(VM_QUIT|VM_ERROR) == 0 {
					want[i] = true
				}
			}

			var err error
			if all {
				err = vms.FlushAll(nil)
			} else {
				err = vms.Flush(Wildcard, nil)
			}
			if err != nil {
				t.Fatalf("flush: %v", err)
			}

			got := map[int]bool{}
			for id := range vms.m {
				got[id] = true
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("VMs after the flush = %v, want %v", got, want)
			}
		})
	}
}

// flushableVMs builds n QUIT android VMs whose instance dirs and namespace
// aliases exist under a temp *f_base, as a real launch would leave them.
func flushableVMs(t *testing.T, n int) *VMs {
	t.Helper()

	old := *f_base
	*f_base = t.TempDir()
	t.Cleanup(func() { *f_base = old })

	vms := &VMs{m: map[int]VM{}}
	for i := 0; i < n; i++ {
		vm := testVM(ANDROID, VM_QUIT).(*AndroidVM)
		vm.ID = i
		vm.Namespace = "ns"
		vm.UUID = fmt.Sprintf("uuid-%d", i)
		vm.instancePath = filepath.Join(*f_base, strconv.Itoa(i))

		aliasDir := filepath.Join(*f_base, "namespaces", "ns")
		if err := os.MkdirAll(aliasDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(vm.instancePath, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(vm.instancePath, filepath.Join(aliasDir, vm.UUID)); err != nil {
			t.Fatal(err)
		}
		vms.m[i] = vm
	}
	return vms
}

func TestQueuedVMsFirecrackerSnapshotFiles(t *testing.T) {
	q := QueuedVMs{VMConfig: NewVMConfig()}
	q.FirecrackerSnapshotPath = "/snaps/web"
	// a restore does not apply the injects
	q.Injects = FCInjects{{Partition: 1, Src: "/snaps/motd", Dst: "/etc/motd"}}

	for _, tt := range []struct {
		vmType  VMType
		scratch string
		want    []string
	}{
		{KVM, "1G", nil},
		{CONTAINER, "1G", nil},
		{FIRECRACKER, "", []string{"/snaps/web.json", "/snaps/web.state", "/snaps/web.mem"}},
		{FIRECRACKER, "1G", []string{"/snaps/web.json", "/snaps/web.state", "/snaps/web.mem", "/snaps/web" + fcSaveSuffix(0, true)}},
	} {
		q.VMType, q.FirecrackerScratch = tt.vmType, tt.scratch

		var got []string
		for _, f := range q.files() {
			if strings.HasPrefix(f, "/snaps/") {
				got = append(got, f)
			}
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("type %v, scratch %q: snapshot files = %q, want %q", tt.vmType, tt.scratch, got, tt.want)
		}
	}
}

// TestGetFilesFirecrackerInjects checks that a host fetches the source files of
// "vm config firecracker-inject" that it can get from the mesh.
func TestGetFilesFirecrackerInjects(t *testing.T) {
	oldFiles, oldGet := *f_iomBase, getFile
	t.Cleanup(func() { *f_iomBase, getFile = oldFiles, oldGet })
	*f_iomBase = t.TempDir()

	if err := os.Mkdir(filepath.Join(*f_iomBase, "dir"), 0755); err != nil {
		t.Fatal(err)
	}

	var got []string
	getFile = func(file, _ string) (string, error) {
		got = append(got, file)
		return file, nil
	}

	q := QueuedVMs{VMConfig: NewVMConfig()}
	q.Injects = FCInjects{
		{Partition: 1, Src: "miniccc", Dst: "/usr/local/bin/miniccc"},
		{Partition: 1, Src: filepath.Join(*f_iomBase, "abs"), Dst: "/abs"},
		{Partition: 1, Src: "/etc/hosts", Dst: "/etc/hosts"},
		{Partition: 1, Src: "dir", Dst: "/dir"},
		{Partition: 1, Dst: "/etc/motd", Delete: true},
	}

	for _, vmType := range []VMType{KVM, FIRECRACKER} {
		q.VMType = vmType
		got = nil

		if err := q.GetFiles(""); err != nil {
			t.Fatal(err)
		}

		var want []string
		if vmType == FIRECRACKER {
			want = []string{filepath.Join(*f_iomBase, "miniccc"), filepath.Join(*f_iomBase, "abs")}
		}
		if !slices.Equal(got, want) {
			t.Errorf("type %v: fetched %q, want %q", vmType, got, want)
		}
	}
}
