// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"golang.org/x/crypto/bcrypt"
)

// testHash is the hash of the password "pw" of each user.
var testHash = func() []byte {
	hash, err := bcrypt.GenerateFromPassword([]byte("pw"), bcrypt.MinCost)
	if err != nil {
		panic(err)
	}
	return hash
}()

// setRules sets the password rules. Each rule is "<path> <user>".
func setRules(t testing.TB, rules ...string) {
	t.Helper()

	old := passwords
	t.Cleanup(func() { passwords = old })

	passwords = nil
	for _, rule := range rules {
		path, user, _ := strings.Cut(rule, " ")
		passwords = append(passwords, PasswordEntry{Path: path, Username: user, Password: testHash})
	}
}

// TestAuthRules checks which logins open a path. The namespaces foo, hosts, hosts2,
// and files exist.
func TestAuthRules(t *testing.T) {
	setFlag(t, f_console, "/bin/true")
	setFlag(t, f_namespace, "")
	newRoutes(t)
	fakeMinimega(t, vmTable)

	const denied, invalid = http.StatusUnauthorized, http.StatusBadRequest

	for _, tc := range []struct {
		name   string
		rules  []string
		user   string
		method string
		target string
		status int
	}{
		{"no rules", nil, "", "GET", "/vms", 200},
		{"no login", []string{"/ jon"}, "", "GET", "/vms", denied},
		{"unknown user", []string{"/ jon"}, "eve", "GET", "/vms", denied},
		{"root", []string{"/ jon", "/foo/ fritz"}, "jon", "GET", "/foo/vms", 200},
		{"empty path", []string{" jon"}, "jon", "GET", "/foo/vms", 200},
		{"empty path, no login", []string{" jon"}, "", "GET", "/vms", denied},
		{"path with no rule", []string{"/hosts jon"}, "", "GET", "/vms", 200},

		// a login must pass the rules for /foo/vms, and then the rules for /vms
		{"namespace, other page", []string{"/ jon", "/foo/ fritz"}, "fritz", "GET", "/vms", denied},
		{"namespace, other namespace", []string{"/ jon", "/foo/ fritz"}, "fritz", "GET", "/minimega/vms", denied},
		{"VM in a namespace, other VM", []string{"/ jon", "/foo/vm/vm1 fritz"}, "fritz", "POST", "/foo/vm/ab/kill", denied},
		{"VM, other namespace, no rule for it", []string{"/vm/vm1 fritz"}, "fritz", "POST", "/foo/vm/vm1/kill", 200},
		{"VM, other namespace, no login", []string{"/vm/vm1 fritz"}, "", "POST", "/foo/vm/vm1/kill", denied},
		{"page, any namespace", []string{"/vms fritz"}, "", "GET", "/foo/vms", denied},

		// a namespace with the name of a route
		{"route name", []string{"/ jon", "/hosts fritz"}, "fritz", "POST", "/vm/vm1/kill?namespace=hosts", denied},
		{"route name, path form", []string{"/ jon", "/hosts fritz"}, "fritz", "GET", "/hosts/vms", denied},
		{"route name, rule for a folder route", []string{"/ jon", "/files/ fritz"}, "fritz", "POST", "/vm/vm1/kill?namespace=files", denied},
		{"route name, only the rule for the page", []string{"/hosts fritz"}, "", "GET", "/hosts/vms", denied},
		{"route name, no login", []string{"/vm/vm1 fritz"}, "", "POST", "/vm/vm1/kill?namespace=files", denied},
		{"route name, user of the other page", []string{"/hosts fritz", "/vms jon"}, "jon", "GET", "/hosts/vms", denied},

		// a rule for a page also covers each namespace with a longer name
		{"start of a name", []string{"/hosts fritz"}, "fritz", "GET", "/hosts2/vms", 200},
		{"start of a name, query form", []string{"/hosts fritz"}, "fritz", "GET", "/vms?namespace=hosts2", 200},
		{"start of a name, no login", []string{"/hosts fritz"}, "", "GET", "/hosts2/vms", denied},
		{"start of a name, rule for the VM", []string{"/hosts fritz", "/vm/vm1 jon"}, "fritz", "POST", "/vm/vm1/kill?namespace=hosts2", denied},
		{"start of a name, user of the VM", []string{"/hosts fritz", "/vm/vm1 jon"}, "jon", "POST", "/vm/vm1/kill?namespace=hosts2", 200},
		{"start of a name, rule for the other page", []string{"/hosts fritz", "/vms jon"}, "fritz", "GET", "/hosts2/vms", denied},
		{"start of a name, rule for the other page, query form", []string{"/hosts fritz", "/vms jon"}, "fritz", "GET", "/vms?namespace=hosts2", denied},

		// the console is the same in each namespace
		{"console", []string{"/ jon", "/foo/ fritz"}, "fritz", "GET", "/foo/console", denied},
		{"console, query form", []string{"/ jon", "/foo/ fritz"}, "fritz", "GET", "/console?namespace=foo", denied},
		{"console, websocket", []string{"/ jon", "/foo/ fritz"}, "fritz", "GET", "/foo/console/1/ws", denied},
		{"console, no login", []string{"/foo/ fritz"}, "", "GET", "/foo/console", denied},
		{"command", []string{"/ jon", "/foo/ fritz"}, "fritz", "POST", "/foo/command", denied},
		{"commands", []string{"/commands jon", "/foo/ fritz"}, "fritz", "POST", "/foo/commands", denied},
		{"command, user of both rules", []string{"/ jon", "/foo/ fritz"}, "jon", "POST", "/foo/command", invalid},
		{"command, only a rule for the namespace", []string{"/foo/ fritz"}, "fritz", "POST", "/foo/command", invalid},

		// the table of the files has a path of its own
		{"files table, user of a namespace", []string{"/ jon", "/foo/files/pub/ fritz"}, "fritz", "GET", "/foo/files.json?path=pub/a", denied},
		{"files table, other folder", []string{"/ jon", "/files/pub/ fritz"}, "fritz", "GET", "/files.json?path=pub/../b", denied},
		{"files table, rule for the table", []string{"/ jon", "/files.json fritz"}, "fritz", "GET", "/files.json?path=a", 200},
		{"files table, rule for all files", []string{"/ jon", "/files fritz"}, "fritz", "GET", "/files.json?path=a", 200},

		// the files are the same in each namespace
		{"file in a namespace", []string{"/ jon", "/files/secret bob", "/foo/ fritz"}, "fritz", "GET", "/foo/files/secret", denied},
		{"file in a namespace, query form", []string{"/ jon", "/files/secret bob", "/foo/ fritz"}, "fritz", "GET", "/files/secret?namespace=foo", denied},
		{"file in a namespace, table", []string{"/ jon", "/files/secret bob", "/foo/ fritz"}, "fritz", "GET", "/foo/files.json?path=secret", denied},
		{"file in a namespace, other file", []string{"/ jon", "/files/secret bob", "/foo/ fritz"}, "fritz", "GET", "/foo/files/pub", denied},
		{"file in a namespace, rule for all files", []string{"/ jon", "/files/ fritz", "/foo/ fritz"}, "fritz", "GET", "/foo/files/pub", 200},
		{"files of a namespace, link of the pages", []string{"/ jon", "/files/ fritz", "/foo/ fritz"}, "fritz", "GET", "/foo/files", 301},
		{"file in a namespace, only a rule for the namespace", []string{"/foo/ fritz"}, "fritz", "GET", "/foo/files/pub", 200},
		{"file in a namespace, user of both rules", []string{"/ jon", "/files/secret bob", "/foo/ fritz"}, "jon", "GET", "/foo/files/secret", 200},

		// the list of the namespaces is the same in each namespace
		{"namespaces", []string{"/ jon", "/foo/ fritz"}, "fritz", "GET", "/foo/namespaces.json", denied},
		{"namespaces, query form", []string{"/namespaces jon", "/foo/ fritz"}, "fritz", "GET", "/namespaces.json?namespace=foo", denied},
		{"namespaces, page", []string{"/ jon", "/foo/ fritz"}, "fritz", "GET", "/foo/namespaces", denied},
		{"namespaces, user of both rules", []string{"/ jon", "/foo/ fritz"}, "jon", "GET", "/foo/namespaces.json", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setRules(t, tc.rules...)

			w := do(tc.method, tc.target, "", "user", tc.user)
			if w.Code == http.StatusTemporaryRedirect {
				w.Code = http.StatusMovedPermanently // newer versions of Go send 307
			}
			if w.Code != tc.status {
				t.Errorf("rules %q, user %q: %v %v = %v %.60q, want %v", tc.rules, tc.user, tc.method, tc.target, w.Code, w.Body.String(), tc.status)
			}
			if auth := w.Header().Get("WWW-Authenticate"); (auth != "") != (w.Code == denied) {
				t.Errorf("WWW-Authenticate = %q with status %v", auth, w.Code)
			}
		})
	}
}

func TestPasswordsFile(t *testing.T) {
	setRules(t, "/ jon", "/vm/fritz fritz")
	want := passwords

	fname := filepath.Join(t.TempDir(), "passwd")
	if err := savePasswords(fname); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(fname)
	if err != nil {
		t.Fatal(err)
	}
	if mode := fi.Mode().Perm(); mode != 0600 {
		t.Errorf("mode of the password file = %v, want 0600", mode)
	}

	passwords = nil
	if err := parsePasswords(fname); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(want, passwords); diff != "" {
		t.Errorf("passwords (-want +got):\n%v", diff)
	}

	if err := savePasswords(filepath.Join(fname, "x")); err == nil {
		t.Error("savePasswords to a bad path gave no error")
	}
	if err := parsePasswords(filepath.Join(fname, "x")); err == nil {
		t.Error("parsePasswords of a missing file gave no error")
	}
}
