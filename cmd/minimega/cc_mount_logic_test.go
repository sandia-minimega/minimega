// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	"github.com/sandia-minimega/minimega/v2/internal/meshtest"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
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

// ccTDial9p connects to the 9p server at addr and does the version exchange,
// as the kernel does for a mount.
func ccTDial9p(addr string, port int) (net.Conn, error) {
	conn, err := net.Dial("tcp", net.JoinHostPort(addr, strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}

	const version = "9P2000"
	size := 4 + 1 + 2 + 4 + 2 + len(version)
	b := binary.LittleEndian.AppendUint32(nil, uint32(size))
	b = append(b, 100, 0xff, 0xff) // Tversion, no tag
	b = binary.LittleEndian.AppendUint32(b, ccMountMsize)
	b = binary.LittleEndian.AppendUint16(b, uint16(len(version)))
	b = append(b, version...)

	got := make([]byte, size)
	if _, err = conn.Write(b); err == nil {
		_, err = io.ReadFull(conn, got)
	}
	if err == nil && (got[4] != 101 || string(got[13:]) != version) {
		err = fmt.Errorf("answer to Tversion: %q", got)
	}
	if err != nil {
		conn.Close()
		return nil, err
	}

	return conn, nil
}

func ccTPort(t *testing.T, addr string) int {
	t.Helper()

	_, s, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(s)
	if err != nil {
		t.Fatal(err)
	}

	return port
}

// "cc mount" of a VM on this host: the kernel reaches the 9p server of the
// guest, the list has the mount, and a clear ends the session.
func TestCCMountLocal(t *testing.T) {
	ns := nsTNew(t, "mountlocal")
	g := &ccTGuest{root: t.TempDir()}
	vm := ccTVM(t, ns, 1, "vm", g)
	var conn net.Conn
	ccTMount(t, func(addr string, port int, _ string) (err error) {
		conn, err = ccTDial9p(addr, port)
		return err
	})
	var unmounts []string
	nsTUnmount(t, func(path string) error {
		unmounts = append(unmounts, path)
		return conn.Close()
	})

	for i, arg := range []string{"vm", vm.UUID, "dir", ""} {
		dir := t.TempDir()
		if arg == "dir" {
			arg = dir
		}
		runCmdOK(t, ns, "cc mount vm "+dir)
		rows := ccTTable(t, ns, "cc mount")
		if len(rows) != 1 {
			t.Fatalf("cc mount = %v, want one row", rows)
		}
		addr := rows[0][2]
		if diff := cmp.Diff([]string{"vm", vm.UUID, hostname + ":" + strconv.Itoa(ccTPort(t, addr)), dir}, rows[0]); diff != "" {
			t.Errorf("cc mount (-want +got):\n%s", diff)
		}
		if got, want := runCmdErr(t, ns, "cc mount "+vm.UUID+" "+dir), "already connected to "+addr; got != want {
			t.Errorf("second cc mount: error = %q, want %q", got, want)
		}

		runCmdOK(t, ns, "clear cc mount "+arg)
		if got := unmounts[len(unmounts)-1]; got != dir {
			t.Errorf("clear cc mount %v unmounted %v, want %v", arg, got, dir)
		}
		if rows := ccTTable(t, ns, "cc mount"); rows != nil {
			t.Errorf("cc mount after the clear = %v, want no rows", rows)
		}
		var modes []int
		for range i + 1 {
			modes = append(modes, ron.UFS_OPEN, ron.UFS_CLOSE)
		}
		g.waitUFS(t, modes...)
	}
}

// The kernel reads a file of the guest through "cc mount".
func TestCCMountKernel(t *testing.T) {
	testenv.RequirePrivileged(t)

	ns := nsTNew(t, "mountkernel")
	root, dir := t.TempDir(), t.TempDir()
	cliTWrite(t, root, "f", "from the guest")
	ccTVM(t, ns, 1, "vm", &ccTGuest{root: root})
	t.Cleanup(func() { syscall.Unmount(dir, syscall.MNT_DETACH) })

	if err := runCmd(t, ns, "cc mount vm "+dir)[0].Error; err == syscall.ENODEV.Error() {
		t.Skip("the kernel has no 9p")
	} else if err != "" {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "f")); err != nil || string(got) != "from the guest" {
		t.Errorf("file = %q, %v, want the file of the guest", got, err)
	}

	// an open file keeps the mount
	f, err := os.Open(filepath.Join(dir, "f"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := runCmdErr(t, ns, "clear cc mount vm"), "unable to unmount "+dir+": device or resource busy"; got != want {
		t.Errorf("clear of a busy mount: error = %q, want %q", got, want)
	}
	f.Close()
	runCmdOK(t, ns, "clear cc mount vm")
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("mount point after the clear = %v, %v, want it empty", entries, err)
	}
}

// Bug: "clear namespace" succeeded, and a mount that was in use stayed with no
// server and no record.
func TestDestroyDetachesCCMounts(t *testing.T) {
	ns := nsTNew(t, "mountgone")
	g := &ccTGuest{root: t.TempDir()}
	vm := ccTVM(t, ns, 1, "vm", g)
	ccTMount(t, func(string, int, string) error { return nil })
	dir := t.TempDir()
	runCmdOK(t, ns, "cc mount vm "+dir)
	ns.ccMounts["uuid-b"] = ccMount{Name: "b", Addr: "b:1", Path: "/b"} // a VM on another host
	ns.ccMounts["uuid-c"] = ccMount{Name: "c", Addr: "b:1"}
	ccTMounts(t, dir, "/b")

	old := unmount
	t.Cleanup(func() { unmount = old })
	var got []string
	unmount = func(path string, flags int) error {
		if path == dir {
			// the server is gone, so the unmount does not wait for the guest
			if err := ns.ccServer.DisconnectUFS(vm.UUID); err == nil || err.Error() != "ufs is not running" {
				t.Errorf("session during the unmount: %v, want none", err)
			}
			// the end of the namespace waits for its clients
			g.conn.Close()
			polltest.Until(t, "the client is gone", func() bool { return !ns.ccServer.HasClient(vm.UUID) })
		}
		if flags != syscall.MNT_DETACH {
			return syscall.EBUSY
		}
		got = append(got, path)
		return nil
	}

	// a mount that still starts ends too
	other := &ccTGuest{}
	ccTVM(t, ns, 2, "other", other).State = VM_QUIT
	started := make(chan struct{})
	ccTMount(t, func(addr string, port int, _ string) error {
		started <- struct{}{}
		_, err := ccTDial9p(addr, port)
		other.conn.Close()
		return err
	})
	res := cc2TStart(t, ns, "cc mount other "+t.TempDir(), started)

	vm.State = VM_QUIT // a fake VM has no process to kill
	runCmdOK(t, nil, "clear namespace mountgone")
	if got := cc2TEnd(t, res); got != errCCMountStopped.Error() {
		t.Errorf("error of the mount that still started = %q, want %q", got, errCCMountStopped)
	}
	slices.Sort(got)
	if want := []string{"/b", dir}; !slices.Equal(got, want) {
		t.Errorf("detached %v, want %v", got, want)
	}
	if len(ns.ccMounts) != 0 || len(ns.ccBusy) != 0 {
		t.Errorf("mounts after the clear = %v, claims = %v, want none", ns.ccMounts, ns.ccBusy)
	}
}

// Bug: "clear namespace" ended no session on the host of the VM before the
// unmount, which then waited for a guest that does not answer.
func TestClearNamespaceEndsRemoteCCMounts(t *testing.T) {
	ns := nsTNew(t, "mountaway")
	onB := GetOrCreateNamespace("onb")
	mesh := meshTStart(t)
	ns.ccMounts["uuid-b"] = ccMount{Name: "b", Addr: "b:1", Path: "/b"}
	ns.ccMounts["uuid-l"] = ccMount{Name: "l", Addr: hostname + ":1", Path: "/l"}
	onB.ccMounts["uuid-b"] = ccMount{Name: "b", Addr: "b:1"}
	start, err := ns.startCCMount("uuid-s", ccMount{Name: "s", Addr: "b", Path: "/s"})
	if err != nil {
		t.Fatal(err)
	}

	// b runs the commands in a namespace of its own, and needs namespaceLock for it
	var got []string
	remote := meshTRemote("b")
	meshTPeer(t, mesh, "b", func(m *meshage.Message) interface{} {
		c := m.Body.(meshageCommand)
		got = append(got, c.Original)
		if strings.HasSuffix(c.Original, "uuid-s") {
			time.AfterFunc(50*time.Millisecond, func() { ns.endCCStart("uuid-s", start) })
		} else if strings.HasPrefix(c.Original, "clear namespace") {
			select {
			case <-start.done:
			default:
				t.Error("b cleared the namespace before the end of the cc mount")
			}
		}
		c.Original = strings.Replace(c.Original, ns.Name, onB.Name, 1)
		m.Body = c
		return remote(m)
	})
	var unmounts []string
	nsTUnmount(t, func(path string) error {
		if left := onB.listCCMounts(); path == "/b" && len(left) != 0 {
			t.Errorf("unmount of %v before the end of its session on b", path)
		}
		unmounts = append(unmounts, path)
		return nil
	})

	// a clear that is refused keeps the mounts
	ns.scheduleStats = []*scheduleStat{{state: SchedulerRunning}}
	if got, want := runCmdErr(t, nil, "clear namespace mountaway"), "scheduler still running for namespace"; got != want {
		t.Errorf("error = %q, want %q", got, want)
	}
	if got != nil || start.stopped || len(ns.ccMounts) != 2 || len(onB.ccMounts) != 1 {
		t.Errorf("after the error: b got %q, start stopped %v, mounts %v and %v, want no change", got, start.stopped, ns.ccMounts, onB.ccMounts)
	}
	ns.scheduleStats = nil

	runCmdOK(t, nil, "clear namespace mountaway")
	want := []string{
		"clear namespace mountaway",
		`namespace "mountaway" clear cc mount uuid-b`,
		`namespace "mountaway" clear cc mount uuid-s`,
	}
	slices.Sort(got)
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("commands to b (-want +got):\n%s", diff)
	}
	slices.Sort(unmounts)
	if want := []string{"/b", "/l"}; !slices.Equal(unmounts, want) || !start.stopped {
		t.Errorf("unmounted %v, start stopped %v, want %v and true", unmounts, start.stopped, want)
	}
}

// A host that does not answer does not stop "clear namespace", also with no mesh
// timeout. The same is true when another command waits for that host.
func TestClearNamespaceSilentMountHost(t *testing.T) {
	limit := ccMountEndLimit
	ccMountEndLimit = 200 * time.Millisecond
	t.Cleanup(func() { ccMountEndLimit = limit })

	for _, tc := range []struct {
		name string
		busy bool // another command waits for the host
	}{
		{"mountsilent", false},
		{Wildcard, false},
		{"mountsilent", true},
	} {
		t.Run(fmt.Sprint(tc.name, tc.busy), func(t *testing.T) {
			ns := nsTNew(t, "mountsilent")
			mesh := meshTStart(t)
			var got []string
			remote := meshTRemote("silent")
			meshTPeer(t, mesh, "silent", func(m *meshage.Message) interface{} {
				c := m.Body.(meshageCommand).Original
				got = append(got, c)
				if strings.Contains(c, "clear cc mount") {
					return nil
				}
				return remote(m)
			})
			ns.ccMounts = map[string]ccMount{
				"uuid-a": {Name: "a", Addr: "silent:1", Path: "/a"},
				"uuid-b": {Name: "b", Addr: "silent:2", Path: "/b"},
				"uuid-c": {Name: "c", Addr: "gone:1", Path: "/c"}, // not in the mesh
			}
			var unmounts []string
			release := func() {}
			if tc.busy {
				meshageCommandLock.Lock()
				release = sync.OnceFunc(meshageCommandLock.Unlock)
				t.Cleanup(release)
			}
			nsTUnmount(t, func(path string) error {
				release() // the clear namespace for the other hosts needs the mesh
				unmounts = append(unmounts, path)
				return nil
			})

			polltest.Within(t, "clear namespace", func() {
				for _, r := range runCmd(t, nil, "clear namespace "+tc.name) {
					if r.Error != "" {
						t.Errorf("error of %v: %v", r.Host, r.Error)
					}
				}
			})
			// the second mount does not wait for the host again
			clears := 1
			if tc.busy {
				clears = 0
			}
			if len(got) != clears+1 || got[clears] != "clear namespace "+tc.name {
				t.Errorf("commands to the host = %q, want %d clear cc mount and the clear namespace", got, clears)
			}
			slices.Sort(unmounts)
			if want := []string{"/a", "/b", "/c"}; !slices.Equal(unmounts, want) {
				t.Errorf("unmounted %v, want %v", unmounts, want)
			}
		})
	}
}

// ccTShutdowns are the ways to end minimega. Each one returns after the namespaces
// are gone.
var ccTShutdowns = map[string]func(){
	"quit": teardown,
	"nuke": func() {
		go cliNuke(nil, nil, nil)
		<-shutdown
	},
}

// ccTShutdown prepares the test for one of ccTShutdowns.
func ccTShutdown(t *testing.T) *meshtest.Net {
	t.Helper()
	sys2TTeardown(t)
	ctrTNukeSeams(t)
	sysTShutdown(t)

	dir := nukeNetDir
	t.Cleanup(func() { nukeNetDir = dir })
	nukeNetDir = t.TempDir()

	return meshTStart(t)
}

// Bug: "quit" and "nuke" ended no session on the host of the VM before the
// unmount, which then waited for a guest that does not answer.
func TestShutdownEndsRemoteCCMounts(t *testing.T) {
	for name, shut := range ccTShutdowns {
		t.Run(name, func(t *testing.T) {
			mesh := ccTShutdown(t)
			GetOrCreateNamespace("mountaway").ccMounts = map[string]ccMount{
				"uuid-b": {Name: "b", Addr: "b:1", Path: "/b"},
				"uuid-l": {Name: "l", Addr: hostname + ":1", Path: "/l"},
			}
			// Destroy refuses this namespace, so its mount stays
			busy := GetOrCreateNamespace("mountbusy")
			busy.ccMounts = map[string]ccMount{"uuid-r": {Name: "r", Addr: "b:2", Path: "/r"}}
			busy.scheduleStats = []*scheduleStat{{state: SchedulerRunning}}

			var mu sync.Mutex
			var got []string
			meshTPeer(t, mesh, "b", func(m *meshage.Message) interface{} {
				mu.Lock()
				defer mu.Unlock()
				c := m.Body.(meshageCommand)
				got = append(got, c.Original)
				return meshageResponse{TID: c.TID, Response: minicli.Response{Host: "b"}}
			})
			nsTUnmount(t, func(path string) error {
				mu.Lock()
				defer mu.Unlock()
				got = append(got, path)
				return nil
			})

			polltest.Within(t, name, shut)
			want := []string{`namespace "mountaway" clear cc mount uuid-b`, "/b", "/l"}
			slices.Sort(got[min(1, len(got)):])
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("commands to b and unmounts (-want +got):\n%s", diff)
			}
			if len(busy.ccMounts) != 1 {
				t.Errorf("mounts of the namespace with a scheduler that runs = %v, want one", busy.ccMounts)
			}
			busy.ccMounts = nil
		})
	}
}

// Each silent host of a namespace has a wait of its own, and a late answer to an
// older command starts the wait again. "quit" and "nuke" go on after one limit.
func TestShutdownMountLimit(t *testing.T) {
	limit := ccMountShutdownLimit
	ccMountShutdownLimit = time.Second
	t.Cleanup(func() { ccMountShutdownLimit = limit })

	ns := nsTNew(t, "mountsilent")
	mesh := meshTStart(t)
	logs := nsTLog(t, log.ERROR)
	var asked atomic.Int32
	returned := make(chan struct{})
	release := sync.OnceFunc(func() { close(returned) })
	ns.ccMounts = map[string]ccMount{}
	for _, host := range []string{"a", "b"} {
		ns.ccMounts["uuid-"+host] = ccMount{Name: host, Addr: host + ":1", Path: "/" + host}
		var node *meshtest.Node
		node = meshTPeer(t, mesh, host, func(m *meshage.Message) interface{} {
			// the wait for the second host lasts until the function returns
			for last := asked.Add(1) == 2; last; {
				select {
				case <-returned:
					return nil
				case <-time.After(10 * time.Millisecond):
					node.Set([]string{m.Source}, meshageResponse{TID: -1})
				}
			}
			return nil
		})
	}
	t.Cleanup(release)

	polltest.Within(t, "the end of the mounts", endAllRemoteCCMounts)
	release()
	polltest.Until(t, "the end of the wait for both hosts", func() bool {
		return strings.Count(logs.String(), "unable to end the cc mount of ") == 2
	})
	ns.ccMounts = nil
}

// A host that does not answer delays "quit" and "nuke" for one limit, not for one
// limit for each mount.
func TestShutdownSilentMountHost(t *testing.T) {
	limit := ccMountShutdownLimit
	ccMountShutdownLimit = 200 * time.Millisecond
	t.Cleanup(func() { ccMountShutdownLimit = limit })

	for name, shut := range ccTShutdowns {
		t.Run(name, func(t *testing.T) {
			mesh := ccTShutdown(t)
			var commands, unmounts atomic.Int32
			meshTPeer(t, mesh, "silent", func(*meshage.Message) interface{} {
				commands.Add(1)
				return nil
			})
			nsTUnmount(t, func(string) error {
				unmounts.Add(1)
				return nil
			})
			for _, ns := range []string{"a", "b", "c"} {
				GetOrCreateNamespace(ns).ccMounts = map[string]ccMount{
					"uuid-" + ns: {Name: ns, Addr: "silent:1", Path: "/" + ns},
				}
			}

			polltest.Within(t, name, shut)
			if commands.Load() != 1 || unmounts.Load() != 3 {
				t.Errorf("%d commands to the host and %d unmounts, want 1 and 3", commands.Load(), unmounts.Load())
			}
		})
	}
}

func TestMeshageExpiredWithin(t *testing.T) {
	for _, tc := range []struct {
		timeout, limit time.Duration
		ends           bool
	}{
		{0, 0, false},
		{0, time.Millisecond, true},
		{time.Hour, time.Millisecond, true},
		{time.Millisecond, time.Hour, true},
		{time.Millisecond, 0, true},
	} {
		meshTTimeout(t, tc.timeout)
		c := meshageExpiredWithin(tc.limit)
		if (c != nil) != tc.ends {
			t.Errorf("mesh timeout %v, limit %v: ends = %v, want %v", tc.timeout, tc.limit, c != nil, tc.ends)
		} else if c != nil {
			polltest.Within(t, fmt.Sprintf("the wait with mesh timeout %v and limit %v", tc.timeout, tc.limit), func() { <-c })
		}
	}
}

// ccTMounts replaces the list of the mounts with a 9p mount at each path.
func ccTMounts(t *testing.T, paths ...string) {
	t.Helper()

	old := containerMounts
	t.Cleanup(func() { containerMounts = old })
	containerMounts = filepath.Join(t.TempDir(), "mounts")
	var mounts string
	for _, path := range paths {
		mounts += "127.0.0.1 " + path + " 9p rw,trans=tcp 0 0\n"
	}
	if err := os.WriteFile(containerMounts, []byte(mounts), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A user who owns a parent folder of the mount point can replace it with a link.
// The path then leads to a different mount, which must stay when it is in use.
func TestDetachCCMountOnlyOurs(t *testing.T) {
	dir := t.TempDir()
	if err := errors.Join(os.Mkdir(dir+"/real", 0o755), os.Symlink("real", dir+"/link")); err != nil {
		t.Fatal(err)
	}
	ccTMounts(t, dir+"/real/a", dir+`/real/a\040b`, "/mnt")
	f, err := os.OpenFile(containerMounts, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fmt.Fprintf(f, "/dev/sda1 %v/real/home ext4 rw 0 0\n", dir)

	flags := -1
	old := unmount
	t.Cleanup(func() { unmount = old })
	unmount = func(_ string, f int) error {
		flags = f
		return nil
	}
	for path, want := range map[string]int{
		dir + "/real/a":    syscall.MNT_DETACH,
		dir + "/link/a/":   syscall.MNT_DETACH, // a link that was there before
		dir + "/link/a b":  syscall.MNT_DETACH,
		"/mnt":             syscall.MNT_DETACH,
		dir + "/link/home": 0,
		dir + "/real/b":    0,
		dir + "/nosuch/a":  0,
	} {
		if detachCCMount(path); flags != want {
			t.Errorf("detach of %v: flags = %v, want %v", path, flags, want)
		}
	}

	containerMounts = dir + "/nosuch"
	if detachCCMount("/mnt"); flags != 0 {
		t.Errorf("detach with no list of the mounts: flags = %v, want 0", flags)
	}
}

// The kernel drops a mount that is in use when the namespace goes away, and an
// open file of it gives an error.
func TestDestroyDetachesCCMountKernel(t *testing.T) {
	testenv.RequirePrivileged(t)

	ns := nsTNew(t, "mountkernelgone")
	root, dir := t.TempDir(), t.TempDir()
	cliTWrite(t, root, "f", "from the guest")
	ccTVM(t, ns, 1, "vm", &ccTGuest{root: root})
	t.Cleanup(func() { syscall.Unmount(dir, syscall.MNT_DETACH) })

	if err := runCmd(t, ns, "cc mount vm "+dir)[0].Error; err == syscall.ENODEV.Error() {
		t.Skip("the kernel has no 9p")
	} else if err != "" {
		t.Fatal(err)
	}
	f, err := os.Open(filepath.Join(dir, "f"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	polltest.Within(t, "the detach and the read of the open file end", func() {
		ns.detachCCMounts()
		if n, err := f.Read(make([]byte, 1)); err == nil {
			t.Errorf("read of an open file after the detach = %d bytes, want an error", n)
		}
	})
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("mount point after the detach = %v, %v, want it empty", entries, err)
	}
}

func TestCCMountErrors(t *testing.T) {
	ns := nsTNew(t, "mounterr")
	g := &ccTGuest{root: t.TempDir()}
	vm := ccTVM(t, ns, 1, "vm", g)
	noClient := ccTVM(t, ns, 2, "noclient", nil)
	dir := t.TempDir()
	ccTMount(t, func(string, int, string) error { return syscall.ENOTDIR })

	for cmd, want := range map[string]string{
		"cc mount vm":                 "must provide a mount path",
		"cc mount vm /no/such/folder": "mount point does not exist",
		"cc mount nosuch " + dir:      "vm not found: nosuch",
		"cc mount noclient " + dir:    "no such client: " + noClient.UUID,
		"cc mount vm " + dir:          "not a directory",
	} {
		if got := runCmdErr(t, ns, cmd); got != want {
			t.Errorf("%v: error = %q, want %q", cmd, got, want)
		}
	}
	// the failed mount ended its session
	g.waitUFS(t, ron.UFS_OPEN, ron.UFS_CLOSE)

	// the client leaves during the mount
	ccTMount(t, func(string, int, string) error {
		g.conn.Close()
		polltest.Until(t, "the client is gone", func() bool { return !ns.ccServer.HasClient(vm.UUID) })
		return syscall.EIO
	})
	if got, want := runCmdErr(t, ns, "cc mount vm "+dir), "input/output error"; got != want {
		t.Errorf("mount without a client: error = %q, want %q", got, want)
	}
	if rows := ccTTable(t, ns, "cc mount"); rows != nil {
		t.Errorf("cc mount after the errors = %v, want no rows", rows)
	}
}

// The host of a VM answers "cc mount" from a head with a port, which reaches the
// 9p server of the guest.
func TestCCMountForHead(t *testing.T) {
	ns := nsTNew(t, "mounthead")
	vm := ccTVM(t, ns, 1, "vm", &ccTGuest{root: t.TempDir()})
	other := ccTVM(t, ns, 2, "other", nil)
	other.Host = "elsewhere"

	for uuid, want := range map[string]string{"nosuch": "vm not found: nosuch", other.UUID: "holy heisenvm"} {
		if got := meshageExec(meshageCommand{Command: *ccMountCommand(ns, uuid)}).Error; got != want {
			t.Errorf("mount of %v for a head: error = %q, want %q", uuid, got, want)
		}
	}
	got := meshageExec(meshageCommand{Command: *ccMountCommand(ns, vm.UUID)})
	port, err := strconv.Atoi(got.Response.Response)
	if got.Error != "" || err != nil {
		t.Fatalf("mount for a head = %q, error %q, want a port", got.Response.Response, got.Error)
	}
	conn, err := ccTDial9p("127.0.0.1", port)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if diff := cmp.Diff([][]string{{"vm", vm.UUID, fmt.Sprintf("%v:%v", hostname, port), ""}}, ccTTable(t, ns, "cc mount")); diff != "" {
		t.Errorf("cc mount (-want +got):\n%s", diff)
	}
	runCmdOK(t, ns, "clear cc mount "+vm.UUID)
	polltest.Until(t, "the port is closed", func() bool {
		c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			c.Close()
		}
		return err != nil
	})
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
		// the host can still start the session after the timeout
		{"timed out", "127.0.0.1", func() (minicli.Responses, error) { return reply(&minicli.Response{Error: "timed out"}) }, nil, "timed out: 127.0.0.1 can still start the session, run `clear cc mount vm` to end it", false},
		{"left the mesh", "127.0.0.1", func() (minicli.Responses, error) { return reply(&minicli.Response{Error: meshageLeft}) }, nil, "left the mesh before it answered: 127.0.0.1 can still start the session, run `clear cc mount vm` to end it", false},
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

// Bug: "clear cc mount <path>" left the session on the host of the VM when the
// mount was on a host other than the one of the user.
func TestClearCCMountPathForHead(t *testing.T) {
	ns := nsTNew(t, "mountpathhead")
	nsTUnmount(t, func(string) error { return nil })
	sent := ccTSent(t)

	for arg, want := range map[string]interface{}{
		"/m":     map[string][]string{"b": {"uuid-a"}},
		"a":      nil, // the host of the VM gets the same command
		"uuid-a": nil,
		"/l":     nil,
		"/n":     nil,
		"":       nil,
	} {
		ns.ccMounts = map[string]ccMount{
			"uuid-a": {Name: "a", Addr: "b:1", Path: "/m"},
			"uuid-l": {Name: "l", Addr: hostname + ":1", Path: "/l"},
		}
		c := minicli.MustCompilef("namespace %v clear cc mount %v", ns.Name, arg)
		c.SetSource(SourceMeshage)

		// the head gets the response through the mesh
		var buf bytes.Buffer
		if err := gob.NewEncoder(&buf).Encode(&meshage.Message{Body: meshageExec(meshageCommand{Command: *c})}); err != nil {
			t.Fatal(err)
		}
		var m meshage.Message
		if err := gob.NewDecoder(&buf).Decode(&m); err != nil {
			t.Fatal(err)
		}
		got := m.Body.(meshageResponse)
		if got.Error != "" {
			t.Errorf("clear cc mount %v: %v", arg, got.Error)
		}
		if diff := cmp.Diff(want, got.Data); diff != "" {
			t.Errorf("sessions after clear cc mount %v (-want +got):\n%s", arg, diff)
		}
	}
	// two hosts that wait for each other would not end
	if got := sent(); got != nil {
		t.Errorf("a host that runs a command of the mesh sent %q", got)
	}

	// the user's host clears the sessions that a namespace host reports. A host
	// name that is not valid in a command would end minimega.
	ns.setHosts(map[string]bool{hostname: true, "b": true})
	for host, want := range map[string]string{
		"b":     "uuid-a",
		"c":     "/m",
		"b\x1b": "/m",
	} {
		ns.ccMounts = map[string]ccMount{"uuid-a": {Name: "a", Addr: host + ":1", Path: "/m"}}
		busy := true
		nsTUnmount(t, func(string) error {
			if busy {
				busy = false
				return syscall.EBUSY
			}
			return nil
		})
		if got, want := runCmdErr(t, ns, "clear cc mount /m"), "unable to unmount /m: device or resource busy"; got != want {
			t.Errorf("error = %q, want %q", got, want)
		}
		cmds := []string{`mesh send "b" namespace "mountpathhead" clear cc mount ` + want}
		if diff := cmp.Diff(cmds, sent()); diff != "" {
			t.Errorf("commands for a session on %q (-want +got):\n%s", host, diff)
		}
	}
}

// A host that runs "clear cc" for a head goes on after an error, and returns
// each error.
func TestClearCCErrorsForHead(t *testing.T) {
	ns := nsTNew(t, "mountclear")
	cliTWrite(t, *f_iomBase, ns.Name, "x") // a file at the place of the response folder
	nsTUnmount(t, func(path string) error {
		if path == "/busy" {
			return syscall.EBUSY
		}
		return nil
	})
	ns.ccMounts = map[string]ccMount{
		"uuid-a": {Name: "a", Addr: "b:1", Path: "/busy"},
		"uuid-b": {Name: "b", Addr: "b:1", Path: "/free"},
	}

	c := minicli.MustCompilef("namespace %v clear cc", ns.Name)
	c.SetSource(SourceMeshage)
	got := meshageExec(meshageCommand{Command: *c}).Error
	responses, mount, _ := strings.Cut(got, "\n")
	if !strings.HasSuffix(responses, "not a directory") || mount != "unable to unmount /busy: device or resource busy" {
		t.Errorf("error = %q, want the ones of the responses and of the mount", got)
	}
	if left := slices.Sorted(maps.Keys(ns.ccMounts)); !slices.Equal(left, []string{"uuid-a"}) {
		t.Errorf("mounts after the clear = %v, want only uuid-a", left)
	}
}

// After a clear, each host has the sessions of the mounts that stayed or that
// started again, and no others.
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
		ns.ccMounts, ns.ccStarts = map[string]ccMount{}, map[string]*ccStart{}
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
		for _, uuid := range slices.Sorted(maps.Keys(mounts)) {
			if _, ok := ns.ccMounts[uuid]; !ok && rapid.Bool().Draw(t, "again") {
				ns.ccStarts[uuid] = &ccStart{ccMount: mounts[uuid]}
			}
		}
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
		if want := slices.Sorted(maps.Keys(ns.listCCSessions(false))); !slices.Equal(got, want) {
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
	runCmdOK(t, ns, "clear cc mount other")
	finish <- struct{}{}
	if err := <-first; err != "" {
		t.Errorf("first mount: %v", err)
	}
	g.waitUFS(t, ron.UFS_OPEN)

	run("clear cc mount vm")
	if got := runCmd(t, ns, "cc mount vm "+dir)[0].Error; !strings.HasPrefix(got, "already connected to ") {
		t.Errorf("mount during a clear: error = %q, want already connected", got)
	}
	// a second clear removes the record, but the first one still works on the VM
	runCmdOK(t, ns, "clear cc mount vm")
	if got := runCmd(t, ns, "cc mount vm "+dir)[0].Error; got != busy {
		t.Errorf("mount during a clear with no record: error = %q, want %q", got, busy)
	}
	finish <- struct{}{}
	if err := <-first; err != "" {
		t.Errorf("clear: %v", err)
	}
	g.waitUFS(t, ron.UFS_OPEN, ron.UFS_CLOSE)

	// a clear that has an old copy of the list leaves a newer mount
	for name, end := range map[string]func(){
		"clear cc mount":  func() { ns.clearCCMount("") },
		"clear namespace": ns.detachCCMounts,
	} {
		ns.ccMounts = map[string]ccMount{"uuid-a": {Path: "/a"}, "uuid-b": {Path: "/b"}}
		var unmounts []string
		nsTUnmount(t, func(path string) error {
			unmounts = append(unmounts, path)
			// other commands end the other mount and make a new one
			other := map[string]string{"/a": "uuid-b", "/b": "uuid-a"}[path]
			ns.ccMounts[other] = ccMount{Path: "/new"}
			return nil
		})
		if end(); len(unmounts) != 1 || len(ns.ccMounts) != 1 {
			t.Errorf("%v unmounted %v and left %v, want one unmount and the new mount", name, unmounts, ns.ccMounts)
		}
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
	if len(ns.ccBusy) != 0 || len(ns.ccStarts) != 0 {
		t.Errorf("claims after the commands = %v and %v, want none", ns.ccBusy, ns.ccStarts)
	}
}

// cc2TStart runs "cc mount" and waits until started gives a value, which the
// fake mount sends. It returns the channel for the error of the command.
func cc2TStart(t *testing.T, ns *Namespace, cmd string, started <-chan struct{}) <-chan string {
	t.Helper()

	res := make(chan string, 1)
	go func() { res <- runCmd(t, ns, cmd)[0].Error }()
	select {
	case <-started:
	case err := <-res:
		t.Fatalf("%v ended before the mount: error = %q", cmd, err)
	}

	return res
}

// cc2TEnd returns the error of the "cc mount" that cc2TStart started.
func cc2TEnd(t *testing.T, res <-chan string) (err string) {
	t.Helper()
	polltest.Within(t, "cc mount ends", func() { err = <-res })
	return err
}

// Bug: a "cc mount" of a guest that never answers did not end, and no clear
// found it.
func TestClearCCMountEndsStart(t *testing.T) {
	ns := nsTNew(t, "mountstart")
	g := &ccTGuest{} // without a root, it does not answer
	vm := ccTVM(t, ns, 1, "vm", g)
	started := make(chan struct{})
	ccTMount(t, func(addr string, port int, _ string) error {
		started <- struct{}{}
		// as in the kernel, the wait for the guest ends with the connection
		_, err := ccTDial9p(addr, port)
		time.Sleep(10 * time.Millisecond) // the clear waits for a slow end too
		return err
	})
	nsTUnmount(t, func(path string) error { t.Errorf("unmount of %v", path); return nil })
	dir := t.TempDir()

	var modes []int
	for _, cmd := range []string{"clear cc mount vm", "clear cc mount " + vm.UUID, "clear cc mount " + dir, "clear cc mount", "clear cc"} {
		res := cc2TStart(t, ns, "cc mount vm "+dir, started)
		runCmdOK(t, ns, "clear cc mount other")
		select {
		case err := <-res:
			t.Fatalf("a clear of another mount ended the mount: %v", err)
		default:
		}

		// after the clear, the next cc mount can start at once
		runCmdOK(t, ns, cmd)
		ns.ccMu.Lock()
		if len(ns.ccBusy) != 0 || len(ns.ccStarts) != 0 {
			t.Errorf("after %v: claims %v and %v, want none", cmd, ns.ccBusy, ns.ccStarts)
		}
		ns.ccMu.Unlock()
		if got := cc2TEnd(t, res); got != errCCMountStopped.Error() {
			t.Errorf("error of cc mount after %v = %q, want %q", cmd, got, errCCMountStopped)
		}
		if rows := ccTTable(t, ns, "cc mount"); rows != nil {
			t.Errorf("mounts after %v = %v, want none", cmd, rows)
		}
		modes = append(modes, ron.UFS_OPEN, ron.UFS_CLOSE)
		g.waitUFS(t, modes...)
	}
}

// The kernel ends the mount when a clear ends the session, also when it waits for
// the guest.
func TestClearCCMountEndsStartKernel(t *testing.T) {
	testenv.RequirePrivileged(t)

	ns := nsTNew(t, "mountstartkernel")
	ccTVM(t, ns, 1, "vm", &ccTGuest{}) // it does not answer
	started := make(chan struct{})
	mount := ccMountSyscall
	ccTMount(t, func(addr string, port int, path string) error {
		started <- struct{}{}
		return mount(addr, path, "9p", 0, ccMountOpts(port))
	})
	dir := t.TempDir()

	for range 5 {
		res := cc2TStart(t, ns, "cc mount vm "+dir, started)
		runCmdOK(t, ns, "clear cc mount vm")
		if got := cc2TEnd(t, res); got == syscall.ENODEV.Error() {
			t.Skip("the kernel has no 9p")
		} else if got != errCCMountStopped.Error() {
			t.Errorf("error of cc mount = %q, want %q", got, errCCMountStopped)
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Errorf("mount point = %v, %v, want it empty", entries, err)
		}
	}
}

// A clear can come at each step of "cc mount": before the mount system call,
// during one that then succeeds, and after it.
func TestClearCCMountDuringStart(t *testing.T) {
	ns := nsTNew(t, "mountsteps")
	ccTMounts(t, "/m")
	old := unmount
	t.Cleanup(func() { unmount = old })

	for _, tc := range []struct {
		name       string
		host, path string
		clear      string // the step that the clear comes in
		claim      bool   // the clear ends the session too
		err        error
		want       []string
	}{
		{"before the mount", hostname, "/m", "start", false, errCCMountStopped, []string{"disconnect"}},
		{"during the mount", hostname, "/m", "mount", true, errCCMountStopped, []string{"mount", "disconnect", "detach"}},
		{"after the mount", hostname, "/m", "record", false, nil, []string{"mount"}},
		{"before the remote mount", "b", "/m", "start", false, errCCMountStopped, []string{"disconnect"}},
		{"during the remote mount", "b", "/m", "mount", false, errCCMountStopped, []string{"mount", "disconnect", "detach"}},
		// for the host of the user, which does the mount
		{"no path", hostname, "", "start", false, errCCMountStopped, []string{"disconnect"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start, err := ns.startCCMount("uuid", ccMount{Name: "vm", Addr: tc.host, Path: tc.path})
			if err != nil {
				t.Fatal(err)
			}

			var got []string
			var marked map[string]*ccStart
			step := func(name string) {
				if name == tc.clear {
					marked = ns.markCCStarts("vm")
				}
			}
			ccTMount(t, func(string, int, string) error {
				got = append(got, "mount")
				step("mount")
				return nil
			})
			unmount = func(path string, flags int) error {
				if path != "/m" || flags != syscall.MNT_DETACH {
					t.Errorf("unmount of %v with the flags %v", path, flags)
				}
				got = append(got, "detach")
				return nil
			}

			step("start")
			err = ns.finishCCMount("uuid", start, "addr", 1, func() { got = append(got, "disconnect") })
			step("record")
			if _, ok := ns.ccMounts["uuid"]; err != tc.err || ok != (tc.err == nil) {
				t.Errorf("error = %v with a record %v, want %v", err, ok, tc.err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("steps = %v, want %v", got, tc.want)
			}

			// the next cc mount cannot start while the clear ends the session
			ns.endCCStart("uuid", start)
			if claim := ns.ccBusy["uuid"] > 0; claim != tc.claim {
				t.Errorf("claim of the clear after the end of cc mount = %v, want %v", claim, tc.claim)
			}
			for uuid := range marked {
				ns.endCCMount(uuid)
			}
			ns.delCCMount("uuid")
			if len(ns.ccBusy) != 0 || len(ns.ccStarts) != 0 {
				t.Errorf("claims %v and %v, want none", ns.ccBusy, ns.ccStarts)
			}
		})
	}
}

// Bug: a mount that completed during listCCSessions was not in the list, so a
// clear saw it as gone.
func TestListCCSessionsDuringMount(t *testing.T) {
	ns := nsTNew(t, "mountlist")
	start := &ccStart{ccMount: ccMount{Name: "vm", Addr: "b"}}
	ns.ccStarts["uuid"] = start
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			ns.addCCMount("uuid", start, 1, nil)

			// back to the start in one step
			ns.ccMu.Lock()
			delete(ns.ccMounts, "uuid")
			ns.ccStarts["uuid"] = start
			ns.ccMu.Unlock()
		}
	}()

	lost := 0
	for i := range 20000 {
		if len(ns.listCCSessions(i%2 == 0)) != 1 {
			lost++
		}
	}
	close(stop)
	<-done
	if lost > 0 {
		t.Errorf("%d of 20000 lists do not have the mount", lost)
	}
}

// Bug: when the VM's host missed a clear by path of a "cc mount" that was still
// in progress, the next clear did not reach its session either.
func TestClearCCMountEndsRemoteStart(t *testing.T) {
	ns := nsTNew(t, "mountstartb")
	vm := ccTVM(t, ns, 1, "vm", nil)
	vm.Host = "127.0.0.1"
	ns.setHosts(map[string]bool{hostname: true, vm.Host: true})
	ccTPeer(t, func(*minicli.Command, string) (minicli.Responses, error) {
		return minicli.Responses{{Response: "7"}}, nil
	})
	started, finish := make(chan struct{}), make(chan struct{})
	ccTMount(t, func(string, int, string) error {
		started <- struct{}{}
		<-finish
		return syscall.ECONNRESET
	})
	sent := ccTSent(t)
	dir := t.TempDir()

	const toHost = `mesh send "127.0.0.1" namespace "mountstartb" clear cc mount`
	for arg, want := range map[string][]string{
		"":    {toHost},
		" vm": {toHost + " vm"},
		// the host does not know the path
		" " + dir: {toHost + " " + dir, toHost + " " + vm.UUID},
	} {
		res := cc2TStart(t, ns, "cc mount vm "+dir, started)
		sent() // the search for the VM

		runCmdOK(t, ns, "clear cc mount other")
		if diff := cmp.Diff([]string{toHost + " other"}, sent()); diff != "" {
			t.Errorf("commands of the clear of another mount (-want +got):\n%s", diff)
		}

		slices.Sort(want)
		for i := range 2 {
			runCmdOK(t, ns, "clear cc mount"+arg)
			if diff := cmp.Diff(want, sent()); diff != "" {
				t.Errorf("commands of clear %d with clear cc mount%v (-want +got):\n%s", i+1, arg, diff)
			}
		}
		runCmdOK(t, ns, "clear cc mount other")
		if diff := cmp.Diff([]string{toHost + " other"}, sent()); diff != "" {
			t.Errorf("commands of the clear of another mount after clear cc mount%v (-want +got):\n%s", arg, diff)
		}
		finish <- struct{}{}
		if got := cc2TEnd(t, res); got != errCCMountStopped.Error() {
			t.Errorf("error of cc mount after clear cc mount%v = %q, want %q", arg, got, errCCMountStopped)
		}
		sent()
	}
}

// A host with a mount that is in use gets a clear of each other mount, also of one
// that still starts and that a clear marked before.
func TestClearCCEndsRemoteStartOfBusyHost(t *testing.T) {
	ns := nsTNew(t, "mountstartbusy")
	ns.setHosts(map[string]bool{"b": true})
	nsTUnmount(t, func(string) error { return syscall.EBUSY })
	ns.ccMounts["uuid-a"] = ccMount{Name: "a", Addr: "b:1", Path: "/a"}
	if _, err := ns.startCCMount("uuid-s", ccMount{Name: "s", Addr: "b", Path: "/s"}); err != nil {
		t.Fatal(err)
	}
	sent := ccTSent(t)

	const toB = `mesh send "b" namespace "mountstartbusy" clear cc `
	for _, tc := range []struct {
		cmd  string
		want []string
	}{
		{"clear cc", []string{toB + "commands", toB + "filter", toB + "mount uuid-s", toB + "prefix", toB + "responses"}},
		{"clear cc", []string{toB + "commands", toB + "filter", toB + "mount uuid-s", toB + "prefix", toB + "responses"}},
		{"clear cc mount", []string{toB + "mount uuid-s"}},
		{"clear cc mount a", nil},
	} {
		if got, want := runCmdErr(t, ns, tc.cmd), "unable to unmount /a: device or resource busy"; got != want {
			t.Errorf("%v: error = %q, want %q", tc.cmd, got, want)
		}
		if diff := cmp.Diff(tc.want, sent()); diff != "" {
			t.Errorf("commands of %v (-want +got):\n%s", tc.cmd, diff)
		}
	}
}
