// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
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
	if _, err := io.WriteString(c, `{"return":{}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	if err := <-recovered; err != nil {
		t.Fatal(err)
	}

	vm := recTKVM(t, ns, 7)
	polltest.Until(t, "state QUIT", func() bool { return vm.GetState() == VM_QUIT })
	recTShimClosed(t, vm)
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
