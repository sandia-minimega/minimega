// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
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
		return table([]string{"namespace"}, []string{"minimega"}, []string{"foo"}, []string{"hosts"}, []string{"hosts2"}, []string{"files"})
	case strings.HasSuffix(cmd, "vm info"):
		return table([]string{"name", "type"}, []string{"vm1", "kvm"})
	}
	return text("done")
}

// TestRouteCommands checks the commands that each route sends to minimega.
func TestRouteCommands(t *testing.T) {
	setFlag(t, f_console, "/bin/true")
	setFlag(t, f_namespace, "")
	newRoutes(t)
	f := fakeMinimega(t, func(cmd string) []miniclient.Response {
		switch {
		case strings.HasSuffix(cmd, "file list \"a\u00a0f\""):
			return table([]string{"dir", "name"}, []string{"", "a\u00a0f"})
		case strings.HasSuffix(cmd, ".filter name=\"a\u00a0d\" vm info"):
			return table([]string{"name", "type"}, []string{"a\u00a0d", "android"})
		case strings.HasSuffix(cmd, ".filter name=\"a\u00a0b\" vm info"):
			return table([]string{"name", "type"}, []string{"a\u00a0b", "kvm"})
		}
		return vmTable(cmd)
	})

	const lookup = ".record false .preprocess false namespace"
	info := `.columns "name","type" .filter name="vm1" vm info`

	for _, tc := range []struct {
		method, target, body string
		header               []string
		status               int
		cmds                 []string
	}{
		{"GET", "/vms/info.json", "", nil, 200, []string{".record false .preprocess false .filter state!=error .filter state!=quit vm info"}},
		{"GET", "/vms/top.json", "", nil, 200, []string{".record false .preprocess false vm top"}},
		{"GET", "/hosts.json", "", nil, 200, []string{".record false .preprocess false host"}},
		{"GET", "/vlans.json", "", nil, 200, []string{".record false .preprocess false vlans"}},
		{"GET", "/namespaces.json", "", nil, 200, []string{".record false .preprocess false namespace"}},
		{"GET", "/files.json?path=a%22b", "", nil, 200, []string{`.record false .preprocess false ns run file list "a\"b"`}},
		{"GET", "/files/a%20b/", "", nil, 200, []string{`.record false .preprocess false ns run file list "a b/"`}},
		{"GET", "/foo/vlans.json", "", nil, 200, []string{lookup, `.record false .preprocess false namespace "foo" vlans`}},
		{"GET", "/vms/new", "", nil, 200, []string{".record false .preprocess false vm config restore"}},
		{"POST", "/vms/new", "name=a+b&kind=kvm&config=c", form, 302, []string{`.record false .preprocess false vm launch "kvm" "a b" "c"`}},
		{"POST", "/foo/vms/new", "name=a&kind=kvm&config=c", form, 302, []string{lookup, `.record false .preprocess false namespace "foo" vm launch "kvm" "a" "c"`}},
		{"POST", "/vm/vm1/start", "", nil, 200, []string{`.record false .preprocess false vm start "vm1"`}},
		{"POST", "/foo/vm/vm1/kill", "", nil, 200, []string{lookup, `.record false .preprocess false namespace "foo" vm kill "vm1"`}},
		{"GET", "/vm/vm1/screenshot.png?size=20", "", nil, 404, []string{".record false .preprocess false " + info, `.record false .preprocess false vm screenshot "vm1" file /dev/null 20`}},
		// minimega must not replace the parts of a request: al${X}l was the VM "all", and
		// it stored the file behind a URL
		{"POST", "/vm/al%24%7BX%7Dl/kill", "", nil, 200, []string{`.record false .preprocess false vm kill "al${X}l"`}},
		{"GET", "/files.json?path=http://h/a", "", nil, 200, []string{`.record false .preprocess false ns run file list "http://h/a"`}},
		{"GET", "/vm/vm1/screenshot.png?size=http://h/a", "", nil, 404, []string{".record false .preprocess false " + info, `.record false .preprocess false vm screenshot "vm1" file /dev/null`}},
		{"POST", "/command", `{"command":"vm info","columns":["name"],"filters":["state=building"]}`, nil, 200, []string{`.record false .columns "name" .filter state=building vm info`}},
		{"POST", "/commands?namespace=foo", `[{"command":"a"},{},{"command":"b"}]`, nil, 200, []string{lookup, `.record false namespace "foo" a`, `.record false namespace "foo" b`}},

		// %q writes \u00a0 for this space, which minicli does not read
		{"GET", "/files.json?path=a%C2%A0b", "", nil, 200, []string{".record false .preprocess false ns run file list \"a\u00a0b\""}},
		{"GET", "/files/a%C2%A0f", "", nil, 500, []string{".record false .preprocess false ns run file list \"a\u00a0f\"", ".record false .preprocess false file stream \"a\u00a0f\""}},
		{"POST", "/vms/new", "name=a%C2%A0b&kind=k%C2%A0&config=c%C2%A0", form, 302, []string{".record false .preprocess false vm launch \"k\u00a0\" \"a\u00a0b\" \"c\u00a0\""}},
		{"POST", "/vm/a%C2%A0b/kill", "", nil, 200, []string{".record false .preprocess false vm kill \"a\u00a0b\""}},
		{"GET", "/vm/a%C2%A0b/connect/", "", nil, 404, []string{`.record false .preprocess false .columns "name","host","type","vnc_port","console_port" ` + ".filter name=\"a\u00a0b\" vm info"}},
		{"GET", "/vm/a%C2%A0b/screenshot.png?size=20", "", nil, 404, []string{".record false .preprocess false .columns \"name\",\"type\" .filter name=\"a\u00a0b\" vm info", ".record false .preprocess false vm screenshot \"a\u00a0b\" file /dev/null 20"}},
		{"GET", "/vm/a%C2%A0d/android/api/v1/emulator/status", "", nil, 502, []string{".record false .preprocess false .columns \"name\",\"type\" .filter name=\"a\u00a0d\" vm info", ".record false .preprocess false .columns \"name\",\"host\",\"type\",\"android_grpc_port\" .filter name=\"a\u00a0d\" vm info"}},

		// refused, with no command
		{"PUT", "/vms/new", "", nil, 405, nil},
		{"GET", "/command", "", nil, 405, nil},
		{"POST", "/command", "{", nil, 400, nil},
		{"POST", "/command", "{}", nil, 400, nil},
		{"GET", "/commands", "", nil, 405, nil},
		{"POST", "/commands", "{", nil, 400, nil},
		{"POST", "/vm/vm1/reboot", "", nil, 404, nil},
		{"POST", "/vm/vm1/start/now", "", nil, 404, nil},
		{"GET", "/vm/vm1/screenshot.png/x", "", nil, 404, nil},
		{"GET", "/vm/vm1/connect/ws/x", "", nil, 404, nil},
	} {
		w := do(tc.method, tc.target, tc.body, tc.header...)
		if w.Code != tc.status {
			t.Errorf("%v %v = %v %q, want %v", tc.method, tc.target, w.Code, w.Body.String(), tc.status)
		}
		if diff := cmp.Diff(tc.cmds, f.take()); diff != "" {
			t.Errorf("%v %v: commands (-want +got):\n%v", tc.method, tc.target, diff)
		}
	}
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

// TestPages renders each page with the templates of the repository.
func TestPages(t *testing.T) {
	setFlag(t, f_namespace, "")
	newRoutes(t)
	fakeMinimega(t, func(cmd string) []miniclient.Response {
		if strings.HasSuffix(cmd, "vm config restore") {
			return text("one\ntwo\n")
		}
		return vmTable(cmd)
	})

	// graph.js uses functions of glue.js
	if body := do("GET", "/graph", "").Body.String(); !strings.Contains(body, `src="/js/glue.js"`) {
		t.Error("/graph does not load glue.js")
	}

	for _, page := range []string{"/vms", "/hosts", "/vlans", "/graph", "/tilevnc", "/minibuilder", "/namespaces", "/files/", "/vms/new"} {
		w := do("GET", page, "")
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "<title>minimega</title>") || !strings.Contains(w.Body.String(), "</html>") {
			t.Errorf("GET %v = %v, %d bytes, want the complete page", page, w.Code, w.Body.Len())
		}
	}

	body := do("GET", "/vms/new", "").Body.String()
	for _, want := range []string{`<option value="one">`, `<option value="two">`} {
		if !strings.Contains(body, want) {
			t.Errorf("/vms/new has no %v", want)
		}
	}
	if strings.Contains(body, `<option value="">`) {
		t.Error("/vms/new has an empty config")
	}

	if w := do("GET", "/css/minimega.css", ""); w.Code != http.StatusOK {
		t.Errorf("GET a web file = %v, want 200", w.Code)
	}
}

// TestRoutesDisabled checks the routes that need or lose a flag.
func TestRoutesDisabled(t *testing.T) {
	setFlag(t, f_console, "")
	setFlag(t, f_namespace, "foo")
	newRoutes(t)
	f := fakeMinimega(t, vmTable)

	for _, path := range []string{"/console", "/command", "/commands", "/namespaces"} {
		if w := do("POST", path, "{}"); w.Code != http.StatusNotImplemented {
			t.Errorf("POST %v = %v, want 501", path, w.Code)
		}
	}
	if w := do("GET", "/bar/vms", ""); w.Code != http.StatusNotFound {
		t.Errorf("GET /bar/vms with -namespace = %v, want 404", w.Code)
	}
	if cmds := f.take(); cmds != nil {
		t.Errorf("commands = %q, want none", cmds)
	}

	do("GET", "/vlans.json?namespace=bar", "")
	if diff := cmp.Diff([]string{`.record false .preprocess false namespace "foo" vlans`}, f.take()); diff != "" {
		t.Errorf("commands with -namespace (-want +got):\n%v", diff)
	}
}

func TestRegisterRoutesNoRoot(t *testing.T) {
	setFlag(t, f_root, filepath.Join(t.TempDir(), "missing"))

	if err := registerRoutes(); !os.IsNotExist(err) {
		t.Errorf("registerRoutes() = %v, want not exist", err)
	}
}

// Bug: "namespace x" with only a comment after it selected x for all clients of
// minimega.
func TestCommandComment(t *testing.T) {
	setFlag(t, f_console, "/bin/true")
	setFlag(t, f_namespace, "")
	newRoutes(t)
	f := fakeMinimega(t, vmTable)

	for _, text := range []string{"", "  ", "# a", "  # a"} {
		if w := do("POST", "/command?namespace=foo", fmt.Sprintf(`{"command":%q}`, text)); w.Code != http.StatusBadRequest {
			t.Errorf("POST /command with %q = %v %q, want 400", text, w.Code, w.Body.String())
		}
		if w := do("POST", "/commands?namespace=foo", fmt.Sprintf(`[{"command":%q}, {"command":"a # b"}]`, text)); w.Code != http.StatusOK {
			t.Errorf("POST /commands with %q = %v %q, want 200", text, w.Code, w.Body.String())
		}
		got := slices.DeleteFunc(f.take(), func(c string) bool { return !strings.Contains(c, `"foo"`) })
		if diff := cmp.Diff([]string{`.record false namespace "foo" a # b`}, got); diff != "" {
			t.Errorf("commands for %q (-want +got):\n%v", text, diff)
		}
	}
}

// An unreachable minimega gave 200 with an empty list, or a redirect for a VM
// that did not launch.
func TestRoutesNoMinimega(t *testing.T) {
	setFlag(t, f_console, "/bin/true")
	setFlag(t, f_namespace, "")
	newRoutes(t)

	check := func(t *testing.T) {
		const none = "no response from minimega\n"
		for _, tc := range []struct{ method, target, body, want string }{
			{"GET", "/vms/info.json", "", none},
			{"GET", "/vms/top.json", "", none},
			{"GET", "/hosts.json", "", none},
			{"GET", "/files.json", "", none},
			{"GET", "/files/a", "", none},
			{"GET", "/vms/new", "", none},
			{"POST", "/vms/new", "name=a&kind=kvm&config=c", none},
			{"POST", "/vm/vm1/kill", "", none},
			{"POST", "/command", `{"command":"vm info"}`, none},
			{"POST", "/commands", `[{"command":"vm info"}]`, "vm info: " + none},
		} {
			w := do(tc.method, tc.target, tc.body, form...)
			if w.Code != http.StatusBadGateway || w.Body.String() != tc.want {
				t.Errorf("%v %v = %v %q, want 502 %q", tc.method, tc.target, w.Code, w.Body.String(), tc.want)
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

// An error from minimega for "vm launch" is an error of the request.
func TestNewVMError(t *testing.T) {
	setFlag(t, f_namespace, "")
	newRoutes(t)
	fakeMinimega(t, func(string) []miniclient.Response { return failure("no such config") })

	w := do("POST", "/vms/new", "name=a&kind=kvm&config=c", form...)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "no such config") {
		t.Errorf("POST /vms/new = %v %q, want 400 with the error", w.Code, w.Body.String())
	}
}

// "vm kill" also takes all VMs, an ID, a list, and a range.
func TestVMControlTarget(t *testing.T) {
	setFlag(t, f_namespace, "")
	newRoutes(t)
	f := fakeMinimega(t, vmTable)

	for _, name := range []string{"all", "12", "+12", "a,b", "a[1-3]", "a,"} {
		for _, action := range []string{"start", "stop", "kill"} {
			w := do("POST", "/vm/"+name+"/"+action, "")
			if w.Code != http.StatusBadRequest || strings.TrimSpace(w.Body.String()) != "vm not found: "+name {
				t.Errorf("POST /vm/%v/%v = %v %q, want 400 vm not found", name, action, w.Code, w.Body.String())
			}
		}
	}
	// the mux leaves an escaped slash, so the name can be empty
	if w := do("POST", "/vm/%2Fkill", ""); w.Code != http.StatusBadRequest || w.Body.String() != "vm not found: \n" {
		t.Errorf("POST /vm/%%2Fkill = %v %q, want 400 vm not found", w.Code, w.Body.String())
	}
	if cmds := f.take(); cmds != nil {
		t.Errorf("commands = %q, want none", cmds)
	}
}

// The filter of minimega ignores letter case, so a URL for one VM opened the screen
// of the other one.
func TestVMNameCase(t *testing.T) {
	setFlag(t, f_namespace, "")
	newRoutes(t)
	f := fakeMinimega(t, func(cmd string) []miniclient.Response {
		if !strings.HasSuffix(cmd, "vm info") {
			return text("done")
		}
		resp := table([]string{"name", "type", "vnc_port", "console_port", "android_grpc_port"},
			[]string{"Web", "android", "0", "0", "1"}, []string{"web", "container", "0", "1", ""})
		resp[0].Resp[0].Host = "h"
		return resp
	})

	for _, tc := range [][2]string{{"Web", "Android"}, {"web", "xterm"}} {
		if w := do("GET", "/vm/"+tc[0]+"/connect/", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), tc[1]) {
			t.Errorf("page of %v = %v, want the %v page", tc[0], w.Code, tc[1])
		}
	}
	for _, name := range []string{"WEB", "wEb"} {
		if w := do("GET", "/vm/"+name+"/connect/", ""); w.Code != http.StatusNotFound {
			t.Errorf("page of %v = %v, want 404", name, w.Code)
		}
	}

	r := httptest.NewRequest("GET", "/", nil)
	for name, want := range map[string]string{"Web": "android", "web": "container", "WEB": ""} {
		if typ, ok := vmTypeForName(r, name); typ != want || ok != (want != "") {
			t.Errorf("type of %v = %q, %v, want %q", name, typ, ok, want)
		}
	}
	if _, port, err := resolveAndroidGRPCDefault(r, "Web"); port != 1 || err != nil {
		t.Errorf("gRPC port of Web = %v, %v, want 1", port, err)
	}
	if _, _, err := resolveAndroidGRPCDefault(r, "web"); err == nil || err.Error() != "VM web is not an Android VM" {
		t.Errorf("gRPC port of web: %v, want an error", err)
	}
	f.take()
}

func TestVMControlError(t *testing.T) {
	setFlag(t, f_namespace, "")
	newRoutes(t)
	fakeMinimega(t, func(string) []miniclient.Response { return failure("VM state error: vm1") })

	w := do("POST", "/vm/vm1/start", "")
	if got := strings.TrimSpace(w.Body.String()); w.Code != http.StatusBadRequest || got != "Error (h): VM state error: vm1" {
		t.Errorf("POST /vm/vm1/start = %v %q, want 400 with the error", w.Code, got)
	}
}

// A template error after a part of the page gave 200 with that part.
func TestTemplateError(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "templates", "dir.tmpl"), 0755); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"_layout.tmpl": `{{define "layout"}}start {{template "content" .}} end{{end}}`,
		"vms.tmpl":     `{{define "content"}}{{index . 5}}{{end}}`,
		"hosts.tmpl":   `{{define "content"}}{{`,
	} {
		if err := os.WriteFile(filepath.Join(root, "templates", name), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	setFlag(t, f_root, root)
	setFlag(t, f_namespace, "")
	newRoutes(t)

	for _, page := range []string{"/vms", "/hosts"} {
		w := do("GET", page, "")
		if got := w.Body.String(); w.Code != http.StatusInternalServerError || got != "Internal Server Error\n" {
			t.Errorf("GET %v = %v %q, want 500", page, w.Code, got)
		}
	}
	if w := do("GET", "/vlans", ""); w.Code != http.StatusNotFound {
		t.Errorf("GET a page with no template = %v, want 404", w.Code)
	}

	w := httptest.NewRecorder()
	renderTemplate(w, httptest.NewRequest("GET", "/dir", nil), "dir.tmpl", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("a directory as a template = %v, want 404", w.Code)
	}
}

func TestMinibuilderSave(t *testing.T) {
	setFlag(t, f_namespace, "")
	newRoutes(t)

	for _, tc := range []struct {
		body        string
		status      int
		disposition string
		want        string
	}{
		{"filename=net.xml&xml=%253Ca%253E", 200, `attachment; filename="net.xml"; filename*=UTF-8''net.xml`, "<a>"},
		{"xml=a", 200, `attachment; filename="export"; filename*=UTF-8''export`, "a"},
		// the web UI escapes the name two times
		{"filename=my%2520net&xml=a", 200, `attachment; filename="my%20net"; filename*=UTF-8''my%20net`, "a"},
		// a quote ended the name, and the rest was a new parameter
		{"filename=a%22%3B+b%3D%22c%5C&xml=a", 200, `attachment; filename="a\"; b=\"c\\"; filename*=UTF-8''a%22%3B%20b=%22c%5C`, "a"},
		{"filename=100%25&xml=a", 200, `attachment; filename="100%"; filename*=UTF-8''100%25`, "a"},
		// xml with one level of escapes gave 200 and an empty file
		{"filename=a&xml=width%3D100%25", 400, "", "unable to decode the xml parameter: invalid URL escape \"%\"\n"},
	} {
		w := do("POST", "/minibuilder/save", tc.body, form...)
		if got := w.Body.String(); w.Code != tc.status || got != tc.want {
			t.Errorf("%v: %v %q, want %v %q", tc.body, w.Code, got, tc.status, tc.want)
		}
		if got := w.Header().Get("Content-Disposition"); got != tc.disposition {
			t.Errorf("%v: Content-Disposition = %v, want %v", tc.body, got, tc.disposition)
		}
	}
}

// fileMinimega answers the commands for one file, a b.txt, with parts of it.
func fileMinimega(t *testing.T, parts ...miniclient.Response) {
	fakeMinimega(t, func(cmd string) []miniclient.Response {
		if strings.Contains(cmd, "file list") {
			return table([]string{"dir", "name", "size"}, []string{"", "d/a b.txt", "6"})
		}
		if cmd != `.record false .preprocess false file stream "d/a b.txt"` {
			t.Errorf("command = %v", cmd)
		}
		return parts
	})
}

func part(data any, more bool) miniclient.Response {
	r := text("")[0]
	r.Resp[0].Data, r.More = data, more
	return r
}

func TestDownload(t *testing.T) {
	setFlag(t, f_namespace, "")
	newRoutes(t)

	t.Run("two parts", func(t *testing.T) {
		fileMinimega(t, part([]byte("abc"), true), part([]byte("def"), false))

		w := do("GET", "/files/d/a%20b.txt", "")
		if w.Code != http.StatusOK || w.Body.String() != "abcdef" {
			t.Errorf("download = %v %q, want abcdef", w.Code, w.Body.String())
		}
		// without the quotes, a browser saved the file as "a"
		if got, want := w.Header().Get("Content-Disposition"), `attachment; filename="a b.txt"`; got != want {
			t.Errorf("Content-Disposition = %v, want %v", got, want)
		}
	})
	t.Run("empty file", func(t *testing.T) {
		fileMinimega(t, miniclient.Response{})

		w := do("GET", "/files/d/a%20b.txt", "")
		if w.Code != http.StatusOK || w.Body.Len() != 0 || w.Header().Get("Content-Disposition") == "" {
			t.Errorf("download = %v %q %v, want an empty attachment", w.Code, w.Body.String(), w.Header())
		}
	})
}

// A download that failed gave 200, with an empty file or a part of the file.
func TestDownloadError(t *testing.T) {
	setFlag(t, f_namespace, "")
	newRoutes(t)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}

	for _, tc := range []struct {
		name   string
		parts  []miniclient.Response
		status int
		body   string
	}{
		{"error", failure("file not found"), 500, "file not found\n"},
		// without drain, the goroutine of run does not end, and goleak finds it
		{"error, then a response", append([]miniclient.Response{{Resp: minicli.Responses{{Error: "boom"}}, More: true}}, text("ok")...), 500, "boom\n"},
		{"disconnect", nil, 502, "no response from minimega\n"},
		{"wrong type", []miniclient.Response{part(1, false)}, 500, "unexpected data type: float64\n"},
		{"error after a part", append([]miniclient.Response{part([]byte("abc"), true)}, failure("boom")...), 200, ""},
		{"disconnect after a part", []miniclient.Response{part([]byte("abc"), true)}, 200, ""},
		{"not base64", []miniclient.Response{part("!", false)}, 200, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fileMinimega(t, tc.parts...)

			resp, err := client.Get(srv.URL + "/files/d/a%20b.txt")
			if err != nil {
				// the server closed the connection before it sent the headers
				if tc.status != 200 {
					t.Error(err)
				}
				return
			}
			defer resp.Body.Close()

			body, err := io.ReadAll(resp.Body)
			if tc.status == 200 {
				if err == nil {
					t.Errorf("a part of the file is a complete response: %q", body)
				}
				return
			}
			if err != nil || resp.StatusCode != tc.status || string(body) != tc.body {
				t.Errorf("download = %v %q %v, want %v %q", resp.StatusCode, body, err, tc.status, tc.body)
			}
			if d := resp.Header.Get("Content-Disposition"); d != "" {
				t.Errorf("Content-Disposition = %v for an error", d)
			}
		})
	}
}
