// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

func TestVMNetSuggest(t *testing.T) {
	vm := vmTKVM(t, 1, "web1")
	ns := vmcTNamespace(t, vm)
	cliTActive(t, ns)
	vmTVLANs(t)
	// Bug: the suggestions had each alias of the namespace, and those of a
	// namespace whose name starts with the same text.
	for i, alias := range []string{ns.Name + "//lan1", ns.Name + "//other", ns.Name + "2//x", ns.Name + "2//lan2"} {
		if err := vlans.Default.AddAlias("", alias, 101+i); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		line string
		want []string
	}{
		{"vm net connect we", []string{"web1"}},
		{"vm net connect web1 0 lan", []string{"lan1"}},
		{"vm net connect web1 0 ", []string{"lan1", "other"}},
		{"vm net connect web1 0 " + ns.Name + "2//", []string{ns.Name + "2//lan2", ns.Name + "2//x"}},
		{"vm net connect web1 0 lan1 nosuch", []string{}},
		{"vm net disconnect web1 ", []string{}},
	} {
		if diff := cmp.Diff(tc.want, cliTSuggest(tc.line)); diff != "" {
			t.Errorf("%q: suggestions (-want +got):\n%s", tc.line, diff)
		}
	}
}

// vmTDevices returns a namespace with the VM a that has a CD and a hotplug
// disk, the VM b that has none, and a container.
func vmTDevices(t *testing.T) (*Namespace, *KvmVM, *qmpRecorder) {
	t.Helper()

	ns := nsTNew(t, "devices")
	handler := func(cmd map[string]interface{}) interface{} {
		if cmd["execute"] == "human-monitor-command" {
			return ret("")
		}
		return ret(map[string]interface{}{})
	}
	a, rec := nsTKVM(t, ns, 1, "a", VM_RUNNING, handler)
	a.CdromPath, a.hotplug = "/old.iso", map[int]vmHotplug{0: {"/usb", "1.1"}}
	nsTKVM(t, ns, 2, "b", VM_RUNNING, handler)
	ns.VMs.m[3] = nsTVM(3, ns.Name, "ct")

	return ns, a, rec
}

func TestVMCdromTargets(t *testing.T) {
	ns, a, rec := vmTDevices(t)
	b := ns.VMs.m[2].(*KvmVM)
	iso := filepath.Join(t.TempDir(), "new.iso")
	if err := os.WriteFile(iso, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	runCmdOK(t, ns, "vm cdrom eject all")
	if a.CdromPath != "" {
		t.Errorf("CD %q after the eject, want none", a.CdromPath)
	}
	if got := runCmdErr(t, ns, "vm cdrom eject b"); got != "no cdrom inserted" {
		t.Errorf("eject of a VM with no CD: error %q", got)
	}
	runCmdOK(t, ns, "vm cdrom change all "+iso)
	for _, cmd := range []string{"vm cdrom eject ct", "vm cdrom change ct " + iso} {
		if got := runCmdErr(t, ns, cmd); got != "VM state error: ct" {
			t.Errorf("%q: error %q", cmd, got)
		}
	}
	if a.CdromPath != iso || b.CdromPath != iso {
		t.Errorf("CDs %q and %q, want %q", a.CdromPath, b.CdromPath, iso)
	}
	if e, c := len(rec.executed("eject")), len(rec.executed("blockdev-change-medium")); e != 1 || c != 1 {
		t.Errorf("VM a got %v ejects and %v changes, want 1 of each", e, c)
	}

	runCmdOK(t, ns, "vm cdrom eject all")
	if a.CdromPath != "" || b.CdromPath != "" {
		t.Errorf("CDs %q and %q after the eject, want none", a.CdromPath, b.CdromPath)
	}
}

func TestVMHotplugTargets(t *testing.T) {
	ns, a, rec := vmTDevices(t)
	disk := filepath.Join(t.TempDir(), "disk")
	if err := os.WriteFile(disk, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	runCmdOK(t, ns, "vm hotplug remove all 0")
	if got := a.HotplugInfo(); len(got) != 0 {
		t.Errorf("hotplug disks after the remove: %v, want none", got)
	}
	runCmdOK(t, ns, "vm hotplug remove all all")
	runCmdOK(t, ns, "vm hotplug add all "+disk+" serial s1")
	for _, vm := range []*KvmVM{a, ns.VMs.m[2].(*KvmVM)} {
		if diff := cmp.Diff(map[int]vmHotplug{0: {disk, "1.1"}}, vm.HotplugInfo(), cmp.AllowUnexported(vmHotplug{})); diff != "" {
			t.Errorf("hotplug disks of %v (-want +got):\n%s", vm.Name, diff)
		}
	}
	if got := strings.Join(hmpLines(rec), "\n"); !strings.Contains(got, "serial=s1") {
		t.Errorf("QEMU commands %q, want the serial number s1", got)
	}
	runCmdOK(t, ns, "vm hotplug remove a all")

	for _, tc := range []struct{ cmd, err string }{
		{"vm hotplug remove a 0", "no such hotplug device"},
		{"vm hotplug remove a all", "no hotplug devices to remove"},
		{"vm hotplug remove ct all", "VM state error: ct"},
		{"vm hotplug add ct " + disk, "VM state error: ct"},
	} {
		if got := runCmdErr(t, ns, tc.cmd); got != tc.err {
			t.Errorf("%q: error %q, want %q", tc.cmd, got, tc.err)
		}
	}
}

func TestVMNetBondModes(t *testing.T) {
	vm := &vmTBondVM{vmTKVM(t, 1, "vm0")}
	ns := vmcTNamespace(t, vm)

	for _, mode := range bondModes {
		for _, lacp := range lacpModes {
			for _, opts := range []string{"", " no-lacp-fallback qinq"} {
				if lacp == "off" && opts != "" {
					continue // the command has no such form
				}

				vm.Bonds = nil
				cmd := "vm net bond vm0 1,0 " + mode + " " + lacp + opts
				got := runCmd(t, ns, cmd)[0].Error
				if mode == "balance-tcp" && lacp == "off" {
					if want := "LACP mode must be set to active or passive for balance-tcp bond mode"; got != want || vm.Bonds != nil {
						t.Errorf("%q: error %q, bonds %v, want %q", cmd, got, vm.Bonds, want)
					}
					continue
				}

				want := BondConfigs{{Mode: mode, LACP: lacp, Fallback: opts == "", QinQ: opts != "", Interfaces: []int{1, 0}}}
				if diff := cmp.Diff(want, vm.Bonds, vmcTConfigOpts); got != "" || diff != "" {
					t.Errorf("%q: error %q, bonds (-want +got):\n%s", cmd, got, diff)
				}
			}
		}
	}
}

// A configuration that cannot be written is only a warning.
func TestVMNetConfigWriteWarning(t *testing.T) {
	nic := &nicVM{KvmVM: vmTKVM(t, 1, "vm0", NetConfig{VLAN: DisconnectedVLAN}), calls: 1}
	bond := &vmTBondVM{vmTKVM(t, 2, "vm1")}
	ct := nsTVM(3, "vmc-test", "ct")
	ct.State, ct.Networks = VM_QUIT, NetConfigs{{}}
	for _, vm := range []*BaseVM{nic.BaseVM, bond.BaseVM, ct.BaseVM} {
		vm.instancePath = filepath.Join(t.TempDir(), "gone")
	}
	ns := vmcTNamespace(t, nic, bond, ct)

	for _, cmd := range []string{"vm net add vm0 100", "vm net connect ct 0 100", "vm net disconnect vm0 0", "vm net bond vm1 0,1 active-backup off name b", "clear vm net bond vm1"} {
		ring := vmcTLog(t, log.WARN)
		runCmdOK(t, ns, cmd)
		if got := strings.Join(ring.Dump(), ""); !strings.Contains(got, "unable to update vm config for") {
			t.Errorf("%q: warnings %q", cmd, got)
		}
		log.DelLogger(t.Name())
	}

	if got, want := runCmdErr(t, ns, "vm net add ct 100"), "VM type does not support adding NICs: container"; got != want {
		t.Errorf("error %q, want %q", got, want)
	}
}

func TestVMSaveCommand(t *testing.T) {
	ns := nsTNew(t, "save")
	vm, rec := nsTKVM(t, ns, 1, "vm-k", VM_RUNNING, nsTBlockHandler(1))
	cfTSnapshots(t, vm, DiskConfig{Path: "/one.qc2"})

	runCmdOK(t, ns, "vm save vm-k")
	base := filepath.Join(*f_iomBase, "saved", "vm-k")
	if got := rec.executed("drive-backup"); len(got) != 1 || got[0]["arguments"].(map[string]interface{})["target"] != base+".hdd" {
		t.Errorf("disk backups %v, want one to %v.hdd", got, base)
	}
	if got := rec.executed("migrate"); len(got) != 1 || !strings.Contains(got[0]["arguments"].(map[string]interface{})["uri"].(string), base+".state") {
		t.Errorf("migrations %v, want one to %v.state", got, base)
	}
	if fi, err := os.Stat(filepath.Dir(base)); err != nil || !fi.IsDir() {
		t.Errorf("folder of the saved files: %v", err)
	}

	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(t.TempDir(), "gone")
	if err := os.Symlink("nosuch", gone); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, err string }{
		{file + "/a/b", "not a directory"},
		{gone + "/b", "file exists"},
	} {
		if got := runCmdErr(t, ns, "vm save vm-k "+tc.path); !strings.Contains(got, tc.err) {
			t.Errorf("save to %v: error %q, want %q", tc.path, got, tc.err)
		}
	}
	if n := len(rec.executed("drive-backup")); n != 1 {
		t.Errorf("%v disk backups after the errors, want 1", n)
	}
}

// A VM that does not answer is only a warning, and only while it runs.
func TestVMSaveStatusWarning(t *testing.T) {
	ns := nsTNew(t, "save-status")
	bad := func(map[string]interface{}) interface{} { return ret(nil) }
	nsTKVM(t, ns, 11, "live", VM_RUNNING, bad)
	nsTKVM(t, ns, 12, "ended", VM_QUIT, bad)
	nsTKVM(t, ns, 14, "no migration", VM_RUNNING, nil)
	nsTKVM(t, ns, 13, "good", VM_RUNNING, func(map[string]interface{}) interface{} {
		return ret(map[string]interface{}{"status": "active", "ram": map[string]interface{}{"total": 4, "transferred": 1}})
	})
	ring := vmcTLog(t, log.WARN)

	if diff := cmp.Diff([][]string{{"13", "good", "active", "25.00"}}, runCmdOK(t, ns, "vm save")[0].Tabular); diff != "" {
		t.Errorf("rows (-want +got):\n%s", diff)
	}
	if got := strings.Join(ring.Dump(), ""); !strings.Contains(got, "vm 11: unable to get") || strings.Contains(got, "vm 12:") {
		t.Errorf("warnings %q, want one for the VM 11", got)
	}
}

func TestVMScreenshotCommand(t *testing.T) {
	ns := nsTNew(t, "shot")
	nsTKVM(t, ns, 1, "vm0", VM_RUNNING, func(cmd map[string]interface{}) interface{} {
		if args, ok := cmd["arguments"].(map[string]interface{}); ok && cmd["execute"] == "screendump" {
			if err := os.WriteFile(args["filename"].(string), []byte("P6\n4 2\n255\n"+strings.Repeat("\x01\x02\x03", 8)), 0o600); err != nil {
				t.Error(err)
			}
		}
		return ret(map[string]interface{}{})
	})
	nsTKVM(t, ns, 2, "ended", VM_QUIT, nil)

	file := filepath.Join(t.TempDir(), "shot.png")
	resp := runCmdOK(t, ns, "vm screenshot vm0 file "+file)[0]
	if got, err := os.ReadFile(file); err != nil || !bytes.HasPrefix(got, []byte("\x89PNG")) || !bytes.Equal(got, resp.Data.([]byte)) {
		t.Errorf("file %q, error %v, want the PNG of the response", got, err)
	}

	small := runCmdOK(t, ns, "vm screenshot vm0 file "+file+" 2")[0]
	if img, err := png.DecodeConfig(bytes.NewReader(small.Data.([]byte))); err != nil || img.Width != 2 || img.Height != 1 {
		t.Errorf("image of at most 2 pixels: %vx%v, error %v", img.Width, img.Height, err)
	}

	for _, tc := range []struct{ cmd, err string }{
		{"vm screenshot vm0 file " + file + "/x", "not a directory"},
		{"vm screenshot ended", "vm not running: 2"},
	} {
		if got := runCmdErr(t, ns, tc.cmd); !strings.Contains(got, tc.err) {
			t.Errorf("%q: error %q, want %q", tc.cmd, got, tc.err)
		}
	}
}

func TestVMQmpError(t *testing.T) {
	ns := nsTNew(t, "qmp")
	nsTKVM(t, ns, 1, "vm0", VM_RUNNING, func(cmd map[string]interface{}) interface{} {
		if cmd["execute"] == "bad" {
			return ret(nil)
		}
		return ret(map[string]interface{}{"running": true})
	})

	if got := runCmdOK(t, ns, `vm qmp vm0 '{ "execute": "query-status" }'`)[0].Response; strings.TrimSpace(got) != `{"return":{"running":true}}` {
		t.Errorf("response %q", got)
	}
	if got := runCmdErr(t, ns, `vm qmp vm0 '{ "execute": "bad" }'`); got != "received nil status" {
		t.Errorf("error %q", got)
	}
}

func TestVMLaunchNoType(t *testing.T) {
	c := &minicli.Command{BoolArgs: map[string]bool{"rkvm": true}, StringArgs: map[string]string{"name": "1"}}
	ns := vmcTNamespace(t)
	wantErr(t, cliVMLaunch(ns, c, &minicli.Response{}), "invalid VMType")
	if len(ns.queue) != 0 {
		t.Errorf("queue = %v, want empty", ns.queue)
	}
}
