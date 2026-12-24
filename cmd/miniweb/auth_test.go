// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bufio"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"golang.org/x/crypto/bcrypt"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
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

		// the documented rule for a namespace gave 401 when a rule for / exists
		{"namespace", []string{"/ jon", "/foo/ fritz"}, "fritz", "GET", "/foo/vms", 200},
		{"namespace, kill", []string{"/ jon", "/foo/ fritz"}, "fritz", "POST", "/foo/vm/vm1/kill", 200},
		{"namespace, query form", []string{"/ jon", "/foo/ fritz"}, "fritz", "GET", "/vms?namespace=foo", 200},
		{"namespace, other page", []string{"/ jon", "/foo/ fritz"}, "fritz", "GET", "/vms", denied},
		{"namespace, other namespace", []string{"/ jon", "/foo/ fritz"}, "fritz", "GET", "/minimega/vms", denied},
		{"VM in a namespace", []string{"/ jon", "/foo/vm/vm1 fritz"}, "fritz", "POST", "/foo/vm/vm1/kill", 200},
		{"VM in a namespace, other VM", []string{"/ jon", "/foo/vm/vm1 fritz"}, "fritz", "POST", "/foo/vm/ab/kill", denied},

		// the query form of a path had no rule
		{"namespace, query form, no login", []string{"/foo/ fritz"}, "", "GET", "/vms?namespace=foo", denied},
		{"namespace, query form, kill", []string{"/foo/ fritz"}, "", "POST", "/vm/vm1/kill?namespace=foo", denied},
		{"VM, other namespace", []string{"/ jon", "/vm/vm1 fritz"}, "fritz", "POST", "/vm/vm1/kill?namespace=foo", denied},
		{"VM, other namespace, no rule for it", []string{"/vm/vm1 fritz"}, "fritz", "POST", "/foo/vm/vm1/kill", 200},
		{"VM, other namespace, no login", []string{"/vm/vm1 fritz"}, "", "POST", "/foo/vm/vm1/kill", denied},
		{"page, any namespace", []string{"/vms fritz"}, "", "GET", "/foo/vms", denied},

		// a namespace with the name of a route
		{"route name", []string{"/ jon", "/hosts fritz"}, "fritz", "POST", "/vm/vm1/kill?namespace=hosts", denied},
		{"route name, path form", []string{"/ jon", "/hosts fritz"}, "fritz", "GET", "/hosts/vms", denied},
		{"route name, rule for the namespace", []string{"/ jon", "/hosts/ fritz"}, "fritz", "GET", "/hosts/vms", 200},
		{"route name, rule for a folder route", []string{"/ jon", "/files/ fritz"}, "fritz", "POST", "/vm/vm1/kill?namespace=files", denied},
		{"route name, only the rule for the page", []string{"/hosts fritz"}, "", "GET", "/hosts/vms", denied},
		{"route name, no login", []string{"/vm/vm1 fritz"}, "", "POST", "/vm/vm1/kill?namespace=files", denied},
		{"route name, user of the page", []string{"/hosts fritz"}, "fritz", "GET", "/hosts/vms", denied},
		{"route name, user of the other page", []string{"/hosts fritz", "/vms jon"}, "jon", "GET", "/hosts/vms", denied},

		// the rule for a page refused each login for a namespace with a longer name
		{"start of a name", []string{"/hosts fritz"}, "fritz", "GET", "/hosts2/vms", 200},
		{"start of a name, query form", []string{"/hosts fritz"}, "fritz", "GET", "/vms?namespace=hosts2", 200},
		{"start of a name, no login", []string{"/hosts fritz"}, "", "GET", "/hosts2/vms", denied},
		{"start of a name, rule for the namespace", []string{"/hosts fritz", "/hosts2/ jon"}, "fritz", "GET", "/hosts2/vms", denied},
		{"start of a name, letter case", []string{"/hosts fritz", "/hosts2/vm/vm1 jon"}, "fritz", "GET", "/hosts2/vm/VM1/connect/", denied},
		{"start of a name, rule for the VM", []string{"/hosts fritz", "/vm/vm1 jon"}, "fritz", "POST", "/vm/vm1/kill?namespace=hosts2", denied},
		{"start of a name, user of the VM", []string{"/hosts fritz", "/vm/vm1 jon"}, "jon", "POST", "/vm/vm1/kill?namespace=hosts2", 200},
		{"start of a name, rule for the VM, letter case", []string{"/hosts fritz", "/vm/vm1 jon"}, "fritz", "GET", "/hosts2/vm/VM1/connect/", denied},
		{"start of a name, rule for the other page", []string{"/hosts fritz", "/vms jon"}, "fritz", "GET", "/hosts2/vms", denied},
		{"start of a name, rule for the other page, query form", []string{"/hosts fritz", "/vms jon"}, "fritz", "GET", "/vms?namespace=hosts2", denied},
		{"start of a name, user of the other page", []string{"/hosts fritz", "/vms jon"}, "jon", "GET", "/hosts2/vms", 200},

		// the console is the same in each namespace
		{"console", []string{"/ jon", "/foo/ fritz"}, "fritz", "GET", "/foo/console", denied},
		{"console, query form", []string{"/ jon", "/foo/ fritz"}, "fritz", "GET", "/console?namespace=foo", denied},
		{"console, websocket", []string{"/ jon", "/foo/ fritz"}, "fritz", "GET", "/foo/console/1/ws", denied},
		{"console, no login", []string{"/foo/ fritz"}, "", "GET", "/foo/console", denied},
		{"command", []string{"/ jon", "/foo/ fritz"}, "fritz", "POST", "/foo/command", denied},
		{"commands", []string{"/commands jon", "/foo/ fritz"}, "fritz", "POST", "/foo/commands", denied},
		{"command, user of both rules", []string{"/ jon", "/foo/ fritz"}, "jon", "POST", "/foo/command", invalid},
		{"command, only a rule for the namespace", []string{"/foo/ fritz"}, "fritz", "POST", "/foo/command", invalid},

		// minimega finds the VM VM1 for the name vm1, and the reverse
		{"VM, letter case", []string{"/vm/vm1/ fritz"}, "", "GET", "/vm/VM1/connect/", denied},
		{"VM, letter case, not the user", []string{"/vm/vm1/ fritz"}, "fritz", "POST", "/vm/VM1/kill", denied},
		{"VM, letter outside ASCII", []string{"/vm/kvm/ fritz"}, "", "GET", "/vm/%E2%84%AAvm/connect/", denied},
		{"VM, letter case of the rule", []string{"/vm/Web1 fritz"}, "", "GET", "/vm/web1/connect/", denied},
		{"VM in a namespace, letter case", []string{"/foo/vm/vm1/ fritz"}, "", "POST", "/foo/vm/VM1/kill", denied},
		{"VM in a namespace, letter case, rule for all VMs", []string{"/vm/ jon", "/foo/vm/vm1 fritz"}, "jon", "GET", "/foo/vm/VM1/connect/", denied},
		{"VM in a namespace, letter case, query form", []string{"/vm/ jon", "/foo/vm/vm1 fritz"}, "jon", "GET", "/vm/VM1/connect/?namespace=foo", denied},
		{"namespace, letter case", []string{"/Foo/ fritz"}, "", "GET", "/foo/vms", denied},
		{"namespace, letter case, rule for the page", []string{"/Foo/ fritz", "/vms jon"}, "jon", "GET", "/foo/vms", 200},
		{"namespace, .. element", []string{"/foo/ fritz"}, "", "GET", "/vms?namespace=x/../foo", denied},

		// the table of a file path had no rule
		{"files table, no login", []string{"/files/secret fritz"}, "", "GET", "/files.json?path=secret", denied},
		{"files table, .. element", []string{"/files/secret fritz"}, "", "GET", "/files.json?path=a/../secret", denied},
		{"files table, namespace", []string{"/foo/files/secret fritz"}, "", "GET", "/foo/files.json?path=secret", denied},
		{"files table, user of a namespace", []string{"/ jon", "/foo/files/pub/ fritz"}, "fritz", "GET", "/foo/files.json?path=pub/a", denied},
		{"files table, user", []string{"/ jon", "/files/pub/ fritz"}, "fritz", "GET", "/files.json?path=pub/a", 200},
		{"files table, other folder", []string{"/ jon", "/files/pub/ fritz"}, "fritz", "GET", "/files.json?path=pub/../b", denied},
		{"files table, rule for the table", []string{"/ jon", "/files.json fritz"}, "fritz", "GET", "/files.json?path=a", 200},
		{"files table, rule for all files", []string{"/ jon", "/files fritz"}, "fritz", "GET", "/files.json?path=a", 200},
		{"files table, rule for a folder", []string{"/files/secret/ fritz"}, "", "GET", "/files.json?path=secret", denied},
		{"files table, user of a folder", []string{"/ jon", "/files/secret/ fritz"}, "fritz", "GET", "/files.json?path=secret", 200},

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

		// minimega expands a pattern in the path of the table
		{"files table, ?", []string{"/files/secret fritz"}, "", "GET", "/files.json?path=secre%3F", invalid},
		{"files table, *", []string{"/files/secret fritz"}, "", "GET", "/files.json?path=*", invalid},
		{"files table, [", []string{"/files/secret fritz"}, "", "GET", "/files.json?path=%5Bs%5Decret", invalid},
		{"files table, backslash", []string{"/files/secret fritz"}, "", "GET", "/files.json?path=secre%5Ct", invalid},
		{"files table, * in a namespace", []string{"/foo/files/secret fritz"}, "", "GET", "/foo/files.json?path=*", invalid},
		{"files table, *, no rules", nil, "", "GET", "/files.json?path=*", 200},

		// an escaped slash hid the real path
		{"escaped .. element", []string{"/ jon", "/files/pub/ fritz"}, "fritz", "GET", "/files/pub%2F..%2Fsecret", invalid},
		{"escaped double slash", []string{"/files/secret fritz"}, "", "GET", "/files/%2Fsecret", invalid},
		{"escaped, no rules", nil, "", "GET", "/files/%2Fsecret", 200},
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

// With -namespace, a request has no namespace of its own.
func TestAuthNamespaceFlag(t *testing.T) {
	setFlag(t, f_namespace, "foo")
	newRoutes(t)
	setRules(t, "/ jon", "/bar/ fritz")
	fakeMinimega(t, vmTable)

	for user, status := range map[string]int{"jon": http.StatusOK, "fritz": http.StatusUnauthorized} {
		if w := do("GET", "/vms?namespace=bar", "", "user", user); w.Code != status {
			t.Errorf("user %q: GET /vms?namespace=bar = %v, want %v", user, w.Code, status)
		}
	}
}

// The mux does not clean the path of a CONNECT request.
func TestAuthConnectMethod(t *testing.T) {
	setFlag(t, f_namespace, "")
	newRoutes(t)
	setRules(t, "/files/secret fritz")
	fakeMinimega(t, vmTable)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	if _, err := conn.Write([]byte("CONNECT /files//secret HTTP/1.1\r\nHost: a\r\nConnection: close\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("CONNECT /files//secret = %v, want 400", resp.StatusCode)
	}
}

// TestAuthNamespaceForms checks two properties for random rules: the path form
// and the query form of a request need the same login, and a path that a rule
// covers is never open.
func TestAuthNamespaceForms(t *testing.T) {
	setFlag(t, f_namespace, "")
	newRoutes(t)
	setRules(t)

	served := false
	page := mustAuth(func(http.ResponseWriter, *http.Request) { served = true })

	oldList := listNamespacesFunc
	t.Cleanup(func() { listNamespacesFunc = oldList })
	listNamespacesFunc = func() ([]string, error) { return []string{"foo", "hosts", "hosts2"}, nil }

	// the real routes, with handlers that need no minimega
	mux = http.NewServeMux()
	mux.HandleFunc("/", mustAuth(indexHandler))
	for _, route := range []string{"/vms", "/hosts", "/files/", "/files.json", "/vm/", "/console"} {
		mux.HandleFunc(route, page)
	}

	rapid.Check(t, func(t *rapid.T) {
		paths := []string{"/vms", "/hosts", "/vm/a/kill", "/vm/ab/kill", "/files/x", "/files/x/y", "/files.json?path=x", "/console"}
		prefixes := []string{"/", "/vms", "/hosts", "/vm/", "/vm/a", "/vm/a/", "/files", "/files/x", "/console"}
		users := []string{"u1", "u2", "u3"}

		passwords = nil
		for range rapid.IntRange(0, 4).Draw(t, "rules") {
			path := rapid.SampledFrom([]string{"", "/foo", "/hosts"}).Draw(t, "rule namespace") + rapid.SampledFrom(prefixes).Draw(t, "rule path")
			passwords = append(passwords, PasswordEntry{Path: path, Username: rapid.SampledFrom(users).Draw(t, "rule user"), Password: testHash})
		}

		user := rapid.SampledFrom(append(users, "")).Draw(t, "user")
		p := rapid.SampledFrom(paths).Draw(t, "path")
		u, err := url.Parse(p)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		ns := rapid.SampledFrom([]string{"foo", "hosts", "hosts2"}).Draw(t, "namespace")
		q.Set("namespace", ns)
		u.RawQuery = q.Encode()

		get := func(target string) bool {
			served = false
			do("GET", target, "", "user", user)
			return served
		}

		pathForm, queryForm := get("/"+ns+p), get(u.String())
		if pathForm != queryForm {
			t.Fatalf("user %q: /%v%v served = %v, %v served = %v", user, ns, p, pathForm, u, queryForm)
		}

		if user == "" && queryForm {
			for _, rule := range passwords {
				if strings.HasPrefix("/"+ns+p, rule.Path) || strings.HasPrefix(p, rule.Path) {
					t.Fatalf("rule %v covers /%v%v, but it needs no login", rule.Path, ns, p)
				}
			}
		}
	})
}

// FuzzAuthFiles checks that no URL gets a protected folder from minimega without a
// login.
func FuzzAuthFiles(f *testing.F) {
	for _, target := range []string{
		"/files/secret", "/files/%2Fsecret", "/files/a%2F..%2Fsecret/b", "/files//secret", "/files/open",
		"/files.json?path=secret", "/foo/files.json?path=./secret", "/files/secret?namespace=foo", "/%66iles/%73ecret",
	} {
		f.Add(target)
	}

	setFlag(f, f_namespace, "")
	newRoutes(f)
	setRules(f, "/files/secret fritz")
	mm := fakeMinimega(f, vmTable)

	f.Fuzz(func(t *testing.T, target string) {
		u, err := url.ParseRequestURI(target)
		if err != nil {
			t.Skip("not a URL")
		}
		registerPatterns()

		r := httptest.NewRequest("GET", "/", nil)
		r.URL = u
		mux.ServeHTTP(httptest.NewRecorder(), r)

		for _, line := range mm.take() {
			if !strings.Contains(line, " file ") {
				continue
			}
			cmd, err := minicli.Compile(line)
			if err != nil {
				t.Fatalf("minicli refuses %q: %v", line, err)
			}
			for cmd.Subcommand != nil {
				cmd = cmd.Subcommand
			}
			if p := cleanPath(cmd.StringArgs["path"]); p == "/secret" || strings.HasPrefix(p, "/secret/") {
				t.Errorf("%q sends %q with no login", target, line)
			}
		}
	})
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
