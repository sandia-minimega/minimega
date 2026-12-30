// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// deadTVM makes the folder of a VM that an earlier minimega launched, and its
// alias. fs is the filesystem of a container.
func deadTVM(t *testing.T, id int, fs string, snapshot bool) string {
	t.Helper()

	dir := filepath.Join(*f_base, strconv.Itoa(id))
	config := "vm config memory 64\n"
	if fs != "" {
		config += "vm config snapshot " + strconv.FormatBool(snapshot) + "\nvm config filesystem " + quoteArg(fs) + "\n"
	}
	ctrTWrite(t, filepath.Join(dir, "config"), config)
	if fs != "" && snapshot {
		ctrTWrite(t, filepath.Join(dir, "fs", "old"), "")
		ctrTWrite(t, filepath.Join(dir, "fs_work", "work"), "")
	}

	aliases := filepath.Join(*f_base, "namespaces", "n")
	if err := os.MkdirAll(aliases, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(aliases, "uuid"+strconv.Itoa(id))); err != nil {
		t.Fatal(err)
	}

	return dir
}

// deadTNetns makes the link to the network namespace of a container.
func deadTNetns(t *testing.T, id int, target string) {
	t.Helper()

	if err := os.Symlink(target, filepath.Join(containerNetnsDir, "meganet_"+strconv.Itoa(id))); err != nil {
		t.Fatal(err)
	}
}

// deadTSocket makes a unix socket. No process listens on a dead one.
func deadTSocket(t *testing.T, dir string, dead bool) string {
	t.Helper()

	path := filepath.Join(dir, "cc")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path})
	if err != nil {
		t.Fatal(err)
	}
	l.SetUnlinkOnClose(false)
	t.Cleanup(func() { l.Close() })
	if dead {
		l.Close()
	}

	return path
}

// deadTNames returns the names in a folder, with a space between them.
func deadTNames(t *testing.T, dir string) string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}

	return strings.Join(names, " ")
}

// Bug: after a crash, a new container with the VM ID of an old one failed on the
// old link or overlay, or it had the files and sockets of the old one.
func TestContainerCleanDead(t *testing.T) {
	ctrTNukeSeams(t)
	logs := ctrTErrorLog(t)

	// the path of a unix socket is short
	base, err := os.MkdirTemp("", "dead")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	// a relative path that leads through a link
	real := filepath.Join(base, "b x")
	if err := errors.Join(os.Mkdir(real, 0o755), os.Symlink("b x", filepath.Join(base, "link"))); err != nil {
		t.Fatal(err)
	}
	if real, err = filepath.EvalSymlinks(real); err != nil {
		t.Fatal(err)
	}
	t.Chdir(base)
	old := *f_base
	*f_base = "link"
	t.Cleanup(func() { *f_base = old })

	const own = "/proc/self/ns/net"
	running := filepath.Join(base, "netns")
	if err := os.WriteFile(running, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	shared, used, file := filepath.Join(base, "my fs"), filepath.Join(base, "used"), filepath.Join(base, "file")
	for _, dir := range []string{shared, used, file} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	dead, live := deadTSocket(t, shared, true), deadTSocket(t, used, false)
	ctrTWrite(t, filepath.Join(file, "cc"), "a file of the user")

	mount := func(id, name string) string {
		return ccMountEscape.Replace(filepath.Join(real, id, name)) + " overlay rw 0 0\n"
	}
	ctrTWrite(t, containerMounts, "proc /proc proc rw 0 0\nmegamount_1 "+mount("1", "fs")+"megamount_10 "+mount("10", "fs")+
		"megamount_2 "+mount("2", "fs")+"/dev/sda1 "+mount("5", "data")+"megamount_6 "+mount("6", "fs")+"/dev/sda1 "+mount("12", "fs"))
	var unmounts []string
	containerUnmount = func(path string, _ int) error {
		unmounts = append(unmounts, path)
		if strings.HasSuffix(path, "/6/fs") {
			return syscall.EBUSY
		}
		return nil
	}

	deadTVM(t, 1, "/fs", true) // the process is gone
	deadTNetns(t, 1, "/proc/none/ns/net")
	deadTVM(t, 2, "/fs", true) // still runs
	deadTNetns(t, 2, running)
	deadTVM(t, 3, "", false) // not a container, with the link of a container of another -base
	deadTNetns(t, 3, "/proc/none/ns/net")
	deadTVM(t, 4, shared, false) // another process has the PID now
	deadTNetns(t, 4, own)
	deadTVM(t, 5, "/fs", true) // something else is mounted in the folder
	deadTVM(t, 6, "/fs", true) // the unmount fails
	deadTVM(t, 7, used, false) // another process uses the socket
	deadTNetns(t, 8, own)      // no folder
	deadTVM(t, 9, file, false) // the cc in its filesystem is no socket
	// a KVM VM that has the folder of an old container
	ctrTWrite(t, filepath.Join(deadTVM(t, 11, "", false), "fs_work", "work"), "")
	deadTVM(t, 12, "/fs", true) // fs has a mount that is not the overlay
	// a launch that failed before minimega wrote the configuration
	ctrTWrite(t, filepath.Join(*f_base, "13", "uuid"), "")
	ctrTWrite(t, filepath.Join(*f_base, "taps"), "")
	ctrTWrite(t, filepath.Join(*f_base, "files", "image"), "")
	// a crash before minimega wrote the configuration
	ctrTWrite(t, filepath.Join(*f_base, "10", "fs_work", "work"), "")

	containerCleanDead()

	if got, want := deadTNames(t, *f_base), "11 12 2 3 5 6 files namespaces taps"; got != want {
		t.Errorf("files after the clean-up: %v, want %v", got, want)
	}
	if got, want := deadTNames(t, filepath.Join(*f_base, "namespaces", "n")), "uuid11 uuid12 uuid2 uuid3 uuid5 uuid6"; got != want {
		t.Errorf("aliases after the clean-up: %v, want %v", got, want)
	}
	if got, want := deadTNames(t, containerNetnsDir), "meganet_2"; got != want {
		t.Errorf("links after the clean-up: %v, want %v", got, want)
	}
	want := []string{filepath.Join(real, "1", "fs"), filepath.Join(real, "10", "fs"), filepath.Join(real, "6", "fs")}
	if diff := cmp.Diff(want, unmounts); diff != "" {
		t.Errorf("unmounts (-want +got):\n%s", diff)
	}
	if _, err := os.Lstat(dead); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the socket with no listener: %v, want none", err)
	}
	if _, err := os.Lstat(live); err != nil {
		t.Errorf("the socket with a listener: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(file, "cc")); err != nil {
		t.Errorf("the file of the user: %v", err)
	}
	got := logs.String()
	for _, want := range []string{"dead container 5: ", "/5/data is still mounted", "/12/fs is still mounted", "dead container 6: overlay unmount ", "resource busy"} {
		if !strings.Contains(got, want) {
			t.Errorf("log %q, want %q", got, want)
		}
	}
	if n := strings.Count(got, "ERROR"); n != 3 {
		t.Errorf("%d errors in the log %q, want 3", n, got)
	}
}

// Only a start with -force and no -recover removes the folder of a container that
// ended, and not while another minimega uses the base folder.
func TestMainForceDeadContainer(t *testing.T) {
	setup := func(t *testing.T) (base, dir string) {
		base = sysTBase(t)
		dir = filepath.Join(base, "7")
		ctrTWrite(t, filepath.Join(dir, "fs_work", "work"), "")
		return base, dir
	}

	for _, tc := range []struct {
		args []string
		kept bool
	}{
		{[]string{"-force"}, false},
		{[]string{"-force", "-recover"}, true},
		{nil, true},
	} {
		t.Run(strings.Join(tc.args, ""), func(t *testing.T) {
			base, dir := setup(t)
			p := sysTRun(t, "", sysTDaemon(t, base, tc.args...)...)
			if _, err := os.Stat(dir); p.wait(t) != 0 || (err == nil) != tc.kept {
				t.Errorf("exit status %d and folder %v, want it kept: %v, stderr %q", p.wait(t), err, tc.kept, p.stderr.String())
			}
		})
	}

	// also when the first minimega, which had no other one beside it, ends
	t.Run("in use", func(t *testing.T) {
		base, dir := setup(t)
		start := func(args ...string) *sysTProc {
			p := sysTProcess(t, sysTDaemon(t, base, append(args, "-nostdin")...)...)
			p.start(t, p.cmd.Start)
			// minimega writes the file after it has the lock
			polltest.UntilWithin(t, "the PID file of minimega", sysTWait, func() bool {
				got, _ := os.ReadFile(filepath.Join(base, "minimega.pid"))
				return string(got) == strconv.Itoa(p.cmd.Process.Pid)
			})
			return p
		}

		first := start()
		second := start("-force")
		first.cmd.Process.Kill()
		first.wait(t)
		third := start("-force")

		for name, p := range map[string]*sysTProc{"second": second, "third": third} {
			p.cmd.Process.Kill()
			p.wait(t)
			if !strings.Contains(p.stderr.String(), "another minimega is using "+base) {
				t.Errorf("stderr of the %v minimega %q, want a warning", name, p.stderr.String())
			}
		}
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("the folder: %v", err)
		}
	})
}
