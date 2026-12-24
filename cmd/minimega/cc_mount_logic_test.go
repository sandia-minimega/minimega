// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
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
