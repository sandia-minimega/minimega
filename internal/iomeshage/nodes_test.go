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
