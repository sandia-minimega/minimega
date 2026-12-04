package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kr/pty"
)

// testShimEnv makes this test binary exit at once when launch starts it as
// the container shim.
const testShimEnv = "MINIMEGA_TEST_CONTAINER_SHIM"

func init() {
	if os.Getenv(testShimEnv) != "" && len(os.Args) > 3 && os.Args[3] == CONTAINER_MAGIC {
		os.Exit(1)
	}
}

// launch() runs on every relaunch of a quit/errored container and the fifos
// from the previous run are still on disk.
func TestMkfifosRelaunch(t *testing.T) {
	dir := t.TempDir()
	for run := 0; run < 2; run++ {
		if err := mkfifos(dir, 2); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
	}
	for _, n := range []string{"fifo0", "fifo1"} {
		fi, err := os.Stat(filepath.Join(dir, n))
		if err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
			t.Fatalf("%v: %v %v", n, fi, err)
		}
	}
}

// countFDs counts the open file descriptors of this process whose target
// matches.
func countFDs(t *testing.T, match func(string) bool) int {
	t.Helper()
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("needs /proc: %v", err)
	}
	n := 0
	for _, fd := range fds {
		l, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name()))
		if err == nil && match(l) {
			n++
		}
	}
	return n
}

func isPipe(l string) bool { return strings.HasPrefix(l, "pipe:") }

func isPtmx(l string) bool { return strings.HasSuffix(l, "/ptmx") }

// waitFDs waits for the count of matching file descriptors to drop to want,
// because goroutines close some of them after the process exits.
func waitFDs(t *testing.T, match func(string) bool, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		n := countFDs(t, match)
		if n <= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d file descriptors leaked", n-want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// testLaunchVM returns a container VM that launch can use without cgroups.
func testLaunchVM(t *testing.T) *ContainerVM {
	t.Helper()
	once, success := containerInitOnce, containerInitSuccess
	containerInitOnce, containerInitSuccess = true, true
	t.Cleanup(func() { containerInitOnce, containerInitSuccess = once, success })

	vm := &ContainerVM{BaseVM: &BaseVM{ID: 64999, State: VM_QUIT, instancePath: t.TempDir()}}
	vm.Tags = map[string]string{}
	return vm
}

func TestContainerLaunchErrorClosesPipes(t *testing.T) {
	cases := map[string]func(t *testing.T, vm *ContainerVM){
		"fifo": func(t *testing.T, vm *ContainerVM) {
			vm.Fifos = 1
			if err := os.MkdirAll(filepath.Join(vm.instancePath, "fifo0", "x"), 0700); err != nil {
				t.Fatal(err)
			}
		},
		"volume": func(t *testing.T, vm *ContainerVM) {
			f := filepath.Join(t.TempDir(), "file")
			if err := os.WriteFile(f, nil, 0600); err != nil {
				t.Fatal(err)
			}
			vm.VolumePaths = map[string]string{"/mnt": filepath.Join(f, "sub")}
		},
		"start": func(t *testing.T, vm *ContainerVM) {
			if os.Geteuid() == 0 {
				t.Skip("the container shim starts as root")
			}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			vm := testLaunchVM(t)
			setup(t, vm)

			before := countFDs(t, isPipe)
			if err := vm.launch(); err == nil {
				t.Fatal("launch did not fail")
			}
			if n := countFDs(t, isPipe); n != before {
				t.Fatalf("launch leaked %d pipe ends", n-before)
			}
		})
	}
}

func TestContainerLaunchClosesPipesAfterStart(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to start the container shim")
	}
	t.Setenv(testShimEnv, "1")
	cgroup := *f_cgroup
	*f_cgroup = t.TempDir() // no freezer, so launch fails after the shim starts
	t.Cleanup(func() { *f_cgroup = cgroup })

	vm := testLaunchVM(t)
	before, beforePtmx := countFDs(t, isPipe), countFDs(t, isPtmx)
	err := vm.launch()
	if vm.Pid == 0 {
		t.Skipf("the container shim did not start: %v", err)
	}
	if err == nil {
		t.Fatal("launch did not fail")
	}
	waitFDs(t, isPipe, before)
	waitFDs(t, isPtmx, beforePtmx)
}

func TestContainerConsoleClosesPty(t *testing.T) {
	before := countFDs(t, isPtmx)
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skipf("pty: %v", err)
	}

	vm := &ContainerVM{BaseVM: &BaseVM{instancePath: t.TempDir()}}
	drained := vm.console(ptmx)
	t.Cleanup(func() { vm.closeConsole(ptmx, drained) })

	// a container can close its side of the console and keep running, so
	// the master must stay open until the container is gone
	tty.Close()
	time.Sleep(100 * time.Millisecond)
	if n := countFDs(t, isPtmx); n != before+1 {
		t.Fatalf("the pty master closed with the slave: %d open, want %d", n, before+1)
	}

	vm.closeConsole(ptmx, drained)
	waitFDs(t, isPtmx, before)
	if vm.ptyUnixListener == nil || vm.ptyTCPListener == nil {
		t.Fatal("console did not start its listeners")
	}
	if _, err := vm.ptyTCPListener.Accept(); err == nil {
		t.Fatal("the console listener is still open")
	}
}

// blockWriter blocks its first write until release is closed.
type blockWriter struct {
	once             sync.Once
	entered, release chan struct{}
}

func (w *blockWriter) Write(p []byte) (int, error) {
	w.once.Do(func() {
		close(w.entered)
		<-w.release
	})
	return len(p), nil
}

func TestContainerConsoleDrainsBeforeClose(t *testing.T) {
	before := countFDs(t, isPtmx)
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skipf("pty: %v", err)
	}
	defer tty.Close()

	vm := &ContainerVM{BaseVM: &BaseVM{instancePath: t.TempDir()}}
	drained := vm.console(ptmx)
	w := &blockWriter{entered: make(chan struct{}), release: make(chan struct{})}
	vm.consoleMultiWriter.AddWriter(w)

	tty.WriteString("first\n")
	select {
	case <-w.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the console did not copy the output")
	}

	// the container writes its last output and exits while the copy is busy
	tty.WriteString("last\n")
	tty.Close()
	vm.closeConsole(ptmx, drained)
	close(w.release)

	deadline := time.Now().Add(time.Second)
	for !strings.Contains(string(vm.scrollBack.Get()), "last") {
		if time.Now().After(deadline) {
			t.Fatalf("the console lost the last output: %q", vm.scrollBack.Get())
		}
		time.Sleep(10 * time.Millisecond)
	}
	waitFDs(t, isPtmx, before)
}
