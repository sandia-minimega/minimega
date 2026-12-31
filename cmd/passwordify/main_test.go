// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	z.Write(bytes.Join(entries, nil))
	z.Write(cpioEntry("TRAILER!!!", "", 0))
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "image.gz")
	if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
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
