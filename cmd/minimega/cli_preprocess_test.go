// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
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
