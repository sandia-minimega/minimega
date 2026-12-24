// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// ccTMount replaces the mount system call until the test ends.
func ccTMount(t *testing.T, mount func(addr string, port int, path string) error) {
	t.Helper()

	old := ccMountSyscall
	ccMountSyscall = func(source, target, fstype string, _ uintptr, data string) error {
		port, ok := strings.CutPrefix(data, "trans=tcp,port=")
		port, rest, _ := strings.Cut(port, ",")
		n, err := strconv.Atoi(port)
		if want := fmt.Sprintf("version=9p2000,msize=%d", ccMountMsize); fstype != "9p" || !ok || err != nil || rest != want {
			return fmt.Errorf("mount of type %v with the options %q", fstype, data)
		}
		return mount(source, n, target)
	}
	t.Cleanup(func() { ccMountSyscall = old })
}

// ccTPeer answers the "cc mount" commands to other hosts until the test ends.
func ccTPeer(t *testing.T, answer func(c *minicli.Command, host string) (minicli.Responses, error)) {
	t.Helper()

	old := ccMountSend
	ccMountSend = func(c *minicli.Command, hosts string) (<-chan minicli.Responses, error) {
		resps, err := answer(c, hosts)
		if err != nil {
			return nil, err
		}
		out := make(chan minicli.Responses, 1)
		out <- resps
		close(out)
		return out, nil
	}
	t.Cleanup(func() { ccMountSend = old })
}

// ccTSent returns a function that returns the "mesh send" commands since its
// last call, sorted. They are not in the history.
func ccTSent(t *testing.T) func() []string {
	t.Helper()

	var mu sync.Mutex
	var sent []string
	old := minicli.Preprocessor
	minicli.Preprocessor = func(c *minicli.Command) error {
		if strings.HasPrefix(c.Original, "mesh send") {
			mu.Lock()
			defer mu.Unlock()
			sent = append(sent, c.Original)
		}
		return old(c)
	}
	t.Cleanup(func() { minicli.Preprocessor = old })

	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		s := sent
		sent = nil
		slices.Sort(s)
		return s
	}
}

// Bug: after a failed mount of a VM on another host, that host kept the session,
// so each later "cc mount" of the VM failed.
func TestCCMountRemote(t *testing.T) {
	ns := nsTNew(t, "mounthost")
	vm := ccTVM(t, ns, 1, "vm", nil)
	sent := ccTSent(t)
	dir := t.TempDir()

	reply := func(resps ...*minicli.Response) (minicli.Responses, error) { return resps, nil }
	for _, tc := range []struct {
		name, host string
		reply      func() (minicli.Responses, error)
		mountErr   error
		want       string
		clear      bool
	}{
		{"mounted", "127.0.0.1", func() (minicli.Responses, error) { return reply(&minicli.Response{Response: "7"}) }, nil, "", false},
		{"mount fails", "127.0.0.1", func() (minicli.Responses, error) { return reply(&minicli.Response{Response: "7"}) }, syscall.ENOTDIR, "not a directory", true},
		{"unknown address", "h[", func() (minicli.Responses, error) { return reply(&minicli.Response{Response: "7"}) }, nil, "lookup h[: no such host", true},
		{"refused", "127.0.0.1", func() (minicli.Responses, error) {
			return reply(&minicli.Response{Error: "already connected to b:9"}, &minicli.Response{Response: "7"})
		}, nil, "already connected to b:9", false},
		{"no port", "127.0.0.1", func() (minicli.Responses, error) { return reply() }, nil, "unable to find UFS port", false},
		{"not a port", "127.0.0.1", func() (minicli.Responses, error) { return reply(&minicli.Response{Response: "x"}) }, nil, `strconv.Atoi: parsing "x": invalid syntax`, false},
		{"send fails", "127.0.0.1", func() (minicli.Responses, error) { return nil, errors.New("no route") }, nil, "no route", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm.Host = tc.host
			var asked []string
			ccTPeer(t, func(c *minicli.Command, host string) (minicli.Responses, error) {
				asked = append(asked, host+" "+c.Original+" "+c.Source)
				return tc.reply()
			})
			var mounted []string
			ccTMount(t, func(addr string, port int, path string) error {
				mounted = append(mounted, fmt.Sprint(addr, port, path))
				return tc.mountErr
			})
			nsTUnmount(t, func(string) error { return nil })

			if got := runCmd(t, ns, "cc mount vm "+dir)[0].Error; got != tc.want {
				t.Errorf("error = %q, want %q", got, tc.want)
			}
			if want := []string{tc.host + " namespace mounthost cc mount " + vm.UUID + " mounthost"}; !slices.Equal(asked, want) {
				t.Errorf("sent %q, want %q", asked, want)
			}
			var want []string
			if tc.clear {
				want = []string{fmt.Sprintf(`mesh send %q namespace "mounthost" clear cc mount %v`, tc.host, vm.UUID)}
			}
			if diff := cmp.Diff(want, sent()); diff != "" {
				t.Errorf("commands after the mount (-want +got):\n%s", diff)
			}
			var rows [][]string
			if tc.want == "" {
				rows = [][]string{{"vm", vm.UUID, tc.host + ":7", dir}}
				if want := []string{fmt.Sprint("127.0.0.1", 7, dir)}; !slices.Equal(mounted, want) {
					t.Errorf("mounted %q, want %q", mounted, want)
				}
			}
			if diff := cmp.Diff(rows, ccTTable(t, ns, "cc mount")); diff != "" {
				t.Errorf("cc mount (-want +got):\n%s", diff)
			}
			if err := ns.clearCCMount(""); err != nil {
				t.Error(err)
			}
		})
	}
}

// Bug: "clear cc mount <path>" left the session on the host of the VM, which
// does not know the path.
func TestClearCCMountRemotePath(t *testing.T) {
	ns := nsTNew(t, "mountpath")
	ns.setHosts(map[string]bool{hostname: true, "b": true, "c": true})
	nsTUnmount(t, func(string) error { return nil })
	sent := ccTSent(t)

	const both = `mesh send "b","c" namespace "mountpath" `
	const onlyB = `mesh send "b" namespace "mountpath" `
	for arg, want := range map[string][]string{
		"/m":     {both + "clear cc mount /m", onlyB + "clear cc mount uuid-a"},
		"a":      {both + "clear cc mount a"},
		"uuid-a": {both + "clear cc mount uuid-a"},
		"/l":     {both + "clear cc mount /l"},
	} {
		ns.ccMounts = map[string]ccMount{
			"uuid-a": {Name: "a", Addr: "b:1", Path: "/m"},
			"uuid-l": {Name: "l", Addr: hostname + ":1", Path: "/l"},
		}
		runCmdOK(t, ns, "clear cc mount "+arg)
		got := sent()
		for i := range got {
			got[i] = strings.Replace(got[i], `"c","b"`, `"b","c"`, 1)
		}
		slices.Sort(want)
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("clear cc mount %v sent (-want +got):\n%s", arg, diff)
		}
	}
}

// After a clear, each host has the sessions of the mounts that stayed, and no others.
func TestClearCCMountCommandsModel(t *testing.T) {
	ns := nsTNew(t, "mountmodel")
	ns.setHosts(map[string]bool{"h0": true, "h1": true})
	busy := map[string]bool{}
	nsTUnmount(t, func(path string) error {
		if busy[path] {
			return syscall.EBUSY
		}
		return nil
	})

	rapid.Check(t, func(t *rapid.T) {
		ns.ccMounts = map[string]ccMount{}
		hosts := map[string]map[string]ccMount{"h0": {}, "h1": {}}
		clear(busy)
		ids := []string{"", "nosuch"}
		for i := range rapid.IntRange(0, 4).Draw(t, "mounts") {
			host := rapid.SampledFrom([]string{"h0", "h1"}).Draw(t, "host")
			uuid, name := fmt.Sprintf("uuid-%d", i), fmt.Sprintf("vm%d", i)
			path := rapid.SampledFrom([]string{"/a", "/b", "/c"}).Draw(t, "path")
			busy[path] = rapid.Bool().Draw(t, "busy")
			ns.ccMounts[uuid] = ccMount{Name: name, Addr: host + ":1", Path: path}
			hosts[host][uuid] = ccMount{Name: name, Addr: host + ":1"}
			ids = append(ids, uuid, name, path)
		}
		id := rapid.SampledFrom(ids).Draw(t, "id")

		mounts := maps.Clone(ns.ccMounts)
		ns.clearCCMount(id)
		line := "clear cc mount"
		if id != "" {
			line += " " + id
		}
		for _, c := range clearCCMountCommands(ns, minicli.MustCompile(line), id, mounts) {
			sub := c.Subcommand.Subcommand // mesh send, namespace
			for host, records := range hosts {
				if strings.Contains(strings.Fields(c.Original)[2], strconv.Quote(host)) {
					maps.DeleteFunc(records, func(uuid string, m ccMount) bool { return m.matches(uuid, sub.StringArgs["uuid"]) })
				}
			}
		}

		var got []string
		for _, records := range hosts {
			got = slices.AppendSeq(got, maps.Keys(records))
		}
		slices.Sort(got)
		if want := slices.Sorted(maps.Keys(ns.ccMounts)); !slices.Equal(got, want) {
			t.Fatalf("sessions after %q = %v, want %v", line, got, want)
		}
	})
}

// Bug: two "cc mount" of one VM both started a session, and the second one
// ended the session of the first one.
func TestCCMountOneAtATime(t *testing.T) {
	ns := nsTNew(t, "mountone")
	g := &ccTGuest{root: t.TempDir()}
	vm := ccTVM(t, ns, 1, "vm", g)
	// the next mount or unmount waits for finish, and the ones after it do not
	var hold atomic.Bool
	started, finish := make(chan struct{}), make(chan struct{})
	wait := func() {
		if hold.CompareAndSwap(true, false) {
			started <- struct{}{}
			<-finish
		}
	}
	ccTMount(t, func(string, int, string) error { wait(); return nil })
	nsTUnmount(t, func(string) error { wait(); return nil })
	dir := t.TempDir()
	busy := "another command mounts or unmounts the filesystem of vm " + vm.UUID

	first := make(chan string, 1)
	run := func(cmd string) {
		hold.Store(true)
		go func() { first <- runCmd(t, ns, cmd)[0].Error }()
		select {
		case <-started:
		case err := <-first:
			t.Fatalf("%v ended before the mount or the unmount: error = %q", cmd, err)
		}
	}

	run("cc mount vm " + dir)
	if got := runCmd(t, ns, "cc mount vm "+dir)[0].Error; got != busy {
		t.Errorf("second mount: error = %q, want %q", got, busy)
	}
	if rows := ccTTable(t, ns, "cc mount"); rows != nil {
		t.Errorf("cc mount during the mount = %v, want no rows", rows)
	}
	runCmdOK(t, ns, "clear cc mount vm") // there is no mount yet
	finish <- struct{}{}
	if err := <-first; err != "" {
		t.Errorf("first mount: %v", err)
	}
	g.waitUFS(t, ron.UFS_OPEN)

	run("clear cc mount vm")
	if got := runCmd(t, ns, "cc mount vm "+dir)[0].Error; !strings.HasPrefix(got, "already connected to ") {
		t.Errorf("mount during a clear: error = %q, want already connected", got)
	}
	finish <- struct{}{}
	if err := <-first; err != "" {
		t.Errorf("clear: %v", err)
	}
	g.waitUFS(t, ron.UFS_OPEN, ron.UFS_CLOSE)

	// a clear that has an old copy of the list leaves a newer mount
	if ns.startCCUnmount(vm.UUID, ccMount{Name: "vm", Path: dir}) {
		t.Error("the clear of a mount that is gone started")
	}
}

// Bug: "cc mount" read the list of mounts while another command changed it,
// which can end the daemon.
func TestCCMountRace(t *testing.T) {
	ns := nsTNew(t, "mountrace")
	ccTVM(t, ns, 1, "vm", &ccTGuest{root: t.TempDir()})
	ccTMount(t, func(string, int, string) error { return nil })
	nsTUnmount(t, func(string) error { return nil })
	dir := t.TempDir()
	nsTRace(
		func(int) { runCmd(t, ns, "cc mount") },
		func(int) { runCmd(t, ns, "cc mount vm "+dir) },
		func(int) { runCmd(t, ns, "clear cc mount vm") },
		func(int) { runCmd(t, ns, "clear cc") },
	)
	if len(ns.ccBusy) != 0 {
		t.Errorf("claims after the commands = %v, want none", ns.ccBusy)
	}
}
