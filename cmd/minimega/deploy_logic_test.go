// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// meshTDeploySettings restores the settings of deploy when the test ends.
func meshTDeploySettings(t *testing.T) {
	t.Helper()

	flags, stdout, stderr := deployFlags, deployStdout, deployStderr
	t.Cleanup(func() { deployFlags, deployStdout, deployStderr = flags, stdout, stderr })
}

// meshTDeploy puts a fake scp, ssh, and sudo first on PATH. It returns the
// directory that acts as the remote host, where the fakes record their calls.
// The files broken and nosudo there make minimega and sudo fail, and scp fails
// for the host bad.
func meshTDeploy(t *testing.T) string {
	t.Helper()
	meshTDeploySettings(t)

	dir := filepath.Join(t.TempDir(), "a b")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", dir)
	t.Setenv("MESHT", dir)

	cliTWrite(t, dir, "minimega", `#!/bin/sh
[ -e "$MESHT/broken" ] && { echo "minimega: no libpcap" >&2; exit 127; }
[ "$1" = -version ] && { echo minimega; exit 0; }
echo x >> "$MESHT/starts"
echo to stdout
echo to stderr >&2
printf '%s\n' "$@" > "$MESHT/args.tmp" && mv "$MESHT/args.tmp" "$MESHT/args"
`)
	nsTTool(t, "scp", `echo "scp $*" >> "$MESHT/commands"
for last; do :; done
echo "scp ${last%%:*}" >> "$MESHT/log"
case $last in bad:*) echo "no route to bad"; exit 1 ;; esac
cp "$MESHT/minimega" "${last#*:}" && chmod +x "${last#*:}"`)
	nsTTool(t, "ssh", `echo "ssh $*" >> "$MESHT/commands"
while [ "$1" = -o ]; do shift 2; done
echo "ssh $1" >> "$MESHT/log"
for last; do :; done
case $last in "sh -c "*) ;; *) echo "the login shell is not sh" >&2; exit 1 ;; esac
exec sh -c "$last"`)
	nsTTool(t, "sudo", `echo sudo >> "$MESHT/log"
[ -e "$MESHT/nosudo" ] && { echo "sudo: a password is required" >&2; exit 1; }
[ "$1" = -b ] && shift
exec "$@"`)

	return dir
}

// meshTLines returns the lines of a file of the remote host, and nil when there
// is no file.
func meshTLines(dir, name string) []string {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || len(b) == 0 {
		return nil
	}

	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// meshTArgs waits for the start of minimega on the remote host, and returns its
// arguments.
func meshTArgs(t *testing.T, dir string) []string {
	t.Helper()

	var args []string
	polltest.Until(t, "minimega starts on the remote host", func() bool {
		args = meshTLines(dir, "args")
		return args != nil
	})
	if err := os.Remove(filepath.Join(dir, "args")); err != nil {
		t.Fatal(err)
	}

	return args
}

// Bug: ssh gave no error when minimega did not start on the remote host, because
// the remote command ended in "&".
func TestDeployLaunchErrors(t *testing.T) {
	for _, tc := range []struct {
		name, setup, cmd, want string
		log                    []string
	}{
		{"stdout in a folder that does not exist", "deploy stdout /nonexistent/x", "deploy launch h1",
			"cannot create /nonexistent/x", []string{"scp h1", "ssh h1"}},
		{"stderr with sudo", "deploy stderr /nonexistent/x", "deploy launch h1 u sudo",
			"cannot create /nonexistent/x", []string{"scp u@h1", "ssh u@h1", "sudo"}},
		{"sudo needs a password", "nosudo", "deploy launch h1 u sudo",
			"a password is required", []string{"scp u@h1", "ssh u@h1", "sudo"}},
		{"minimega cannot run", "broken", "deploy launch h1",
			"no libpcap", []string{"scp h1", "ssh h1"}},
		{"bad range", "", "deploy launch h[", "unterminated '['", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := meshTDeploy(t)
			ns := cliTNamespace(t, "deploy-errors")
			runCmdOK(t, ns, "deploy flags -level=debug")
			if strings.HasPrefix(tc.setup, "deploy") {
				runCmdOK(t, ns, tc.setup)
			} else if tc.setup != "" {
				cliTWrite(t, dir, tc.setup, "")
			}

			got := runCmd(t, ns, tc.cmd)[0].Error
			if !strings.Contains(got, tc.want) || strings.Count(got, "exit status") > 1 {
				t.Errorf("error = %q, want one error with %q", got, tc.want)
			}
			// Bug: the error did not name the host
			if tc.log != nil && !strings.HasPrefix(got, "h1: exit status ") {
				t.Errorf("error = %q, want it to start with the host", got)
			}
			if diff := cmp.Diff(tc.log, meshTLines(dir, "log")); diff != "" {
				t.Errorf("calls (-want +got):\n%s", diff)
			}
			if n := len(meshTLines(dir, "starts")); n != 0 {
				t.Errorf("minimega started %d times, want 0", n)
			}
		})
	}

	t.Run("one copy fails", func(t *testing.T) {
		dir := meshTDeploy(t)
		ns := cliTNamespace(t, "deploy-errors")
		runCmdOK(t, ns, "deploy flags -level=debug")

		got := runCmd(t, ns, "deploy launch bad,h1")[0].Error
		if want := "bad: exit status 1: no route to bad\n"; got != want {
			t.Errorf("error = %q, want %q", got, want)
		}
		if diff := cmp.Diff([]string{"scp bad", "scp h1", "ssh h1"}, meshTLines(dir, "log")); diff != "" {
			t.Errorf("calls (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]string{"-level=debug", "-nostdin=true"}, meshTArgs(t, dir)); diff != "" {
			t.Errorf("arguments of minimega (-want +got):\n%s", diff)
		}
	})
}

// Bug: scp and ssh waited with no limit for a host that did not answer.
func TestDeployLaunchTimeLimit(t *testing.T) {
	dir := meshTDeploy(t)
	ns := cliTNamespace(t, "deploy-limit")
	runCmdOK(t, ns, "deploy flags -level=debug")

	runCmdOK(t, ns, "deploy launch h1")
	meshTArgs(t, dir)

	cmds := meshTLines(dir, "commands")
	if len(cmds) != 2 {
		t.Fatalf("calls = %q, want one of scp and one of ssh", cmds)
	}
	for _, cmd := range cmds {
		for _, option := range []string{" -o ConnectTimeout=30 ", " -o ServerAliveInterval=15 "} {
			if !strings.Contains(cmd, option) {
				t.Errorf("%q does not have the option%s", cmd, option)
			}
		}
	}
}

// Bug: the default flags had no quotes for the shell, so a value with a space or
// a quote dropped the later flags, or minimega did not start.
func TestDeployLaunchQuotes(t *testing.T) {
	base := *f_iomBase
	t.Cleanup(func() { *f_iomBase = base })

	for _, value := range []string{"/x y", "it's", "$HOME;z"} {
		for _, cmd := range []string{"deploy launch h1", "deploy launch h1 u sudo"} {
			t.Run(strings.ReplaceAll(value+" "+cmd, "/", ":"), func(t *testing.T) {
				dir := meshTDeploy(t)
				ns := cliTNamespace(t, "deploy-quotes")
				runCmdOK(t, ns, "clear deploy flags")
				*f_iomBase = value

				runCmdOK(t, ns, cmd)
				var got []string
				for _, arg := range meshTArgs(t, dir) {
					if !strings.HasPrefix(arg, "-") {
						break // minimega reads no flag after this
					}
					if strings.HasPrefix(arg, "-filepath=") || strings.HasPrefix(arg, "-nostdin=") {
						got = append(got, arg)
					}
				}
				if diff := cmp.Diff([]string{"-filepath=" + value, "-nostdin=true"}, got); diff != "" {
					t.Errorf("arguments of minimega (-want +got):\n%s", diff)
				}

				if got := runCmdOK(t, ns, "deploy flags")[0].Response; !strings.Contains(got, " -filepath="+value+" ") {
					t.Errorf("deploy flags = %q, want the value %q with no quotes", got, value)
				}
			})
		}
	}
}

// Bug: a path with a space for the output of minimega had no quotes, so the
// shell wrote to another file.
func TestDeployLaunchOutput(t *testing.T) {
	dir := meshTDeploy(t)
	t.Setenv("HOME", dir)
	ns := cliTNamespace(t, "deploy-output")
	runCmdOK(t, ns, "deploy flags -level=debug")

	for _, tc := range []struct {
		stdout, stderr string
		want           map[string][]string
	}{
		{`"` + dir + `/my out"`, `"` + dir + `/my err"`,
			map[string][]string{"my out": {"to stdout"}, "my err": {"to stderr"}}},
		// the shell of the remote host reads these
		{"~/tilde", `'"` + dir + `/quoted err"'`,
			map[string][]string{"tilde": {"to stdout"}, "quoted err": {"to stderr"}}},
		// Bug: a space after ">" or "2>" made these a syntax error
		{"~/both", "&1", map[string][]string{"both": {"to stdout", "to stderr"}}},
		{">~/append", "&1", map[string][]string{"append": {"to stdout", "to stderr"}}},
	} {
		runCmdOK(t, ns, "deploy stdout "+tc.stdout)
		runCmdOK(t, ns, "deploy stderr "+tc.stderr)

		for _, cmd := range []string{"deploy launch h1", "deploy launch h1 u sudo"} {
			runCmdOK(t, ns, cmd)
			meshTArgs(t, dir)

			for name, want := range tc.want {
				if diff := cmp.Diff(want, meshTLines(dir, name)); diff != "" {
					t.Errorf("%s: file %q (-want +got):\n%s", cmd, name, diff)
				}
				if err := os.Remove(filepath.Join(dir, name)); err != nil {
					t.Error(err)
				}
			}
		}
	}
}

// TestDeployOutput checks which paths get quotes for the shell of the remote
// host.
func TestDeployOutput(t *testing.T) {
	for path, want := range map[string]string{
		"/tmp/my\tlog": "'/tmp/my\tlog'",
		`/tmp/my\ log`: `/tmp/my\ log`,
	} {
		if got := deployOutput(path); got != want {
			t.Errorf("deployOutput(%q) = %q, want %q", path, got, want)
		}
	}
}

// Bug: with sudo, the login user opened the output files, so the example of the
// help, /var/log/minimega.out, failed.
func TestDeployLaunchSudoOutput(t *testing.T) {
	dir := meshTDeploy(t)
	t.Setenv("HOME", dir)
	t.Setenv("TEXT", "$HOME") // minimega reads $TEXT, and a shell reads the $HOME in it
	for _, name := range []string{"var", "home of root/root"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// only a command in sudo sees the folder root, and it has another HOME. The
	// sudo rule is the one of the help.
	nsTTool(t, "sudo", `[ "$1 $2" = "nohup sh" ] || { echo "sudo: a password is required" >&2; exit 1; }
mv "$MESHT/var" "$MESHT/root"
HOME="$MESHT/home of root" "$@"
code=$?
mv "$MESHT/root" "$MESHT/var"
exit $code`)
	ns := cliTNamespace(t, "deploy-sudo-output")
	runCmdOK(t, ns, `deploy flags -base=/q "-level='a b'"`)

	for _, tc := range []struct {
		stdout, stderr string
		want           map[string][]string // the last output of each file
	}{
		{`"` + dir + `/root/my out"`, `"` + dir + `/root/my err"`,
			map[string][]string{"my out": {"to stdout"}, "my err": {"to stderr"}}},
		{"~/root/both", "&1", map[string][]string{"both": {"to stdout", "to stderr"}}},
		{"$HOME/root/out", `'>"` + dir + `/root/my err"'`,
			map[string][]string{"out": {"to stdout"}, "my err": {"to stderr", "to stderr"}}},
		// the shell of the login user reads "~" and "$HOME"
		{"~/root/tilde", "~/root/err", map[string][]string{"tilde": {"to stdout"}, "err": {"to stderr"}}},
		{"$TEXT/root/home", "$TEXT/root/err2", map[string][]string{"home": {"to stdout"}, "err2": {"to stderr"}}},
		// Bug: the shell of root read them after ">"
		{"~/root/out", ">~/root/err", map[string][]string{"err": {"to stderr", "to stderr"}}},
		{"~/root/out", ">$TEXT/root/err2", map[string][]string{"err2": {"to stderr", "to stderr"}}},
		// a path with a space
		{"~/root/out", ">$HOME/root/err", map[string][]string{"err": {"to stderr", "to stderr", "to stderr"}}},
		{"~/root/out", `'>> "` + dir + `/root/my err"'`,
			map[string][]string{"my err": {"to stderr", "to stderr", "to stderr"}}},
		// Bug: the login user emptied the file, and the launch failed
		{">~/root/both", "&1", map[string][]string{"both": {"to stdout", "to stderr", "to stdout", "to stderr"}}},
		// only one of the two settings
		{"~/root/one", "", map[string][]string{"one": {"to stdout"}}},
		{"", "~/root/one", map[string][]string{"one": {"to stderr"}}},
	} {
		deployStdout, deployStderr = "", ""
		runCmdOK(t, ns, "deploy stdout "+tc.stdout)
		runCmdOK(t, ns, "deploy stderr "+tc.stderr)

		runCmdOK(t, ns, "deploy launch h1 u sudo")
		if diff := cmp.Diff([]string{"-base=/q", "-level=a b", "-nostdin=true"}, meshTArgs(t, dir)); diff != "" {
			t.Errorf("arguments of minimega (-want +got):\n%s", diff)
		}
		for name, want := range tc.want {
			if diff := cmp.Diff(want, meshTLines(dir, "var/"+name)); diff != "" {
				t.Errorf("stdout %s, stderr %s: file %q (-want +got):\n%s", tc.stdout, tc.stderr, name, diff)
			}
		}
	}

	cliTWrite(t, dir, "broken", "")
	if got := runCmdErr(t, ns, "deploy launch h1 u sudo"); !strings.Contains(got, "no libpcap") {
		t.Errorf("a minimega that cannot run: error = %q, want the error of minimega", got)
	}
}

// Bug: a check with "sudo minimega" refused a user whose sudo rule allows only
// nohup, although the launch uses only that. The rule can also have the path.
func TestDeployLaunchSudoNohup(t *testing.T) {
	dir := meshTDeploy(t)
	nsTTool(t, "sudo", `[ "$1" = -b ] && shift
case "$1 $2" in "nohup $MESHT"/minimega_deploy_*) ;; *) echo "sudo: a password is required" >&2; exit 1 ;; esac
exec "$@"`)
	ns := cliTNamespace(t, "deploy-nohup")
	runCmdOK(t, ns, "deploy flags -level=debug")

	runCmdOK(t, ns, "deploy launch h1 u sudo")
	if diff := cmp.Diff([]string{"-level=debug", "-nostdin=true"}, meshTArgs(t, dir)); diff != "" {
		t.Errorf("arguments of minimega (-want +got):\n%s", diff)
	}
}

// TestDeployLaunchUserFlags checks that the shell of the remote host reads the
// text of "deploy flags" as the user gave it.
func TestDeployLaunchUserFlags(t *testing.T) {
	dir := meshTDeploy(t)
	ns := cliTNamespace(t, "deploy-user-flags")
	runCmdOK(t, ns, `deploy flags -base=/q "-level=debug -force"`)

	if got, want := runCmdOK(t, ns, "deploy flags")[0].Response, "-base=/q -level=debug -force -nostdin=true"; got != want {
		t.Errorf("deploy flags = %q, want %q", got, want)
	}

	runCmdOK(t, ns, "deploy launch h1")
	if diff := cmp.Diff([]string{"-base=/q", "-level=debug", "-force", "-nostdin=true"}, meshTArgs(t, dir)); diff != "" {
		t.Errorf("arguments of minimega (-want +got):\n%s", diff)
	}
}

// Bug: the remote minimega ignored each flag after a stray word, also the
// -nostdin=true that deploy adds.
func TestDeployFlagsStrayWord(t *testing.T) {
	meshTDeploySettings(t)
	ns := cliTNamespace(t, "deploy-stray")

	for _, tc := range []struct {
		flags string
		word  string // "" for flags that are valid
	}{
		{flags: `-base /x -port 9001`},
		{flags: `-base=/x --port=9001 -force`},
		{flags: `-force=false -base "'/x y'"`},
		{flags: `"-base='/x y' -force"`},
		{flags: `"-base=/x\\ y" -force`},
		{flags: `-base "''" -force`},
		// only the shell of the remote host knows the words of these
		{flags: `-logfile=/x/$HOST.log -base $HOME/x -force`},
		{flags: `-base /x $MORE -force`},
		{flags: "\"-logfile=/x/$(hostname -s).log\" -force"},
		{flags: "\"-logfile=/x/`hostname -s`.log\" -force"},
		{flags: `-force >/x 2>&1`},

		{flags: `-level=debug stray -port=9001`, word: `"stray"`},
		{flags: `stray`, word: `"stray"`},
		{flags: `-logfile=/x/$HOST.log stray`, word: `"stray"`},
		{flags: `-force true`, word: `"true"`},
		{flags: `-base "/x y"`, word: `"y"`},
		{flags: `-base /x -- -force`, word: `"--"`},
		{flags: `-force --`, word: `"--"`},
		{flags: `-force -`, word: `"-"`},
		{flags: `"-force '' -port=9001"`, word: `""`},
		{flags: `-nosuch=1`, word: `-nosuch`},
		{flags: `-force -base`, word: `-base`},
	} {
		deployFlags = nil
		cmd := "deploy flags " + tc.flags
		if strings.Contains(tc.flags, "$") {
			// else minimega expands the variable before the check
			cmd = ".preprocess false " + cmd
		}
		if tc.word == "" {
			runCmdOK(t, ns, cmd)
			if deployFlags == nil {
				t.Errorf("deploy flags %s: no flags stored", tc.flags)
			}
			continue
		}

		if got := runCmd(t, ns, cmd)[0].Error; !strings.Contains(got, tc.word) {
			t.Errorf("deploy flags %s: error = %q, want one with %s", tc.flags, got, tc.word)
		}
		if deployFlags != nil {
			t.Errorf("deploy flags %s: stored %q after the error", tc.flags, deployFlags)
		}
	}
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
		func(int) { runCmdOK(t, ns, "deploy flags -v") },
		func(int) { runCmdOK(t, ns, "clear deploy flags") },
		func(int) {
			got := runCmdOK(t, ns, "deploy flags")[0].Response
			if got != "-v -nostdin=true" && !strings.HasPrefix(got, "-headnode="+hostname+" ") {
				t.Errorf("deploy flags = %q, want -v or the default flags", got)
			}
		},
		func(int) {
			if got := deployCommand("/x", false); !strings.Contains(got, "/out") || !strings.Contains(got, "/err") {
				t.Errorf("deployCommand = %q, want the two output files", got)
			}
		},
	)
}
