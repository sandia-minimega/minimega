// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/vishvananda/netlink"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/recovery"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// recTNamespace gives a namespace with its own registry and VM IDs.
func recTNamespace(t *testing.T) *Namespace {
	t.Helper()

	if runtime.GOOS != "linux" {
		testenv.Skipf(t, "recovery reads /proc")
	}

	ns := nsTNew(t, "rec-test")
	newVMIDs(t)

	return ns
}

// recTVM writes the files of a saved VM and returns its UUID.
func recTVM(t *testing.T, ns *Namespace, id int, files map[string]string) string {
	t.Helper()

	uuid := generateUUID()
	instance := filepath.Join(*f_base, strconv.Itoa(id))
	links := filepath.Join(*f_base, "namespaces", ns.Name)
	for _, dir := range []string{instance, links} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(instance, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(instance, filepath.Join(links, uuid)); err != nil {
		t.Fatal(err)
	}

	return uuid
}

// recTKVM returns a recovered VM.
func recTKVM(t *testing.T, ns *Namespace, id int) *KvmVM {
	t.Helper()

	vm, ok := ns.VMs.m[id].(*KvmVM)
	if !ok {
		t.Fatalf("recovered VMs = %v, want KVM VM %v", ns.VMs.m, id)
	}

	return vm
}

// recTQEMU starts a script that looks like the QEMU of a VM in /proc.
func recTQEMU(t *testing.T, id int, uuid string) *exec.Cmd {
	t.Helper()

	// recovery reads the name of the script, so the script must not exec
	path := filepath.Join(t.TempDir(), "qemu-system-fake")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho up\nread line\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(path, "-name", strconv.Itoa(id), "-uuid", uuid)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// the VM can kill the process and wait for it first
	t.Cleanup(func() {
		in.Close()
		cmd.Process.Kill()
		cmd.Wait()
	})
	if _, err := io.ReadFull(out, make([]byte, len("up\n"))); err != nil {
		t.Fatal(err)
	}

	return cmd
}

// recTQMP serves QMP at path. A nil handler gives each command an empty reply.
func recTQMP(t *testing.T, path string, handler func(map[string]interface{}) interface{}) *qmpRecorder {
	t.Helper()

	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}

	f := &qmpRecorder{}
	serve := func(c net.Conn) {
		enc, dec := json.NewEncoder(c), json.NewDecoder(c)
		enc.Encode(map[string]interface{}{"QMP": map[string]interface{}{}})
		for {
			var cmd map[string]interface{}
			if dec.Decode(&cmd) != nil {
				return
			}

			reply := ret(map[string]interface{}{})
			if cmd["execute"] == "qmp_capabilities" {
				reply = qmpTCaps(cmd)
			} else {
				f.mu.Lock()
				f.cmds = append(f.cmds, cmd)
				f.mu.Unlock()

				if handler != nil {
					reply = handler(cmd)
				}
			}
			enc.Encode(reply)
		}
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	var conns []net.Conn
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}

			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()

			wg.Add(1)
			go func() {
				defer wg.Done()
				serve(c)
			}()
		}
	}()
	t.Cleanup(func() {
		l.Close()
		mu.Lock()
		for _, c := range conns {
			c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})

	return f
}

// recTSerial serves a cc client at path that is too old, so that the server does
// not dial again. The channel gives the result of the first dial.
func recTSerial(t *testing.T, path string) <-chan error {
	t.Helper()

	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}

	serve := func() error {
		c, err := l.Accept()
		if err != nil {
			return err
		}
		defer c.Close()

		if _, err := io.WriteString(c, "RON"); err != nil {
			return err
		}
		if _, err := io.ReadFull(c, make([]byte, len("RON"))); err != nil {
			return err
		}
		if err := gob.NewEncoder(c).Encode(ron.Message{Client: &ron.Client{}}); err != nil {
			return err
		}

		// the server closes the connection
		io.Copy(io.Discard, c)
		return nil
	}

	dialed := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		dialed <- serve()
	}()
	t.Cleanup(func() {
		l.Close()
		<-done
	})

	return dialed
}

// recTShimClosed waits until the VNC port of vm refuses a connection.
func recTShimClosed(t *testing.T, vm *KvmVM) {
	t.Helper()

	polltest.Until(t, "VNC shim closed", func() bool {
		c, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(vm.VNCPort))
		if err == nil {
			c.Close()
		}
		return err != nil
	})
}

// Bug: the VNC shim of a QEMU that exited while recovery connected to it stayed open.
func TestRecoverVMThatExits(t *testing.T) {
	ns := recTNamespace(t)
	uuid := recTVM(t, ns, 7, map[string]string{"name": "vm7", "config": "vm config backchannel false\n", "state": "RUNNING"})
	cmd := recTQEMU(t, 7, uuid)

	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(*f_base, "7", "qmp"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := l.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	recovered := make(chan error, 1)
	go func() { recovered <- recoverState() }()

	c, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := io.WriteString(c, `{"QMP":{}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	var capabilities map[string]interface{}
	if err := json.NewDecoder(c).Decode(&capabilities); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	stat := filepath.Join("/proc", strconv.Itoa(cmd.Process.Pid), "stat")
	polltest.Until(t, "QEMU ended", func() bool {
		b, err := os.ReadFile(stat)
		return err != nil || strings.Contains(string(b), ") Z ")
	})
	if err := json.NewEncoder(c).Encode(qmpTCaps(capabilities)); err != nil {
		t.Fatal(err)
	}
	if err := <-recovered; err != nil {
		t.Fatal(err)
	}

	vm := recTKVM(t, ns, 7)
	polltest.Until(t, "state QUIT", func() bool { return vm.GetState() == VM_QUIT })
	recTShimClosed(t, vm)
}

// recTStopped waits until no goroutine runs fn.
func recTStopped(t *testing.T, fn string) {
	t.Helper()

	polltest.Until(t, "no goroutine runs "+fn, func() bool {
		buf := make([]byte, 1<<20)
		return !strings.Contains(string(buf[:runtime.Stack(buf, true)]), fn)
	})
}

func TestRecoverSkipsVMWithoutQMP(t *testing.T) {
	timeout := recoverQMPTimeout
	recoverQMPTimeout = 200 * time.Millisecond
	t.Cleanup(func() { recoverQMPTimeout = timeout })

	for _, tc := range []struct {
		name   string
		listen bool
		want   string
	}{
		{"no socket", false, "no such file or directory"},
		// Bug: a QEMU that accepted the connection and did not answer blocked the recovery forever.
		{"no greeting", true, "i/o timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := recTNamespace(t)
			ring := vmcTLog(t, log.ERROR)

			recTVM(t, ns, 1, map[string]string{"name": "good", "config": "", "state": "QUIT"})
			uuid := recTVM(t, ns, 2, map[string]string{"name": "bad", "config": "vm config backchannel false\n", "state": "RUNNING"})
			recTQEMU(t, 2, uuid)
			if tc.listen {
				// the kernel completes the connection with no accept
				l, err := net.Listen("unix", filepath.Join(*f_base, "2", "qmp"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { l.Close() })
			}

			polltest.Within(t, "recovery", func() {
				if err := recoverState(); err != nil {
					t.Errorf("recoverState() = %v", err)
				}
			})

			if got := vmcTIDs(ns); !slices.Equal(got, []int{1}) {
				t.Errorf("VMs = %v, want 1", got)
			}
			got := strings.Join(ring.Dump(), "")
			if !strings.Contains(got, "skipping recovery of vm 2 ") || !strings.Contains(got, "unable to connect QMP: ") || !strings.Contains(got, tc.want) {
				t.Errorf("log = %q, want a skip of vm 2 with %q", got, tc.want)
			}
			recTStopped(t, "(*KvmVM).connectVNC")
		})
	}
}

// Bug: a stopped VM was not in the namespace after a recovery when a process that is
// not its QEMU had its name and UUID.
func TestRecoverEndedStateWithoutQMP(t *testing.T) {
	old := recoverQMPTimeout
	recoverQMPTimeout = 200 * time.Millisecond
	t.Cleanup(func() { recoverQMPTimeout = old })
	for _, state := range []VMState{VM_ERROR, VM_QUIT} {
		t.Run(state.String(), func(t *testing.T) {
			ns := recTNamespace(t)
			uuid := recTVM(t, ns, 7, map[string]string{"name": "vm7", "config": "vm config backchannel false\n", "state": state.String()})
			recTQEMU(t, 7, uuid)
			if err := recoverState(); err != nil {
				t.Fatal(err)
			}
			vm := recTKVM(t, ns, 7)
			if got := vm.GetState(); got != state || vm.GetPID() != 0 {
				t.Errorf("recovered VM: state %v and PID %v, want %v and 0", got, vm.GetPID(), state)
			}
		})
	}
}

// Bug: recovery kept the QMP connection of a VM that it skipped because the VNC shim had no port.
func TestRecoverSkipsVMWithoutVNC(t *testing.T) {
	testenv.NetNS(t)
	ns := recTNamespace(t)
	ring := vmcTLog(t, log.ERROR)

	uuid := recTVM(t, ns, 7, map[string]string{"name": "vm7", "config": "vm config backchannel false\n", "state": "RUNNING"})
	recTQEMU(t, 7, uuid)
	recTQMP(t, filepath.Join(*f_base, "7", "qmp"), nil)

	// the network namespace of the test has one port, and l holds it
	if err := os.WriteFile("/proc/sys/net/ipv4/ip_local_port_range", []byte("40000 40000"), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	if err := recoverState(); err != nil {
		t.Fatal(err)
	}

	if got := vmcTIDs(ns); len(got) != 0 {
		t.Errorf("VMs = %v, want none", got)
	}
	if got, want := strings.Join(ring.Dump(), ""), "unable to connect VNC: "; !strings.Contains(got, want) {
		t.Errorf("log = %q, want %q", got, want)
	}
	recTStopped(t, "qmp.(*Conn).reader")
}

// Bug: one VM that recovery could not recover ended minimega.
func TestRecoverSkipsBadVM(t *testing.T) {
	const (
		skipped = "skipping recovery of vm 2 (PID: 0) in namespace rec-test: "
		nets    = "vm config qemu no-such-qemu\nvm config networks br,100 br,100\n"
	)

	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"no name", map[string]string{"config": ""}, skipped + "unable to read name file"},
		{"no config", map[string]string{"name": "bad"}, skipped + "unable to open config file"},
		{"bond on two bridges", map[string]string{"name": "bad", "config": "vm config qemu no-such-qemu\nvm config networks a,100 b,100\nvm config bonds 0,1,active-backup\n"},
			skipped + "unable to read config: "},
		// Bug: the VM came back on a new VLAN, which the mesh got as the alias
		{"alias that is gone", map[string]string{"name": "bad", "config": "vm config qemu no-such-qemu\nvm config networks br,gone\n", "taps": "t0"},
			skipped + `unable to read config: invalid VLAN "gone": unallocated`},
		{"no taps", map[string]string{"name": "bad", "config": nets}, skipped + "unable to read taps file"},
		{"short taps", map[string]string{"name": "bad", "config": nets, "taps": "t0"}, skipped + "mismatch between tap and interface count"},
		{"no bridge", map[string]string{"name": "bad", "config": nets, "taps": "t0\nt1"}, skipped + "unable to get bridge br"},
		{"no bonds", map[string]string{"name": "bad", "config": "vm config bonds 0,1,active-backup\n"}, skipped + "unable to read bonds file"},
		{"short bonds", map[string]string{"name": "bad", "config": "vm config bonds 0,0,active-backup 0,1,active-backup\n", "bonds": "b0"},
			skipped + "mismatch between bond name and bond count"},
		{"bare metal with no kernel", map[string]string{"name": "bad", "config": "vm config baremetal true\n"}, skipped + "unable to create new vm: "},
		{"state", map[string]string{"name": "bad", "config": "", "state": "ODD"}, skipped + "unable to parse state: "},
		{"android", map[string]string{"name": "bad", "config": "vm config android-avd x\n"}, "skipping recovery of Android VM bad (ID: 2, PID: 0)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := recTNamespace(t)
			ring := vmcTLog(t, log.WARN)

			good := map[string]string{"name": "good", "config": "", "state": "QUIT"}
			recTVM(t, ns, 1, good)
			recTVM(t, ns, 2, tc.files)
			recTVM(t, ns, 3, good)

			if err := recoverState(); err != nil {
				t.Fatalf("recoverState() = %v", err)
			}

			if got := vmcTIDs(ns); !slices.Equal(got, []int{1, 3}) {
				t.Errorf("VMs = %v, want 1 and 3", got)
			}
			if got := strings.Join(ring.Dump(), ""); !strings.Contains(got, tc.want) {
				t.Errorf("log = %q, want %q", got, tc.want)
			}
			if _, err := os.Stat(filepath.Join(*f_base, "2")); err != nil {
				t.Errorf("folder of the skipped VM: %v", err)
			}
		})
	}
}

// Bug: recovery made a KVM VM that quit of each container.
func TestRecoverSkipsContainer(t *testing.T) {
	for _, tc := range []struct{ name, config string }{
		{"no network", ""},
		// a missing QEMU is only a warning, so that the networks load
		{"network and bond", "vm config qemu no-such-qemu\nvm config networks lo,100 lo,100\nvm config bonds 0,1,active-backup,b0\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := recTNamespace(t)
			ring := vmcTLog(t, log.WARN)
			calls := filepath.Join(t.TempDir(), "calls")
			nsTTool(t, "ovs-vsctl", `echo "$*" >> `+calls+`; exit 1`)

			recTVM(t, ns, 7, map[string]string{
				"name":   "vm-4",
				"state":  "RUNNING",
				"config": "vm config filesystem /rootfs\n" + tc.config,
				"taps":   "rect0\nrect1",
				"bonds":  "b0",
			})
			if err := recoverState(); err != nil {
				t.Fatal(err)
			}

			if got := vmcTIDs(ns); len(got) != 0 {
				t.Errorf("VMs = %v, want none", got)
			}
			if got, want := strings.Join(ring.Dump(), ""), "skipping recovery of container vm-4 (ID: 7)"; !strings.Contains(got, want) {
				t.Errorf("log = %q, want %q", got, want)
			}
			if got, _ := os.ReadFile(calls); strings.Contains(string(got), "add-br") {
				t.Errorf("Open vSwitch commands %q, want none that make a bridge", got)
			}
			if got := ns.vmID.Next(); got != 0 {
				t.Errorf("next name = vm-%v, want vm-0", got)
			}
			if _, err := os.Stat(filepath.Join(*f_base, "7")); err != nil {
				t.Errorf("folder of the container: %v", err)
			}
		})
	}
}

// recTLinks adds devices in place of the taps of a VM.
func recTLinks(t *testing.T, names ...string) {
	t.Helper()

	for _, name := range names {
		link := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}
		if err := netlink.LinkAdd(link); err != nil {
			t.Fatalf("add the device %v: %v", name, err)
		}
		t.Cleanup(func() { netlink.LinkDel(link) })
	}
}

// recTOwned lists the taps that have a record with ns on the bridges.
func recTOwned(ns *Namespace, brs ...*bridge.Bridge) []string {
	var res []string
	for _, br := range brs {
		for _, tap := range br.EdgeTaps(bridge.EdgeSelector{Namespace: ns.Name}) {
			res = append(res, tap.Name+" of "+tap.Owner+" on "+tap.Bridge+","+strconv.Itoa(tap.VLAN))
		}
	}

	return res
}

// Bug: the ports of a VM that recovery skipped stayed on their bridge after
// "clear namespace", which frees their VLAN for the next namespace.
func TestRecoverSkippedVMPorts(t *testing.T) {
	const (
		container = "vm config filesystem /rootfs\n"
		nets      = "vm config qemu no-such-qemu\nvm config networks lo,101 lo,101\n"
	)

	for _, tc := range []struct {
		name   string
		config string
		state  string
		links  []string // the devices that exist
		want   []string // the ports that go with the namespace
	}{
		{"container", container + nets, "RUNNING", []string{"rect0", "rect1"}, []string{"rect0", "rect1"}},
		{"Android", "vm config android-avd x\n" + nets, "RUNNING", []string{"rect0", "rect1"}, []string{"rect0", "rect1"}},
		{"KVM that fails before its taps", nets, "ODD", []string{"rect0", "rect1"}, []string{"rect0", "rect1"}},
		{"KVM that fails after its taps", "vm config baremetal true\n" + nets, "RUNNING", []string{"rect0", "rect1"}, []string{"rect0", "rect1"}},
		{"device is gone", container + nets, "RUNNING", []string{"rect0"}, []string{"rect0"}},
		{"disconnected interface", container + "vm config qemu no-such-qemu\nvm config networks ,00:00:00:00:00:0a lo,101\n", "RUNNING",
			[]string{"rect0", "rect1", DefaultBridge}, []string{"rect1"}},
		{"bad second network", container + "vm config qemu no-such-qemu\nvm config networks lo,101 lo,9999\n", "RUNNING",
			[]string{"rect0", "rect1"}, []string{"rect0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := recTNamespace(t)
			o := vmTNewOVS(t)
			recTLinks(t, tc.links...)
			recTVM(t, ns, 7, map[string]string{"name": "c1", "state": tc.state, "config": tc.config, "taps": "rect0\nrect1"})

			if err := recoverState(); err != nil {
				t.Fatal(err)
			}
			if got := vmcTIDs(ns); len(got) != 0 {
				t.Errorf("VMs = %v, want none", got)
			}
			if got := o.calls(t); strings.Contains(got, "del-port") {
				t.Errorf("commands of the recovery %q, want none that deletes a port", got)
			}
			var owned []string
			for _, tap := range tc.want {
				owned = append(owned, tap+" of c1 on lo,101")
			}
			if d := cmp.Diff(owned, recTOwned(ns, o.br)); d != "" {
				t.Errorf("recorded taps (-want +got):\n%s", d)
			}

			if err := DestroyNamespace(ns.Name); err != nil {
				t.Fatal(err)
			}
			got := o.calls(t)
			for _, tap := range []string{"rect0", "rect1"} {
				want := slices.Contains(tc.want, tap)
				if del := strings.Contains(got, "del-port lo "+tap); del != want {
					t.Errorf("the end of the namespace deletes the port %v = %v, want %v: commands %q", tap, del, want, got)
				}
				if _, err := netlink.LinkByName(tap); (err == nil) != (slices.Contains(tc.links, tap) && !want) {
					t.Errorf("device %v after the end of the namespace: %v", tap, err)
				}
			}
		})
	}
}

// Bug: the ports of a skipped VM stayed on their bridge after "clear namespace",
// from its first interface with an alias that has no VLAN on.
func TestRecoverSkippedVMUnknownVLAN(t *testing.T) {
	ns := recTNamespace(t)
	o := vmTNewOVS(t)
	recTLinks(t, "rect0", "rect1", "rect2")
	recTVM(t, ns, 7, map[string]string{
		"name":   "c1",
		"state":  "RUNNING",
		"config": "vm config filesystem /rootfs\nvm config qemu no-such-qemu\nvm config networks lo,gone lo,101 lo,other//gone\n",
		"taps":   "rect0\nrect1\nrect2",
	})

	if err := recoverState(); err != nil {
		t.Fatal(err)
	}
	if got := vmcTIDs(ns); len(got) != 0 {
		t.Errorf("VMs = %v, want none", got)
	}
	want := []string{"rect0 of c1 on lo,-2", "rect1 of c1 on lo,101", "rect2 of c1 on lo,-2"}
	if d := cmp.Diff(want, recTOwned(ns, o.br)); d != "" {
		t.Errorf("recorded taps (-want +got):\n%s", d)
	}
	for _, info := range bridges.Info() {
		if info.Name == "lo" && !slices.Equal(info.VLANs, []int{101}) {
			t.Errorf("VLANs of the bridge = %v, want only 101", info.VLANs)
		}
	}
	if got := vlans.Tabular(""); len(got) != 0 {
		t.Errorf("aliases = %v, want none", got)
	}

	if err := DestroyNamespace(ns.Name); err != nil {
		t.Fatal(err)
	}
	got := o.calls(t)
	for _, tap := range []string{"rect0", "rect1", "rect2"} {
		if !strings.Contains(got, "del-port lo "+tap) {
			t.Errorf("the end of the namespace does not delete the port %v: commands %q", tap, got)
		}
		if _, err := netlink.LinkByName(tap); err == nil {
			t.Errorf("device %v exists after the end of the namespace", tap)
		}
	}
}

// Bug: the bond of a VM that recovery skipped stayed on its bridge after "clear
// namespace", also when one of its devices was gone.
func TestRecoverSkippedVMBond(t *testing.T) {
	for _, tc := range []struct {
		name  string
		vlan  string   // of the bond
		links []string // the devices that exist
		want  bool     // the port of the bond goes with the namespace
	}{
		{"all devices", "101", []string{"rect0", "rect1", "rect2"}, true},
		{"one device is gone", "101", []string{"rect1", "rect2"}, true},
		{"no device of the bond", "101", []string{"rect2"}, false},
		// Bug: the reader stopped at the alias, before the bonds
		{"alias that is gone", "gone", []string{"rect0", "rect1", "rect2"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := recTNamespace(t)
			o := vmTNewOVS(t)
			ring := vmcTLog(t, log.WARN)
			recTLinks(t, tc.links...)
			recTVM(t, ns, 7, map[string]string{
				"name":  "c1",
				"state": "RUNNING",
				"config": "vm config filesystem /rootfs\nvm config qemu no-such-qemu\n" +
					"vm config networks lo," + tc.vlan + " lo," + tc.vlan + " lo,101\nvm config bonds 0,1,active-backup\n",
				"taps":  "rect0\nrect1\nrect2",
				"bonds": "b0",
			})

			if err := recoverState(); err != nil {
				t.Fatal(err)
			}
			if got := vmTHasBond("lo", "b0"); got != tc.want {
				t.Errorf("the bridge has a record of the bond b0 = %v, want %v", got, tc.want)
			}
			if got := strings.Join(ring.Dump(), ""); strings.Contains(got, "unable to record") {
				t.Errorf("log = %q, want no failure to record", got)
			}

			o.calls(t)
			if err := DestroyNamespace(ns.Name); err != nil {
				t.Fatal(err)
			}
			got := o.calls(t)
			if del := strings.Contains(got, "del-port lo b0\n"); del != tc.want {
				t.Errorf("the end of the namespace deletes the port b0 = %v, want %v: commands %q", del, tc.want, got)
			}
			if want := "del-port lo rect2"; !strings.Contains(got, want) {
				t.Errorf("commands %q, want %q", got, want)
			}
		})
	}
}

// Bug: the port of a skipped container that exited after the recovery stayed on
// its bridge after "clear namespace".
func TestRecoverSkippedContainerExits(t *testing.T) {
	ns := recTNamespace(t)
	o := vmTNewOVS(t)
	recTLinks(t, "rect0")
	recTVM(t, ns, 7, map[string]string{
		"name":   "c1",
		"state":  "RUNNING",
		"config": "vm config filesystem /rootfs\nvm config qemu no-such-qemu\nvm config networks lo,101\n",
		"taps":   "rect0",
	})

	if err := recoverState(); err != nil {
		t.Fatal(err)
	}
	link, err := netlink.LinkByName("rect0")
	if err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkDel(link); err != nil {
		t.Fatal(err)
	}

	o.calls(t)
	polltest.Within(t, "end of the namespace", func() {
		if err := DestroyNamespace(ns.Name); err != nil {
			t.Error(err)
		}
	})
	if got, want := o.calls(t), "del-port lo rect0"; !strings.Contains(got, want) {
		t.Errorf("commands %q, want %q", got, want)
	}
	if got := bridges.NamespaceTaps(ns.Name); len(got) != 0 {
		t.Errorf("taps after the end of the namespace = %q, want none", got)
	}
}

// Bug: recovery recorded no tap of a skipped VM. The folder of the VM can also name
// a tap that a recovered VM, a newer skipped VM, or the host has now.
func TestRecoverSkippedVMOldTaps(t *testing.T) {
	const (
		container = "vm config filesystem /rootfs\n"
		nets      = "vm config qemu no-such-qemu\nvm config networks "
	)

	// the recovery reads the folders in the order of the links
	for name, link := range map[string]string{"old VM first": "0", "old VM last": "z"} {
		t.Run(name, func(t *testing.T) {
			ns := recTNamespace(t)
			o := vmTNewOVS(t)
			other := vmTOtherBridge(t)
			recTLinks(t, "rect0", "rect1", "rect2", "rect3")

			uuid := recTVM(t, ns, 7, map[string]string{
				"name":   "old",
				"state":  "RUNNING",
				"config": container + nets + "lo,101 lo,101 lo,101 lo,101\n",
				"taps":   "rect0\nrect1\nrect2\nrect3",
			})
			links := filepath.Join(*f_base, "namespaces", ns.Name)
			if err := os.Rename(filepath.Join(links, uuid), filepath.Join(links, link)); err != nil {
				t.Fatal(err)
			}
			recTVM(t, ns, 12, map[string]string{"name": "kvm", "state": "QUIT", "config": nets + "vmtbr1,102\n", "taps": "rect0"})
			recTVM(t, ns, 13, map[string]string{"name": "new", "state": "RUNNING", "config": container + nets + "vmtbr1,102\n", "taps": "rect1"})

			if err := vlans.Default.AddAlias("", "other//lan", 102); err != nil {
				t.Fatal(err)
			}
			hostTaps := "Bridge Tap VLAN Namespace\nvmtbr1 rect2 other//lan rec-test\n"
			if err := os.WriteFile(filepath.Join(*f_base, "taps"), []byte(hostTaps), 0o644); err != nil {
				t.Fatal(err)
			}

			if err := recoverState(); err != nil {
				t.Fatal(err)
			}

			want := []string{"rect3 of old on lo,101", "rect0 of kvm on vmtbr1,102", "rect1 of new on vmtbr1,102", "rect2 of  on vmtbr1,102"}
			if d := cmp.Diff(want, recTOwned(ns, o.br, other)); d != "" {
				t.Errorf("recorded taps (-want +got):\n%s", d)
			}
		})
	}
}

// Bug: the VM with the higher ID got a tap that two skipped VMs name. After a
// start with no recovery, the newer VM can have the lower ID.
func TestRecoverSkippedVMLowerID(t *testing.T) {
	const config = "vm config filesystem /rootfs\nvm config qemu no-such-qemu\nvm config networks lo,101\n"

	for name, tc := range map[string]struct {
		age         time.Duration // of the taps file of VM 5
		five, three []string
	}{
		"newer file":     {time.Hour, nil, []string{"rect0 of three on lo,101"}},
		"files are same": {0, []string{"rect0 of five on lo,101"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			ns := recTNamespace(t)
			other := GetOrCreateNamespace("rec-other")
			o := vmTNewOVS(t)
			recTLinks(t, "rect0")

			recTVM(t, ns, 5, map[string]string{"name": "five", "state": "RUNNING", "config": config, "taps": "rect0"})
			recTVM(t, other, 3, map[string]string{"name": "three", "state": "RUNNING", "config": config, "taps": "rect0"})

			now := time.Now()
			for id, age := range map[string]time.Duration{"3": 0, "5": tc.age} {
				if err := os.Chtimes(filepath.Join(*f_base, id, "taps"), now, now.Add(-age)); err != nil {
					t.Fatal(err)
				}
			}

			if err := recoverState(); err != nil {
				t.Fatal(err)
			}

			if d := cmp.Diff(tc.five, recTOwned(ns, o.br)); d != "" {
				t.Errorf("taps of VM 5 (-want +got):\n%s", d)
			}
			if d := cmp.Diff(tc.three, recTOwned(other, o.br)); d != "" {
				t.Errorf("taps of VM 3 (-want +got):\n%s", d)
			}
		})
	}
}

// Bug: recovery gave a skipped VM the tap that another VM has now on no bridge.
// The end of the namespace of the skipped VM then deleted the device of the other VM.
func TestRecoverSkippedVMDisconnectedTap(t *testing.T) {
	const (
		container = "vm config filesystem /rootfs\n"
		nets      = "vm config qemu no-such-qemu\nvm config networks "
		noBridge  = nets + ",00:00:00:00:00:0a\n"
	)

	ns := recTNamespace(t)
	other := GetOrCreateNamespace("rec-other")
	o := vmTNewOVS(t)
	recTLinks(t, "rect0", "rect1", "rect2", "rect3")

	recTVM(t, ns, 7, map[string]string{
		"name":   "old",
		"state":  "RUNNING",
		"config": container + nets + "lo,101 lo,101 lo,101 lo,101\n",
		"taps":   "rect0\nrect1\nrect2\nrect3",
	})
	recTVM(t, other, 12, map[string]string{"name": "kvm", "state": "QUIT", "config": noBridge, "taps": "rect0"})
	recTVM(t, other, 13, map[string]string{"name": "new", "state": "RUNNING", "config": container + noBridge, "taps": "rect1"})
	recTVM(t, other, 14, map[string]string{"name": "no-config", "state": "RUNNING", "taps": "rect2"})

	if err := recoverState(); err != nil {
		t.Fatal(err)
	}
	if got := vmcTIDs(other); !slices.Equal(got, []int{12}) {
		t.Errorf("VMs = %v, want 12", got)
	}
	if d := cmp.Diff([]string{"rect3 of old on lo,101"}, recTOwned(ns, o.br)); d != "" {
		t.Errorf("recorded taps (-want +got):\n%s", d)
	}

	if err := DestroyNamespace(ns.Name); err != nil {
		t.Fatal(err)
	}
	for tap, want := range map[string]bool{"rect0": true, "rect1": true, "rect2": true, "rect3": false} {
		if _, err := netlink.LinkByName(tap); (err == nil) != want {
			t.Errorf("device %v after the end of the namespace: %v, want it to exist = %v", tap, err, want)
		}
	}
}

// Bug: an old link to the folder of a newer VM gave the taps of that VM to the
// namespace of the link, also when the newer VM had an alias that is gone.
func TestRecoverSkippedVMOldLink(t *testing.T) {
	for alias, vlan := range map[string]int{"101": 101, "gone": UnknownVLAN} {
		t.Run(alias, func(t *testing.T) {
			ns := recTNamespace(t)
			other := GetOrCreateNamespace("rec-other")
			o := vmTNewOVS(t)
			recTLinks(t, "rect0")

			config := "vm config filesystem /rootfs\nvm config qemu no-such-qemu\nvm config networks lo," + alias + "\n"
			uuid := recTVM(t, other, 7, map[string]string{"name": "new", "state": "RUNNING", "taps": "rect0"})
			old := recTVM(t, ns, 7, map[string]string{"config": config + "vm config uuid " + uuid + "\n"})

			vms, err := recovery.RecoverVMs(*f_base)
			if err != nil {
				t.Fatal(err)
			}
			if len(vms[ns.Name]) != 1 || vms[ns.Name][0].UUID != old || len(vms[other.Name]) != 1 {
				t.Fatalf("saved VMs = %+v, want one in each namespace", vms)
			}
			if err := recoverVM(ns, vms[ns.Name][0]); err == nil || err.Error() != "its directory now belongs to vm "+uuid {
				t.Errorf("recoverVM of the old link = %v, want the UUID of the newer VM", err)
			}

			// recoverState reads the namespaces in a random order
			recordSkippedTaps(append(vms[ns.Name], vms[other.Name]...), map[string]bool{})

			if d := cmp.Diff([]string{fmt.Sprintf("rect0 of new on lo,%d", vlan)}, recTOwned(other, o.br)); d != "" {
				t.Errorf("recorded taps (-want +got):\n%s", d)
			}
			if got := recTOwned(ns, o.br); len(got) != 0 {
				t.Errorf("recorded taps of the older namespace = %v, want none", got)
			}
			if err := DestroyNamespace(ns.Name); err != nil {
				t.Fatal(err)
			}
			if _, err := netlink.LinkByName("rect0"); err != nil {
				t.Errorf("device of the newer VM after the end of the other namespace: %v", err)
			}
		})
	}
}

// Bug: a link of an older minimega to the folder of a newer VM recovered that VM
// in two namespaces, and "clear namespace" of the older one removed its folder.
func TestRecoverOldLink(t *testing.T) {
	old := recTNamespace(t)
	ns := GetOrCreateNamespace(old.Name + "-new")
	files := map[string]string{"name": "vm7", "config": "", "state": "QUIT"}
	recTVM(t, old, 7, files)
	uuid := recTVM(t, ns, 7, files)
	config := filepath.Join(*f_base, "7", "config")
	if err := os.WriteFile(config, []byte("vm config backchannel false\nvm config uuid "+uuid+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := recoverState(); err != nil {
		t.Fatal(err)
	}

	if got := recTKVM(t, ns, 7).GetUUID(); got != uuid {
		t.Errorf("UUID of the recovered VM = %v, want %v", got, uuid)
	}
	if len(old.VMs.m) != 0 {
		t.Errorf("VMs of the older namespace = %v, want none", old.VMs.m)
	}
}

// Bug: the port of a skipped VM stayed on a bridge that existed before minimega
// when minimega stopped.
func TestRecoverSkippedVMStop(t *testing.T) {
	ns := recTNamespace(t)
	testenv.RequirePrivileged(t)
	recTLinks(t, "rect0")

	calls := filepath.Join(t.TempDir(), "calls")
	nsTTool(t, "ovs-ofctl", "exit 0")
	nsTTool(t, "ovs-vsctl", `echo "$*" >> `+calls+`
case "$*" in add-br*) echo already exists; exit 1 ;; esac`)
	t.Cleanup(func() {
		if _, ok := bridges.Lookup("lo"); ok {
			bridges.DestroyBridge("lo")
		}
	})

	recTVM(t, ns, 7, map[string]string{
		"name":   "c1",
		"state":  "RUNNING",
		"config": "vm config filesystem /rootfs\nvm config qemu no-such-qemu\nvm config networks lo,101\n",
		"taps":   "rect0",
	})

	if err := recoverState(); err != nil {
		t.Fatal(err)
	}
	if err := bridgesDestroy(); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "del-port lo rect0") || strings.Contains(string(got), "del-br") {
		t.Errorf("commands %q, want del-port lo rect0 and no del-br", got)
	}
	if _, err := netlink.LinkByName("rect0"); err == nil {
		t.Error("the device rect0 exists after the stop")
	}
}

// Bug: "clear namespace" kept a recovered host tap of the namespace.
func TestClearNamespaceRecoveredHostTap(t *testing.T) {
	ns := recTNamespace(t)
	o := vmTNewOVS(t)

	if err := vlans.Default.AddAlias("", "rec-test//lan", 101); err != nil {
		t.Fatal(err)
	}
	hostTaps := "Bridge Tap VLAN Namespace\nlo rect0 rec-test//lan rec-test\nlo rect1 rec-test//lan rec-other\n"
	if err := os.WriteFile(filepath.Join(*f_base, "taps"), []byte(hostTaps), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := recoverState(); err != nil {
		t.Fatal(err)
	}

	o.calls(t)
	runCmdOK(t, ns, "clear namespace rec-test")

	if got := o.calls(t); !strings.Contains(got, "del-port lo rect0") || strings.Contains(got, "rect1") {
		t.Errorf("commands %q, want del-port lo rect0 and none for rect1", got)
	}
	if tap, err := bridges.FindTap("rect1"); err != nil || !tap.Host {
		t.Errorf("host tap of the other namespace = %+v, %v; want it on lo", tap, err)
	}
}

// Bug: recovery replaced a VM that the mesh launched before the recovery read
// its folder.
func TestRecoverKeepsLaunchedVM(t *testing.T) {
	ns := recTNamespace(t)
	ring := vmcTLog(t, log.INFO)

	launched := vmTKVM(t, 7, "vm-4")
	ns.VMs.m[7] = launched
	recTVM(t, ns, 7, map[string]string{"name": "vm-4", "config": "", "state": "RUNNING"})
	recTVM(t, ns, 8, map[string]string{"name": "old", "config": "", "state": "QUIT"})

	if err := recoverState(); err != nil {
		t.Fatal(err)
	}

	if ns.VMs.m[7] != VM(launched) || launched.GetState() != VM_RUNNING {
		t.Errorf("VM 7 = %p in the state %v, want %p and RUNNING", ns.VMs.m[7], launched.GetState(), launched)
	}
	if got := vmcTIDs(ns); !slices.Equal(got, []int{7, 8}) {
		t.Errorf("VMs = %v, want 7 and 8", got)
	}
	if got, want := strings.Join(ring.Dump(), ""), "vm 7 is already in namespace rec-test"; !strings.Contains(got, want) {
		t.Errorf("log = %q, want %q", got, want)
	}
	if got := ns.vmID.Next(); got != 0 {
		t.Errorf("next name = vm-%v, want vm-0", got)
	}
}

func TestRecoverRunningVM(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  VMState
	}{
		{"running", map[string]string{"config": "", "state": "RUNNING"}, VM_RUNNING},
		{"paused", map[string]string{"config": "vm config backchannel false\n", "state": "PAUSED"}, VM_PAUSED},
		// Bug: a VM with a QEMU and no start had no connection to QMP, so its start failed.
		{"not started", map[string]string{"config": "vm config backchannel false\n"}, VM_BUILDING},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := recTNamespace(t)
			tc.files["name"] = "vm7"
			uuid := recTVM(t, ns, 7, tc.files)
			pid := recTQEMU(t, 7, uuid).Process.Pid
			f := recTQMP(t, filepath.Join(*f_base, "7", "qmp"), nil)

			var dialed <-chan error
			if tc.want == VM_RUNNING {
				dialed = recTSerial(t, filepath.Join(*f_base, "7", "cc"))
			}

			if err := recoverState(); err != nil {
				t.Fatal(err)
			}
			if dialed != nil {
				polltest.Within(t, "dial of cc", func() {
					if err := <-dialed; err != nil {
						t.Errorf("dial of cc: %v", err)
					}
				})
			}

			vm := recTKVM(t, ns, 7)
			if vm.GetState() != tc.want || vm.GetPID() != pid || vm.GetName() != "vm7" {
				t.Errorf("VM %q has state %v and PID %v, want vm7, %v, and %v", vm.GetName(), vm.GetState(), vm.GetPID(), tc.want, pid)
			}

			stops := 0
			if tc.want == VM_RUNNING {
				stops = 1
				if err := vm.Stop(); err != nil {
					t.Fatal(err)
				}
			}
			if err := vm.Start(); err != nil {
				t.Fatal(err)
			}
			if vm.GetState() != VM_RUNNING {
				t.Errorf("state after the start = %v, want RUNNING", vm.GetState())
			}
			if stop, cont := len(f.executed("stop")), len(f.executed("cont")); stop != stops || cont != 1 {
				t.Errorf("QMP got stop %v times and cont %v times, want %v and 1", stop, cont, stops)
			}

			polltest.Within(t, "kill", func() {
				if err := vm.Kill(); err != nil {
					t.Error(err)
				}
			})
			if vm.GetState() != VM_QUIT {
				t.Errorf("state after the kill = %v, want QUIT", vm.GetState())
			}
			recTShimClosed(t, vm)
		})
	}
}

// Bug: a recovered VM started with the base image as its disk, and wrote to it.
func TestRecoverSnapshotDisks(t *testing.T) {
	for _, tc := range []struct {
		name     string
		snapshot bool
		want     []string // the file of each disk that QEMU gets
	}{
		{"snapshot", true, []string{"7/disk-0.qcow2", "7/disk-1.qcow2"}},
		{"no snapshot", false, []string{"a.qcow2", "b.qcow2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := recTNamespace(t)
			seamTQemuImg(t)

			qemu := filepath.Join(t.TempDir(), "qemu")
			if err := os.WriteFile(qemu, []byte("#!/bin/sh\n"+seamTArgsScript+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			in := func(name string) string { return filepath.Join(*f_base, name) }
			recTVM(t, ns, 7, map[string]string{
				"name":  "vm7",
				"state": "QUIT",
				"config": "vm config backchannel false\nvm config snapshot " + strconv.FormatBool(tc.snapshot) +
					"\nvm config qemu " + qemu + "\nvm config disks " + in("a.qcow2") + " " + in("b.qcow2") + "\n",
				"disk-0.qcow2": "changes of the guest", // the VM has no snapshot of its second disk
			})
			for _, base := range []string{"a.qcow2", "b.qcow2"} {
				if err := os.WriteFile(in(base), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			recTQMP(t, in("7/qmp"), nil)

			if err := recoverState(); err != nil {
				t.Fatal(err)
			}
			vm := recTKVM(t, ns, 7)
			if err := vm.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := vm.Kill(); err != nil {
					t.Error(err)
				}
			})

			args := seamTArgs(t, qemu)
			if n := strings.Count(args, "media=disk"); n != len(tc.want) {
				t.Errorf("QEMU arguments %q have %v disks, want %v", args, n, len(tc.want))
			}
			for _, disk := range tc.want {
				if !strings.Contains(args, "file="+in(disk)+",") {
					t.Errorf("QEMU arguments %q, want the disk %v", args, disk)
				}
			}
			if got, err := os.ReadFile(in("7/disk-0.qcow2")); err != nil || string(got) != "changes of the guest" {
				t.Errorf("snapshot after the start: %q, %v, want no change", got, err)
			}
		})
	}
}

// Bug: the kill of a recovered VM with a QEMU and no start waited forever.
func TestRecoverKillNotStartedVM(t *testing.T) {
	ns := recTNamespace(t)
	uuid := recTVM(t, ns, 7, map[string]string{"name": "vm7", "config": "vm config backchannel false\n"})
	recTQEMU(t, 7, uuid)
	recTQMP(t, filepath.Join(*f_base, "7", "qmp"), nil)

	if err := recoverState(); err != nil {
		t.Fatal(err)
	}

	vm := recTKVM(t, ns, 7)
	polltest.Within(t, "kill", func() {
		if err := vm.Kill(); err != nil {
			t.Error(err)
		}
	})
	if vm.GetState() != VM_QUIT {
		t.Errorf("state after the kill = %v, want QUIT", vm.GetState())
	}
}

// Bug: recovery wrote the map of VMs with no lock while commands from the mesh read it.
func TestRecoverWhileCommandsRun(t *testing.T) {
	const n = 50

	ns := recTNamespace(t)
	for i := range n {
		recTVM(t, ns, i+1, map[string]string{"name": "x" + strconv.Itoa(i), "config": "", "state": "QUIT"})
	}

	recovered := make(chan error, 1)
	go func() { recovered <- recoverState() }()

	for running := true; running; {
		runCmdOK(t, ns, "vm info summary")

		select {
		case err := <-recovered:
			if err != nil {
				t.Fatal(err)
			}
			running = false
		default:
		}
	}

	if got := len(ns.VMs.m); got != n {
		t.Errorf("recovered %v VMs, want %v", got, n)
	}
}

// Bug: a launch from the mesh took the ID and the folder of a VM that recovery had not reached yet.
func TestMeshageStartReservesVMIDs(t *testing.T) {
	recTNamespace(t)

	old, base := *f_recover, *f_base
	t.Cleanup(func() { *f_recover, *f_base = old, base })

	if err := os.Mkdir(filepath.Join(base, "12"), 0o755); err != nil {
		t.Fatal(err)
	}

	// the IP is not valid, so meshageStart returns before it starts a node
	start := func(want string) {
		t.Helper()
		if err := meshageStart("host", "minimega", 0, 10, "not-an-ip", 9000); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("meshageStart() = %v, want %q", err, want)
		}
	}

	*f_recover = false
	start("invalid broadcast IP not-an-ip")
	if got := vmID.Next(); got != 0 {
		t.Errorf("next ID with no recovery = %v, want 0", got)
	}

	*f_recover = true
	start("invalid broadcast IP not-an-ip")
	if got := vmID.Next(); got != 13 {
		t.Errorf("next ID = %v, want 13", got)
	}

	*f_base = filepath.Join(base, "file")
	if err := os.WriteFile(*f_base, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	start("unable to reserve the IDs of previous vms: ")
}

// Bug: after a recovery, a launch with no name got the name of a recovered VM.
func TestRecoverReservesVMNames(t *testing.T) {
	ns := recTNamespace(t)
	for id, name := range map[int]string{1: "vm-2", 2: "9", 3: "vm-x", 4: "vm-1"} {
		recTVM(t, ns, id, map[string]string{"name": name, "config": "", "state": "QUIT"})
	}
	// recovery skips this VM, but its folder keeps its name
	recTVM(t, ns, 5, map[string]string{"name": "vm-4"})

	if err := recoverState(); err != nil {
		t.Fatal(err)
	}
	if got := ns.vmID.Next(); got != 5 {
		t.Errorf("next name = vm-%v, want vm-5", got)
	}
}

// recTBridge makes lo a bridge, with Open vSwitch commands that do nothing.
func recTBridge(t *testing.T) *bridge.Bridge {
	t.Helper()
	testenv.RequirePrivileged(t)

	nsTTool(t, "ovs-vsctl", "exit 0")
	nsTTool(t, "ovs-ofctl", "exit 0")

	br, err := bridges.Get("lo")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := bridges.DestroyBridge("lo"); err != nil {
			t.Errorf("destroy the bridge: %v", err)
		}
	})

	return br
}

// Bug: a saved bond of an interface that does not exist made recovery panic.
func TestRecoverBondNoInterface(t *testing.T) {
	ring := vmcTLog(t, log.ERROR)

	vm, err := recoverTBonds(t, "0,1,active-backup", "b0")
	if err != nil || vm == nil {
		t.Fatalf("recover = %v, %v; want VM 7", vm, err)
	}
	if got, want := strings.Join(ring.Dump(), ""), "unable to recover bond b0 of vm 7: no such interface 0"; !strings.Contains(got, want) {
		t.Errorf("log = %q, want %q", got, want)
	}
}

// Bug: recovery dropped the error of a bond that it could not recover.
func TestRecoverBondErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		root bool
		nets NetConfigs
		want string
	}{
		{"tap is not on the bridge", true, NetConfigs{{Tap: "gone"}, {Tap: "rect1"}}, "tap gone isn't known on bridge lo"},
		{"no interface", false, NetConfigs{{Tap: "rect0"}}, "no such interface 1"},
		{"no bridge", false, NetConfigs{{Tap: "rect0"}, {Tap: "rect1"}}, "unable to get bridge lo: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recTNamespace(t)
			if tc.root {
				br := recTBridge(t)
				for _, tap := range []string{"rect0", "rect1"} {
					// a host tap has no device of its own to delete
					if err := br.RecoverTap(tap, "", 100, true); err != nil {
						t.Fatal(err)
					}
				}
			}

			b := &BondConfig{Name: "b0", Bridge: "lo", Interfaces: []int{0, 1}}
			if err := recoverBond(b, tc.nets); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("recoverBond() = %v, want %q", err, tc.want)
			}
			if b.Created {
				t.Error("the bond that failed is marked as created")
			}
		})
	}
}

// Bug: a recovered VM made its bonds again at its next start, which failed.
func TestRecoveredBondIsCreated(t *testing.T) {
	ns := recTNamespace(t)
	recTBridge(t)
	recTVM(t, ns, 7, map[string]string{
		"name":   "vm7",
		"state":  "QUIT",
		"config": "vm config qemu no-such-qemu\nvm config networks lo,100 lo,100\nvm config bonds 0,1,active-backup\n",
		"taps":   "rect0\nrect1",
		"bonds":  "b0",
	})

	if err := recoverState(); err != nil {
		t.Fatal(err)
	}

	vm := recTKVM(t, ns, 7)
	if len(vm.Bonds) != 1 || !vm.Bonds[0].Created {
		t.Fatalf("bonds = %+v, want one bond that is created", vm.Bonds)
	}
	if err := vm.createBonds(); err != nil {
		t.Errorf("createBonds() = %v", err)
	}
}

// Bug: recovery put the tap of a disconnected interface on the default bridge.
func TestRecoverDisconnectedNetwork(t *testing.T) {
	const disconnected = "vm config qemu no-such-qemu\nvm config networks ,00:00:00:00:00:0a"

	for _, tc := range []struct {
		name    string
		root    bool
		config  string
		taps    string
		bridges []string
	}{
		{"alone", false, disconnected + "\n", "rect0", nil},
		{"with a connected interface", true, disconnected + " lo,100\n", "rect0\nrect1", []string{"lo"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := recTNamespace(t)
			before := bridges.Names()
			if tc.root {
				recTBridge(t)
			}
			recTVM(t, ns, 7, map[string]string{"name": "vm7", "state": "QUIT", "config": tc.config, "taps": tc.taps})

			if err := recoverState(); err != nil {
				t.Fatal(err)
			}

			nets := recTKVM(t, ns, 7).Networks
			if nets[0].VLAN != DisconnectedVLAN || nets[0].Tap != "rect0" {
				t.Errorf("interface 0 has VLAN %v and tap %q, want %v and rect0", nets[0].VLAN, nets[0].Tap, DisconnectedVLAN)
			}
			if tap, err := bridges.FindTap("rect0"); err == nil {
				t.Errorf("the disconnected tap is on bridge %v", tap.Bridge)
			}
			if tc.root {
				if tap, err := bridges.FindTap("rect1"); err != nil || tap.Bridge != "lo" || tap.VLAN != 100 || tap.Owner != "vm7" {
					t.Errorf("connected tap = %+v, %v; want VLAN 100 of vm7 on lo", tap, err)
				}
			}
			got, want := bridges.Names(), append(before, tc.bridges...)
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("bridges = %q, want %q", got, want)
			}
		})
	}
}

func TestRecoverStateErrors(t *testing.T) {
	for _, tc := range []struct{ file, want string }{
		{"vlans", "unable to recover VLANs: "},
		{"taps", "unable to recover host taps: "},
		{"namespaces", "unable to recover previous vms: "},
	} {
		t.Run(tc.file, func(t *testing.T) {
			recTNamespace(t)

			// a link to itself cannot be read
			path := filepath.Join(*f_base, tc.file)
			if err := os.Symlink(path, path); err != nil {
				t.Fatal(err)
			}
			// the clean-up of the namespace writes the files
			t.Cleanup(func() { os.Remove(path) })

			if err := recoverState(); err == nil || !strings.HasPrefix(err.Error(), tc.want) {
				t.Errorf("recoverState() = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestSaveRecoveredBondsError(t *testing.T) {
	recTNamespace(t)

	dir := filepath.Join(*f_base, "7")
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bonds"), []byte("b0\nb1"), 0o644); err != nil {
		t.Fatal(err)
	}

	vm, err := NewKVM("vm7", "rec-test", NewVMConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := vm.Recover("7", 0); err != nil {
		t.Fatal(err)
	}
	vm.Bonds = BondConfigs{{Name: "b1"}}

	if err := saveRecoveredBonds(vm); !errors.Is(err, syscall.EISDIR) {
		t.Errorf("saveRecoveredBonds() with a folder as the configuration = %v, want %v", err, syscall.EISDIR)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "bonds")); err != nil || string(got) != "b0\nb1" {
		t.Errorf("bonds file = %q, %v; want no change", got, err)
	}
}

// netTPorts makes the fake Open vSwitch o list a port for each tap of ports, with a
// tag as ovs-vsctl prints it, and the bond b0 of bond with the tag 150.
func netTPorts(t *testing.T, o *vmTOVS, ports map[string]string, bond ...string) {
	t.Helper()

	var ifaces, rows, members []string
	for tap, tag := range ports {
		ifaces = append(ifaces, fmt.Sprintf(`[["uuid","u-%v"],"%v"]`, tap, tap))
		rows = append(rows, fmt.Sprintf(`[["uuid","u-%v"],%v]`, tap, tag))
	}
	for _, tap := range bond {
		ifaces = append(ifaces, fmt.Sprintf(`[["uuid","u-%v"],"%v"]`, tap, tap))
		members = append(members, fmt.Sprintf(`["uuid","u-%v"]`, tap))
	}
	if len(bond) > 0 {
		rows = append(rows, fmt.Sprintf(`[["set",[%v]],150]`, strings.Join(members, ",")))
	}

	nsTTool(t, "ovs-vsctl", `echo "$*" >> `+o.log+`
case "$*" in
*"list Interface") echo '{"headings":["_uuid","name"],"data":[`+strings.Join(ifaces, ",")+`]}' ;;
*"list Port") echo '{"headings":["interfaces","tag"],"data":[`+strings.Join(rows, ",")+`]}' ;;
esac`)
}

// Bug: -recover skipped a VM whose alias went away under an older minimega, which
// did not change the configuration of the VM.
func TestRecoverVMPortVLAN(t *testing.T) {
	const none = `["set",[]]`
	nic := func(alias string, vlan, tap int) NetConfig {
		return NetConfig{Alias: alias, VLAN: vlan, Bridge: "lo", Tap: fmt.Sprintf("rect%d", tap), Driver: DefaultKVMDriver}
	}

	for _, tc := range []struct {
		name, nets string
		taps       string // two taps when it is empty
		ports      map[string]string
		bond       []string
		want       NetConfigs
		black      []int
		err        string // with no recovery of the VM
	}{
		{name: "VLAN with no alias", nets: "lo,gone lo,lan", ports: map[string]string{"rect0": "150", "rect1": "101"},
			want: NetConfigs{nic("150", 150, 0), nic("lan", 101, 1)}, black: []int{150}},
		{name: "VLAN with a new alias", nets: "lo,gone lo,gone", ports: map[string]string{"rect0": "102", "rect1": "101"},
			want: NetConfigs{nic("other//lan", 102, 0), nic("lan", 101, 1)}, black: []int{}},
		{name: "no tag", nets: "lo,gone", ports: map[string]string{"rect0": none}, want: NetConfigs{nic("0", 0, 0)}, black: []int{0}},
		{name: "bond", nets: "lo,gone lo,lan\nvm config bonds 0,1,active-backup", bond: []string{"rect0", "rect1"},
			want: NetConfigs{nic("150", 150, 0), nic("lan", 101, 1)}, black: []int{150}},
		{name: "port is gone", nets: "lo,gone lo,gone", ports: map[string]string{"rect1": "150"}, black: []int{150},
			err: `invalid VLAN "gone": unallocated: no port "rect0" in Open vSwitch`},
		{name: "short taps", nets: "lo,gone lo,gone", taps: "rect0", ports: map[string]string{"rect0": "150"}, black: []int{150},
			err: `invalid VLAN "gone": unallocated: mismatch between tap and interface count`},
		{name: "other error", nets: "lo,lan other,lan\nvm config bonds 0,1,active-backup", ports: map[string]string{"rect0": "101", "rect1": "101"},
			err: "unable to read config: interfaces being bonded are not on the same bridge"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := recTNamespace(t)
			o := vmTNewOVS(t)
			vmTVLANs(t)
			netTPorts(t, o, tc.ports, tc.bond...)
			if err := os.WriteFile(filepath.Join(*f_base, "vlans"), []byte("Alias VLAN\nrec-test//lan 101\nother//lan 102\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			files := map[string]string{"name": "vm7", "state": "QUIT", "taps": "rect0\nrect1",
				"config": "vm config qemu no-such-qemu\nvm config networks " + tc.nets + "\n"}
			if len(tc.bond) > 0 {
				files["bonds"] = "b0\n"
			}
			if tc.taps != "" {
				files["taps"] = tc.taps
			}
			recTVM(t, ns, 7, files)

			logs := nsTLog(t, log.WARN)
			if err := recoverState(); err != nil {
				t.Fatal(err)
			}
			if got := vlans.GetBlacklist(); !slices.Equal(got, tc.black) {
				t.Errorf("blacklist = %v, want %v", got, tc.black)
			}
			if tc.err != "" {
				if got := logs.String(); len(vmcTIDs(ns)) != 0 || !strings.Contains(got, tc.err) {
					t.Errorf("VMs = %v and log %q, want none and %q", vmcTIDs(ns), got, tc.err)
				}
				return
			}

			vm := recTKVM(t, ns, 7)
			if d := cmp.Diff(tc.want, vm.Networks, cmpopts.IgnoreFields(NetConfig{}, "MAC", "GeneratedMAC")); d != "" {
				t.Errorf("networks (-want +got):\n%s", d)
			}
			if len(tc.bond) > 0 && (len(vm.Bonds) != 1 || vm.Bonds[0].VLAN != 150) {
				t.Errorf("bonds = %+v, want one on VLAN 150", vm.Bonds)
			}
			var tags []string
			for _, nic := range tc.want {
				tags = append(tags, fmt.Sprintf("%v of vm7 on lo,%v", nic.Tap, nic.VLAN))
			}
			if d := cmp.Diff(tags, recTOwned(ns, o.br)); d != "" {
				t.Errorf("recorded taps (-want +got):\n%s", d)
			}

			// a new alias with the old name must not change the VLAN at the next recovery
			if _, _, err := vlans.Allocate(ns.Name, "gone"); err != nil {
				t.Fatal(err)
			}
			cfg, err := readSavedConfig(ns, "7")
			if err != nil || len(cfg.Networks) != len(tc.want) || cfg.Networks[0].VLAN != tc.want[0].VLAN {
				t.Errorf("saved networks = %+v, %v, want the VLAN %v", cfg.Networks, err, tc.want[0].VLAN)
			}
		})
	}
}

// The port of a skipped container shows its VLAN too.
func TestRecoverSkippedVMPortVLAN(t *testing.T) {
	ns := recTNamespace(t)
	o := vmTNewOVS(t)
	vmTVLANs(t)
	recTLinks(t, "rect0", "rect1")
	netTPorts(t, o, map[string]string{"rect0": "150"})
	recTVM(t, ns, 7, map[string]string{"name": "c1", "state": "RUNNING", "taps": "rect0\nrect1",
		"config": "vm config filesystem /rootfs\nvm config qemu no-such-qemu\nvm config networks lo,gone lo,gone\n"})

	if err := recoverState(); err != nil {
		t.Fatal(err)
	}
	if d := cmp.Diff([]string{"rect0 of c1 on lo,150", "rect1 of c1 on lo,-2"}, recTOwned(ns, o.br)); d != "" {
		t.Errorf("recorded taps (-want +got):\n%s", d)
	}
	if got := vlans.GetBlacklist(); !slices.Equal(got, []int{150}) {
		t.Errorf("blacklist = %v, want 150", got)
	}
}
