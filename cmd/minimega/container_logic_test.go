// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/kr/pty"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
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

// Bug: a console client that did not read blocked the output of the container and
// the console of all other clients.
func TestContainerConsoleClientTimeout(t *testing.T) {
	original := containerClientTimeout
	t.Cleanup(func() { containerClientTimeout = original })
	containerClientTimeout = 200 * time.Millisecond

	for _, network := range []string{"unix", "tcp"} {
		t.Run(network, func(t *testing.T) {
			var logs syncBuffer
			log.AddLogger("ctr-test", &logs, log.INFO, false)
			t.Cleanup(func() { log.DelLogger("ctr-test") })
			ended := func() int { return strings.Count(logs.String(), "disconnection: ") }

			vm := ctrTContainer(t, VM_RUNNING)
			master, tty, err := pty.Open()
			if err != nil {
				t.Fatal(err)
			}
			vm.console(master)
			t.Cleanup(func() {
				vm.launchCleanup(nil)
				tty.Close()
				polltest.Until(t, "the close of the terminal", func() bool {
					_, err := master.Stat()
					return errors.Is(err, os.ErrClosed)
				})
			})
			fmt.Fprintln(tty, "before")
			dial := func(network, addr string) net.Conn {
				t.Helper()
				c, err := net.Dial(network, addr)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { c.Close() })
				ctrTRead(t, c, "before")
				return c
			}
			reads := dial("unix", vm.path("console"))
			addr := vm.path("console")
			if network == "tcp" {
				addr = fmt.Sprintf("127.0.0.1:%d", vm.ConsolePort)
			}
			stalled := dial(network, addr)

			var last syncBuffer
			done := make(chan struct{})
			reads.SetReadDeadline(time.Time{})
			go func() {
				defer close(done)
				io.Copy(&last, reads)
			}()

			// write until the client that does not read is gone
			output := []byte(strings.Repeat("x", 4096))
			for ended() == 0 {
				if err := tty.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
					t.Fatal(err)
				}
				if _, err := tty.Write(output); err != nil {
					t.Fatalf("output of the container: %v", err)
				}
			}
			stalled.SetReadDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.Copy(io.Discard, stalled); errors.Is(err, os.ErrDeadlineExceeded) {
				t.Error("the client that does not read is still connected")
			}
			if n := strings.Count(logs.String(), "does not read"); n != 1 {
				t.Errorf("%d warnings, want 1: %v", n, logs.String())
			}

			fmt.Fprintln(tty, "after")
			polltest.Until(t, "the other client reads the output", func() bool { return strings.Contains(last.String(), "after") })
			reads.Close()
			<-done
			polltest.Until(t, "the end of the other client", func() bool { return ended() == 2 })
		})
	}
}

// A console client that reads slowly stays connected, also when one write takes
// longer than the limit.
func TestConsoleClientSlowReader(t *testing.T) {
	l, err := net.Listen("unix", filepath.Join(t.TempDir(), "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	reader, err := net.Dial("unix", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	conn, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.(*net.UnixConn).SetWriteBuffer(4096); err != nil {
		t.Fatal(err)
	}

	const size = 64 << 10
	client := &consoleClient{Conn: conn, timeout: 500 * time.Millisecond}
	start, done := time.Now(), make(chan error, 1)
	go func() {
		n, err := client.Write(make([]byte, size))
		if err == nil && time.Since(start) < client.timeout {
			err = errors.New("the write did not take longer than the limit")
		} else if n != size {
			err = fmt.Errorf("wrote %d bytes: %w", n, err)
		}
		done <- err
	}()

	buf := make([]byte, 1024)
	for got := 0; got < size; {
		time.Sleep(10 * time.Millisecond) // a slow client, not an order of events
		n, err := reader.Read(buf)
		if err != nil {
			t.Fatalf("read after %d bytes: %v", got, err)
		}
		got += n
	}
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// ctrTConn is a connection that hands each Write to write.
type ctrTConn struct {
	net.Conn
	write  func(p []byte) (int, error)
	closed atomic.Bool
}

func (c *ctrTConn) Write(p []byte) (int, error)      { return c.write(p) }
func (c *ctrTConn) SetWriteDeadline(time.Time) error { return nil }
func (c *ctrTConn) Close() error                     { c.closed.Store(true); return nil }
func (c *ctrTConn) RemoteAddr() net.Addr             { return &net.UnixAddr{} }
func (c *ctrTConn) LocalAddr() net.Addr              { return &net.UnixAddr{} }

// Bug: the scrollback of a new console client could go into the middle of the output
// when the client read slowly.
func TestConsoleClientTwoWriters(t *testing.T) {
	t.Run("short writes", func(t *testing.T) {
		var mu sync.Mutex
		var got []byte
		client := &consoleClient{timeout: time.Minute, Conn: &ctrTConn{write: func(p []byte) (int, error) {
			defer runtime.Gosched() // the other writer is next, if it can write
			mu.Lock()
			defer mu.Unlock()
			got = append(got, p[0])
			if len(p) > 1 {
				return 1, os.ErrDeadlineExceeded
			}
			return 1, nil
		}}}

		var ready, done sync.WaitGroup
		for _, c := range []byte("ab") {
			ready.Add(1)
			done.Add(1)
			go func() {
				defer done.Done()
				ready.Done()
				ready.Wait()
				if n, err := client.Write(bytes.Repeat([]byte{c}, 4096)); n != 4096 || err != nil {
					t.Errorf("write of %c = %d, %v, want 4096 bytes", c, n, err)
				}
			}()
		}
		done.Wait()
		if len(got) != 8192 || len(slices.Compact(got)) != 2 {
			t.Errorf("the client got %d bytes, and the writes are mixed: %.40q", len(got), got)
		}
	})

	// the wait for the first writer does not count for the limit of the second
	t.Run("long first write", func(t *testing.T) {
		const limit = 500 * time.Millisecond
		var calls atomic.Int32
		first := make(chan struct{})
		conn := &ctrTConn{write: func(p []byte) (int, error) {
			switch calls.Add(1) {
			case 1:
				close(first)
				time.Sleep(limit * 6 / 5) // a slow client, not an order of events
			case 2:
				return 0, os.ErrDeadlineExceeded
			}
			return len(p), nil
		}}
		client := &consoleClient{timeout: limit, Conn: conn}

		done := make(chan error, 1)
		go func() {
			_, err := client.Write([]byte("output"))
			done <- err
		}()
		<-first
		_, err := client.Write([]byte("scrollback"))
		if err := errors.Join(<-done, err); err != nil || conn.closed.Load() {
			t.Errorf("writes: %v, closed = %v, want both writes and an open connection", err, conn.closed.Load())
		}
	})

	// a client that does not read costs one limit, not one for each writer
	t.Run("client that does not read", func(t *testing.T) {
		conn, reader := net.Pipe()
		defer reader.Close()
		client := &consoleClient{timeout: 100 * time.Millisecond, Conn: conn}

		errs := make(chan error, 2)
		for range 2 {
			go func() {
				_, err := client.Write([]byte("output"))
				errs <- err
			}()
		}
		polltest.Within(t, "the writes", func() {
			err := errors.Join(<-errs, <-errs)
			if !errors.Is(err, os.ErrDeadlineExceeded) || !errors.Is(err, io.ErrClosedPipe) {
				t.Errorf("writes: %v, want one timeout and one closed connection", err)
			}
		})
	})

	// the end of the container closes the connection of each client
	t.Run("close", func(t *testing.T) {
		conn, reader := net.Pipe()
		defer reader.Close()
		client := &consoleClient{timeout: time.Hour, Conn: conn}

		errs := make(chan error, 2)
		for range 2 {
			go func() {
				_, err := client.Write([]byte("output"))
				errs <- err
			}()
		}
		if _, err := reader.Read(make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		polltest.Within(t, "the writes", func() {
			client.Close()
			for range 2 {
				if err := <-errs; !errors.Is(err, io.ErrClosedPipe) {
					t.Errorf("write: %v, want %v", err, io.ErrClosedPipe)
				}
			}
		})
	})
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

// Bug: a process outside minimega's pid namespace has pid 0 in cgroup.procs,
// and killing it killed minimega's own process group.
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

// A console that cannot listen does not stop the launch, and the log has the
// reason.
func TestContainerConsoleNoFolder(t *testing.T) {
	vm := ctrTContainer(t, VM_RUNNING)
	if err := os.Remove(vm.instancePath); err != nil {
		t.Fatal(err)
	}
	logs := ctrTErrorLog(t)
	master, tty, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}

	vm.console(master)
	if vm.ConsolePort != 0 {
		t.Errorf("console port %v, want none", vm.ConsolePort)
	}
	if want := "could not start unix domain socket console"; !strings.Contains(logs.String(), want) {
		t.Errorf("the log does not have %q: %v", want, logs)
	}

	tty.Close()
	master.Close()
}

// Without a mounts file and with a file in place of the links folder,
// containerNuke logs both errors.
func TestContainerNukeNoFiles(t *testing.T) {
	ctrTNukeSeams(t)
	logs := ctrTErrorLog(t)
	containerNetnsDir = filepath.Join(t.TempDir(), "file")
	ctrTWrite(t, containerNetnsDir, "")

	containerNuke()

	for _, path := range []string{containerMounts, containerNetnsDir} {
		if !strings.Contains(logs.String(), path) {
			t.Errorf("the log does not have an error for %v: %v", path, logs)
		}
	}
}

func TestContainerOverlayUnmountRetries(t *testing.T) {
	unmount, delay := containerUnmount, containerRetryDelay
	t.Cleanup(func() { containerUnmount, containerRetryDelay = unmount, delay })
	containerRetryDelay = 0

	for _, tt := range []struct {
		name  string
		busy  int   // number of unmounts that find the overlay busy
		err   error // result of the unmount after them
		calls int
		want  string
	}{
		{"busy two times", 2, nil, 3, ""},
		{"always busy", UnmountRetries, nil, UnmountRetries, "unable to unmount overlay"},
		{"other error", 1, syscall.EINVAL, 2, "overlay unmount: invalid argument"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vm := ctrTContainer(t, VM_QUIT)
			vm.Snapshot, vm.overlay, vm.effectivePath = true, true, "/overlay"
			calls := 0
			containerUnmount = func(path string, _ int) error {
				if path != "/overlay" {
					t.Errorf("unmount of %v, want /overlay", path)
				}
				if calls++; calls <= tt.busy {
					return syscall.EBUSY
				}
				return tt.err
			}

			var got string
			if err := vm.Flush(); err != nil {
				got = err.Error()
			}
			if got != tt.want {
				t.Errorf("flush: %q, want %q", got, tt.want)
			}
			if calls != tt.calls {
				t.Errorf("%v unmounts, want %v", calls, tt.calls)
			}
			// a flush that fails keeps the folder, because the overlay is still there
			if _, err := os.Stat(vm.instancePath); (err == nil) != (tt.want != "") {
				t.Errorf("instance folder after the flush: %v", err)
			}
		})
	}
}

// Bug: a container that stayed after a failed "vm flush" had no overlay any more, and
// its next start did not mount it again.
func TestContainerStartAfterFailedFlush(t *testing.T) {
	unmount := containerUnmount
	t.Cleanup(func() { containerUnmount = unmount })
	containerUnmount = func(string, int) error { return nil }
	mounts := filepath.Join(t.TempDir(), "mounts")
	nsTTool(t, "mount", "echo mount >> "+mounts)

	vm := ctrTContainer(t, VM_QUIT)
	vm.Tags = map[string]string{}
	vm.Snapshot, vm.overlay, vm.effectivePath = true, true, vm.path("fs")
	// the flush cannot remove an alias that is a folder with a file
	ctrTWrite(t, filepath.Join(*f_base, "namespaces", vm.Namespace, vm.UUID, "x"), "")
	wantErr(t, vm.Flush(), "directory not empty")

	// each start stops after the overlay, and the second one has an overlay
	setContainerInit(t, nil)
	ctrTWrite(t, vm.path("uuid/file"), "")
	for range 2 {
		wantErr(t, vm.Start(), "uuid: open")
		if got, err := os.ReadFile(mounts); string(got) != "mount\n" || !vm.overlay {
			t.Errorf("mounts %q, %v, and overlay = %v, want one mount", got, err, vm.overlay)
		}
	}
}

func TestContainerStartStopErrors(t *testing.T) {
	vm := ctrTContainer(t, VM_RUNNING)
	freezer := filepath.Join(vm.cgroup("freezer"), "freezer.state")

	if err := vm.Start(); err != nil {
		t.Errorf("start of a running container: %v", err)
	}
	if _, err := os.Stat(freezer); !os.IsNotExist(err) {
		t.Errorf("start of a running container wrote the freezer: %v", err)
	}

	for _, step := range []struct {
		name   string
		run    func() error
		state  VMState
		frozen string
	}{
		{"stop", vm.Stop, VM_PAUSED, "FROZEN"},
		{"start", vm.Start, VM_RUNNING, "THAWED"},
	} {
		if err := step.run(); err != nil {
			t.Errorf("%v: %v", step.name, err)
		}
		if got := vm.GetState(); got != step.state {
			t.Errorf("state after the %v: %v, want %v", step.name, got, step.state)
		}
		if got, err := os.ReadFile(freezer); err != nil || string(got) != step.frozen {
			t.Errorf("freezer after the %v: %q, %v, want %v", step.name, got, err, step.frozen)
		}
	}

	// a folder in place of the file makes each write fail
	if err := os.Remove(freezer); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(freezer, 0o755); err != nil {
		t.Fatal(err)
	}
	fails := func(name string, run func() error, want string, state VMState) {
		t.Helper()
		if err := run(); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%v: %v, want %q", name, err, want)
		}
		if got := vm.GetState(); got != state {
			t.Errorf("state after the %v: %v, want %v", name, got, state)
		}
	}
	fails("refused stop", vm.Stop, "unstoppable: freezer: ", VM_RUNNING)
	vm.State = VM_PAUSED
	fails("refused start", vm.Start, "unstartable: freezer: ", VM_PAUSED)
	fails("stop of a paused container", vm.Stop, fmt.Sprintf("vm not running: %v", vm.ID), VM_PAUSED)
}

func TestContainerConflicts(t *testing.T) {
	// sameFS returns another container with the filesystem of vm
	sameFS := func(vm *ContainerVM, snapshot bool) VM {
		return &ContainerVM{
			BaseVM:          &BaseVM{Name: "b", BaseConfig: BaseConfig{UUID: "b", Snapshot: snapshot}},
			ContainerConfig: ContainerConfig{FilesystemPath: vm.FilesystemPath},
		}
	}

	for _, tt := range []struct {
		name  string
		other func(vm *ContainerVM) VM
		want  string
	}{
		{"same filesystem with snapshots", func(vm *ContainerVM) VM { return sameFS(vm, true) }, ""},
		{"same filesystem", func(vm *ContainerVM) VM { return sameFS(vm, false) }, "filesystem conflict with vm "},
		{"KVM with the name", func(vm *ContainerVM) VM {
			kvm := testVM(KVM, VM_RUNNING).(*KvmVM)
			kvm.Name = vm.Name
			return kvm
		}, "duplicate VM name"},
		{"Android with the name", func(vm *ContainerVM) VM {
			android := testVM(ANDROID, VM_RUNNING).(*AndroidVM)
			android.Name = vm.Name
			return android
		}, "duplicate VM name"},
		{"unknown type", func(*ContainerVM) VM { return nil }, "unknown VM type"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vm := ctrTContainer(t, VM_RUNNING)
			vm.Snapshot = true

			err := vm.Conflicts(tt.other(vm))
			if tt.want == "" {
				if err != nil {
					t.Errorf("conflict %v, want none", err)
				}
				return
			}
			if err == nil || !strings.HasPrefix(err.Error(), tt.want) {
				t.Errorf("conflict %v, want %q", err, tt.want)
			}
		})
	}
}

func TestContainerConnectErrors(t *testing.T) {
	cc, err := ron.NewServer(t.TempDir(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cc.Destroy)

	vm := ctrTContainer(t, VM_RUNNING)
	vm.Backchannel = true
	vm.effectivePath = filepath.Join(t.TempDir(), "missing")
	if err := vm.Connect(cc); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("connect without the filesystem: %v, want %v", err, os.ErrNotExist)
	}

	// a failed connect does not count as connected
	vm.effectivePath = shortTempDir(t)
	dial := func() error {
		c, err := net.Dial("unix", filepath.Join(vm.effectivePath, "cc"))
		if err == nil {
			c.Close()
		}
		return err
	}
	for _, name := range []string{"connect", "second connect"} {
		if err := vm.Connect(cc); err != nil {
			t.Errorf("%v: %v", name, err)
		}
		if err := dial(); err != nil {
			t.Errorf("dial after the %v: %v", name, err)
		}
	}
	if err := vm.Disconnect(cc); err != nil {
		t.Errorf("disconnect: %v", err)
	}

	vm.Backchannel = false
	if err := errors.Join(vm.Connect(cc), vm.Disconnect(cc)); err != nil {
		t.Errorf("no backchannel: %v", err)
	}
	if err := dial(); err == nil {
		t.Error("cc listens for a container with no backchannel")
	}
}

// Bug: when the folder of a container went away, the next start made the folder
// again, but cc did not listen in it.
func TestContainerConnectFolderGone(t *testing.T) {
	cc, err := ron.NewServer(t.TempDir(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cc.Destroy)

	vm := ctrTContainer(t, VM_RUNNING)
	vm.Backchannel = true
	vm.effectivePath = shortTempDir(t)
	socket := filepath.Join(vm.effectivePath, "cc")
	connect := func() os.FileInfo {
		t.Helper()
		if err := vm.Connect(cc); err != nil {
			t.Fatalf("connect: %v", err)
		}
		fi, err := os.Lstat(socket)
		if err != nil {
			t.Fatalf("socket after the connect: %v", err)
		}
		c, err := net.Dial("unix", socket)
		if err != nil {
			t.Fatalf("dial after the connect: %v", err)
		}
		c.Close()
		return fi
	}

	// a connect with the socket there keeps the socket
	if first, second := connect(), connect(); !os.SameFile(first, second) {
		t.Error("the second connect made a new socket")
	}

	if err := os.RemoveAll(vm.effectivePath); err != nil {
		t.Fatal(err)
	}
	if err := vm.Connect(cc); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("connect without the folder: %v, want %v", err, os.ErrNotExist)
	}
	if err := os.Mkdir(vm.effectivePath, 0o755); err != nil {
		t.Fatal(err)
	}
	connect()

	// one step from the loss of the folder to the new listener, as in a start
	if err := errors.Join(os.RemoveAll(vm.effectivePath), os.Mkdir(vm.effectivePath, 0o755)); err != nil {
		t.Fatal(err)
	}
	connect()

	if err := vm.Disconnect(cc); err != nil {
		t.Errorf("disconnect: %v", err)
	}
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("socket after the disconnect: %v, want %v", err, os.ErrNotExist)
	}
}

func TestContainerProcStats(t *testing.T) {
	vm := ctrTContainer(t, VM_RUNNING)
	if _, err := vm.ProcStats(); !os.IsNotExist(err) {
		t.Errorf("no cgroup.procs: %v, want %v", err, os.ErrNotExist)
	}

	// no process has the pid 999999999
	self := os.Getpid()
	for _, tt := range []struct {
		name  string
		procs string
		want  []int
	}{
		{"one process", fmt.Sprintf("%v\n999999999\nx\n", self), []int{self}},
		{"past the limit", fmt.Sprintf("%v%v\n", strings.Repeat("999999999\n", ProcLimit), self), nil},
	} {
		ctrTWrite(t, filepath.Join(vm.cgroup("freezer"), "cgroup.procs"), tt.procs)
		stats, err := vm.ProcStats()
		if err != nil {
			t.Errorf("%v: %v", tt.name, err)
		}
		var got []int
		for pid, stat := range stats {
			if stat != nil {
				got = append(got, pid)
			}
		}
		if diff := cmp.Diff(tt.want, got); diff != "" {
			t.Errorf("%v: processes (-want +got):\n%v", tt.name, diff)
		}
	}
}

// ctrTFailWriter fails each write.
type ctrTFailWriter struct{}

func (ctrTFailWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestContainerWriteConfigError(t *testing.T) {
	vm := ctrTContainer(t, VM_RUNNING)
	vm.Networks = NetConfigs{{VLAN: 1}}
	if err := vm.WriteConfig(ctrTFailWriter{}); !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("error %v, want %v", err, io.ErrClosedPipe)
	}
}

// The files of cgroup v1, which a host with cgroup v2 does not have.
func TestContainerPopulateCgroupsV1(t *testing.T) {
	setCgroup(t, t.TempDir())
	if err := containerPopulateCgroups(7, 2, 64); err != nil {
		t.Fatal(err)
	}

	pid := strconv.Itoa(os.Getpid())
	for _, f := range []struct{ controller, name, want string }{
		{"devices", "devices.deny", "a"},
		// a plain file keeps only the last rule
		{"devices", "devices.allow", containerDevices[len(containerDevices)-1]},
		{"cpu", "cpu.cfs_period_us", "1000000"},
		{"cpu", "cpu.cfs_quota_us", "2000000"},
		{"memory", "memory.limit_in_bytes", "64M"},
		{"freezer", "cgroup.procs", pid},
		{"memory", "cgroup.procs", pid},
		{"devices", "cgroup.procs", pid},
		{"cpu", "cgroup.procs", pid},
	} {
		path := filepath.Join(cgroupDir(f.controller, "7"), f.name)
		// minimega makes the devices files with no read permission
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != f.want {
			t.Errorf("%v: %q, %v, want %q", path, got, err, f.want)
		}

		t.Run("no "+f.controller+" "+f.name, func(t *testing.T) {
			setCgroup(t, t.TempDir())
			path := filepath.Join(cgroupDir(f.controller, "7"), f.name)
			if err := os.MkdirAll(path, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := containerPopulateCgroups(7, 2, 64); !errors.Is(err, syscall.EISDIR) || !strings.Contains(err.Error(), path) {
				t.Errorf("error %v, want %v for %v", err, syscall.EISDIR, path)
			}
		})
	}
}

func TestContainerInitV1Errors(t *testing.T) {
	for _, tt := range []struct{ controller, name, want string }{
		{"freezer", "cgroup.clone_children", "setting cgroup: "},
		{"memory", "memory.use_hierarchy", "setting use_hierarchy: "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setCgroup(t, t.TempDir())
			setContainerInit(t, nil)
			containerInitOnce = false
			if err := os.MkdirAll(filepath.Join(cgroupDir(tt.controller), tt.name), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := containerInit(); err == nil || !strings.HasPrefix(err.Error(), tt.want) {
				t.Errorf("error %v, want %q", err, tt.want)
			}
		})
	}
}

// containerSetCapabilities needs these errors: without them, init would keep
// all capabilities of minimega.
func TestCapabilityCallErrors(t *testing.T) {
	var data capData
	for name, err := range map[string]error{
		"capget": capget(&capHeader{version: 1}, &data),
		"capset": capset(&capHeader{version: 1}, &data),
		"prctl":  prctl(-1, 0, 0, 0, 0),
	} {
		if err != syscall.EINVAL {
			t.Errorf("%v: %v, want %v", name, err, syscall.EINVAL)
		}
	}
}

func TestContainerFieldErrors(t *testing.T) {
	want := "without a configured filesystem"
	if _, err := NewContainer("", "ctr", NewVMConfig()); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("container with no filesystem: %v, want %q", err, want)
	}

	vm := ctrTContainer(t, VM_RUNNING)
	if _, err := vm.Screenshot(0); err == nil {
		t.Error("screenshot of a container: got none, want an error")
	}
}
