// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"encoding/gob"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/qmp"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// cfTSnapshots gives vm the folder of its ID, and disks with a snapshot there.
func cfTSnapshots(t *testing.T, vm *KvmVM, disks ...DiskConfig) {
	t.Helper()

	vm.instancePath = filepath.Join(*f_base, strconv.Itoa(vm.ID))
	if err := os.MkdirAll(vm.instancePath, 0o700); err != nil {
		t.Fatal(err)
	}
	vm.Snapshot, vm.Disks = true, slices.Clone(disks)
	for i := range vm.Disks {
		vm.Disks[i].SnapshotPath = vm.diskSnapshotPath(i)
	}
}

// Bug: "vm save" of a VM with "snapshot false" copied no disk and said nothing, and
// the folder of the VM 10 counted as the folder of the VM 1.
func TestSaveDisks(t *testing.T) {
	// {base} is the base folder
	for _, tc := range []struct {
		name     string
		snapshot bool
		disks    DiskConfigs
		devices  []string // files, from query-block
		err      string
		warning  string   // {hdd} is the name of the first copy
		copies   []string // devices
	}{
		{"snapshot false", false, DiskConfigs{{Path: "/x/a.qcow2"}}, []string{"/x/a.qcow2"},
			"", "disk /x/a.qcow2 of VM vm1 is not a snapshot, so vm save does not copy it: copy it to {hdd} while the VM is paused", nil},
		{"snapshot false after a launch with a snapshot", false, DiskConfigs{{Path: "/x/a.qcow2", SnapshotPath: "{base}/1/disk-0.qcow2"}},
			[]string{"/x/a.qcow2"}, "", "disk /x/a.qcow2 of VM vm1 is not a snapshot, so vm save does not copy it: copy it to {hdd} while the VM is paused", nil},
		{"no snapshot file", true, DiskConfigs{{Path: "/x/a.qcow2"}}, []string{"/x/a.qcow2"},
			"", "disk /x/a.qcow2 of VM vm1 is not a snapshot, so vm save does not copy it: copy it to {hdd} while the VM is paused", nil},
		{"folder of VM 10", false, DiskConfigs{{Path: "{base}/10/a.qcow2"}}, []string{"{base}/10/a.qcow2"},
			"", "disk {base}/10/a.qcow2 of VM vm1 is not a snapshot, so vm save does not copy it: copy it to {hdd} while the VM is paused", nil},
		{"path that leaves the folder", false, DiskConfigs{{Path: "{base}/1/../2/a.qcow2"}}, []string{"{base}/1/../2/a.qcow2"},
			"", "disk {base}/1/../2/a.qcow2 of VM vm1 is not a snapshot, so vm save does not copy it: copy it to {hdd} while the VM is paused", nil},
		{"one disk outside", true, DiskConfigs{{Path: "/x/a.qcow2", SnapshotPath: "{base}/1/disk-0.qcow2"}, {Path: "/x/b.qcow2"}},
			[]string{"{base}/1/disk-0.qcow2", "/x/b.qcow2"}, "", "disk /x/b.qcow2 of VM vm1 is not a snapshot, so vm save does not copy it: copy it to {hdd}.1 while the VM is paused", []string{"drive0"}},
		{"no device", true, DiskConfigs{{Path: "/x/a.qcow2", SnapshotPath: "{base}/1/disk-0.qcow2"}, {Path: "/x/b.qcow2", SnapshotPath: "{base}/1/disk-1.qcow2"}},
			[]string{"{base}/1/disk-0.qcow2", ""}, "disk {base}/1/disk-1.qcow2 of VM vm1 is not a device of QEMU, so vm save cannot copy it", "", nil},
		// the first and the last device are a CD-ROM and a hotplugged drive
		{"snapshots", true, DiskConfigs{{Path: "/x/a.qcow2", SnapshotPath: "{base}/1/disk-0.qcow2"}, {Path: "/x/b.qcow2", SnapshotPath: "{base}/1/disk-1.qcow2"}},
			[]string{"/x/cd.iso", "{base}/1/disk-0.qcow2", "{base}//1/disk-1.qcow2", "{base}/1/hot.qcow2"}, "", "", []string{"drive1", "drive2"}},
		{"first disk outside", true, DiskConfigs{{Path: "/x/a.qcow2"}, {Path: "/x/b.qcow2", SnapshotPath: "{base}/1/disk-1.qcow2"}},
			[]string{"/x/a.qcow2", "{base}/1/disk-1.qcow2"}, "", "disk /x/a.qcow2 of VM vm1 is not a snapshot, so vm save does not copy it: copy it to {hdd} while the VM is paused", []string{"drive1"}},
		{"disk in the folder", false, DiskConfigs{{Path: "{base}//1/a.qcow2"}}, []string{"{base}/1/a.qcow2"}, "", "", []string{"drive0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := nsTNew(t, "disks")
			hdd := filepath.Join(*f_iomBase, "saved", "vm1.hdd")
			path := strings.NewReplacer("{base}", *f_base, "{hdd}", hdd).Replace

			vm, rec := nsTKVM(t, ns, 1, "vm1", VM_RUNNING, func(cmd map[string]interface{}) interface{} {
				switch cmd["execute"] {
				case "query-block":
					var devs []interface{}
					for i, file := range tc.devices {
						dev := map[string]interface{}{"device": "drive" + strconv.Itoa(i)}
						if file != "" {
							dev["inserted"] = map[string]interface{}{"file": path(file)}
						}
						devs = append(devs, dev)
					}
					return ret(devs)
				case "query-block-jobs":
					return ret([]interface{}{})
				}
				return ret(map[string]interface{}{})
			})
			cfTSnapshots(t, vm, tc.disks...)
			vm.Snapshot = tc.snapshot
			for i, d := range tc.disks {
				vm.Disks[i].Path, vm.Disks[i].SnapshotPath = path(d.Path), path(d.SnapshotPath)
			}

			resp := runCmd(t, ns, "vm save vm1")[0]
			if resp.Error != path(tc.err) || resp.Response != path(tc.warning) {
				t.Errorf("error %q and response %q, want %q and %q", resp.Error, resp.Response, path(tc.err), path(tc.warning))
			}

			var copies []string
			for i, c := range rec.executed("drive-backup") {
				args := c["arguments"].(map[string]interface{})
				copies = append(copies, args["device"].(string))
				want := hdd
				if i > 0 || tc.name == "first disk outside" {
					want += ".1"
				}
				if args["target"] != want {
					t.Errorf("copy %d goes to %v, want %v", i, args["target"], want)
				}
			}
			if d := cmp.Diff(tc.copies, copies); d != "" {
				t.Errorf("copied devices (-want +got):\n%s", d)
			}
			if saved := len(rec.executed("migrate")) == 1; saved != (tc.err == "") {
				t.Errorf("saved the state: %v, want %v", saved, tc.err == "")
			}
		})
	}
}

// net2TCopy adds VM vm1, whose QEMU copies a disk until end is called. save
// starts "vm save vm1" and returns a channel with its error.
func net2TCopy(t *testing.T) (ns *Namespace, vm *KvmVM, rec *qmpRecorder, save func() <-chan string, end func()) {
	t.Helper()
	return net2TCopyBusy(t, nil)
}

// net2TCopyBusy is net2TCopy with a QEMU that answers a screendump when answer closes.
func net2TCopyBusy(t *testing.T, answer <-chan struct{}) (ns *Namespace, vm *KvmVM, rec *qmpRecorder, save func() <-chan string, end func()) {
	t.Helper()

	old := saveJobPoll
	t.Cleanup(func() { saveJobPoll = old })
	saveJobPoll = 10 * time.Millisecond

	ns = nsTNew(t, "disks")
	var done atomic.Bool
	end = func() { done.Store(true) }
	block := nsTBlockHandler(1)
	vm, rec = nsTKVM(t, ns, 1, "vm1", VM_RUNNING, func(cmd map[string]interface{}) interface{} {
		switch name := cmd["execute"]; {
		case name == "query-block-jobs" && !done.Load():
			return ret([]interface{}{map[string]interface{}{"device": "drive0"}})
		case name == "query-migrate":
			return ret(map[string]interface{}{"status": "completed"})
		case name == "migrate":
			// a second save must not start its copy before the migration
			if vm.saveLock.TryLock() {
				vm.saveLock.Unlock()
				t.Error("the migration starts, but no save has the lock")
			}
		case name == "human-monitor-command":
			return ret("")
		case name == "screendump":
			select {
			case <-answer:
			case <-t.Context().Done():
			}
		}
		return block(cmd)
	})
	cfTSnapshots(t, vm, DiskConfig{Path: "/one.qc2"})

	var saves sync.WaitGroup
	t.Cleanup(func() {
		end()
		saves.Wait()
	})
	save = func() <-chan string {
		res := make(chan string, 1)
		saves.Add(1)
		go func() {
			defer saves.Done()
			res <- runCmd(t, ns, "vm save vm1")[0].Error
		}()
		return res
	}

	return ns, vm, rec, save, end
}

// net2TStatus checks the rows of "vm save" and "ns save" with no arguments.
func net2TStatus(t *testing.T, ns *Namespace, vmRow, nsRow []string) {
	t.Helper()

	for cmd, want := range map[string][]string{"vm save": vmRow, "ns save": nsRow} {
		polltest.Within(t, cmd, func() {
			if diff := cmp.Diff([][]string{want}, runCmd(t, ns, cmd)[0].Tabular); diff != "" {
				t.Errorf("%v (-want +got):\n%s", cmd, diff)
			}
		})
	}
}

// Bug: "vm save" held the lock of the VM for the whole copy of the disk, so each
// "vm info" of the namespace waited for it. Two saves of one VM still do not mix.
func TestSaveFreesVM(t *testing.T) {
	ns, _, rec, save, end := net2TCopy(t)
	looks := func() int { return len(rec.executed("query-block-jobs")) }

	first := save()
	polltest.Until(t, "the copy runs", func() bool { return looks() > 0 })
	second := save()

	polltest.Within(t, "vm info during the copy", func() {
		if got := runCmdOK(t, ns, "vm info")[0].Tabular; len(got) != 1 {
			t.Errorf("vm info: %v, want one row", got)
		}
	})
	// Bug: QEMU still had the status of the save before it
	net2TStatus(t, ns, []string{"1", "vm1", "copying disk", "0.00"}, []string{"0", "1"})
	if n := len(rec.executed("query-migrate")); n != 0 {
		t.Errorf("%d queries of the migration during the copy, want none", n)
	}
	n := looks()
	polltest.Until(t, "more looks at the copy", func() bool { return looks() > n+5 })
	if n := len(rec.executed("drive-backup")); n != 1 {
		t.Errorf("%d copies at the same time, want 1", n)
	}

	end()
	polltest.Within(t, "the end of both saves", func() {
		for _, res := range []<-chan string{first, second} {
			if got := <-res; got != "" {
				t.Errorf("vm save: %v", got)
			}
		}
	})
	var got []string
	rec.mu.Lock()
	for _, cmd := range rec.cmds {
		if name := cmd["execute"].(string); name == "drive-backup" || name == "migrate" {
			got = append(got, name)
		}
	}
	rec.mu.Unlock()
	if diff := cmp.Diff([]string{"drive-backup", "migrate", "drive-backup", "migrate"}, got); diff != "" {
		t.Errorf("order of the commands (-want +got):\n%s", diff)
	}
	net2TStatus(t, ns, []string{"1", "vm1", "completed", "100.00"}, []string{"1", "1"})
}

// Bug: a change of the VM during the copy of its disk succeeded, and the saved disk
// and the saved state then did not fit together.
func TestSaveRefusesChanges(t *testing.T) {
	ns, vm, rec, save, end := net2TCopy(t)
	nsTTool(t, "kvm", `echo 'name "e1000", bus PCI'`)
	disk := cliTWrite(t, t.TempDir(), "disk", "")
	vm.hotplug[0] = vmHotplug{disk, "1.1"}

	res := save()
	polltest.Until(t, "the copy runs", func() bool { return len(rec.executed("query-block-jobs")) > 0 })

	const saving = "VM vm1 is being saved, try again after the save ends"
	for _, tc := range []struct{ cmd, want string }{
		{"vm stop vm1", ""},
		{"vm start vm1", saving},
		{"vm start all", saving},
		{"vm net add vm1 100", saving},
		{"vm hotplug add vm1 " + disk, saving},
		{"vm hotplug remove vm1 0", saving},
		{"vm hotplug remove vm1 all", saving},
		{"vm hotplug remove vm1 7", "no such hotplug device"},
		{"vm hotplug remove all 7", ""},
	} {
		if got := qmpTErr(t, ns, tc.cmd); got != tc.want {
			t.Errorf("%v during the copy: error %q, want %q", tc.cmd, got, tc.want)
		}
	}
	if n := len(rec.executed("cont")) + len(rec.executed("human-monitor-command")); n != 0 {
		t.Errorf("QEMU got %d changes during the copy, want none", n)
	}

	end()
	polltest.Within(t, "the end of the save", func() {
		if got := <-res; got != "" {
			t.Errorf("vm save: %v", got)
		}
	})
	for _, cmd := range []string{"vm hotplug remove vm1 0", "vm hotplug add vm1 " + disk, "vm start vm1"} {
		if got := qmpTErr(t, ns, cmd); got != "" {
			t.Errorf("%v after the save: %v", cmd, got)
		}
	}
}

// Bug: "vm save" failed when a command that came during the copy got no answer in time.
func TestSaveWhenBusy(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit time.Duration
		then  func(vm *KvmVM, answer, end func())
		want  string
	}{
		{"answer", time.Minute, func(_ *KvmVM, answer, end func()) { end(); answer() }, ""},
		{"no answer", 500 * time.Millisecond, nil, "QEMU is busy: it still has to answer screendump"},
		{"end", time.Minute, func(vm *KvmVM, _, _ func()) {
			vm.lock.Lock()
			defer vm.lock.Unlock()
			vm.State = VM_QUIT
		}, "vm vm1 exited before its disk copy finished"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer := make(chan struct{})
			ns, vm, rec, save, end := net2TCopyBusy(t, answer)
			qmpTLimits(t, 50*time.Millisecond)
			qmp.LongReplyLimit = tc.limit

			res := save()
			polltest.Until(t, "the copy runs", func() bool { return len(rec.executed("query-block-jobs")) > 0 })
			if got, want := qmpTErr(t, ns, "vm screenshot vm1"), "QEMU did not answer screendump within 50ms"; got != want {
				t.Fatalf("vm screenshot: error %q, want %q", got, want)
			}

			if tc.then != nil {
				select {
				case got := <-res:
					t.Fatalf("vm save ended while QEMU was busy: %q", got)
				case <-time.After(10 * saveJobPoll):
				}
				tc.then(vm, func() { close(answer) }, end)
			}
			polltest.Within(t, "the end of the save", func() {
				if got := <-res; got != tc.want {
					t.Errorf("vm save: error %q, want %q", got, tc.want)
				}
			})
		})
	}
}

// A copy ends with its QEMU, also when a new QEMU of the VM has no copy.
func TestSaveQEMUEnds(t *testing.T) {
	for name, change := range map[string]func(vm *KvmVM){
		"end":      func(vm *KvmVM) { vm.State = VM_QUIT },
		"error":    func(vm *KvmVM) { vm.State = VM_ERROR },
		"relaunch": func(vm *KvmVM) { vm.kill = make(chan bool) },
	} {
		t.Run(name, func(t *testing.T) {
			_, vm, rec, save, end := net2TCopy(t)
			res := save()
			polltest.Until(t, "the copy runs", func() bool { return len(rec.executed("query-block-jobs")) > 0 })
			polltest.Within(t, "the change of the VM during the copy", func() {
				vm.lock.Lock()
				defer vm.lock.Unlock()
				change(vm)
				end()
			})

			polltest.Within(t, "the end of the save", func() {
				if got, want := <-res, "vm vm1 exited before its disk copy finished"; got != want {
					t.Errorf("error %q, want %q", got, want)
				}
			})
			if n := len(rec.executed("migrate")); n != 0 {
				t.Errorf("%d migrations, want none", n)
			}
		})
	}
}

// Bug: "vm save" succeeded after a block device reply that it could not read.
func TestSaveBadBlockReply(t *testing.T) {
	ns := nsTNew(t, "disks")
	vm, rec := nsTKVM(t, ns, 1, "vm1", VM_RUNNING, func(map[string]interface{}) interface{} { return ret([]interface{}{"drive0"}) })
	cfTSnapshots(t, vm, DiskConfig{Path: "/x/a.qcow2"})

	if got, want := runCmdErr(t, ns, "vm save vm1"), "json: cannot unmarshal string"; !strings.Contains(got, want) {
		t.Errorf("error %q, want %q", got, want)
	}
	if n := len(rec.executed("drive-backup")) + len(rec.executed("migrate")); n != 0 {
		t.Errorf("%v commands that save, want none", n)
	}
}

// cfTVLANs makes the VLANs lan1 (101) and lan2 (102) of ns, and lan (103) of the
// namespace other.
func cfTVLANs(t *testing.T, ns *Namespace) {
	t.Helper()

	for alias, vlan := range map[string]int{ns.Name + "//lan1": 101, ns.Name + "//lan2": 102, "other//lan": 103} {
		if err := vlans.Default.AddAlias("", alias, vlan); err != nil {
			t.Fatal(err)
		}
	}
}

// cfTMACs returns the MAC of each network.
func cfTMACs(nets NetConfigs) []string {
	var res []string
	for _, nic := range nets {
		res = append(res, nic.MAC)
	}
	return res
}

// Bug: "vm config clone" used the text of the networks from the launch of the VM,
// so it had the VLAN and the bridge from before "vm net connect".
func TestCloneCurrentNetworks(t *testing.T) {
	const mac = "00:00:00:00:00:0a"
	ns := nsTNew(t, "clone")
	newVMIDs(t)
	cfTVLANs(t, ns)

	qemu := filepath.Join(t.TempDir(), "qemu")
	script := `#!/bin/sh
printf 'Network devices:\nname "e1000", bus PCI\nname "virtio-net-pci", bus PCI\n'
`
	if err := os.WriteFile(qemu, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	runCmdOK(t, ns, "vm config qemu "+qemu)
	runCmdOK(t, ns, "vm config filesystem /fs")
	runCmdOK(t, ns, "vm config networks lan1,"+mac+" lan1 br0,lan1,virtio-net-pci,qinq other//lan,"+mac+",virtio-net-pci")

	vm, err := NewContainer("ct0", ns.Name, ns.activeVMConfig())
	if err != nil {
		t.Fatal(err)
	}
	vm.State = VM_QUIT // a container that does not run changes only its record
	vm.lock.Unlock()
	if err := os.MkdirAll(vm.instancePath, 0o755); err != nil {
		t.Fatal(err)
	}
	ns.VMs.m[vm.ID] = vm

	clone := func(want NetConfigs) {
		t.Helper()
		runCmdOK(t, ns, "clear vm config networks")
		runCmdOK(t, ns, "vm config clone ct0")
		if d := cmp.Diff(want, ns.vmConfig.Networks); d != "" {
			t.Errorf("networks of the clone (-want +got):\n%s", d)
		}
	}

	want := NetConfigs{
		{Alias: "lan1", VLAN: 101, Bridge: DefaultBridge, MAC: mac, Driver: DefaultKVMDriver},
		{Alias: "lan1", VLAN: 101, Bridge: DefaultBridge, Driver: DefaultKVMDriver},
		{Alias: "lan1", VLAN: 101, Bridge: "br0", Driver: "virtio-net-pci", QinQ: true},
		{Alias: "other//lan", VLAN: 103, Bridge: DefaultBridge, MAC: mac, Driver: "virtio-net-pci"},
	}
	clone(want)

	runCmdOK(t, ns, "vm net connect ct0 0 lan2 br1")
	want[0].Alias, want[0].VLAN, want[0].Bridge = "lan2", 102, "br1"
	clone(want)

	runCmdOK(t, ns, "vm net disconnect ct0 1")
	want[1].Alias, want[1].VLAN, want[1].Bridge = "", DisconnectedVLAN, ""
	clone(want)

	// the VM keeps its VLAN when the alias goes to another one, and so does the clone
	runCmdOK(t, ns, "clear vlans lan2")
	if err := vlans.Default.AddAlias(ns.Name, "lan2", 104); err != nil {
		t.Fatal(err)
	}
	want[0].Alias = "102"
	clone(want)

	// the commands of the active configuration work with a disconnected interface
	text := "[br1,102," + mac + " disconnected br0,lan1,virtio-net-pci,qinq other//lan," + mac + ",virtio-net-pci]"
	runCmdOK(t, ns, "vm config save s")
	for _, tc := range []struct{ cmd, want string }{
		{"vm config restore s", text},
		{"clear vm config networks", "[]"},
		{"vm config restore s", text},
	} {
		runCmdOK(t, ns, tc.cmd)
		if got := runCmdOK(t, ns, "vm config networks")[0].Response; got != tc.want {
			t.Errorf("%q: networks %q, want %q", tc.cmd, got, tc.want)
		}
		if got := runCmdOK(t, ns, "vm config")[0].Response; !strings.Contains(got, tc.want+"\n") {
			t.Errorf("%q: configuration without the networks %q:\n%s", tc.cmd, tc.want, got)
		}
	}
}

// Bug: the launch of a container cleared the drivers of its interfaces, so the clone
// had the default driver.
func TestCloneContainerDriver(t *testing.T) {
	vm, logs := ctrTLaunchable(t)
	ctrTUseHostTools(vm)
	ns := ctrTNet(t, vm, logs, "mmctr_br", NetConfig{Alias: "lan1", VLAN: 101, Driver: "virtio-net-pci"})
	if err := vm.Launch(); err != nil {
		t.Fatalf("launch: %v\n%v", err, logs)
	}
	defer ctrTKill(t, vm)

	runCmdOK(t, ns, "vm config clone ct0")
	if got, want := ns.vmConfig.Networks.String(), "mmctr_br,lan1,02:00:00:00:00:01,virtio-net-pci"; got != want {
		t.Errorf("networks of the clone: %q, want %q", got, want)
	}
}

// Bug: the clone of a recovered VM had the MACs that minimega made for the VM, so
// the two VMs had the same MACs.
func TestCloneMACAfterRecovery(t *testing.T) {
	const mac = "00:00:00:00:00:0a"

	for _, tc := range []struct {
		name, line string
		bridge     bool   // the interfaces are on a bridge
		macs       string // of the clone: the interfaces with a MAC
		warnings   []string
	}{
		{"saved line", "# generated MAC: 0 2\n", false, "1", nil},
		{"on a bridge", "# generated MAC: 0 2\n", true, "1", nil},
		// each MAC counts as a MAC of the user
		{"older version", "", false, "012", nil},
		{"bad indexes", "# generated MAC: 3 9 x -1 2\n", false, "01", []string{"3", "9", "x", "-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := recTNamespace(t)
			cfTVLANs(t, ns)
			ring := vmcTLog(t, log.WARN)

			cfg := NewVMConfig()
			cfg.QemuPath, cfg.Backchannel = "no-such-qemu", false
			net := NetConfig{VLAN: DisconnectedVLAN, Driver: DefaultKVMDriver}
			if tc.bridge {
				recTBridge(t)
				net = NetConfig{Alias: "lan1", VLAN: 101, Bridge: "lo", Driver: DefaultKVMDriver}
			}
			cfg.Networks = NetConfigs{net, net, net}
			cfg.Networks[1].MAC = mac

			vm, err := NewKVM("vm7", ns.Name, cfg)
			if err != nil {
				t.Fatal(err)
			}
			vm.lock.Unlock()
			vm.UUID = recTVM(t, ns, 7, map[string]string{"name": "vm7", "state": "QUIT", "taps": "cft0\ncft1\ncft2"})
			vm.instancePath = filepath.Join(*f_base, "7")
			if err := writeVMConfig(vm); err != nil {
				t.Fatal(err)
			}

			const saved = "# generated MAC: 0 2\n"
			b, err := os.ReadFile(vm.path("config"))
			if err != nil || strings.Count(string(b), saved) != 1 {
				t.Errorf("saved configuration %q, error %v, want one line %q", b, err, saved)
			}
			if err := os.WriteFile(vm.path("config"), []byte(strings.Replace(string(b), saved, tc.line, 1)), 0o644); err != nil {
				t.Fatal(err)
			}

			if err := recoverState(); err != nil {
				t.Fatal(err)
			}
			recovered := recTKVM(t, ns, 7)
			macs := cfTMACs(vm.Networks)
			if d := cmp.Diff(macs, cfTMACs(recovered.Networks)); d != "" {
				t.Errorf("MACs of the recovered VM (-want +got):\n%s", d)
			}

			runCmdOK(t, ns, "vm config clone vm7")
			for i := range macs {
				if !strings.Contains(tc.macs, strconv.Itoa(i)) {
					macs[i] = ""
				}
			}
			if d := cmp.Diff(macs, cfTMACs(ns.vmConfig.Networks)); d != "" {
				t.Errorf("MACs of the clone (-want +got):\n%s", d)
			}

			logs := strings.Join(ring.Dump(), "")
			for _, s := range tc.warnings {
				if want := "no interface " + s + " for a generated MAC"; !strings.Contains(logs, want) {
					t.Errorf("log %q, want %q", logs, want)
				}
			}
			if tc.warnings == nil && strings.Contains(logs, "generated MAC") {
				t.Errorf("log %q, want no warning about a generated MAC", logs)
			}

			// a later start of the recovered VM saves the line again
			if err := writeVMConfig(recovered); err != nil {
				t.Fatal(err)
			}
			b, err = os.ReadFile(vm.path("config"))
			if want := strings.Replace(tc.line, "3 9 x -1 ", "", 1); err != nil || !strings.HasSuffix(string(b), "\n"+want) || strings.Count(string(b), "# generated MAC:") != strings.Count(want, "#") {
				t.Errorf("configuration of the recovered VM %q, error %v, want the line %q", b, err, want)
			}
		})
	}
}

// The clone gets a VM of another host in a gob message.
func TestCloneRemoteMAC(t *testing.T) {
	ns := nsTNew(t, "clone")
	remote := vmTKVM(t, 1, "vm0", NetConfig{Alias: "100", VLAN: 100, MAC: "00:00:00:00:00:0a", GeneratedMAC: true},
		NetConfig{Alias: "100", VLAN: 100, MAC: "00:00:00:00:00:0b"})

	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(&minicli.Response{Data: []VM{remote.Copy()}}); err != nil {
		t.Fatal(err)
	}
	var resp minicli.Response
	if err := gob.NewDecoder(&buf).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	ns.VMs.m[1] = resp.Data.([]VM)[0]

	runCmdOK(t, ns, "vm config clone vm0")
	if d := cmp.Diff([]string{"", "00:00:00:00:00:0b"}, cfTMACs(ns.vmConfig.Networks)); d != "" {
		t.Errorf("MACs of the clone (-want +got):\n%s", d)
	}
}

// The JSON output of "vm info" does not show which MACs minimega made.
func TestGeneratedMACJSON(t *testing.T) {
	var got [2]string
	for i, generated := range []bool{false, true} {
		b, err := json.Marshal(NetConfig{MAC: "00:00:00:00:00:0a", GeneratedMAC: generated})
		if err != nil {
			t.Fatal(err)
		}
		got[i] = string(b)
	}
	if got[0] != got[1] {
		t.Errorf("JSON of a generated MAC %v, want %v", got[1], got[0])
	}
}

// A launch with a disconnected interface makes a tap that is on no bridge.
func TestLaunchDisconnected(t *testing.T) {
	disconnected := func(c *VMConfig) {
		c.Networks = NetConfigs{{VLAN: DisconnectedVLAN, Driver: DefaultKVMDriver, QinQ: true}}
	}

	for _, tc := range []struct {
		name string
		make func(t *testing.T) (VM, *BaseVM)
	}{
		{"kvm", func(t *testing.T) (VM, *BaseVM) {
			vm, _ := kvmTCanLaunch(t, "exec sleep 60", disconnected)
			return vm, vm.BaseVM
		}},
		{"android", func(t *testing.T) (VM, *BaseVM) {
			vm := recTAndroid(t, "exec sleep 60", disconnected)
			if err := os.Mkdir(vm.instancePath, 0o755); err != nil {
				t.Fatal(err)
			}
			recTQMP(t, vm.path("qmp"), nil)
			return vm, vm.BaseVM
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testenv.NetNS(t)
			// ovs-vsctl fails, so a launch that uses a bridge fails
			vm, base := tc.make(t)
			if err := vm.Launch(); err != nil {
				t.Fatal(err)
			}

			tap := base.Networks[0].Tap
			if _, err := net.InterfaceByName(tap); err != nil {
				t.Errorf("tap %q: %v", tap, err)
			}
			if got, err := bridges.FindTap(tap); err == nil {
				t.Errorf("the tap is on the bridge %v", got.Bridge)
			}
			if b, err := os.ReadFile(base.path("taps")); err != nil || string(b) != tap {
				t.Errorf("taps file %q, error %v, want %q", b, err, tap)
			}

			if err := vm.Kill(); err != nil {
				t.Fatal(err)
			}
			if err := vm.Flush(); err != nil {
				t.Fatal(err)
			}
			if _, err := net.InterfaceByName(tap); err == nil {
				t.Errorf("the tap %v is there after the flush", tap)
			}
		})
	}
}

// Bug: "vm net connect" of a QinQ interface made a normal port, and "vm info"
// still showed QinQ.
func TestNetConnectQinQ(t *testing.T) {
	o := vmTNewOVS(t)
	ns, vm := vmTOnBridge(t, o, 2)
	vm.Networks[0].QinQ = true
	vm.Bonds = BondConfigs{{Name: "b0", Interfaces: []int{0}}}

	for _, tc := range []struct {
		cmd, fail string
		errs      []string
		blocked   bool // the bonds file cannot be written
		vlan      int  // of interface 0
		calls     []string
	}{
		{cmd: "vm net connect vm0 0 lan2", fail: "dot1q", blocked: true, errs: []string{"configuring port vmt0 as QinQ", "unable to write bonds"},
			vlan: DisconnectedVLAN, calls: []string{"--if-exists del-port lo vmt0", "add-port lo vmt0 tag=102", "set port vmt0 vlan_mode=dot1q-tunnel tag=102", "--if-exists del-port lo vmt0"}},
		// the tap stays on the bridge, so the next connect must remove it
		{cmd: "vm net connect vm0 0 lan2 lo", fail: "dot1q\ndel-port", errs: []string{"configuring port vmt0 as QinQ", "remove port failed"},
			vlan: 102, calls: []string{"add-port lo vmt0 tag=102", "set port vmt0 vlan_mode=dot1q-tunnel tag=102", "--if-exists del-port lo vmt0"}},
		{cmd: "vm net connect vm0 0 lan1", vlan: 101,
			calls: []string{"--if-exists del-port lo vmt0", "add-port lo vmt0 tag=101", "set port vmt0 vlan_mode=dot1q-tunnel tag=101"}},
		{cmd: "vm net disconnect vm0 0", vlan: DisconnectedVLAN, calls: []string{"--if-exists del-port lo vmt0"}},
		{cmd: "vm net connect vm0 0 lan2 lo", vlan: 102, calls: []string{"add-port lo vmt0 tag=102", "set port vmt0 vlan_mode=dot1q-tunnel tag=102"}},
		// a normal interface
		{cmd: "vm net disconnect vm0 1", vlan: 102, calls: []string{"--if-exists del-port lo vmt1"}},
		{cmd: "vm net connect vm0 1 lan2 lo", vlan: 102, calls: []string{"add-port lo vmt1 tag=102"}},
	} {
		if tc.blocked {
			blockBondsFile(t, vm.instancePath)
		}
		o.fail(t, tc.fail)
		got := runCmd(t, ns, tc.cmd)[0].Error
		if (got == "") != (tc.errs == nil) {
			t.Errorf("%q: error %q, want %q", tc.cmd, got, tc.errs)
		}
		for _, want := range tc.errs {
			if !strings.Contains(got, want) {
				t.Errorf("%q: error %q, want %q in it", tc.cmd, got, want)
			}
		}

		if d := cmp.Diff(tc.calls, strings.Split(strings.TrimSpace(o.calls(t)), "\n")); d != "" {
			t.Errorf("%q: Open vSwitch commands (-want +got):\n%s", tc.cmd, d)
		}

		nic := vm.Networks[0]
		if nic.VLAN != tc.vlan || nic.VLAN == DisconnectedVLAN && (nic.Bridge != "" || nic.Alias != "") {
			t.Errorf("%q: interface 0 has VLAN %v, bridge %q, and alias %q, want VLAN %v", tc.cmd, nic.VLAN, nic.Bridge, nic.Alias, tc.vlan)
		}
		tap, err := bridges.FindTap("vmt0")
		if tc.vlan == DisconnectedVLAN {
			if err == nil {
				t.Errorf("%q: the tap is on VLAN %v of the bridge %v", tc.cmd, tap.VLAN, tap.Bridge)
			}
		} else if err != nil || tap.VLAN != tc.vlan || tap.Owner != "vm0" {
			t.Errorf("%q: tap %+v, error %v, want VLAN %v of vm0", tc.cmd, tap, err, tc.vlan)
		}
	}
}

// Bug: "vm top" took a negative duration, and a duration that overflows gave a
// sample of no time.
func TestVMTopDuration(t *testing.T) {
	ns := vmcTNamespace(t)

	for _, tc := range []struct{ duration, err string }{
		{"0", ""},
		{"-1", "invalid duration: -1"},
		{"9223372037", "invalid duration: 9223372037"},
		{"9223372036854775807", "invalid duration: 9223372036854775807"},
		{"x", `strconv.Atoi: parsing "x": invalid syntax`},
	} {
		if got := runCmd(t, ns, "vm top "+tc.duration)[0].Error; got != tc.err {
			t.Errorf("vm top %v: error %q, want %q", tc.duration, got, tc.err)
		}
	}
}

// cfTGoneVM is a VM whose process has ended.
type cfTGoneVM struct{ *KvmVM }

func (cfTGoneVM) ProcStats() (map[int]*ProcStats, error) { return nil, os.ErrNotExist }

// Bug: the rows of "vm top" were in the order in which the samples ended.
func TestProcStatsOrder(t *testing.T) {
	vms := &VMs{m: map[int]VM{}}
	var want []string
	for id := range 40 {
		vm := vmTKVM(t, id, "vm"+strconv.Itoa(id))
		vm.Pid = os.Getpid()
		if id%10 == 3 {
			vms.m[id] = cfTGoneVM{vm}
			continue
		}
		vms.m[id] = vm
		want = append(want, vm.Name)
	}

	var got []string
	for _, p := range vms.ProcStats(0) {
		got = append(got, p.Name)
	}
	if d := cmp.Diff(want, got); d != "" {
		t.Errorf("VMs (-want +got):\n%s", d)
	}
}

// Bug: with a base folder behind a link, each recovered VM had the ID 0, so only
// one of them stayed.
func TestRecoverLinkedBase(t *testing.T) {
	ns := recTNamespace(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(*f_base, link); err != nil {
		t.Fatal(err)
	}
	*f_base = link // the cleanup of ns sets the old value

	for _, id := range []int{4, 9} {
		recTVM(t, ns, id, map[string]string{"name": "vm" + strconv.Itoa(id), "config": "", "state": "QUIT"})
	}
	if err := recoverState(); err != nil {
		t.Fatal(err)
	}

	if got, want := vmcTIDs(ns), []int{4, 9}; !slices.Equal(got, want) {
		t.Fatalf("VMs = %v, want %v", got, want)
	}
	for id, vm := range ns.VMs.m {
		if want := filepath.Join(link, strconv.Itoa(id)); vm.GetID() != id || vm.GetName() != "vm"+strconv.Itoa(id) || vm.GetInstancePath() != want {
			t.Errorf("VM %v has the ID %v, the name %q, and the folder %v, want %v", id, vm.GetID(), vm.GetName(), vm.GetInstancePath(), want)
		}
	}
}

// Bug: the launch of an Android VM whose emulator exits at once waited for the QMP
// socket until the timeout.
func TestAndroidEmulatorExitsAtOnce(t *testing.T) {
	for _, tc := range []struct{ name, script, tag string }{
		{"error", "exit 1", "android emulator exited: exit status 1"},
		{"no error", "exit 0", "unable to connect to android QMP socket: android emulator exited before its QMP socket was ready"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm := recTAndroid(t, tc.script, nil)
			androidQMPConnectRetry, androidQMPConnectDelay = 2, 30*time.Second
			ring := vmcTLog(t, log.ERROR)
			before := recTPorts()

			var err error
			polltest.Within(t, "the failed launch", func() { err = vm.Launch() })
			if want := "unable to connect to android QMP socket: android emulator exited before its QMP socket was ready"; err == nil || err.Error() != want {
				t.Fatalf("Launch() = %v, want %q", err, want)
			}

			polltest.Until(t, "ports are free", func() bool { return slices.Equal(recTPorts(), before) })
			if got := vm.GetState(); got != VM_ERROR {
				t.Errorf("state = %v, want ERROR", got)
			}
			// the exit sets the tag after the launch
			if got := vm.Tag("error"); got != tc.tag {
				t.Errorf("error tag = %q, want %q", got, tc.tag)
			}
			if got := strings.Join(ring.Dump(), ""); strings.Contains(got, "process already finished") {
				t.Errorf("log = %q, want no error of a kill", got)
			}
		})
	}
}
