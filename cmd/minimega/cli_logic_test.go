// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/peterh/liner"

	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// cliTNamespace registers a new namespace that has only this host.
func cliTNamespace(t *testing.T, name string) *Namespace {
	t.Helper()

	setTestHostname()
	ns := &Namespace{Name: name, Hosts: map[string]bool{hostname: true}, Bridges: map[string]uint32{}}
	addTestNamespace(t, ns)

	return ns
}

// cliTMesh sets meshageNode to a node with no peers. The restore takes
// meshageCommandLock, because meshageSend reads meshageNode under it.
func cliTMesh(t *testing.T) {
	t.Helper()

	old := meshageNode
	meshageNode = &meshage.Node{}
	t.Cleanup(func() {
		meshageCommandLock.Lock()
		defer meshageCommandLock.Unlock()

		meshageNode = old
	})
}

// cliTFiles gives the test an empty files folder and an iom with no files. It
// returns the folder.
func cliTFiles(t *testing.T) string {
	t.Helper()

	useEmptyMesh(t)

	old := *f_iomBase
	*f_iomBase = t.TempDir()
	t.Cleanup(func() { *f_iomBase = old })

	return *f_iomBase
}

// cliTWrite writes a file and returns its path.
func cliTWrite(t *testing.T, dir, name, data string) string {
	t.Helper()

	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}

	return path
}

// cliTRead writes script to f.mm in a new folder and runs "read" on it.
func cliTRead(t *testing.T, ns *Namespace, script string) minicli.Responses {
	t.Helper()

	return runCmd(t, ns, "read "+cliTWrite(t, t.TempDir(), "f.mm", script))
}

// cliTFlat returns the response and the error of each response as "response|error".
func cliTFlat(resps minicli.Responses) []string {
	var res []string
	for _, r := range resps {
		res = append(res, r.Response+"|"+r.Error)
	}

	return res
}

// cliTFresh gives the test its own namespaces, VLANs, and base folder, a mesh
// with no peers, and an empty files folder. It destroys each namespace that a
// command makes. Handmade namespaces must be added after it.
func cliTFresh(t *testing.T) {
	t.Helper()

	cliTFiles(t)
	setupClearVLANsBlacklist(t)
	cliTMesh(t)
	t.Cleanup(func() {
		if err := DestroyNamespace(Wildcard); err != nil {
			t.Error(err)
		}
	})
}

// cliTParallel calls each of fns with 0 to n-1, each call in its own
// goroutine, and waits for all of them.
func cliTParallel(n int, fns ...func(i int)) {
	var wg sync.WaitGroup
	for i := range n {
		for _, fn := range fns {
			wg.Add(1)
			go func() {
				defer wg.Done()
				fn(i)
			}()
		}
	}
	wg.Wait()
}

// cliTActive makes ns the active namespace until the test ends.
func cliTActive(t *testing.T, ns *Namespace) {
	t.Helper()

	set := func(name string) string {
		namespaceLock.Lock()
		defer namespaceLock.Unlock()

		old := namespace
		namespace = name

		return old
	}

	old := set(ns.Name)
	t.Cleanup(func() { set(old) })
}

// cliTLog returns the count of messages at WARN and above that contain text.
func cliTLog(t *testing.T) (count func(text string) int) {
	t.Helper()

	ring := log.NewRing(256)
	log.AddLogRing(t.Name(), ring, log.WARN)
	t.Cleanup(func() { log.DelLogger(t.Name()) })

	return func(text string) int {
		n := 0
		for _, l := range ring.Dump() {
			if strings.Contains(l, text) {
				n++
			}
		}

		return n
	}
}

// cliTPrompter is a prompter that gives each input in turn, a string or an
// error, and then io.EOF.
type cliTPrompter struct {
	inputs   []any
	onPrompt func() // called in each Prompt, when it is not nil

	prompts   []string
	history   []string
	completer liner.Completer
}

func (p *cliTPrompter) Prompt(s string) (string, error) {
	p.prompts = append(p.prompts, s)
	if p.onPrompt != nil {
		p.onPrompt()
	}

	if len(p.prompts) > len(p.inputs) {
		return "", io.EOF
	}

	switch v := p.inputs[len(p.prompts)-1].(type) {
	case error:
		return "", v
	default:
		return v.(string), nil
	}
}

func (p *cliTPrompter) AppendHistory(s string)               { p.history = append(p.history, s) }
func (p *cliTPrompter) SetCtrlCAborts(bool)                  {}
func (p *cliTPrompter) SetTabCompletionStyle(liner.TabStyle) {}
func (p *cliTPrompter) SetCompleter(c liner.Completer)       { p.completer = c }

// A stdin that cannot be read, as nohup gives, made cliLocal use a full core.
func TestCLILocalReadError(t *testing.T) {
	cliTActive(t, cliTNamespace(t, "cli-local-read-error"))
	logged := cliTLog(t)

	old := promptRetryDelay
	promptRetryDelay = 50 * time.Millisecond
	t.Cleanup(func() { promptRetryDelay = old })

	err := errors.New("bad file descriptor")
	p := &cliTPrompter{inputs: []any{err, err}}

	start := time.Now()
	cliLocal(p)
	if d := time.Since(start); d < 2*promptRetryDelay {
		t.Errorf("cliLocal took %v for two errors, want %v or longer", d, 2*promptRetryDelay)
	}

	if len(p.prompts) != 3 {
		t.Errorf("cliLocal prompted %d times, want 3", len(p.prompts))
	}
	if n := logged("bad file descriptor"); n != 1 {
		t.Errorf("the error was logged %d times, want 1", n)
	}
}

// cliTTar writes an archive with the given entries and returns its path. A
// name with a slash at the end is a folder, a name with "=>" is a hard link,
// and each other name is a file that contains its name.
func cliTTar(t *testing.T, dir, name string, entries ...string) string {
	t.Helper()

	testenv.RequireCommands(t, "tar")

	var b strings.Builder
	w := tar.NewWriter(&b)
	for _, e := range entries {
		h := &tar.Header{Name: e, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(e))}
		if strings.HasSuffix(e, "/") {
			h = &tar.Header{Name: e, Typeflag: tar.TypeDir, Mode: 0o755}
		} else if link, dst, ok := strings.Cut(e, "=>"); ok {
			h = &tar.Header{Name: link, Linkname: dst, Typeflag: tar.TypeLink}
		}

		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := io.WriteString(w, e); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	return cliTWrite(t, dir, name, b.String())
}

// cliTDir returns the names of the entries of dir.
func cliTDir(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	var res []string
	for _, e := range entries {
		res = append(res, e.Name())
	}

	return res
}

// "tar:" with an absolute path always failed.
func TestCLIPreprocessTarAbsolutePath(t *testing.T) {
	cliTFiles(t)
	dir := t.TempDir()
	path := cliTTar(t, dir, "abs.tar", "top/", "top/x")

	got, err := cliPreprocess("tar:" + path)
	if want := filepath.Join(dir, "top"); err != nil || got != want {
		t.Fatalf("got %q, %v; want %q", got, err, want)
	}
	if b, err := os.ReadFile(filepath.Join(got, "x")); err != nil || string(b) != "top/x" {
		t.Errorf("extracted file = %q, %v; want %q", b, err, "top/x")
	}
}

// An archive made with "tar -C dir -cf a.tar ." gave the full files folder,
// with no error and no extraction.
func TestCLIPreprocessTarDot(t *testing.T) {
	base := cliTFiles(t)
	cliTTar(t, base, "a.tar", "./", "./x")

	got, err := cliPreprocess("tar:a.tar")
	wantErr(t, err, "unable to handle tar without a single top-level directory")
	if got != "tar:a.tar" {
		t.Errorf("got %q, want the input", got)
	}
	if diff := cmp.Diff([]string{"a.tar"}, cliTDir(t, base)); diff != "" {
		t.Errorf("files (-want +got):\n%s", diff)
	}
}

// A failed extraction left a partial folder, which the next use returned with
// no error.
func TestCLIPreprocessTarFailedExtraction(t *testing.T) {
	base := cliTFiles(t)
	cliTTar(t, base, "a.tar", "top/", "top/l=>top/none")

	for i := range 2 {
		if got, err := cliPreprocess("tar:a.tar"); err == nil {
			t.Errorf("call %d: got %q, want an error", i, got)
		}
		if diff := cmp.Diff([]string{"a.tar"}, cliTDir(t, base)); diff != "" {
			t.Errorf("call %d: files (-want +got):\n%s", i, diff)
		}
	}
}

// The listing of tar escaped a name that is not ASCII in the C locale, and a
// backslash in each locale, so minimega did not find the extracted folder.
func TestCLIPreprocessTarEscapedName(t *testing.T) {
	t.Setenv("LC_ALL", "C")

	for _, top := range []string{"t\u00e9p", `a\b`} {
		base := cliTFiles(t)
		cliTTar(t, base, "a.tar", top+"/", top+"/x")

		got, err := cliPreprocess("tar:a.tar")
		if want := filepath.Join(base, top); err != nil || got != want {
			t.Errorf("got %q, %v; want %q", got, err, want)
			continue
		}
		if b, err := os.ReadFile(filepath.Join(got, "x")); err != nil || string(b) != top+"/x" {
			t.Errorf("extracted file = %q, %v; want %q", b, err, top+"/x")
		}
	}
}

// A key in an archive picked the file that the tar preprocessor renamed: tar
// prints an unknown key in a warning, and the warning was read as a name.
func TestCLIPreprocessTarWarning(t *testing.T) {
	testenv.RequireCommands(t, "tar")
	t.Setenv("LC_ALL", "C")

	for _, tc := range []struct{ name, key, member string }{
		{"file out of the files folder", "a/../../victim", "d/f"},
		{"file through a link", "a/../lnk/x", "lnk/x'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cliTFiles(t)
			base := t.TempDir()
			dir, out := filepath.Join(base, "files"), filepath.Join(base, "out")
			for _, d := range []string{dir, out} {
				if err := os.Mkdir(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cliTWrite(t, dir, "victim'", "data")
			if err := os.Symlink(out, filepath.Join(dir, "lnk")); err != nil {
				t.Fatal(err)
			}

			var b strings.Builder
			w := tar.NewWriter(&b)
			h := &tar.Header{Name: tc.member, Typeflag: tar.TypeReg, Mode: 0o644, PAXRecords: map[string]string{tc.key: "1"}}
			if err := errors.Join(w.WriteHeader(h), w.Close()); err != nil {
				t.Fatal(err)
			}
			path := cliTWrite(t, dir, "a.tar", b.String())

			if got, err := cliPreprocess("tar:" + path); err == nil || got != "tar:"+path {
				t.Errorf("got %q, %v; want the input and an error", got, err)
			}
			for d, want := range map[string][]string{
				base: {"files", "out"},
				dir:  {"a.tar", "lnk", "victim'"},
				out:  nil,
			} {
				if diff := cmp.Diff(want, cliTDir(t, d)); diff != "" {
					t.Errorf("%s (-want +got):\n%s", d, diff)
				}
			}
		})
	}
}

// An archive name that is not a valid URL, such as /data/100%.tar, went to the
// command with no change and no error.
func TestCLIPreprocessTarNotURL(t *testing.T) {
	cliTFiles(t)
	dir := t.TempDir()
	path := cliTTar(t, dir, "100%.tar", "top/", "top/x")

	for _, scheme := range []string{"tar:", "TAR:"} {
		got, err := cliPreprocess(scheme + path)
		if want := filepath.Join(dir, "top"); err != nil || got != want {
			t.Errorf("%s got %q, %v; want %q", scheme, got, err, want)
		}
	}

	for _, v := range []string{"tar", "tarball:100%", "/tar:100%"} {
		if got, err := cliPreprocess(v); err != nil || got != v {
			t.Errorf("got %q, %v; want %q", got, err, v)
		}
	}
}

// TestCLIPreprocessTarRenameFails checks an archive whose top folder has the
// name of a link to nothing.
func TestCLIPreprocessTarRenameFails(t *testing.T) {
	base := cliTFiles(t)
	cliTTar(t, base, "a.tar", "top/", "top/x")
	if err := os.Symlink("none", filepath.Join(base, "top")); err != nil {
		t.Fatal(err)
	}

	got, err := cliPreprocess("tar:a.tar")
	wantErr(t, err, "rename ")
	if got != "tar:a.tar" {
		t.Errorf("got %q, want the input", got)
	}
	if diff := cmp.Diff([]string{"a.tar", "top"}, cliTDir(t, base)); diff != "" {
		t.Errorf("files (-want +got):\n%s", diff)
	}
}

// Bug: an archive whose one member is a link, such as one to /etc, put the link
// in the files folder, and the command used its target.
func TestCLIPreprocessTarMemberType(t *testing.T) {
	testenv.RequireCommands(t, "tar")

	for _, tc := range []struct {
		name string
		h    tar.Header
		want string
	}{
		{"link to a folder", tar.Header{Typeflag: tar.TypeSymlink, Linkname: "/etc"}, "a symbolic link"},
		{"link to nothing", tar.Header{Typeflag: tar.TypeSymlink, Linkname: "none"}, "a symbolic link"},
		{"FIFO", tar.Header{Typeflag: tar.TypeFifo}, "a FIFO"},
		{"character device", tar.Header{Typeflag: tar.TypeChar, Devmajor: 1, Devminor: 3}, "a device node"},
		{"block device", tar.Header{Typeflag: tar.TypeBlock, Devmajor: 7}, "a device node"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.want == "a device node" {
				testenv.RequirePrivileged(t) // tar makes the node
			}

			var b strings.Builder
			w := tar.NewWriter(&b)
			tc.h.Name, tc.h.Mode = "rootfs", 0o644
			if err := errors.Join(w.WriteHeader(&tc.h), w.Close()); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			path := cliTWrite(t, dir, "a.tar", b.String())

			got, err := cliPreprocess("tar:" + path)
			wantErr(t, err, "unable to use tar "+path+`: its top-level member "rootfs" is `+tc.want+", want a folder or a regular file")
			if got != "tar:"+path {
				t.Errorf("got %q, want the input", got)
			}
			if diff := cmp.Diff([]string{"a.tar"}, cliTDir(t, dir)); diff != "" {
				t.Errorf("files (-want +got):\n%s", diff)
			}
		})
	}
}

func TestRenameOrReuse(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")

	for _, data := range []string{"first", "second"} {
		if err := os.Mkdir(src, 0o755); err != nil {
			t.Fatal(err)
		}
		cliTWrite(t, src, "x", data)

		if err := renameOrReuse(src, dst); err != nil {
			t.Errorf("%s: %v", data, err)
		}
		if b, err := os.ReadFile(filepath.Join(dst, "x")); err != nil || string(b) != "first" {
			t.Errorf("%s: file = %q, %v; want the first folder", data, b, err)
		}
	}
}

// FuzzCLIDownloadPath checks that a download stays in the files folder.
func FuzzCLIDownloadPath(f *testing.F) {
	const base = "/srv/files"

	old := *f_iomBase
	*f_iomBase = base
	f.Cleanup(func() { *f_iomBase = old })

	for _, s := range []string{
		"http://h/a",
		"http://h",
		"https://h//a//b",
		"http:opaque",
		"http://h/a/../../x",
		"http://h/%2e%2e/%2e%2e/x",
		"http://h" + base,
		"http://h" + base + "/d",
		"http://h" + base + "/../x",
		"http://h" + base + "-evil/x",
	} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		u, err := url.Parse(s)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return
		}

		if got := downloadPath(u); got != base && !strings.HasPrefix(got, base+"/") {
			t.Errorf("downloadPath(%q) = %q, want a path in %v", s, got, base)
		}
	})
}

// cliTCapture points f, which is &os.Stdout or &os.Stderr, to a file while fn
// runs and returns what fn wrote.
func cliTCapture(t *testing.T, f **os.File, fn func()) string {
	t.Helper()

	tmp, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer tmp.Close()

	func() {
		old := *f
		*f = tmp
		defer func() { *f = old }()

		fn()
	}()

	b, err := os.ReadFile(tmp.Name())
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

func TestCLILocal(t *testing.T) {
	ns := cliTNamespace(t, "cli-local")
	cliTActive(t, ns)
	logged := cliTLog(t)

	t.Cleanup(func() { runCmd(t, ns, ".unalias cli-local-echo") })

	minicli.ClearHistory()
	file := cliTWrite(t, t.TempDir(), "x.mm", "echo from the file\n")
	read, short := "read "+file, "rea "+file
	p := &cliTPrompter{inputs: []any{
		liner.ErrPromptAborted,
		"",
		"  ",
		".alias cli-local-echo=echo",
		" cli-local-echo one ",
		"nosuch",
		"# note",
		read,
		short,
		"ns del-bridge missing",
	}}

	var stdout string
	stderr := cliTCapture(t, &os.Stderr, func() {
		stdout = cliTCapture(t, &os.Stdout, func() { cliLocal(p) })
	})

	// a response with no text prints an empty line
	var lines []string
	for _, l := range strings.Split(stdout, "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	if diff := cmp.Diff([]string{hostname + ": one", hostname + ": from the file", hostname + ": from the file"}, lines); diff != "" {
		t.Errorf("stdout (-want +got):\n%s", diff)
	}
	if want := "bridge is not associated with namespace"; !strings.Contains(stderr, want) || strings.Count(stderr, "\n") != 1 {
		t.Errorf("stderr = %q, want one line with %q", stderr, want)
	}
	if n := logged("invalid command: `nosuch`"); n != 1 {
		t.Errorf("the invalid command was logged %d times, want 1", n)
	}

	fromFile := `namespace "cli-local" echo from the file`
	want := []string{".alias cli-local-echo=echo", "echo one", "# note", fromFile, fromFile, "ns del-bridge missing"}
	if diff := cmp.Diff(want, strings.Split(minicli.History(), "\n")); diff != "" {
		t.Errorf("history (-want +got):\n%s", diff)
	}

	want = []string{".alias cli-local-echo=echo", "cli-local-echo one", "nosuch", "# note", read, short, "ns del-bridge missing"}
	if diff := cmp.Diff(want, p.history); diff != "" {
		t.Errorf("history of the prompt (-want +got):\n%s", diff)
	}

	if len(p.prompts) != len(p.inputs)+1 {
		t.Errorf("cliLocal prompted %d times, want %d", len(p.prompts), len(p.inputs)+1)
	}
	for _, got := range p.prompts {
		if want := "minimega[cli-local]$ "; got != want {
			t.Errorf("prompt = %q, want %q", got, want)
		}
	}

	if p.completer == nil {
		t.Fatal("cliLocal set no completer")
	}
	if diff := cmp.Diff([]string{"version "}, p.completer("vers")); diff != "" {
		t.Errorf("completions of vers (-want +got):\n%s", diff)
	}
}

func TestCLILocalAliasToNothing(t *testing.T) {
	ns := cliTNamespace(t, "cli-local-empty-alias")
	cliTActive(t, ns)

	runCmdOK(t, ns, ".alias cli-local-empty=")
	t.Cleanup(func() { runCmd(t, ns, ".unalias cli-local-empty") })
	minicli.ClearHistory()

	p := &cliTPrompter{inputs: []any{"cli-local-empty", "echo next"}}
	stdout := cliTCapture(t, &os.Stdout, func() { cliLocal(p) })

	if want := hostname + ": next\n"; stdout != want {
		t.Errorf("stdout = %q, want %q", stdout, want)
	}
	if got := minicli.History(); got != "echo next" {
		t.Errorf("history = %q, want %q", got, "echo next")
	}
}

func TestCLILocalNamespaceChangesAtPrompt(t *testing.T) {
	setupClearVLANsBlacklist(t)
	cliTMesh(t)
	first, second := cliTNamespace(t, "cli-local-first"), cliTNamespace(t, "cli-local-second")
	cliTActive(t, first)
	logged := cliTLog(t)

	p := &cliTPrompter{
		inputs: []any{"vlans add foo 101"},
		onPrompt: func() {
			if err := SetNamespace(second.Name); err != nil {
				t.Error(err)
			}
		},
	}
	cliTCapture(t, &os.Stdout, func() { cliLocal(p) })

	if n := logged("namespace changed between prompt and execution"); n != 1 {
		t.Errorf("the warning was logged %d times, want 1", n)
	}
	if vlan, err := vlans.GetVLAN(second.Name, "foo"); err != nil || vlan != 101 {
		t.Errorf("VLAN in the new namespace = %v, %v; want 101", vlan, err)
	}
	if vlan, err := vlans.GetVLAN(first.Name, "foo"); err == nil {
		t.Errorf("VLAN in the old namespace = %v, want an error", vlan)
	}
}

func TestCLIPreprocessor(t *testing.T) {
	base := cliTFiles(t)
	path := cliTWrite(t, base, "f", "")
	t.Setenv("CLI_TEST_VAR", "val")

	c := &minicli.Command{
		StringArgs: map[string]string{"a": "$CLI_TEST_VAR", "b": "file:f", "c": "text"},
		ListArgs: map[string][]string{
			"list":     {"x-${CLI_TEST_VAR}", "file:f", "text"},
			"diskspec": {"file:f,virtio"},
		},
	}
	if err := cliPreprocessor(c); err != nil {
		t.Fatal(err)
	}

	if diff := cmp.Diff(map[string]string{"a": "val", "b": path, "c": "text"}, c.StringArgs); diff != "" {
		t.Errorf("StringArgs (-want +got):\n%s", diff)
	}
	want := map[string][]string{"list": {"x-val", path, "text"}, "diskspec": {"file:f,virtio"}}
	if diff := cmp.Diff(want, c.ListArgs); diff != "" {
		t.Errorf("ListArgs (-want +got):\n%s", diff)
	}
}

func TestCLIPreprocessorErrors(t *testing.T) {
	cliTFiles(t)
	testenv.RequireCommands(t, "tar")

	for name, c := range map[string]*minicli.Command{
		"StringArgs": {StringArgs: map[string]string{"a": "tar:none"}},
		"ListArgs":   {ListArgs: map[string][]string{"a": {"tar:none"}}},
	} {
		if err := cliPreprocessor(c); err == nil {
			t.Errorf("%s: no error for an archive that does not exist", name)
		}
	}

	resps := cliTFlat(runCmd(t, cliTNamespace(t, "cli-preprocessor-errors"), "echo tar:none"))
	if diff := cmp.Diff([]string{"|exit status 2"}, resps); diff != "" {
		t.Errorf("responses (-want +got):\n%s", diff)
	}
}

// TestCLIPreprocessNested checks that the expansion occurs one time, at each
// depth of a command.
func TestCLIPreprocessNested(t *testing.T) {
	ns := cliTNamespace(t, "cli-preprocess-nested")
	t.Setenv("CLI_TEST_VAR", "$CLI_TEST_INNER")
	t.Setenv("CLI_TEST_INNER", "inner")

	for _, tc := range []struct{ cmd, want string }{
		{"echo $CLI_TEST_INNER", "inner"},
		{"echo $CLI_TEST_VAR", "$CLI_TEST_INNER"},
		{".preprocess false echo $CLI_TEST_INNER", "$CLI_TEST_INNER"},
		{"namespace " + ns.Name + " echo $CLI_TEST_INNER", "inner"},
		{"namespace " + ns.Name + " echo $CLI_TEST_VAR", "$CLI_TEST_INNER"},
	} {
		if diff := cmp.Diff([]string{tc.want + "|"}, cliTFlat(runCmd(t, ns, tc.cmd))); diff != "" {
			t.Errorf("%q: responses (-want +got):\n%s", tc.cmd, diff)
		}
	}
}

func TestCLIPreprocessHTTPErrors(t *testing.T) {
	base := cliTFiles(t)
	cliTWrite(t, base, "reg", "")

	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()

	for _, tc := range []struct{ path, want string }{
		{"/x", "404 Not Found"},
		{"/reg/x", "not a directory"},
	} {
		got, err := cliPreprocess(srv.URL + tc.path)
		wantErr(t, err, tc.want)
		if got != "" {
			t.Errorf("%v: got %q, want no path", tc.path, got)
		}
	}

	if diff := cmp.Diff([]string{"reg"}, cliTDir(t, base)); diff != "" {
		t.Errorf("files (-want +got):\n%s", diff)
	}
}

// A URL with no file name gave the files folder, with no error.
func TestCLIPreprocessURLWithoutFile(t *testing.T) {
	base := cliTFiles(t)

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		io.WriteString(w, "data")
	}))
	defer srv.Close()

	for _, path := range []string{"", "/", "/..", "/?a=b", base, base + "/", "-filepath with a slash"} {
		in := srv.URL + path
		if path == "-filepath with a slash" {
			in, *f_iomBase = srv.URL+"/", base+"/"
		}
		got, err := cliPreprocess(in)
		if want := "unable to download " + in + ": URL has no file name"; got != "" || err == nil || err.Error() != want {
			t.Errorf("%q: got %q, %v; want no path and %q", path, got, err, want)
		}
	}
	if n := requests.Load(); n != 0 {
		t.Errorf("the server got %d requests, want 0", n)
	}

	got, err := cliPreprocess(srv.URL + "/ok/")
	if want := filepath.Join(base, "ok"); err != nil || got != want {
		t.Fatalf("got %q, %v; want %q", got, err, want)
	}
	if b, err := os.ReadFile(got); err != nil || string(b) != "data" {
		t.Errorf("downloaded file = %q, %v; want data", b, err)
	}
}

// "file:" read the name as a URL, so it cut the name at a "#" or a "?".
func TestCLIPreprocessFileNames(t *testing.T) {
	base := cliTFiles(t)

	for _, tc := range []struct{ in, want string }{
		{"file:a#b", base + "/a#b"},
		{"file:a?b", base + "/a?b"},
		{"file:a?", base + "/a?"},
		{"file:#x", base + "/#x"},
		{"file:a#100%", base + "/a#100%"},
		{"FILE:a#b", base + "/a#b"},
		{"file:a%20b", base + "/a%20b"},
		{"file:", "file:"},
		{"file:/abs#x", "file:/abs#x"},
		{"file://h/x?y", "file://h/x?y"},
	} {
		if got, err := cliPreprocess(tc.in); err != nil || got != tc.want {
			t.Errorf("%q: got %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}

	disk, err := ParseDiskConfig("file:disk#1.qcow2,virtio", false)
	if want := base + "/disk#1.qcow2"; err != nil || disk.Path != want {
		t.Errorf("path of the disk = %q, %v; want %q", disk.Path, err, want)
	}
}

func TestCLIPreprocessTarForms(t *testing.T) {
	const topErr = "unable to handle tar without a single top-level directory"

	for _, tc := range []struct {
		name    string
		entries []string
		want    string // relative to the files folder
		wantErr string
		files   []string
	}{
		{"folder", []string{"top/", "top/x"}, "top", "", []string{"a.tar", "top"}},
		{"one file", []string{"file"}, "file", "", []string{"a.tar", "file"}},
		{"spaces", []string{" my top /", " my top /x y"}, " my top ", "", []string{" my top ", "a.tar"}},
		{"not ASCII", []string{"t\u00e9p \u2603/", "t\u00e9p \u2603/x"}, "t\u00e9p \u2603", "", []string{"a.tar", "t\u00e9p \u2603"}},
		{"dots", []string{"..top../", "..top../x"}, "..top..", "", []string{"..top..", "a.tar"}},
		{"two slashes", []string{"top//", "top/x"}, "top", "", []string{"a.tar", "top"}},
		{"two top entries", []string{"top/", "file"}, "", topErr, []string{"a.tar"}},
		{"no entry", nil, "", topErr, []string{"a.tar"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := cliTFiles(t)
			cliTTar(t, base, "a.tar", tc.entries...)

			got, err := cliPreprocess("tar:a.tar")
			if tc.wantErr != "" {
				wantErr(t, err, tc.wantErr)
			} else if want := filepath.Join(base, tc.want); err != nil || got != want {
				t.Errorf("got %q, %v; want %q", got, err, want)
			}
			if diff := cmp.Diff(tc.files, cliTDir(t, base)); diff != "" {
				t.Errorf("files (-want +got):\n%s", diff)
			}
		})
	}

	t.Run("not an archive", func(t *testing.T) {
		base := cliTFiles(t)
		testenv.RequireCommands(t, "tar")
		cliTWrite(t, base, "a.tar", "this is not an archive")

		if got, err := cliPreprocess("tar:a.tar"); err == nil {
			t.Errorf("got %q, want an error", got)
		}
	})
}

func TestCLIPreprocessTarExtractsOnce(t *testing.T) {
	for _, tc := range []struct {
		name    string
		entries []string
		top     string
		file    string
	}{
		{"folder", []string{"top/", "top/x"}, "top", "top/x"},
		{"one file", []string{"file"}, "file", "file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := cliTFiles(t)
			cliTTar(t, base, "a.tar", tc.entries...)

			for i := range 2 {
				got, err := cliPreprocess("tar:a.tar")
				if want := filepath.Join(base, tc.top); err != nil || got != want {
					t.Fatalf("call %d: got %q, %v; want %q", i, got, err, want)
				}
				if i == 0 {
					cliTWrite(t, base, tc.file, "changed")
				}
			}

			if b, err := os.ReadFile(filepath.Join(base, tc.file)); err != nil || string(b) != "changed" {
				t.Errorf("file = %q, %v; want the change to stay", b, err)
			}
		})
	}
}

func TestVMTargetNotFound(t *testing.T) {
	ns := cliTNamespace(t, "vm-target-not-found")

	if diff := cmp.Diff([]string{"|vm not found: nosuch"}, cliTFlat(runCmd(t, ns, "vm kill nosuch"))); diff != "" {
		t.Errorf("responses (-want +got):\n%s", diff)
	}
}

// A command on a VM did nothing and gave no error in a namespace with no hosts.
func TestVMTargetNoHosts(t *testing.T) {
	ns := cliTNamespace(t, "vm-target-no-hosts")
	ns.setHosts(map[string]bool{})

	for _, tc := range []struct {
		cmd  string
		want []string
	}{
		{"vm start foo", []string{"|namespace has no hosts"}},
		{"vm start all", []string{"|namespace has no hosts"}},
		{"vm kill all", []string{"|namespace has no hosts"}},
		{"vm tag all", []string{"|namespace has no hosts"}},
		{"vm flush", []string{"|namespace has no hosts"}},
		{"vm flush foo", []string{"|namespace has no hosts"}},
		{`vm flush ""`, []string{"|namespace has no hosts"}},
		{"vm info", nil},
	} {
		if diff := cmp.Diff(tc.want, cliTFlat(runCmd(t, ns, tc.cmd))); diff != "" {
			t.Errorf("%q: responses (-want +got):\n%s", tc.cmd, diff)
		}
	}

	// a node that gets the command from another node runs it
	for _, cmd := range []string{"vm kill foo", "vm flush foo"} {
		c := minicli.MustCompile(cmd)
		c.SetNamespace(ns.Name)
		c.SetSource(ns.Name)
		c.SetRecord(false)

		if err := consume(runCommands(c)); err == nil || err.Error() != "vm not found: foo" {
			t.Errorf("%q from another node: error = %v, want vm not found: foo", cmd, err)
		}
	}
}

func TestConsumeReturnsFirstError(t *testing.T) {
	ns := cliTNamespace(t, "consume-first-error")
	minicli.ClearHistory()

	var cmds []*minicli.Command
	for _, l := range []string{"ns del-bridge missing", "status updates x", "echo last"} {
		c := minicli.MustCompile(l)
		c.SetNamespace(ns.Name)
		cmds = append(cmds, c)
	}

	err := consume(runCommands(cmds...))
	if want := "bridge is not associated with namespace"; err == nil || err.Error() != want {
		t.Errorf("consume = %v, want %q", err, want)
	}
	if got, want := minicli.History(), "ns del-bridge missing\nstatus updates x\necho last"; got != want {
		t.Errorf("history = %q, want %q", got, want)
	}
}

// FuzzCLINestedLine checks that a line that compiles also compiles in the
// forms that read and namespaceHostCommands make of it. A line that does not
// ends the daemon. It compiles lines and does not run them.
func FuzzCLINestedLine(f *testing.F) {
	for _, s := range []string{
		"echo hi # c",
		`namespace foo echo "a b"`,
		".record false echo 'x y'",
		"vm config disk a,b",
		`mesh send all echo ""`,
		"vers",
		`cc exec "a\\b"`,
		"echo \u00a0x \"\u200b\"",
		"vm info\v",
	} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, line string) {
		if len(line) > 200 {
			return
		}
		c, err := minicli.Compile(line)
		if err != nil || c == nil || c.Nop {
			return
		}

		forms := []string{fmt.Sprintf("namespace %q %v", "a b", line)}
		for ; c != nil; c = c.Subcommand {
			forms = append(forms, c.Original, fmt.Sprintf(`mesh send "h1","h2" namespace %q %v`, "foo", c.Original))
		}
		for _, form := range forms {
			if _, err := minicli.Compile(form); err != nil {
				t.Errorf("%q compiles, but %q does not: %v", line, form, err)
			}
		}
	})
}
