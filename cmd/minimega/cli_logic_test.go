// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"archive/tar"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/peterh/liner"

	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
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

func (p *cliTPrompter) AppendHistory(s string) { p.history = append(p.history, s) }

func (p *cliTPrompter) SetCtrlCAborts(bool) {}

func (p *cliTPrompter) SetTabCompletionStyle(liner.TabStyle) {}

func (p *cliTPrompter) SetCompleter(c liner.Completer) { p.completer = c }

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
