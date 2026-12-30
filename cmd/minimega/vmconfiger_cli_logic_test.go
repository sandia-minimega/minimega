// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// vmcTFields has a row for each "vm config" field with one value or a list.
// FILES is the files folder.
var vmcTFields = []struct {
	name, def  string // def is what the default shows
	set, shown string // shown is what set shows
	bad, err   string // a value that the field refuses, and a part of the error
}{
	{"uuid", "", "u-1", "u-1", "", ""},
	{"vcpus", "1", "3", "3", "x", "invalid syntax"},
	{"memory", "2048", "512", "512", "-1", "invalid syntax"},
	{"snapshot", "true", "false", "false", "", ""},
	{"schedule", "", "localhost", "localhost", "nosuch", "host is not in namespace: nosuch"},
	{"colocate", "", "vm9", "vm9", "", ""},
	{"coschedule", "-1", "2", "2", "-2", "invalid coschedule limit: -2 (must be >= -1)"},
	{"backchannel", "true", "false", "false", "", ""},
	{"networks", "[]", "100 br1,200,00:11:22:33:44:55", "[100 br1,200,00:11:22:33:44:55]", "a,b,c,d,e,f", "malformed netspec"},
	{"bonds", "[]", "0,1,active-backup,off", "[0,1,active-backup,off]", "0,1", "malformed bondspec"},
	{"qemu", "kvm", "/bin/q", "/bin/q", "", ""},
	{"kernel", "", "k", "FILES/k", "", ""},
	{"initrd", "", "i", "FILES/i", "", ""},
	{"cdrom", "", "c", "FILES/c", "", ""},
	{"state", "", "s", "FILES/s", "", ""},
	{"migrate", "", "m", "FILES/m", "", ""},
	{"cpu", "host", "cpu1", "cpu1", "cpu9", "invalid QEMU CPU"},
	{"sockets", "0", "2", "2", "x", "invalid syntax"},
	{"cores", "0", "2", "2", "x", "invalid syntax"},
	{"threads", "0", "2", "2", "x", "invalid syntax"},
	{"machine", "", "mach1", "mach1", "mach9", "invalid QEMU machine"},
	{"baremetal", "false", "true", "true", "", ""},
	{"baremetal-network-driver", "", "lan9118", "lan9118", "", ""},
	{"serial-ports", "0", "2", "2", "x", "invalid syntax"},
	{"virtio-ports", "", "a,b", "a,b", "", ""},
	{"vga", "std", "cirrus", "cirrus", "", ""},
	{"append", "", `quiet "x y"`, "[quiet x y]", "", ""},
	{"disks", "[]", "d1 /d2,virtio,none", "[FILES/d1 /d2,virtio,none]", "/d,x", "malformed diskspec"},
	{"usb-use-xhci", "true", "false", "false", "", ""},
	{"tpm-socket", "", "/t", "/t", "", ""},
	{"bidirectional-copy-paste", "false", "true", "true", "", ""},
	{"qemu-append", "", `-k "en us"`, "[-k en us]", "", ""},
	{"filesystem", "", "fs", "FILES/fs", "", ""},
	{"hostname", "", "h", "h", "", ""},
	{"init", "[/init]", "/sbin/init 3", "[/sbin/init 3]", "", ""},
	{"preinit", "", "/p", "/p", "", ""},
	{"fifos", "0", "2", "2", "x", "invalid syntax"},
	{"android-sdk", "", "/sdk", "/sdk", "", ""},
	{"android-emulator", "", "emu", "emu", "", ""},
	{"android-adb", "", "adb", "adb", "", ""},
	{"android-avd", "", "avd", "avd", "", ""},
	{"android-avd-dir", "", "/avd", "/avd", "", ""},
	{"android-no-window", "true", "false", "false", "", ""},
	{"android-console-base-port", "0", "5556", "5556", "5557", "even port"},
	{"android-extra-args", "", `-a "b c"`, "[-a b c]", "", ""},
	{"android-writable-system", "false", "true", "true", "", ""},
	{"android-grpc-base-port", "0", "8555", "8555", "1", "android-grpc-base-port"},
}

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

// vmcTInfo returns the info of field from the config that has it.
func vmcTInfo(c *VMConfig, field string) (string, error) {
	var res string
	err := fmt.Errorf("no config has the field %v", field)
	for _, info := range []func(string) (string, error){c.BaseConfig.Info, c.KVMConfig.Info, c.ContainerConfig.Info, c.AndroidConfig.Info} {
		if s, err2 := info(field); err2 == nil {
			res, err = s, nil
		}
	}

	return res, err
}

// vmcTConfigOpts compares VMConfigs. A nil list and an empty list are equal.
var vmcTConfigOpts = cmp.Options{
	cmpopts.EquateEmpty(),
	cmp.AllowUnexported(KVMConfig{}, qemuOverride{}),
	cmpopts.IgnoreUnexported(BondConfig{}),
}

// vmcTIgnoreRaw ignores the text that a bond came from.
var vmcTIgnoreRaw = cmp.Options{
	cmpopts.IgnoreFields(BondConfig{}, "Raw"),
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

// Bug: a line with no value, which an older version wrote for an empty value, ended minimega.
func TestReadConfigEmptyValue(t *testing.T) {
	for _, tc := range []struct {
		cmd, want string
		get       func(c *VMConfig) string
	}{
		{`vm config vga ""`, "", func(c *VMConfig) string { return c.Vga }},
		{`vm config uuid " "`, " ", func(c *VMConfig) string { return c.UUID }},
		{`vm config colocate " "`, " ", func(c *VMConfig) string { return c.Colocate }},
		{`vm config hostname " "`, " ", func(c *VMConfig) string { return c.Hostname }},
		{`vm config android-avd " "`, " ", func(c *VMConfig) string { return c.AVDName }},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			ns := vmcTNamespace(t)
			runCmdOK(t, ns, tc.cmd)

			got := vmcTRead(t, vmcTWrite(t, ns.vmConfig))
			if v := tc.get(&got); v != tc.want {
				t.Errorf("read back %q, want %q", v, tc.want)
			}
		})
	}

	for line, vga := range map[string]string{"vm config": "std", "vm configfoo": "std", "vm config vga ": ""} {
		t.Run(line, func(t *testing.T) {
			got := vmcTRead(t, []byte(line+"\nvm config memory 7\n"))

			want := NewVMConfig()
			want.Vga = vga
			want.Memory = 7
			if d := cmp.Diff(want, got, vmcTConfigOpts); d != "" {
				t.Errorf("config (-want +got):\n%s", d)
			}
		})
	}
}

func TestVMConfigFields(t *testing.T) {
	for _, tc := range vmcTFields {
		t.Run(tc.name, func(t *testing.T) {
			ns := vmcTNamespace(t)
			if tc.name == "qemu" {
				ns.vmConfig = NewVMConfig()
			} else {
				ns.vmConfig.QemuPath = vmcTFakeQEMU(t)
			}
			ns.vmConfig.Tags["keep"] = "x"
			before := vmcTDeepCopy(t, ns.vmConfig)

			files := func(s string) string { return strings.ReplaceAll(s, *f_iomBase, "FILES") }
			check := func(when, want string) {
				t.Helper()
				if got := files(runCmdOK(t, ns, "vm config "+tc.name)[0].Response); got != want {
					t.Errorf("%v: shows %q, want %q", when, got, want)
				}
			}

			check("default", tc.def)
			runCmdOK(t, ns, "vm config "+tc.name+" "+tc.set)
			check("after the set", tc.shown)

			// Info shows some lists without the brackets
			got, err := vmcTInfo(&ns.vmConfig, tc.name)
			if err != nil || strings.Trim(files(got), "[]") != strings.Trim(tc.shown, "[]") {
				t.Errorf("info = %q and error %v, want %q", got, err, tc.shown)
			}

			bad := map[string]string{}
			if tc.err != "" {
				bad[tc.bad] = tc.err
			}
			if strings.HasSuffix(tc.name, "-base-port") || tc.name == "coschedule" {
				bad["x"] = "invalid syntax"
			}
			for value, want := range bad {
				if got := runCmdErr(t, ns, "vm config "+tc.name+" "+value); !strings.Contains(got, want) {
					t.Errorf("value %q: error %q, want %q", value, got, want)
				}
				check("after a bad value", tc.shown)
			}

			runCmdOK(t, ns, "clear vm config "+tc.name)
			check("after the clear", tc.def)
			if d := cmp.Diff(before, ns.vmConfig, vmcTConfigOpts); d != "" {
				t.Errorf("config after the clear (-before +after):\n%s", d)
			}
		})
	}

	c := NewVMConfig()
	if got, err := vmcTInfo(&c, "nosuch"); err == nil {
		t.Errorf("info of an unknown field = %q, want an error", got)
	}
}

// "clear vm config" gives each field its default. The test finds the fields by
// reflection, so it also covers a new field.
func TestClearVMConfigAll(t *testing.T) {
	ns := vmcTNamespace(t)

	config := reflect.ValueOf(&ns.vmConfig).Elem()
	for i := range config.NumField() {
		part := config.Field(i)
		for j := range part.NumField() {
			field, v := part.Type().Field(j), part.Field(j)
			if !field.IsExported() {
				continue
			}

			switch v.Kind() {
			case reflect.String:
				v.SetString("changed")
			case reflect.Bool:
				v.SetBool(!v.Bool())
			case reflect.Int64:
				v.SetInt(v.Int() + 1)
			case reflect.Uint64:
				v.SetUint(v.Uint() + 1)
			case reflect.Slice:
				v.Set(reflect.MakeSlice(v.Type(), 2, 2))
			case reflect.Map:
				v.Set(reflect.MakeMap(v.Type()))
				v.SetMapIndex(reflect.Zero(v.Type().Key()), reflect.Zero(v.Type().Elem()))
			default:
				t.Fatalf("the test cannot change the field %v of the type %v", field.Name, v.Type())
			}
		}
	}

	runCmdOK(t, ns, "clear vm config")
	if d := cmp.Diff(NewVMConfig(), ns.vmConfig, vmcTConfigOpts); d != "" {
		t.Errorf("config after the clear (-want +got):\n%s", d)
	}
}

// Bug: an empty path became the files folder.
func TestVMConfigEmptyPath(t *testing.T) {
	for _, field := range []string{"kernel", "qemu", "initrd", "cdrom", "state", "tpm-socket", "filesystem"} {
		t.Run(field, func(t *testing.T) {
			ns := vmcTNamespace(t)
			set := func(arg, want string) {
				t.Helper()
				runCmdOK(t, ns, "vm config "+field+" "+arg)
				if got, err := vmcTInfo(&ns.vmConfig, field); err != nil || got != want {
					t.Errorf("after %v: %q and error %v, want %q", arg, got, err, want)
				}
			}

			set("/p", "/p")
			ring := vmcTLog(t, log.WARN)
			set(`""`, "")
			if got := strings.Join(ring.Dump(), ""); got != "" {
				t.Errorf("an empty path logs %q", got)
			}
		})
	}
}

func TestVMConfigCoscheduleLimit(t *testing.T) {
	ns := vmcTNamespace(t)
	for _, tc := range []struct {
		value, err string
		want       int64
	}{
		{"3", "", 3},
		{"-5", "invalid coschedule limit: -5 (must be >= -1)", 3},
		{"0", "", 0},
		{"-1", "", -1},
	} {
		got := ""
		for _, r := range runCmd(t, ns, "vm config coschedule "+tc.value) {
			got += r.Error
		}
		if got != tc.err {
			t.Errorf("%v: error %q, want %q", tc.value, got, tc.err)
		}
		if ns.vmConfig.Coschedule != tc.want {
			t.Errorf("%v: limit %v, want %v", tc.value, ns.vmConfig.Coschedule, tc.want)
		}
	}
}

// A field that a change adds needs a row in vmcTFields.
func TestVMConfigFieldsComplete(t *testing.T) {
	have := map[string]bool{"tags": true, "volume": true, "qemu-override": true} // these have their own tests
	for _, f := range vmcTFields {
		have[f.name] = true
	}

	found := 0
	for i := range vmconfigerCLIHandlers {
		for _, p := range vmconfigerCLIHandlers[i].Patterns {
			field, ok := strings.CutPrefix(p, "clear vm config <")
			if !ok {
				continue
			}
			found++
			if name, _, _ := strings.Cut(field, ","); !have[name] {
				t.Errorf("no row for the field %q", name)
			}
		}
	}
	if found != len(have) {
		t.Errorf("the clear handler has %v fields, want %v", found, len(have))
	}
}

func TestVMConfigMapFields(t *testing.T) {
	for _, tc := range []struct {
		field    string
		get      func(c *VMConfig) *map[string]string
		relative string // what the value "rel" shows
	}{
		{"tags", func(c *VMConfig) *map[string]string { return &c.Tags }, "rel"},
		{"volume", func(c *VMConfig) *map[string]string { return &c.VolumePaths }, "FILES/rel"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			ns := vmcTNamespace(t)
			show := func(args string) string {
				t.Helper()
				return strings.ReplaceAll(runCmdOK(t, ns, "vm config "+tc.field+args)[0].Response, *f_iomBase, "FILES")
			}

			*tc.get(&ns.vmConfig) = nil
			if got := show(" /k1"); got != "" {
				t.Errorf("a key of a nil map shows %q", got)
			}

			for _, args := range []string{" /k1 /v1", " /k2 rel", " /k1 /v3"} {
				show(args)
			}
			for key, want := range map[string]string{"/k1": "/v3", "/k2": tc.relative, "/k3": ""} {
				if got := show(" " + key); got != want {
					t.Errorf("%v shows %q, want %q", key, got, want)
				}
			}

			if tc.field == "volume" {
				if got := show(` /k1 ""`); got != "/v3" {
					t.Errorf("an empty path shows %q, want /v3", got)
				}
			}

			if got, want := show(""), "/k1 -> /v3\n/k2 -> "+tc.relative+"\n"; got != want {
				t.Errorf("all = %q, want %q", got, want)
			}

			runCmdOK(t, ns, "clear vm config "+tc.field)
			if got := show(""); got != "" {
				t.Errorf("after the clear: %q", got)
			}
		})
	}

	ns := vmcTNamespace(t)
	for _, tc := range []struct {
		cmd  string
		want map[string]string
	}{
		{"vm config tags a 1", map[string]string{"a": "1"}},
		{"vm config tags b 2", map[string]string{"a": "1", "b": "2"}},
		{"clear vm config tag a", map[string]string{"b": "2"}},
		{"clear vm config tag nosuch", map[string]string{"b": "2"}},
		{"clear vm config tag all", nil},
		{"clear vm config tag a", nil},
		{"vm config tags c 3", map[string]string{"c": "3"}},
		{`vm config tags e ""`, map[string]string{"c": "3", "e": ""}},
		{"vm config tags c", map[string]string{"c": "3", "e": ""}},
	} {
		runCmdOK(t, ns, tc.cmd)
		if d := cmp.Diff(tc.want, ns.vmConfig.Tags, cmpopts.EquateEmpty()); d != "" {
			t.Errorf("tags after %q (-want +got):\n%s", tc.cmd, d)
		}
	}
}

// Bug: the saved configs, the tags, and the volumes were in random order.
func TestVMConfigListsSorted(t *testing.T) {
	ns := vmcTNamespace(t)
	names := strings.Split("abcdefgh", "")
	for _, k := range slices.Backward(names) {
		runCmdOK(t, ns, "vm config save "+k)
		runCmdOK(t, ns, "vm config tags "+k+" 1")
		runCmdOK(t, ns, "vm config volume "+k+" /1")
	}

	for cmd, end := range map[string]string{
		"vm config restore": "\n",
		"vm config tags":    " -> 1\n",
		"vm config volume":  " -> /1\n",
	} {
		want := strings.Join(names, end) + end
		if got := runCmdOK(t, ns, cmd)[0].Response; got != want {
			t.Errorf("%v = %q, want %q", cmd, got, want)
		}
	}
}

// Bug: -recover failed on an override with an empty match or replacement.
func TestQemuOverrideEmptyValue(t *testing.T) {
	for _, tc := range []struct {
		args string
		want qemuOverride // after the read
	}{
		{`-nodefaults ""`, qemuOverride{"-nodefaults", ""}},
		{`-nodefaults " "`, qemuOverride{"-nodefaults", " "}},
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

// A config reads back as it was, and each written line is a command. The values
// have any text, but a disk path has no text that ParseDiskConfig changes.
func TestVMConfigRoundTrip(t *testing.T) {
	vmcTNamespace(t)
	cliTMesh(t)

	old := vlans.Default
	t.Cleanup(func() { vlans.Default = old })
	alias := rapid.OneOf(rapid.SampledFrom([]string{"lan", "my lan", "a  b", `say "hi"`, "it's", "#1", `a\ b`}), rapid.String()).
		// a comma ends the alias, // starts a namespace, and a number is a VLAN
		Filter(func(s string) bool { return s != "" && !strings.ContainsAny(s, ",/+-0123456789") })
	text := rapid.OneOf(rapid.SampledFrom([]string{"", " ", "a b", "a\tb", "a\nb", "a\r", `a"b`, `a\nb`, "a\u00a0b", "it's", "#1"}), rapid.String())
	disk := rapid.Map(text, func(s string) string {
		return "/" + strings.Map(func(r rune) rune {
			if strings.ContainsRune(",$:", r) {
				return -1
			}
			return r
		}, s)
	})
	list := rapid.SliceOfN(text, 0, 4)
	num := rapid.Uint64()
	rapid.Check(t, func(rt *rapid.T) {
		c := NewVMConfig()
		c.QemuPath = "no-such-qemu"
		s := func(g *rapid.Generator[string], l string, p *string) {
			if rapid.Bool().Draw(rt, l+"?") {
				*p = g.Draw(rt, l)
			}
		}
		s(text, "uuid", &c.UUID)
		s(text, "schedule", &c.Schedule)
		s(text, "colocate", &c.Colocate)
		s(text, "kernel", &c.KernelPath)
		s(text, "initrd", &c.InitrdPath)
		s(text, "cdrom", &c.CdromPath)
		s(text, "state", &c.MigratePath)
		s(text, "cpu", &c.CPU)
		s(text, "machine", &c.Machine)
		s(text, "driver", &c.BaremetalNetworkDriver)
		s(text, "virtio", &c.VirtioPorts)
		s(text, "vga", &c.Vga)
		s(text, "tpm", &c.TpmSocketPath)
		s(text, "fs", &c.FilesystemPath)
		s(text, "hostname", &c.Hostname)
		s(text, "preinit", &c.Preinit)
		s(text, "sdk", &c.SDKPath)
		s(text, "emu", &c.EmulatorPath)
		s(text, "adb", &c.ADBPath)
		s(text, "avd", &c.AVDName)
		s(text, "avddir", &c.AVDDir)
		for i, p := range []*uint64{&c.VCPUs, &c.Memory, &c.Sockets, &c.Cores, &c.Threads, &c.SerialPorts, &c.Fifos, &c.ConsoleBasePort, &c.GRPCBasePort} {
			*p = num.Draw(rt, fmt.Sprint("n", i))
		}
		c.Coschedule = rapid.Int64().Draw(rt, "co")
		for i, p := range []*bool{&c.Snapshot, &c.Backchannel, &c.Baremetal, &c.UsbUseXHCI, &c.BidirectionalCopyPaste, &c.NoWindow, &c.WritableSystem} {
			*p = rapid.Bool().Draw(rt, fmt.Sprint("b", i))
		}
		c.Append, c.QemuAppend, c.ExtraArgs = list.Draw(rt, "append"), list.Draw(rt, "qappend"), list.Draw(rt, "extra")
		if l := list.Draw(rt, "init"); len(l) > 0 {
			c.Init = l
		}
		c.Tags = rapid.MapOfN(text, text, 0, 4).Draw(rt, "tags")
		c.VolumePaths = rapid.MapOfN(text, text, 0, 4).Draw(rt, "volumes")
		for i, p := range rapid.SliceOfNDistinct(disk, 0, 3, rapid.ID).Draw(rt, "disks") {
			c.Disks = append(c.Disks, DiskConfig{Path: p, Interface: []string{"", "virtio", "ahci"}[i], Cache: []string{"", "none", ""}[i]})
		}
		names := rapid.SliceOfNDistinct(alias, 2, 2, rapid.ID).Draw(rt, "aliases")
		for i := range rapid.IntRange(0, 3).Draw(rt, "nets") {
			c.Networks = append(c.Networks, NetConfig{Alias: fmt.Sprint(100 + i%2), VLAN: 100 + i%2, Bridge: "br", Driver: DefaultKVMDriver, QinQ: i == 1, MAC: "00:11:22:33:44:55"})
			if i < 2 && rapid.Bool().Draw(rt, "alias?") {
				c.Networks[i].Alias = names[i]
			}
		}
		if len(c.Networks) > 1 {
			c.Bonds = BondConfigs{{Mode: "balance-tcp", LACP: "passive", Fallback: rapid.Bool().Draw(rt, "fb"), Interfaces: []int{0, 1}, Bridge: "br", VLAN: 100, QinQ: true, Name: "up"}}
		}
		c.QemuOverride = QemuOverrides{}
		for i := range rapid.IntRange(0, 2).Draw(rt, "ov") {
			c.QemuOverride = append(c.QemuOverride, qemuOverride{Match: text.Draw(rt, fmt.Sprint("m", i)), Repl: text.Draw(rt, fmt.Sprint("r", i))})
		}

		vlans.Default = vlans.NewVLANs()
		var specs []string
		for _, n := range c.Networks {
			specs = append(specs, n.String())
			if n.Alias != fmt.Sprint(n.VLAN) {
				if err := vlans.AddAlias("vmc-test", n.Alias, n.VLAN); err != nil {
					rt.Fatal(err)
				}
			}
		}

		written := vmcTWrite(rt, c)

		// "ns save" writes the same line, which minimega runs as a command
		for _, line := range strings.Split(string(written), "\n") {
			if line == "" {
				continue
			}
			cmd, err := minicli.Compile(line)
			if err != nil {
				rt.Fatalf("%q does not compile: %v", line, err)
			}
			if !strings.HasPrefix(line, "vm config networks") {
				continue
			}
			if d := cmp.Diff(specs, cmd.ListArgs["netspec"]); d != "" {
				rt.Fatalf("netspecs of %q (-want +got):\n%s", line, d)
			}
		}

		got := NewVMConfig()
		if err := got.ReadConfig(bytes.NewReader(written), "vmc-test"); err != nil {
			rt.Fatalf("%v\nwritten:\n%s", err, written)
		}
		if d := cmp.Diff(c, got, vmcTConfigOpts, vmcTIgnoreRaw); d != "" {
			rt.Fatalf("read back (-want +got):\n%s\nwritten:\n%s", d, written)
		}
	})
}

func FuzzReadVMConfig(f *testing.F) {
	f.Add("vm config vga \nvm config\nvm config tags \"a\" \"b\"\nvm config bonds -1,0,active-backup\n")
	f.Add("vm config qemu-override a b\nvm config append a \"b c\"\nvm config volume x y")

	f.Fuzz(func(t *testing.T, s string) {
		// networks allocates VLANs and can start QEMU, disks can download a
		// URL, and a written bond has no name that starts with mega_bond. A write
		// changes text that is not valid UTF-8.
		if strings.Contains(s, "networks") || strings.Contains(s, "disks") || strings.Contains(s, "mega_bond") || !utf8.ValidString(s) {
			t.Skip()
		}

		c := NewVMConfig()
		if err := c.ReadConfig(strings.NewReader(s), "vmc-test"); err != nil {
			return
		}

		written := vmcTWrite(t, c)
		if d := cmp.Diff(c, vmcTRead(t, written), vmcTConfigOpts, vmcTIgnoreRaw); d != "" {
			t.Fatalf("read back (-want +got):\n%s\nwritten:\n%s", d, written)
		}
	})
}
