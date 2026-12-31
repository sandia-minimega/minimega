// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// swap exchanges two names in one step, as the owner of a folder can do at any time.
func swap(a, b string) error {
	return unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
}

// victim makes a file that no replaceFile of the test can give another owner or mode. It
// returns the path and a check.
func victim(t *testing.T, path string) (check func()) {
	t.Helper()

	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte("victim"), 0o600)); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	return func() {
		t.Helper()
		after, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		was, is := before.Sys().(*syscall.Stat_t), after.Sys().(*syscall.Stat_t)
		if !os.SameFile(before, after) || is.Mode != was.Mode || is.Uid != was.Uid {
			t.Fatalf("the file has the mode %o and the owner %d, want %o and %d, or it is a new file", is.Mode, is.Uid, was.Mode, was.Uid)
		}
	}
}

// own gives a file to another user, if the test runs as root.
func own(path string) error {
	if os.Getuid() != 0 {
		return nil
	}
	return os.Lchown(path, 1234, 1234)
}

// Bug: between the stat and the replace of the destination, a user who owns
// the directory could swap in a symlink, and so become the owner of its target.
func TestReplaceFileSwappedLink(t *testing.T) {
	replaced := 0
	for range 1000 {
		dir := t.TempDir()
		root, out, link := filepath.Join(dir, "root"), filepath.Join(dir, "out"), filepath.Join(dir, "link")
		check := victim(t, root)
		if err := errors.Join(
			os.WriteFile(out, nil, 0o600), own(out), os.Chmod(out, 0o666),
			os.Symlink(root, link), own(link),
		); err != nil {
			t.Fatal(err)
		}

		var stop atomic.Bool
		started, ended := make(chan error), make(chan bool)
		go func() {
			defer close(ended)
			started <- swap(out, link)
			for !stop.Load() {
				swap(out, link)
			}
		}()
		if err := <-started; err != nil {
			t.Fatal(err)
		}
		err := replaceFile(out, func(f *os.File) error {
			_, err := f.WriteString("image")
			return err
		})
		stop.Store(true)
		<-ended
		check()
		if err == nil {
			replaced++
		} else if !errors.Is(err, syscall.ELOOP) && !strings.Contains(err.Error(), "path escapes from parent") {
			t.Fatal(err) // these two are the errors for a link that comes after the first look
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	if replaced == 0 {
		t.Error("no destination has the image")
	}
}

// The owner of the folder changes a name when passwordify writes the image. The file that
// passwordify opened or looked at gets the image, and not the one that has its name now.
func TestReplaceFileSwappedNames(t *testing.T) {
	for _, tt := range []struct {
		name  string
		links int    // the hard links of the destination
		swap  string // the name that gets the place of "folder" or "folder/out"
		image string // the file that has the image at the end
	}{
		{"link", 1, "folder/link", "folder/out"},
		{"link and two hard links", 2, "folder/link", "folder/link"},
		{"folder", 1, "other", "other/out"},
		{"folder and two hard links", 2, "other", "other/out"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			check := victim(t, "root/out")
			old := "folder"
			if filepath.Dir(tt.swap) == "folder" {
				old = "folder/out"
			}
			if err := errors.Join(
				os.Mkdir("folder", 0o755),
				os.WriteFile("folder/out", []byte("old"), 0o600),
				os.Chmod("folder/out", 0o666),
				os.Symlink("../root/out", "folder/link"),
				os.Symlink("root", "other"),
			); err != nil {
				t.Fatal(err)
			}
			if tt.links == 2 {
				if err := os.Link("folder/out", "second"); err != nil {
					t.Fatal(err)
				}
			}

			err := replaceFile("folder/out", func(f *os.File) error {
				_, err := f.WriteString("image")
				return errors.Join(err, swap(old, tt.swap))
			})
			if err != nil {
				t.Fatal(err)
			}

			check()
			if got, err := os.ReadFile("root/out"); err != nil || string(got) != "victim" {
				t.Errorf("the file outside = %q, %v, want no change", got, err)
			}
			if info, err := os.Lstat(tt.image); err != nil || info.Mode() != 0o666 {
				t.Errorf("the image: %v, %v, want a file with the mode 0666", info, err)
			}
			if got, err := os.ReadFile(tt.image); err != nil || string(got) != "image" {
				t.Errorf("the image = %q, %v", got, err)
			}
		})
	}
}

// A cycle of links is an error.
func TestReplaceFileLinkCycle(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := errors.Join(os.Symlink("a", "b"), os.Symlink("b", "a")); err != nil {
		t.Fatal(err)
	}

	polltest.Within(t, "replaceFile", func() {
		if err := replaceFile("a", func(*os.File) error { return nil }); !errors.Is(err, syscall.ELOOP) {
			t.Errorf("replaceFile = %v, want %v", err, syscall.ELOOP)
		}
	})
}

// Bug: after an error, a destination that is a link lost its old image, and a link to
// nothing led to an empty file.
func TestReplaceFileLink(t *testing.T) {
	failed := errors.New("failed")
	for _, tt := range []struct {
		name string
		old  string // the text of the target of the link, or "" for no file
		err  error  // of write
		want string // the text at the end, or "" for no file
	}{
		{"longer", "old", nil, "image"},
		{"shorter", "the old image", nil, "image"},
		{"error", "old", failed, "old"},
		{"to nothing", "", nil, "image"},
		{"to nothing, error", "", failed, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			if err := os.Symlink("target", "link"); err != nil {
				t.Fatal(err)
			}
			if tt.old != "" {
				if err := os.WriteFile("target", []byte(tt.old), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			err := replaceFile("link", func(f *os.File) error {
				_, err := f.WriteString("image")
				return errors.Join(err, tt.err)
			})
			if !errors.Is(err, tt.err) {
				t.Errorf("replaceFile = %v, want %v", err, tt.err)
			}

			got, err := os.ReadFile("target")
			if string(got) != tt.want || (err != nil) != (tt.want == "") {
				t.Errorf("the target = %q, %v, want %q", got, err, tt.want)
			}
			if info, err := os.Lstat("link"); err != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Errorf("the link: %v, %v, want no change", info, err)
			}
		})
	}
}

// "passwordify image /dev/stdout >> file" keeps the old data of the file.
func TestReplaceFileAppendsToStdout(t *testing.T) {
	failed := errors.New("failed")
	for want, writeErr := range map[string]error{"head image tail": nil, "head  tail": failed} {
		t.Run(want, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "file")
			if err := os.WriteFile(path, []byte("head "), 0o600); err != nil {
				t.Fatal(err)
			}
			f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			stdout := os.Stdout
			os.Stdout = f
			defer func() { os.Stdout = stdout }()

			err = replaceFile(fmt.Sprintf("/proc/self/fd/%d", f.Fd()), func(f *os.File) error {
				_, err := f.WriteString("image")
				return errors.Join(err, writeErr)
			})
			if !errors.Is(err, writeErr) {
				t.Errorf("replaceFile = %v, want %v", err, writeErr)
			}
			if _, err := f.WriteString(" tail"); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != want {
				t.Errorf("the file = %q, %v, want %q", got, err, want)
			}
		})
	}
}
