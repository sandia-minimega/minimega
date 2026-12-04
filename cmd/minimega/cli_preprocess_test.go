// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// TestCLIPreprocessLeavesFileURLs checks that "file://" arguments, such as
// plumber file terminals, reach the command unchanged. Only the opaque form
// "file:name" refers to an iomeshage file.
func TestCLIPreprocessLeavesFileURLs(t *testing.T) {
	for _, v := range []string{
		"file:///tmp/minimega/files/out.txt",
		"file://relative/out.txt",
	} {
		got, err := cliPreprocess(v)
		if err != nil || got != v {
			t.Errorf("cliPreprocess(%q) = %q, %v; want it unchanged", v, got, err)
		}
	}
}

// TestCLIPreprocessDownloadsOnCacheMiss checks that an http URL no node on the
// mesh has is downloaded into the files directory.
func TestCLIPreprocessDownloadsOnCacheMiss(t *testing.T) {
	useEmptyMesh(t)

	old := *f_iomBase
	*f_iomBase = t.TempDir()
	t.Cleanup(func() { *f_iomBase = old })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("image"))
	}))
	defer srv.Close()

	got, err := cliPreprocess(srv.URL + "/img/disk.qcow2")
	if err != nil {
		t.Fatal(err)
	}

	want := filepath.Join(*f_iomBase, "img/disk.qcow2")
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if b, _ := os.ReadFile(want); string(b) != "image" {
		t.Errorf("downloaded %q, want %q", b, "image")
	}
}

// TestCLIPreprocessUsesCachedDownload checks that an http URL already in the
// files directory is not downloaded again.
func TestCLIPreprocessUsesCachedDownload(t *testing.T) {
	useEmptyMesh(t)

	old := *f_iomBase
	*f_iomBase = t.TempDir()
	t.Cleanup(func() { *f_iomBase = old })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected download of %v", r.URL)
		http.Error(w, "", http.StatusInternalServerError)
	}))
	defer srv.Close()

	want := filepath.Join(*f_iomBase, "disk.qcow2")
	if err := os.WriteFile(want, []byte("cached"), 0644); err != nil {
		t.Fatal(err)
	}

	got, err := cliPreprocess(srv.URL + "/disk.qcow2")
	if err != nil || got != want {
		t.Errorf("got %q, %v; want %q", got, err, want)
	}
}

// TestCLIPreprocessCachesURLPathUnderFilesDir checks that a URL path that
// already starts with the files directory maps to the same file for the cache
// lookup and the download, rather than nesting the directory twice.
func TestCLIPreprocessCachesURLPathUnderFilesDir(t *testing.T) {
	useEmptyMesh(t)

	old := *f_iomBase
	*f_iomBase = t.TempDir()
	t.Cleanup(func() { *f_iomBase = old })

	downloads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads++
		w.Write([]byte("image"))
	}))
	defer srv.Close()

	url := srv.URL + *f_iomBase + "/disk.qcow2"
	want := filepath.Join(*f_iomBase, "disk.qcow2")

	for i := 0; i < 2; i++ {
		got, err := cliPreprocess(url)
		if err != nil || got != want {
			t.Fatalf("call %d: got %q, %v; want %q", i, got, err, want)
		}
	}
	if downloads != 1 {
		t.Errorf("downloaded %d times, want 1", downloads)
	}
}

// TestCLIPreprocessDownloadStaysInFilesDir checks that ".." in the URL path
// cannot place the download outside the files directory.
func TestCLIPreprocessDownloadStaysInFilesDir(t *testing.T) {
	useEmptyMesh(t)

	old := *f_iomBase
	*f_iomBase = t.TempDir()
	t.Cleanup(func() { *f_iomBase = old })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("image"))
	}))
	defer srv.Close()

	got, err := cliPreprocess(srv.URL + "/a/../../escape.bin")
	want := filepath.Join(*f_iomBase, "escape.bin")
	if err != nil || got != want {
		t.Errorf("got %q, %v; want %q", got, err, want)
	}
}

// TestCLIPreprocessSiblingPrefixStaysInFilesDir checks that a URL path that
// merely shares a string prefix with the files directory is not mapped to a
// sibling of it.
func TestCLIPreprocessSiblingPrefixStaysInFilesDir(t *testing.T) {
	useEmptyMesh(t)

	old := *f_iomBase
	*f_iomBase = filepath.Join(t.TempDir(), "files")
	t.Cleanup(func() { *f_iomBase = old })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("image"))
	}))
	defer srv.Close()

	got, err := cliPreprocess(srv.URL + *f_iomBase + "-evil/x.bin")
	if err != nil || !strings.HasPrefix(got, *f_iomBase+string(filepath.Separator)) {
		t.Errorf("got %q, %v; want a path under %q", got, err, *f_iomBase)
	}
}

// TestCLIPreprocessorKeepsCCSendGlobs checks that cc send file globs reach the
// command without the "file:" prefix, so that cc send expands them on the mesh
// before it gets the files.
func TestCLIPreprocessorKeepsCCSendGlobs(t *testing.T) {
	base := useFileMesh(t)
	writeTestFiles(t, base, "one.txt")
	t.Setenv("CC_SEND_DIR", "dir")

	c := minicli.MustCompile("cc send file:*.txt *.log file:$CC_SEND_DIR/[ab].txt file:one.txt")
	if err := cliPreprocessor(c); err != nil {
		t.Fatal(err)
	}

	want := []string{"*.txt", "*.log", "dir/[ab].txt", filepath.Join(base, "one.txt")}
	if got := c.ListArgs["file"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("files = %q, want %q", got, want)
	}
}
