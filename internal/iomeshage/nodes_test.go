// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package iomeshage

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/sandia-minimega/minimega/v2/internal/meshtest"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
	"pgregory.net/rapid"
)

// join adds an iomeshage node to net. Its base directory is the only entry of
// its parent directory.
func join(t testing.TB, net *meshtest.Net, name string) *IOMeshage {
	t.Helper()

	node := net.Join(name, nil)
	iom, err := newIOMeshage(filepath.Join(t.TempDir(), "base"), node, "", false)
	if err != nil {
		t.Fatal(err)
	}
	node.Deliver(iom.Messages)

	return iom
}

// playPeer adds a node that sends what answer returns for each request, or
// nothing for nil.
func playPeer(t *testing.T, net *meshtest.Net, name string, answer func(m Message) *Message) {
	t.Helper()

	node := net.Join(name, nil)
	stop, done := make(chan struct{}), make(chan struct{})

	go func() {
		defer close(done)

		for {
			select {
			case got := <-node.Receive():
				m := got.Body.(Message)
				if resp := answer(m); resp != nil {
					resp.From, resp.Type, resp.TID = name, TYPE_RESPONSE, m.TID
					node.Set([]string{m.From}, *resp)
				}
			case <-stop:
				return
			}
		}
	}()

	t.Cleanup(func() {
		close(stop)
		<-done
	})
}

// offer is an answer for playPeer: info for an INFO request, and data for each
// part. The name in info defaults to the one in the request.
func offer(info Message, data []byte) func(m Message) *Message {
	return func(m Message) *Message {
		if m.Type != TYPE_INFO {
			return &Message{ACK: true, Filename: m.Filename, Part: m.Part, Data: data}
		}

		resp := info
		resp.ACK = true
		if resp.Filename == "" {
			resp.Filename = m.Filename
		}

		return &resp
	}
}

// waitTransfers waits until iom has no transfer in flight.
func waitTransfers(t *testing.T, iom *IOMeshage) {
	t.Helper()

	polltest.UntilWithin(t, "no transfer is in flight", time.Minute, func() bool { return len(iom.Status()) == 0 })
}

// getAndWait gets file, waits for the end of the transfers, and returns the
// error of Get, or else the errors of the transfers.
func getAndWait(t *testing.T, iom *IOMeshage, file string) error {
	t.Helper()

	w := iom.AddWaiter(".")
	defer w.Release()

	err := iom.Get(file)
	waitTransfers(t, iom)
	if err != nil {
		return err
	}

	return w.Err()
}

// sentMessage returns the message that a hook of the mesh sees. iomeshage sends
// a request as a pointer, and an answer as a value.
func sentMessage(body interface{}) Message {
	if m, ok := body.(*Message); ok {
		return *m
	}

	return body.(Message)
}

// ask sends a request to a node and returns the answer.
func ask(t *testing.T, node *meshtest.Node, to string, m Message) Message {
	t.Helper()

	m.From = node.Name()
	if _, err := node.Set([]string{to}, m); err != nil {
		t.Fatal(err)
	}
	polltest.Until(t, "the answer arrives", func() bool { return len(node.Receive()) > 0 })

	return (<-node.Receive()).Body.(Message)
}

// addTransfer makes a transfer of file in iom, in which the part inflight is
// on its way.
func addTransfer(t testing.TB, iom *IOMeshage, file string, numParts int, inflight int64) *Transfer {
	t.Helper()

	dir, err := os.MkdirTemp(iom.base, transferPrefix)
	if err != nil {
		t.Fatal(err)
	}
	transfer := &Transfer{Dir: dir, Filename: file, Parts: make(map[int64]bool), NumParts: numParts, Inflight: inflight}
	if !iom.startTransfer(transfer) {
		t.Fatalf("%v is already in flight", file)
	}

	return transfer
}

// setTimeout changes the time that a node waits for an answer.
func setTimeout(t *testing.T, d time.Duration) {
	old := timeout
	timeout = d
	t.Cleanup(func() { timeout = old })
}

// logRing collects the log messages from level up until the test ends.
func logRing(t *testing.T, level log.Level) func() string {
	t.Helper()

	ring := log.NewRing(1000)
	log.AddLogRing(t.Name(), ring, level)
	t.Cleanup(func() { log.DelLogger(t.Name()) })

	return func() string { return strings.Join(ring.Dump(), "\n") }
}

// tree returns the mode and the content of each file below dir. A directory
// that is empty, or that a transfer left, is in it too.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()

	got := make(map[string]string)
	err := filepath.Walk(dir, func(path string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}

		if fi.IsDir() {
			entries, err := os.ReadDir(path)
			if len(entries) == 0 || strings.HasPrefix(fi.Name(), transferPrefix) {
				got[rel] = "directory"
			}

			return err
		}

		data, err := os.ReadFile(path)
		got[rel] = fmt.Sprintf("%v %s", fi.Mode(), data)

		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	return got
}

// readStream returns the content that comes out of a stream.
func readStream(c chan []byte) string {
	var got []byte
	for data := range c {
		got = append(got, data...)
	}

	return string(got)
}

// Bug: Stream followed ".." out of the base directory.
func TestStreamStaysInBase(t *testing.T) {
	net := meshtest.New()
	a, b := join(t, net, "a"), join(t, net, "b")

	mustWrite(t, filepath.Join(a.base, "..", "secret"), []byte("secret"))
	mustWrite(t, filepath.Join(a.base, "f"), []byte("data"))

	if c, err := a.Stream("../secret"); err == nil {
		t.Errorf("streamed %q from outside the base", readStream(c))
	} else if !errors.Is(err, ErrNotFound) {
		t.Errorf("got %v, want ErrNotFound", err)
	}

	for _, file := range []string{"f", "/f", "d/../f"} {
		c, err := a.Stream(file)
		if err != nil {
			t.Errorf("%v: %v", file, err)
			continue
		}
		if got := readStream(c); got != "data" {
			t.Errorf("%v: got %q", file, got)
		}
	}

	// the head node lists the file under its clean name, so Stream uses the local copy
	a.head, a.hash = "b", true
	mustWrite(t, filepath.Join(a.base, "secret"), []byte("inside"))
	mustWrite(t, filepath.Join(b.base, "secret"), []byte("head"))

	c, err := a.Stream("../secret")
	if err != nil {
		t.Fatal(err)
	}
	if got := readStream(c); got != "inside" {
		t.Errorf("with a head node: got %q, want the local copy in the base", got)
	}
}

// Bug: the file name in the answer of a peer was the destination, so a peer
// could write any file.
func TestGetPeerPicksName(t *testing.T) {
	const mine = "-rw-r--r-- mine"

	for _, parts := range []int64{0, 1} {
		data := "evil"
		if parts == 0 {
			data = ""
		}
		inBase := map[string]string{"base/other": mine, "base/x": "-rw------- " + data}

		tests := []struct {
			name, file string
			answer     func(m Message) *Message
			wantErr    error
			want       map[string]string
		}{
			{"outside the base", "f", offer(Message{Filename: "../x", Part: parts, Perm: 0600}, []byte(data)),
				ErrNotFound, map[string]string{"base/other": mine}},
			{"other file", "f", offer(Message{Filename: "other", Part: parts, Perm: 0600}, []byte(data)),
				ErrNotFound, map[string]string{"base/other": mine}},
			{"asked outside the base", "../x", offer(Message{Part: parts, Perm: 0600}, []byte(data)),
				nil, inBase},
			{"list with a file outside the base", "d", func(m Message) *Message {
				if m.Filename == "d" {
					return &Message{ACK: true, Filename: "d", Glob: []string{"../x"}}
				}
				return offer(Message{Part: parts, Perm: 0600}, []byte(data))(m)
			}, nil, inBase},
			// the clean path is a local file, which the file of the peer must not replace
			{"asked outside the base, local file", "../other", offer(Message{Part: parts, Perm: 0600}, []byte(data)),
				nil, map[string]string{"base/other": mine}},
			{"list with a file outside the base, local file", "d", func(m Message) *Message {
				if m.Filename == "d" {
					return &Message{ACK: true, Filename: "d", Glob: []string{"../other"}}
				}
				return offer(Message{Part: parts, Perm: 0600}, []byte(data))(m)
			}, nil, map[string]string{"base/other": mine}},
			{"asked outside the base, local file and directory", "../other", offer(Message{Part: parts, Perm: 0600}, []byte(data)),
				nil, map[string]string{"base/other": mine, "other": "directory"}},
		}

		for _, tt := range tests {
			t.Run(fmt.Sprintf("%v, %v parts", tt.name, parts), func(t *testing.T) {
				net := meshtest.New()
				a := join(t, net, "a")
				mustWrite(t, filepath.Join(a.base, "other"), []byte("mine"))
				if _, ok := tt.want["other"]; ok {
					if err := os.Mkdir(filepath.Join(a.base, "..", "other"), 0755); err != nil {
						t.Fatal(err)
					}
				}
				playPeer(t, net, "evil", tt.answer)

				if err := getAndWait(t, a, tt.file); !errors.Is(err, tt.wantErr) {
					t.Errorf("got error %v, want %v", err, tt.wantErr)
				}
				if diff := cmp.Diff(tt.want, tree(t, filepath.Dir(a.base))); diff != "" {
					t.Errorf("files (-want +got):\n%v", diff)
				}
			})
		}
	}
}

// checkRefused checks that Get refuses the info that a peer sends.
func checkRefused(t *testing.T, info Message) {
	t.Helper()

	net := meshtest.New()
	a := join(t, net, "a")
	playPeer(t, net, "evil", offer(info, []byte("evil")))

	if err := getAndWait(t, a, "f"); !errors.Is(err, ErrNotFound) {
		t.Errorf("got %v, want ErrNotFound", err)
	}
	if diff := cmp.Diff(map[string]string{".": "directory"}, tree(t, a.base)); diff != "" {
		t.Errorf("files (-want +got):\n%v", diff)
	}
}

// Bug: the number of parts that a peer reports had no limit. A large one used
// all the memory, and a negative one made an empty file or a panic.
func TestGetInvalidPartCount(t *testing.T) {
	for _, parts := range []int64{-1, maxParts + 1, math.MinInt64} {
		t.Run(fmt.Sprint(parts), func(t *testing.T) {
			checkRefused(t, Message{Part: parts, Perm: 0600})
		})
	}
}

// A file can have as many parts as the limit.
func TestCheckInfoMaxParts(t *testing.T) {
	if err := checkInfo("f", &Message{Filename: "f", Part: maxParts, Perm: 0600}); err != nil {
		t.Error(err)
	}
}

// Bug: a peer could make a file setuid.
func TestGetInvalidPerm(t *testing.T) {
	checkRefused(t, Message{Part: 1, Perm: 0755 | os.ModeSetuid})
}

// Bug: a stream of a directory that only a peer has was empty, with no error.
func TestStreamDirectory(t *testing.T) {
	net := meshtest.New()
	a, b := join(t, net, "a"), join(t, net, "b")
	mustWrite(t, filepath.Join(b.base, "d", "f"), []byte("data"))

	if c, err := a.Stream("d"); err == nil {
		t.Errorf("no error, streamed %q", readStream(c))
	} else if err.Error() != "cannot stream a glob" {
		t.Error(err)
	}
}

// Bug: a file name that is a pattern ended or blocked Get of its directory.
// Get must still ask for the other files, and return an error for that name.
func TestGetDirectoryPatternName(t *testing.T) {
	for file, want := range map[string]string{
		"d/a*":   "get d/a*: the name is a pattern", // also matches d/ab
		"d/x[1]": "get d/x[1]: file not found",      // does not match itself
	} {
		t.Run(file, func(t *testing.T) {
			net := meshtest.New()
			a, b := join(t, net, "a"), join(t, net, "b")

			files := map[string]string{"d/ab": "-rw-r--r-- data"}
			for i := range 40 {
				files[fmt.Sprintf("d/f%v", i)] = "-rw-r--r-- data"
			}
			for file := range files {
				mustWrite(t, filepath.Join(b.base, file), []byte("data"))
			}
			mustWrite(t, filepath.Join(b.base, file), []byte("data"))

			if err := getAndWait(t, a, "d"); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("got %v, want %q", err, want)
			}
			if diff := cmp.Diff(files, tree(t, a.base)); diff != "" {
				t.Errorf("files (-want +got):\n%v", diff)
			}
		})
	}
}

// Bug: Get of a file named "a*" had no end when "a*" also matched another file.
func TestGetPatternName(t *testing.T) {
	const limit = 100

	net := meshtest.New()
	a, b := join(t, net, "a"), join(t, net, "b")
	mustWrite(t, filepath.Join(b.base, "a*"), []byte("data"))
	mustWrite(t, filepath.Join(b.base, "ab"), []byte("data"))

	var n atomic.Int64
	net.SetHook(func(from, to string, body interface{}) (bool, error) {
		if n.Add(1) > limit {
			return false, errors.New("too many messages")
		}
		return true, nil
	})

	if err := getAndWait(t, a, "a*"); err == nil || !strings.Contains(err.Error(), "get a*: the name is a pattern") {
		t.Errorf("got %v, want an error that names a*", err)
	}
	if n := n.Load(); n >= limit {
		t.Errorf("sent %v messages", n)
	}
}

// Bug: a node that could not read a part sent it empty, so the other node made
// a short file with no error.
func TestGetTruncatedFile(t *testing.T) {
	net := meshtest.New()
	a, b := join(t, net, "a"), join(t, net, "b")
	path := filepath.Join(b.base, "f")
	mustWrite(t, path, []byte("data"))

	net.SetHook(func(from, to string, body interface{}) (bool, error) {
		if sentMessage(body).Type == TYPE_XFER {
			return true, os.Truncate(path, 0)
		}
		return true, nil
	})

	if err := getAndWait(t, a, "f"); err == nil || !strings.Contains(err.Error(), "received NACK") {
		t.Errorf("got %v, want an error about a NACK", err)
	}
	if diff := cmp.Diff(map[string]string{".": "directory"}, tree(t, a.base)); diff != "" {
		t.Errorf("files (-want +got):\n%v", diff)
	}
}

// Bug: a node sent an ACK with no data for a part that it does not have.
func TestPartOutOfRange(t *testing.T) {
	net := meshtest.New()
	b, c := join(t, net, "b"), net.Join("c", nil)
	mustWrite(t, filepath.Join(b.base, "one"), []byte("data"))
	mustWrite(t, filepath.Join(b.base, "empty"), nil)
	// part 0 is complete, but it is no longer on the disk
	addTransfer(t, b, "lost", 1, -1).Parts[0] = true

	tests := []struct {
		file string
		part int64
		want string
	}{
		{"one", 0, "data"},
		{"one", -1, ""},
		{"one", 1, ""},
		// the offsets of these parts overflow to 0
		{"one", 1 << 62, ""},
		{"one", math.MinInt64, ""},
		{"empty", 0, ""},
		{"lost", 0, ""},
		{"*", 0, ""},
		{"[", 0, ""},
	}

	for _, tt := range tests {
		got := ask(t, c, "b", Message{Type: TYPE_XFER, Filename: tt.file, Part: tt.part})
		if got.ACK != (tt.want != "") || string(got.Data) != tt.want {
			t.Errorf("part %v of %v: ACK %v, data %q, want data %q", tt.part, tt.file, got.ACK, got.Data, tt.want)
		}
	}
}

// Bug: a part with a wrong size went into the file.
func TestGetShortPart(t *testing.T) {
	tests := []struct {
		name  string
		parts int64
		data  string
	}{
		{"short", 2, "bad"},
		{"empty", 1, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			net := meshtest.New()
			a := join(t, net, "a")
			playPeer(t, net, "evil", offer(Message{Part: tt.parts, Perm: 0600}, []byte(tt.data)))

			if err := getAndWait(t, a, "f"); err == nil || !strings.Contains(err.Error(), "failed after 3 attempts") {
				t.Errorf("got %v, want an error about the attempts", err)
			}
			if diff := cmp.Diff(map[string]string{".": "directory"}, tree(t, a.base)); diff != "" {
				t.Errorf("files (-want +got):\n%v", diff)
			}

			c, err := a.Stream("f")
			if err != nil {
				t.Fatal(err)
			}
			if got := readStream(c); got != "" {
				t.Errorf("streamed %q", got)
			}
		})
	}
}

// Bug: a snooped part with a wrong number or size counted as complete.
func TestSnoopInvalidPart(t *testing.T) {
	const (
		ack  = true
		nack = false
	)
	none := map[int64]bool{}

	tests := []struct {
		name     string
		numParts int
		inflight int64
		typ      MessageType
		ack      bool
		part     int64
		data     string
		want     map[int64]bool
	}{
		{"good", 2, 0, TYPE_RESPONSE, ack, 1, "end", map[int64]bool{1: true}},
		{"negative", 1, 0, TYPE_RESPONSE, ack, -1, strings.Repeat("x", PART_SIZE), none},
		{"after the last", 1, 0, TYPE_RESPONSE, ack, 1, "bad", none},
		{"far after the last", 1, 0, TYPE_RESPONSE, ack, 7, "bad", none},
		{"short", 2, 1, TYPE_RESPONSE, ack, 0, "bad", none},
		{"long", 2, 0, TYPE_RESPONSE, ack, 1, strings.Repeat("x", PART_SIZE+1), none},
		{"empty", 2, 0, TYPE_RESPONSE, ack, 1, "", none},
		{"not found", 2, 0, TYPE_RESPONSE, nack, 1, "end", none},
		{"request", 2, 0, TYPE_XFER, ack, 1, "end", none},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := join(t, meshtest.New(), "a")
			addTransfer(t, a, "f", tt.numParts, tt.inflight)

			a.MITM(&Message{Type: tt.typ, ACK: tt.ack, Filename: "f", Part: tt.part, Data: []byte(tt.data)})

			if diff := cmp.Diff(tt.want, a.Status()[0].Parts); diff != "" {
				t.Errorf("complete parts (-want +got):\n%v", diff)
			}
		})
	}
}

// Bug: a node that sent a part held drainLock, so a slow receiver blocked the
// end of the transfers of the sender, and then all its answers to part requests.
func TestSlowReceiver(t *testing.T) {
	net := meshtest.New()
	a, b := join(t, net, "a"), join(t, net, "b")
	mustWrite(t, filepath.Join(b.base, "f"), []byte("data"))

	sending, release := make(chan struct{}), make(chan struct{})
	free := sync.OnceFunc(func() { close(release) })
	defer free()

	net.SetHook(func(from, to string, body interface{}) (bool, error) {
		if m := sentMessage(body); m.Type == TYPE_RESPONSE && len(m.Data) > 0 {
			close(sending)
			<-release
		}
		return true, nil
	})

	w := a.AddWaiter("f")
	defer w.Release()
	if err := a.Get("f"); err != nil {
		t.Fatal(err)
	}
	waitChan(t, sending, "the answer with the part")

	polltest.Within(t, "the end of a transfer of the sender", func() { fail(b, t, "other", errors.New("x")) })

	free()
	waitTransfers(t, a)
	if err := w.Err(); err != nil {
		t.Error(err)
	}
}

// TestPartResponseDrainLock checks that a node holds drainLock while it looks
// for a part, so that the end of a transfer does not remove the part.
func TestPartResponseDrainLock(t *testing.T) {
	a := join(t, meshtest.New(), "a")
	transfer := addTransfer(t, a, "f", 2, 1)
	transfer.Parts[0] = true
	mustWrite(t, filepath.Join(transfer.Dir, "f.part_0"), []byte("data"))

	// partResponse stops at transferLock when it looks for the part
	a.transferLock.Lock()
	free := sync.OnceFunc(a.transferLock.Unlock)
	defer free()

	answer := make(chan Message, 1)
	go func() { answer <- a.partResponse(&Message{From: "b", Type: TYPE_XFER, Filename: "f"}, true) }()

	polltest.Until(t, "partResponse holds drainLock", func() bool {
		if a.drainLock.TryLock() {
			a.drainLock.Unlock()
			return false
		}
		return true
	})

	free()
	var m Message
	polltest.Within(t, "partResponse", func() { m = <-answer })
	if !m.ACK || string(m.Data) != "data" {
		t.Errorf("got ACK %v with %q, want the part", m.ACK, m.Data)
	}
}

// Bug: two calls of Get used one random source with no lock.
func TestGetConcurrent(t *testing.T) {
	net := meshtest.New()
	a, b := join(t, net, "a"), join(t, net, "b")
	for i := 0; i < 50; i++ {
		mustWrite(t, filepath.Join(a.base, "d", fmt.Sprint(i)), nil)
		mustWrite(t, filepath.Join(b.base, "d", fmt.Sprint(i)), nil)
	}

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()

			for j := 0; j < 20; j++ {
				if err := a.Get("d"); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
}

// Bug: two transfers used one random source with no lock.
func TestGetPartsConcurrent(t *testing.T) {
	net := meshtest.New()
	a, b := join(t, net, "a"), join(t, net, "b")
	for _, name := range []string{"x", "y"} {
		mustWrite(t, filepath.Join(b.base, "d", name), bytes.Repeat([]byte(name), PART_SIZE+1))
	}

	if err := getAndWait(t, a, "d"); err != nil {
		t.Fatal(err)
	}
	if !cmp.Equal(tree(t, b.base), tree(t, a.base)) {
		t.Error("the files differ from the files of the other node")
	}
}

// Bug: the channel of a request was closed while an answer went into it.
func TestLateAnswer(t *testing.T) {
	a := join(t, meshtest.New(), "a")

	for i := 0; i < 100; i++ {
		tid, _ := a.newTID()

		running, done := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)

			close(running)
			a.handleResponse(&Message{TID: tid})
		}()

		<-running
		a.unregisterTID(tid)
		waitChan(t, done, "the end of the late answer")
	}
}

// Bug: a transfer waited after the last attempt to get a part.
func TestNoWaitAfterLastAttempt(t *testing.T) {
	old := retrySleep
	t.Cleanup(func() { retrySleep = old })

	var waits atomic.Int64
	retrySleep = func() { waits.Add(1) }

	net := meshtest.New()
	a := join(t, net, "a")
	playPeer(t, net, "b", func(m Message) *Message {
		if m.Type == TYPE_INFO {
			return &Message{ACK: true, Filename: m.Filename, Part: 1, Perm: 0600}
		}
		return &Message{Filename: m.Filename}
	})

	if err := getAndWait(t, a, "f"); err == nil || !strings.Contains(err.Error(), "failed after 3 attempts") {
		t.Errorf("got %v, want an error about the attempts", err)
	}
	if n := waits.Load(); n != 1 {
		t.Errorf("waited %v times in 3 attempts, want 1", n)
	}
}

// A file of three parts arrives whole, with its mode, and leaves no parts.
func TestGetParts(t *testing.T) {
	data := make([]byte, 2*PART_SIZE+16)
	rand.New(rand.NewSource(1)).Read(data)

	net := meshtest.New()
	a, b := join(t, net, "a"), join(t, net, "b")
	join(t, net, "c")
	path := filepath.Join(b.base, "images", "f")
	mustWrite(t, path, data)
	if err := os.Chmod(path, 0640); err != nil {
		t.Fatal(err)
	}

	c, err := a.Stream("images/f")
	if err != nil {
		t.Fatal(err)
	}
	if got := readStream(c); got != string(data) {
		t.Errorf("streamed %v bytes that differ from the %v bytes of the file", len(got), len(data))
	}
	if diff := cmp.Diff(map[string]string{".": "directory"}, tree(t, a.base)); diff != "" {
		t.Errorf("files after Stream (-want +got):\n%v", diff)
	}

	if err := getAndWait(t, a, "images/f"); err != nil {
		t.Fatal(err)
	}
	got := tree(t, a.base)
	if len(got) != 1 || got["images/f"] != "-rw-r----- "+string(data) {
		t.Errorf("got %v files, images/f has %v bytes and mode %.10v", len(got), len(got["images/f"]), got["images/f"])
	}
}

// A directory arrives with each of its files.
func TestGetTree(t *testing.T) {
	part := rapid.StringMatching(`[a-c]{1,3}`)

	rapid.Check(t, func(r *rapid.T) {
		net := meshtest.New()
		a, b := join(t, net, "a"), join(t, net, "b")

		for _, names := range rapid.SliceOfN(rapid.SliceOfN(part, 1, 3), 1, 8).Draw(r, "files") {
			path := filepath.Join(b.base, "top", filepath.Join(names...))
			if _, err := os.Stat(path); err == nil || os.MkdirAll(filepath.Dir(path), 0755) != nil {
				continue // the name of another file, or of a directory above one
			}

			mustWrite(t, path, []byte(rapid.String().Draw(r, "data")))
			if err := os.Chmod(path, os.FileMode(rapid.IntRange(0, 0777).Draw(r, "mode"))|0400); err != nil {
				r.Fatal(err)
			}
		}

		if err := getAndWait(t, a, "top"); err != nil {
			r.Fatal(err)
		}
		if diff := cmp.Diff(tree(t, b.base), tree(t, a.base)); diff != "" {
			r.Fatalf("files (-want +got):\n%v", diff)
		}
	})
}

// A glob gets each file that matches on any node, one time.
func TestGetGlob(t *testing.T) {
	net := meshtest.New()
	a, b, c := join(t, net, "a"), join(t, net, "b"), join(t, net, "c")
	mustWrite(t, filepath.Join(b.base, "b.img"), []byte("b"))
	mustWrite(t, filepath.Join(c.base, "c.img"), []byte("c"))
	mustWrite(t, filepath.Join(c.base, "c.txt"), []byte("text"))
	for _, iom := range []*IOMeshage{b, c} {
		mustWrite(t, filepath.Join(iom.base, "both.img"), []byte("both"))
	}

	var (
		mu       sync.Mutex
		requests = make(map[string]int)
	)
	// no transfer ends before Get returns, so Get sees each of them in flight
	release := make(chan struct{})
	free := sync.OnceFunc(func() { close(release) })
	defer free()

	net.SetHook(func(from, to string, body interface{}) (bool, error) {
		if m := sentMessage(body); m.Type == TYPE_XFER {
			mu.Lock()
			requests[m.Filename]++
			mu.Unlock()
			<-release
		}
		return true, nil
	})

	w := a.AddWaiter(".")
	defer w.Release()
	if err := a.Get("*.img"); err != nil {
		t.Fatal(err)
	}
	free()
	waitTransfers(t, a)
	if err := w.Err(); err != nil {
		t.Error(err)
	}

	want := map[string]string{"b.img": "-rw-r--r-- b", "c.img": "-rw-r--r-- c", "both.img": "-rw-r--r-- both"}
	if diff := cmp.Diff(want, tree(t, a.base)); diff != "" {
		t.Errorf("files (-want +got):\n%v", diff)
	}

	mu.Lock()
	defer mu.Unlock()
	if diff := cmp.Diff(map[string]int{"b.img": 1, "c.img": 1, "both.img": 1}, requests); diff != "" {
		t.Errorf("requests for a part (-want +got):\n%v", diff)
	}
}

// A file whose name is a pattern arrives with the files that the pattern
// matches on another node.
func TestGetPatternNameAndGlob(t *testing.T) {
	net := meshtest.New()
	a, b, c := join(t, net, "a"), join(t, net, "b"), join(t, net, "c")
	mustWrite(t, filepath.Join(b.base, "a*"), []byte("data"))
	mustWrite(t, filepath.Join(c.base, "a*"), []byte("data"))
	mustWrite(t, filepath.Join(c.base, "ab"), []byte("ab"))

	if err := getAndWait(t, a, "a*"); err != nil {
		t.Error(err)
	}
	if diff := cmp.Diff(map[string]string{"a*": "-rw-r--r-- data", "ab": "-rw-r--r-- ab"}, tree(t, a.base)); diff != "" {
		t.Errorf("files (-want +got):\n%v", diff)
	}
}

// A name in a directory can be a pattern, or a directory on another node. It
// must not stop the transfer of the other files.
func TestGetDirectoryListedNames(t *testing.T) {
	tests := []struct {
		name    string
		a, b, c []string // the files of each node
		want    []string
		wantErr error
	}{
		{"pattern on one node", nil, []string{"d/a*"}, []string{"d/ab", "d/y", "d/z"},
			[]string{"d/a*", "d/ab", "d/y", "d/z"}, nil},
		{"pattern on two nodes", nil, []string{"d/a*"}, []string{"d/a*", "d/ab", "d/y", "d/z"},
			[]string{"d/a*", "d/ab", "d/y", "d/z"}, nil},
		{"pattern is up to date", []string{"d/a*"}, []string{"d/a*"}, []string{"d/a*", "d/ab", "d/y", "d/z"},
			[]string{"d/a*", "d/ab", "d/y", "d/z"}, nil},
		// no node can send x[1], because the name does not match itself
		{"pattern that does not match itself", nil, []string{"d/x[1]", "d/x1", "d/y", "d/z"}, nil,
			[]string{"d/x1", "d/y", "d/z"}, errPatternName},
		{"pattern that matches a file of another node", nil, []string{"d/x[1]", "d/y"}, []string{"d/x1", "d/z"},
			[]string{"d/x1", "d/y", "d/z"}, errPatternName},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			net := meshtest.New()
			a, b, c := join(t, net, "a"), join(t, net, "b"), join(t, net, "c")
			a.head, a.hash = "b", true
			for iom, files := range map[*IOMeshage][]string{a: tt.a, b: tt.b, c: tt.c} {
				for _, file := range files {
					mustWrite(t, filepath.Join(iom.base, file), []byte("data"))
					iom.updateHash(file, "1")
				}
			}

			err := getAndWait(t, a, "d")
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("got error %v, want %v", err, tt.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), "get d/x[1]: ") {
				t.Errorf("got error %v, want the name d/x[1] in it", err)
			}
			want := make(map[string]string)
			for _, file := range tt.want {
				want[file] = "-rw-r--r-- data"
			}
			if diff := cmp.Diff(want, tree(t, a.base)); diff != "" {
				t.Errorf("files (-want +got):\n%v", diff)
			}
		})
	}

	t.Run("file and directory", func(t *testing.T) {
		net := meshtest.New()
		a, b, c := join(t, net, "a"), join(t, net, "b"), join(t, net, "c")
		for _, file := range []string{"d/x", "d/p", "d/q", "d/r"} {
			mustWrite(t, filepath.Join(b.base, file), []byte("data"))
		}
		mustWrite(t, filepath.Join(c.base, "d/x/y"), []byte("data"))

		// d/x and d/x/y cannot both arrive
		if err := getAndWait(t, a, "d"); err == nil || strings.Contains(err.Error(), "pattern") {
			t.Errorf("got %v, want the error of a transfer", err)
		}
		got := tree(t, a.base)
		for _, file := range []string{"d/p", "d/q", "d/r"} {
			if got[file] != "-rw-r--r-- data" {
				t.Errorf("%v: got %q", file, got[file])
			}
		}
	})
}

// Bug: a link to a directory counted as a file, so the other node got the
// content of a file in that directory, or no data.
func TestLinkedDirectory(t *testing.T) {
	const (
		data = "-rw-r--r-- data"
		nack = "get d/link: part 0 failed after 3 attempts: received NACK from xfer node"
	)

	tests := []struct {
		name      string
		target    string // of the link d/link, below the directory of the base
		files     []string
		get       string
		want      map[string]string
		wantErr   string // of Get
		streamErr string
	}{
		{"one file", "out", []string{"out/f0"}, "d/link",
			map[string]string{"d/link/f0": data}, "", "cannot stream a glob"},
		{"two files", "out", []string{"out/f0", "out/s/f1"}, "d/link",
			map[string]string{"d/link/f0": data, "d/link/s/f1": data}, "", "cannot stream a glob"},
		{"no files", "out", nil, "d/link",
			map[string]string{".": "directory"}, "get d/link: file not found", "stream d/link: file not found"},
		{"no target", "missing", nil, "d/link",
			map[string]string{".": "directory"}, "get d/link: file not found", "stream d/link: file not found"},
		{"file", "out/f0", []string{"out/f0"}, "d/link",
			map[string]string{"d/link": data}, "", ""},
		{"its own directory", "base/d", []string{"base/d/f0"}, "d/link",
			map[string]string{".": "directory"}, nack, ""},
		{"parent directory", "base", []string{"base/f0"}, "d/link",
			map[string]string{".": "directory"}, nack, ""},
		{"parent directory of the base", "", []string{"base/f0"}, "d/link",
			map[string]string{".": "directory"}, nack, ""},
		{"name is the start of the name of a parent", "ba", []string{"ba/f0"}, "d/link",
			map[string]string{"d/link/f0": data}, "", "cannot stream a glob"},
		{"below the directory", "out", []string{"out/f0", "base/d/f1"}, "d",
			map[string]string{"d/f1": data}, "get d/link: the name is a link to a directory", "cannot stream a glob"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			net := meshtest.New()
			a, b := join(t, net, "a"), join(t, net, "b")
			top := filepath.Dir(b.base)
			for _, dir := range []string{filepath.Join(top, "out"), filepath.Join(b.base, "d")} {
				if err := os.MkdirAll(dir, 0755); err != nil {
					t.Fatal(err)
				}
			}
			for _, file := range tt.files {
				mustWrite(t, filepath.Join(top, file), []byte("data"))
			}
			if err := os.Symlink(filepath.Join(top, tt.target), filepath.Join(b.base, "d", "link")); err != nil {
				t.Fatal(err)
			}

			c, err := a.Stream(tt.get)
			if err == nil {
				// a link to a parent has no data
				want := "data"
				if tt.wantErr != "" {
					want = ""
				}
				if got := readStream(c); got != want {
					t.Errorf("streamed %q, want %q", got, want)
				}
			}
			if got := errText(err); got != tt.streamErr {
				t.Errorf("Stream: got error %q, want %q", got, tt.streamErr)
			}

			if got := errText(getAndWait(t, a, tt.get)); got != tt.wantErr {
				t.Errorf("Get: got error %q, want %q", got, tt.wantErr)
			}
			if diff := cmp.Diff(tt.want, tree(t, a.base)); diff != "" {
				t.Errorf("files (-want +got):\n%v", diff)
			}
		})
	}
}

// TestLinkLoop plays the Get of a node of the version before, which follows
// each list that a node sends. It must end after a few requests.
func TestLinkLoop(t *testing.T) {
	const limit = 100

	for _, tt := range []struct {
		name  string
		links map[string]string // target by link, below the base directory
		want  int               // requests
	}{
		// d, and the entries f, up1, and up2
		{"parents", map[string]string{"d/up1": "d", "d/up2": "."}, 4},
		// d, f and the two links to e, and in each link f and the two links back
		{"two directories", map[string]string{"d/e1": "e", "d/e2": "e", "e/d1": "d", "e/d2": "d"}, 10},
	} {
		t.Run(tt.name, func(t *testing.T) {
			net := meshtest.New()
			a, b := join(t, net, "a"), join(t, net, "b")
			mustWrite(t, filepath.Join(b.base, "d", "f"), []byte("data"))
			mustWrite(t, filepath.Join(b.base, "e", "f"), []byte("data"))
			for link, target := range tt.links {
				if err := os.Symlink(filepath.Join(b.base, target), filepath.Join(b.base, link)); err != nil {
					t.Fatal(err)
				}
			}

			var n int
			var get func(file string)
			get = func(file string) {
				if n++; n > limit {
					return
				}
				info, err := a.info(file, make(map[string]bool))
				if err != nil {
					t.Fatal(err)
				}
				for _, v := range info.messages() {
					for _, x := range v.Glob {
						get(x)
					}
				}
			}
			get("d")
			if n != tt.want {
				t.Errorf("%v requests, want %v (the test stops at %v)", min(n, limit), tt.want, limit)
			}
		})
	}
}

// errText returns the text of err, or "" for nil.
func errText(err error) string {
	if err == nil {
		return ""
	}

	return err.Error()
}

// The only node of a mesh has all the files that there are, so Get has nothing
// to do.
func TestGetAlone(t *testing.T) {
	net := meshtest.New()
	a := join(t, net, "a")
	if err := a.Get("missing"); err != nil {
		t.Errorf("one node: %v", err)
	}

	join(t, net, "b")
	if err := a.Get("missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("two nodes: got %v, want ErrNotFound", err)
	}
}

// Info finds the matches on this node and on the other nodes.
func TestInfo(t *testing.T) {
	net := meshtest.New()
	a, b := join(t, net, "a"), join(t, net, "b")
	mustWrite(t, filepath.Join(a.base, "f1"), nil)
	mustWrite(t, filepath.Join(b.base, "f2"), nil)
	mustWrite(t, filepath.Join(b.base, "f3"), nil)
	mustWrite(t, filepath.Join(b.base, "d", "x"), nil)

	for file, want := range map[string][]string{
		"f*":   {"f1", "f2", "f3"},
		"f1":   {"f1"},
		"f2":   {"f2"},
		"d":    {"d/x"},
		"none": nil,
	} {
		if diff := cmp.Diff(want, a.Info(file)); diff != "" {
			t.Errorf("%v (-want +got):\n%v", file, diff)
		}
	}
}

// A node that does not answer gives an error, and no wait without end.
func TestSilentPeer(t *testing.T) {
	setTimeout(t, 50*time.Millisecond)

	var silent atomic.Int64
	silent.Store(int64(TYPE_INFO))

	net := meshtest.New()
	a := join(t, net, "a")
	mustWrite(t, filepath.Join(a.base, "here"), nil)
	playPeer(t, net, "b", func(m Message) *Message {
		if m.Type == MessageType(silent.Load()) {
			return nil
		}
		return offer(Message{Part: 1, Perm: 0600}, []byte("data"))(m)
	})

	if err := a.Get("f"); err == nil || err.Error() != "timeout" {
		t.Errorf("Get: got %v, want a timeout", err)
	}
	if _, err := a.Stream("f"); err == nil || err.Error() != "timeout" {
		t.Errorf("Stream: got %v, want a timeout", err)
	}
	if diff := cmp.Diff([]string{"here"}, a.Info("here")); diff != "" {
		t.Errorf("Info (-want +got):\n%v", diff)
	}

	// now it tells about the file, but it does not send the part. The loops are
	// for a machine too slow to answer in time.
	silent.Store(int64(TYPE_XFER))

	w := a.AddWaiter("f")
	defer w.Release()
	polltest.Until(t, "a transfer starts", func() bool { return a.Get("f") == nil })
	waitTransfers(t, a)
	if err := w.Err(); err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Errorf("transfer: got %v, want a timeout", err)
	}

	var c chan []byte
	polltest.Until(t, "a stream starts", func() bool {
		var err error
		c, err = a.Stream("f")
		return err == nil
	})
	if got := readStream(c); got != "" {
		t.Errorf("streamed %q", got)
	}
}

// Bug: one node that did not answer made Info drop the files of this node and
// of the other nodes.
func TestInfoSilentPeer(t *testing.T) {
	setTimeout(t, 300*time.Millisecond)
	logs := logRing(t, log.WARN)

	net := meshtest.New()
	a, b := join(t, net, "a"), join(t, net, "b")
	mustWrite(t, filepath.Join(a.base, "f1"), nil)
	mustWrite(t, filepath.Join(b.base, "f2"), nil)
	playPeer(t, net, "silent", func(m Message) *Message { return nil })

	if diff := cmp.Diff([]string{"f1", "f2"}, a.Info("f*")); diff != "" {
		t.Errorf("files (-want +got):\n%v", diff)
	}
	if want := "no answer about f* from 1 of 2 nodes, using the other answers"; strings.Count(logs(), want) != 1 {
		t.Errorf("log = %q, want %q one time", logs(), want)
	}
}

// Bug: one node that did not answer made Get and Stream fail, although another
// node had the file.
func TestSilentPeerAndOtherNode(t *testing.T) {
	setTimeout(t, 300*time.Millisecond)

	const data = "-rw-r--r-- data"
	tests := []struct {
		name, file, head string
		wantErr          string
		want             map[string]string
	}{
		{"file", "f", "", "", map[string]string{"f": data}},
		{"directory", "d", "", "", map[string]string{"d/1": data, "d/2": data, "d/3": data, "d/4": data}},
		{"no node that answers has it", "missing", "", "timeout", nil},
		{"the head node answers", "f", "b", "", map[string]string{"f": data}},
		{"the head node is silent", "f", "silent1", "timeout", nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := logRing(t, log.WARN)
			net := meshtest.New()
			a, b := join(t, net, "a"), join(t, net, "b")
			a.head, a.hash = tt.head, tt.head != ""
			for _, file := range []string{"f", "d/1", "d/2", "d/3", "d/4"} {
				mustWrite(t, filepath.Join(b.base, file), []byte("data"))
			}
			for _, name := range []string{"silent2", "silent1"} {
				playPeer(t, net, name, func(m Message) *Message { return nil })
			}

			// Get waits one time, also for a directory, so it warns one time
			warnings := 0
			check := func(what string, err error) {
				t.Helper()

				got := ""
				if err != nil {
					got = err.Error()
				} else {
					warnings++
				}
				if got != tt.wantErr {
					t.Errorf("%v: got error %q, want %q", what, got, tt.wantErr)
				}
				if n := strings.Count(logs(), "no answer about "+tt.file+" from silent1, silent2"); n != warnings {
					t.Errorf("%v: %v warnings, want %v, log %q", what, n, warnings, logs())
				}
				if n := strings.Count(logs(), "no answer"); n != warnings {
					t.Errorf("%v: %v warnings about any file, want %v, log %q", what, n, warnings, logs())
				}
			}

			if tt.file != "d" {
				c, err := a.Stream(tt.file)
				check("Stream", err)
				if err == nil {
					if got := readStream(c); got != "data" {
						t.Errorf("streamed %q", got)
					}
				}
			}

			check("Get", getAndWait(t, a, tt.file))
			want := tt.want
			if want == nil {
				want = map[string]string{".": "directory"}
			}
			if diff := cmp.Diff(want, tree(t, a.base)); diff != "" {
				t.Errorf("files (-want +got):\n%v", diff)
			}
		})
	}
}

// Bug: each answer started the wait again, also a second answer of one node, so
// info had no end while another node was silent.
func TestInfoRepeatedAnswer(t *testing.T) {
	setTimeout(t, 300*time.Millisecond)

	for _, tt := range []struct {
		name   string
		silent map[string]bool    // the nodes that info does not wait for
		from   func(i int) string // the name in answer i
	}{
		{"node that answered", map[string]bool{}, func(int) string { return "b" }},
		{"late answer of a silent node", map[string]bool{"b": true}, func(int) string { return "b" }},
		{"other names", map[string]bool{}, func(i int) string { return strings.Repeat("b", i+1) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			net := meshtest.New()
			a, b := join(t, net, "a"), net.Join("b", nil)
			playPeer(t, net, "silent", func(m Message) *Message { return nil })

			stop, done := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(done)

				tid := (<-b.Receive()).Body.(Message).TID
				// the answers have an end, so that info has one without the fix
				for i := range 100 {
					b.Set([]string{"a"}, Message{Type: TYPE_RESPONSE, From: tt.from(i), Filename: "f", TID: tid, ACK: true, Part: 1})

					select {
					case <-time.After(timeout / 10):
					case <-stop:
						return
					}
				}
			}()

			var (
				info *Files
				err  error
			)
			start := time.Now()
			polltest.Within(t, "info", func() { info, err = a.info("f", tt.silent) })
			took := time.Since(start)
			close(stop)
			<-done

			if err != nil {
				t.Fatal(err)
			}
			if took > 5*timeout {
				t.Errorf("info took %v with a timeout of %v", took, timeout)
			}
			if !tt.silent["silent"] {
				t.Error("the silent node is not in silent")
			}

			answers := 0
			for _, m := range info.messages() {
				if m.From == "b" {
					answers++
				}
			}
			if answers != 1 {
				t.Errorf("info has %v answers of the node, want 1", answers)
			}
		})
	}
}

// A node that misses one answer of a directory can be the only one with a later
// file. Get asks it again, and does not report that the file is not found.
func TestSilentPeerHasLaterFile(t *testing.T) {
	setTimeout(t, 300*time.Millisecond)

	for _, tt := range []struct {
		name    string
		answers bool
		wantErr string
	}{
		{"the node answers again", true, ""},
		{"the node stays silent", false, "timeout"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			net := meshtest.New()
			a := join(t, net, "a")

			var (
				mu    sync.Mutex
				first string // the file that Get asks for first
				asked int    // requests that the owner of the later file got
			)
			for name, own := range map[string]string{"b": "d/1", "c": "d/2"} {
				playPeer(t, net, name, func(m Message) *Message {
					if m.Type != TYPE_INFO {
						return offer(Message{}, []byte("data"))(m)
					} else if m.Filename == "d" {
						return offer(Message{Glob: []string{own}}, nil)(m)
					}

					mu.Lock()
					defer mu.Unlock()

					if first == "" {
						first = m.Filename
					}

					switch {
					case m.Filename != own && m.Filename == first:
						return nil
					case m.Filename != own:
						return &Message{Filename: m.Filename}
					case m.Filename != first:
						// too late for the first request, the other node ends it
						if asked++; asked == 1 || !tt.answers {
							return nil
						}
					}

					return offer(Message{Part: 1, Perm: 0644}, nil)(m)
				})
			}

			got := ""
			if err := getAndWait(t, a, "d"); err != nil {
				got = err.Error()
			}
			if got != tt.wantErr {
				t.Errorf("Get: got error %q, want %q", got, tt.wantErr)
			}

			const data = "-rw-r--r-- data"
			mu.Lock()
			want := map[string]string{first: data}
			mu.Unlock()
			if tt.answers {
				want = map[string]string{"d/1": data, "d/2": data}
			}
			if diff := cmp.Diff(want, tree(t, a.base)); diff != "" {
				t.Errorf("files (-want +got):\n%v", diff)
			}
		})
	}
}

// A listed file that stays without an answer when Get asks again does not stop
// the request for the next one, which a node can answer now.
func TestSilentPeerAgainThenLaterFile(t *testing.T) {
	setTimeout(t, 300*time.Millisecond)

	net := meshtest.New()
	a := join(t, net, "a")

	var (
		mu    sync.Mutex
		first string // the file that Get asks for first, in both passes
		later string
	)
	playPeer(t, net, "silent", func(m Message) *Message { return nil })
	playPeer(t, net, "b", func(m Message) *Message {
		if m.Type != TYPE_INFO {
			return offer(Message{}, []byte("data"))(m)
		} else if m.Filename == "d" {
			return offer(Message{Glob: []string{"d/1", "d/2"}}, nil)(m)
		}

		mu.Lock()
		defer mu.Unlock()

		switch {
		case first == "" || m.Filename == first:
			// b does not have it, so only the silent node can
			first = m.Filename
			return &Message{Filename: m.Filename}
		case later == "":
			later = m.Filename
			return nil
		}

		return offer(Message{Part: 1, Perm: 0644}, nil)(m)
	})

	if err := getAndWait(t, a, "d"); err == nil || err.Error() != "timeout" {
		t.Errorf("Get: got %v, want a timeout", err)
	}

	mu.Lock()
	want := map[string]string{later: "-rw-r--r-- data"}
	mu.Unlock()
	if diff := cmp.Diff(want, tree(t, a.base)); diff != "" {
		t.Errorf("files (-want +got):\n%v", diff)
	}
}

// With a silent node, a listed file that no other node can send does not stop
// the transfer of the other files, and Get does not wait again for each of them.
func TestSilentPeerAndMissingFiles(t *testing.T) {
	const missing = 40
	setTimeout(t, 300*time.Millisecond)

	for _, tt := range []struct {
		name  string
		lists bool // the silent node answers the request for the directory
	}{
		{"silent for each request", false},
		{"silent after the list", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			net := meshtest.New()
			a, b := join(t, net, "a"), join(t, net, "b")
			want := make(map[string]string)
			for i := range 4 {
				file := fmt.Sprintf("d/f%v", i)
				want[file] = "-rw-r--r-- data"
				mustWrite(t, filepath.Join(b.base, file), []byte("data"))
			}
			for i := range missing {
				if err := os.Symlink("missing", filepath.Join(b.base, fmt.Sprintf("d/link%v", i))); err != nil {
					t.Fatal(err)
				}
			}
			playPeer(t, net, "silent", func(m Message) *Message {
				if tt.lists && m.Filename == "d" {
					return offer(Message{Glob: []string{"d/other"}}, nil)(m)
				}
				return nil
			})

			start := time.Now()
			if err := getAndWait(t, a, "d"); err == nil || err.Error() != "timeout" {
				t.Errorf("Get: got %v, want a timeout", err)
			}
			if d := time.Since(start); d > missing*timeout/2 {
				t.Errorf("Get took %v, so it waited for the silent node again and again", d)
			}
			if diff := cmp.Diff(want, tree(t, a.base)); diff != "" {
				t.Errorf("files (-want +got):\n%v", diff)
			}
		})
	}
}

// A message that the mesh cannot send gives an error to the caller, or to the
// log when it is an answer.
func TestSendError(t *testing.T) {
	net := meshtest.New()
	a, b := join(t, net, "a"), join(t, net, "b")
	mustWrite(t, filepath.Join(a.base, "here"), nil)
	mustWrite(t, filepath.Join(b.base, "f"), []byte("data"))

	refuse := func(typ MessageType) {
		net.SetHook(func(from, to string, body interface{}) (bool, error) {
			if sentMessage(body).Type == typ {
				return false, errors.New("no ACK")
			}
			return true, nil
		})
	}
	check := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "no ACK") {
			t.Errorf("%v: got %v, want the error of the mesh", what, err)
		}
	}

	refuse(TYPE_INFO)
	check("Get", a.Get("f"))
	_, err := a.Stream("f")
	check("Stream", err)
	if got := a.Info("here"); got != nil {
		t.Errorf("Info: got %q, want nil", got)
	}

	refuse(TYPE_XFER)
	check("transfer", getAndWait(t, a, "f"))

	refuse(TYPE_RESPONSE)
	logs := logRing(t, log.ERROR)
	b.handleInfo(&Message{Type: TYPE_INFO, From: "a", Filename: "f"})
	if got := logs(); !strings.Contains(got, "handleInfo: sending message:") {
		t.Errorf("lost info answer: log %q", got)
	}
	b.handleXfer(&Message{Type: TYPE_XFER, From: "a", Filename: "f"})
	if got := logs(); !strings.Contains(got, "handlePart: sending message:") {
		t.Errorf("lost part: log %q", got)
	}
}

// A node that leaves during a transfer gives an error and no partial file.
func TestPeerLeaves(t *testing.T) {
	net := meshtest.New()
	a, b := join(t, net, "a"), join(t, net, "b")
	mustWrite(t, filepath.Join(b.base, "f"), make([]byte, PART_SIZE+1))

	setTimeout(t, 50*time.Millisecond)

	var requests atomic.Int64
	net.SetHook(func(from, to string, body interface{}) (bool, error) {
		if sentMessage(body).Type == TYPE_XFER && requests.Add(1) == 2 {
			net.Leave("b")
			return false, nil
		}
		return true, nil
	})

	w := a.AddWaiter("f")
	defer w.Release()
	polltest.Until(t, "a transfer starts", func() bool { return a.Get("f") == nil })
	waitTransfers(t, a)

	if err := w.Err(); err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Errorf("got %v, want a timeout", err)
	}
	if diff := cmp.Diff(map[string]string{".": "directory"}, tree(t, a.base)); diff != "" {
		t.Errorf("files (-want +got):\n%v", diff)
	}
}

// The transfer asks again for a part that was lost.
func TestLostPart(t *testing.T) {
	setTimeout(t, 500*time.Millisecond)

	net := meshtest.New()
	a, b := join(t, net, "a"), join(t, net, "b")
	mustWrite(t, filepath.Join(b.base, "f"), []byte("data"))

	var lost atomic.Bool
	net.SetHook(func(from, to string, body interface{}) (bool, error) {
		return len(sentMessage(body).Data) == 0 || lost.Swap(true), nil
	})

	w := a.AddWaiter("f")
	defer w.Release()
	polltest.Until(t, "a transfer starts", func() bool { return a.Get("f") == nil })
	waitTransfers(t, a)

	if err := w.Err(); err != nil {
		t.Error(err)
	}
	if !lost.Load() {
		t.Error("no part was lost")
	}
	if diff := cmp.Diff(map[string]string{"f": "-rw-r--r-- data"}, tree(t, a.base)); diff != "" {
		t.Errorf("files (-want +got):\n%v", diff)
	}
}

// A file that has no place on this node gives an error and changes nothing.
func TestGetOverConflict(t *testing.T) {
	tests := []struct {
		name, local, file, data string
	}{
		{"below a file", "x", "x/f", "data"},
		{"empty, below a file", "x", "x/f", ""},
		{"over a directory", "d/keep", "d", "data"},
		{"empty, over a directory", "d/keep", "d", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			net := meshtest.New()
			a, b := join(t, net, "a"), join(t, net, "b")
			mustWrite(t, filepath.Join(a.base, tt.local), []byte("mine"))
			mustWrite(t, filepath.Join(b.base, tt.file), []byte(tt.data))

			if err := getAndWait(t, a, tt.file); err == nil {
				t.Error("no error")
			}
			if diff := cmp.Diff(map[string]string{tt.local: "-rw-r--r-- mine"}, tree(t, a.base)); diff != "" {
				t.Errorf("files (-want +got):\n%v", diff)
			}
		})
	}
}

// With a head node, Get and Stream use its copy when it differs from the local one.
func TestHeadNode(t *testing.T) {
	tests := []struct {
		name                string
		headHash, localHash string // empty for no file
		want                string
	}{
		{"head differs", "1", "2", "head"},
		{"same hash", "1", "1", "local"},
		{"only the head has it", "1", "", "head"},
		{"head lacks it", "", "2", "local"},
		{"only another node has it", "", "", "other"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			net := meshtest.New()
			a := join(t, net, "a")
			a.head, a.hash = "head", true

			put := func(iom *IOMeshage, data, hash string) {
				if hash != "" {
					mustWrite(t, filepath.Join(iom.base, "f"), []byte(data))
					iom.updateHash("f", hash)
				}
			}
			put(a, "local", tt.localHash)
			put(join(t, net, "head"), "head", tt.headHash)
			put(join(t, net, "other"), "other", "3")

			c, err := a.Stream("f")
			if err != nil {
				t.Fatal(err)
			}
			if got := readStream(c); got != tt.want {
				t.Errorf("streamed %q, want %q", got, tt.want)
			}

			if err := getAndWait(t, a, "f"); err != nil {
				t.Error(err)
			}
			if diff := cmp.Diff(map[string]string{"f": "-rw-r--r-- " + tt.want}, tree(t, a.base)); diff != "" {
				t.Errorf("files after Get (-want +got):\n%v", diff)
			}
		})
	}
}

// Bug: with a head node and no file hashes, Get replaced the local file, or did
// not find it when no other node had it.
func TestHeadNodeWithoutHashes(t *testing.T) {
	for file, want := range map[string]string{
		"both":  "local",
		"local": "local",
		"head":  "head",
	} {
		t.Run(file, func(t *testing.T) {
			net := meshtest.New()
			node := net.Join("a", nil)
			a, err := newIOMeshage(t.TempDir(), node, "head", false)
			if err != nil {
				t.Fatal(err)
			}
			node.Deliver(a.Messages)
			head := join(t, net, "head")

			for _, name := range []string{"both", "local"} {
				mustWrite(t, filepath.Join(a.base, name), []byte("local"))
			}
			for _, name := range []string{"both", "head"} {
				mustWrite(t, filepath.Join(head.base, name), []byte("head"))
			}

			if c, err := a.Stream(file); err != nil {
				t.Errorf("Stream: %v", err)
			} else if got := readStream(c); got != want {
				t.Errorf("streamed %q, want %q", got, want)
			}

			if err := getAndWait(t, a, file); err != nil {
				t.Errorf("Get: %v", err)
			}
			if got, err := os.ReadFile(filepath.Join(a.base, file)); err != nil || string(got) != want {
				t.Errorf("after Get: got %q, %v, want %q", got, err, want)
			}
		})
	}
}

// When the nodes have different copies, Get uses the newest.
func TestNewestCopy(t *testing.T) {
	for _, newest := range []string{"b", "c"} {
		t.Run(newest, func(t *testing.T) {
			net := meshtest.New()
			a := join(t, net, "a")
			for _, name := range []string{"b", "c"} {
				iom := join(t, net, name)
				path := filepath.Join(iom.base, "f")
				mustWrite(t, path, []byte(name))
				iom.updateHash("f", name)

				if name != newest {
					old := time.Now().Add(-time.Hour)
					if err := os.Chtimes(path, old, old); err != nil {
						t.Fatal(err)
					}
				}
			}

			if err := getAndWait(t, a, "f"); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(map[string]string{"f": "-rw-r--r-- " + newest}, tree(t, a.base)); diff != "" {
				t.Errorf("files (-want +got):\n%v", diff)
			}
		})
	}
}

// A node takes a part that it sees on its way to another node, and serves it
// before the file is complete.
func TestPartInFlight(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef"), PART_SIZE/16+1)
	part := func(p int64) []byte { return data[p*PART_SIZE : min((p+1)*PART_SIZE, int64(len(data)))] }

	net := meshtest.New()
	a := join(t, net, "a")
	asked, release := make(chan struct{}, 2*MAX_ATTEMPTS), make(chan struct{})
	free := sync.OnceFunc(func() { close(release) })
	playPeer(t, net, "b", func(m Message) *Message {
		if m.Type == TYPE_INFO {
			return &Message{ACK: true, Filename: m.Filename, Part: 2, Perm: 0600}
		}
		asked <- struct{}{}
		<-release
		return &Message{ACK: true, Filename: m.Filename, Part: m.Part, Data: part(m.Part)}
	})
	t.Cleanup(free) // before the cleanup of playPeer

	w := a.AddWaiter("f")
	defer w.Release()
	if err := a.Get("f"); err != nil {
		t.Fatal(err)
	}
	waitChan(t, asked, "the request for the first part")
	if err := a.Get("f"); !errors.Is(err, ErrInFlight) {
		t.Errorf("second Get: got %v, want ErrInFlight", err)
	}

	missing := a.Status()[0].Inflight
	present := 1 - missing
	for _, p := range []int64{missing, present} {
		a.MITM(&Message{Type: TYPE_RESPONSE, ACK: true, Filename: "f", Part: p, Data: part(p)})
	}

	c := net.Join("c", nil)
	for _, typ := range []MessageType{TYPE_XFER, TYPE_WHOHAS} {
		if got := ask(t, c, "a", Message{Type: typ, Filename: "f", Part: missing}); got.ACK {
			t.Errorf("%v of the missing part: got an ACK", typ)
		}

		got := ask(t, c, "a", Message{Type: typ, Filename: "f", Part: present})
		if !got.ACK || got.Part != present {
			t.Errorf("%v of the present part: ACK %v, part %v, want part %v", typ, got.ACK, got.Part, present)
		}
		if typ == TYPE_XFER && !bytes.Equal(got.Data, part(present)) {
			t.Errorf("the present part has %v bytes that differ from the %v bytes in the file", len(got.Data), len(part(present)))
		}
	}

	free()
	waitTransfers(t, a)
	if err := w.Err(); err != nil {
		t.Error(err)
	}
	if got, err := os.ReadFile(filepath.Join(a.base, "f")); err != nil || !bytes.Equal(got, data) {
		t.Errorf("got %v bytes that differ from the %v bytes of the file, error %v", len(got), len(data), err)
	}
	if n := len(asked); n != 0 {
		t.Errorf("asked %v more times for a part, although the other part was present", n)
	}
}

// A snooped part that cannot be written does not count as complete.
func TestSnoopWriteError(t *testing.T) {
	a := join(t, meshtest.New(), "a")
	if err := os.RemoveAll(addTransfer(t, a, "f", 1, -1).Dir); err != nil {
		t.Fatal(err)
	}

	a.MITM(&Message{Type: TYPE_RESPONSE, ACK: true, Filename: "f", Data: []byte("data")})

	if got := a.Status()[0].Parts; len(got) != 0 {
		t.Errorf("complete parts: %v", got)
	}
}

// With file hashes on, an info answer has the hash of the file.
func TestHashFiles(t *testing.T) {
	net := meshtest.New()
	node := net.Join("b", nil)
	b, err := newIOMeshage(t.TempDir(), node, "", true)
	if err != nil {
		t.Fatal(err)
	}
	node.Deliver(b.Messages)

	want := mustHash(t, []byte("data"))
	mustWrite(t, filepath.Join(b.base, "f"), []byte("data"))
	waitHash(t, b, "f", want)

	if got := ask(t, net.Join("c", nil), "b", Message{Type: TYPE_INFO, Filename: "f"}); got.Hash != want {
		t.Errorf("hash = %q, want %q", got.Hash, want)
	}
}

// The debug log names the node that a file comes from.
func TestDebugLog(t *testing.T) {
	logs := logRing(t, log.DEBUG)

	net := meshtest.New()
	a, b := join(t, net, "a"), join(t, net, "b")
	mustWrite(t, filepath.Join(b.base, "f"), []byte("data"))

	a.Info("f")
	c, err := a.Stream("f")
	if err != nil {
		t.Fatal(err)
	}
	readStream(c)
	if err := getAndWait(t, a, "f"); err != nil {
		t.Fatal(err)
	}
	a.handleResponse(&Message{TID: 1})

	got := strings.Join(strings.Fields(logs()), " ")
	for _, want := range []string{
		"sent info request to 1 nodes",
		"got info from: b",
		"got part from: b",
		"found file on node b with 1 parts",
		"got iomessage from b, type RESPONSE",
		"dropping message for invalid TID: 1",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is not in the log", want)
		}
	}
	if t.Failed() {
		t.Log(logs())
	}
}

// A message of an unknown type does not stop the message pump.
func TestUnknownMessageType(t *testing.T) {
	logs := logRing(t, log.ERROR)

	net := meshtest.New()
	b, c := join(t, net, "b"), net.Join("c", nil)
	mustWrite(t, filepath.Join(b.base, "f"), []byte("data"))

	if _, err := c.Set([]string{"b"}, Message{From: "c", Type: 9}); err != nil {
		t.Fatal(err)
	}
	if got := ask(t, c, "b", Message{Type: TYPE_INFO, Filename: "f", TID: 7}); !got.ACK || got.TID != 7 {
		t.Errorf("next request: got %+v", got)
	}
	if got := logs(); !strings.Contains(got, "invalid message type: MessageType(9)") {
		t.Errorf("log: %q", got)
	}
}

// Two requests at the same time never have the same TID.
func TestDuplicateTID(t *testing.T) {
	a := join(t, meshtest.New(), "a")

	a.rand = rand.New(rand.NewSource(1))
	first, _ := a.newTID()
	a.rand = rand.New(rand.NewSource(1))
	second, _ := a.newTID()

	if first == second {
		t.Errorf("both TIDs are %v", first)
	}
	if n := len(a.TIDs); n != 2 {
		t.Errorf("%v transactions, want 2", n)
	}

	// an unknown TID changes nothing
	a.unregisterTID(first)
	a.unregisterTID(first)
	if a.TIDs[second] == nil || len(a.TIDs) != 1 {
		t.Errorf("transactions left: %v, want only %v", a.TIDs, second)
	}
}

// A base directory that cannot be made is an error.
func TestNewBaseBelowFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	mustWrite(t, file, nil)

	if _, err := New(filepath.Join(file, "base"), nil, "", false); err == nil {
		t.Error("no error")
	}
}

// FuzzMessage gives a node a message with any content.
func FuzzMessage(f *testing.F) {
	const secret = "content of the secret file"

	net := meshtest.New()
	a, peer := join(f, net, "a"), net.Join("peer", nil)
	parent := filepath.Dir(a.base)
	mustWrite(f, filepath.Join(parent, "secret"), []byte(secret))
	mustWrite(f, filepath.Join(a.base, "f"), []byte("data"))

	for typ := TYPE_INFO; typ <= TYPE_RESPONSE+1; typ++ {
		for _, name := range []string{"f", "t", "../secret", "[", "*"} {
			for _, part := range []int64{-1, 0, 1, 9, 1 << 62} {
				f.Add(int(typ), name, part, true, []byte("x"))
			}
		}
	}

	f.Fuzz(func(t *testing.T, typ int, name string, part int64, ack bool, data []byte) {
		addTransfer(t, a, "t", 2, -1)
		defer a.destroyTempTransfer("t", nil)

		m := Message{Type: MessageType(typ), From: "peer", Filename: name, Part: part, TID: 5, ACK: ack, Data: data}

		snooped := m
		snooped.Type = TYPE_RESPONSE
		a.MITM(&snooped)

		want := 1
		switch m.Type {
		case TYPE_INFO:
			a.handleInfo(&m)
		case TYPE_WHOHAS:
			a.handleWhohas(&m)
		case TYPE_XFER:
			a.handleXfer(&m)
		default:
			a.handleResponse(&m)
			want = 0
		}

		if got := len(peer.Receive()); got != want {
			t.Fatalf("%v answers, want %v", got, want)
		}
		if want == 1 {
			resp := (<-peer.Receive()).Body.(Message)
			if resp.Type != TYPE_RESPONSE || resp.TID != m.TID || resp.Filename != name {
				t.Errorf("the answer %+v is not for the request", resp)
			}
			if bytes.Contains(resp.Data, []byte(secret)) {
				t.Error("the answer has the content of a file outside the base")
			}
			for _, file := range resp.Glob {
				if strings.HasPrefix(file, "..") {
					t.Errorf("the answer lists %q", file)
				}
			}
			if m.Type == TYPE_XFER && resp.ACK && len(resp.Data) == 0 {
				t.Error("an ACK with no data")
			}
		}

		for p := range a.Status()[0].Parts {
			if p != 0 && p != 1 {
				t.Errorf("part %v of 2 is complete", p)
			}
		}

		entries, err := os.ReadDir(parent)
		if err != nil || len(entries) != 2 {
			t.Errorf("next to the base: %v, %v", entries, err)
		}
	})
}
