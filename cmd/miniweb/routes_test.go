// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
)

// setFlag sets a string flag for the duration of the test.
func setFlag(t testing.TB, flag *string, value string) {
	t.Helper()

	old := *flag
	*flag = value
	t.Cleanup(func() { *flag = old })
}

// newRoutes gives the test a mux of its own with the routes of main, which serve
// the web files of the repository.
func newRoutes(t testing.TB) {
	t.Helper()

	old := mux
	mux = http.NewServeMux()
	t.Cleanup(func() { mux = old })

	if *f_root == defaultRoot {
		setFlag(t, f_root, "../../web")
	}
	if err := registerRoutes(); err != nil {
		t.Fatal(err)
	}
}

// do sends a request to the routes. header has names and values in turn. The
// name "user" sets a login with the password "pw".
func do(method, target, body string, header ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	for i := 0; i < len(header); i += 2 {
		if header[i] == "user" {
			if header[i+1] != "" {
				r.SetBasicAuth(header[i+1], "pw")
			}
			continue
		}
		r.Header.Set(header[i], header[i+1])
	}

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

var form = []string{"Content-Type", "application/x-www-form-urlencoded"}

// vmTable answers "vm info" with one KVM VM.
func vmTable(cmd string) []miniclient.Response {
	switch {
	case strings.HasSuffix(cmd, "false namespace"):
		return table([]string{"namespace"}, []string{"minimega"}, []string{"foo"}, []string{"hosts"}, []string{"files"})
	case strings.HasSuffix(cmd, "vm info"):
		return table([]string{"name", "type"}, []string{"vm1", "kvm"})
	}
	return text("done")
}

// A null in the list of commands ended the request with a panic.
func TestCommandsNull(t *testing.T) {
	setFlag(t, f_console, "/bin/true")
	setFlag(t, f_namespace, "")
	newRoutes(t)
	f := fakeMinimega(t, vmTable)

	if w := do("POST", "/commands", `[null, {"command":"a"}]`); w.Code != http.StatusOK {
		t.Errorf("POST /commands = %v %q, want 200", w.Code, w.Body.String())
	}
	if diff := cmp.Diff([]string{".record false a"}, f.take()); diff != "" {
		t.Errorf("commands (-want +got):\n%v", diff)
	}
}

// An unreachable minimega gave 200 with an empty list, or a redirect for a VM
// that did not launch.
func TestRoutesNoMinimega(t *testing.T) {
	setFlag(t, f_console, "/bin/true")
	setFlag(t, f_namespace, "")
	newRoutes(t)

	check := func(t *testing.T) {
		for _, tc := range []struct{ method, target, body string }{
			{"GET", "/vms/info.json", ""},
			{"GET", "/vms/top.json", ""},
			{"GET", "/hosts.json", ""},
			{"GET", "/files.json", ""},
			{"GET", "/files/a", ""},
			{"GET", "/vms/new", ""},
			{"POST", "/vms/new", "name=a&kind=kvm&config=c"},
			{"POST", "/vm/vm1/kill", ""},
			{"POST", "/command", `{"command":"vm info"}`},
			{"POST", "/commands", `[{"command":"vm info"}]`},
		} {
			w := do(tc.method, tc.target, tc.body, form...)
			if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "no response from minimega") {
				t.Errorf("%v %v = %v %q, want 502", tc.method, tc.target, w.Code, w.Body.String())
			}
		}
	}

	t.Run("no socket", func(t *testing.T) {
		useMinimega(t, nil)
		check(t)
	})
	t.Run("ends during a command", func(t *testing.T) {
		fakeMinimega(t, func(string) []miniclient.Response {
			r := text("part")
			r[0].More = true
			return r
		})
		check(t)
	})
}
