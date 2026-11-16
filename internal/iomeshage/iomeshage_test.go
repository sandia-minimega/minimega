// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package iomeshage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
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

// fail ends a transfer of name with err.
func fail(iom *IOMeshage, t *testing.T, name string, err error) {
	iom.startTransfer(&Transfer{Dir: t.TempDir(), Filename: name})
	iom.destroyTempTransfer(name, err)
}

// A failed transfer must leave an error for every waiter of the file or of a
// directory above it, not only the first.
func TestTransferError(t *testing.T) {
	iom, err := New(t.TempDir(), &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	w1, w2 := iom.AddWaiter("blocker"), iom.AddWaiter("blocker/x")
	other, similar := iom.AddWaiter("other"), iom.AddWaiter("block")
	defer w1.Release()
	defer w2.Release()
	defer other.Release()
	defer similar.Release()

	if err := w1.Err(); err != nil {
		t.Fatalf("no transfer ran, got %v", err)
	}

	failTransfer(t, iom, "blocker/x")

	if len(iom.Status()) != 0 {
		t.Fatal("transfer is still in flight")
	}
	if err := other.Err(); err != nil {
		t.Errorf("waiter of an unrelated file got %v", err)
	}
	if err := similar.Err(); err != nil {
		t.Errorf("waiter of a similar name got %v", err)
	}
	if w1.Err() == nil {
		t.Error("waiter of the directory got no error")
	}
	if w2.Err() == nil {
		t.Error("waiter of the file got no error")
	}
}

// The root directory matches every failure.
func TestTransferErrorRoot(t *testing.T) {
	iom, err := New(t.TempDir(), &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	var ws []*Waiter
	for _, file := range []string{".", "./", ""} {
		ws = append(ws, iom.AddWaiter(file))
	}

	fail(iom, t, "disk.img", errors.New("x"))

	for i, w := range ws {
		if w.Err() == nil {
			t.Errorf("waiter %v of the root got no error", i)
		}
	}
}

// A waiter keeps a failure until a new transfer of the same file starts,
// however long the other transfers of its directory take. A failure that a
// waiter loses would look like a success. A new transfer of the file clears
// the failure, and only of that file.
func TestWaiterKeepsFailureUntilNewTransfer(t *testing.T) {
	iom, err := New(t.TempDir(), &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	w := iom.AddWaiter("bundle")
	defer w.Release()

	fail(iom, t, "bundle/early", errors.New("early"))
	fail(iom, t, "bundle/late", errors.New("late"))
	for i := 0; i < 2000; i++ {
		fail(iom, t, fmt.Sprint("f", i), errors.New("x"))
	}

	// a Get of the file that fails before it starts a transfer
	if err := iom.Get("bundle/early"); err != nil {
		t.Fatal(err)
	}
	if err := w.Err(); err == nil || !strings.Contains(err.Error(), "early") {
		t.Fatalf("failure lost: %v", err)
	}

	iom.startTransfer(&Transfer{Dir: t.TempDir(), Filename: "bundle/early"})

	err = w.Err()
	if err == nil || strings.Contains(err.Error(), "early") || !strings.Contains(err.Error(), "late") {
		t.Fatalf("after a new transfer of bundle/early: %v, want only the late failure", err)
	}
}

// After Release, a waiter collects nothing and iomeshage forgets it.
func TestWaiterRelease(t *testing.T) {
	iom, err := New(t.TempDir(), &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	w := iom.AddWaiter("a")
	w.Release()
	w.Release() // a second call does nothing

	fail(iom, t, "a", errors.New("x"))

	if err := w.Err(); err != nil {
		t.Errorf("released waiter got %v", err)
	}
	if len(iom.waiters) != 0 {
		t.Errorf("%v waiters left", len(iom.waiters))
	}
}

// A failed transfer is logged, because file get does not wait for it. A
// transfer that worked is not.
func TestDestroyTempTransferLogsFailure(t *testing.T) {
	iom, err := New(t.TempDir(), &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	ring := log.NewRing(16)
	log.AddLogRing("TestDestroyTempTransferLogsFailure", ring, log.ERROR)
	defer log.DelLogger("TestDestroyTempTransferLogsFailure")

	iom.startTransfer(&Transfer{Dir: t.TempDir(), Filename: "good"})
	iom.destroyTempTransfer("good", nil)
	if d := ring.Dump(); len(d) != 0 {
		t.Errorf("transfer that worked logged errors: %q", d)
	}

	iom.startTransfer(&Transfer{Dir: t.TempDir(), Filename: "bad"})
	iom.destroyTempTransfer("bad", errors.New("touch failed"))

	logs := strings.Join(ring.Dump(), "\n")
	if !strings.Contains(logs, "transfer of bad failed: touch failed") {
		t.Errorf("failure not logged: %q", logs)
	}
	if strings.Contains(logs, "good") {
		t.Errorf("transfer that worked was logged: %q", logs)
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

// A waiter matches whole path elements, so a failure of a similar name does
// not leak into another file. A directory still matches the files in it.
func TestWaiterExactName(t *testing.T) {
	iom, err := New(t.TempDir(), &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	ws := map[string]*Waiter{}
	for _, file := range []string{"vm.qcow2", "images/vm", "mages", "images/vm.qcow", "images/./vm.qcow2", "images"} {
		ws[file] = iom.AddWaiter(file)
	}

	fail(iom, t, "images/vm.qcow2.bak", errors.New("bak"))
	fail(iom, t, "images/vm.qcow2", errors.New("vm"))

	for _, file := range []string{"vm.qcow2", "images/vm", "mages", "images/vm.qcow"} {
		if err := ws[file].Err(); err != nil {
			t.Errorf("waiter of %q got %v, want nil", file, err)
		}
	}
	if err := ws["images/./vm.qcow2"].Err(); err == nil || err.Error() != "vm" {
		t.Errorf("exact name: got %v", err)
	}
	if err := ws["images"].Err(); err == nil || err.Error() != "vm\nbak" { // sorted by file name
		t.Errorf("directory: got %v", err)
	}
}

// A waiter does not see a failure from before it was added, so an old failure
// cannot fail a later wait.
func TestWaiterIgnoresOldFailure(t *testing.T) {
	iom, err := New(t.TempDir(), &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	fail(iom, t, "f", errors.New("old"))

	w := iom.AddWaiter("f")
	defer w.Release()

	if err := w.Err(); err != nil {
		t.Errorf("old failure reached a new waiter: %v", err)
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

// A second transfer of a file that is already in flight must not replace the
// first one. Else the first transfer would remove the entry of the second.
func TestStartTransferKeepsFirst(t *testing.T) {
	iom, err := New(t.TempDir(), &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	first := &Transfer{Dir: t.TempDir(), Filename: "f", Inflight: -1}
	second := &Transfer{Dir: t.TempDir(), Filename: "f", Inflight: -1}

	if !iom.startTransfer(first) {
		t.Error("first transfer of a file was refused")
	}
	if iom.startTransfer(second) {
		t.Error("second transfer of a file in flight was accepted")
	}

	if got := iom.transfers["f"]; got != first {
		t.Errorf("transfers[f] = %p, want the first transfer %p", got, first)
	}
}

func TestInfoReturnsLocalListError(t *testing.T) {
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "one.txt"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(base, "two.txt")); err != nil {
		t.Fatal(err)
	}

	iom, err := New(base, &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	if files, err := iom.Info("*.txt"); err == nil {
		t.Fatalf("Info(*.txt) = %v, nil; want the error for the dangling symlink", files)
	}
}

// TestInfoKeepsMeshMatchesOnLocalError checks that a failed local listing
// does not drop the matches that a peer on the mesh returns.
func TestInfoKeepsMeshMatchesOnLocalError(t *testing.T) {
	base := t.TempDir()
	if err := os.Symlink("missing", filepath.Join(base, "two.txt")); err != nil {
		t.Fatal(err)
	}

	iom, err := New(base, &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	iom.broadcast = func(body interface{}) ([]string, error) {
		m := body.(*Message)
		iom.Messages <- &meshage.Message{Body: Message{
			Type:     TYPE_RESPONSE,
			From:     "peer",
			Filename: m.Filename,
			TID:      m.TID,
			ACK:      true,
			Glob:     []string{"peer.txt"},
		}}

		return []string{"peer"}, nil
	}

	files, err := iom.Info("*.txt")
	if err == nil {
		t.Error("Info(*.txt) error = nil, want the error for the dangling symlink")
	}
	if len(files) != 1 || files[0] != "peer.txt" {
		t.Errorf("Info(*.txt) files = %v, want [peer.txt]", files)
	}
}
