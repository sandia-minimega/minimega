// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// argsNamespace returns a namespace with KVM VMs vm0 and vm1 and the
// container VM ct2. Each VM has an empty tag map.
func argsNamespace() *Namespace {
	return &Namespace{Name: "args", VMs: VMs{m: map[int]VM{
		0: &KvmVM{BaseVM: &BaseVM{ID: 0, Name: "vm0", Type: KVM, BaseConfig: BaseConfig{Tags: map[string]string{}}}},
		1: &KvmVM{BaseVM: &BaseVM{ID: 1, Name: "vm1", Type: KVM, BaseConfig: BaseConfig{Tags: map[string]string{}}}},
		2: &ContainerVM{BaseVM: &BaseVM{ID: 2, Name: "ct2", Type: CONTAINER, BaseConfig: BaseConfig{Tags: map[string]string{}}}},
	}}}
}

// shortTempDir returns a new folder with a short path, for unix sockets.
func shortTempDir(t *testing.T) string {
	t.Helper()

	dir, err := os.MkdirTemp("", "mm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })

	return dir
}

// wantErr fails the test when err is nil or does not contain want.
func wantErr(t *testing.T, err error, want string) {
	t.Helper()

	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want an error with %q", err, want)
	}
}

// wantNumErr fails the test when err is not a strconv parse error.
func wantNumErr(t *testing.T, err error) {
	t.Helper()

	var numErr *strconv.NumError
	if !errors.As(err, &numErr) {
		t.Fatalf("err = %v, want a number parse error", err)
	}
}

func TestVMTagSetAndGet(t *testing.T) {
	ns := argsNamespace()

	run := func(args map[string]string) (*minicli.Response, error) {
		resp := &minicli.Response{}
		err := cliVMTag(ns, &minicli.Command{StringArgs: args}, resp)
		return resp, err
	}

	_, err := run(map[string]string{"vm": "vm0", "key": Wildcard, "value": "x"})
	wantErr(t, err, "cannot assign to wildcard")
	if tags := ns.FindVM("vm0").GetTags(); len(tags) != 0 {
		t.Errorf("tags after a write to the wildcard = %v, want none", tags)
	}

	for k, v := range map[string]string{"color": "red", "size": "big"} {
		if _, err := run(map[string]string{"vm": "vm0", "key": k, "value": v}); err != nil {
			t.Fatal(err)
		}
	}

	resp, err := run(map[string]string{"vm": "vm0", "key": "color"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"name", "value"}; !reflect.DeepEqual(resp.Header, want) {
		t.Errorf("get one key: header = %v, want %v", resp.Header, want)
	}
	if want := [][]string{{"vm0", "red"}}; !reflect.DeepEqual(resp.Tabular, want) {
		t.Errorf("get one key: rows = %v, want %v", resp.Tabular, want)
	}

	resp, err = run(map[string]string{"vm": "vm0"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"name", "tag", "value"}; !reflect.DeepEqual(resp.Header, want) {
		t.Errorf("get all keys: header = %v, want %v", resp.Header, want)
	}
	sort.Slice(resp.Tabular, func(i, j int) bool { return resp.Tabular[i][1] < resp.Tabular[j][1] })
	if want := [][]string{{"vm0", "color", "red"}, {"vm0", "size", "big"}}; !reflect.DeepEqual(resp.Tabular, want) {
		t.Errorf("get all keys: rows = %v, want %v", resp.Tabular, want)
	}
}

func TestClearVMTag(t *testing.T) {
	tests := []struct {
		name string
		args map[string]string
		want map[string]map[string]string
	}{
		{
			name: "one key on one VM",
			args: map[string]string{"vm": "vm0", "tag": "color"},
			want: map[string]map[string]string{
				"vm0": {"size": "big"},
				"vm1": {"color": "red", "size": "big"},
				"ct2": {"color": "red", "size": "big"},
			},
		},
		{
			name: "all keys on one VM",
			args: map[string]string{"vm": "vm0"},
			want: map[string]map[string]string{
				"vm0": {},
				"vm1": {"color": "red", "size": "big"},
				"ct2": {"color": "red", "size": "big"},
			},
		},
		{
			name: "all keys on all VMs",
			args: map[string]string{},
			want: map[string]map[string]string{"vm0": {}, "vm1": {}, "ct2": {}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := argsNamespace()
			for _, vm := range ns.VMs.m {
				vm.SetTag("color", "red")
				vm.SetTag("size", "big")
			}

			if err := cliClearVMTag(ns, &minicli.Command{StringArgs: tt.args}, &minicli.Response{}); err != nil {
				t.Fatal(err)
			}

			got := map[string]map[string]string{}
			for _, vm := range ns.VMs.m {
				got[vm.GetName()] = vm.GetTags()
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("tags = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestVMTopInvalidDuration(t *testing.T) {
	c := &minicli.Command{StringArgs: map[string]string{"duration": "soon"}}

	wantNumErr(t, cliVMTop(argsNamespace(), c, &minicli.Response{}))
}

// serialNamespace returns a namespace with the KVM VM vm0, which has ports
// serial ports and the instance path dir, and the container VM ct2.
func serialNamespace(ports uint64, dir string) *Namespace {
	vm := &KvmVM{BaseVM: &BaseVM{ID: 0, Name: "vm0", Type: KVM, instancePath: dir}}
	vm.SerialPorts = ports

	return &Namespace{Name: "serial", VMs: VMs{m: map[int]VM{
		0: vm,
		2: &ContainerVM{BaseVM: &BaseVM{ID: 2, Name: "ct2", Type: CONTAINER}},
	}}}
}

func TestVMSerialArgs(t *testing.T) {
	tests := []struct {
		name  string
		ports uint64
		args  map[string]string
		want  string
	}{
		{"unknown VM", 1, map[string]string{"vm": "nope"}, vmNotFound("nope").Error()},
		{"container VM", 1, map[string]string{"vm": "ct2"}, vmNotKVM("ct2").Error()},
		{"no serial ports", 0, map[string]string{"vm": "vm0"}, "serial port 0 is not configured for VM vm0"},
		{"port past last", 1, map[string]string{"vm": "vm0", "port": "1"}, "serial port 1 is not configured for VM vm0"},
		{"negative port", 1, map[string]string{"vm": "vm0", "port": "-1"}, "serial port -1 is not configured for VM vm0"},
		{"zero interval", 1, map[string]string{"vm": "vm0", "milliseconds": "0"}, "serial read interval must be between 1 and 5000 milliseconds"},
		{"long interval", 1, map[string]string{"vm": "vm0", "milliseconds": "5001"}, "serial read interval must be between 1 and 5000 milliseconds"},
		{"zero limit", 1, map[string]string{"vm": "vm0", "bytes": "0"}, "serial output limit must be between 1 and 1048576 bytes"},
		{"large limit", 1, map[string]string{"vm": "vm0", "bytes": "1048577"}, "serial output limit must be between 1 and 1048576 bytes"},
		{"port not a number", 1, map[string]string{"vm": "vm0", "port": "a"}, `invalid serial port: "a"`},
		{"interval not a number", 1, map[string]string{"vm": "vm0", "milliseconds": "1s"}, `invalid serial milliseconds: "1s"`},
		{"limit not a number", 1, map[string]string{"vm": "vm0", "bytes": "1k"}, `invalid serial bytes: "1k"`},
		{"no socket", 1, map[string]string{"vm": "vm0", "milliseconds": "5000", "bytes": "1048576"}, "unable to read serial port 0 for VM vm0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := serialNamespace(tt.ports, t.TempDir())
			resp := &minicli.Response{}

			err := cliVMSerial(ns, &minicli.Command{StringArgs: tt.args}, resp)
			wantErr(t, err, tt.want)
			if resp.Response != "" {
				t.Errorf("response = %q, want none", resp.Response)
			}
		})
	}
}

// serialSocket listens on <dir>/serial<port>. It writes data to the first
// client and then closes the connection.
func serialSocket(t *testing.T, dir string, port int, data string) {
	t.Helper()

	l, err := net.Listen("unix", filepath.Join(dir, fmt.Sprintf("serial%d", port)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })

	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		conn.Write([]byte(data))
	}()
}

func TestVMSerialReadsPort(t *testing.T) {
	tests := []struct {
		name string
		args map[string]string
		want string
	}{
		{"defaults", map[string]string{"vm": "vm0"}, "port zero\n"},
		{"second port", map[string]string{"vm": "vm0", "port": "1", "milliseconds": "2000"}, "port one\n"},
		{"limit", map[string]string{"vm": "vm0", "port": "1", "bytes": "4"}, "port"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := shortTempDir(t)
			serialSocket(t, dir, 0, "port zero\n")
			serialSocket(t, dir, 1, "port one\n")

			resp := &minicli.Response{}
			if err := cliVMSerial(serialNamespace(2, dir), &minicli.Command{StringArgs: tt.args}, resp); err != nil {
				t.Fatal(err)
			}
			if resp.Response != tt.want {
				t.Errorf("response = %q, want %q", resp.Response, tt.want)
			}
		})
	}
}

// When the read interval ends before the guest closes the port, the data that
// arrived is the result and there is no error.
func TestReadUnixSocketSnapshotTimeout(t *testing.T) {
	path := filepath.Join(shortTempDir(t), "serial0")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	release := make(chan struct{})
	defer close(release)

	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		conn.Write([]byte("partial"))
		<-release
	}()

	start := time.Now()
	out, err := readUnixSocketSnapshot(path, 200*time.Millisecond, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "partial" {
		t.Errorf("output = %q, want %q", out, "partial")
	}
	if elapsed := time.Since(start); elapsed < 200*time.Millisecond {
		t.Errorf("returned after %v, before the read interval of 200ms", elapsed)
	}
}

func TestVMQmpArgs(t *testing.T) {
	ns := argsNamespace()

	run := func(args map[string]string) error {
		return cliVMQmp(ns, &minicli.Command{StringArgs: args}, &minicli.Response{})
	}

	wantErr(t, run(map[string]string{"vm": "nope", "qmp": `{"execute": "query-status"}`}), vmNotFound("nope").Error())
	wantErr(t, run(map[string]string{"vm": "ct2", "qmp": `{"execute": "query-status"}`}), vmNotKVM("ct2").Error())
	for _, s := range []string{"query-status", "null", `{'execute': 'query-status'}`} {
		wantErr(t, run(map[string]string{"vm": "vm0", "qmp": s}), "the QMP command must be one JSON object")
	}
}

func TestVMHotplugArgs(t *testing.T) {
	ns := argsNamespace()

	c := &minicli.Command{
		BoolArgs:   map[string]bool{"remove": true},
		StringArgs: map[string]string{"vm": "vm0", "disk": "first"},
	}
	wantErr(t, cliVMHotplug(ns, c, &minicli.Response{}), "invalid disk: `first`")

	c = &minicli.Command{
		BoolArgs:   map[string]bool{"add": true},
		StringArgs: map[string]string{"vm": "vm0", "filename": filepath.Join(t.TempDir(), "missing.img")},
	}
	if err := cliVMHotplug(ns, c, &minicli.Response{}); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("add a missing file: err = %v, want a not-exist error", err)
	}
}

func TestVMHotplugList(t *testing.T) {
	ns := argsNamespace()
	ns.VMs.m[0].(*KvmVM).hotplug = map[int]vmHotplug{0: {Disk: "/images/usb.img", Version: "2.0"}}
	ns.VMs.m[1].(*KvmVM).hotplug = map[int]vmHotplug{3: {Disk: "/images/key.img", Version: "1.1"}}

	resp := &minicli.Response{}
	if err := cliVMHotplug(ns, &minicli.Command{}, resp); err != nil {
		t.Fatal(err)
	}

	if want := []string{"name", "id", "file", "version"}; !reflect.DeepEqual(resp.Header, want) {
		t.Errorf("header = %v, want %v", resp.Header, want)
	}
	sort.Slice(resp.Tabular, func(i, j int) bool { return resp.Tabular[i][0] < resp.Tabular[j][0] })
	want := [][]string{
		{"vm0", "0", "/images/usb.img", "2.0"},
		{"vm1", "3", "/images/key.img", "1.1"},
	}
	if !reflect.DeepEqual(resp.Tabular, want) {
		t.Errorf("rows = %v, want %v", resp.Tabular, want)
	}
}

func TestVMScreenshotArgs(t *testing.T) {
	ns := argsNamespace()

	c := &minicli.Command{StringArgs: map[string]string{"vm": "vm0", "maximum": "big"}}
	wantNumErr(t, cliVMScreenshot(ns, c, &minicli.Response{}))

	c = &minicli.Command{StringArgs: map[string]string{"vm": "nope"}}
	err := cliVMScreenshot(ns, c, &minicli.Response{})
	if err == nil || err.Error() != vmNotFound("nope").Error() {
		t.Errorf("unknown VM: err = %v, want %v", err, vmNotFound("nope"))
	}
}

func TestVMSaveArgs(t *testing.T) {
	ns := argsNamespace()

	c := &minicli.Command{StringArgs: map[string]string{"vm": "nope"}}
	err := cliVMSave(ns, c, &minicli.Response{})
	if err == nil || err.Error() != vmNotFound("nope").Error() {
		t.Errorf("unknown VM: err = %v, want %v", err, vmNotFound("nope"))
	}

	c = &minicli.Command{StringArgs: map[string]string{"vm": "ct2"}}
	wantErr(t, cliVMSave(ns, c, &minicli.Response{}), "vm save is only supported for KVM VMs")
}

func TestVMNetModArgs(t *testing.T) {
	tests := []struct {
		name  string
		bools map[string]bool
		args  map[string]string
	}{
		{"connect", map[string]bool{"connect": true}, map[string]string{"vm": "vm0", "tap": "first", "vlan": "100"}},
		{"disconnect", map[string]bool{"disconnect": true}, map[string]string{"vm": "vm0", "tap": "first"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &minicli.Command{BoolArgs: tt.bools, StringArgs: tt.args}
			wantNumErr(t, cliVMNetMod(argsNamespace(), c, &minicli.Response{}))
		})
	}

	t.Run("bond", func(t *testing.T) {
		c := &minicli.Command{
			BoolArgs:   map[string]bool{"bond": true, "active-backup": true, "active": true},
			StringArgs: map[string]string{"vm": "vm0", "interface": "0,second"},
		}
		wantErr(t, cliVMNetMod(argsNamespace(), c, &minicli.Response{}), "invalid interface index: second")
	})
}

func TestVMCdromChangeMissingFile(t *testing.T) {
	c := &minicli.Command{
		BoolArgs:   map[string]bool{"change": true},
		StringArgs: map[string]string{"vm": "vm0", "path": filepath.Join(t.TempDir(), "missing.iso")},
	}

	if err := cliVMCdrom(argsNamespace(), c, &minicli.Response{}); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("err = %v, want a not-exist error", err)
	}
}

func TestVMLaunchFromMeshage(t *testing.T) {
	ns := &Namespace{Name: "args"}
	c := &minicli.Command{
		Original:   "vm launch kvm 1",
		Source:     SourceMeshage,
		BoolArgs:   map[string]bool{"kvm": true},
		StringArgs: map[string]string{"name": "1"},
	}

	err := cliVMLaunch(ns, c, &minicli.Response{})
	if want := "cannot run `vm launch kvm 1` via meshage"; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %q", err, want)
	}
	if len(ns.queue) != 0 {
		t.Errorf("queue = %v, want empty", ns.queue)
	}
}

func TestVMSuggest(t *testing.T) {
	web1 := testVM(KVM, VM_RUNNING).(*KvmVM)
	web1.ID, web1.Name = 1, "web1"
	web2 := testVM(KVM, VM_QUIT).(*KvmVM)
	web2.ID, web2.Name = 2, "web2"
	db1 := testVM(CONTAINER, VM_RUNNING).(*ContainerVM)
	db1.ID, db1.Name = 3, "db1"

	ns := &Namespace{
		Name:  "vm-suggest-test",
		Hosts: map[string]bool{hostname: true},
		VMs:   VMs{m: map[int]VM{1: web1, 2: web2, 3: db1}},
	}
	addTestNamespace(t, ns)

	tests := []struct {
		prefix string
		mask   VMState
		wild   bool
		want   []string
	}{
		{"web", VM_ANY_STATE, false, []string{"web1", "web2"}},
		{"web", VM_RUNNING, true, []string{"web1"}},
		{"web", VM_QUIT | VM_ERROR, false, []string{"web2"}},
		{"", VM_ANY_STATE, false, []string{"db1", "web1", "web2"}},
		{"", VM_RUNNING, true, []string{Wildcard, "db1", "web1"}},
		{Wildcard[:1], VM_ANY_STATE, true, []string{Wildcard}},
		{Wildcard[:1], VM_ANY_STATE, false, []string{}},
		{"d", VM_ANY_STATE, true, []string{"db1"}},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("%q/%v/%v", tt.prefix, tt.mask, tt.wild), func(t *testing.T) {
			got := cliVMSuggest(ns, tt.prefix, tt.mask, tt.wild)
			sort.Strings(got)
			sort.Strings(tt.want)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("suggestions = %v, want %v", got, tt.want)
			}
		})
	}
}
