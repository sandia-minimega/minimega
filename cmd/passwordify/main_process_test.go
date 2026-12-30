// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/creack/pty"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// mainEnv makes TestMainHelper run main in place of the tests. Its value is the
// user ID that main sees.
const mainEnv = "MM_TEST_MAIN_UID"

// TestMainHelper is the process that runMain runs: main with the arguments
// after "--". In a normal run it does nothing.
func TestMainHelper(t *testing.T) {
	uid, err := strconv.Atoi(os.Getenv(mainEnv))
	if err != nil {
		return
	}

	geteuid = func() int { return uid }
	os.Args = append([]string{"passwordify"}, os.Args[slices.Index(os.Args, "--")+1:]...)
	main()
	os.Exit(0)
}

// runMain runs passwordify to its end as the user uid. It returns the exit
// status, stdout, and stderr.
func runMain(t *testing.T, uid int, stdin string, args ...string) (int, string, string) {
	t.Helper()

	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestMainHelper$", "--"}, args...)...)
	// the race detector waits 1 s at the end of a process
	cmd.Env = append(os.Environ(), mainEnv+"="+strconv.Itoa(uid), "GORACE=atexit_sleep_ms=0")
	if dir := flag.Lookup("test.gocoverdir").Value.String(); dir != "" {
		cmd.Env = append(cmd.Env, "GOCOVERDIR="+dir)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(stdin), &stdout, &stderr

	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}

	return cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()
}

// fakeChroot puts a stand-in for chroot first on PATH, since the real one
// needs root. It writes the password to etc/shadow, and rejects "bad".
func fakeChroot(t *testing.T) {
	t.Helper()

	dir := t.TempDir()
	script := `#!/bin/sh
[ "$2" = passwd ] && read -r first && read -r second && [ "$first" = "$second" ] || exit 2
[ "$first" != bad ] || { echo "passwd: password unchanged" >&2; exit 1; }
echo "root:$first" > "$1/etc/shadow"
`
	if err := os.WriteFile(filepath.Join(dir, "chroot"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func TestMainImage(t *testing.T) {
	testenv.RequireCommands(t, "bash", "cpio", "find", "gzip", "zcat", "ssh-keygen")
	fakeChroot(t)
	tmp := tempFolder(t)

	work := t.TempDir()
	t.Chdir(work)
	keys := filepath.Join(work, "keys")
	if err := os.WriteFile(keys, []byte("ssh-ed25519 AAAA user\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	source := writeArchive(t,
		cpioEntry("etc", "", 0o40755), cpioEntry("etc/ssh", "", 0o40755),
		cpioEntry("etc/ssh/sshd_config", "PermitEmptyPasswords yes\n", 0o100644),
		cpioEntry("init", "#!/bin/sh\n", 0o100755))

	for _, passwordless := range []bool{true, false} {
		// the destination is relative
		status, _, stderr := runMain(t, 0, "s3cret & $HOME\n", "-keys", "keys", "-passwordless="+strconv.FormatBool(passwordless), source, "out.gz")
		if status != 0 || stderr != "" {
			t.Fatalf("exit status %d, stderr %q", status, stderr)
		}
		wantEmpty(t, tmp)

		image := t.TempDir()
		if err := unpack(filepath.Join(work, "out.gz"), image); err != nil {
			t.Fatal(err)
		}
		pub, err := os.ReadFile(filepath.Join(image, "root/.ssh/id_rsa.pub"))
		if (err == nil) != passwordless {
			t.Errorf("passwordless %v: id_rsa.pub: %v", passwordless, err)
		}
		for path, want := range map[string]string{
			"etc/shadow":                "root:s3cret & $HOME\n",
			"etc/ssh/sshd_config":       "PermitEmptyPasswords no\n",
			"init":                      "#!/bin/sh\n",
			"root/.ssh/authorized_keys": "ssh-ed25519 AAAA user\n" + string(pub),
		} {
			if got, err := os.ReadFile(filepath.Join(image, path)); err != nil || string(got) != want {
				t.Errorf("passwordless %v: %v = %q, %v, want %q", passwordless, path, got, err, want)
			}
		}
		// the working folder becomes / of the image
		list, err := exec.Command("bash", "-c", `zcat "$1" | cpio -tv --quiet`, "list", "out.gz").Output()
		if err != nil || !regexp.MustCompile(`(?m)^drwxr-xr-x .* \.$`).Match(list) {
			t.Errorf("the image has no / with the mode 0755: %v\n%s", err, list)
		}
	}
}

func TestMainErrors(t *testing.T) {
	testenv.RequireCommands(t, "bash", "cpio", "find", "gzip", "zcat", "ssh-keygen")
	fakeChroot(t)
	tmp := tempFolder(t)

	image := writeArchive(t, cpioEntry("etc", "", 0o40755))
	bad := filepath.Join(t.TempDir(), "bad.gz")
	if err := os.WriteFile(bad, []byte("not an image"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "out")

	for name, tc := range map[string]struct {
		uid    int
		path   string
		stdin  string
		args   []string
		stdout string
		stderr string
	}{
		"one argument":  {0, "", "", []string{image}, "usage: passwordify", ""},
		"not root":      {1000, "", "pw\n", []string{image, out}, "", "passwordify must be run as root"},
		"no programs":   {0, "/nosuch", "pw\n", []string{image, out}, "", "cpio not found"},
		"no source":     {0, "", "pw\n", []string{"/nosuch", out}, "", "cannot find source initramfs"},
		"no password":   {0, "", "\n", []string{image, out}, "", "password must not be blank"},
		"bad image":     {0, "", "pw\n", []string{bad, out}, "", "unable to unpack " + bad},
		"passwd":        {0, "", "bad\n", []string{image, out}, "", "unable to set root password: exit status 1: passwd: password unchanged"},
		"no key file":   {0, "", "pw\n", []string{"-keys", "/nosuch", image, out}, "", "can't open key file source"},
		"no out folder": {0, "", "pw\n", []string{image, "/nosuch/out"}, "", "unable to repack /nosuch/out"},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.path != "" {
				t.Setenv("PATH", tc.path)
			}
			status, stdout, stderr := runMain(t, tc.uid, tc.stdin, tc.args...)
			if status != 1 || !strings.HasPrefix(stdout, tc.stdout) || tc.stdout == "" && stdout != "" {
				t.Errorf("exit status %d, stdout %q, want 1 and %q", status, stdout, tc.stdout)
			}
			if tc.stderr != "" && !strings.Contains(stderr, tc.stderr) {
				t.Errorf("stderr = %q, want %q", stderr, tc.stderr)
			}
			wantEmpty(t, tmp)
		})
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the destination after the errors: %v", err)
	}
}

// Without -passwordless, passwordify does not need ssh-keygen.
func TestExternalCheck(t *testing.T) {
	externalProcesses["ssh-keygen"] = "no-such-keygen"
	t.Cleanup(func() { externalProcesses["ssh-keygen"] = "ssh-keygen" })

	if err := externalCheck(true); err == nil || !strings.Contains(err.Error(), "no-such-keygen not found") {
		t.Errorf("externalCheck(true) = %v, want an error for no-such-keygen", err)
	}
	if err := externalCheck(false); err != nil && strings.Contains(err.Error(), "no-such-keygen") {
		t.Errorf("externalCheck(false) = %v", err)
	}
}

// On a terminal, passwordify asks again after two different passwords and after an empty one.
func TestReadPasswordTerminal(t *testing.T) {
	ptmx, tty, err := pty.Open()
	if err != nil {
		testenv.Skipf(t, "no pty: %v", err)
	}
	t.Cleanup(func() { tty.Close(); ptmx.Close() })

	if _, err := ptmx.WriteString("one\ntwo\n\n\nsecret\nsecret\nnext\n"); err != nil {
		t.Fatal(err)
	}
	var got string
	polltest.Within(t, "the prompt", func() { got, err = readPassword(tty) })
	if got != "secret" || err != nil {
		t.Errorf("readPassword = %q, %v, want secret", got, err)
	}
}
