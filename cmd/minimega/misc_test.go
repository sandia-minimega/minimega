// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

func TestHasCommand(t *testing.T) {
	// Make some dummy commands with nested subcommands
	strs := []string{"echo", ".record", "namespace"}
	lines := []string{"ech foo", ".reco false ech foo", `"namespace" bar .reco false ech foo`}
	cmds := []*minicli.Command{}
	for _, line := range lines {
		cmds = append(cmds, minicli.MustCompile(line))
	}

	for i := range cmds {
		// Test where we know should have command
		for j := len(cmds) - 1; j >= i; j-- {
			if !hasCommand(cmds[j], strs[i]) {
				t.Errorf("expected cmd %d to have `%v`", j, strs[i])
			}
		}

		// Test where we know we should *not* have command
		for j := 0; j < i; j++ {
			if hasCommand(cmds[j], strs[i]) {
				t.Errorf("expected cmd %d not to have `%v`", j, strs[i])
			}
		}
	}
}

func TestWget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/truncated":
			w.Header().Set("Content-Length", "100")
			w.Write([]byte("partial"))
		case r.URL.Path == "/ok":
			w.Write([]byte("data"))
		default:
			http.Error(w, "<html>nope</html>", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()

	dst := filepath.Join(dir, "sub", "ok")
	if err := wget(srv.URL+"/ok", dst); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "data" {
		t.Errorf("got %q", b)
	}

	dst = filepath.Join(dir, "missing")
	if err := wget(srv.URL+"/missing", dst); err == nil {
		t.Error("expected error for 404")
	}

	dst2 := filepath.Join(dir, "trunc")
	if err := wget(srv.URL+"/truncated", dst2); err == nil {
		t.Error("expected error for truncated body")
	}

	// nothing but the good file may remain
	for _, p := range []string{dst, dst2} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%v left behind", p)
		}
	}
	if m, _ := filepath.Glob(filepath.Join(dir, ".wget-*")); len(m) != 0 {
		t.Errorf("temp files left: %v", m)
	}
}

// wget must create downloads with the same permissions os.Create would
// (0666 filtered by the umask), not CreateTemp's 0600.
func TestWgetHonorsUmask(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("data"))
	}))
	defer srv.Close()

	old := syscall.Umask(0027)
	defer syscall.Umask(old)

	dst := filepath.Join(t.TempDir(), "file")
	if err := wget(srv.URL, dst); err != nil {
		t.Fatal(err)
	}

	fi, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0640 {
		t.Errorf("mode = %v, want 0640", got)
	}
}
