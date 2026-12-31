// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// ipmitool writes a stand-in for ipmitool and returns its config line. The
// stand-in logs its arguments to the file calls, and fails for host 10.0.0.9.
func ipmitool(t *testing.T) (conf, calls string) {
	t.Helper()

	dir := t.TempDir()
	calls = filepath.Join(dir, "calls")
	script := `#!/bin/sh
{ printf '%s\n' "$@"; echo "env $IPMITOOL_PASSWORD $IPMI_PASSWORD"; } >> ` + calls + `
case "$*" in
*10.0.0.9*) echo "Error: Unable to establish IPMI v2 / RMCP+ session" >&2; exit 1 ;;
*status*) echo "Chassis Power is on" ;;
*sdr*) echo "Temp | 0Eh | ok | 3.1 | 30 degrees C" ;;
esac
`
	path := filepath.Join(dir, "ipmitool")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	return "ipmi " + path + "\n", calls
}

// Bug: powerbot gave ipmitool its command as one argument, and ipmitool refused it.
func TestMainIPMI(t *testing.T) {
	for _, tc := range []struct{ action, command, stdout string }{
		{"on", "chassis power on", ""},
		{"off", "chassis power off", ""},
		{"cycle", "chassis power cycle", ""},
		{"status", "chassis power status", "n1: Chassis Power is on\n"},
		{"temp", "sdr type Temperature", "n1 :\nTemp | 0Eh | ok | 3.1 | 30 degrees C\n\n"},
		{"info", "sdr elist full", "n1 :\nTemp | 0Eh | ok | 3.1 | 30 degrees C\n\n"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			ipmi, calls := ipmitool(t)
			status, stdout, stderr := powerbot(t, "prefix n\n"+ipmi+"node n1 NA NA 10.0.0.5 admin s3cret\n", tc.action, "n1")
			if status != 0 || stdout != tc.stdout || stderr != "" {
				t.Errorf("exit status %d, stdout %q, stderr %q, want 0 and %q", status, stdout, stderr, tc.stdout)
			}
			want := strings.Fields("-I lanplus -H 10.0.0.5 -U admin -P s3cret " + tc.command)
			got, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			args, _, _ := strings.Cut(string(got), "\nenv ")
			if args := strings.Split(args, "\n"); !slices.Equal(args, want) {
				t.Errorf("ipmitool got %q, want %q", args, want)
			}
		})
	}
}
