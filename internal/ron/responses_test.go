// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"bytes"
	"encoding/gob"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

func writeResponse(t *testing.T, s *Server, id int, uuid string, files map[string]string) {
	t.Helper()

	dir := filepath.Join(s.responsePath(&id), uuid)
	if err := os.MkdirAll(dir, 0775); err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0775); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0660); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGetClientResponses(t *testing.T) {
	s := &Server{path: t.TempDir()}

	// 10 sorts after 2 numerically but before it lexically
	writeResponse(t, s, 10, "aaa", map[string]string{"stdout": "ten"})
	writeResponse(t, s, 2, "bbb", map[string]string{"stdout": "b-out", "stderr": "b-err", "exitcode": "7"})
	writeResponse(t, s, 2, "aaa", map[string]string{
		"stdout":   "1/aaa/stdout:\nfoo/bar\n",
		"stderr":   "2/bbb/stderr:\n",
		"exitcode": "0",
		"recv.txt": "received file",
	})

	want := []ClientResponse{
		{ID: 2, UUID: "aaa", Stdout: "1/aaa/stdout:\nfoo/bar\n", Stderr: "2/bbb/stderr:\n"},
		{ID: 2, UUID: "bbb", Stdout: "b-out", Stderr: "b-err"},
		{ID: 10, UUID: "aaa", Stdout: "ten"},
	}

	got, err := s.GetClientResponses(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("all: got %#v, want %#v", got, want)
	}

	id := 2
	got, err = s.GetClientResponses(&id)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want[:2]) {
		t.Fatalf("id 2: got %#v, want %#v", got, want[:2])
	}
}

func TestGetClientResponsesReceivedDirs(t *testing.T) {
	s := &Server{path: t.TempDir()}

	// cc recv of /stdout/report.txt and /stderr/log.txt creates directories
	writeResponse(t, s, 1, "aaa", map[string]string{
		"stdout/report.txt": "report",
		"stderr/log.txt":    "log",
	})
	writeResponse(t, s, 2, "aaa", map[string]string{"stdout": "out"})

	want := []ClientResponse{
		{ID: 1, UUID: "aaa"},
		{ID: 2, UUID: "aaa", Stdout: "out"},
	}

	got, err := s.GetClientResponses(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestGetClientResponsesMissing(t *testing.T) {
	s := &Server{path: t.TempDir()}

	got, err := s.GetClientResponses(nil)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("got %#v, %v; want empty non-nil slice", got, err)
	}

	id := 5
	if _, err := s.GetClientResponses(&id); !errors.Is(err, ErrNoResponses) {
		t.Fatalf("missing id: error = %v, want %v", err, ErrNoResponses)
	}

	t.Run("response folder is a file", func(t *testing.T) {
		s := &Server{path: t.TempDir()}
		writeStaged(t, s.path, RESPONSE_PATH, "data")

		for _, id := range []*int{nil, &id} {
			if got, err := s.GetClientResponses(id); !errors.Is(err, syscall.ENOTDIR) {
				t.Errorf("got %#v, %v; want %v", got, err, syscall.ENOTDIR)
			}
		}
	})

	t.Run("file between the client folders", func(t *testing.T) {
		s := &Server{path: t.TempDir()}
		writeResponse(t, s, 1, "client", map[string]string{"stdout": "out"})
		writeStaged(t, filepath.Join(s.responsePath(nil), "1"), "a-file", "data")

		got, err := s.GetClientResponses(nil)
		if want := []ClientResponse{{ID: 1, UUID: "client", Stdout: "out"}}; err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("got %#v, %v; want %#v", got, err, want)
		}
	})
}

// A response that the server cannot write gives one error, and the client did
// respond, so the command is still counted.
func TestWriteResponseErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		// file and folder are paths below the files folder
		file, folder string
		wantLog      string
	}{
		"response folder is a file": {file: RESPONSE_PATH, wantLog: "could not record response 1 for client"},
		"client folder is a file":   {file: RESPONSE_PATH + "/1/client", wantLog: "could not record response 1 for client"},
		"exitcode is a folder":      {folder: RESPONSE_PATH + "/1/client/exitcode", wantLog: "could not record exit code 1 for client"},
		"stdout is a folder":        {folder: RESPONSE_PATH + "/1/client/stdout", wantLog: "could not record stdout 1 for client"},
		"stderr is a folder":        {folder: RESPONSE_PATH + "/1/client/stderr", wantLog: "could not record stderr 1 for client"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSessionServer(t)
			s.commands[1] = &Command{ID: 1}
			if tc.file != "" {
				path := filepath.Join(s.path, tc.file)
				writeStaged(t, filepath.Dir(path), filepath.Base(path), "data")
			} else if err := os.MkdirAll(filepath.Join(s.path, tc.folder), 0o755); err != nil {
				t.Fatal(err)
			}
			warnings := captureWarnings(t)

			s.queueResponse(&Client{UUID: "client", Responses: []*Response{
				{ID: 1, Stdout: "out", Stderr: "err", RecordExitCode: true},
			}})
			polltest.Until(t, "the command is counted", func() bool {
				return slices.Equal(s.GetCommand(1).CheckedIn, []string{"client"})
			})

			if w := warnings(); len(w) != 1 || !strings.Contains(w[0], tc.wantLog) {
				t.Errorf("log = %q, want one line with %q", w, tc.wantLog)
			}
		})
	}
}

func TestRecvFileWithoutResponseDir(t *testing.T) {
	s := &Server{path: t.TempDir()}
	writeStaged(t, s.path, RESPONSE_PATH, "data")

	err := s.recvFile("client", &File{ID: 1, Name: "f", Data: []byte("x"), EOF: true}, map[string]string{})
	if !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("recvFile error = %v, want %v", err, syscall.ENOTDIR)
	}
}

func TestGetClientInfoSorted(t *testing.T) {
	s := &Server{clients: map[string]*client{}}
	for _, u := range []string{"c", "a", "b"} {
		s.clients[u] = &client{Client: &Client{UUID: u, IPs: []string{"10.0.0." + strconv.Itoa(len(u))}}}
	}

	got := s.GetClientInfo()
	if len(got) != 3 || got[0].UUID != "a" || got[1].UUID != "b" || got[2].UUID != "c" {
		t.Fatalf("unexpected order: %#v", got)
	}
}

func TestDataTypesGobRoundTrip(t *testing.T) {
	gob.Register([]Command{})
	gob.Register([]ClientInfo{})
	gob.Register([]ClientResponse{})

	for _, v := range []interface{}{
		[]Command{{ID: 1, Command: []string{"echo", "hi"}, Filter: &Filter{UUID: "a"}}},
		[]ClientInfo{{UUID: "a", IPs: []string{"10.0.0.1"}}},
		[]ClientResponse{{ID: 1, UUID: "a", Stdout: "out", Stderr: "err"}},
	} {
		var buf bytes.Buffer
		if err := gob.NewEncoder(&buf).Encode(&struct{ Data interface{} }{v}); err != nil {
			t.Fatal(err)
		}

		var out struct{ Data interface{} }
		if err := gob.NewDecoder(&buf).Decode(&out); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(out.Data, v) {
			t.Fatalf("got %#v, want %#v", out.Data, v)
		}
	}
}
