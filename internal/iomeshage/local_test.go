package iomeshage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/sandia-minimega/minimega/v2/internal/meshtest"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// Deleting "/" must empty the served base directory but keep it.
func TestDeleteBaseKeepsDirectory(t *testing.T) {
	base := t.TempDir()
	iom, err := New(base, nil, "", false)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(base, "a.txt"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := iom.Delete("/"); err != nil {
		t.Fatal(err)
	}

	fi, err := os.Stat(base)
	if err != nil || !fi.IsDir() {
		t.Fatalf("base directory was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("contents not removed: %v", err)
	}
}

// Bug: an empty name, such as the value of an empty variable, deleted all the
// files.
func TestDeleteEmptyName(t *testing.T) {
	iom := join(t, meshtest.New(), "a")
	path := filepath.Join(iom.base, "f")
	mustWrite(t, path, []byte("1"))

	if err := iom.Delete(""); err == nil || err.Error() != "empty file name" {
		t.Errorf(`Delete("") = %v, want the error "empty file name"`, err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the file after Delete: %v", err)
	}
}

// List and Delete reach only the files below the base directory.
func TestListAndDelete(t *testing.T) {
	setup := func(t *testing.T) *IOMeshage {
		iom := join(t, meshtest.New(), "a")
		mustWrite(t, filepath.Join(iom.base, "..", "x"), []byte("outside"))
		mustWrite(t, filepath.Join(iom.base, "f1"), []byte("1"))
		mustWrite(t, filepath.Join(iom.base, "f2"), nil)
		mustWrite(t, filepath.Join(iom.base, "d", "g"), []byte("123"))
		mustWrite(t, filepath.Join(iom.base, "d", "sub", "h"), []byte("12"))
		mustWrite(t, filepath.Join(iom.base, "e", "g"), []byte("4"))
		mustWrite(t, filepath.Join(iom.base, "e", "k"), []byte("56"))

		return iom
	}
	const mode = "-rw-r--r-- "

	tests := []struct {
		path      string
		list      []string // name and size, or a name with a slash for a directory
		recursive []string
		deleted   []string
		wantErr   bool
	}{
		{"/", []string{"d/", "e/", "f1 1", "f2 0"}, []string{"d/g 3", "d/sub/h 2", "e/g 1", "e/k 2", "f1 1", "f2 0"},
			[]string{"base/f1", "base/f2", "base/d/g", "base/d/sub/h", "base/e/g", "base/e/k"}, false},
		{"d", []string{"d/g 3", "d/sub/"}, []string{"d/g 3", "d/sub/h 2"},
			[]string{"base/d/g", "base/d/sub/h"}, false},
		{"f*", []string{"f1 1", "f2 0"}, []string{"f1 1", "f2 0"},
			[]string{"base/f1", "base/f2"}, false},
		// the folders d and e
		{"?", []string{"d/g 3", "d/sub/", "e/g 1", "e/k 2"}, []string{"d/g 3", "d/sub/h 2", "e/g 1", "e/k 2"},
			[]string{"base/d/g", "base/d/sub/h", "base/e/g", "base/e/k"}, false},
		{"*/g", []string{"d/g 3", "e/g 1"}, []string{"d/g 3", "e/g 1"},
			[]string{"base/d/g", "base/e/g"}, false},
		{"f1", []string{"f1 1"}, []string{"f1 1"}, []string{"base/f1"}, false},
		{"none", nil, nil, nil, false},
		{"../x", nil, nil, nil, false},
		{"/../x", nil, nil, nil, false},
		{"[", nil, nil, nil, true},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			iom := setup(t)

			for _, recurse := range []bool{false, true} {
				want := tt.list
				if recurse {
					want = tt.recursive
				}

				files, err := iom.List(tt.path, recurse)
				if (err != nil) != tt.wantErr {
					t.Errorf("List: error %v, want an error: %v", err, tt.wantErr)
				}

				var got []string
				for _, f := range files {
					if f.IsDir() {
						got = append(got, iom.Rel(f)+"/")
					} else {
						got = append(got, fmt.Sprint(iom.Rel(f), " ", f.Size))
					}
				}
				if diff := cmp.Diff(want, got); diff != "" {
					t.Errorf("List, recurse %v (-want +got):\n%v", recurse, diff)
				}
			}

			want := map[string]string{
				"x":            mode + "outside",
				"base/f1":      mode + "1",
				"base/f2":      mode,
				"base/d/g":     mode + "123",
				"base/d/sub/h": mode + "12",
				"base/e/g":     mode + "4",
				"base/e/k":     mode + "56",
			}
			for _, name := range tt.deleted {
				delete(want, name)
			}
			if len(want) == 1 {
				want["base"] = "directory"
			}

			if err := iom.Delete(tt.path); (err != nil) != tt.wantErr {
				t.Errorf("Delete: error %v, want an error: %v", err, tt.wantErr)
			}
			if diff := cmp.Diff(want, tree(t, filepath.Dir(iom.base))); diff != "" {
				t.Errorf("files after Delete (-want +got):\n%v", diff)
			}
		})
	}
}

// List follows only a symlink that the path names, and not back to a parent.
// Delete removes the symlink and keeps its target.
func TestListAndDeleteLinks(t *testing.T) {
	setup := func(t *testing.T) *IOMeshage {
		iom := join(t, meshtest.New(), "a")
		top := filepath.Dir(iom.base)
		mustWrite(t, filepath.Join(top, "out", "f"), []byte("1"))
		mustWrite(t, filepath.Join(top, "out", "s", "g"), []byte("22"))
		if err := os.Mkdir(filepath.Join(iom.base, "d"), 0755); err != nil {
			t.Fatal(err)
		}
		for link, target := range map[string]string{
			"link":   filepath.Join(top, "out"),
			"d/up":   iom.base,
			"d/none": filepath.Join(top, "missing"),
		} {
			if err := os.Symlink(target, filepath.Join(iom.base, link)); err != nil {
				t.Fatal(err)
			}
		}

		return iom
	}

	tests := []struct {
		path      string
		list      []string
		recursive []string
		deleted   []string
		wantErr   bool // of List
	}{
		{"link", []string{"link/f", "link/s"}, []string{"link/f", "link/s/g"}, []string{"link"}, false},
		{"l*", []string{"link/f", "link/s"}, []string{"link/f", "link/s/g"}, []string{"link"}, false},
		{"d/up", []string{"d/up/d", "d/up/link"}, []string{"d/up"}, []string{"d/up"}, false},
		{"d/none", nil, nil, []string{"d/none"}, true},
		{"d", []string{"d/none", "d/up"}, []string{"d/none", "d/up"}, []string{"d/none", "d/up"}, false},
		{"/", []string{"d", "link"}, []string{"d/none", "d/up", "link"}, []string{"d/none", "d/up", "link"}, false},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			iom := setup(t)

			for recurse, want := range map[bool][]string{false: tt.list, true: tt.recursive} {
				files, err := iom.List(tt.path, recurse)
				if (err != nil) != tt.wantErr {
					t.Errorf("List: error %v, want an error: %v", err, tt.wantErr)
				}

				var got []string
				for _, f := range files {
					got = append(got, iom.Rel(f))
				}
				if diff := cmp.Diff(want, got); diff != "" {
					t.Errorf("List, recurse %v (-want +got):\n%v", recurse, diff)
				}
			}

			if err := iom.Delete(tt.path); err != nil {
				t.Errorf("Delete: %v", err)
			}
			for _, link := range []string{"link", "d/up", "d/none"} {
				_, err := os.Lstat(filepath.Join(iom.base, link))
				if got, want := os.IsNotExist(err), slices.Contains(tt.deleted, link); got != want {
					t.Errorf("Delete removed %v: %v, want %v", link, got, want)
				}
			}
			want := map[string]string{"f": "-rw-r--r-- 1", "s/g": "-rw-r--r-- 22"}
			if diff := cmp.Diff(want, tree(t, filepath.Join(iom.base, "..", "out"))); diff != "" {
				t.Errorf("files outside after Delete (-want +got):\n%v", diff)
			}
		})
	}

	t.Run("no target", func(t *testing.T) {
		iom := setup(t)
		if !iom.leadsBack(filepath.Join(iom.base, "d", "none")) {
			t.Error("leadsBack: got false for a link with no target")
		}
	})

	// List follows the base directory, also when it is a link to its parent
	for target, want := range map[string][]string{"files": {"d/f"}, ".": {"base", "files/d/f"}} {
		t.Run("base directory to "+target, func(t *testing.T) {
			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, "files", "d", "f"), nil)
			if err := os.Symlink(target, filepath.Join(dir, "base")); err != nil {
				t.Fatal(err)
			}
			iom, err := New(filepath.Join(dir, "base"), nil, "", false)
			if err != nil {
				t.Fatal(err)
			}

			files, err := iom.List("/", true)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, f := range files {
				got = append(got, iom.Rel(f))
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("List (-want +got):\n%v", diff)
			}
		})
	}
}

// Bug: one link with no target ended the list of each glob that it matched.
func TestListLinkWithoutTarget(t *testing.T) {
	net := meshtest.New()
	a, b := join(t, net, "a"), join(t, net, "b")
	mustWrite(t, filepath.Join(b.base, "a1"), []byte("1"))
	mustWrite(t, filepath.Join(b.base, "a3"), []byte("3"))
	for name, target := range map[string]string{
		"a*":   "missing",
		"a2":   "missing",
		"a4":   "a4",
		"a5":   "a1/x",
		"gone": "missing",
		"long": strings.Repeat("x", 300),
	} {
		if err := os.Symlink(target, filepath.Join(b.base, name)); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		path    string
		want    []string
		wantErr error
	}{
		{"a*", []string{"a1", "a3"}, nil},
		{"g*", nil, nil},
		{"a2", nil, os.ErrNotExist},
		{"/a2", nil, os.ErrNotExist},
		{"a4", nil, syscall.ELOOP},
		{"a5", nil, syscall.ENOTDIR},
		// any other error still ends the list
		{"l*", nil, syscall.ENAMETOOLONG},
	}

	for _, tt := range tests {
		for _, recurse := range []bool{false, true} {
			files, err := b.List(tt.path, recurse)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("%v, recurse %v: got error %v, want %v", tt.path, recurse, err, tt.wantErr)
			}

			var got []string
			for _, f := range files {
				got = append(got, b.Rel(f))
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("%v, recurse %v (-want +got):\n%v", tt.path, recurse, diff)
			}
		}
	}

	if err := getAndWait(t, a, "a*"); err != nil {
		t.Errorf("Get from another node: %v", err)
	}
	if diff := cmp.Diff(map[string]string{"a1": "-rw-r--r-- 1", "a3": "-rw-r--r-- 3"}, tree(t, a.base)); diff != "" {
		t.Errorf("files after Get (-want +got):\n%v", diff)
	}
}

// A relative path has no name in the base directory.
func TestRelOutsideBase(t *testing.T) {
	logs := logRing(t, log.ERROR)
	iom := join(t, meshtest.New(), "a")

	if got := iom.Rel(FileInfo{Path: "relative"}); got != "" {
		t.Errorf("got %q, want no name", got)
	}
	if got := logs(); !strings.Contains(got, "file info from outside iomBase: relative") {
		t.Errorf("log: %q", got)
	}
}

// A local file that cannot be read gives an error, which is the last part when the
// stream is open.
func TestStreamReadError(t *testing.T) {
	logs := logRing(t, log.ERROR)
	dir := t.TempDir()

	if _, err := stream(filepath.Join(dir, "missing")); !os.IsNotExist(err) {
		t.Errorf("missing file: got %v", err)
	}

	// a directory opens, but it cannot be read
	c, err := stream(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := readStream(c); got != "[read "+dir+": is a directory]" {
		t.Errorf("streamed %q from a directory, want only the error", got)
	}
	if got := logs(); !strings.Contains(got, "streaming "+dir+" failed") {
		t.Errorf("log: %q", got)
	}
}

// errReaderAt gives an error after it has read some data.
type errReaderAt struct{}

func (errReaderAt) ReadAt(p []byte, off int64) (int, error) { return 1, errors.New("read error") }

// A part that is not whole, or that has no data, is an error.
func TestReadPartAtError(t *testing.T) {
	if data, err := readPartAt(errReaderAt{}, 0); err == nil || len(data) != 0 {
		t.Errorf("read error: got %v bytes, %v", len(data), err)
	}
	if data, err := readPartAt(strings.NewReader(""), 0); err == nil || len(data) != 0 {
		t.Errorf("no data: got %v bytes, %v", len(data), err)
	}
}

// FuzzCleanPath checks that no path leaves the base directory.
func FuzzCleanPath(f *testing.F) {
	for _, path := range []string{"", ".", "..", "/../..", "a/../../b", "a//b/", "../base-2/x", "a\x00b", "é/.."} {
		f.Add(path)
	}

	iom := &IOMeshage{base: "/srv/base"}

	f.Fuzz(func(t *testing.T, path string) {
		got := iom.cleanPath(path)

		if got != iom.base && !strings.HasPrefix(got, iom.base+"/") {
			t.Errorf("cleanPath(%q) = %q, outside the base", path, got)
		}
		if again := iom.cleanPath(strings.TrimPrefix(got, iom.base)); again != got {
			t.Errorf("cleanPath(%q) = %q, and then %q", path, got, again)
		}
	})
}

// A transfer that ended during the walk made List fail. The node then told its peers
// that it has no files.
func TestListDuringTransfers(t *testing.T) {
	base := t.TempDir()
	iom := newTestIOM(t, base)
	mustWrite(t, filepath.Join(base, "f"), []byte("mine"))

	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			tr, err := iom.newTransfer(&Message{Filename: "g", Part: 1, Size: 5})
			if err != nil {
				t.Error(err)
				return
			}
			if err := tr.removeDir(); err != nil {
				t.Error(err)
				return
			}
		}
	}()

	for start := time.Now(); time.Since(start) < 500*time.Millisecond && !t.Failed(); {
		files, err := iom.List("/", true)
		if err != nil || len(files) != 1 || iom.Rel(files[0]) != "f" {
			t.Errorf("List = %v, %v; want only f", files, err)
		}
	}
	close(stop)
	<-done
}
