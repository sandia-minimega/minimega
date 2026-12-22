// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"bytes"
	"encoding/gob"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"pgregory.net/rapid"
)

func newTestServer(t *testing.T, base, subpath string) *Server {
	t.Helper()

	s, err := NewServer(base, subpath, nil)
	if err != nil {
		t.Fatalf("NewServer(%q, %q): %v", base, subpath, err)
	}

	return s
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("%v: want not exist, got err = %v", path, err)
	}
}

func mustExist(t *testing.T, path string) os.FileInfo {
	t.Helper()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("%v: want exist, got err = %v", path, err)
	}

	return info
}

// writeResponse sends a response through the response handler and waits until
// the handler records it on disk.
func writeStdoutResponse(t *testing.T, s *Server, id int, uuid, stdout string) {
	t.Helper()

	s.responses <- &Client{
		UUID: uuid,
		Responses: []*Response{
			{ID: id, Stdout: stdout, ExitCode: 0, RecordExitCode: true},
		},
	}

	path := filepath.Join(s.responsePath(&id), uuid, "stdout")

	// the file exists before its content is written, so wait for the content
	polltest.Until(t, "the response handler to write "+path, func() bool {
		data, err := os.ReadFile(path)
		return err == nil && string(data) == stdout
	})
}

func TestNewServerDoesNotCreateResponseDir(t *testing.T) {
	base := t.TempDir()

	s := newTestServer(t, base, "ns")
	defer s.Destroy()

	mustNotExist(t, filepath.Join(base, "ns"))
}

func TestNewServerDefaultNamespaceDoesNotCreateResponseDir(t *testing.T) {
	base := t.TempDir()

	s := newTestServer(t, base, "")
	defer s.Destroy()

	mustExist(t, base)
	mustNotExist(t, filepath.Join(base, RESPONSE_PATH))
}

func TestReadersWithoutResponseDir(t *testing.T) {
	base := t.TempDir()

	s := newTestServer(t, base, "ns")
	defer s.Destroy()

	for _, raw := range []bool{false, true} {
		res, err := s.GetResponses(raw)
		if err != nil || res != "" {
			t.Errorf("GetResponses(%v) = %q, %v; want \"\", nil", raw, res, err)
		}
	}

	if _, err := s.GetResponse(1, false); err == nil || !strings.Contains(err.Error(), "no responses for 1") {
		t.Errorf("GetResponse(1) error = %v; want no responses for 1", err)
	}

	if err := s.DeleteResponse(1); err != nil {
		t.Errorf("DeleteResponse(1) = %v; want nil", err)
	}

	if err := s.ClearResponses(); err != nil {
		t.Errorf("ClearResponses() = %v; want nil", err)
	}

	mustNotExist(t, filepath.Join(base, "ns"))
}

func TestResponseWriteCreatesResponseDir(t *testing.T) {
	base := t.TempDir()

	// a folder made with the old NewServer mode, to compare after the umask
	ref := filepath.Join(base, "ref")
	if err := os.Mkdir(ref, 0o775); err != nil {
		t.Fatal(err)
	}
	want := mustExist(t, ref).Mode().Perm()

	s := newTestServer(t, base, "ns")

	writeStdoutResponse(t, s, 1, "client-1", "hello")

	for _, dir := range []string{filepath.Join(base, "ns"), s.responsePath(nil)} {
		if got := mustExist(t, dir).Mode().Perm(); got != want {
			t.Errorf("%v: mode = %v; want %v", dir, got, want)
		}
	}

	res, err := s.GetResponses(false)
	if err != nil {
		t.Fatalf("GetResponses: %v", err)
	}

	if !strings.Contains(res, "hello") {
		t.Errorf("GetResponses = %q; want it to contain hello", res)
	}

	if code, err := s.GetExitCode(1, "client-1"); err == nil {
		t.Errorf("GetExitCode for unknown client = %v, nil; want error", code)
	}

	s.Destroy()

	// responses remain after destroy, so the subpath folder stays
	mustExist(t, filepath.Join(s.responsePath(nil), "1", "client-1", "stdout"))
}

// A transfer that stopped leaves a temporary file. The next transfer of a
// shorter file must not keep its tail, and must remove the old file.
func TestFileRecvReplacesLongerPartial(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "file.txt")
	stale := dst + ".partial-old"
	if err := os.WriteFile(stale, []byte("old data that is longer"), 0o660); err != nil {
		t.Fatal(err)
	}
	tmp := stale

	for _, f := range []*File{
		{Name: "file.txt", Perm: 0o660, Data: []byte("ne"), Offset: 0},
		{Name: "file.txt", Perm: 0o660, Data: []byte("w"), Offset: 2, EOF: true},
	} {
		if err := f.Recv(dst, &tmp); err != nil {
			t.Fatal(err)
		}
	}

	if got, err := os.ReadFile(dst); err != nil || string(got) != "new" {
		t.Fatalf("received file = %q, %v; want new", got, err)
	}
	if _, err := os.Stat(stale); err == nil {
		t.Fatal("the temporary file of the stopped transfer stays")
	}
	if tmp != "" {
		t.Fatalf("tmp = %q after the last chunk, want empty", tmp)
	}
}

// The temporary file of one file must not be the name of another file of the
// same transfer. With FilesSend a.partial and a, the second transfer must not
// delete or rename the first file.
func TestFileRecvTempNameDoesNotHitOtherFile(t *testing.T) {
	dir := t.TempDir()
	partial, a := filepath.Join(dir, "a.partial"), filepath.Join(dir, "a")

	var t1, t2 string
	steps := []struct {
		f   *File
		dst string
		tmp *string
	}{
		{&File{Name: "a.partial", Perm: 0o660, Data: []byte("P"), EOF: true}, partial, &t1},
		{&File{Name: "a", Perm: 0o660, Data: []byte("A1"), Offset: 0}, a, &t2},
		{&File{Name: "a", Perm: 0o660, Data: []byte("A2"), Offset: 2, EOF: true}, a, &t2},
	}
	for _, st := range steps {
		if err := st.f.Recv(st.dst, st.tmp); err != nil {
			t.Fatal(err)
		}
	}

	if got, err := os.ReadFile(partial); err != nil || string(got) != "P" {
		t.Fatalf("a.partial = %q, %v; want P", got, err)
	}
	if got, err := os.ReadFile(a); err != nil || string(got) != "A1A2" {
		t.Fatalf("a = %q, %v; want A1A2", got, err)
	}
}

// A chunk after offset 0 needs the chunk that started the file.
func TestFileRecvNeedsFirstChunk(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "file.txt")
	var tmp string

	f := &File{Name: "file.txt", Perm: 0o660, Data: []byte("x"), Offset: 4, EOF: true}
	if err := f.Recv(dst, &tmp); err == nil {
		t.Fatal("Recv accepted a chunk without the first chunk")
	}
	if _, err := os.Stat(dst); err == nil {
		t.Fatal("a file with a hole was installed")
	}
}

func TestDestroyRemovesEmptySubpathDir(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, s *Server) error
	}{
		{"no responses", func(t *testing.T, s *Server) error { return nil }},
		{"cleared responses", func(t *testing.T, s *Server) error {
			writeStdoutResponse(t, s, 1, "client-1", "hello")
			return s.ClearResponses()
		}},
		{"deleted response", func(t *testing.T, s *Server) error {
			writeStdoutResponse(t, s, 1, "client-1", "hello")
			return s.DeleteResponse(1)
		}},
		{"empty response dir", func(t *testing.T, s *Server) error {
			return os.MkdirAll(s.responsePath(nil), 0o775)
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()

			s := newTestServer(t, base, "ns")

			if err := tt.setup(t, s); err != nil {
				t.Fatal(err)
			}

			s.Destroy()

			mustNotExist(t, filepath.Join(base, "ns"))
			mustExist(t, base)
		})
	}
}

func TestDestroyKeepsNonEmptySubpathDir(t *testing.T) {
	base := t.TempDir()
	keep := filepath.Join(base, "ns", "minirouter-r1")

	s := newTestServer(t, base, "ns")

	if err := os.MkdirAll(filepath.Dir(keep), 0o775); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(keep, []byte("conf"), 0o644); err != nil {
		t.Fatal(err)
	}

	s.Destroy()

	mustExist(t, keep)

	t.Run("response folder is a file", func(t *testing.T) {
		s := newTestServer(t, t.TempDir(), "ns")
		writeStaged(t, filepath.Dir(s.responsePath(nil)), RESPONSE_PATH, "data")

		s.Destroy()

		mustExist(t, s.responsePath(nil))
	})
}

func TestDestroyNeverRemovesBaseDir(t *testing.T) {
	for _, subpath := range []string{"", ".", "ns/.."} {
		t.Run(subpath, func(t *testing.T) {
			base := t.TempDir()

			s := newTestServer(t, base, subpath)
			s.Destroy()

			mustExist(t, base)
		})
	}
}

// A subpath that climbs out of the base must not let Destroy remove the base
// itself or an empty folder next to it.
func TestDestroyStaysInsideBaseDir(t *testing.T) {
	t.Run("response folder is the base", func(t *testing.T) {
		base := filepath.Join(t.TempDir(), RESPONSE_PATH)
		if err := os.Mkdir(base, 0775); err != nil {
			t.Fatal(err)
		}

		s := newTestServer(t, base, "..")
		s.Destroy()

		mustExist(t, base)
	})

	t.Run("response folder is next to the base", func(t *testing.T) {
		root := t.TempDir()
		base := filepath.Join(root, "files")
		sibling := filepath.Join(root, "other", RESPONSE_PATH)

		for _, dir := range []string{base, sibling} {
			if err := os.MkdirAll(dir, 0775); err != nil {
				t.Fatal(err)
			}
		}

		s := newTestServer(t, base, "../other")
		s.Destroy()

		mustExist(t, sibling)
	})
}

func TestDestroyIsIdempotent(t *testing.T) {
	base := t.TempDir()

	s := newTestServer(t, base, "ns")
	s.Destroy()
	s.Destroy()

	mustNotExist(t, filepath.Join(base, "ns"))
	mustExist(t, base)
}

// The temporary name must fit when the name of the file is as long as the
// file system allows.
func TestFileRecvLongName(t *testing.T) {
	dst := filepath.Join(t.TempDir(), strings.Repeat("a", 250))

	var tmp string
	f := &File{Name: "long", Perm: 0o660, Data: []byte("x"), EOF: true}
	if err := f.Recv(dst, &tmp); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "x" {
		t.Fatalf("received file = %q, %v; want x", got, err)
	}
}

func TestFileWriteErrors(t *testing.T) {
	dir := t.TempDir()

	for name, tc := range map[string]struct {
		path string
		file File
		want string
	}{
		"folder":          {dir, File{Data: []byte("x")}, "is a directory"},
		"negative offset": {filepath.Join(dir, "f"), File{Data: []byte("x"), Offset: -1, Perm: 0o600}, "negative offset"},
	} {
		if err := tc.file.Write(tc.path); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: Write error = %v, want %v", name, err, tc.want)
		}
	}
}

// A file that SendFile splits, and that gob carries, is the same file after
// recvFile.
func TestSendRecvFileRoundTrip(t *testing.T) {
	const id, uuid, name = 3, "guest", "sub/file"
	base := t.TempDir()
	var n int

	rapid.Check(t, func(rt *rapid.T) {
		data := rapid.SliceOfN(rapid.Byte(), 0, 300).Draw(rt, "data")
		chunk := rapid.Int64Range(1, 100).Draw(rt, "chunk")
		// a umask of 022 does not change these modes
		mode := rapid.SampledFrom([]os.FileMode{0o600, 0o700, 0o755}).Draw(rt, "mode")

		n++
		src := filepath.Join(base, strconv.Itoa(n), "src")
		s := &Server{path: filepath.Join(base, strconv.Itoa(n), "files")}
		fpath := filepath.Join(src, name)
		if err := os.MkdirAll(filepath.Dir(fpath), 0o755); err != nil {
			rt.Fatal(err)
		}
		if err := os.WriteFile(fpath, data, 0o600); err != nil {
			rt.Fatal(err)
		}
		if err := os.Chmod(fpath, mode); err != nil {
			rt.Fatal(err)
		}

		var wire bytes.Buffer
		enc, dec := gob.NewEncoder(&wire), gob.NewDecoder(&wire)
		tmps := map[string]string{}

		err := SendFile(src, fpath, id, chunk, func(m *Message) error {
			if err := enc.Encode(m); err != nil {
				return err
			}
			var got Message
			if err := dec.Decode(&got); err != nil {
				return err
			}
			return s.recvFile(uuid, got.File, tmps)
		})
		if err != nil {
			rt.Fatalf("send: %v", err)
		}

		dst := filepath.Join(s.path, RESPONSE_PATH, strconv.Itoa(id), uuid, name)
		got, err := os.ReadFile(dst)
		if err != nil || !bytes.Equal(got, data) {
			rt.Fatalf("received %q, %v; want %q", got, err, data)
		}
		if fi, err := os.Stat(dst); err != nil || fi.Mode() != mode {
			rt.Fatalf("received mode %v, %v; want %v", fi.Mode(), err, mode)
		}
		if left := partials(t, filepath.Dir(dst)); len(left) != 0 || len(tmps) != 0 {
			rt.Fatalf("temporary files remain: %v, %v", left, tmps)
		}
	})
}
