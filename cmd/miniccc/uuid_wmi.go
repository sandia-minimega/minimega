// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
)

// readWindowsUUID returns the UUID of a Windows guest. The file builds on each
// OS, so that the tests can run it.
func readWindowsUUID() (string, error) {
	uuid, err := queryUUID("wmic", "path", "win32_computersystemproduct", "get", "uuid")
	if err == nil {
		return uuid, nil
	}

	// Try powershell fallback
	uuid, err2 := queryUUID("powershell", "-NoProfile", "-NonInteractive", "-Command", "Get-CimInstance -ClassName Win32_ComputerSystemProduct | Select-Object -ExpandProperty UUID")
	if err2 != nil {
		return "", errors.Join(err, err2)
	}

	return uuid, nil
}

// queryUUID runs a command and returns the UUID in its output.
func queryUUID(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%v: %w", name, err)
	}

	// string must be in the form:
	//	XXXXXXXX-XXXX-XXXX-YYYY-YYYYYYYYYYYY
	re := regexp.MustCompile("[0-9a-z]{8}-[0-9a-z]{4}-[0-9a-z]{4}-[0-9a-z]{4}-[0-9a-z]{12}")

	uuid := re.FindString(strings.ToLower(string(out)))
	if uuid == "" {
		return "", fmt.Errorf("%v: no UUID in %q", name, out)
	}

	return uuid, nil
}
