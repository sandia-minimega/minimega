// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package iomeshage

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/meshage"
)

// newDeleteTestStore returns an IOMeshage whose base directory holds the
// files "a.img" and "ns/b.img".
func newDeleteTestStore(t *testing.T) *IOMeshage {
	t.Helper()

	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "ns"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"a.img", "ns/b.img"} {
		if err := os.WriteFile(filepath.Join(base, f), []byte("data"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	iom, err := New(base, &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	return iom
}

// storeContents lists the files and directories below the base directory.
func storeContents(t *testing.T, iom *IOMeshage) []string {
	t.Helper()

	if _, err := os.Stat(iom.base); err != nil {
		t.Fatalf("base directory: %v", err)
	}

	res := []string{}
	err := filepath.Walk(iom.base, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path != iom.base {
			rel, err := filepath.Rel(iom.base, path)
			if err != nil {
				return err
			}
			res = append(res, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	sort.Strings(res)
	return res
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestDeleteRefusesRoot checks that Delete never empties the file store when
// the path resolves to the base directory itself.
func TestDeleteRefusesRoot(t *testing.T) {
	for _, path := range []string{"", ".", "/", "x/..", "../..", "/ns/..", "./"} {
		t.Run(path, func(t *testing.T) {
			iom := newDeleteTestStore(t)

			if err := iom.Delete(path); !errors.Is(err, ErrDeleteRoot) {
				t.Errorf("Delete(%q): got %v, want ErrDeleteRoot", path, err)
			}

			want := []string{"a.img", "ns", "ns/b.img"}
			if got := storeContents(t, iom); !equalStrings(got, want) {
				t.Errorf("after Delete(%q): got %v, want %v", path, got, want)
			}
		})
	}
}

func TestDelete(t *testing.T) {
	cases := []struct {
		path string
		want []string
	}{
		{"a.img", []string{"ns", "ns/b.img"}},
		{"/a.img", []string{"ns", "ns/b.img"}},
		{"ns/b.img", []string{"a.img", "ns"}},
		{"ns", []string{"a.img"}},
		{"ns/", []string{"a.img"}},
		{"*.img", []string{"ns", "ns/b.img"}},
		{"*", []string{}},
		{"missing", []string{"a.img", "ns", "ns/b.img"}},
	}

	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			iom := newDeleteTestStore(t)

			if err := iom.Delete(c.path); err != nil {
				t.Fatalf("Delete(%q): %v", c.path, err)
			}

			if got := storeContents(t, iom); !equalStrings(got, c.want) {
				t.Errorf("after Delete(%q): got %v, want %v", c.path, got, c.want)
			}
		})
	}
}
