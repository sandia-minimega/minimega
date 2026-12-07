// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package iomeshage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/meshage"
)

// TestNotFoundWrapsErrNotFound checks that callers can match a file no node
// has with errors.Is, whatever the error text says.
func TestNotFoundWrapsErrNotFound(t *testing.T) {
	iom, err := New(t.TempDir(), &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := iom.Stream("missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Stream: got %v, want ErrNotFound", err)
	}
	if _, err := iom.whoHas("missing", 0); !errors.Is(err, ErrNotFound) {
		t.Errorf("whoHas: got %v, want ErrNotFound", err)
	}
}

// failTransfer runs a transfer of a 0 part file that cannot be created, since
// its parent directory is a regular file.
func failTransfer(t *testing.T, iom *IOMeshage, name string) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(iom.base, "blocker"), nil, 0644); err != nil {
		t.Fatal(err)
	}

	dir, err := os.MkdirTemp(iom.base, transferPrefix)
	if err != nil {
		t.Fatal(err)
	}

	iom.startTransfer(&Transfer{Dir: dir, Filename: name, Inflight: -1})
	iom.getParts(&Message{Filename: name, Perm: 0644})
}

// A failed transfer must leave an error for the waiter. It is returned once.
func TestTransferError(t *testing.T) {
	iom, err := New(t.TempDir(), &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	if err := iom.TransferError("blocker/x"); err != nil {
		t.Fatalf("no transfer ran, got %v", err)
	}

	failTransfer(t, iom, "blocker/x")

	if len(iom.Status()) != 0 {
		t.Fatal("transfer is still in flight")
	}
	if err := iom.TransferError("other"); err != nil {
		t.Errorf("unrelated file got %v", err)
	}
	if err := iom.TransferError("blocker"); err == nil {
		t.Error("failed transfer returned no error")
	}
	if err := iom.TransferError("blocker"); err != nil {
		t.Errorf("error returned twice: %v", err)
	}
}

// A new transfer of a file clears the old failure, and the list of failures
// does not grow without limit.
func TestTransferErrorBounds(t *testing.T) {
	iom, err := New(t.TempDir(), &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i < maxFailed; i++ {
		iom.failed[fmt.Sprint("f", i)] = errors.New("x")
	}

	iom.startTransfer(&Transfer{Dir: t.TempDir(), Filename: "a"})
	iom.destroyTempTransfer("a", errors.New("y"))

	if len(iom.failed) > maxFailed {
		t.Errorf("%v failures kept, want at most %v", len(iom.failed), maxFailed)
	}
	if iom.failed["a"] == nil {
		t.Error("newest failure was dropped")
	}
}

func TestStartTransferClearsFailure(t *testing.T) {
	iom, err := New(t.TempDir(), &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	iom.failed["a"] = errors.New("old")
	iom.failed["b"] = errors.New("other")
	iom.startTransfer(&Transfer{Dir: t.TempDir(), Filename: "a"})

	if iom.TransferError("a") != nil {
		t.Error("old failure survived a new transfer")
	}
	if iom.TransferError("b") == nil {
		t.Error("failure of another file was cleared")
	}
}

// The parts of a transfer are joined into the file, with its permissions.
func TestAssembleParts(t *testing.T) {
	iom, err := New(t.TempDir(), &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	for _, name := range []string{"f", "sub"} {
		for i, data := range []string{"abc", "def"} {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%v.part_%v", name, i)), []byte(data), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}

	msg := &Message{Filename: "sub/f", Part: 2, Perm: 0640}
	if err := iom.assembleParts(msg, &Transfer{Dir: dir}); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(iom.base, "sub", "f")

	if got, _ := os.ReadFile(path); string(got) != "abcdef" {
		t.Errorf("assembled file = %q", got)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0640 {
		t.Errorf("assembled file mode: %v, %v", fi, err)
	}

	// a missing part fails, and so do an unwritable destination
	msg.Part = 3
	if err := iom.assembleParts(msg, &Transfer{Dir: dir}); err == nil {
		t.Error("missing part: no error")
	}
	if err := iom.assembleParts(msg, &Transfer{Dir: filepath.Join(dir, "gone")}); err == nil {
		t.Error("missing transfer directory: no error")
	}

	msg = &Message{Filename: "sub/f/x", Part: 2, Perm: 0640} // sub/f is a file
	if err := iom.assembleParts(msg, &Transfer{Dir: dir}); err == nil {
		t.Error("destination below a file: no error")
	}

	msg = &Message{Filename: "sub", Part: 2, Perm: 0640}
	os.Mkdir(filepath.Join(iom.base, "sub", "d"), 0755)
	if err := iom.assembleParts(msg, &Transfer{Dir: dir}); err == nil {
		t.Error("file over a non-empty directory: no error")
	}
}

// TransferError matches whole path elements, so a failure of a similar name
// does not leak into another file. A directory still matches the files in it.
func TestTransferErrorExactName(t *testing.T) {
	iom, err := New(t.TempDir(), &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	iom.failed["images/vm.qcow2.bak"] = errors.New("bak")
	iom.failed["images/vm.qcow2"] = errors.New("vm")

	for _, file := range []string{"vm.qcow2", "images/vm", "mages", "images/vm.qcow"} {
		if err := iom.TransferError(file); err != nil {
			t.Errorf("TransferError(%q) = %v, want nil", file, err)
		}
	}

	if err := iom.TransferError("images/./vm.qcow2"); err == nil || err.Error() != "vm" {
		t.Errorf("exact name: got %v", err)
	}
	if err := iom.TransferError("images"); err == nil || err.Error() != "bak" {
		t.Errorf("directory: got %v", err)
	}
}

// Get forgets an old failure of the file, also when it returns early.
func TestGetClearsFailure(t *testing.T) {
	iom, err := New(t.TempDir(), &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(iom.base, "f"), nil, 0644); err != nil {
		t.Fatal(err)
	}

	iom.failed["f"] = errors.New("old")
	iom.failed["g"] = errors.New("other")

	if err := iom.Get("f"); err != nil {
		t.Fatal(err)
	}
	if err := iom.TransferError("f"); err != nil {
		t.Errorf("old failure survived Get: %v", err)
	}
	if iom.TransferError("g") == nil {
		t.Error("failure of another file was cleared")
	}
}

// A failed copy must not leave a truncated file in place.
func TestAssemblePartsCopyError(t *testing.T) {
	iom, err := New(t.TempDir(), &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	// a directory named like a part opens, but cannot be read
	if err := os.Mkdir(filepath.Join(dir, "f.part_0"), 0755); err != nil {
		t.Fatal(err)
	}

	msg := &Message{Filename: "f", Part: 1, Perm: 0644}
	if err := iom.assembleParts(msg, &Transfer{Dir: dir}); err == nil {
		t.Error("read error: no error")
	}
	if _, err := os.Stat(filepath.Join(iom.base, "f")); err == nil {
		t.Error("truncated file was moved into place")
	}
}
