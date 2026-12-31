// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Bug: output with no UUID gave an empty UUID and no second try.
func TestReadWindowsUUID(t *testing.T) {
	const uuid = "a5ba6920-5bcf-4022-b8cf-015425f7b05c"
	for _, tc := range []struct{ name, wmic, powershell, want, err string }{
		{"wmic", "echo UUID; echo A5BA6920-5BCF-4022-B8CF-015425F7B05C", "exit 1", uuid, ""},
		{"wmic fails", "exit 1", "echo " + uuid, uuid, ""},
		{"wmic has no UUID", "echo No Instance Available", "echo " + uuid, uuid, ""},
		{"no wmic", "", "echo " + uuid, uuid, ""},
		{"both fail", "echo none", "exit 2", "", "wmic: no UUID in \"none\\n\"\npowershell: exit status 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, script := range map[string]string{"wmic": tc.wmic, "powershell": tc.powershell} {
				if script == "" {
					continue
				}
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", dir)

			got, err := readWindowsUUID()
			if got != tc.want || (err == nil) != (tc.err == "") || err != nil && err.Error() != tc.err {
				t.Errorf("readWindowsUUID = %q, %v, want %q, %v", got, err, tc.want, tc.err)
			}
		})
	}
}
