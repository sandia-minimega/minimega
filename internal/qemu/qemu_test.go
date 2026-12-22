// Copyright 2018-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package qemu

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// testdata returns the content of a file in testdata; see testdata/README.md.
func testdata(tb testing.TB, name string) string {
	tb.Helper()

	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		tb.Fatal(err)
	}

	return string(b)
}

// headerWords are words from QEMU help headers that are never valid values.
var headerWords = []string{"x86", "Available", "Supported", "Recognized", "Network", "name"}

// writeQEMU writes a script to path that stands in for QEMU. The script adds its
// arguments as one line to the file runs next to it, prints out, and exits with
// status.
func writeQEMU(t *testing.T, path, out string, status int) {
	t.Helper()

	dir := filepath.Dir(path)
	if err := os.WriteFile(filepath.Join(dir, "out"), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	script := fmt.Sprintf(`#!/bin/sh
dir="${0%%/*}"
printf '%%s\n' "$*" >> "$dir/runs"
cat "$dir/out"
exit %d
`, status)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// fakeQEMU returns the path of a new script from writeQEMU, and a function that
// returns the arguments of each run, or nil when the script did not run.
func fakeQEMU(t *testing.T, out string, status int) (string, func() []string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "qemu")
	writeQEMU(t, path, out, status)

	runs := func() []string {
		t.Helper()

		b, err := os.ReadFile(filepath.Join(filepath.Dir(path), "runs"))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			t.Fatal(err)
		}

		return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	}

	return path, runs
}

func checkParsed(t *testing.T, res map[string]bool, want, notWant []string) {
	t.Helper()

	for _, w := range want {
		if !res[w] {
			t.Errorf("missing %q in %v", w, res)
		}
	}

	for _, w := range append(notWant, headerWords...) {
		if res[w] {
			t.Errorf("unexpected %q in %v", w, res)
		}
	}
}

func TestParseCPUs(t *testing.T) {
	tests := []struct {
		name    string
		out     string
		want    []string
		notWant []string
		count   int
	}{
		{
			name:    "legacy",
			out:     cpusOut,
			want:    []string{"486", "qemu64", "max", "host", "base", "Broadwell", "Broadwell-noTSX", "pentium"},
			notWant: []string{"fpu", "CPUID"},
			count:   34,
		},
		{
			name:    "QEMU 11.1.3",
			out:     cpusOutQEMU11,
			want:    []string{"486", "486-v1", "pentium-v1", "qemu64", "qemu64-v1", "max", "base", "Broadwell", "Broadwell-IBRS", "Cascadelake-Server-noTSX", "Skylake-Server-noTSX-IBRS", "kvm64"},
			notWant: []string{"3dnow", "x2apic", "zero-fcs-fds", "CPUID", "(alias", "Intel"},
			count:   30,
		},
		{
			name:    "QEMU 8.2.2",
			out:     testdata(t, "qemu-8.2.2-cpu-help.txt"),
			want:    []string{"486", "486-v1", "pentium-v1", "qemu64", "qemu64-v1", "max", "base", "Broadwell", "Broadwell-IBRS", "Cascadelake-Server-noTSX", "Skylake-Server-noTSX-IBRS", "kvm64", "EPYC-Genoa"},
			notWant: []string{"3dnow", "x2apic", "xtpr", "CPUID", "(alias", "Intel"},
			count:   144,
		},
		{
			name:  "ARM",
			out:   cpusOutARM,
			want:  []string{"cortex-a15", "cortex-m3", "arm1026", "ti925t"},
			count: 31,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := parseCPUs(strings.NewReader(tt.out))
			if err != nil {
				t.Fatalf("failed: %v", err)
			}

			checkParsed(t, res, tt.want, tt.notWant)
			if len(res) != tt.count {
				t.Errorf("parsed %v cpus, want %v: %v", len(res), tt.count, res)
			}
		})
	}
}

func TestParseMachines(t *testing.T) {
	tests := []struct {
		name  string
		out   string
		want  []string
		count int
	}{
		{
			name:  "legacy",
			out:   machinesOut,
			want:  []string{"pc", "pc-i440fx-2.11", "q35", "pc-q35-2.11", "isapc", "none", "xenpv"},
			count: 40,
		},
		{
			name:  "QEMU 11.1.3",
			out:   machinesOutQEMU11,
			want:  []string{"pc", "pc-i440fx-11.1", "pc-i440fx-8.1", "pc-i440fx-5.2", "q35", "pc-q35-11.1", "microvm", "isapc", "none"},
			count: 20,
		},
		{
			name:  "QEMU 8.2.2",
			out:   testdata(t, "qemu-8.2.2-machine-help.txt"),
			want:  []string{"pc", "pc-i440fx-8.2", "pc-i440fx-noble", "ubuntu", "q35", "pc-q35-8.2", "pc-q35-noble", "microvm", "isapc", "none"},
			count: 134,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := parseMachines(strings.NewReader(tt.out))
			if err != nil {
				t.Fatalf("failed: %v", err)
			}

			checkParsed(t, res, tt.want, []string{"Standard", "(default)", "(deprecated)", "machines"})
			if len(res) != tt.count {
				t.Errorf("parsed %v machines, want %v: %v", len(res), tt.count, res)
			}
		})
	}
}

func TestParseNICs(t *testing.T) {
	tests := []struct {
		name  string
		out   string
		want  []string
		count int
	}{
		{
			name:  "legacy",
			out:   deviceOut,
			want:  []string{"e1000", "e1000e", "rtl8139", "virtio-net-pci", "vmxnet3"},
			count: 27,
		},
		{
			name:  "QEMU 11.1.3",
			out:   deviceOutQEMU11,
			want:  []string{"e1000", "e1000-82544gc", "e1000e", "igb", "ne2k_isa", "rtl8139", "tulip", "usb-net", "virtio-net-device", "virtio-net-pci", "virtio-net-pci-transitional", "vmxnet3"},
			count: 30,
		},
		{
			name:  "QEMU 8.2.2",
			out:   testdata(t, "qemu-8.2.2-device-help.txt"),
			want:  []string{"e1000", "e1000-82544gc", "e1000e", "igb", "ne2k_isa", "rtl8139", "tulip", "usb-net", "virtio-net-device", "virtio-net-pci", "virtio-net-pci-transitional", "vmxnet3"},
			count: 30,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := parseNICs(strings.NewReader(tt.out))
			if err != nil {
				t.Fatalf("failed: %v", err)
			}

			checkParsed(t, res, tt.want, []string{"pci-bridge", "usb-ehci", "virtio-scsi-pci", "isa-serial", "ccid-card-emulated", "usb-tablet", "e1000-82540em", "virtio-net"})
			if len(res) != tt.count {
				t.Errorf("parsed %v nics, want %v: %v", len(res), tt.count, res)
			}
		})
	}
}

// TestProbe checks the arguments and the cache of each probe. A caller that
// changes a returned map does not change the cache.
func TestProbe(t *testing.T) {
	cpus := testdata(t, "qemu-8.2.2-cpu-help.txt")
	machines := testdata(t, "qemu-8.2.2-machine-help.txt")
	devices := testdata(t, "qemu-8.2.2-device-help.txt")

	tests := []struct {
		name  string
		out   string
		probe func(qemu string) (map[string]bool, error)
		args  string
		known string
		count int
	}{
		{
			name:  "cpus",
			out:   cpus,
			probe: func(qemu string) (map[string]bool, error) { return CPUs(qemu, "") },
			args:  "-cpu help",
			known: "qemu64",
			count: 144,
		},
		{
			name:  "cpus with machine",
			out:   cpus,
			probe: func(qemu string) (map[string]bool, error) { return CPUs(qemu, "q35") },
			args:  "-M q35 -cpu help",
			known: "qemu64",
			count: 144,
		},
		{
			name:  "machines",
			out:   machines,
			probe: Machines,
			args:  "-M help",
			known: "q35",
			count: 134,
		},
		{
			name:  "nics",
			out:   devices,
			probe: func(qemu string) (map[string]bool, error) { return NICs(qemu, "") },
			args:  "-device help",
			known: "e1000",
			count: 30,
		},
		{
			name:  "nics with machine",
			out:   devices,
			probe: func(qemu string) (map[string]bool, error) { return NICs(qemu, "pc") },
			args:  "-M pc -device help",
			known: "e1000",
			count: 30,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, runs := fakeQEMU(t, tt.out, 0)

			first, err := tt.probe(path)
			if err != nil {
				t.Fatal(err)
			}
			if len(first) != tt.count || !first[tt.known] {
				t.Errorf("got %v values, want %v with %q: %v", len(first), tt.count, tt.known, first)
			}

			// the first result is from QEMU, and the later ones are from the cache
			want := maps.Clone(first)
			res := first
			for i := 2; i <= 3; i++ {
				delete(res, tt.known)
				res["added"] = true

				res, err = tt.probe(path)
				if err != nil {
					t.Fatal(err)
				}
				if diff := cmp.Diff(want, res); diff != "" {
					t.Errorf("result %v mismatch (-want +got):\n%s", i, diff)
				}
			}

			if diff := cmp.Diff([]string{tt.args}, runs()); diff != "" {
				t.Errorf("QEMU runs mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// The cache keeps the lists of each machine apart.
func TestProbeMachines(t *testing.T) {
	path, runs := fakeQEMU(t, "", 0)

	for _, machine := range []string{"pc", "q35"} {
		if _, err := CPUs(path, machine); err != nil {
			t.Fatal(err)
		}
		if _, err := NICs(path, machine); err != nil {
			t.Fatal(err)
		}
	}

	want := []string{
		"-M pc -cpu help",
		"-M pc -device help",
		"-M q35 -cpu help",
		"-M q35 -device help",
	}
	if diff := cmp.Diff(want, runs()); diff != "" {
		t.Errorf("QEMU runs mismatch (-want +got):\n%s", diff)
	}
}

func TestProbeErrors(t *testing.T) {
	const missing = "minimega-no-such-qemu"

	// cmd/minimega looks for this text in the error of NICs
	const notFound = "executable file not found in $PATH"

	failing, _ := fakeQEMU(t, "Network devices:\nname \"e1000\", bus PCI\n", 1)

	cpus := func(qemu string) (map[string]bool, error) { return CPUs(qemu, "") }
	cpusMachine := func(qemu string) (map[string]bool, error) { return CPUs(qemu, "q35") }
	nics := func(qemu string) (map[string]bool, error) { return NICs(qemu, "") }

	tests := []struct {
		name  string
		probe func(qemu string) (map[string]bool, error)
		qemu  string
		want  string
	}{
		{"cpus, exit status", cpus, failing, "try configuring machine first: exit status 1: Network devices:"},
		{"cpus, missing", cpus, missing, `try configuring machine first: exec: "` + missing + `": ` + notFound},
		{"cpus with machine, exit status", cpusMachine, failing, "exit status 1: Network devices:"},
		{"cpus with machine, missing", cpusMachine, missing, notFound},
		{"machines, exit status", Machines, failing, "exit status 1: Network devices:"},
		{"machines, missing", Machines, missing, notFound},
		{"nics, exit status", nics, failing, "exit status 1: Network devices:"},
		{"nics, missing", nics, missing, notFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := tt.probe(tt.qemu)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got error %v, want one that contains %q", err, tt.want)
			}
			if res != nil {
				t.Errorf("got %v with an error, want a nil map", res)
			}
		})
	}
}

// A caller can find the cause of a CPUs error with no machine set.
func TestCPUsErrorCause(t *testing.T) {
	if _, err := CPUs("minimega-no-such-qemu", ""); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("got error %v, want one that wraps %q", err, exec.ErrNotFound)
	}
}

// The error of a QEMU that fails has the first line of its output.
func TestProbeFailureOutput(t *testing.T) {
	const prefix = "unable to determine valid QEMU machines -- exit status 1"

	tests := []struct {
		name string
		out  string
		want string
	}{
		{"no output", "", prefix},
		{"empty lines only", "\n \t\r\n", prefix},
		{"empty lines first", "\n  \r\n qemu: no KVM \r\nhelp\n", prefix + ": qemu: no KVM"},
		{"no line break", "qemu: no KVM", prefix + ": qemu: no KVM"},
		{"200 characters", strings.Repeat("é", 200) + "\n", prefix + ": " + strings.Repeat("é", 200)},
		{"201 characters", strings.Repeat("é", 201) + "\n", prefix + ": " + strings.Repeat("é", 200)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, _ := fakeQEMU(t, tt.out, 1)

			res, err := Machines(path)
			if err == nil || res != nil {
				t.Fatalf("got %v, %v, want a nil map and an error", res, err)
			}
			if diff := cmp.Diff(tt.want, err.Error()); diff != "" {
				t.Errorf("error mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestProbeFailureNotCached(t *testing.T) {
	out := testdata(t, "qemu-8.2.2-machine-help.txt")
	path, runs := fakeQEMU(t, out, 1)

	if res, err := Machines(path); err == nil {
		t.Fatalf("got %v, want an error", res)
	}

	writeQEMU(t, path, out, 0)

	res, err := Machines(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 134 {
		t.Errorf("got %v machines, want 134: %v", len(res), res)
	}
	if diff := cmp.Diff([]string{"-M help", "-M help"}, runs()); diff != "" {
		t.Errorf("QEMU runs mismatch (-want +got):\n%s", diff)
	}
}

func TestProbeNoList(t *testing.T) {
	nics := func(qemu string) (map[string]bool, error) { return NICs(qemu, "") }

	tests := []struct {
		name  string
		out   string
		probe func(qemu string) (map[string]bool, error)
	}{
		{"cpus", "", func(qemu string) (map[string]bool, error) { return CPUs(qemu, "") }},
		{"machines", "", Machines},
		{"nics", "", nics},
		{"nics, other sections", "Storage devices:\nname \"nvme\", bus PCI\n\nUSB devices:\nname \"usb-hub\", bus usb-bus\n", nics},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, _ := fakeQEMU(t, tt.out, 0)

			res, err := tt.probe(path)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(map[string]bool{}, res); diff != "" {
				t.Errorf("values mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// Bug: NICs returned the devices before a line that is too long, and no error.
func TestProbeLineTooLong(t *testing.T) {
	long := strings.Repeat("x", 70000)

	tests := []struct {
		name  string
		out   string
		probe func(qemu string) (map[string]bool, error)
	}{
		{
			name:  "cpus",
			out:   "Available CPUs:\nx86 qemu64\n" + long + "\nx86 max\n",
			probe: func(qemu string) (map[string]bool, error) { return CPUs(qemu, "pc") },
		},
		{
			name:  "machines",
			out:   "Supported machines are:\npc Standard PC\n" + long + "\nq35 Standard PC\n",
			probe: Machines,
		},
		{
			name:  "nics",
			out:   "Network devices:\nname \"e1000\", bus PCI\n" + long + "\nname \"rtl8139\", bus PCI\n",
			probe: func(qemu string) (map[string]bool, error) { return NICs(qemu, "") },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, _ := fakeQEMU(t, tt.out, 0)

			// the second call shows that the cache does not keep the failure
			for i := 1; i <= 2; i++ {
				res, err := tt.probe(path)
				if err == nil || res != nil {
					t.Errorf("call %v: got %v, %v, want a nil map and an error", i, res, err)
				}
			}
		})
	}
}

// TestRealQEMU probes the installed QEMU. Its lists depend on the version.
func TestRealQEMU(t *testing.T) {
	const qemu = "qemu-system-x86_64"

	testenv.RequireCommands(t, qemu)

	machines, err := Machines(qemu)
	if err != nil {
		t.Fatal(err)
	}
	checkParsed(t, machines, []string{"pc", "q35", "none"}, nil)

	for _, machine := range []string{"", "q35"} {
		t.Run("machine "+machine, func(t *testing.T) {
			cpus, err := CPUs(qemu, machine)
			if err != nil {
				t.Fatal(err)
			}
			checkParsed(t, cpus, []string{"qemu64", "max", "base"}, nil)

			nics, err := NICs(qemu, machine)
			if err != nil {
				t.Fatal(err)
			}
			checkParsed(t, nics, []string{"virtio-net-pci", "e1000"}, []string{"pci-bridge"})
		})
	}
}

// FuzzParse checks that text after the blank line that ends a list is not part
// of the list.
func FuzzParse(f *testing.F) {
	for _, out := range []string{
		cpusOut, cpusOutARM, machinesOut, deviceOut,
		cpusOutQEMU11, machinesOutQEMU11, deviceOutQEMU11,
		testdata(f, "qemu-8.2.2-cpu-help.txt"),
		testdata(f, "qemu-8.2.2-machine-help.txt"),
		testdata(f, "qemu-8.2.2-device-help.txt"),
		"", "x86\n", "Network devices:\nname \"\",",
	} {
		f.Add(out)
	}

	parsers := []struct {
		name  string
		parse parser
	}{
		{"cpus", parseCPUs},
		{"machines", parseMachines},
		{"nics", parseNICs},
	}

	f.Fuzz(func(t *testing.T, out string) {
		for _, p := range parsers {
			want, err := p.parse(strings.NewReader(out))
			if err != nil {
				continue
			}

			got, err := p.parse(strings.NewReader(out + "\n\nname \"extra\",\n"))
			if err != nil {
				t.Fatalf("%s with more text: %v", p.name, err)
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Fatalf("%s with more text mismatch (-want +got):\n%s", p.name, diff)
			}
		}
	})
}
