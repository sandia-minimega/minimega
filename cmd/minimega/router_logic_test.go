// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	"pgregory.net/rapid"
)

// rtrTAll has an argument list for each router command that changes the config.
const rtrTAll = `log level debug
rid 1.1.1.1
interface 0 10.0.0.1/24
interface 1 dhcp
interface 1 10.0.2.1/24
interface 2 2001:db8::1/64
interface 7 11.0.0.1/32 lo
interface 8 11.0.0.2/32 lo
dhcp 10.0.0.1 range 10.0.0.2 10.0.0.9
dhcp 10.0.0.1 router 10.0.0.1
dhcp 10.0.0.1 dns 10.0.0.3
dhcp 10.0.0.1 static 00:11:22:33:44:55 10.0.0.5
dhcp 10.0.0.1 static 00:11:22:33:44:66 10.0.0.6
dhcp 10.0.0.1 netmask 255.255.255.0
dhcp 10.0.1.1 relay 10.0.0.2
dns 10.0.0.5 h.example
dns 10.0.0.5 i.example
dns 10.0.0.6 j.example
upstream 8.8.8.8
dnsmasq address=/x.example/10.0.0.6
dnsmasq "txt-record=a,\"b # c\""
gw 10.0.0.254
ra 2001:db8::
ra 2001:db8:1::
route static 12.0.0.0/24 10.0.0.7
route static 15.0.0.0/24 10.0.0.9
route static 13.0.0.0/24 0 out
route static 14.0.0.0/24 10.0.0.8 out
route static 16.0.0.0/24 10.0.0.8 other
route ospf 0 1
route ospf 0 2
route ospf 0 1 cost 10
route ospf 0 1 password "\"a b\""
route ospf 0 export 10.0.0.0/24
route ospf 0 export out
route ospf 1 2
route bgp b local 10.0.0.1 100
route bgp b neighbor 20.0.0.1 200
route bgp b rrclient
route bgp b export all x
route bgp b export filter out
route bgp c local 10.0.0.1 101
route bgp c neighbor 20.0.0.2 201
fw default drop
fw accept in 0 10.0.0.5:80 tcp
fw reject out 1 10.0.0.0/24 10.0.0.5 udp
fw drop out 1 10.0.0.0/24:99 10.0.0.5 udp
fw accept out 2 [2001:db8::/64]:99 [2001:db8:1::5]:80 tcp
fw chain web action accept 10.0.0.5:443 tcp
fw chain web action drop 10.0.0.9:1 10.0.0.5:2 tcp
fw chain web action reject 10.0.0.9 tcp
fw chain web default action accept
fw chain low default action reject
fw chain mid default action drop
fw chain web apply in 0
fw chain web apply out 2`

// rtrTAllConfig is the config of a router after the commands of rtrTAll.
const rtrTAllConfig = `log level debug
ip flush
ip add 0 10.0.0.1/24
ip add 1 dhcp
ip add 1 10.0.2.1/24
ip add 2 2001:db8::1/64
ip add lo 11.0.0.1/32
ip add lo 11.0.0.2/32
dnsmasq flush
dnsmasq dhcp range 10.0.0.1 10.0.0.2 10.0.0.9
dnsmasq dhcp netmask 10.0.0.1 255.255.255.0
dnsmasq dhcp option router 10.0.0.1 10.0.0.1
dnsmasq dhcp option dns 10.0.0.1 10.0.0.3
dnsmasq dhcp static 10.0.0.1 00:11:22:33:44:55 10.0.0.5
dnsmasq dhcp static 10.0.0.1 00:11:22:33:44:66 10.0.0.6
dnsmasq dhcp relay 10.0.1.1 10.0.0.2
dnsmasq dns 10.0.0.5 h.example
dnsmasq dns 10.0.0.5 i.example
dnsmasq dns 10.0.0.6 j.example
dnsmasq upstream 8.8.8.8
route add default gw 10.0.0.254
dnsmasq ra 2001:db8::
dnsmasq ra 2001:db8:1::
dnsmasq custom "address=/x.example/10.0.0.6"
dnsmasq custom "txt-record=a,\"b # c\""
dnsmasq commit
bird flush
bird static 12.0.0.0/24 10.0.0.7 null
bird static 15.0.0.0/24 10.0.0.9 null
bird static 13.0.0.0/24 null out
bird static 14.0.0.0/24 10.0.0.8 out
bird static 16.0.0.0/24 10.0.0.8 other
bird ospf 0 1
bird ospf 0 2
bird ospf 0 1 "cost" "10"
bird ospf 0 1 "password" "\"a b\""
bird ospf 0 filter 10.0.0.0/24
bird ospf 0 filter out
bird ospf 1 2
bird bgp b local 10.0.0.1 100
bird bgp b neighbor 20.0.0.1 200
bird bgp b rrclient
bird bgp b filter all
bird bgp b filter out
bird bgp c local 10.0.0.1 101
bird bgp c neighbor 20.0.0.2 201
bird routerid 1.1.1.1
bird commit
fw flush
fw default drop
fw chain web action accept 10.0.0.5:443 tcp
fw chain web action drop 10.0.0.9:1 10.0.0.5:2 tcp
fw chain web action reject 10.0.0.9 tcp
fw chain web default action accept
fw chain low default action reject
fw chain mid default action drop
fw accept in 0 10.0.0.5:80 tcp
fw chain web apply in 0
fw reject out 1 10.0.0.0/24 10.0.0.5 udp
fw drop out 1 10.0.0.0/24:99 10.0.0.5 udp
fw accept out 2 [2001:db8::/64]:99 [2001:db8:1::5]:80 tcp
fw chain web apply out 2`

// rtrTNamespace returns a namespace with a cc server and the VM rtr, which has
// 3 interfaces.
func rtrTNamespace(t *testing.T) (*Namespace, *KvmVM) {
	t.Helper()

	vm := vmTKVM(t, 1, "rtr", NetConfig{}, NetConfig{}, NetConfig{})
	vm.UUID = "rtr-uuid"
	ns := vmcTNamespace(t, vm)

	cc, err := ron.NewServer(t.TempDir(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cc.Destroy)
	ns.ccServer, ns.routers = cc, map[int]*Router{}

	return ns, vm
}

// rtrTFull is rtrTNamespace that also runs each command of rtrTAll.
func rtrTFull(t *testing.T) (*Namespace, *Router) {
	t.Helper()

	ns, vm := rtrTNamespace(t)
	for _, l := range strings.Split(rtrTAll, "\n") {
		runCmdOK(t, ns, "router rtr "+l)
	}

	return ns, ns.FindRouter(vm)
}

// rtrTLines returns the config of r as the scanner of the guest splits it.
func rtrTLines(t rapid.TB, r *Router) []string {
	t.Helper()

	var b bytes.Buffer
	if err := r.writeConfig(&b); err != nil {
		t.Fatal(err)
	}

	var lines []string
	s := bufio.NewScanner(&b)
	for s.Scan() {
		lines = append(lines, s.Text())
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}

	return lines
}

// rtrTSorted sorts the lines between the flush and commit lines of a config,
// because writeConfig writes its maps in a random order.
func rtrTSorted(lines []string) []string {
	res, start := slices.Clone(lines), 0
	for i, l := range res {
		if strings.HasSuffix(l, " flush") || strings.HasSuffix(l, " commit") {
			slices.Sort(res[start:i])
			start = i + 1
		}
	}
	slices.Sort(res[start:])

	return res
}

// rtrTGuestEnv makes this test binary run as the guest of rtrTGuest.
const rtrTGuestEnv = "MM_TEST_RTR_GUEST"

// rtrTGuestReply is what the guest reads from one line.
type rtrTGuestReply struct {
	Err     string
	Pattern string
	Args    map[string]string
}

// init runs the guest: it reads the patterns, and then replies to each line.
func init() {
	if os.Getenv(rtrTGuestEnv) != "1" {
		return
	}

	in, out := json.NewDecoder(os.Stdin), json.NewEncoder(os.NewFile(3, "replies"))

	var patterns [][]string
	if err := in.Decode(&patterns); err != nil {
		os.Exit(2)
	}
	minicli.Reset()
	for _, p := range patterns {
		minicli.MustRegister(&minicli.Handler{Patterns: p, Call: func(*minicli.Command, chan<- minicli.Responses) {}})
	}

	for {
		var line string
		if in.Decode(&line) != nil {
			os.Exit(0)
		}

		var r rtrTGuestReply
		if c, err := minicli.Compile(line); err != nil {
			r.Err = err.Error()
		} else if c == nil {
			r.Err = "empty line"
		} else {
			r.Pattern, r.Args = c.Pattern(), c.StringArgs
		}
		if out.Encode(r) != nil {
			os.Exit(3)
		}
	}
}

// rtrTGuestPatterns reads the pattern list of each handler from the source of
// cmd/minirouter.
func rtrTGuestPatterns(t testing.TB) [][]string {
	t.Helper()

	names, err := filepath.Glob("../minirouter/*.go")
	if err != nil {
		t.Fatal(err)
	}

	var res [][]string
	inspect := func(n ast.Node) bool {
		kv, ok := n.(*ast.KeyValueExpr)
		if !ok {
			return true
		}
		if k, ok := kv.Key.(*ast.Ident); !ok || k.Name != "Patterns" {
			return true
		}

		list, ok := kv.Value.(*ast.CompositeLit)
		if !ok {
			t.Fatalf("the patterns are a %T, want a list", kv.Value)
		}
		var patterns []string
		for _, e := range list.Elts {
			lit, ok := e.(*ast.BasicLit)
			if !ok {
				t.Fatalf("a pattern is a %T, want a string", e)
			}
			p, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatal(err)
			}
			patterns = append(patterns, p)
		}
		res = append(res, patterns)

		return true
	}
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, inspect)
	}
	if len(res) == 0 {
		t.Fatal("no patterns in ../minirouter")
	}

	return res
}

// rtrTGuest starts a guest with the patterns of cmd/minirouter. It returns a
// function that gives a line to the guest.
func rtrTGuest(t testing.TB) func(line string) rtrTGuestReply {
	t.Helper()

	patterns := rtrTGuestPatterns(t)

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	replies, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { replies.Close() })

	cmd := exec.Command(exe)
	// a race build waits 1 s before it exits
	cmd.Env = append(os.Environ(), rtrTGuestEnv+"=1", "GORACE=atexit_sleep_ms=0")
	// stdout has the log
	cmd.ExtraFiles = []*os.File{w}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	err = cmd.Start()
	w.Close()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stdin.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("guest: %v", err)
		}
	})

	enc, dec := json.NewEncoder(stdin), json.NewDecoder(replies)
	if err := enc.Encode(patterns); err != nil {
		t.Fatal(err)
	}

	// the target of a fuzz test cannot use t, so an error goes in the reply
	return func(line string) rtrTGuestReply {
		var r rtrTGuestReply
		if err := enc.Encode(line); err != nil {
			r.Err = err.Error()
		} else if err := dec.Decode(&r); err != nil {
			r.Err = err.Error()
		}

		return r
	}
}

// The guest reads each line of a config that has each router feature.
func TestRouterConfigOnGuest(t *testing.T) {
	_, r := rtrTFull(t)

	got := rtrTLines(t, r)
	if d := cmp.Diff(rtrTSorted(strings.Split(rtrTAllConfig, "\n")), rtrTSorted(got)); d != "" {
		t.Errorf("config (-want +got):\n%s", d)
	}

	guest := rtrTGuest(t)
	for _, l := range got {
		if reply := guest(l); reply.Err != "" {
			t.Errorf("the guest refuses %q: %v", l, reply.Err)
		}
	}
}

// Bug: the router commands used the routers of a namespace with no lock.
func TestRouterConcurrentCommands(t *testing.T) {
	const runs = 20

	ns, vm := rtrTNamespace(t)
	for i := range runs {
		ns.VMs.m[10+i] = vmTKVM(t, 10+i, fmt.Sprintf("r%d", i))
	}
	runCmdOK(t, ns, "router rtr gw 10.0.0.254")

	cliTParallel(runs,
		func(i int) { runCmdOK(t, ns, fmt.Sprintf("router rtr dns 10.0.0.%d h", i)) },
		func(i int) { runCmdOK(t, ns, fmt.Sprintf("router r%d gw 10.0.0.1", i)) },
		func(int) { runCmdOK(t, ns, "router rtr") })

	n := 0
	for _, l := range rtrTLines(t, ns.FindRouter(vm)) {
		if strings.HasPrefix(l, "dnsmasq dns ") {
			n++
		}
	}
	if n != runs {
		t.Errorf("rtr has %d DNS records, want %d", n, runs)
	}
	for i := range runs {
		if ns.FindRouter(ns.VMs.m[10+i]) == nil {
			t.Errorf("r%d has no router", i)
		}
	}

	cliTParallel(runs,
		func(i int) { runCmdOK(t, ns, fmt.Sprintf("router r%d gw 10.0.0.2", i)) },
		func(int) { runCmdOK(t, ns, "clear router") })
}

// rtrTAll has each router command that changes the config.
func TestRouterAllCommands(t *testing.T) {
	seen := map[string]bool{}
	for _, l := range strings.Split(rtrTAll, "\n") {
		seen[minicli.MustCompile("router rtr "+l).Pattern()] = true
	}

	var missing []string
	for _, v := range routerCLIHandlers[0].PatternItems {
		if p := minicli.PatternItems(v).String(); !seen[p] {
			missing = append(missing, p)
		}
	}
	if d := cmp.Diff([]string{"router <vm>", "router <vm> commit"}, missing); d != "" {
		t.Errorf("commands that rtrTAll does not have (-want +got):\n%s", d)
	}
}

// The config does not have the name of the VM, so the name can have a backslash.
func TestRouterVMNameBackslash(t *testing.T) {
	ns, vm := rtrTNamespace(t)
	vm.Name = `a\b`

	runCmdOK(t, ns, `router "a\\b" interface 0 10.0.0.1/24`)
	runCmdOK(t, ns, `router "a\\b" commit`)

	got := readFile(t, filepath.Join(*f_iomBase, ns.Name, `minirouter-a\b`))
	if !strings.Contains(got, "\nip add 0 10.0.0.1/24\n") {
		t.Errorf("the commit has no addresses:\n%s", got)
	}
}

// rtrTOptionProperty checks that the guest reads an OSPF option, its value, and
// a custom dnsmasq line as the user gave them.
func rtrTOptionProperty(guest func(string) rtrTGuestReply) func(*rapid.T) {
	return func(t *rapid.T) {
		option := rapid.StringN(1, 20, -1).Draw(t, "option")
		value := rapid.String().Draw(t, "value")
		custom := rapid.StringN(1, 20, -1).Draw(t, "custom")

		r := NewRouter(1)
		r.RouteOSPFOption("0", "0", option, value)
		want := []map[string]string{{"area": "0", "network": "0", "option": option, "value": value}}
		if r.DnsmasqAdd(custom) == nil {
			want = append([]map[string]string{{"line": strings.TrimSpace(custom)}}, want...)
		}

		var got []map[string]string
		for _, l := range rtrTLines(t, r) {
			reply := guest(l)
			if reply.Err != "" {
				t.Fatalf("the guest refuses %q: %v", l, reply.Err)
			}
			if reply.Args["option"] != "" || reply.Args["line"] != "" {
				got = append(got, reply.Args)
			}
		}
		if d := cmp.Diff(want, got); d != "" {
			t.Errorf("arguments on the guest (-want +got):\n%s", d)
		}
	}
}

// Bug: an OSPF option with a character such as U+00A0 got an escape that the
// guest refuses.
func TestRouterOSPFOptionOnGuest(t *testing.T) {
	rapid.Check(t, rtrTOptionProperty(rtrTGuest(t)))
}

func FuzzRouterOptionOnGuest(f *testing.F) {
	f.Fuzz(rapid.MakeFuzz(rtrTOptionProperty(rtrTGuest(f))))
}

// Bug: a commit that did not write the whole config succeeded. Later, it emptied
// the file that the cc commands of the last commit send.
func TestRouterCommitErrors(t *testing.T) {
	const old = "the config of the last commit"

	// lastCommit is a setup that writes the file, and then calls next
	lastCommit := func(next func(tmp string) error) func(dir, file, tmp string) error {
		return func(_, file, tmp string) error {
			return errors.Join(os.WriteFile(file, []byte(old), 0o644), next(tmp))
		}
	}

	for _, tc := range []struct {
		name  string
		setup func(dir, file, tmp string) error
		want  string // DIR, FILE, and TMP are the arguments of setup
		keeps bool   // the file of the last commit stays
	}{
		{"full disk", lastCommit(func(tmp string) error { return os.Symlink("/dev/full", tmp) }), "write TMP: no space left on device", true},
		{"sync", lastCommit(func(tmp string) error { return syscall.Mkfifo(tmp, 0o600) }), "sync TMP: invalid argument", true},
		{"open", lastCommit(func(tmp string) error { return os.MkdirAll(filepath.Join(tmp, "x"), 0o755) }), "open TMP: is a directory", true},
		{"file is a folder", func(_, file, _ string) error { return os.Mkdir(file, 0o755) }, "rename TMP FILE: file exists", false},
		{"folder is a file", func(dir, _, _ string) error {
			if err := os.Remove(dir); err != nil {
				return err
			}
			return os.WriteFile(dir, nil, 0o644)
		}, "mkdir DIR: not a directory", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns, vm := rtrTNamespace(t)
			dir := filepath.Join(*f_iomBase, ns.Name)
			file := filepath.Join(dir, "minirouter-rtr")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			tmp := filepath.Join(dir, ".tmp-minirouter-rtr")
			if err := tc.setup(dir, file, tmp); err != nil {
				t.Fatal(err)
			}
			id := ns.ccServer.NewCommand(&ron.Command{Prefix: "minirouter-rtr"})
			runCmdOK(t, ns, "router rtr interface 0 10.0.0.1/24")

			want := strings.NewReplacer("DIR", dir, "FILE", file, "TMP", tmp).Replace(tc.want)
			if got := runCmd(t, ns, "router rtr commit")[0].Error; got != want {
				t.Errorf("got %q, want %q", got, want)
			}
			if tc.keeps {
				if got := readFile(t, file); got != old {
					t.Errorf("the failed commit left the file %q, want %q", got, old)
				}
			}
			if fi, err := os.Lstat(tmp); err == nil && !fi.IsDir() {
				t.Error("the failed commit left its temporary file")
			}
			if cmds := ns.ccServer.GetCommands(); len(cmds) != 1 || cmds[id] == nil {
				t.Errorf("the failed commit changed the cc commands: %v", cmds)
			}
			if l := rtrTLines(t, ns.FindRouter(vm)); !slices.Contains(l, "ip add 0 10.0.0.1/24") {
				t.Errorf("the next commit has no addresses: %q", l)
			}
		})
	}
}

// Bug: a second commit lost the addresses when the guest did not run the first
// one. A guest that rebooted after a commit with no address change had none.
func TestRouterCommitKeepsIPs(t *testing.T) {
	ns, vm := rtrTNamespace(t)

	commit := func() string {
		t.Helper()
		runCmdOK(t, ns, "router rtr commit")
		return readFile(t, filepath.Join(*f_iomBase, ns.Name, "minirouter-rtr"))
	}

	runCmdOK(t, ns, "router rtr interface 0 10.0.0.1/24")
	runCmdOK(t, ns, "router rtr interface 1 11.0.0.1/32 lo")
	const adds = "\nip add 0 10.0.0.1/24\nip add lo 11.0.0.1/32\n"
	for i := range 3 {
		if got := commit(); !strings.Contains(got, "\nip flush"+adds) {
			t.Fatalf("commit %d has no addresses:\n%s", i, got)
		}
	}

	cmds := ns.ccServer.GetCommands()
	var got [][]string
	for _, id := range slices.Sorted(maps.Keys(cmds)) {
		c := cmds[id]
		got = append(got, append(slices.Clone(c.Command), c.FilesSend...))
		if d := cmp.Diff(&ron.Filter{UUID: "rtr-uuid"}, c.Filter); c.Prefix != "minirouter-rtr" || d != "" {
			t.Errorf("command %d: prefix %q, filter (-want +got):\n%s", id, c.Prefix, d)
		}
	}
	want := [][]string{
		{"rm", "/tmp/miniccc/files/minirouter-rtr"},
		{"minirouter-rtr"},
		{"minirouter", "-u", "/tmp/miniccc/files/minirouter-rtr"},
	}
	if d := cmp.Diff(want, got); d != "" {
		t.Errorf("cc commands (-want +got):\n%s", d)
	}

	if files, err := os.ReadDir(filepath.Join(*f_iomBase, ns.Name)); err != nil || len(files) != 1 {
		t.Errorf("files after the commits: %v, %v, want only minirouter-rtr", files, err)
	}

	ns.ccServer.ClearCommands()
	if got := commit(); !strings.Contains(got, adds) {
		t.Errorf("the commit after the delete of the commands has no addresses:\n%s", got)
	}

	r := ns.FindRouter(vm)
	for _, tc := range []struct {
		name, prefix, ran string
		flush             bool
	}{
		{"a different VM ran the last commit", "minirouter-rtr", "other-uuid", true},
		{"a different command has the ID", "other", "rtr-uuid", true},
		{"the guest ran the last commit", "minirouter-rtr", "rtr-uuid", false},
	} {
		r.ipsCommand = ns.ccServer.NewCommand(&ron.Command{Prefix: tc.prefix, CheckedIn: []string{tc.ran}})
		got := commit()
		if !strings.Contains(got, adds) {
			t.Errorf("%v: the commit has no addresses:\n%s", tc.name, got)
		}
		if strings.Contains(got, "\nip flush\n") != tc.flush {
			t.Errorf("%v: want a flush %v, got:\n%s", tc.name, tc.flush, got)
		}
	}

	// the last commit had no flush, so none is pending
	if got := commit(); strings.Contains(got, "\nip flush\n") || !strings.Contains(got, adds) {
		t.Errorf("the commit after one with no flush has a flush or no addresses:\n%s", got)
	}
}

// The default namespace has no folder: a commit writes to the files folder itself.
func TestRouterCommitDefaultNamespace(t *testing.T) {
	ns := nsTNew(t, DefaultNamespace)
	vm := vmTKVM(t, 1, "rtr", NetConfig{})
	vm.Namespace = ns.Name
	ns.VMs.m[1] = vm

	runCmdOK(t, ns, "router rtr interface 0 10.0.0.1/24")
	runCmdOK(t, ns, "router rtr commit")

	if got := readFile(t, filepath.Join(*f_iomBase, "minirouter-rtr")); !strings.Contains(got, "\nip add 0 10.0.0.1/24\n") {
		t.Errorf("the config does not have the address:\n%s", got)
	}
}

// Bug: the router did not know an interface that "vm net add" gave to its VM.
func TestRouterNewInterface(t *testing.T) {
	ns, vm := rtrTNamespace(t)
	runCmdOK(t, ns, "router rtr interface 0 10.0.0.1/24")
	runCmdOK(t, ns, "router rtr fw drop in 0 10.0.0.5 tcp")

	vm.Networks = append(vm.Networks, NetConfig{})
	if got := runCmdOK(t, ns, "router rtr")[0].Response; !strings.Contains(got, "\nNetwork: 3: []\n") {
		t.Errorf("the summary does not have the new interface:\n%s", got)
	}

	vm.Networks = append(vm.Networks, NetConfig{})
	for _, args := range []string{"interface 4 10.0.4.1/24", "fw accept out 4 10.0.4.5 tcp"} {
		runCmdOK(t, ns, "router rtr "+args)
	}
	got := rtrTLines(t, ns.FindRouter(vm))
	for _, l := range []string{
		"ip add 0 10.0.0.1/24", "fw drop in 0 10.0.0.5 tcp",
		"ip add 4 10.0.4.1/24", "fw accept out 4 10.0.4.5 tcp",
	} {
		if !slices.Contains(got, l) {
			t.Errorf("no line %q in %q", l, got)
		}
	}

	// the interfaces stay when their addresses go away, and no others appear
	for _, args := range []string{" 4", ""} {
		runCmdOK(t, ns, "clear router rtr interface"+args)
		runCmdOK(t, ns, "router rtr interface 4 10.0.4.1/24")
		for _, bad := range []string{"interface 5 10.0.5.1/24", "fw accept out 5 10.0.5.5 tcp"} {
			if got, want := runCmdErr(t, ns, "router rtr "+bad), "no such network index: 5"; got != want {
				t.Errorf("%v: got %q, want %q", bad, got, want)
			}
		}
	}
}

// Bug: the first commit after "clear router" left the old addresses in the guest.
func TestRouterCommitAfterClear(t *testing.T) {
	ns, _ := rtrTNamespace(t)
	runCmdOK(t, ns, "router rtr interface 0 10.0.0.1/24")
	runCmdOK(t, ns, "router rtr commit")

	runCmdOK(t, ns, "clear router")
	runCmdOK(t, ns, "router rtr gw 10.0.0.254")
	runCmdOK(t, ns, "router rtr commit")

	got := readFile(t, filepath.Join(*f_iomBase, ns.Name, "minirouter-rtr"))
	if !strings.Contains(got, "\nip flush\n") || strings.Contains(got, "\nip add ") {
		t.Errorf("the commit does not only remove the addresses:\n%s", got)
	}
}

// Bug: the guest split a value at a space, cut it at a #, and skipped a line with
// a quote or an empty value.
func TestRouterArgsUnquoted(t *testing.T) {
	ns, _ := rtrTNamespace(t)
	for _, l := range strings.Split(rtrTAll, "\n") {
		for k, v := range minicli.MustCompile("router rtr " + l).StringArgs {
			if k == "vm" || k == "option" || k == "value" {
				continue
			}

			for _, bad := range []string{"", v + " x", v + "#x", v + `\nx`} {
				c := minicli.MustCompile("router rtr " + l)
				c.StringArgs[k] = bad

				want := fmt.Sprintf("%v must not have a space, a quote, or a #: %q", k, bad)
				if bad == "" {
					want = k + " must not be empty"
				} else if strings.Contains(bad, `\`) {
					want = fmt.Sprintf("%v must not have a backslash: %q", k, bad)
				}
				if got := fmt.Sprint(cliRouter(ns, c, &minicli.Response{})); got != want {
					t.Errorf("%v: %q in %v: got %q, want %q", l, bad, k, got, want)
				}
			}
		}
	}

	// the check accepts a value only when the guest reads it as it is
	t.Run("guest", func(t *testing.T) {
		guest := rtrTGuest(t)
		rapid.Check(t, func(t *rapid.T) {
			v := rapid.OneOf(rapid.String(), rapid.StringOf(rapid.SampledFrom([]rune("a.#'\"\\ \t\u00a0")))).Draw(t, "value")
			reply := guest("dnsmasq dns " + v + " h")
			reads := reply.Err == "" && reply.Args["ip"] == v && reply.Args["host"] == "h"
			if err := checkUnquoted(map[string]string{"ip": v}); (err == nil) != reads {
				t.Fatalf("%q: check %v, but the guest gives %+v", v, err, reply)
			}
		})
	})
}

// Bug: a router with no IPv4 address sent the ID 0.0.0.0, which bird6 refuses.
func TestRouterNoIPv4ID(t *testing.T) {
	ns, vm := rtrTNamespace(t)
	runCmdOK(t, ns, "router rtr interface 0 2001:db8::1/64")
	runCmdOK(t, ns, "router rtr interface 1 dhcp")

	for _, tc := range []struct{ args, want string }{
		{"rid 0.0.0.0", ""}, // the default
		{"rid 0.0.0.1", "bird routerid 0.0.0.1"},
		{"rid 0.0.0.0", ""},
		{"interface 1 10.0.0.1/24", "bird routerid 10.0.0.1"},
		// the highest address, which is not on the first or the last interface
		{"interface 0 9.0.0.1/24", "bird routerid 10.0.0.1"},
		{"interface 2 2.0.0.1/24", "bird routerid 10.0.0.1"},
	} {
		runCmdOK(t, ns, "router rtr "+tc.args)

		got := ""
		for _, l := range rtrTLines(t, ns.FindRouter(vm)) {
			if strings.HasPrefix(l, "bird routerid") {
				got = l
			}
		}
		if got != tc.want {
			t.Errorf("after %q: got the line %q, want %q", tc.args, got, tc.want)
		}
	}
}

// Bug: the guest dropped a route with the next hop 0 and no name.
func TestRouterRejectRoute(t *testing.T) {
	ns, vm := rtrTNamespace(t)
	for _, args := range []string{
		"route static 12.0.0.0/24 0",
		"route static 13.0.0.0/24 0 out",
		"route static 14.0.0.0/24 10.0.0.7",
		"route static 2001:db8::/64 2001:db8:1::7",
	} {
		runCmdOK(t, ns, "router rtr "+args)
	}
	// a reject route for IPv6 breaks the config of the IPv4 bird in the guest
	for _, args := range []string{"2001:db8:2::/64 0", "2001:db8:2::/64 0 out", "2001:db8:2::/64 null out"} {
		if got, want := runCmdErr(t, ns, "router rtr route static "+args), "an IPv6 route needs a next hop: 2001:db8:2::/64"; got != want {
			t.Errorf("route static %v: got %q, want %q", args, got, want)
		}
	}

	var got []string
	for _, l := range rtrTLines(t, ns.FindRouter(vm)) {
		if strings.HasPrefix(l, "bird static ") {
			got = append(got, l)
		}
	}
	slices.Sort(got)
	want := []string{
		"bird static 12.0.0.0/24 null null",
		"bird static 13.0.0.0/24 null out",
		"bird static 14.0.0.0/24 10.0.0.7 null",
		"bird static 2001:db8::/64 2001:db8:1::7 null",
	}
	if d := cmp.Diff(want, got); d != "" {
		t.Errorf("static routes (-want +got):\n%s", d)
	}

	if got := runCmdOK(t, ns, "router rtr")[0].Response; !strings.Contains(got, "\n12.0.0.0/24\t0\n") {
		t.Errorf("the summary does not have the next hop 0:\n%s", got)
	}
}

// Bug: BIRD refused the whole config for a BGP address that is not IPv4.
func TestRouterBGPAddress(t *testing.T) {
	ns, vm := rtrTNamespace(t)
	for _, side := range []string{"local", "neighbor"} {
		for _, ip := range []string{"2001:db8::1", "foo", "10.0.0.1/24", "::ffff:10.0.0.1"} {
			got := runCmdErr(t, ns, "router rtr route bgp b "+side+" "+ip+" 100")
			if want := "invalid BGP address: " + ip + ", want IPv4"; got != want {
				t.Errorf("%v %v: got %q, want %q", side, ip, got, want)
			}
		}
	}
	if r := ns.FindRouter(vm); len(r.bgpRoutes) != 0 {
		t.Errorf("the refused commands made a BGP process:\n%v", r)
	}
}

// Bug: a commit with a BGP process that has only one side succeeded, but BIRD
// refuses the whole config.
func TestRouterCommitBGPOneSide(t *testing.T) {
	ns, _ := rtrTNamespace(t)
	const local, neighbor = "route bgp b local 10.0.0.1 100", "route bgp b neighbor 20.0.0.1 200"
	runCmdOK(t, ns, "router rtr route bgp c local 10.0.0.1 100")
	runCmdOK(t, ns, "router rtr route bgp c neighbor 20.0.0.1 200")
	runCmdOK(t, ns, "router rtr commit")

	// state returns the IDs of the cc commands and the config file
	state := func() string {
		file := readFile(t, filepath.Join(*f_iomBase, ns.Name, "minirouter-rtr"))
		return fmt.Sprintf("%v\n%v", slices.Sorted(maps.Keys(ns.ccServer.GetCommands())), file)
	}

	for _, tc := range []struct{ cmds, want string }{
		{"router rtr route bgp b export all x", "bgp process b has no local address"},
		{"router rtr " + local, "bgp process b has no neighbor address"},
		{"clear router rtr route bgp b\nrouter rtr " + neighbor, "bgp process b has no local address"},
		{"router rtr " + local, ""},
		{"clear router rtr route bgp b neighbor", "bgp process b has no neighbor address"},
	} {
		for _, cmd := range strings.Split(tc.cmds, "\n") {
			runCmdOK(t, ns, cmd)
		}
		before := state()
		if got := runCmd(t, ns, "router rtr commit")[0].Error; got != tc.want {
			t.Errorf("commit after %q: got %q, want %q", tc.cmds, got, tc.want)
		}
		if d := cmp.Diff(before, state()); tc.want != "" && d != "" {
			t.Errorf("the failed commit after %q changed the cc commands or the file (-before +after):\n%s", tc.cmds, d)
		}
	}

	// the error names the first process. A random order can be the sorted one by chance
	runCmdOK(t, ns, "router rtr route bgp a local 10.0.0.1 100")
	for range 20 {
		if got, want := runCmdErr(t, ns, "router rtr commit"), "bgp process a has no neighbor address"; got != want {
			t.Fatalf("commit with two incomplete processes: got %q, want %q", got, want)
		}
	}
}
