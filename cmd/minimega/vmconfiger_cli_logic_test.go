// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"pgregory.net/rapid"
)

// vmcTFakeQEMU writes a QEMU that knows one machine, one CPU, and one NIC.
// internal/qemu caches by path, so each test needs its own.
func vmcTFakeQEMU(t *testing.T) string {
	t.Helper()

	p := filepath.Join(t.TempDir(), "qemu")
	script := `#!/bin/sh
case "$*" in
"-M help") printf 'Supported machines are:\nmach1 a machine\n' ;;
*"-cpu help") printf 'Available CPUs:\n  cpu1\n' ;;
*"-device help") printf 'Network devices:\nname "e1000", bus PCI\n' ;;
*) exit 1 ;;
esac
`
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	return p
}

// vmcTConfigOpts compares VMConfigs. A nil list and an empty list are equal.
var vmcTConfigOpts = cmp.Options{
	cmpopts.EquateEmpty(),
	cmp.AllowUnexported(KVMConfig{}, qemuOverride{}),
}

// vmcTWrite returns the written form of c.
func vmcTWrite(t rapid.TB, c VMConfig) []byte {
	t.Helper()

	var b bytes.Buffer
	if err := c.WriteConfig(&b); err != nil {
		t.Fatal(err)
	}

	return b.Bytes()
}

// vmcTRead reads a written config into a new VMConfig.
func vmcTRead(t testing.TB, b []byte) VMConfig {
	t.Helper()

	c := NewVMConfig()
	if err := c.ReadConfig(bytes.NewReader(b), "vmc-test"); err != nil {
		t.Fatalf("%v\nread from:\n%s", err, b)
	}

	return c
}

// Bug: a line with no value, which WriteConfig writes for an empty value, ended minimega.
func TestReadConfigEmptyValue(t *testing.T) {
	for _, tc := range []struct {
		cmd string
		get func(c *VMConfig) string
	}{
		{`vm config vga ""`, func(c *VMConfig) string { return c.Vga }},
		{`vm config uuid " "`, func(c *VMConfig) string { return c.UUID }},
		{`vm config colocate " "`, func(c *VMConfig) string { return c.Colocate }},
		{`vm config hostname " "`, func(c *VMConfig) string { return c.Hostname }},
		{`vm config android-avd " "`, func(c *VMConfig) string { return c.AVDName }},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			ns := vmcTNamespace(t)
			runCmdOK(t, ns, tc.cmd)

			got := vmcTRead(t, vmcTWrite(t, ns.vmConfig))
			if v := tc.get(&got); v != "" {
				t.Errorf("read back %q, want an empty value", v)
			}
		})
	}

	for _, line := range []string{"vm config", "vm configfoo"} {
		t.Run(line, func(t *testing.T) {
			got := vmcTRead(t, []byte(line+"\nvm config memory 7\n"))

			want := NewVMConfig()
			want.Memory = 7
			if d := cmp.Diff(want, got, vmcTConfigOpts); d != "" {
				t.Errorf("config (-want +got):\n%s", d)
			}
		})
	}
}

// Bug: -recover failed on an override with an empty match or replacement.
func TestQemuOverrideEmptyValue(t *testing.T) {
	for _, tc := range []struct {
		args string
		want qemuOverride // after the read
	}{
		{`-nodefaults ""`, qemuOverride{"-nodefaults", ""}},
		{`-nodefaults " "`, qemuOverride{"-nodefaults", ""}},
		{`"" x`, qemuOverride{"", "x"}},
		{`"" ""`, qemuOverride{"", ""}},
		{`'""' x`, qemuOverride{`""`, "x"}},
		{`x '""'`, qemuOverride{"x", `""`}},
	} {
		t.Run(tc.args, func(t *testing.T) {
			ns := vmcTNamespace(t)
			runCmdOK(t, ns, "vm config qemu-override "+tc.args)

			written := vmcTWrite(t, ns.vmConfig)
			want := QemuOverrides{tc.want}
			if got := vmcTRead(t, written).QemuOverride; !slices.Equal(got, want) {
				t.Errorf("read back %q, want %q", got, want)
			}

			// ns save writes the same line, which minimega runs as a command
			runCmdOK(t, ns, "clear vm config qemu-override")
			for _, line := range strings.Split(string(written), "\n") {
				if strings.HasPrefix(line, "vm config qemu-override") {
					runCmdOK(t, ns, line)
				}
			}
			if got := ns.vmConfig.QemuOverride; !slices.Equal(got, want) {
				t.Errorf("the written command gives %q, want %q", got, want)
			}
		})
	}
}
