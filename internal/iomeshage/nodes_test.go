// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package iomeshage

import (
	"errors"
	"fmt"
	"math"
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
)

// join adds an iomeshage node to net. Its base directory is the only entry of
// its parent directory.
func join(t *testing.T, net *meshtest.Net, name string) *IOMeshage {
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
func addTransfer(t *testing.T, iom *IOMeshage, file string, numParts int, inflight int64) *Transfer {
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
	a := join(t, net, "a")
	join(t, net, "b")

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
		}

		for _, tt := range tests {
			t.Run(fmt.Sprintf("%v, %v parts", tt.name, parts), func(t *testing.T) {
				net := meshtest.New()
				a := join(t, net, "a")
				mustWrite(t, filepath.Join(a.base, "other"), []byte("mine"))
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
		{"empty", 0, ""},
		{"lost", 0, ""},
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
	net := meshtest.New()
	a := join(t, net, "a")
	playPeer(t, net, "evil", offer(Message{Part: 2, Perm: 0600}, []byte("bad")))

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
}

// Bug: a snooped part with a wrong number or size counted as complete.
func TestSnoopInvalidPart(t *testing.T) {
	tests := []struct {
		name     string
		numParts int
		inflight int64
		part     int64
		data     string
		want     map[int64]bool
	}{
		{"good", 2, 0, 1, "end", map[int64]bool{1: true}},
		{"negative", 1, 0, -1, "bad", map[int64]bool{}},
		{"after the last", 1, 0, 1, "bad", map[int64]bool{}},
		{"far after the last", 1, 0, 7, "bad", map[int64]bool{}},
		{"short", 2, 1, 0, "bad", map[int64]bool{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := join(t, meshtest.New(), "a")
			addTransfer(t, a, "f", tt.numParts, tt.inflight)

			a.MITM(&Message{Type: TYPE_RESPONSE, ACK: true, Filename: "f", Part: tt.part, Data: []byte(tt.data)})

			if diff := cmp.Diff(tt.want, a.Status()[0].Parts); diff != "" {
				t.Errorf("complete parts (-want +got):\n%v", diff)
			}
		})
	}
}

// Bug: a node that sent a part held drainLock, so a slow receiver blocked the
// end of the transfers of the sender, and then all its answers.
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
