// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
)

type restartCall struct {
	path, update string
	data         []byte
	perm         os.FileMode
	// stopped is true when stop ran before restart
	stopped bool
}

func newTestUpdater(t *testing.T, perm os.FileMode) (*updater, string, *[]restartCall) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "miniccc")
	if err := os.WriteFile(path, []byte("old"), perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatal(err)
	}

	var calls []restartCall
	var stopped bool
	u := &updater{
		executable: func() (string, error) { return path, nil },
		stop:       func() { stopped = true },
		restart: func(path, update string) error {
			data, err := os.ReadFile(update)
			if err != nil {
				return err
			}
			fi, err := os.Stat(update)
			if err != nil {
				return err
			}
			calls = append(calls, restartCall{path, update, data, fi.Mode().Perm(), stopped})
			return nil
		},
	}

	return u, path, &calls
}

func TestUpdateKeepsInstalledPermissions(t *testing.T) {
	u, path, calls := newTestUpdater(t, 0755)

	chunks := []*ron.File{
		{Name: "miniccc", Perm: 0644, Data: []byte("new "), Offset: 0},
		{Name: "miniccc", Perm: 0644, Data: []byte("binary"), Offset: 4, EOF: true},
	}
	for _, f := range chunks {
		if err := u.handle(f); err != nil {
			t.Fatal(err)
		}
	}

	if len(*calls) != 1 {
		t.Fatalf("got %d restarts, want 1", len(*calls))
	}
	got := (*calls)[0]
	if got.path != path || got.update != updateTempPath(path) {
		t.Errorf("restart(%q, %q), want restart(%q, %q)", got.path, got.update, path, updateTempPath(path))
	}
	if string(got.data) != "new binary" {
		t.Errorf("staged data = %q, want %q", got.data, "new binary")
	}
	if got.perm != 0755 {
		t.Errorf("staged permissions = %v, want %v", got.perm, os.FileMode(0755))
	}
	if !got.stopped {
		t.Error("background processes were not stopped before the restart")
	}
}

func TestUpdateWriteFailureDiscardsTransfer(t *testing.T) {
	u, path, calls := newTestUpdater(t, 0755)

	if err := u.handle(&ron.File{Data: []byte("new"), Offset: 0}); err != nil {
		t.Fatal(err)
	}
	if err := u.handle(&ron.File{Data: []byte("bad"), Offset: -1}); err == nil {
		t.Fatal("negative offset write succeeded, want error")
	}
	if err := u.handle(&ron.File{Offset: 3, EOF: true}); err == nil {
		t.Fatal("EOF after a failed chunk succeeded, want error")
	}

	if len(*calls) != 0 {
		t.Fatalf("restart ran %d times after a failed chunk", len(*calls))
	}
	if _, err := os.Stat(updateTempPath(path)); !os.IsNotExist(err) {
		t.Errorf("staged file still exists after a failed chunk: %v", err)
	}
}

func TestProbeReportsHashAndCapability(t *testing.T) {
	u, path, _ := newTestUpdater(t, 0755)
	want := sha256.Sum256([]byte("old"))

	sum, caps := u.probe()
	if sum != hex.EncodeToString(want[:]) {
		t.Errorf("probe hash = %q, want %q", sum, hex.EncodeToString(want[:]))
	}
	if len(caps) != 1 || caps[0] != ron.CapAutoUpdate {
		t.Errorf("probe capabilities = %v, want [%v]", caps, ron.CapAutoUpdate)
	}

	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Errorf("probe left files in the binary folder: %v, %v", entries, err)
	}
}

// A client that cannot replace its binary reports no capability.
func TestProbeWithoutUpdate(t *testing.T) {
	for name, tc := range map[string]struct {
		path string
		err  error
		hash bool
	}{
		"no folder that root can write to": {path: "/proc/self/exe", hash: true},
		"no binary":                        {path: "/nosuch"},
		"no path":                          {err: errors.New("no path")},
	} {
		t.Run(name, func(t *testing.T) {
			u := &updater{executable: func() (string, error) { return tc.path, tc.err }}
			if sum, caps := u.probe(); (sum != "") != tc.hash || len(caps) != 0 {
				t.Errorf("probe = %q, %v, want a hash %v and no capability", sum, caps, tc.hash)
			}
		})
	}
}

func TestHeartbeatReportsUpdateInfo(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()

	setEncoder(gob.NewEncoder(clientConn))
	newProcessTable(t)
	client.Tags = map[string]string{}
	client.Capabilities = []string{ron.CapAutoUpdate}
	client.SHA256 = "abc"
	defer func() {
		setEncoder(nil)
		client.Capabilities = nil
		client.SHA256 = ""
	}()

	go heartbeat(nil)

	var m ron.Message
	if err := gob.NewDecoder(serverConn).Decode(&m); err != nil {
		t.Fatal(err)
	}
	if m.Client == nil || len(m.Client.Capabilities) != 1 || m.Client.Capabilities[0] != ron.CapAutoUpdate || m.Client.SHA256 != "abc" {
		t.Fatalf("heartbeat client = %+v, want the capabilities and hash", m.Client)
	}
}

func TestExitForRestartExitsWithError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "miniccc")
	update := updateTempPath(path)
	if err := os.WriteFile(path, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(update, []byte("new"), 0755); err != nil {
		t.Fatal(err)
	}

	code := -1
	if err := exitForRestart(path, update, func(c int) { code = c }); err != nil {
		t.Fatal(err)
	}
	if code == 0 || code == -1 {
		t.Errorf("exit code = %d, want a non-zero exit", code)
	}
	if got, _ := os.ReadFile(path); string(got) != "new" {
		t.Errorf("installed binary = %q, want %q", got, "new")
	}
}

// Bug: an update with a missing chunk was installed with a hole.
func TestUpdateMissingChunk(t *testing.T) {
	u, path, calls := newTestUpdater(t, 0755)

	if err := u.handle(&ron.File{Data: []byte("new ")}); err != nil {
		t.Fatal(err)
	}
	err := u.handle(&ron.File{Data: []byte("y"), Offset: 9, EOF: true})
	if err == nil || err.Error() != "update chunk at offset 9, want 4" {
		t.Errorf("error = %v, want the offsets", err)
	}
	if len(*calls) != 0 {
		t.Errorf("the client restarted with %q", (*calls)[0].data)
	}
	if _, err := os.Stat(updateTempPath(path)); !os.IsNotExist(err) {
		t.Errorf("staged file after the error: %v", err)
	}
}

// Bug: an update was installed with no check, also when the binary changed on
// the host during the transfer. An old server sends no hash.
func TestUpdateHash(t *testing.T) {
	sum := func(data string) string {
		b := sha256.Sum256([]byte(data))
		return hex.EncodeToString(b[:])
	}

	for name, tc := range map[string]struct{ hash, err string }{
		"same binary": {hash: sum("new binary")},
		"old server":  {},
		"changed":     {hash: sum("old binary"), err: "update hash " + sum("new binary") + ", want " + sum("old binary")},
	} {
		t.Run(name, func(t *testing.T) {
			u, path, calls := newTestUpdater(t, 0755)

			if err := u.handle(&ron.File{Data: []byte("new ")}); err != nil {
				t.Fatal(err)
			}
			err := u.handle(&ron.File{Data: []byte("binary"), Offset: 4, EOF: true, Hash: tc.hash})
			if tc.err == "" {
				if err != nil || len(*calls) != 1 {
					t.Fatalf("error = %v and %d restarts, want one restart", err, len(*calls))
				}
				return
			}

			if err == nil || err.Error() != tc.err {
				t.Errorf("error = %v, want %v", err, tc.err)
			}
			if len(*calls) != 0 {
				t.Errorf("the client restarted with %q", (*calls)[0].data)
			}
			if _, err := os.Stat(updateTempPath(path)); !os.IsNotExist(err) {
				t.Errorf("staged file after the error: %v", err)
			}
		})
	}
}

// When the server cannot read the rest of the binary, the client drops the
// first part.
func TestUpdateServerErrorMessage(t *testing.T) {
	u, path, calls := newTestUpdater(t, 0755)
	setVar(t, &clientUpdater, u)

	for _, m := range []*ron.Message{
		{File: &ron.File{Update: true, Data: []byte("new")}},
		{File: &ron.File{Update: true}, Error: "read error"},
		{File: &ron.File{Update: true, Offset: 3, EOF: true}},
	} {
		if err := fileMessage(newSession(nil), m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(updateTempPath(path)); !os.IsNotExist(err) || len(*calls) != 0 {
		t.Errorf("staged file: %v, restarts: %v, want none", err, *calls)
	}
}

// An update that fails leaves the client as it was, and the next one works.
func TestUpdateErrors(t *testing.T) {
	binary := &ron.File{Data: []byte("new"), EOF: true}
	for name, tc := range map[string]struct {
		file *ron.File
		set  func(t *testing.T, u *updater, path string)
		want string
	}{
		"no file": {nil, nil, "missing update file"},
		"no path": {binary, func(_ *testing.T, u *updater, _ string) {
			u.executable = func() (string, error) { return "", errors.New("no path") }
		}, "no path"},
		"no binary": {binary, func(_ *testing.T, u *updater, _ string) {
			u.executable = func() (string, error) { return "/nosuch", nil }
		}, "stat /nosuch"},
		"no staging": {binary, func(t *testing.T, _ *updater, path string) { fullFolder(t, updateTempPath(path)) }, "directory not empty"},
		"no restart": {binary, func(_ *testing.T, u *updater, _ string) {
			u.restart = func(string, string) error { return errors.New("no restart") }
		}, "no restart"},
	} {
		t.Run(name, func(t *testing.T) {
			u, path, calls := newTestUpdater(t, 0755)
			working := *u
			if tc.set != nil {
				tc.set(t, u, path)
			}
			if err := u.handle(tc.file); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
			if fi, err := os.Stat(updateTempPath(path)); err == nil && !fi.IsDir() {
				t.Error("the staged file stays")
			}

			os.RemoveAll(updateTempPath(path))
			u.executable, u.restart = working.executable, working.restart
			if err := u.handle(binary); err != nil || len(*calls) != 1 {
				t.Errorf("next update: %v, %d restarts", err, len(*calls))
			}
		})
	}
}

// fullFolder makes a folder that os.Remove cannot remove.
func fullFolder(t *testing.T, path string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Join(path, "x"), 0700); err != nil {
		t.Fatal(err)
	}
}

// If the new binary cannot be installed, the old one stays and the client does
// not exit.
func TestInstallUpdateErrors(t *testing.T) {
	for name, set := range map[string]func(t *testing.T, path, update string){
		"backup in use": func(t *testing.T, path, _ string) { fullFolder(t, updateBackupPath(path)) },
		"no update":     func(_ *testing.T, _, update string) { os.Remove(update) },
		"no binary":     func(_ *testing.T, path, _ string) { os.Remove(path) },
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "miniccc")
			update := updateTempPath(path)
			for f, data := range map[string]string{path: "old", update: "new"} {
				if err := os.WriteFile(f, []byte(data), 0700); err != nil {
					t.Fatal(err)
				}
			}
			set(t, path, update)

			if err := exitForRestart(path, update, func(int) { t.Error("the client exits") }); err == nil {
				t.Error("exitForRestart succeeded")
			}
			if err := restartUpdated(path, update); err == nil {
				t.Error("restartUpdated succeeded")
			}
			if got, _ := os.ReadFile(path); string(got) != "old" && name != "no binary" {
				t.Errorf("binary = %q, want the old one", got)
			}
		})
	}
}
