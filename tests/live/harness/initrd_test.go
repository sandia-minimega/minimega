// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package harness

import (
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// TestInitrdWithFile checks that the new initrd is the old one plus a gzip
// cpio archive with the file, and that cpio can unpack that archive.
func TestInitrdWithFile(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "live.initrd")
	dst := filepath.Join(dir, "router.initrd")

	// 5 bytes, so that the helper must pad before the new archive
	base := []byte("12345")
	if err := os.WriteFile(src, base, 0644); err != nil {
		t.Fatal(err)
	}

	if err := InitrdWithFile(src, dst, "etc/live.role", []byte("router\n")); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(got, base) {
		t.Fatalf("the new initrd does not start with the old one")
	}

	rest := bytes.TrimLeft(got[len(base):], "\x00")
	if (len(got)-len(rest))%4 != 0 {
		t.Errorf("the new archive starts at offset %d, want a multiple of 4", len(got)-len(rest))
	}

	zr, err := gzip.NewReader(bytes.NewReader(rest))
	if err != nil {
		t.Fatal(err)
	}
	archive, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}

	want := "070701" +
		"00000000" + "000081A4" + "00000000" + "00000000" + "00000001" + "00000000" +
		"00000007" + "00000000" + "00000000" + "00000000" + "00000000" + "0000000E" + "00000000" +
		"etc/live.role\x00" +
		"router\n" + "\x00"
	if !bytes.HasPrefix(archive, []byte(want)) {
		t.Errorf("archive = %q, want prefix %q", archive, want)
	}
	if !bytes.Contains(archive, []byte("TRAILER!!!\x00")) || len(archive)%4 != 0 {
		t.Errorf("archive has no trailer or a wrong length (%d)", len(archive))
	}

	// cpio is the reference reader, where it is installed
	testenv.RequireCommands(t, "cpio")

	out := filepath.Join(dir, "out")
	if err := os.MkdirAll(filepath.Join(out, "etc"), 0755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("cpio", "-i", "--quiet")
	cmd.Dir = out
	cmd.Stdin = bytes.NewReader(archive)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cpio: %v: %s", err, b)
	}

	data, err := os.ReadFile(filepath.Join(out, "etc", "live.role"))
	if err != nil || string(data) != "router\n" {
		t.Errorf("unpacked file = %q, %v", data, err)
	}
}

// TestStageCourseImages checks the names and the content of the images of the
// course, and that the end of the test removes them.
func TestStageCourseImages(t *testing.T) {
	old := MMFiles
	t.Cleanup(func() { MMFiles = old })
	MMFiles = t.TempDir()

	live := filepath.Join(MMFiles, "live")
	if err := os.Mkdir(live, 0755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"kernel", "initrd"} {
		if err := os.WriteFile(filepath.Join(live, "live."+name), []byte(name), 0644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("stage", func(t *testing.T) {
		StageCourseImages(t)

		got := map[string]string{}
		for _, name := range []string{"miniccc.kernel", "miniccc.initrd", "minirouter.kernel", "minirouter.initrd"} {
			data, err := os.ReadFile(filepath.Join(MMFiles, name))
			if err != nil {
				t.Fatal(err)
			}
			got[name] = string(data)
		}

		// only the router has a second archive, at the next multiple of 4 bytes
		second, ok := strings.CutPrefix(got["minirouter.initrd"], "initrd\x00\x00")
		if !ok {
			t.Fatalf("minirouter.initrd = %q, want the initrd and one more archive", got["minirouter.initrd"])
		}
		zr, err := gzip.NewReader(strings.NewReader(second))
		if err != nil {
			t.Fatal(err)
		}
		role, err := io.ReadAll(zr)
		if want := cpioArchive("etc/live.role", []byte("router\n")); err != nil || !bytes.Equal(role, want) {
			t.Errorf("the second archive of minirouter.initrd is %q, %v, want %q", role, err, want)
		}
		delete(got, "minirouter.initrd")

		want := map[string]string{"miniccc.kernel": "kernel", "miniccc.initrd": "initrd", "minirouter.kernel": "kernel"}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("images of the course (-want +got):\n%s", diff)
		}
	})

	entries, err := os.ReadDir(MMFiles)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "live" {
		t.Errorf("files after the test = %v, want only the folder live", entries)
	}
}
