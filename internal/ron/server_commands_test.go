// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewCommandAssignsIDs(t *testing.T) {
	s := newCCTestServer()

	for want := 1; want <= 3; want++ {
		c := &Command{Command: []string{"echo", "hello"}}
		if id := s.NewCommand(c); id != want || c.ID != want {
			t.Fatalf("NewCommand = %d with command ID %d, want %d", id, c.ID, want)
		}
	}

	got := s.GetCommand(2)
	if got == nil || got.ID != 2 || !reflect.DeepEqual(got.Command, []string{"echo", "hello"}) {
		t.Fatalf("GetCommand(2) = %+v, want the stored command", got)
	}
}

func TestGetCommandReturnsCopy(t *testing.T) {
	s := newCCTestServer()
	id := s.NewCommand(&Command{Command: []string{"echo", "hello"}, Prefix: "p"})

	got := s.GetCommand(id)
	got.Command[0] = "changed"
	got.Prefix = "changed"

	if again := s.GetCommand(id); again.Command[0] != "echo" || again.Prefix != "p" {
		t.Fatalf("change to the copy changed the server command: %+v", again)
	}

	if got := s.GetCommand(id + 1); got != nil {
		t.Fatalf("GetCommand for an unknown ID = %+v, want nil", got)
	}
}

func TestGetCommandsReturnsCopies(t *testing.T) {
	s := newCCTestServer()
	a := s.NewCommand(&Command{Command: []string{"a"}})
	b := s.NewCommand(&Command{Command: []string{"b"}})

	got := s.GetCommands()
	if len(got) != 2 || got[a].Command[0] != "a" || got[b].Command[0] != "b" {
		t.Fatalf("GetCommands = %v, want commands %d and %d", commandIDs(got), a, b)
	}

	got[a].Command[0] = "changed"
	delete(got, b)

	again := s.GetCommands()
	if len(again) != 2 || again[a].Command[0] != "a" {
		t.Fatalf("change to the copies changed the server commands: %v", commandIDs(again))
	}
}

func TestDeleteCommand(t *testing.T) {
	s := newCCTestServer()
	a := s.NewCommand(&Command{})
	b := s.NewCommand(&Command{})

	if err := s.DeleteCommand(a); err != nil {
		t.Fatalf("DeleteCommand(%d): %v", a, err)
	}
	if s.GetCommand(a) != nil || s.GetCommand(b) == nil {
		t.Fatalf("commands after delete = %v, want only %d", commandIDs(s.GetCommands()), b)
	}

	if err := s.DeleteCommand(a); err == nil {
		t.Fatal("DeleteCommand for an unknown ID succeeded")
	}
}

func TestDeleteCommandsByPrefix(t *testing.T) {
	// no NewCommand: its goroutine races with the error text of DeleteCommands
	s := newCCTestServer()
	for id, prefix := range map[int]string{1: "a", 2: "b", 3: "a", 4: "", 5: "ab"} {
		s.commands[id] = &Command{ID: id, Prefix: prefix}
	}

	if err := s.DeleteCommands("a"); err != nil {
		t.Fatalf("DeleteCommands(a): %v", err)
	}

	if got := commandIDs(s.GetCommands()); !reflect.DeepEqual(got, []int{2, 4, 5}) {
		t.Fatalf("commands after DeleteCommands(a) = %v, want [2 4 5]", got)
	}

	if err := s.DeleteCommands("missing"); err == nil {
		t.Fatal("DeleteCommands for a prefix with no commands succeeded")
	}
}

func TestClearCommandsResetsIDs(t *testing.T) {
	s := newCCTestServer()
	s.commands[4] = &Command{ID: 4}
	s.commands[5] = &Command{ID: 5}
	s.commandCounter = 5
	c := &client{Client: &Client{UUID: "client"}, maxCommandID: 5}
	s.clients["client"] = c

	s.ClearCommands()

	if c.maxCommandID != 0 {
		t.Fatalf("client maxCommandID = %d, want 0", c.maxCommandID)
	}
	if got := s.GetCommands(); len(got) != 0 {
		t.Fatalf("commands after clear = %v, want none", commandIDs(got))
	}

	// the client has no connection, so it must not get the new command
	delete(s.clients, "client")

	if id := s.NewCommand(&Command{}); id != 1 {
		t.Fatalf("first ID after clear = %d, want 1", id)
	}
}

// cc clear commands sets the IDs back, but not the serials. A client can tell
// a new command from an old one with the same ID, and Copy keeps the serial.
func TestClearCommandsKeepsSerials(t *testing.T) {
	s := newCCTestServer()
	s.commandSerial = 100

	old := &Command{Command: []string{"cat", "/tmp/value"}}
	s.NewCommand(old)
	s.ClearCommands()
	again := &Command{Command: []string{"cat", "/tmp/value"}}
	s.NewCommand(again)

	if old.ID != again.ID {
		t.Fatalf("IDs %v and %v, want the same ID after clear", old.ID, again.ID)
	}
	if old.Serial != 101 || again.Serial != 102 {
		t.Fatalf("serials %v and %v, want 101 and 102", old.Serial, again.Serial)
	}
	if c := s.GetCommand(again.ID); c == nil || c.Serial != again.Serial {
		t.Fatalf("Copy has serial %v, want %v", c.Serial, again.Serial)
	}

	// a new server does not reuse the serials of an old one
	s2, err := newServer(t.TempDir(), "ns", nil, time.Hour, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Destroy()
	if s2.commandSerial < uint64(time.Now().Add(-time.Hour).UnixNano()) {
		t.Fatalf("new server starts at serial %v", s2.commandSerial)
	}
}

func TestGetResponseFormat(t *testing.T) {
	s := &Server{path: t.TempDir(), subpath: "ns"}
	writeResponse(t, s, 1, sessionUUID, map[string]string{"stdout": "out", "stderr": "err", "exitcode": "0"})
	writeResponse(t, s, 2, sessionUUID, map[string]string{"stdout": "two"})

	want := "1/" + sessionUUID + "/stderr:\nerr\n1/" + sessionUUID + "/stdout:\nout\n"
	if got, err := s.GetResponse(1, false); err != nil || got != want {
		t.Errorf("GetResponse(1, false) = %q, %v; want %q", got, err, want)
	}

	if got, err := s.GetResponse(1, true); err != nil || got != "err\nout\n" {
		t.Errorf("GetResponse(1, true) = %q, %v; want %q", got, err, "err\nout\n")
	}

	want += "2/" + sessionUUID + "/stdout:\ntwo\n"
	if got, err := s.GetResponses(false); err != nil || got != want {
		t.Errorf("GetResponses(false) = %q, %v; want %q", got, err, want)
	}

	if _, err := s.GetResponse(3, false); err == nil || err.Error() != "no responses for 3" {
		t.Errorf("GetResponse(3) error = %v, want no responses for 3", err)
	}
}

// Bug: after "clear cc commands", the new command 1 had the responses and the
// exit code of the old one.
func TestNewCommandDeletesOldResponses(t *testing.T) {
	s := newCCTestServer()
	s.path = t.TempDir()
	one, two := s.NewCommand(&Command{}), s.NewCommand(&Command{})
	for _, id := range []int{one, two} {
		writeResponse(t, s, id, "guest", map[string]string{"stdout": "old", "exitcode": "3"})
	}
	s.ClearCommands()
	mustExist(t, s.responsePath(&one))

	if id := s.NewCommand(&Command{}); id != one {
		t.Fatalf("first ID after the clear = %d, want %d", id, one)
	}
	mustNotExist(t, s.responsePath(&one))
	mustExist(t, s.responsePath(&two))

	// a guest can leave many files, so the first delete holds no lock
	var free []bool
	removeAll = func(path string) error {
		// the goroutine of the command before this one can hold the lock for a moment
		var ok bool
		for i := 0; i < 100 && !ok; i++ {
			if ok = s.commandLock.TryLock(); ok {
				s.commandLock.Unlock()
			} else {
				time.Sleep(time.Millisecond)
			}
		}
		free = append(free, ok)
		return os.RemoveAll(path)
	}
	t.Cleanup(func() { removeAll = os.RemoveAll })
	s.NewCommand(&Command{})
	mustNotExist(t, s.responsePath(&two))
	if want := []bool{true, false}; !slices.Equal(free, want) {
		t.Errorf("no lock during the deletes = %v, want %v", free, want)
	}

	// the command is posted also when the delete fails
	s.path = t.TempDir()
	writeStaged(t, s.path, RESPONSE_PATH, "a file")
	warnings := captureWarnings(t)
	if id := s.NewCommand(&Command{}); s.GetCommand(id) == nil {
		t.Errorf("command %d is not posted", id)
	}
	if w := warnings(); len(w) != 1 || !strings.Contains(w[0], "unable to delete the old responses to command 3") {
		t.Errorf("log = %q, want one line about the old responses", w)
	}
}

// Bug: two new commands at the same time took the same next ID for the first delete.
// The slower one then deleted the responses to the command of the other one.
func TestNewCommandsKeepResponses(t *testing.T) {
	s := newCCTestServer()
	s.path = t.TempDir()

	const n = 8
	var calls atomic.Int32
	removeAll = func(path string) error {
		if s.commandLock.TryLock() {
			s.commandLock.Unlock()
			time.Sleep(time.Duration(calls.Add(1)) * 2 * time.Millisecond)
		}
		return os.RemoveAll(path)
	}
	t.Cleanup(func() { removeAll = os.RemoveAll })

	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := s.NewCommand(&Command{})
			writeResponse(t, s, id, "guest", map[string]string{"stdout": "new"})
		}()
	}
	wg.Wait()

	for id := 1; id <= n; id++ {
		mustExist(t, s.responsePath(&id))
	}
}

// Bug: the responses did not show a received file whose name ends in exitcode.
func TestGetResponseShowsReceivedFiles(t *testing.T) {
	s := &Server{path: t.TempDir(), subpath: "ns"}
	writeResponse(t, s, 1, "guest", map[string]string{"exitcode": "7", "a/exitcode": "a", "my-exitcode": "b", "stdout": "c"})

	want := "1/guest/a/exitcode:\na\n1/guest/my-exitcode:\nb\n1/guest/stdout:\nc\n"
	for name, get := range map[string]func(raw bool) (string, error){
		"GetResponse":  func(raw bool) (string, error) { return s.GetResponse(1, raw) },
		"GetResponses": s.GetResponses,
	} {
		if got, err := get(false); err != nil || got != want {
			t.Errorf("%v(false) = %q, %v; want %q", name, got, err, want)
		}
		if got, err := get(true); err != nil || got != "a\nb\nc\n" {
			t.Errorf("%v(true) = %q, %v; want %q", name, got, err, "a\nb\nc\n")
		}
	}
}

func TestDeleteResponse(t *testing.T) {
	s := &Server{path: t.TempDir()}
	writeResponse(t, s, 1, sessionUUID, map[string]string{"stdout": "one"})
	writeResponse(t, s, 2, sessionUUID, map[string]string{"stdout": "two"})

	if err := s.DeleteResponse(1); err != nil {
		t.Fatalf("DeleteResponse(1): %v", err)
	}

	one, two := 1, 2
	mustNotExist(t, s.responsePath(&one))
	mustExist(t, s.responsePath(&two))
}

func TestDeleteResponsesByPrefix(t *testing.T) {
	s := newCCTestServer()
	s.path = t.TempDir()
	s.commands[1] = &Command{ID: 1, Prefix: "a"}
	s.commands[2] = &Command{ID: 2, Prefix: "b"}
	s.commands[3] = &Command{ID: 3, Prefix: "a"}
	s.commands[4] = &Command{ID: 4, Prefix: "ab"}

	ids := []int{1, 2, 3, 4}
	for _, id := range ids {
		writeResponse(t, s, id, sessionUUID, map[string]string{"stdout": "out"})
	}

	if err := s.DeleteResponses("a"); err != nil {
		t.Fatalf("DeleteResponses(a): %v", err)
	}

	mustNotExist(t, s.responsePath(&ids[0]))
	mustExist(t, s.responsePath(&ids[1]))
	mustNotExist(t, s.responsePath(&ids[2]))
	mustExist(t, s.responsePath(&ids[3]))

	if err := s.DeleteResponses("missing"); err == nil {
		t.Fatal("DeleteResponses for a prefix with no commands succeeded")
	}
	mustExist(t, s.responsePath(&ids[1]))
}

func TestClearResponsesRemovesAll(t *testing.T) {
	s := &Server{path: t.TempDir(), subpath: "ns"}
	writeResponse(t, s, 1, sessionUUID, map[string]string{"stdout": "one"})
	writeResponse(t, s, 2, "other", map[string]string{"stdout": "two"})

	if err := s.ClearResponses(); err != nil {
		t.Fatalf("ClearResponses: %v", err)
	}
	mustNotExist(t, s.responsePath(nil))
}

func TestGetExitCode(t *testing.T) {
	s := &Server{
		path: t.TempDir(),
		clients: map[string]*client{
			sessionUUID: {Client: &Client{UUID: sessionUUID, Hostname: "guest"}},
		},
	}
	writeResponse(t, s, 1, sessionUUID, map[string]string{"exitcode": "7\n"})
	writeResponse(t, s, 2, sessionUUID, map[string]string{"stdout": "no exit code"})
	writeResponse(t, s, 3, sessionUUID, map[string]string{"exitcode": "not a number"})
	writeResponse(t, s, 4, sessionUUID, map[string]string{"exitcode/x": "7"})

	for _, name := range []string{sessionUUID, "guest"} {
		if got, err := s.GetExitCode(1, name); err != nil || got != 7 {
			t.Errorf("GetExitCode(1, %v) = %d, %v; want 7", name, got, err)
		}
	}

	for _, tc := range []struct {
		id   int
		name string
	}{
		{1, "unknown"},
		{2, sessionUUID},
		{3, sessionUUID},
		{4, sessionUUID},
	} {
		if got, err := s.GetExitCode(tc.id, tc.name); err == nil {
			t.Errorf("GetExitCode(%d, %v) = %d, nil; want an error", tc.id, tc.name, got)
		}
	}
}

func TestGetProcessesSorted(t *testing.T) {
	s := &Server{clients: map[string]*client{
		sessionUUID: {Client: &Client{UUID: sessionUUID, Processes: map[int]*Process{
			30: {PID: 30}, 10: {PID: 10}, 20: {PID: 20},
		}}},
	}}

	got, err := s.GetProcesses(sessionUUID)
	if err != nil {
		t.Fatalf("GetProcesses: %v", err)
	}

	var pids []int
	for _, p := range got {
		pids = append(pids, p.PID)
	}
	if !reflect.DeepEqual(pids, []int{10, 20, 30}) {
		t.Fatalf("GetProcesses PIDs = %v, want [10 20 30]", pids)
	}

	if _, err := s.GetProcesses("unknown"); err == nil {
		t.Fatal("GetProcesses for an unknown UUID succeeded")
	}
}

func TestGetClientsReturnsDeepCopies(t *testing.T) {
	c := &Client{
		UUID:      sessionUUID,
		IPs:       []string{"10.0.0.1"},
		MACs:      []string{"00:11:22:33:44:55"},
		Processes: map[int]*Process{1: {PID: 1}},
	}
	s := &Server{clients: map[string]*client{sessionUUID: {Client: c}}}

	got := s.GetClients()[sessionUUID]
	got.IPs[0] = "10.0.0.2"
	got.MACs[0] = "66:77:88:99:aa:bb"
	delete(got.Processes, 1)
	got.Processes[2] = &Process{PID: 2}

	if c.IPs[0] != "10.0.0.1" || c.MACs[0] != "00:11:22:33:44:55" {
		t.Fatalf("change to the copy changed the client addresses: %v %v", c.IPs, c.MACs)
	}
	if len(c.Processes) != 1 || c.Processes[1] == nil {
		t.Fatalf("change to the copy changed the client processes: %v", c.Processes)
	}
}

func TestHasClientAndClients(t *testing.T) {
	s := &Server{clients: map[string]*client{}}

	if s.HasClient(sessionUUID) || s.Clients() != 0 {
		t.Fatal("empty server reports a client")
	}

	for _, u := range []string{sessionUUID, "other"} {
		s.clients[u] = &client{Client: &Client{UUID: u}}
	}

	if !s.HasClient(sessionUUID) || !s.HasClient("other") || s.HasClient("missing") {
		t.Fatal("HasClient does not agree with the client list")
	}
	if n := s.Clients(); n != 2 {
		t.Fatalf("Clients = %d, want 2", n)
	}
}

// filesSendServer returns a server whose base folder has these files:
// ns/sub.txt, ns/a.cfg, ns/g1.log, ns/g2.log, base.txt, and b.cfg.
func filesSendServer(t *testing.T) *Server {
	t.Helper()

	base := t.TempDir()
	for _, name := range []string{"ns/sub.txt", "ns/a.cfg", "ns/g1.log", "ns/g2.log", "base.txt", "b.cfg"} {
		writeStaged(t, filepath.Join(base, filepath.Dir(name)), filepath.Base(name), "data")
	}

	return &Server{path: base, subpath: "ns"}
}

func TestNewFilesSendCommand(t *testing.T) {
	s := filesSendServer(t)

	for _, tc := range []struct {
		file string
		want []string
	}{
		{"sub.txt", []string{"sub.txt"}},
		{"base.txt", []string{"base.txt"}},
		{"*.cfg", []string{"a.cfg"}},
		{"*.log", []string{"g1.log", "g2.log"}},
		{"../b.cfg", []string{"../b.cfg"}},
		{"..", []string{".."}},
		{filepath.Join(s.path, "ns", "sub.txt"), []string{filepath.Join(s.path, "ns", "sub.txt")}},
	} {
		cmd, err := s.NewFilesSendCommand([]string{tc.file})
		if err != nil {
			t.Errorf("NewFilesSendCommand(%v): %v", tc.file, err)
			continue
		}
		if !reflect.DeepEqual(cmd.FilesSend, tc.want) {
			t.Errorf("NewFilesSendCommand(%v) FilesSend = %v, want %v", tc.file, cmd.FilesSend, tc.want)
		}
	}
}

func TestNewFilesSendCommandErrors(t *testing.T) {
	s := filesSendServer(t)

	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	// the name of this folder starts with the name of the files folder
	writeStaged(t, s.path+"2", "sibling.txt", "data")

	sibling := filepath.Base(s.path) + "2/sibling.txt"
	onlyFrom := "can only send files from " + s.path
	for file, want := range map[string]string{
		outside:                  onlyFrom,
		s.path + "2/sibling.txt": onlyFrom,
		s.path + "*/sibling.txt": onlyFrom,
		"../" + sibling:          onlyFrom, // from the files folder
		"../../" + sibling:       onlyFrom, // from the subpath
		"missing.txt":            "no such file",
		"*.missing":              "no such file",
	} {
		if _, err := s.NewFilesSendCommand([]string{file}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("NewFilesSendCommand(%v) error = %v, want %q", file, err, want)
		}
	}
}

func TestIsSubdir(t *testing.T) {
	base := filepath.FromSlash("/srv/files")

	for _, tc := range []struct {
		dir  string
		want bool
	}{
		{"/srv/files/ns", true},
		{"/srv/files/ns/" + RESPONSE_PATH, true},
		{"/srv/files/..ns", true},
		{"/srv/files", false},
		{"/srv/files/", false},
		{"/srv/files/ns/..", false},
		{"/srv", false},
		{"/srv/other", false},
		{"/srv/files-other", false},
		{"relative", false},
	} {
		if got := isSubdir(base, filepath.FromSlash(tc.dir)); got != tc.want {
			t.Errorf("isSubdir(%v, %v) = %v, want %v", base, tc.dir, got, tc.want)
		}
	}
}
