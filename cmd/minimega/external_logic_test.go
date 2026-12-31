// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// sysTTools makes PATH a folder that has only the external dependencies, each a
// script. The returned function replaces one of them, or removes it for "".
func sysTTools(t *testing.T) (set func(name, script string)) {
	t.Helper()

	dir := t.TempDir()
	t.Setenv("PATH", dir)
	set = func(name, script string) {
		t.Helper()

		path := filepath.Join(dir, name)
		if script == "" {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			return
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name := range externalDependencies {
		set(name, "echo kvm version 99.0 99.0")
	}

	return set
}

func TestCheckCommand(t *testing.T) {
	ns := nsTNew(t, "sys-check")

	for _, tc := range []struct{ name, tool, script, want string }{
		{"all is there", "", "", ""},
		{"missing", "taskset", "", `exec: "taskset": executable file not found in $PATH`},
		{"dnsmasq fails", "dnsmasq", "exit 2", "check dnsmasq version failed: exit status 2"},
		{"dnsmasq short", "dnsmasq", "echo Dnsmasq", "cannot parse dnsmasq version: Dnsmasq\n"},
		{"dnsmasq old", "dnsmasq", "echo Dnsmasq version 2.72 Copyright", "dnsmasq version does not meet minimum: 2.72 < 2.73"},
		{"ovs fails", "ovs-vsctl", "exit 2", "check ovs version failed: exit status 2\nopenvswitch does not appear to be running"},
		{"ovs short", "ovs-vsctl", "echo a b c", "cannot parse ovs version: a b c\n"},
		{"ovs old", "ovs-vsctl", "echo 'ovs-vsctl (Open vSwitch) 1.10.3'", "ovs-vsctl version does not meet minimum: 1.10.3 < 1.11"},
		{"ovs does not run", "ovs-vsctl", `[ "$1" = -V ] && echo a b c 3.5.0 && exit; exit 1`, "openvswitch does not appear to be running"},
		{"no ovs", "ovs-vsctl", "", `exec: "ovs-vsctl": executable file not found in $PATH`},
		{"no qemu", "kvm", "", `exec: "kvm": executable file not found in $PATH`},
		{"qemu fails", "kvm", "exit 2", "check qemu version failed: exit status 2"},
		{"qemu old", "kvm", "echo QEMU emulator version 1.5.3", "qemu version does not meet minimum: 1.5.3 < 1.6"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := sysTTools(t)
			if tc.tool != "" {
				set(tc.tool, tc.script)
			}
			if got := runCmd(t, ns, "check")[0].Error; got != tc.want {
				t.Errorf("check = %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("kernel", func(t *testing.T) {
		old := MIN_KERNEL
		t.Cleanup(func() { MIN_KERNEL = old })
		MIN_KERNEL = []int{999}
		sysTTools(t)
		if got, want := runCmdErr(t, ns, "check"), "kernel version does not meet minimum: "; !strings.HasPrefix(got, want) {
			t.Errorf("check = %q, want %q", got, want)
		}
	})

	// Bug: check showed only the first problem.
	t.Run("all problems", func(t *testing.T) {
		old := MIN_KERNEL
		t.Cleanup(func() { MIN_KERNEL = old })
		MIN_KERNEL = []int{999}
		set := sysTTools(t)
		set("taskset", "")
		set("cp", "")
		set("dnsmasq", "")
		set("ovs-vsctl", "echo a b c 1.0; exit $((1 - $#))")
		set("kvm", "echo QEMU emulator version 1.5.3")
		want := `exec: "cp": executable file not found in $PATH
exec: "dnsmasq": executable file not found in $PATH
exec: "taskset": executable file not found in $PATH
ovs-vsctl version does not meet minimum: 1.0 < 1.11
openvswitch does not appear to be running
qemu version does not meet minimum: 1.5.3 < 1.6`
		kernel, got, _ := strings.Cut(runCmdErr(t, ns, "check"), "\n")
		if diff := cmp.Diff(want, got); diff != "" || !strings.HasPrefix(kernel, "kernel version does not meet minimum: ") {
			t.Errorf("kernel %q, the rest (-want +got):\n%s", kernel, diff)
		}
	})

	t.Run("no kvm module", func(t *testing.T) {
		set := sysTTools(t)
		logs := nsTLog(t, log.WARN)
		for _, tc := range []struct{ script, want string }{
			{"echo kvm_intel 1 0", ""},
			{"echo ext4 1 0", "no kvm module detected, is virtualization enabled?"},
			{"exit 1", "unable to check lsmod for kvm: exit status 1"},
		} {
			set("lsmod", tc.script)
			runCmdOK(t, ns, "check")
			if got := logs.String(); !strings.Contains(got, tc.want) || tc.want == "" && got != "" {
				t.Errorf("lsmod %q: log %q, want %q", tc.script, got, tc.want)
			}
		}
	})
}

func TestCheckQemuChardev(t *testing.T) {
	set := sysTTools(t)
	for _, tc := range []struct{ script, want string }{
		{"echo Available chardev backend types:; echo '  qemu-vdagent'; echo '  pty'", ""},
		{"echo '  qemu-vdagent-x'", "qemu does not have required chardev: qemu-vdagent"},
		{"exit 1", "check qemu chardev failed: exit status 1"},
	} {
		set("kvm", tc.script)
		err := checkQemuChardev("qemu-vdagent")
		if (err == nil) != (tc.want == "") || err != nil && err.Error() != tc.want {
			t.Errorf("%q: %v, want %q", tc.script, err, tc.want)
		}
	}
}

func TestProcessWrapperNoArgs(t *testing.T) {
	if _, err := processWrapper(); err == nil {
		t.Error("no error for no arguments")
	}
}
