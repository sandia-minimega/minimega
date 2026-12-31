// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// kvmTBridge makes lo a bridge of a fake Open vSwitch. The returned function
// makes ovs-vsctl refuse each command that has the text, or none for "".
func kvmTBridge(t *testing.T) (refuse func(text string)) {
	t.Helper()
	testenv.RequirePrivileged(t)

	fail := filepath.Join(t.TempDir(), "fail")
	nsTTool(t, "ovs-ofctl", "exit 0")
	nsTTool(t, "ovs-vsctl", `[ -s `+fail+` ] || exit 0
case "$*" in *"$(cat `+fail+`)"*) echo refused >&2; exit 1 ;; esac`)

	if _, err := bridges.Get("lo"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		os.Remove(fail)
		if err := bridges.DestroyBridge("lo"); err != nil {
			t.Errorf("destroy the bridge: %v", err)
		}
	})

	return func(text string) {
		if err := os.WriteFile(fail, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// Bug: a launch that failed at the VNC shim did not wait for the end of QEMU.
// The exit could then change the state of a QEMU that a later start made.
func TestKVMLaunchNoVNC(t *testing.T) {
	testenv.NetNS(t)

	// the only free port of the network namespace is in use
	if err := os.WriteFile("/proc/sys/net/ipv4/ip_local_port_range", []byte("40000 40000"), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	vm, _ := kvmTCanLaunch(t, "exec sleep 60", nil)
	var exits atomic.Int32
	vm.onExit = &exitHook{fn: func(string) { exits.Add(1) }}

	if err := vm.Launch(); err == nil || !strings.HasPrefix(err.Error(), "unable to connect to vnc shim: ") {
		t.Fatalf("launch error %v, want the one of the VNC shim", err)
	}
	if s := vm.GetState(); s != VM_ERROR {
		t.Errorf("state %v, want %v", s, VM_ERROR)
	}
	if err := syscall.Kill(vm.Pid, 0); err != syscall.ESRCH {
		t.Errorf("signal to QEMU: %v, want no process", err)
	}

	l.Close()
	kvmTStartAgain(t, vm)
	if err := vm.Kill(); err != nil {
		t.Fatal(err)
	}
	if n := exits.Load(); n != 1 {
		t.Errorf("%v exits of a started QEMU, want 1", n)
	}
}

// kvmTLinks returns the names of the network devices.
func kvmTLinks(t *testing.T) []string {
	t.Helper()
	links, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}

	var res []string
	for _, l := range links {
		res = append(res, l.Name)
	}

	return res
}

func TestKVMAddNIC(t *testing.T) {
	for _, tt := range []struct {
		name            string
		refuse          string // the commands that ovs-vsctl refuses
		qinq, blockTaps bool
		noNetdev        bool // QEMU refuses netdev_add
		wantErr         string
		cmds            int // HMP commands
	}{
		{name: "added", cmds: 2},
		{name: "qinq", qinq: true, cmds: 2},
		{name: "tap refused", refuse: "add-port", wantErr: "Unable to add tap"},
		{name: "qinq refused", qinq: true, refuse: "dot1q-tunnel", wantErr: "Unable to add tap"},
		{name: "taps file", blockTaps: true, wantErr: "unable to write taps"},
		{name: "QEMU refuses", noNetdev: true, wantErr: "no netdev", cmds: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ns := nsTNew(t, "kvmt")
			refuse := kvmTBridge(t)
			vm, rec := nsTKVM(t, ns, 1, "vm0", VM_RUNNING, hmpHandler(func(line string) string {
				if tt.noNetdev && strings.HasPrefix(line, "netdev_add") {
					return "no netdev"
				}
				return ""
			}))
			if tt.blockTaps {
				if err := os.Mkdir(vm.path("taps"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			refuse(tt.refuse)

			before := kvmTLinks(t)
			err := vm.AddNIC(NetConfig{Bridge: "lo", VLAN: 101, Driver: "e1000", QinQ: tt.qinq})
			refuse("")
			reapTaps()

			if lines := hmpLines(rec); len(lines) != tt.cmds {
				t.Errorf("commands %q, want %v", lines, tt.cmds)
			}

			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("error %v, want %q", err, tt.wantErr)
				}
				if s := vm.GetState(); s != VM_RUNNING {
					t.Errorf("state %v, want %v", s, VM_RUNNING)
				}
				if len(vm.Networks) != 0 {
					t.Errorf("NICs %+v, want none", vm.Networks)
				}
				if d := cmp.Diff(before, kvmTLinks(t)); d != "" {
					t.Errorf("devices (-before +after):\n%s", d)
				}
				if tt.noNetdev {
					if taps, err := os.ReadFile(vm.path("taps")); len(taps) != 0 || err != nil {
						t.Errorf("taps file %q, error %v, want an empty file", taps, err)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(vm.Networks) != 1 {
				t.Fatalf("NICs %+v, want one", vm.Networks)
			}
			nic := vm.Networks[0]
			if _, err := net.ParseMAC(nic.MAC); err != nil || !nic.GeneratedMAC {
				t.Errorf("MAC %q, generated %v, error %v, want a generated MAC", nic.MAC, nic.GeneratedMAC, err)
			}
			want := []string{
				"netdev_add type=tap,id=" + nic.Tap + ",ifname=" + nic.Tap + ",script=no,downscript=no",
				"device_add id=" + nic.Tap + ",netdev=" + nic.Tap + ",bus=pci.0,driver=e1000,mac=" + nic.MAC,
			}
			if d := cmp.Diff(want, hmpLines(rec)); d != "" {
				t.Errorf("commands (-want +got):\n%s", d)
			}
			if taps, err := os.ReadFile(vm.path("taps")); string(taps) != nic.Tap || err != nil {
				t.Errorf("taps file %q, error %v, want %v", taps, err, nic.Tap)
			}
			if _, err := net.InterfaceByName(nic.Tap); err != nil {
				t.Error(err)
			}

			// a second NIC comes after the first
			if err := vm.AddNIC(NetConfig{Bridge: "lo", VLAN: 102, Driver: "e1000"}); err != nil {
				t.Fatal(err)
			}
			if got, err := vm.Info("vlan"); got != "[101, 102]" || err != nil {
				t.Errorf("VLANs %v, error %v, want [101, 102]", got, err)
			}
			both := nic.Tap + "\n" + vm.Networks[1].Tap
			if got, err := os.ReadFile(vm.path("taps")); string(got) != both || err != nil {
				t.Errorf("taps file %q, error %v, want %q", got, err, both)
			}

			if err := vm.Flush(); err != nil {
				t.Fatal(err)
			}
			reapTaps()
			if d := cmp.Diff(before, kvmTLinks(t)); d != "" {
				t.Errorf("devices after the flush (-before +after):\n%s", d)
			}
		})
	}
}

func TestKVMFlushBridges(t *testing.T) {
	ns := nsTNew(t, "kvmt") // ovs-vsctl fails

	// a disconnected tap is on no bridge
	vm, _ := nsTKVM(t, ns, 1, "vm0", VM_QUIT, nil)
	vm.Networks = NetConfigs{{VLAN: DisconnectedVLAN, Tap: "kvmtnone"}}
	logs := vmcTLog(t, log.ERROR)
	if err := vm.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(logs.Dump(), ""); !strings.Contains(got, "leaked tap kvmtnone") {
		t.Errorf("log %q, want the tap", got)
	}
	if _, err := os.Stat(vm.instancePath); !os.IsNotExist(err) {
		t.Errorf("instance folder after the flush: %v, want none", err)
	}

	vm, _ = nsTKVM(t, ns, 2, "vm1", VM_QUIT, nil)
	vm.Networks = NetConfigs{{VLAN: 1, Bridge: "kvmtbr", Tap: "kvmtnone"}}
	if err := vm.Flush(); err != nil {
		t.Errorf("flush with a bridge that is gone: %v", err)
	}
	if _, err := os.Stat(vm.instancePath); !os.IsNotExist(err) {
		t.Errorf("instance folder after the flush: %v, want none", err)
	}
}
