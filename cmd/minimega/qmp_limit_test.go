// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/qmp"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// qmpTLimits sets the limits for the answers of QEMU until the test ends.
func qmpTLimits(t *testing.T, limit time.Duration) {
	t.Helper()

	short, long := qmp.ReplyLimit, qmp.LongReplyLimit
	qmp.ReplyLimit, qmp.LongReplyLimit = limit, limit
	t.Cleanup(func() { qmp.ReplyLimit, qmp.LongReplyLimit = short, long })
}

// qmpTCaps gives the answer of QEMU to cmd, the capabilities command of a
// handshake. It has the id of the command.
func qmpTCaps(cmd map[string]interface{}) interface{} {
	return map[string]interface{}{"return": map[string]interface{}{}, "id": cmd["id"]}
}

// qmpTHold gives a QMP handler that holds its answer to the first command whose
// QMP name or HMP line starts with name, until answer is called or the test ends.
func qmpTHold(t *testing.T, name string) (handler func(map[string]interface{}) interface{}, answer func()) {
	t.Helper()

	release, held := make(chan struct{}), false
	answer = func() { close(release) }

	return func(cmd map[string]interface{}) interface{} {
		line, reply := fmt.Sprint(cmd["execute"]), ret(map[string]interface{}{})
		if line == "human-monitor-command" {
			line, reply = cmd["arguments"].(map[string]interface{})["command-line"].(string), ret("")
		}
		if !held && strings.HasPrefix(line, name) {
			held = true
			select {
			case <-release:
			case <-t.Context().Done():
			}
		}
		return reply
	}, answer
}

// qmpTErr runs cmd and returns its error, "" for none.
func qmpTErr(t *testing.T, ns *Namespace, cmd string) (res string) {
	t.Helper()
	polltest.Within(t, cmd, func() { res = runCmd(t, ns, cmd)[0].Error })
	return res
}

// Bug: a QEMU that did not answer blocked each command of its namespace, and also vm kill and the end of the namespace.
func TestVMWithNoAnswerEnds(t *testing.T) {
	for _, end := range []string{"namespace kvmt vm kill vm0", "clear namespace kvmt"} {
		t.Run(end, func(t *testing.T) {
			vm := kvmTNew(t, "exec sleep 60", nil)
			kvmTServeQMP(t, vm.path("qmp"), func(cmd map[string]interface{}) interface{} {
				if cmd["execute"] == "stop" {
					return []interface{}{}
				}
				return ret(map[string]interface{}{})
			})
			ns := GetOrCreateNamespace("kvmt")
			ns.VMs.m[vm.ID] = vm
			if err := vm.Launch(); err != nil {
				t.Fatal(err)
			}
			pid := vm.GetPID()
			t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
			runCmdOK(t, ns, "vm start vm0")
			qmpTLimits(t, 50*time.Millisecond)

			polltest.Within(t, "the commands", func() {
				for _, want := range []string{"QEMU did not answer stop within 50ms", "QEMU is busy: it still has to answer stop"} {
					want = fmt.Sprintf("unstoppable: %v: %v", vm.ID, want)
					if got := runCmd(t, ns, "vm stop vm0")[0].Error; got != want {
						t.Errorf("vm stop: error %q, want %q", got, want)
					}
					if got := vm.Tag("error"); got != want {
						t.Errorf("error tag %q, want %q", got, want)
					}
				}
				if got := runCmd(t, ns, "vm info summary")[0].Tabular; len(got) != 1 || !strings.Contains(strings.Join(got[0], " "), "RUNNING") {
					t.Errorf("vm info: %q, want one VM in RUNNING", got)
				}
				if got := runCmd(t, nil, end)[0].Error; got != "" {
					t.Errorf("%v: %v", end, got)
				}
			})
			if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
				t.Errorf("signal to QEMU: %v, want no process", err)
			}
			if got := vm.GetState(); got != VM_QUIT {
				t.Errorf("state %v, want %v", got, VM_QUIT)
			}
		})
	}
}

// A second try of a start or a stop corrects the state after a late answer.
func TestVMStateAfterLateAnswer(t *testing.T) {
	for _, tc := range []struct {
		hold, cmd   string
		before, now VMState
	}{
		{"cont", "vm start vm0", VM_PAUSED, VM_RUNNING},
		{"stop", "vm stop vm0", VM_RUNNING, VM_PAUSED},
	} {
		t.Run(tc.hold, func(t *testing.T) {
			ns := nsTNew(t, "late")
			handler, answer := qmpTHold(t, tc.hold)
			vm, rec := nsTKVM(t, ns, 1, "vm0", tc.before, handler)
			qmpTLimits(t, 50*time.Millisecond)

			if got := qmpTErr(t, ns, tc.cmd); !strings.Contains(got, "QEMU did not answer "+tc.hold) || vm.GetState() != tc.before {
				t.Errorf("%v: error %q and state %v, want no answer and %v", tc.cmd, got, vm.GetState(), tc.before)
			}
			answer()
			qmp.LongReplyLimit = time.Minute
			polltest.Until(t, tc.cmd+" to succeed", func() bool { return runCmd(t, ns, tc.cmd)[0].Error == "" })
			if n := len(rec.executed(tc.hold)); vm.GetState() != tc.now || n != 2 {
				t.Errorf("state %v after %v commands, want %v after 2", vm.GetState(), n, tc.now)
			}
		})
	}
}

// Bug: after a drive_add with a late answer, each later hotplug used the same ID, which QEMU refuses.
func TestHotplugWithNoAnswer(t *testing.T) {
	for _, hold := range []string{"drive_add", "device_add"} {
		t.Run(hold, func(t *testing.T) {
			ns := nsTNew(t, "hotplug")
			handler, answer := qmpTHold(t, hold)
			vm, rec := nsTKVM(t, ns, 1, "vm0", VM_RUNNING, handler)
			disk := filepath.Join(t.TempDir(), "disk")
			if err := os.WriteFile(disk, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			qmpTLimits(t, 50*time.Millisecond)

			if got, want := qmpTErr(t, ns, "vm hotplug add vm0 "+disk), hold+": QEMU did not answer human-monitor-command within 50ms"; got != want {
				t.Errorf("vm hotplug add: error %q, want %q", got, want)
			}
			// a disk that QEMU did not get has no entry
			if got := qmpTErr(t, ns, "vm hotplug add vm0 "+disk); !strings.Contains(got, "QEMU is busy") {
				t.Errorf("second vm hotplug add: error %q, want busy", got)
			}
			if diff := cmp.Diff(map[int]vmHotplug{0: {disk, "1.1"}}, vm.HotplugInfo(), cmp.AllowUnexported(vmHotplug{})); diff != "" {
				t.Errorf("hotplug disks (-want +got):\n%s", diff)
			}

			answer()
			qmp.ReplyLimit = time.Minute
			polltest.Until(t, "vm hotplug add to succeed", func() bool { return runCmd(t, ns, "vm hotplug add vm0 "+disk)[0].Error == "" })
			if got := strings.Join(hmpLines(rec), "\n"); !strings.Contains(got, "drive_add 0 id=hotplug1,") {
				t.Errorf("HMP commands %q, want a second disk hotplug1", got)
			}
			runCmdOK(t, ns, "vm hotplug remove vm0 all")
			if got := strings.Join(hmpLines(rec), "\n"); !strings.Contains(got, "drive_del hotplug0") {
				t.Errorf("HMP commands %q, want the removal of hotplug0", got)
			}
		})
	}
}

// Bug: after a change with a late answer, vm cdrom eject refused the disc that QEMU had.
func TestCdromWithNoAnswer(t *testing.T) {
	ns := nsTNew(t, "cdrom")
	handler, answer := qmpTHold(t, "blockdev-change-medium")
	_, rec := nsTKVM(t, ns, 1, "vm0", VM_RUNNING, handler)
	iso := filepath.Join(t.TempDir(), "iso")
	if err := os.WriteFile(iso, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	qmpTLimits(t, 50*time.Millisecond)

	if got := qmpTErr(t, ns, "vm cdrom change vm0 "+iso); got != "QEMU did not answer blockdev-change-medium within 50ms" {
		t.Errorf("vm cdrom change: error %q", got)
	}
	answer()
	qmp.ReplyLimit = time.Minute
	polltest.Until(t, "vm cdrom eject to succeed", func() bool { return runCmd(t, ns, "vm cdrom eject vm0")[0].Error == "" })
	if n := len(rec.executed("eject")); n != 1 {
		t.Errorf("%v eject commands, want 1", n)
	}
}

// Bug: a vm save that was not sent, because QEMU was busy, gave a running VM the state PAUSED.
func TestSaveWithNoAnswer(t *testing.T) {
	for _, tc := range []struct {
		hold, cmd string
		state     VMState // after both commands
		migrates  int
	}{
		{"screendump", "vm screenshot vm0", VM_RUNNING, 0},
		// QEMU has the command, and can still run it
		{"migrate", "vm save vm0", VM_PAUSED, 1},
	} {
		t.Run(tc.hold, func(t *testing.T) {
			ns := nsTNew(t, "save")
			handler, answer := qmpTHold(t, tc.hold)
			vm, rec := nsTKVM(t, ns, 1, "vm0", VM_RUNNING, handler)
			qmpTLimits(t, 50*time.Millisecond)

			if got, want := qmpTErr(t, ns, tc.cmd), "QEMU did not answer "+tc.hold+" within 50ms"; got != want {
				t.Errorf("%v: error %q, want %q", tc.cmd, got, want)
			}
			if got, want := qmpTErr(t, ns, "vm save vm0"), "QEMU is busy: it still has to answer "+tc.hold; got != want {
				t.Errorf("vm save: error %q, want %q", got, want)
			}
			if n := len(rec.executed("migrate")); vm.GetState() != tc.state || n != tc.migrates {
				t.Errorf("state %v after %v migrate commands, want %v after %v", vm.GetState(), n, tc.state, tc.migrates)
			}

			answer()
			qmp.LongReplyLimit = time.Minute
			polltest.Until(t, "vm save to succeed", func() bool { return runCmd(t, ns, "vm save vm0")[0].Error == "" })
			if got := vm.GetState(); got != VM_PAUSED {
				t.Errorf("state %v after vm save, want %v", got, VM_PAUSED)
			}
		})
	}
}

// Bug: after a device_add with a late answer, the guest had a NIC with no tap and no record.
func TestAddNICWithNoAnswer(t *testing.T) {
	for _, hold := range []string{"netdev_add", "device_add"} {
		for _, vmType := range []VMType{KVM, ANDROID} {
			t.Run(fmt.Sprintf("%v %v", vmType, hold), func(t *testing.T) {
				testenv.NetNS(t)
				nsTRegistry(t)
				recTBridge(t)
				handler, answer := qmpTHold(t, hold)
				kvm, _ := newTestKVM(t, handler)
				var vm interface {
					AddNIC(NetConfig) error
					Flush() error
				} = kvm
				if vmType == ANDROID {
					vm = &AndroidVM{BaseVM: kvm.BaseVM, q: kvm.q}
				}
				qmpTLimits(t, 50*time.Millisecond)

				// the network namespace is only for this goroutine, so polltest.Within cannot run this
				nic := NetConfig{Bridge: "lo", VLAN: 5, Driver: DefaultKVMDriver}
				if err := vm.AddNIC(nic); !errors.Is(err, qmp.ErrTimeout) {
					t.Errorf("AddNIC() = %v, want %v", err, qmp.ErrTimeout)
				}
				reapTaps()

				var nics []string
				for _, nic := range kvm.Networks {
					nics = append(nics, nic.Tap)
				}
				if len(nics) != 1 {
					t.Errorf("NICs %q, want 1", nics)
				}
				if taps := recTTaps(t); !slices.Equal(taps, nics) {
					t.Errorf("tap devices %q, want %q", taps, nics)
				}
				if file, _ := os.ReadFile(kvm.path("taps")); string(file) != strings.Join(nics, "\n") {
					t.Errorf("taps file %q, want %q", file, nics)
				}

				answer()
				qmp.ReplyLimit = time.Minute
				polltest.Until(t, "a second AddNIC to succeed", func() bool { return vm.AddNIC(nic) == nil })
				if n := len(kvm.Networks); n != 2 {
					t.Errorf("%v NICs after a second AddNIC, want 2", n)
				}
				if err := vm.Flush(); err != nil {
					t.Error(err)
				}
				reapTaps()
				if taps := recTTaps(t); len(taps) != 0 {
					t.Errorf("tap devices after the flush %q, want none", taps)
				}
			})
		}
	}
}
