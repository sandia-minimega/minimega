// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

func TestRewriteSSHDConfig(t *testing.T) {
	tests := []struct {
		name, in, want string
		changed        bool
	}{
		{"enabled", "PermitRootLogin yes\nPermitEmptyPasswords yes\nUsePAM yes\n", "PermitRootLogin yes\nPermitEmptyPasswords no\nUsePAM yes\n", true},
		{"case insensitive", "permitemptypasswords YES\n", "PermitEmptyPasswords no\n", true},
		{"equals and tab", "PermitEmptyPasswords=yes\nX\tyes\n", "PermitEmptyPasswords no\nX\tyes\n", true},
		{"indented in match block", "Match User root\n\tPermitEmptyPasswords yes\n", "Match User root\n\tPermitEmptyPasswords no\n", true},
		{"quoted", "\"PermitEmptyPasswords\" \"yes\"\nPermitEmptyPasswords=\"YES\"\n", "PermitEmptyPasswords no\nPermitEmptyPasswords no\n", true},
		{"quoted no", "PermitEmptyPasswords \"no\"\n", "PermitEmptyPasswords \"no\"\n", false},
		{"crlf and no final newline", "A b\r\nPermitEmptyPasswords yes\r\nPermitEmptyPasswords  yes", "A b\r\nPermitEmptyPasswords no\r\nPermitEmptyPasswords no", true},
		{"already disabled", "PermitEmptyPasswords no\n", "PermitEmptyPasswords no\n", false},
		{"commented out", "#PermitEmptyPasswords yes\n", "#PermitEmptyPasswords yes\n", false},
		{"other option", "PasswordAuthentication yes\n", "PasswordAuthentication yes\n", false},
		{"empty", "", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, changed := rewriteSSHDConfig(tt.in)
			if got != tt.want || changed != tt.changed {
				t.Errorf("rewriteSSHDConfig(%q) = %q, %v; want %q, %v", tt.in, got, changed, tt.want, tt.changed)
			}
		})
	}
}

func openRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return root
}

// TestImageSymlinksStayInImage checks that absolute symlinks in the image are
// not followed to the host, where passwordify runs as root.
func TestImageSymlinksStayInImage(t *testing.T) {
	testenv.RequireCommands(t, "ssh-keygen")

	host := t.TempDir()
	hostConfig := filepath.Join(host, "sshd_config")
	if err := os.WriteFile(hostConfig, []byte("PermitEmptyPasswords yes\n"), 0644); err != nil {
		t.Fatal(err)
	}
	keys := filepath.Join(t.TempDir(), "keys")
	if err := os.WriteFile(keys, []byte("ssh-ed25519 AAAA key\n"), 0644); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "etc/ssh"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostConfig, filepath.Join(dir, "etc/ssh/sshd_config")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "root"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(host, filepath.Join(dir, "root/.ssh")); err != nil {
		t.Fatal(err)
	}

	if err := disableEmptyPasswords(openRoot(t, dir)); err == nil {
		t.Error("disableEmptyPasswords followed a symlink out of the image")
	}
	if err := installKeys(openRoot(t, dir), keys); err == nil {
		t.Error("installKeys followed a symlink out of the image")
	}
	if err := addPasswordless(openRoot(t, dir)); err == nil {
		t.Error("addPasswordless followed a symlink out of the image")
	}

	if b, err := os.ReadFile(hostConfig); err != nil || string(b) != "PermitEmptyPasswords yes\n" {
		t.Errorf("host sshd_config changed: %q, %v", b, err)
	}
	if entries, err := os.ReadDir(host); err != nil || len(entries) != 1 {
		t.Errorf("files written to the host directory: %v, %v", entries, err)
	}
}

func TestDisableEmptyPasswords(t *testing.T) {
	dir := t.TempDir()

	// no sshd in the image is not an error
	if err := disableEmptyPasswords(openRoot(t, dir)); err != nil {
		t.Fatalf("without sshd_config: %v", err)
	}

	path := filepath.Join(dir, "etc/ssh/sshd_config")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("UsePAM yes\nPermitEmptyPasswords yes\n"), 0600); err != nil {
		t.Fatal(err)
	}

	if err := disableEmptyPasswords(openRoot(t, dir)); err != nil {
		t.Fatal(err)
	}

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "UsePAM yes\nPermitEmptyPasswords no\n"; string(b) != want {
		t.Errorf("sshd_config = %q, want %q", b, want)
	}
	if fi, err := os.Stat(path); err != nil {
		t.Error(err)
	} else if fi.Mode().Perm() != 0600 {
		t.Errorf("sshd_config mode changed to %v", fi.Mode().Perm())
	}
}

func TestReadPasswordLine(t *testing.T) {
	tests := []struct {
		in, want string
		ok       bool
	}{
		{"secret\n", "secret", true},
		{"secret\r\n", "secret", true},
		{"no newline", "no newline", true},
		{"first\nsecond\n", "first", true},
		{"spaces & $HOME symbols\n", "spaces & $HOME symbols", true},
		{"", "", false},
		{"\n", "", false},
		{"\r\n", "", false},
	}

	for _, tt := range tests {
		got, err := readPasswordLine(strings.NewReader(tt.in))
		if (err == nil) != tt.ok || got != tt.want {
			t.Errorf("readPasswordLine(%q) = %q, %v; want %q, ok=%v", tt.in, got, err, tt.want, tt.ok)
		}
	}
}

func TestCheckPassword(t *testing.T) {
	for _, pw := range []string{"", "a\nb", "a\rb"} {
		if checkPassword(pw) == nil {
			t.Errorf("checkPassword(%q) accepted an invalid password", pw)
		}
	}
	if err := checkPassword("ok"); err != nil {
		t.Errorf("checkPassword(ok) = %v", err)
	}
}

func TestInstallKeys(t *testing.T) {
	dir := t.TempDir()
	keys := filepath.Join(t.TempDir(), "keys")
	if err := os.WriteFile(keys, []byte("ssh-ed25519 AAAA short\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// creates root/.ssh when the image has none
	if err := installKeys(openRoot(t, dir), keys); err != nil {
		t.Fatal(err)
	}
	sshDir := filepath.Join(dir, "root/.ssh")
	if fi, err := os.Stat(sshDir); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm() != 0700 {
		t.Errorf("root/.ssh has mode %v, want 0700", fi.Mode().Perm())
	}

	// replaces a longer existing file instead of leaving its tail behind
	ak := filepath.Join(sshDir, "authorized_keys")
	if err := os.WriteFile(ak, []byte(strings.Repeat("old key line\n", 10)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := installKeys(openRoot(t, dir), keys); err != nil {
		t.Fatalf("with an existing root/.ssh: %v", err)
	}
	b, err := os.ReadFile(ak)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "ssh-ed25519 AAAA short\n" {
		t.Errorf("authorized_keys = %q", b)
	}

	if err := installKeys(openRoot(t, dir), filepath.Join(dir, "missing")); err == nil {
		t.Error("installKeys with a missing key file did not fail")
	}
}

func TestAddPasswordless(t *testing.T) {
	testenv.RequireCommands(t, "ssh-keygen")

	dir := t.TempDir()
	sshDir := filepath.Join(dir, "root/.ssh")
	ak := filepath.Join(sshDir, "authorized_keys")

	// works without an existing root/.ssh or authorized_keys
	if err := addPasswordless(openRoot(t, dir)); err != nil {
		t.Fatal(err)
	}

	// a replaced key gets the private key mode even if the image's was too open
	if err := os.Chmod(filepath.Join(sshDir, "id_rsa"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ak, 0666); err != nil {
		t.Fatal(err)
	}
	defer func() {
		for path, want := range map[string]os.FileMode{"id_rsa": 0600, "id_rsa.pub": 0644, "authorized_keys": 0600} {
			if fi, err := os.Stat(filepath.Join(sshDir, path)); err != nil {
				t.Error(err)
			} else if fi.Mode().Perm() != want {
				t.Errorf("%v has mode %v, want %v", path, fi.Mode().Perm(), want)
			}
		}
	}()
	first, err := os.ReadFile(filepath.Join(sshDir, "id_rsa.pub"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(first), "ssh-rsa ") {
		t.Errorf("id_rsa.pub is not an RSA key: %q", first)
	}

	// a second run replaces the key without prompting and keeps earlier keys
	if err := addPasswordless(openRoot(t, dir)); err != nil {
		t.Fatalf("second run: %v", err)
	}
	second, err := os.ReadFile(filepath.Join(sshDir, "id_rsa.pub"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(ak)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != string(first)+string(second) {
		t.Errorf("authorized_keys = %q, want both generated keys", b)
	}
}

// Bug: the generated key went on the last line of a key file with no newline at its end, so
// that sshd did not accept it.
func TestAddPasswordlessKeepsLines(t *testing.T) {
	testenv.RequireCommands(t, "ssh-keygen")

	keys := filepath.Join(t.TempDir(), "keys")
	dir := t.TempDir()
	for _, tc := range []struct{ keys, want string }{
		{"ssh-ed25519 AAAA user", "ssh-ed25519 AAAA user\n"},
		{"ssh-ed25519 AAAA user\n", "ssh-ed25519 AAAA user\n"},
		{"", ""},
	} {
		if err := os.WriteFile(keys, []byte(tc.keys), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := installKeys(openRoot(t, dir), keys); err != nil {
			t.Fatal(err)
		}
		if err := addPasswordless(openRoot(t, dir)); err != nil {
			t.Fatal(err)
		}
		pub, err := os.ReadFile(filepath.Join(dir, "root/.ssh/id_rsa.pub"))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(filepath.Join(dir, "root/.ssh/authorized_keys")); err != nil || string(got) != tc.want+string(pub) {
			t.Errorf("keys %q: authorized_keys = %q, %v, want %q and the generated key", tc.keys, got, err, tc.want)
		}
	}
}

func TestUnpackRepack(t *testing.T) {
	testenv.RequireCommands(t, "bash", "cpio", "gzip", "zcat", "find")

	src := t.TempDir()
	if err := os.Chmod(src, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "etc/ssh"), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "etc/ssh/sshd_config"), []byte("UsePAM yes\n"), 0640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("etc/ssh", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}

	// the path is passed to the shell as an argument, so spaces are fine
	initrd := filepath.Join(t.TempDir(), "my initrd.gz")
	if err := repack(src, initrd); err != nil {
		t.Fatal(err)
	}

	dst := t.TempDir()
	if err := unpack(initrd, dst); err != nil {
		t.Fatal(err)
	}

	b, err := os.ReadFile(filepath.Join(dst, "etc/ssh/sshd_config"))
	if err != nil || string(b) != "UsePAM yes\n" {
		t.Errorf("sshd_config = %q, %v", b, err)
	}
	for path, want := range map[string]os.FileMode{".": 0755, "etc/ssh": 0750, "etc/ssh/sshd_config": 0640} {
		if fi, err := os.Stat(filepath.Join(dst, path)); err != nil {
			t.Error(err)
		} else if fi.Mode().Perm() != want {
			t.Errorf("%v has mode %v, want %v", path, fi.Mode().Perm(), want)
		}
	}
	if target, err := os.Readlink(filepath.Join(dst, "link")); err != nil || target != "etc/ssh" {
		t.Errorf("link = %q, %v", target, err)
	}

	if err := unpack(filepath.Join(dst, "missing"), t.TempDir()); err == nil {
		t.Error("unpack of a missing archive did not fail")
	}
	if err := repack(src, filepath.Join(dst, "missing", "out")); err == nil {
		t.Error("repack into a missing directory did not fail")
	}
}

// fakeGzip puts a stand-in for gzip first on PATH. It writes a part of its output and
// then runs script.
func fakeGzip(t *testing.T, script string) {
	t.Helper()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gzip"), []byte("#!/bin/sh\necho part\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

// Bug: passwordify wrote directly to the destination, so an error left a part of the
// image. When the destination was also the source, the image was lost.
func TestRepackError(t *testing.T) {
	testenv.RequireCommands(t, "bash", "cpio", "find")
	fakeGzip(t, `echo "no space" >&2; exit 1`)

	for _, name := range []string{"old", "link to old", "new"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			old, link := filepath.Join(dir, "old"), filepath.Join(dir, "link to old")
			if err := errors.Join(os.WriteFile(old, []byte("image"), 0o644), os.Symlink("old", link)); err != nil {
				t.Fatal(err)
			}

			out := filepath.Join(dir, name)
			if err := repack(t.TempDir(), out); err == nil || !strings.Contains(err.Error(), "unable to repack "+out+": exit status 1: no space") {
				t.Errorf("repack = %v, want the error of gzip", err)
			}
			if got, err := os.ReadFile(old); err != nil || string(got) != "image" {
				t.Errorf("the image = %q, %v, want the old one", got, err)
			}
			if files, err := os.ReadDir(dir); err != nil || len(files) != 2 {
				t.Errorf("files after the error: %v, %v, want the image and the link", files, err)
			}
		})
	}
}

// The new image has the mode and the owner that a write to the destination gives, and
// a link stays a link.
func TestRepackDestination(t *testing.T) {
	testenv.RequireCommands(t, "bash", "cpio", "gzip", "zcat", "find")

	umask := syscall.Umask(0o027)
	t.Cleanup(func() { syscall.Umask(umask) })

	uid := os.Getuid()
	other := uid // only root can give a file to another user
	if uid == 0 {
		other = 1234
	}
	for _, tt := range []struct {
		out  string
		file string // the file that gets the image
		mode os.FileMode
		uid  int
	}{
		{"new", "new", 0o640, uid},
		{"old", "old", 0o604, other},
		{"link", "old", 0o604, other},
		{"folder/link", "old", 0o604, other},
		{"folder/dangling", "a/new", 0o640, uid},
	} {
		t.Run(tt.out, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			if err := errors.Join(
				os.MkdirAll("a/b", 0o755),
				os.WriteFile("old", []byte("image"), 0o600),
				os.Chown("old", other, -1),
				os.Chmod("old", 0o604),
				os.Symlink("a/b", "folder"),
				os.Symlink("../../old", "a/b/link"),
				os.Symlink("../new", "a/b/dangling"),
				os.Symlink(filepath.Join(dir, "folder/link"), "link"),
			); err != nil {
				t.Fatal(err)
			}
			link, _ := os.Readlink(tt.out)

			if err := repack(t.TempDir(), filepath.Join(dir, tt.out)); err != nil {
				t.Fatal(err)
			}

			if got, _ := os.Readlink(tt.out); got != link {
				t.Errorf("the destination is a link to %q, want %q", got, link)
			}
			info, err := os.Lstat(tt.file)
			if err != nil {
				t.Fatal(err)
			}
			if got := int(info.Sys().(*syscall.Stat_t).Uid); info.Mode() != tt.mode || got != tt.uid {
				t.Errorf("mode %v and owner %v, want %v and %v", info.Mode(), got, tt.mode, tt.uid)
			}
			if err := unpack(filepath.Join(dir, tt.file), t.TempDir()); err != nil {
				t.Error(err)
			}
			for _, folder := range []string{".", "a", "a/b"} {
				if left, err := filepath.Glob(folder + "/.*"); err != nil || len(left) > 0 {
					t.Errorf("files that stay: %v, %v", left, err)
				}
			}
		})
	}
}

// Bug: only one name of a destination with two hard links got the new image.
func TestRepackHardLink(t *testing.T) {
	testenv.RequireCommands(t, "bash", "cpio", "gzip", "zcat", "find")

	dir := t.TempDir()
	first, second := filepath.Join(dir, "first"), filepath.Join(dir, "second")
	if err := errors.Join(
		os.WriteFile(first, bytes.Repeat([]byte("old"), 10_000), 0o600),
		os.Chmod(first, 0o604),
		os.Link(first, second),
	); err != nil {
		t.Fatal(err)
	}

	if err := repack(t.TempDir(), first); err != nil {
		t.Fatal(err)
	}

	if err := unpack(second, t.TempDir()); err != nil {
		t.Errorf("the second name has no new image: %v", err)
	}
	a, err1 := os.Stat(first)
	b, err2 := os.Stat(second)
	if err := errors.Join(err1, err2); err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(a, b) || a.Mode() != 0o604 {
		t.Errorf("mode %v, the same file: %v, want 0604 and one file", a.Mode(), os.SameFile(a, b))
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 2 {
		t.Errorf("files: %v, %v, want 2", files, err)
	}
}

// A signal ends the wait for a reader of a named pipe.
func TestRepackSignal(t *testing.T) {
	path, cancel := silentPipe(t), signalContext(t)
	cancel()

	polltest.Within(t, "repack after a signal", func() {
		if err := repack(t.TempDir(), path); !errors.Is(err, context.Canceled) {
			t.Errorf("repack = %v, want %v", err, context.Canceled)
		}
	})
}

// A destination that is not a regular file, such as a named pipe, stays.
func TestRepackPipe(t *testing.T) {
	testenv.RequireCommands(t, "bash", "cpio", "gzip", "zcat", "find")

	dir := t.TempDir()
	path, copied := filepath.Join(dir, "fifo"), filepath.Join(dir, "copy")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	read := exec.Command("bash", "-c", `exec cat < "$0" > "$1"`, path, copied)
	if err := read.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { read.Process.Kill() })

	if err := repack(t.TempDir(), path); err != nil {
		t.Fatal(err)
	}
	polltest.Within(t, "the end of the output", func() { read.Wait() })
	if err := unpack(copied, t.TempDir()); err != nil {
		t.Error(err)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode().Type() != os.ModeNamedPipe {
		t.Errorf("the named pipe after the write: %v, %v", info, err)
	}
}

// tempFolder makes a new folder the one for temporary files and returns it.
func tempFolder(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	return dir
}

// wantEmpty fails the test when dir has files.
func wantEmpty(t *testing.T, dir string) {
	t.Helper()

	if left, err := os.ReadDir(dir); err != nil || len(left) > 0 {
		t.Errorf("files that stay in the temporary folder: %v, %v", left, err)
	}
}

// Bug: when a program went away after the check at the start, passwordify ended without the
// removal of the unpacked image.
func TestPasswordifyMissingProgram(t *testing.T) {
	testenv.RequireCommands(t, "bash", "cpio", "zcat")
	fakeChroot(t)

	for _, name := range []string{"chroot", "ssh-keygen"} {
		t.Run(name, func(t *testing.T) {
			externalProcesses[name] = "no-such-" + name
			t.Cleanup(func() { externalProcesses[name] = name })

			tmp := tempFolder(t)
			out := filepath.Join(t.TempDir(), "out")
			err := passwordify(writeArchive(t, cpioEntry("etc", "", 0o40755)), out, "secret", "", true)
			if err == nil || !strings.Contains(err.Error(), `exec: "no-such-`+name+`": executable file not found`) {
				t.Errorf("passwordify = %v, want an error for the missing program", err)
			}
			wantEmpty(t, tmp)
		})
	}
}

// cpioEntry returns an entry of a newc archive.
func cpioEntry(name, data string, mode uint32) []byte {
	b := []byte("070701")
	for _, v := range []uint32{1, mode, 0, 0, 1, 2, uint32(len(data)), 0, 0, 0, 0, uint32(len(name) + 1), 0} {
		b = fmt.Appendf(b, "%08X", v)
	}
	b = append(append(b, name...), 0)
	b = append(b, make([]byte, -len(b)&3)...)
	b = append(b, data...)
	return append(b, make([]byte, -len(b)&3)...)
}

// writeArchive writes a gzipped newc archive and returns its path.
func writeArchive(t *testing.T, entries ...[]byte) string {
	t.Helper()

	return writeImage(t, append(entries, cpioEntry("TRAILER!!!", "", 0))...)
}

// writeImage writes the gzipped data of parts and returns the path of the file.
func writeImage(t *testing.T, parts ...[]byte) string {
	t.Helper()

	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	z.Write(bytes.Join(parts, nil))
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "image.gz")
	if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// Bug: passwordify lost the second archive of an image, such as the one of
// "cat a.gz b.gz", and ended with status 0.
func TestUnpackSecondArchive(t *testing.T) {
	testenv.RequireCommands(t, "bash", "cpio", "zcat")

	const file = 0o100644
	first := bytes.Join([][]byte{cpioEntry("a", "a", file), cpioEntry("TRAILER!!!", "", 0)}, nil)
	second := bytes.Join([][]byte{cpioEntry("b", "b", file), cpioEntry("TRAILER!!!", "", 0)}, nil)
	padding := make([]byte, 512-len(first)%512)
	const more = "there is data after the first cpio archive"
	old := "070707" + strings.Repeat("0", 53) + "00001300000000000TRAILER!!!\x00"

	for name, tc := range map[string]struct {
		parts [][]byte
		want  string // the error
	}{
		"one archive":          {[][]byte{first}, ""},
		"padding":              {[][]byte{first, padding, make([]byte, 512)}, ""},
		"archive in a file":    {[][]byte{cpioEntry("nested", string(first), file), second, padding}, ""},
		"two archives":         {[][]byte{first, padding, second}, more},
		"two with no padding":  {[][]byte{first, second}, more},
		"large second archive": {[][]byte{first, padding, cpioEntry("b", strings.Repeat("b", 1<<20), file), second}, more},
		// cpio decides about these
		"cut archive": {[][]byte{first[:len(first)-30]}, "premature end of "},
		"old format":  {[][]byte{[]byte(old), []byte(old)}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			image := writeImage(t, tc.parts...)
			dir := t.TempDir()

			var got string
			if err := unpack(image, dir); err != nil {
				got = err.Error()
			}
			if tc.want == "" && got != "" || !strings.Contains(got, tc.want) {
				t.Errorf("unpack = %q, want %q", got, tc.want)
			}
		})
	}
}

// Bug: an image with an absolute name, a name with "..", or a file below a symlink replaced
// files of the host, as root.
func TestUnpackStaysInDir(t *testing.T) {
	testenv.RequireCommands(t, "bash", "cpio", "zcat")

	host := t.TempDir()
	victim := filepath.Join(host, "victim")
	base := t.TempDir()
	dir := filepath.Join(base, "image")
	const file, symlink = 0o100644, 0o120777

	for name, tc := range map[string]struct {
		entries [][]byte
		want    string // the file in the image, or "" for an error
	}{
		"absolute name": {[][]byte{cpioEntry(victim, "new", file)}, victim},
		"dot dot":       {[][]byte{cpioEntry("../victim", "new", file)}, "victim"},
		"symlink":       {[][]byte{cpioEntry("link", host, symlink), cpioEntry("link/victim", "new", file)}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			old := time.Unix(1, 0) // cpio replaces only a file that is older than the one in the archive
			for _, path := range []string{victim, filepath.Join(base, "victim")} {
				if err := errors.Join(os.WriteFile(path, []byte("host"), 0o644), os.Chtimes(path, old, old)); err != nil {
					t.Fatal(err)
				}
			}
			if err := errors.Join(os.RemoveAll(dir), os.Mkdir(dir, 0o755)); err != nil {
				t.Fatal(err)
			}
			archive := writeArchive(t, tc.entries...)

			if err := unpack(archive, dir); (err != nil) != (tc.want == "") {
				if version, _ := exec.Command("cpio", "--version").Output(); err == nil && strings.Contains(string(version), " 2.13") {
					testenv.Skipf(t, "cpio 2.13 follows a link of the archive")
				}
				t.Errorf("unpack: %v", err)
			}
			for _, path := range []string{victim, filepath.Join(base, "victim")} {
				if got, err := os.ReadFile(path); err != nil || string(got) != "host" {
					t.Errorf("%v = %q, %v, want the file of the host", path, got, err)
				}
			}
			if tc.want == "" {
				return
			}
			if got, err := os.ReadFile(filepath.Join(dir, tc.want)); err != nil || string(got) != "new" {
				t.Errorf("the file in the image = %q, %v, want new", got, err)
			}
		})
	}
}

// silentPipe returns a named pipe whose other end nobody opens until the end of the test.
func silentPipe(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { // it ends an open that still waits
		if f, err := os.OpenFile(path, os.O_RDWR, 0); err == nil {
			f.Close()
		}
	})
	return path
}

// signalContext makes ctx one that the returned function ends, as a signal does.
func signalContext(t *testing.T) context.CancelFunc {
	t.Helper()

	old := ctx
	t.Cleanup(func() { ctx = old })
	var cancel context.CancelFunc
	ctx, cancel = context.WithCancel(context.Background())
	return cancel
}

// A signal ends the wait for a source that is a pipe with no data.
func TestUnpackSignal(t *testing.T) {
	testenv.RequireCommands(t, "cat")
	tmp := tempFolder(t)
	source, dir := silentPipe(t), t.TempDir()
	cancel := signalContext(t)

	got := make(chan error, 1)
	go func() { got <- unpack(source, dir) }()
	polltest.Until(t, "unpack copies the pipe", func() bool {
		files, _ := os.ReadDir(tmp)
		return len(files) > 0
	})
	cancel()

	polltest.Within(t, "unpack after a signal", func() {
		if err := <-got; err == nil {
			t.Error("no error")
		}
	})
	wantEmpty(t, tmp)
}

// The result is stable, and only the lines with the option change.
func FuzzRewriteSSHDConfig(f *testing.F) {
	f.Add("UsePAM yes\n\tPermitEmptyPasswords = \"yes\"\r\n#PermitEmptyPasswords yes")
	f.Fuzz(func(t *testing.T, config string) {
		out, changed := rewriteSSHDConfig(config)
		if changed == (out == config) && !strings.Contains(config, "PermitEmptyPasswords no") {
			t.Errorf("changed = %v, %q to %q", changed, config, out)
		}
		if again, changed := rewriteSSHDConfig(out); changed || again != out {
			t.Errorf("the second run changed %q to %q", out, again)
		}
		in, lines := strings.SplitAfter(config, "\n"), strings.SplitAfter(out, "\n")
		if len(in) != len(lines) {
			t.Fatalf("%d lines, want %d", len(lines), len(in))
		}
		for i, line := range lines {
			if line != in[i] && strings.TrimSpace(line) != "PermitEmptyPasswords no" {
				t.Errorf("line %q is now %q", in[i], line)
			}
		}
	})
}
