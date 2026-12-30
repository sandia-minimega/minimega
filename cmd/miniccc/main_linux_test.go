// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build linux
// +build linux

package main

import (
	"encoding/gob"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// runMainEnv makes TestHelperMain run main in a process of its own.
const runMainEnv = "MINICCC_TEST_MAIN"

// TestHelperMain is not a test. It is miniccc in a guest without a DMI UUID.
func TestHelperMain(t *testing.T) {
	if os.Getenv(runMainEnv) == "" {
		return
	}

	linuxUUIDPaths = []string{filepath.Join(t.TempDir(), "missing")}
	main()
	os.Exit(0)
}

// runHelper runs miniccc with args and returns its output.
func runHelper(t *testing.T, args ...string) (string, error) {
	t.Helper()

	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestHelperMain$"}, args...)...)
	cmd.Env = append(os.Environ(), runMainEnv+"=1", "GORACE=atexit_sleep_ms=0")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// miniccc -tag and miniccc -pipe talk only to the miniccc that runs, so they
// must work in a guest that has no DMI UUID, such as a Firecracker VM.
func TestTagAndPipeNeedNoUUID(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		mode int
		want []string
	}{
		{"tag", []string{"-tag", "role", "web"}, MODE_TAG, []string{"role", "web"}},
		{"pipe", []string{"-pipe", "foo"}, MODE_PIPE, []string{"foo"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "miniccc"), Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()

			// the connection waits in the backlog
			if out, err := runHelper(t, append([]string{"-path", dir}, tt.args...)...); err != nil {
				t.Fatalf("miniccc %v: %v\n%s", tt.args, err, out)
			}

			ln.SetDeadline(time.Now().Add(5 * time.Second))
			conn, err := ln.Accept()
			if err != nil {
				t.Fatalf("miniccc %v did not connect: %v", tt.args, err)
			}
			defer conn.Close()

			dec := gob.NewDecoder(conn)
			var mode int
			if err := dec.Decode(&mode); err != nil || mode != tt.mode {
				t.Fatalf("mode = %v, %v, want %v", mode, err, tt.mode)
			}
			for _, want := range tt.want {
				var got string
				if err := dec.Decode(&got); err != nil || got != want {
					t.Fatalf("got %q, %v, want %q", got, err, want)
				}
			}
		})
	}
}

// The user of miniccc -tag must see that the server does not accept the tag.
func TestTagRefusedByServer(t *testing.T) {
	out, err := runHelper(t, "-path", t.TempDir(), "-tag", "k", strings.Repeat("v", 70000))
	if err != nil || !strings.Contains(out, `invalid tag "k"`) {
		t.Fatalf("miniccc -tag with a large value: %v, output %q", err, out)
	}
}
