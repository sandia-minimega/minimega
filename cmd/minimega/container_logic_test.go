// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/kr/pty"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// ctrTContainer returns an unlocked container in the state, below a temporary
// -base, with its instance folder and its cgroup v1 folders of plain files.
func ctrTContainer(t *testing.T, state VMState) *ContainerVM {
	t.Helper()

	setCgroup(t, t.TempDir())
	vm := testContainer(t, false)
	vm.lock.Unlock()
	vm.State = state
	for _, dir := range append(cgroupDirs(strconv.Itoa(vm.ID)), vm.instancePath) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	return vm
}

// ctrTWrite writes the file, and makes its folder.
func ctrTWrite(t *testing.T, path, text string) {
	t.Helper()
	fakeCgroup(t, filepath.Dir(path), filepath.Base(path), text)
}

// ctrTErrorLog returns the log at the level error.
func ctrTErrorLog(t *testing.T) *syncBuffer {
	t.Helper()

	var logs syncBuffer
	log.AddLogger("ctr-test", &logs, log.ERROR, false)
	t.Cleanup(func() { log.DelLogger("ctr-test") })

	return &logs
}

// Bug: a container that does not run kept its old VLAN alias after vm net
// connect and vm net disconnect, so its saved configuration had the old VLAN.
func TestStoppedContainerNetAlias(t *testing.T) {
	for _, tt := range []struct{ cmds, alias, saved string }{
		{"vm net connect ct0 0 lan2", "lan2", "br1,lan2"},
		{"vm net connect ct0 0 other//lan3 br2", "other//lan3", "br2,other//lan3"},
		{"vm net connect ct0 0 104", "104", "br1,104"},
		{"vm net disconnect ct0 0", "", ""},
		// on the default bridge, which the configuration does not name
		{"vm net disconnect ct0 0; vm net connect ct0 0 lan2", "lan2", "lan2"},
	} {
		t.Run(tt.cmds, func(t *testing.T) {
			original := vlans.Default
			t.Cleanup(func() { vlans.Default = original })
			vlans.Default = vlans.NewVLANs()
			for i, a := range [][2]string{{"ctr", "lan1"}, {"ctr", "lan2"}, {"other", "lan3"}} {
				if err := vlans.Default.AddAlias(a[0], a[1], 101+i); err != nil {
					t.Fatal(err)
				}
			}

			vm := ctrTContainer(t, VM_QUIT)
			vm.Name, vm.Namespace = "ct0", "ctr"
			vm.Networks = NetConfigs{{Alias: "lan1", VLAN: 101, Bridge: "br1"}}
			ns := &Namespace{Name: "ctr", Hosts: map[string]bool{hostname: true}, VMs: VMs{m: map[int]VM{vm.ID: vm}}}
			addTestNamespace(t, ns)
			for _, cmd := range strings.Split(tt.cmds, "; ") {
				runCmdOK(t, ns, cmd)
			}

			if got := vm.GetNetworks()[0].Alias; got != tt.alias {
				t.Errorf("alias %q, want %q", got, tt.alias)
			}
			if tt.saved == "" {
				return
			}
			if config, _ := savedBonds(t, vm.instancePath); !strings.Contains(config, "vm config networks "+tt.saved+"\n") {
				t.Errorf("saved configuration %q, want the network %v", config, tt.saved)
			}
		})
	}
}

// ctrTRead reads from c until the text arrives.
func ctrTRead(t *testing.T, c net.Conn, want string) {
	t.Helper()

	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	var got []byte
	buf := make([]byte, 256)
	for !strings.Contains(string(got), want) {
		n, err := c.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			t.Fatalf("read %q from the console, then %v, want %q", got, err, want)
		}
	}
}

// Bug: a client of the console stayed connected after the exit of the
// container, with its goroutine and the file descriptors of both sides.
func TestContainerConsole(t *testing.T) {
	vm := ctrTContainer(t, VM_RUNNING)
	dial := func(network, addr string) net.Conn {
		t.Helper()
		c, err := net.Dial(network, addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}

	// each launch makes a new console
	for launch := 0; launch < 2; launch++ {
		master, tty, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		vm.console(master)

		fmt.Fprintln(tty, "before")
		unix := dial("unix", vm.path("console"))
		ctrTRead(t, unix, "before")
		tcp := dial("tcp", fmt.Sprintf("127.0.0.1:%d", vm.ConsolePort))
		ctrTRead(t, tcp, "before") // from the scrollback

		// a client that leaves does not stop the others
		gone := dial("unix", vm.path("console"))
		if err := gone.(*net.UnixConn).CloseWrite(); err != nil {
			t.Fatal(err)
		}
		gone.SetReadDeadline(time.Now().Add(5 * time.Second))
		if got, err := io.ReadAll(gone); err != nil || !strings.Contains(string(got), "before") {
			t.Errorf("console of a client with no input: %q, %v, want the scrollback and the end", got, err)
		}

		fmt.Fprintln(tcp, "input")
		line := make([]byte, 16)
		if n, err := tty.Read(line); err != nil || string(line[:n]) != "input\n" {
			t.Errorf("the container read %q, %v, want the input of the client", line[:n], err)
		}
		ctrTRead(t, unix, "input") // the echo of the terminal

		// the last output arrives after the close of the listeners
		vm.launchCleanup(nil)
		fmt.Fprintln(tty, "last words")
		tty.Close()
		for _, c := range []net.Conn{unix, tcp} {
			c.SetReadDeadline(time.Now().Add(5 * time.Second))
			rest, err := io.ReadAll(c)
			if err != nil || !strings.Contains(string(rest), "last words") {
				t.Errorf("%v console after the exit: %q, %v, want the last output and the end", c.LocalAddr().Network(), rest, err)
			}
		}
		polltest.Until(t, "the close of the terminal", func() bool {
			_, err := master.Stat()
			return errors.Is(err, os.ErrClosed)
		})
	}
}

// Bug: a console client that did not read kept the terminal and all other
// clients of a container that exited.
func TestContainerConsoleStalledClient(t *testing.T) {
	original := containerDrainTimeout
	t.Cleanup(func() { containerDrainTimeout = original })
	containerDrainTimeout = 10 * time.Millisecond

	vm := ctrTContainer(t, VM_RUNNING)
	master, tty, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	vm.console(master)

	fmt.Fprintln(tty, "before")
	stalled, err := net.Dial("unix", vm.path("console"))
	if err != nil {
		t.Fatal(err)
	}
	defer stalled.Close()
	ctrTRead(t, stalled, "before")

	// fill the buffers of the connection and of the terminal
	output := []byte(strings.Repeat("x", 4096))
	for err == nil {
		if err := tty.SetWriteDeadline(time.Now().Add(500 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		_, err = tty.Write(output)
	}
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("write to the terminal: %v, want a timeout", err)
	}

	// the user opens the console again, on each listener
	var logs syncBuffer
	log.AddLogger("ctr-test", &logs, log.INFO, false)
	t.Cleanup(func() { log.DelLogger("ctr-test") })
	clients := []net.Conn{stalled}
	for _, addr := range [][2]string{
		{"unix", vm.path("console")},
		{"tcp", fmt.Sprintf("127.0.0.1:%d", vm.ConsolePort)},
	} {
		c, err := net.Dial(addr[0], addr[1])
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		clients = append(clients, c)
	}
	polltest.Until(t, "the accept of the new clients", func() bool {
		return strings.Count(logs.String(), "new connection: ") == 2
	})

	tty.Close()
	vm.launchCleanup(nil)
	polltest.Until(t, "the close of the terminal", func() bool {
		_, err := master.Stat()
		return errors.Is(err, os.ErrClosed)
	})
	for i, c := range clients {
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.Copy(io.Discard, c); err != nil {
			t.Errorf("console of client %d: %v, want the end", i, err)
		}
	}
}

// ctrTNukeSeams keeps containerNuke away from the host: it has no wait, an
// empty folder of links, no mounts file, and functions that fail the test.
func ctrTNukeSeams(t *testing.T) {
	t.Helper()

	delay, mounts, unmount, kill, netns := containerNukeDelay, containerMounts, containerUnmount, containerKill, containerNetnsDir
	t.Cleanup(func() {
		containerNukeDelay, containerMounts, containerUnmount, containerKill, containerNetnsDir = delay, mounts, unmount, kill, netns
	})

	setCgroup(t, t.TempDir())
	containerNukeDelay = 0
	containerMounts = filepath.Join(t.TempDir(), "mounts")
	containerNetnsDir = t.TempDir()
	containerUnmount = func(path string, _ int) error {
		t.Errorf("unmount of %v", path)
		return nil
	}
	containerKill = func(pid int, sig syscall.Signal) error {
		t.Errorf("kill of %v with %v", pid, sig)
		return nil
	}
}

// containerNuke kills the processes in the cgroups, unmounts the overlays, and
// removes the links to network namespaces. It goes on after each error.
// Bug: it killed the process group of minimega for a process outside the pid
// namespace of minimega, which has the pid 0 in cgroup.procs.
func TestContainerNuke(t *testing.T) {
	ctrTNukeSeams(t)
	logs := ctrTErrorLog(t)

	type call struct {
		Pid    int
		Signal syscall.Signal
	}
	var kills []call
	containerKill = func(pid int, sig syscall.Signal) error {
		kills = append(kills, call{pid, sig})
		switch pid {
		case 101:
			return syscall.ESRCH
		case 102:
			return syscall.EPERM
		}
		return nil
	}
	freezer := cgroupDir("freezer", "1")
	ctrTWrite(t, filepath.Join(freezer, "cgroup.procs"), "0\n-1\n101\n102\n103\n")
	ctrTWrite(t, filepath.Join(freezer, "freezer.state"), "FROZEN")
	// a process list that minimega cannot read
	if err := os.MkdirAll(filepath.Join(cgroupDir("memory", "1"), "cgroup.procs"), 0o755); err != nil {
		t.Fatal(err)
	}

	ctrTWrite(t, containerMounts, "proc /proc proc rw 0 0\nmegamount_1 /b/1/fs overlay rw 0 0\nmegamount_2 /b/2/fs overlay rw 0 0\n")
	var unmounts []string
	containerUnmount = func(path string, _ int) error {
		unmounts = append(unmounts, path)
		if path == "/b/1/fs" {
			return syscall.EBUSY
		}
		return nil
	}

	// a folder with a file stands for a link that minimega cannot remove
	ctrTWrite(t, filepath.Join(containerNetnsDir, "meganet_1", "file"), "")
	ctrTWrite(t, filepath.Join(containerNetnsDir, "meganet_2"), "")
	ctrTWrite(t, filepath.Join(containerNetnsDir, "other"), "")

	containerNuke()

	if diff := cmp.Diff([]call{{101, syscall.SIGKILL}, {102, syscall.SIGKILL}, {103, syscall.SIGKILL}}, kills); diff != "" {
		t.Errorf("killed processes (-want +got):\n%v", diff)
	}
	if got, err := os.ReadFile(filepath.Join(freezer, "freezer.state")); err != nil || string(got) != "THAWED" {
		t.Errorf("freezer.state: %q, %v, want THAWED", got, err)
	}
	if diff := cmp.Diff([]string{"/b/1/fs", "/b/2/fs"}, unmounts); diff != "" {
		t.Errorf("unmounts (-want +got):\n%v", diff)
	}

	entries, err := os.ReadDir(containerNetnsDir)
	if err != nil {
		t.Fatal(err)
	}
	var links []string
	for _, e := range entries {
		links = append(links, e.Name())
	}
	if diff := cmp.Diff([]string{"meganet_1", "other"}, links); diff != "" {
		t.Errorf("links that stay (-want +got):\n%v", diff)
	}
	if _, err := os.Stat(cgroupDir("memory")); !os.IsNotExist(err) {
		t.Errorf("cgroup with no process: %v, want it removed", err)
	}

	for _, want := range []string{"unable to kill 102", "overlay unmount megamount_1", "meganet_1"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("the log does not have %q: %v", want, logs)
		}
	}
	if strings.Contains(logs.String(), "unable to kill 101") {
		t.Error("the log has an error for a process that is gone")
	}
}

// Bug: the launch ignored a failed write of the UUID file. It now fails before
// it opens its pipes.
func TestContainerLaunchErrorPipes(t *testing.T) {
	// the garbage collector also closes the files
	defer debug.SetGCPercent(debug.SetGCPercent(-1))

	setContainerInit(t, nil)
	vm := testContainer(t, false)
	ctrTWrite(t, vm.path("uuid/file"), "")

	pipes := func() (n int) {
		t.Helper()
		fds, err := filepath.Glob("/proc/self/fd/*")
		if err != nil {
			t.Fatal(err)
		}
		for _, fd := range fds {
			if target, err := os.Readlink(fd); err == nil && strings.HasPrefix(target, "pipe:") {
				n++
			}
		}
		return n
	}

	before := pipes()
	if err := vm.Launch(); err == nil || !strings.HasPrefix(err.Error(), "uuid: ") {
		t.Fatalf("launch: %v, want an error for the UUID file", err)
	}
	if after := pipes(); after > before {
		t.Errorf("open pipe files: %v after the launch, %v before", after, before)
	}
}

// A launch that fails before the start of the shim sets the error state, and
// its error has the step.
func TestContainerLaunchPrepareErrors(t *testing.T) {
	for _, tt := range []struct {
		name    string
		prepare func(t *testing.T, vm *ContainerVM)
		want    string
	}{
		{"alias exists", func(t *testing.T, vm *ContainerVM) {
			ctrTWrite(t, filepath.Join(*f_base, "namespaces", vm.Namespace, vm.UUID), "")
		}, "createInstancePathAlias: "},
		// Bug: the container started, and it had the UUID of the host.
		{"uuid is a folder", func(t *testing.T, vm *ContainerVM) {
			ctrTWrite(t, vm.path("uuid/file"), "")
		}, "uuid: open"},
		{"fifo is a folder", func(t *testing.T, vm *ContainerVM) {
			vm.Fifos = 1
			ctrTWrite(t, vm.path("fifo0/file"), "")
		}, "fifo: remove"},
		{"volume below a file", func(t *testing.T, vm *ContainerVM) {
			file := filepath.Join(t.TempDir(), "file")
			ctrTWrite(t, file, "")
			vm.VolumePaths = map[string]string{"/v": filepath.Join(file, "v")}
		}, "start container: mkdir"},
		{"overlay folder is a file", func(t *testing.T, vm *ContainerVM) {
			vm.Snapshot = true
			ctrTWrite(t, vm.path("fs"), "")
		}, "overlayMount: mkdir"},
		{"work folder is a file", func(t *testing.T, vm *ContainerVM) {
			vm.Snapshot = true
			ctrTWrite(t, vm.path("fs_work"), "")
		}, "overlayMount: mkdir"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setContainerInit(t, nil)
			vm := testContainer(t, false)
			tt.prepare(t, vm)

			err := vm.Launch()
			if err == nil || !strings.HasPrefix(err.Error(), tt.want) {
				t.Errorf("launch: %v, want %q", err, tt.want)
			}
			if got := vm.GetState(); got != VM_ERROR {
				t.Errorf("state %v, want %v", got, VM_ERROR)
			}
			if got, want := vm.Tag("error"), fmt.Sprint(err); got != want {
				t.Errorf("error tag %q, want %q", got, want)
			}
		})
	}
}
