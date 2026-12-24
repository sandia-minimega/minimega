// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"strings"
	"testing"
)

// meshTDeploySettings restores the settings of deploy when the test ends.
func meshTDeploySettings(t *testing.T) {
	t.Helper()

	flags, stdout, stderr := deployFlags, deployStdout, deployStderr
	t.Cleanup(func() { deployFlags, deployStdout, deployStderr = flags, stdout, stderr })
}

// Bug: commands run in parallel, and the settings of deploy were a data race.
func TestDeploySettingsParallel(t *testing.T) {
	ns := cliTNamespace(t, "deploy-parallel")
	meshTDeploySettings(t)
	runCmdOK(t, ns, "deploy stdout /out")
	runCmdOK(t, ns, "deploy stderr /err")

	show := func(setting, want string) func(int) {
		return func(int) {
			if got := runCmdOK(t, ns, "deploy "+setting)[0].Response; got != want {
				t.Errorf("deploy %s = %q, want %q", setting, got, want)
			}
		}
	}
	cliTParallel(20,
		func(int) { runCmdOK(t, ns, "deploy stdout /out") },
		show("stdout", "/out"),
		func(int) { runCmdOK(t, ns, "deploy stderr /err") },
		show("stderr", "/err"),
		func(int) { runCmdOK(t, ns, "deploy flags -a") },
		func(int) { runCmdOK(t, ns, "clear deploy flags") },
		func(int) {
			got := runCmdOK(t, ns, "deploy flags")[0].Response
			if got != "-a -nostdin=true" && !strings.HasPrefix(got, "-headnode="+hostname+" ") {
				t.Errorf("deploy flags = %q, want -a or the default flags", got)
			}
		},
	)
}
