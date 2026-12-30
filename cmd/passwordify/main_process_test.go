// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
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

// mainProcess returns a process, not started, that runs passwordify as the user uid.
func mainProcess(uid int, args ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestMainHelper$", "--"}, args...)...)
	// the race detector waits 1 s at the end of a process
	cmd.Env = append(os.Environ(), mainEnv+"="+strconv.Itoa(uid), "GORACE=atexit_sleep_ms=0")
	if dir := flag.Lookup("test.gocoverdir").Value.String(); dir != "" {
		cmd.Env = append(cmd.Env, "GOCOVERDIR="+dir)
	}
	return cmd
}

// runMain runs passwordify to its end as the user uid. It returns the exit
// status, stdout, and stderr.
func runMain(t *testing.T, uid int, stdin string, args ...string) (int, string, string) {
	t.Helper()

	cmd := mainProcess(uid, args...)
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

// Bug: passwordify read a source that is a pipe two times, so the second time it was
// empty.
func TestMainSourcePipe(t *testing.T) {
	testenv.RequireCommands(t, "bash", "cat", "cpio", "find", "gzip", "zcat")
	fakeChroot(t)
	tmp := tempFolder(t)
	big := strings.Repeat("0123456789abcdef", 1<<16) // more than a pipe holds
	image := writeArchive(t, cpioEntry("etc", "", 0o40755), cpioEntry("big", big, 0o100644))

	// as in: passwordify <(cat image) out
	const script = `exec 3< <(cat "$1"); shift; exec "$@"`
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"/dev/fd/3", fifo} {
		out := filepath.Join(t.TempDir(), "out.gz")
		cmd := mainProcess(0, "-passwordless=false", source, out)
		if source == fifo {
			cat := exec.Command("bash", "-c", `exec cat "$0" > "$1"`, image, fifo)
			if err := cat.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cat.Process.Kill(); cat.Wait() })
		} else {
			cmd.Args = append([]string{"bash", "-c", script, "bash", image}, cmd.Args...)
			bash, err := exec.LookPath("bash")
			if err != nil {
				t.Fatal(err)
			}
			cmd.Path = bash
		}
		cmd.Stdin = strings.NewReader("s3cret\n")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%v: %v: %s", source, err, output)
			continue
		}

		dir := t.TempDir()
		if err := unpack(out, dir); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(filepath.Join(dir, "big")); err != nil || string(got) != big {
			t.Errorf("%v: the file of the image has %d bytes, %v, want %d", source, len(got), err, len(big))
		}
		wantEmpty(t, tmp)
	}
}

// Bug: with /dev/stdout as the destination, the image was lost, and the status was 0.
func TestMainStdout(t *testing.T) {
	testenv.RequireCommands(t, "bash", "cat", "cpio", "find", "gzip", "zcat")
	fakeChroot(t)
	tempFolder(t)
	source := writeArchive(t, cpioEntry("etc", "", 0o40755), cpioEntry("init", "#!/bin/sh\n", 0o100755))

	start := func(t *testing.T, stdin, stdout *os.File) {
		t.Helper()
		cmd := mainProcess(0, "-passwordless=false", source, "/dev/stdout")
		var stderr bytes.Buffer
		cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Errorf("%v: %s", err, &stderr)
		}
	}
	password := func(t *testing.T) *os.File {
		t.Helper()
		path := filepath.Join(t.TempDir(), "password")
		if err := os.WriteFile(path, []byte("s3cret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	check := func(t *testing.T, stdout io.Reader) {
		t.Helper()
		image := filepath.Join(t.TempDir(), "image.gz")
		b, err := io.ReadAll(stdout)
		if err := errors.Join(err, os.WriteFile(image, b, 0o600)); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := unpack(image, dir); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(filepath.Join(dir, "etc/shadow")); err != nil || string(got) != "root:s3cret\n" {
			t.Errorf("etc/shadow = %q, %v", got, err)
		}
	}
	toPipe := func(t *testing.T, stdin *os.File) {
		t.Helper()
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		go func() {
			defer w.Close()
			start(t, stdin, w)
		}()
		check(t, r)
	}

	t.Run("pipe", func(t *testing.T) { toPipe(t, password(t)) })
	// the prompt is not a part of the image
	t.Run("pipe and terminal", func(t *testing.T) {
		ptmx, tty, err := pty.Open()
		if err != nil {
			testenv.Skipf(t, "no pty: %v", err)
		}
		t.Cleanup(func() { tty.Close(); ptmx.Close() })
		if _, err := ptmx.WriteString("s3cret\ns3cret\n"); err != nil {
			t.Fatal(err)
		}
		toPipe(t, tty)
	})
	t.Run("file with no name", func(t *testing.T) {
		dir := t.TempDir()
		f, err := os.Create(filepath.Join(dir, "out"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := os.Remove(f.Name()); err != nil {
			t.Fatal(err)
		}
		start(t, password(t), f)
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		check(t, f)
		wantEmpty(t, dir)
	})
	t.Run("end of a file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "out")
		if err := os.WriteFile(path, []byte("head"), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		start(t, password(t), f)
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		head := make([]byte, 4)
		if _, err := io.ReadFull(f, head); err != nil || string(head) != "head" {
			t.Errorf("start of the file = %q, %v, want %q", head, err, "head")
		}
		check(t, f)
	})
}

// Bug: a signal ended passwordify with no cleanup, so the unpacked image, with the
// password hash and the new private key, stayed in /tmp.
func TestMainSignals(t *testing.T) {
	testenv.RequireCommands(t, "bash", "cpio", "find", "gzip", "zcat")

	for _, tc := range []struct {
		name    string
		program string // the program that runs at the time of the signal
		signal  syscall.Signal
		ignored bool // from the start, as with nohup
	}{
		{"SIGINT", "find", syscall.SIGINT, false},
		{"SIGTERM", "find", syscall.SIGTERM, false},
		{"SIGHUP", "find", syscall.SIGHUP, false},
		{"SIGPIPE", "find", syscall.SIGPIPE, false},
		{"passwd runs", "chroot", syscall.SIGTERM, false},
		{"SIGHUP with nohup", "find", syscall.SIGHUP, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := tempFolder(t)
			source := writeArchive(t, cpioEntry("etc", "", 0o40755))
			fakeChroot(t)
			program, err := exec.LookPath(tc.program)
			if err != nil {
				t.Fatal(err)
			}
			bin, out := t.TempDir(), t.TempDir()
			script := fmt.Sprintf("#!/bin/sh\ncd '%v'; : > ready; while [ ! -e end ]; do sleep 0.02; done; cd \"$OLDPWD\"; exec %v \"$@\"\n", bin, program)
			if err := os.WriteFile(filepath.Join(bin, tc.program), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			end := func() { os.WriteFile(filepath.Join(bin, "end"), nil, 0o644) }
			t.Cleanup(end)

			cmd := mainProcess(0, "-passwordless=false", source, filepath.Join(out, "out.gz"))
			var stderr bytes.Buffer
			cmd.Stdin, cmd.Stderr = strings.NewReader("s3cret\n"), &stderr
			if tc.ignored {
				cmd.Args = append([]string{"sh", "-c", `trap "" HUP; exec "$@"`, "sh"}, cmd.Args...)
				cmd.Path = "/bin/sh"
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cmd.Process.Kill() })
			polltest.Until(t, tc.program+" runs", func() bool {
				_, err := os.Stat(filepath.Join(bin, "ready"))
				return err == nil
			})
			if err := cmd.Process.Signal(tc.signal); err != nil {
				t.Fatal(err)
			}
			if tc.ignored {
				end()
			}
			polltest.Within(t, "the end of passwordify", func() { cmd.Wait() })

			wantEmpty(t, tmp)
			if tc.ignored {
				if got := cmd.ProcessState.ExitCode(); got != 0 {
					t.Errorf("exit status %d, stderr %q, want 0", got, stderr.String())
				}
				return
			}
			if got := cmd.ProcessState.ExitCode(); got != 1 || !strings.Contains(stderr.String(), "stopped by a signal: ") {
				t.Errorf("exit status %d, stderr %q, want 1 and the signal", got, stderr.String())
			}
			wantEmpty(t, out)
		})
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
		"a folder":      {0, "", "pw\n", []string{tmp, out}, "", "unable to unpack " + tmp + ": exit status 1: cat: "},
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
