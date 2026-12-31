package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
)

// setupFiles points the agent at a temp dir and a fresh file channel. The
// returned channel gets a value each time the agent writes to the server.
// tsess is the session that setupFiles made.
var tsess *session

func setupFiles(t *testing.T) (string, chan struct{}) {
	t.Helper()

	oldPath := *f_path
	*f_path = t.TempDir()
	tsess = newSession(nil)

	wrote := make(chan struct{}, 16)
	setEncoder(gob.NewEncoder(notifyWriter{wrote}))

	t.Cleanup(func() {
		setEncoder(nil)
		*f_path = oldPath
	})

	return filepath.Join(*f_path, "files"), wrote
}

type notifyWriter struct{ c chan struct{} }

func (w notifyWriter) Write(p []byte) (int, error) {
	select {
	case w.c <- struct{}{}:
	default:
	}
	return len(p), nil
}

func chunk(name string, off int64, data string, eof bool) *ron.Message {
	return &ron.Message{Type: ron.MESSAGE_FILE, File: &ron.File{
		Name: name, Perm: 0644, Offset: off, Data: []byte(data), EOF: eof,
	}}
}

// recv runs recvFiles and fails the test if it does not return.
func recv(t *testing.T, files []string, done chan struct{}) error {
	t.Helper()

	res := make(chan error, 1)
	go func() {
		res <- recvFiles(files, &session{done: done, conn: tsess.conn, files: tsess.files})
	}()

	select {
	case err := <-res:
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("recvFiles did not return")
		return nil
	}
}

func TestRecvFilesStopsWhenConnectionDrops(t *testing.T) {
	_, wrote := setupFiles(t)
	done := make(chan struct{})

	go func() {
		<-wrote
		close(done)
	}()

	if err := recv(t, []string{"a"}, done); err == nil {
		t.Fatal("recvFiles returned no error after the connection dropped")
	}
}

// Chunks left from an earlier transfer must not count as the new file.
func TestRecvFilesDropsStaleChunks(t *testing.T) {
	dir, wrote := setupFiles(t)
	tsess.files <- chunk("old", 0, "stale", true)

	go func() {
		<-wrote
		tsess.files <- chunk("a", 0, "fresh", true)
	}()

	if err := recv(t, []string{"a"}, make(chan struct{})); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(filepath.Join(dir, "a"))
	if err != nil || string(got) != "fresh" {
		t.Fatalf("got %q, %v", got, err)
	}
}

// A file named a.partial is a file of its own. The transfer of a must not
// touch it.
func TestRecvFilesLeavesOtherPartialName(t *testing.T) {
	dir, wrote := setupFiles(t)
	os.MkdirAll(dir, 0770)
	os.WriteFile(filepath.Join(dir, "a.partial"), []byte("mine"), 0644)

	go func() {
		<-wrote
		tsess.files <- chunk("a", 0, "ab", false)
		tsess.files <- chunk("a", 2, "cd", true)
	}()

	if err := recv(t, []string{"a"}, make(chan struct{})); err != nil {
		t.Fatal(err)
	}

	got, _ := os.ReadFile(filepath.Join(dir, "a"))
	if string(got) != "abcd" {
		t.Fatalf("got %q", got)
	}
	got, _ = os.ReadFile(filepath.Join(dir, "a.partial"))
	if string(got) != "mine" {
		t.Fatalf("a.partial = %q", got)
	}
}

// closeRec records that the session closed its connection.
type closeRec struct{ n atomic.Int32 }

func (c *closeRec) Close() error { c.n.Add(1); return nil }

// A transfer that stops while the server may still send chunks must close the
// connection. A later request would take the late chunks for its own file.
func TestRecvFilesDropsConnectionWhenTransferStops(t *testing.T) {
	cases := map[string]func(){
		"timeout":  func() {},
		"missing":  func() { tsess.files <- chunk("a", 4, "ef", true) },
		"io error": nil, // set below
	}
	cases["io error"] = func() { tsess.files <- chunk("a", 0, "x", true) }

	for name, feed := range cases {
		t.Run(name, func(t *testing.T) {
			dir, wrote := setupFiles(t)
			if name == "io error" {
				// a file where the parent directory should be
				os.WriteFile(dir, []byte("x"), 0644)
			}
			old := fileIdleTimeout
			fileIdleTimeout = 100 * time.Millisecond
			defer func() { fileIdleTimeout = old }()

			c := &closeRec{}
			tsess.conn = c
			go func() { <-wrote; feed() }()

			if err := recv(t, []string{"a"}, make(chan struct{})); err == nil {
				t.Fatal("no error")
			}
			if c.n.Load() != 1 {
				t.Fatalf("connection closed %v times, want 1", c.n.Load())
			}
		})
	}
}

// An answer from the server ends the transfer. The connection stays.
func TestRecvFilesKeepsConnectionWhenTransferEnds(t *testing.T) {
	dir, wrote := setupFiles(t)
	existing(t, dir, "old")
	c := &closeRec{}
	tsess.conn = c

	go func() {
		<-wrote
		m := chunk("a", 0, "", false)
		m.Error = "no such file"
		tsess.files <- m
	}()
	if err := recv(t, []string{"a"}, make(chan struct{})); err == nil {
		t.Fatal("the server error was lost")
	}

	for len(wrote) > 0 {
		<-wrote
	}
	go func() {
		<-wrote
		tsess.files <- &ron.Message{Type: ron.MESSAGE_FILE, File: &ron.File{Name: "a", Unchanged: true}}
	}()
	if err := recv(t, []string{"a"}, make(chan struct{})); err != nil {
		t.Fatal(err)
	}
	if c.n.Load() != 0 {
		t.Fatal("the connection was closed")
	}
}

// drop empties the queue, so mux does not block on a send to it.
func TestSessionDropFreesQueue(t *testing.T) {
	s := newSession(nil)
	for i := 0; i < cap(s.files); i++ {
		s.files <- chunk("a", 0, "x", false)
	}

	s.drop()

	select {
	case s.files <- chunk("a", 0, "x", false):
	default:
		t.Fatal("the queue is still full")
	}
	select {
	case <-s.done:
	default:
		t.Fatal("drop did not end the session")
	}
}

// A failed transfer leaves no temporary file.
func TestRecvFilesFailedTransferRemovesTemp(t *testing.T) {
	dir, wrote := setupFiles(t)

	go func() {
		<-wrote
		tsess.files <- chunk("a", 0, "ab", false)
		tsess.files <- chunk("a", 4, "ef", true)
	}()

	if err := recv(t, []string{"a"}, make(chan struct{})); err == nil || !strings.Contains(err.Error(), "offset 4, want 2") {
		t.Fatalf("unexpected error: %v", err)
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "*")); len(m) != 0 {
		t.Fatalf("files remain: %v", m)
	}
}

func TestRecvFilesServerError(t *testing.T) {
	_, wrote := setupFiles(t)

	go func() {
		<-wrote
		m := chunk("a", 0, "", false)
		m.Error = "no such file"
		tsess.files <- m
	}()

	err := recv(t, []string{"a"}, make(chan struct{}))
	if err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// A late chunk of an earlier transfer must not fail the file.
func TestRecvFilesSkipsOtherFile(t *testing.T) {
	dir, wrote := setupFiles(t)

	go func() {
		<-wrote
		tsess.files <- chunk("other", 0, "x", true)
		tsess.files <- chunk("a", 0, "fresh", true)
	}()

	if err := recv(t, []string{"a"}, make(chan struct{})); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(filepath.Join(dir, "a"))
	if err != nil || string(got) != "fresh" {
		t.Fatalf("got %q, %v", got, err)
	}
}

// Chunks of another file do not keep the wait alive.
func TestRecvFilesOtherFileDoesNotResetIdle(t *testing.T) {
	_, wrote := setupFiles(t)
	old := fileIdleTimeout
	fileIdleTimeout = 200 * time.Millisecond
	defer func() { fileIdleTimeout = old }()

	// the feeder must end before the cleanup replaces the channel
	files, stop, stopped := tsess.files, make(chan struct{}), make(chan struct{})
	defer func() { close(stop); <-stopped }()
	go func() {
		defer close(stopped)
		<-wrote
		for {
			select {
			case files <- chunk("other", 0, "x", false):
				time.Sleep(50 * time.Millisecond)
			case <-stop:
				return
			}
		}
	}()

	err := recv(t, []string{"a"}, make(chan struct{}))
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// A handler of a lost connection must not request a file.
func TestRecvFilesAfterConnectionLost(t *testing.T) {
	_, wrote := setupFiles(t)
	done := make(chan struct{})
	close(done)

	if err := recv(t, []string{"a"}, done); err == nil {
		t.Fatal("recvFiles returned no error after the connection was lost")
	}
	select {
	case <-wrote:
		t.Fatal("recvFiles sent a request after the connection was lost")
	default:
	}
}

// SendFile tells the server about a file that it cannot send and returns nil.
// The command must still get the error.
func TestSendFilesReportsUnreadableFile(t *testing.T) {
	setupFiles(t)

	err := sendFiles(1, []string{t.TempDir()}, tsess)
	if err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("sendFiles of a directory = %v, want an error", err)
	}
}

func TestRecvFilesSendError(t *testing.T) {
	setupFiles(t)
	setEncoder(nil)

	if err := recv(t, []string{"a"}, make(chan struct{})); err == nil {
		t.Fatal("send error not returned")
	}
}

// reqCapture swaps the encoder for one that records what the agent sends.
func reqCapture(t *testing.T, wrote chan struct{}) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	setEncoder(gob.NewEncoder(io.MultiWriter(&buf, notifyWriter{wrote})))
	return &buf
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func existing(t *testing.T, dir, data string) {
	t.Helper()
	os.MkdirAll(dir, 0770)
	if err := os.WriteFile(filepath.Join(dir, "a"), []byte(data), 0644); err != nil {
		t.Fatal(err)
	}
}

// The request carries the size and hash of the local copy. When the server
// says that it is the same, the copy stays.
func TestRecvFilesUnchangedKeepsExistingFile(t *testing.T) {
	dir, wrote := setupFiles(t)
	buf := reqCapture(t, wrote)
	existing(t, dir, "old")
	go func() {
		<-wrote
		tsess.files <- &ron.Message{Type: ron.MESSAGE_FILE, File: &ron.File{Name: "a", Unchanged: true, EOF: true}}
	}()

	if err := recv(t, []string{"a"}, make(chan struct{})); err != nil {
		t.Fatal(err)
	}

	var req ron.Message
	if err := gob.NewDecoder(buf).Decode(&req); err != nil {
		t.Fatal(err)
	}
	if req.File.Name != "a" || req.File.Size != 3 || req.File.Hash != sha("old") {
		t.Fatalf("request = %+v", req.File)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "a"))
	if string(got) != "old" {
		t.Fatalf("got %q", got)
	}
}

// A changed file replaces the copy, even when the new file is shorter, and no
// partial file stays.
func TestRecvFilesChangedReplacesExistingFile(t *testing.T) {
	dir, wrote := setupFiles(t)
	existing(t, dir, "old copy that is long")
	go func() {
		<-wrote
		tsess.files <- chunk("a", 0, "new", true)
	}()

	if err := recv(t, []string{"a"}, make(chan struct{})); err != nil {
		t.Fatal(err)
	}

	got, _ := os.ReadFile(filepath.Join(dir, "a"))
	if string(got) != "new" {
		t.Fatalf("got %q", got)
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "*")); len(m) != 1 {
		t.Fatalf("partial file left: %v", m)
	}
}

// An old server ignores Size and Hash and sends the whole file in chunks. The
// old copy stays until the last chunk arrives.
func TestRecvFilesOldServerReplacesExistingFile(t *testing.T) {
	dir, wrote := setupFiles(t)
	existing(t, dir, "old")

	go func() {
		<-wrote
		tsess.files <- chunk("a", 0, "ab", false)
		tsess.files <- chunk("a", 2, "cd", true)
	}()

	if err := recv(t, []string{"a"}, make(chan struct{})); err != nil {
		t.Fatal(err)
	}

	got, _ := os.ReadFile(filepath.Join(dir, "a"))
	if string(got) != "abcd" {
		t.Fatalf("got %q", got)
	}
}

// A failed transfer leaves the old copy.
func TestRecvFilesFailedTransferKeepsExistingFile(t *testing.T) {
	dir, wrote := setupFiles(t)
	existing(t, dir, "old")

	go func() {
		<-wrote
		tsess.files <- chunk("a", 0, "ab", false)
		m := chunk("a", 2, "", false)
		m.Error = "boom"
		tsess.files <- m
	}()

	if err := recv(t, []string{"a"}, make(chan struct{})); err == nil {
		t.Fatal("no error")
	}
	got, _ := os.ReadFile(filepath.Join(dir, "a"))
	if string(got) != "old" {
		t.Fatalf("got %q", got)
	}
}

// Bug: a file message without a file stopped the agent with a panic.
func TestRecvFilesMessageWithoutFile(t *testing.T) {
	dir, wrote := setupFiles(t)

	go func() {
		<-wrote
		fileMessage(tsess, &ron.Message{Type: ron.MESSAGE_FILE})
		fileMessage(tsess, chunk("a", 0, "fresh", true))
	}()

	if err := recv(t, []string{"a"}, make(chan struct{})); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "a")); err != nil || string(got) != "fresh" {
		t.Fatalf("got %q, %v", got, err)
	}
}

// Bug: "cc recv" of a relative path always failed.
func TestSendFilesRelativePath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("f.txt", []byte("data"), 0640); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	setEncoder(gob.NewEncoder(&buf))
	t.Cleanup(func() { setEncoder(nil) })

	if err := sendFiles(1, []string{"*.txt"}, newSession(nil)); err != nil {
		t.Fatal(err)
	}
	m := lastSent(t, &buf)
	want := &ron.File{ID: 1, Name: strings.TrimPrefix(dir, "/") + "/f.txt", Perm: 0640, Data: []byte("data")}
	if diff := cmp.Diff(want, m.File); diff != "" {
		t.Errorf("first chunk (-want +got):\n%s", diff)
	}

	// link/.. is the parent of the target
	target := t.TempDir()
	if err := errors.Join(os.Mkdir(target+"/sub", 0755), os.WriteFile(target+"/f.txt", []byte("target"), 0640), os.Symlink(target+"/sub", "link")); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	setEncoder(gob.NewEncoder(&buf))
	if err := sendFiles(1, []string{"link/../f.txt"}, newSession(nil)); err != nil {
		t.Fatal(err)
	}
	if got := string(lastSent(t, &buf).File.Data); got != "target" {
		t.Errorf("data of link/../f.txt = %q, want %q", got, "target")
	}
}

// Bug: on Windows, a path with a drive always failed.
func TestSendFilesDrive(t *testing.T) {
	drive := filepath.Join(t.TempDir(), "C:")
	if err := errors.Join(os.Mkdir(drive, 0755), os.WriteFile(drive+"/f.txt", []byte("data"), 0640)); err != nil {
		t.Fatal(err)
	}
	setVar(t, &volumeName, func(path string) string {
		dir, _, _ := strings.Cut(path, ":")
		return dir + ":"
	})
	var buf bytes.Buffer
	setEncoder(gob.NewEncoder(&buf))
	t.Cleanup(func() { setEncoder(nil) })

	if err := sendFiles(1, []string{drive + "/f.txt"}, newSession(nil)); err != nil {
		t.Fatal(err)
	}
	if got, want := lastSent(t, &buf).File.Name, strings.TrimSuffix(drive, ":")+"/f.txt"; got != want {
		t.Errorf("name of the file = %q, want %q", got, want)
	}
}

// windowsToSlash is filepath.ToSlash on Windows.
func windowsToSlash(path string) string { return strings.ReplaceAll(path, `\`, "/") }

// Bug: on Windows, "cc recv" of a path with no drive gave one file on the host,
// with backslashes in its name. On Linux, such a name is correct.
func TestSendFilesBackslash(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, `Users\x\f`), nil, 0640); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { setEncoder(nil) })

	send := func(want string) {
		t.Helper()
		var buf bytes.Buffer
		setEncoder(gob.NewEncoder(&buf))
		if err := sendFiles(1, []string{dir + "/U*"}, newSession(nil)); err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimPrefix(lastSent(t, &buf).File.Name, strings.TrimPrefix(dir, "/")+"/"); got != want {
			t.Errorf("name of the file = %q, want %q", got, want)
		}
	}
	send(`Users\x\f`)
	setVar(t, &toSlash, windowsToSlash)
	send("Users/x/f")
}

func TestHostName(t *testing.T) {
	setVar(t, &toSlash, windowsToSlash)

	for _, tc := range []struct{ volume, rel, want string }{
		{"", `Users\x\f`, "Users/x/f"},
		{"C:", `Users\x\f`, "C/Users/x/f"},
		// the host refuses a name that starts with "/"
		{`\\server\share`, `x\f`, "server/share/x/f"},
	} {
		if got := hostName(tc.volume, tc.rel); got != tc.want {
			t.Errorf("hostName(%q, %q) = %q, want %q", tc.volume, tc.rel, got, tc.want)
		}
	}
}

// Bug: the rest of a file went to the next connection, and the command
// reported a success for a file that did not arrive.
func TestSendFilesFailsWhenConnectionLost(t *testing.T) {
	name := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(name, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	setEncoder(gob.NewEncoder(&buf)) // the writer of the next connection
	t.Cleanup(func() { setEncoder(nil) })

	lost := newSession(nil)
	lost.close()
	if err := sendFiles(1, []string{name}, lost); !errors.Is(err, errNotConnected) || buf.Len() != 0 {
		t.Errorf("sendFiles = %v and %d bytes on the next connection, want %v and none", err, buf.Len(), errNotConnected)
	}
}

// A file that cannot be read has no hash, so the server sends it.
func TestHashFileUnreadable(t *testing.T) {
	for _, name := range []string{t.TempDir(), "/nosuch"} {
		if n, sum := hashFile(name); n != 0 || sum != "" {
			t.Errorf("hashFile(%v) = %v, %q, want no hash", name, n, sum)
		}
	}
}

// Chunks of one file in any order, with any content: the file arrives only if
// each chunk continues the chunks before it, and nothing else stays.
func FuzzRecvFileChunks(f *testing.F) {
	f.Add([]byte{0, 0, 2, 0, 2, 3, 1, 5, 0})
	f.Add([]byte{0, 0, 2, 1, 9, 1})
	f.Add([]byte{4, 0, 0, 2, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		dir := t.TempDir()
		dst := filepath.Join(dir, "a")
		s := newSession(nil)
		var want bytes.Buffer
		ends, valid, open := false, false, true

		// three bytes make a chunk: its kind, its offset, and its size
		for ; len(data) >= 3 && len(s.files) < cap(s.files); data = data[3:] {
			kind, off, size := data[0]%5, int64(data[1]), int(data[2])
			m := chunk("a", off, strings.Repeat(string('a'+rune(size%26)), size), kind == 1)
			switch kind {
			case 2:
				m.File.Name = "other"
			case 3:
				m.Error = "no such file"
			case 4:
				m.File = nil
			}
			if err := fileMessage(s, m); err != nil {
				t.Fatal(err)
			}

			switch {
			case !open || kind == 2 || kind == 4:
			case kind == 3 || off != int64(want.Len()):
				ends, open = true, false
			default:
				want.Write(m.File.Data)
				if kind == 1 {
					ends, open, valid = true, false, true
				}
			}
		}
		if !ends {
			s.close()
		}

		n, err := recvFile("a", dst, s)
		if (err == nil) != valid {
			t.Fatalf("recvFile = %v, %v, want success %v", n, err, valid)
		}
		entries, _ := os.ReadDir(dir)
		if !valid {
			if len(entries) != 0 {
				t.Fatalf("files after an error: %v", entries)
			}
			return
		}
		if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, want.Bytes()) || len(entries) != 1 {
			t.Fatalf("got %d bytes, %v, and the files %v, want %d bytes", len(got), err, entries, want.Len())
		}
	})
}
