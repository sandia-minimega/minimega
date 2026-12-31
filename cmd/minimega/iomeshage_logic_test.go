// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/iomeshage"
	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	"github.com/sandia-minimega/minimega/v2/internal/meshtest"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// meshTQemuImg puts a fake qemu-img first on PATH. The image with the base name
// k has the backing file backing[k], but only for 5 calls, so that a loop ends.
func meshTQemuImg(t *testing.T, backing map[string]string) (calls func() int) {
	t.Helper()

	dir := t.TempDir()
	const info = `{"filename": "x", "format": "qcow2", "virtual-size": 1, "actual-size": 1`
	cliTWrite(t, dir, "none", info+"}")
	for name, file := range backing {
		cliTWrite(t, dir, name+".json", fmt.Sprintf(`%s, "backing-filename": %q}`, info, file))
	}
	nsTTool(t, "qemu-img", `cd "`+dir+`" && echo x >> calls
[ "$(wc -l < calls)" -le 5 ] && [ -e "${2##*/}.json" ] && exec cat "${2##*/}.json"
exec cat none`)

	return func() int {
		b, err := os.ReadFile(filepath.Join(dir, "calls"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(b), "\n")
	}
}

// Bug: an image whose backing images are a loop made iomHelper call itself with
// no end.
func TestIOMHelperBackingLoop(t *testing.T) {
	const loop = "backing image loop: a.qcow2"
	for _, tc := range []struct {
		name    string
		backing map[string]string
		want    string
		calls   int
	}{
		{"one image", map[string]string{"a.qcow2": "a.qcow2"}, "failed to fetch backing image a.qcow2: " + loop, 1},
		{"two images", map[string]string{"a.qcow2": "./b.qcow2", "b.qcow2": "a.qcow2"},
			"failed to fetch backing image b.qcow2: failed to fetch backing image a.qcow2: " + loop, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meshTStart(t)
			calls := meshTQemuImg(t, tc.backing)
			for name := range tc.backing {
				cliTWrite(t, *f_iomBase, name, "")
			}

			if got, err := iomHelper("a.qcow2", ""); err == nil || err.Error() != tc.want || got != "" {
				t.Errorf("iomHelper = %q, %v; want the error %q", got, err, tc.want)
			}
			if n := calls(); n != tc.calls {
				t.Errorf("%d calls of qemu-img, want %d", n, tc.calls)
			}
		})
	}
}

// meshTFilePeer adds a node that serves the files of a new folder, and returns
// the folder.
func meshTFilePeer(t *testing.T, net *meshtest.Net, name string) string {
	t.Helper()

	dir, node := t.TempDir(), net.Join(name, nil)
	peer, err := iomeshage.New(dir, node, "", false)
	if err != nil {
		t.Fatal(err)
	}
	node.Deliver(peer.Messages)

	return dir
}

// meshTWaitFile waits until the files folder has the file name with data and no
// transfer runs.
func meshTWaitFile(t *testing.T, name, data string) {
	t.Helper()

	polltest.Until(t, name+" arrives", func() bool {
		b, err := os.ReadFile(filepath.Join(*f_iomBase, name))
		return err == nil && string(b) == data && len(iom.Status()) == 0
	})
}

func TestFileCommands(t *testing.T) {
	net := meshTStart(t)
	ns := cliTNamespace(t, "mesh-files")
	remote := meshTFilePeer(t, net, "kn1")
	cliTWrite(t, remote, "remote", "from kn1")

	if err := os.Mkdir(filepath.Join(*f_iomBase, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	cliTWrite(t, *f_iomBase, "d/x", "abc")
	cliTWrite(t, *f_iomBase, "f", "12345")
	stamp := time.Date(2020, 1, 2, 3, 4, 5, 0, time.Local)
	for _, name := range []string{"d/x", "f", "d"} {
		if err := os.Chtimes(filepath.Join(*f_iomBase, name), stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	fi, err := os.Stat(filepath.Join(*f_iomBase, "d"))
	if err != nil {
		t.Fatal(err)
	}

	hashes := *f_hashfiles
	t.Cleanup(func() { *f_hashfiles = hashes })
	mod := stamp.Format(time.RFC3339)
	header := []string{"dir", "name", "size", "modified"}
	d, f := []string{"<dir>", "d", strconv.FormatInt(fi.Size(), 10), mod}, []string{"", "f", "5", mod}
	for _, tc := range []struct {
		cmd    string
		hashes bool
		want   [][]string
	}{
		{"file list", false, [][]string{header, d, f}},
		{"file list /", false, [][]string{header, d, f}},
		{"file list / recursive", false, [][]string{header, {"", "d/x", "3", mod}, f}},
		// only a node that starts with -hashfiles has the hashes
		{"file list f", true, [][]string{append(slices.Clone(header), "hash"), append(slices.Clone(f), "")}},
		{"file status", false, [][]string{{"filename", "tempdir", "completed", "queued"}}},
	} {
		*f_hashfiles = tc.hashes
		r := runCmdOK(t, ns, tc.cmd)[0]
		if diff := cmp.Diff(tc.want, append([][]string{r.Header}, r.Tabular...)); diff != "" {
			t.Errorf("%q (-want +got):\n%s", tc.cmd, diff)
		}
	}
	*f_hashfiles = hashes

	for cmd, want := range map[string]string{
		"file list [":         "syntax error in pattern",
		"file stream missing": "stream missing: file not found",
		"file get missing":    "get missing: file not found",
		"file delete [":       "syntax error in pattern",
		`file delete ""`:      "empty file name",
	} {
		if got := runCmdErr(t, ns, cmd); got != want {
			t.Errorf("%q: error %q, want %q", cmd, got, want)
		}
	}

	runCmdOK(t, ns, "file get remote")
	meshTWaitFile(t, "remote", "from kn1")

	runCmdOK(t, ns, "file delete f")
	if diff := cmp.Diff([]string{"d", "remote"}, cliTDir(t, *f_iomBase)); diff != "" {
		t.Errorf("files after the delete (-want +got):\n%s", diff)
	}

	big := strings.Repeat("0123456789abcde", iomeshage.PART_SIZE/15+1)
	cliTWrite(t, *f_iomBase, "big", big)
	var parts []string
	for _, r := range runCmdOK(t, ns, "file stream big") {
		b, _ := r.Data.([]byte)
		parts = append(parts, string(b))
	}
	if len(parts) != 2 || strings.Join(parts, "") != big {
		t.Errorf("the stream has %d parts, want 2 parts with the text of the file", len(parts))
	}
}

// TestMeshSendFileArgument checks that the node that gets a command, and not the
// one that sends it, fetches the file of a "file:" argument.
func TestMeshSendFileArgument(t *testing.T) {
	net := meshTStart(t)
	ns := cliTNamespace(t, "mesh-file-argument")
	meshTQemuImg(t, nil)
	owner := meshTFilePeer(t, net, "kn2")
	for _, name := range []string{"f", "g"} {
		cliTWrite(t, owner, name, "from kn2")
	}

	var sent meshageCommand
	meshTPeer(t, net, "kn1", func(m *meshage.Message) interface{} {
		c, ok := m.Body.(meshageCommand)
		if !ok {
			return nil
		}
		sent = c
		return meshageResponse{TID: c.TID, Response: minicli.Response{Host: "kn1"}}
	})
	runCmdOK(t, ns, "mesh send kn1 echo file:f")
	if files := cliTDir(t, *f_iomBase); len(files) != 0 || sent.Original != "echo file:f" {
		t.Errorf("the sender has the files %q and sent %q, want no file and the command as typed", files, sent.Original)
	}

	// now this node is the one that gets the command
	net.Leave("kn1")
	if got, want := meshageExec(sent), filepath.Join(*f_iomBase, "f"); got.Error != "" || got.Response.Response != want {
		t.Errorf("response %q, error %q; want %q", got.Response.Response, got.Error, want)
	}
	meshTWaitFile(t, "f", "from kn2")
	if diff := cmp.Diff([]string{"f"}, cliTDir(t, *f_iomBase)); diff != "" {
		t.Errorf("files after the command (-want +got):\n%s", diff)
	}
}

// Bug: when the transfer from another host failed, "file stream" ended with no
// error, so a client took the parts that it had for the complete file.
func TestFileStreamError(t *testing.T) {
	net := meshTStart(t)
	ns := cliTNamespace(t, "mesh-stream-error")
	cliTWrite(t, meshTFilePeer(t, net, "kn1"), "f", strings.Repeat("a", iomeshage.PART_SIZE+1))

	const first = "10485760 bytes"
	for _, tc := range []struct {
		part int64 // the part that fails
		want []string
	}{
		{0, []string{"stream f: part 0 is lost\n"}},
		{1, []string{first, "stream f: part 1 is lost\n"}},
		{2, []string{first, "1 bytes"}},
	} {
		net.SetHook(func(_, _ string, body interface{}) (bool, error) {
			if m, ok := body.(*iomeshage.Message); ok && m.Type == iomeshage.TYPE_XFER && m.Part == tc.part {
				return false, fmt.Errorf("part %v is lost", m.Part)
			}
			return true, nil
		})

		var got []string
		for _, r := range runCmd(t, ns, "file stream f") {
			if r.Error != "" {
				got = append(got, r.Error)
				continue
			}
			b, _ := r.Data.([]byte)
			got = append(got, fmt.Sprintf("%v bytes", len(b)))
		}
		if diff := cmp.Diff(tc.want, got); diff != "" {
			t.Errorf("responses when part %v fails (-want +got):\n%v", tc.part, diff)
		}
	}
}

// TestMeshageSnooper checks that a node keeps a part of its transfer that goes
// through it to another node.
func TestMeshageSnooper(t *testing.T) {
	net := meshTStart(t)
	ns := cliTNamespace(t, "mesh-snooper")

	// each request for a part waits until release
	dir := meshTFilePeer(t, net, "kn1")
	var requests atomic.Int32
	hold := make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	net.SetHook(func(_, to string, body interface{}) (bool, error) {
		if m, ok := body.(*iomeshage.Message); ok && to == "kn1" && m.Type == iomeshage.TYPE_XFER {
			requests.Add(1)
			<-hold
		}
		return true, nil
	})
	t.Cleanup(release)

	data := bytes.Repeat([]byte("0123456789abcde"), iomeshage.PART_SIZE/15+1)[:iomeshage.PART_SIZE+1]
	cliTWrite(t, dir, "f", string(data))
	runCmdOK(t, ns, "file get f")

	inflight := int64(-1)
	polltest.Until(t, "the request for a part", func() bool {
		if s := iom.Status(); len(s) == 1 {
			inflight = s[0].Inflight
		}
		return inflight != -1
	})

	meshageSnooper(&meshage.Message{Body: "not a file"})
	part := 1 - inflight
	meshageSnooper(&meshage.Message{Body: iomeshage.Message{
		Type: iomeshage.TYPE_RESPONSE, Filename: "f", ACK: true, Part: part,
		Data: data[part*iomeshage.PART_SIZE : min((part+1)*iomeshage.PART_SIZE, int64(len(data)))],
	}})

	rows := runCmdOK(t, ns, "file status")[0].Tabular
	if len(rows) != 1 || !strings.HasPrefix(rows[0][1], *f_iomBase+"/transfer_") {
		t.Fatalf("file status = %q, want one transfer with a folder below %v", rows, *f_iomBase)
	}
	rows[0][1] = ""
	if diff := cmp.Diff([]string{"f", "", "1/2", "false"}, rows[0]); diff != "" {
		t.Errorf("file status after the snoop (-want +got):\n%s", diff)
	}

	release()
	meshTWaitFile(t, "f", string(data))
	if n := requests.Load(); n != 1 {
		t.Errorf("the peer got %d requests for a part, want 1", n)
	}
}

func TestIOMHelperBackingImage(t *testing.T) {
	for _, tc := range []struct {
		name, get string
		backing   string // of the image that get names
		files     []string
		wantErr   string
	}{
		{"relative", "a.img", "b.img", []string{"a.img", "b.img"}, ""},
		{"path below the files folder", "BASE/d/a.img", "../b.img", []string{"b.img", "d/a.img"}, ""},
		{"absolute backing image", "a.img", "BASE/d/b.img", []string{"a.img", "d/b.img"}, ""},
		{"no backing image", "a.img", "b.img", []string{"a.img"}, "failed to fetch backing image b.img: get b.img: file not found"},
		{"no image", "a.img", "b.img", nil, "get a.img: file not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			net := meshTStart(t)
			remote := meshTFilePeer(t, net, "kn1")
			abs := func(s string) string { return strings.ReplaceAll(s, "BASE", *f_iomBase) }
			meshTQemuImg(t, map[string]string{"a.img": abs(tc.backing)})
			for _, name := range tc.files {
				if err := os.MkdirAll(filepath.Join(remote, filepath.Dir(name)), 0o755); err != nil {
					t.Fatal(err)
				}
				cliTWrite(t, remote, name, "data of "+name)
			}

			got, err := iomHelper(abs(tc.get), "")
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr || got != "" {
					t.Errorf("iomHelper = %q, %v; want the error %q", got, err, tc.wantErr)
				}
			} else if want := filepath.Join(*f_iomBase, strings.TrimPrefix(tc.get, "BASE/")); err != nil || got != want {
				t.Errorf("iomHelper = %q, %v; want %q", got, err, want)
			}

			var files []string
			err = filepath.WalkDir(*f_iomBase, func(path string, e fs.DirEntry, err error) error {
				if err != nil || e.IsDir() {
					return err
				}
				name, err := filepath.Rel(*f_iomBase, path)
				if b, err := os.ReadFile(path); err != nil || string(b) != "data of "+name {
					t.Errorf("file %v = %q, %v", name, b, err)
				}
				files = append(files, name)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tc.files, files); diff != "" {
				t.Errorf("files that arrived (-want +got):\n%s", diff)
			}
		})
	}
}

// Bug: on a mesh, minimega looked for an absolute backing image outside of the
// files folder below the files folder, and the launch failed.
func TestIOMHelperOutsideBackingImage(t *testing.T) {
	net := meshTStart(t)
	remote := meshTFilePeer(t, net, "kn1")
	dir := t.TempDir()
	outside, missing := cliTWrite(t, dir, "b.img", "outside"), filepath.Join(dir, "none.img")
	sibling := *f_iomBase + "2/none.img" // it starts with the text of the files folder
	meshTQemuImg(t, map[string]string{"a.img": outside, "bad.img": missing, "bad2.img": sibling})
	for _, name := range []string{"a.img", "bad.img", "bad2.img"} {
		cliTWrite(t, remote, name, "data")
	}

	want := filepath.Join(*f_iomBase, "a.img")
	if got, err := iomHelper("a.img", ""); err != nil || got != want {
		t.Errorf("iomHelper = %q, %v; want %q", got, err, want)
	}

	// a backing image that this node does not have is still an error
	for name, backing := range map[string]string{"bad.img": missing, "bad2.img": sibling} {
		wantErr := "failed to fetch backing image " + strings.TrimPrefix(backing, "/") + ": "
		if got, err := iomHelper(name, ""); err == nil || !strings.HasPrefix(err.Error(), wantErr) {
			t.Errorf("iomHelper = %q, %v; want the error %q", got, err, wantErr)
		}
	}

	if got, err := fetchTarball(sibling, ""); err != nil || got != sibling {
		t.Errorf("fetchTarball = %q, %v; want %q with no fetch", got, err, sibling)
	}
}

// Bug: a backing image in a folder such as "files2" gave no warning.
func TestDiskBackingOutsideFiles(t *testing.T) {
	cliTFiles(t)
	dir := t.TempDir()
	*f_iomBase = filepath.Join(dir, "files")
	nsTTool(t, "qemu-img", `echo '{"filename": "x", "format": "qcow2", "virtual-size": 1, "actual-size": 1}'`)
	logged := cliTLog(t)

	// one warning for each of the two commands
	for folder, want := range map[string]int{"files": 0, "files2": 2} {
		if err := os.Mkdir(filepath.Join(dir, folder), 0o755); err != nil {
			t.Fatal(err)
		}
		backing := cliTWrite(t, dir, folder+"/b.img", "")

		before := logged("minimega expects backing images")
		if err := diskSnapshot(backing, filepath.Join(dir, "a.img")); err != nil {
			t.Fatal(err)
		}
		if err := diskRebase(filepath.Join(dir, "a.img"), backing, false); err != nil {
			t.Fatal(err)
		}
		if got := logged("minimega expects backing images") - before; got != want {
			t.Errorf("%d warnings for an image in %v, want %d", got, folder, want)
		}
	}
}

// TestOutsideFiles checks which backing images the mesh does not serve.
func TestOutsideFiles(t *testing.T) {
	for path, want := range map[string]bool{
		"d/b.img":                false,
		*f_iomBase + "/d/b.img":  false,
		*f_iomBase + "2/d/b.img": true, // it starts with the text of the files folder
		filepath.Dir(*f_iomBase): true,
	} {
		if got := outsideFiles(path); got != want {
			t.Errorf("outsideFiles(%q) = %v, want %v", path, got, want)
		}
	}
}

// TestIOMHelperTransfers checks that iomHelper waits for a transfer that runs
// already, and that it returns the error of a transfer that fails.
func TestIOMHelperTransfers(t *testing.T) {
	net := meshTStart(t)
	ns := cliTNamespace(t, "mesh-transfers")
	meshTQemuImg(t, nil)
	remote := meshTFilePeer(t, net, "kn1")
	cliTWrite(t, remote, "a.img", "data")

	runCmdOK(t, ns, "file get a.img")
	if err := iom.Get("a.img"); !errors.Is(err, iomeshage.ErrInFlight) {
		t.Fatalf("a second get = %v, want %v", err, iomeshage.ErrInFlight)
	}
	want := filepath.Join(*f_iomBase, "a.img")
	if got, err := iomHelper("a.img", ""); err != nil || got != want {
		t.Errorf("iomHelper = %q, %v; want %q", got, err, want)
	}
	if b, err := os.ReadFile(want); err != nil || string(b) != "data" {
		t.Errorf("the file after iomHelper = %q, %v; want data", b, err)
	}

	// a local file has the name of the remote folder, and an empty file needs no part
	if err := os.Mkdir(filepath.Join(remote, "reg"), 0o755); err != nil {
		t.Fatal(err)
	}
	cliTWrite(t, remote, "reg/x", "")
	cliTWrite(t, *f_iomBase, "reg", "")
	if got, err := iomHelper("reg/x", ""); got != "" || err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Errorf("iomHelper = %q, %v; want the error of the transfer", got, err)
	}
}

func TestIOMWaitStatus(t *testing.T) {
	net := meshTStart(t)
	kn1 := net.Join("kn1", nil)

	setPeriod := func(d time.Duration) time.Duration {
		meshageStatusLock.Lock()
		defer meshageStatusLock.Unlock()

		old := meshageStatusPeriod
		meshageStatusPeriod = d
		return old
	}
	old, oldPeriod := iomStatus, setPeriod(0)
	t.Cleanup(func() {
		iomStatus = old
		setPeriod(oldPeriod)
	})

	// one part, then both parts, then the end of the transfer
	parts := []map[int64]bool{{0: true}, {0: true, 1: true}}
	iomStatus = func() []*iomeshage.Transfer {
		if len(parts) == 0 {
			return nil
		}
		transfer := &iomeshage.Transfer{Filename: "f", NumParts: 2, Parts: parts[0]}
		parts = parts[1:]
		return []*iomeshage.Transfer{transfer}
	}

	w := iom.AddWaiter("f")
	defer w.Release()
	if err := iomWait("f", "kn1", w); err != nil {
		t.Fatal(err)
	}

	// each message has a goroutine of its own, so the order is not fixed
	var got []string
	for range 2 {
		polltest.Within(t, "a status message", func() {
			m, _ := (<-kn1.Receive()).Body.(meshageStatusMessage)
			got = append(got, m.Status)
		})
	}
	slices.Sort(got)
	if diff := cmp.Diff([]string{"merging file f", "transferring file f: 50.000000% complete"}, got); diff != "" {
		t.Errorf("status messages (-want +got):\n%s", diff)
	}
}

func TestIOMCompleter(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []string
		input string
		want  []string
	}{
		{"one folder", []string{"d/x"}, "file:", []string{"file:d/", "file:d/0"}},
		{"start of a folder name", []string{"abc/x", "top"}, "file:a", []string{"file:abc/", "file:abc/0"}},
		{"files at the top", []string{"one", "two"}, "file:", []string{"file:one", "file:two"}},
		{"file and folder", []string{"d/x", "top"}, "file:", []string{"file:d/", "file:top"}},
		{"file in a complete folder", []string{"d/x", "top"}, "file:d/", []string{"file:d/x"}},
		{"folder in a complete folder", []string{"d/e/y", "d/x"}, "file:d/", []string{"file:d/e/", "file:d/x"}},
		{"name with a star", []string{"a*b", "ac"}, "file:a", []string{"file:ac"}},
		// Bug: lcp made a rune of each byte
		{"folder name that is not ASCII", []string{"\u00e9t\u00e9/x"}, "file:", []string{"file:\u00e9t\u00e9/", "file:\u00e9t\u00e9/0"}},
		{"names with the same first byte", []string{"d/\u00e8", "d/\u00e9"}, "file:d/", []string{"file:d/\u00e8", "file:d/\u00e9"}},
		// Bug: a folder was there one time for each file in it
		{"two files in a folder", []string{"d/x", "d/y", "top"}, "file:", []string{"file:d/", "file:top"}},
		{"two files in a folder in a complete folder", []string{"d/e/x", "d/e/y", "d/x"}, "file:d/", []string{"file:d/e/", "file:d/x"}},
		{"no match", []string{"one"}, "file:x", nil},
		{"other prefix", []string{"one"}, "one", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meshTStart(t)
			for _, name := range tc.files {
				if err := os.MkdirAll(filepath.Join(*f_iomBase, filepath.Dir(name)), 0o755); err != nil {
					t.Fatal(err)
				}
				cliTWrite(t, *f_iomBase, name, "")
			}

			if diff := cmp.Diff(tc.want, iomCompleter(tc.input)); diff != "" {
				t.Errorf("completions of %q (-want +got):\n%s", tc.input, diff)
			}
		})
	}
}
