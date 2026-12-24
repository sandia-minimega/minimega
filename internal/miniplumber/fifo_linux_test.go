// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package miniplumber

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// setProtectedFIFOs replaces the fs.protected_fifos setting. For "", the file of
// the setting does not exist.
func setProtectedFIFOs(t *testing.T, setting string) {
	t.Helper()

	old := protectedFIFOs
	t.Cleanup(func() { protectedFIFOs = old })

	protectedFIFOs = filepath.Join(t.TempDir(), "protected_fifos")
	if setting == "" {
		return
	}
	if err := os.WriteFile(protectedFIFOs, []byte(setting+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

// writeFIFO opens path with openFIFO and writes "data" to it.
func writeFIFO(path string) error {
	f, err := openFIFO(path, make(chan struct{}))
	if err != nil {
		return err
	}
	defer f.Close()

	_, err = f.WriteString("data")

	return err
}

// Bug: a regular file that took the place of a FIFO got the data of the pipeline.
func TestOpenFIFORegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}

	err := writeFIFO(path)
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || pathErr.Err != syscall.EACCES || pathErr.Path != path {
		t.Errorf("openFIFO returned %v, want a path error with %v", err, syscall.EACCES)
	}
	if got, err := os.ReadFile(path); err != nil || len(got) != 0 {
		t.Errorf("the file has %q, error %v, want no data", got, err)
	}
}

// Bug: openFIFO opened a FIFO that the kernel refuses to an open with O_CREATE.
func TestRefuseFIFO(t *testing.T) {
	const (
		root  = 0
		alice = 1000
		bob   = 1001

		sticky = os.ModeDir | os.ModeSticky
	)

	for _, tt := range []struct {
		name                  string
		dirMode               os.FileMode
		dirUID, fifoUID, euid uint32
		want                  [3]bool // for each setting
	}{
		{"FIFO of another user", sticky | 0777, root, alice, root, [3]bool{false, true, true}},
		{"FIFO of root, for a user", sticky | 0777, bob, root, alice, [3]bool{false, true, true}},
		{"own FIFO", sticky | 0777, root, alice, alice, [3]bool{}},
		{"FIFO of the folder owner", sticky | 0777, alice, alice, root, [3]bool{}},
		{"folder is not sticky", os.ModeDir | 0777, root, alice, root, [3]bool{}},
		{"writable for others, not for the group", sticky | 0757, root, alice, root, [3]bool{false, true, true}},
		{"writable for the group", sticky | 0775, root, alice, root, [3]bool{false, false, true}},
		{"writable for the owner", sticky | 0755, root, alice, root, [3]bool{}},
	} {
		for setting, want := range tt.want {
			if got := refuseFIFO(tt.dirMode, tt.dirUID, tt.fifoUID, tt.euid, setting); got != want {
				t.Errorf("%v, setting %v: refused is %v, want %v", tt.name, setting, got, want)
			}
		}
	}
}

// Bug: root wrote the data of a pipeline to the FIFO of another user in /tmp,
// also when fs.protected_fifos was on.
func TestOpenFIFOOfAnotherUser(t *testing.T) {
	testenv.RequirePrivileged(t)

	for _, tt := range []struct {
		name    string
		setting string
		link    bool // open the FIFO through a link in a folder that is not sticky
		want    error
	}{
		{"on", "1", false, syscall.EACCES},
		{"on, through a link", "1", true, syscall.EACCES},
		{"off", "0", false, nil},
		{"no setting", "", false, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setProtectedFIFOs(t, tt.setting)

			dir := t.TempDir()
			if err := os.Chmod(dir, os.ModeSticky|0777); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "fifo")
			if err := syscall.Mkfifo(path, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chown(path, 65534, 65534); err != nil {
				t.Fatal(err)
			}

			fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.Close(fd)

			if tt.link {
				link := filepath.Join(t.TempDir(), "link")
				if err := os.Symlink(path, link); err != nil {
					t.Fatal(err)
				}
				path = link
			}

			want := "data"
			if tt.want != nil {
				want = ""
			}
			if err := writeFIFO(path); !errors.Is(err, tt.want) {
				t.Errorf("openFIFO returned %v, want %v", err, tt.want)
			}
			buf := make([]byte, 16)
			if n, err := syscall.Read(fd, buf); err != nil || string(buf[:n]) != want {
				t.Errorf("the reader got %q, error %v, want %q", buf[:max(n, 0)], err, want)
			}
		})
	}
}

// TestOpenPipeWithoutName checks that a pipe that is in no folder, such as the
// stdout of a container, opens when fs.protected_fifos is on.
func TestOpenPipeWithoutName(t *testing.T) {
	setProtectedFIFOs(t, "2")

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	if err := writeFIFO(fmt.Sprintf("/proc/self/fd/%d", w.Fd())); err != nil {
		t.Fatalf("openFIFO returned error: %v", err)
	}
	buf := make([]byte, 16)
	if n, err := r.Read(buf); err != nil || string(buf[:n]) != "data" {
		t.Errorf("the reader got %q, error %v, want %q", buf[:n], err, "data")
	}
}

// TestProtectedFIFOGoesAway checks that a FIFO whose folder is no longer known
// is refused.
func TestProtectedFIFOGoesAway(t *testing.T) {
	setProtectedFIFOs(t, "1")

	path := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	if err := checkProtectedFIFO(fi, path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("checkProtectedFIFO returned %v, want %v", err, os.ErrNotExist)
	}
}

// Bug: the owner of a FIFO got the data by putting a link to another folder in
// its place after the open.
func TestReplacedFIFOOfAnotherUser(t *testing.T) {
	testenv.RequirePrivileged(t)
	setProtectedFIFOs(t, "1")

	dir := t.TempDir()
	if err := os.Chmod(dir, os.ModeSticky|0777); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(path, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(target, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}

	if err := checkProtectedFIFO(fi, path); !errors.Is(err, syscall.EACCES) {
		t.Errorf("checkProtectedFIFO returned %v, want %v", err, syscall.EACCES)
	}
}
