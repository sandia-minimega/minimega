// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package meshage

import (
	"bytes"
	"encoding/gob"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// handshakeOut is what newConnection wrote: its name, solicited, its
// version, and the start MSA. count is the number of values that decode.
type handshakeOut struct {
	count     int
	name      string
	solicited bool
	version   string
	msa       Message
}

func decodeHandshake(b []byte) handshakeOut {
	var out handshakeOut
	dec := gob.NewDecoder(bytes.NewReader(b))
	for _, v := range []any{&out.name, &out.solicited, &out.version, &out.msa} {
		if dec.Decode(v) != nil {
			return out
		}
		out.count++
	}

	return out
}

func TestNewConnection(t *testing.T) {
	quiet(t)

	handshake := gobStream(t, "b", "test")
	name := gobStream(t, "b")
	boom := iotest.ErrReader(errors.New("boom"))

	tests := []struct {
		name       string
		degree     uint
		in         io.Reader // nil: an accepted handshake from b
		fragmented bool
		okWrites   int // with failWrites
		failWrites bool
		solicited  bool
		written    int // the values written by a failed handshake
	}{
		{name: "accepts"},
		{name: "solicited", degree: 1, solicited: true},
		{name: "version mismatch", in: bytes.NewReader(gobStream(t, "b", "old"))},
		{name: "fragmented", fragmented: true},
		{name: "name write fails", failWrites: true, okWrites: 0, written: 0},
		{name: "solicited write fails", failWrites: true, okWrites: 1, written: 1},
		{name: "version write fails", failWrites: true, okWrites: 2, written: 2},
		{name: "hangs up before name", in: bytes.NewReader(nil), written: 3},
		{name: "bad name", in: boom, written: 3},
		{name: "hangs up before version", in: bytes.NewReader(name), written: 3},
		{name: "bad version", in: io.MultiReader(bytes.NewReader(name), boom), written: 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := testNode(t, "a")
			n.timeout = 100 * time.Millisecond
			n.degree = tt.degree

			accepted := !tt.failWrites && tt.written == 0
			pr, pw := io.Pipe()
			defer pw.Close()

			conn := &scriptConn{failWrites: tt.failWrites, okWrites: tt.okWrites}
			switch {
			case tt.fragmented:
				conn.r = io.MultiReader(iotest.OneByteReader(bytes.NewReader(handshake)), pr)
			case tt.in != nil && accepted:
				conn.r = io.MultiReader(tt.in, pr)
			case accepted:
				conn.r = io.MultiReader(bytes.NewReader(handshake), pr)
			default:
				conn.r = tt.in
			}

			n.newConnection(conn)

			if accepted {
				polltest.Until(t, "the handshake and the start MSA to be written", func() bool {
					return decodeHandshake(conn.written()).count == 4
				})
				// A handler that ends with fewer clients than the degree solicits until it has them.
				n.SetDegree(0)
				pw.Close()
				waitGoroutines(t)

				out := decodeHandshake(conn.written())
				if out.name != "a" || out.solicited != tt.solicited || out.version != "test" {
					t.Errorf("handshake = %q, %v, %q; want a, %v, test", out.name, out.solicited, out.version, tt.solicited)
				}
				if out.msa.Command != MSA || !cmp.Equal(out.msa.Body, []string{"b"}) {
					t.Errorf("start message = %v with body %v, want a MSA with body [b]", &out.msa, out.msa.Body)
				}
			} else {
				if !conn.isClosed() {
					t.Error("the conn is open after a failed handshake")
				}
				if n.hasClient("b") {
					t.Error("b is a client after a failed handshake")
				}
				if got := decodeHandshake(conn.written()).count; got != tt.written {
					t.Errorf("%v values written, want %v", got, tt.written)
				}
				waitGoroutines(t)
			}

			if got := n.numClients(); got != 0 {
				t.Errorf("%v clients after the goroutines ended, want 0", got)
			}
		})
	}
}

// remoteResult is what the remote end of a dial read.
type remoteResult struct {
	name, version string
	msa           Message
	err           error // the error of the last read
}

func TestDial(t *testing.T) {
	quiet(t)

	send := func(values ...any) func(*gob.Encoder, *gob.Decoder) remoteResult {
		return func(enc *gob.Encoder, dec *gob.Decoder) remoteResult {
			for _, v := range values {
				if err := enc.Encode(v); err != nil {
					return remoteResult{err: err}
				}
			}

			return remoteResult{}
		}
	}
	readEOF := func(values ...any) func(*gob.Encoder, *gob.Decoder) remoteResult {
		return func(enc *gob.Encoder, dec *gob.Decoder) remoteResult {
			if r := send(values...)(enc, dec); r.err != nil {
				return r
			}
			var s string

			return remoteResult{err: dec.Decode(&s)}
		}
	}
	accept := func(version string) func(*gob.Encoder, *gob.Decoder) remoteResult {
		return func(enc *gob.Encoder, dec *gob.Decoder) remoteResult {
			if r := send("b", false, version)(enc, dec); r.err != nil {
				return r
			}
			var r remoteResult
			for _, v := range []any{&r.name, &r.version, &r.msa} {
				if r.err = dec.Decode(v); r.err != nil {
					return r
				}
			}
			r.err = enc.Encode(Message{Command: ACK, ID: r.msa.ID})

			return r
		}
	}

	tests := []struct {
		name      string
		refused   bool
		known     bool // a has a client b
		solicited bool
		remote    func(*gob.Encoder, *gob.Decoder) remoteResult
		err       string // the exact error, or a prefix with refused
		eof       bool   // the remote reads EOF
		joined    bool   // the dial adds b
	}{
		{name: "refused", refused: true, solicited: true, err: "dial 127.0.0.1: "},
		{name: "closed before name", solicited: true, remote: send(), err: "dial 127.0.0.1: EOF"},
		{name: "closed before solicited", solicited: true, remote: send("b"), err: "dial 127.0.0.1: EOF"},
		{name: "closed before version", solicited: true, remote: send("b", true), err: "dial 127.0.0.1: EOF"},
		{name: "self", solicited: true, remote: readEOF("a", true, "test"), err: "cannot mesh dial yourself", eof: true},
		{name: "already connected", known: true, solicited: true, remote: readEOF("b", true, "test"), err: "already connected to b", eof: true},
		{name: "remote full", solicited: true, remote: readEOF("b", false, "test"), eof: true},
		{name: "success", remote: accept("test"), joined: true},
		{name: "version mismatch", remote: accept("old"), joined: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := testNode(t, "a")
			if tt.known {
				addClient(n, "b", &scriptConn{})
				defer removeClient(n, "b")
			}

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			n.port = ln.Addr().(*net.TCPAddr).Port

			results := make(chan remoteResult, 1)
			if tt.refused {
				ln.Close()
			} else {
				defer ln.Close()
				go func() {
					conn, err := ln.Accept()
					if err != nil {
						results <- remoteResult{err: err}
						return
					}
					defer conn.Close()

					results <- tt.remote(gob.NewEncoder(conn), gob.NewDecoder(conn))
				}()
			}

			var dialErr error
			if tt.solicited {
				dialErr = n.dial("127.0.0.1", true)
			} else {
				dialErr = n.Dial("127.0.0.1")
			}

			switch {
			case tt.refused:
				if dialErr == nil || !strings.HasPrefix(dialErr.Error(), tt.err) || !strings.Contains(dialErr.Error(), "connection refused") {
					t.Errorf("dial error = %v, want %q and connection refused", dialErr, tt.err)
				}

				return
			case tt.err != "":
				if dialErr == nil || dialErr.Error() != tt.err {
					t.Errorf("dial error = %v, want %q", dialErr, tt.err)
				}
			default:
				if dialErr != nil {
					t.Errorf("dial error = %v, want nil", dialErr)
				}
			}

			var r remoteResult
			polltest.Within(t, "the remote to end", func() { r = <-results })

			if tt.eof && r.err != io.EOF {
				t.Errorf("remote read error = %v, want EOF", r.err)
			}
			if tt.joined {
				if r.err != nil {
					t.Fatalf("remote error = %v", r.err)
				}
				if r.name != "a" || r.version != "test" {
					t.Errorf("remote read %q, %q; want a, test", r.name, r.version)
				}
				if r.msa.Command != MSA || !cmp.Equal(r.msa.Body, []string{"b"}) {
					t.Errorf("start message = %v with body %v, want a MSA with body [b]", &r.msa, r.msa.Body)
				}
				polltest.Until(t, "a to drop b after the remote closes", func() bool { return !n.hasClient("b") })
			} else if !tt.known && n.hasClient("b") {
				t.Error("b is a client")
			}
		})
	}
}

// handshakeTimeout is the n.timeout of the tests of the handshake deadline.
const handshakeTimeout = 100 * time.Millisecond

// newConnection had no handshake deadline: a silent peer blocked the accept loop with no end.
func TestNewConnectionSilentPeer(t *testing.T) {
	quiet(t)

	tests := []struct {
		name  string
		reads int // the handshake values that the peer reads before it goes silent
	}{
		{name: "reads the handshake", reads: 3},
		{name: "reads nothing", reads: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := testNode(t, "a")
			n.timeout = handshakeTimeout

			local, remote := net.Pipe()
			t.Cleanup(func() { remote.Close() })

			read := make(chan error, 1)
			go func() {
				dec := gob.NewDecoder(remote)
				for _, v := range []any{new(string), new(bool), new(string)}[:tt.reads] {
					if err := dec.Decode(v); err != nil {
						read <- err
						return
					}
				}
				read <- nil
			}()

			polltest.Within(t, "newConnection to give up on a silent peer", func() { n.newConnection(local) })

			var err error
			polltest.Within(t, "the peer to read the handshake", func() { err = <-read })
			if err != nil {
				t.Errorf("the peer read the handshake: %v", err)
			}
			if _, err := local.Write([]byte{0}); !errors.Is(err, io.ErrClosedPipe) {
				t.Errorf("write after the handshake = %v, want %v: the conn is open", err, io.ErrClosedPipe)
			}
			if got := n.numClients(); got != 0 {
				t.Errorf("%v clients after a failed handshake, want 0", got)
			}
		})
	}
}

// silentListener accepts one connection on a listener of n.port and sends
// nothing. The returned channel gets the error of a read on the accepted conn.
func silentListener(t *testing.T, n *Node) <-chan error {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	n.port = ln.Addr().(*net.TCPAddr).Port

	accepted := make(chan net.Conn, 1)
	read := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			accepted <- nil
			read <- err
			return
		}
		accepted <- conn

		_, err = conn.Read(make([]byte, 1))
		read <- err
	}()

	t.Cleanup(func() {
		ln.Close()
		if conn := <-accepted; conn != nil {
			conn.Close()
		}
	})

	return read
}

// dial had no handshake deadline: a listener that accepted and stayed silent blocked dial with no end.
func TestDialSilentListener(t *testing.T) {
	quiet(t)

	n := testNode(t, "a")
	n.timeout = handshakeTimeout
	read := silentListener(t, n)

	var dialErr error
	polltest.Within(t, "dial to give up on a silent listener", func() { dialErr = n.Dial("127.0.0.1") })

	if dialErr == nil || !strings.Contains(dialErr.Error(), "i/o timeout") {
		t.Errorf("dial error = %v, want an i/o timeout", dialErr)
	}

	var err error
	polltest.Within(t, "the listener to read", func() { err = <-read })
	if err != io.EOF {
		t.Errorf("listener read = %v, want EOF: the conn is open", err)
	}
	if got := n.numClients(); got != 0 {
		t.Errorf("%v clients after a failed dial, want 0", got)
	}
}

// ackAll sends an ACK for each message that dec reads, until a read or a
// write fails.
func ackAll(enc *gob.Encoder, dec *gob.Decoder) error {
	for {
		var m Message
		if err := dec.Decode(&m); err != nil {
			return err
		}
		if err := enc.Encode(Message{Command: ACK, ID: m.ID}); err != nil {
			return err
		}
	}
}

// sendAfterDeadline waits until the handshake deadline of a handshake that
// ended at end has passed, and then sends a message to b.
func sendAfterDeadline(t *testing.T, n *Node, end time.Time) {
	t.Helper()

	if !n.hasClient("b") {
		t.Fatal("b is not a client after the handshake")
	}

	// The ACK wait of clientSend also uses n.timeout. The handshake deadline keeps the old value.
	n.timeout = 5 * time.Second
	polltest.Until(t, "the handshake deadline to pass", func() bool {
		return time.Since(end) > 2*handshakeTimeout
	})

	if err := n.clientSend("b", &Message{Command: MESSAGE, ID: 1}); err != nil {
		t.Errorf("send after the handshake deadline: %v", err)
	}
}

// The handshake deadline must not outlive the handshake: clientSend has no write deadline of its own.
func TestHandshakeClearsDeadline(t *testing.T) {
	quiet(t)

	t.Run("accept", func(t *testing.T) {
		n := testNode(t, "a")
		n.timeout = handshakeTimeout
		// A start MSA would wait for its ACK with the short n.timeout.
		n.lastMSA = time.Now()

		local, remote := net.Pipe()
		t.Cleanup(func() { remote.Close() })

		go func() {
			enc, dec := gob.NewEncoder(remote), gob.NewDecoder(remote)
			for _, v := range []any{new(string), new(bool), new(string)} {
				if dec.Decode(v) != nil {
					return
				}
			}
			for _, v := range []any{"b", "test"} {
				if enc.Encode(v) != nil {
					return
				}
			}
			ackAll(enc, dec)
		}()

		polltest.Within(t, "the handshake", func() { n.newConnection(local) })
		sendAfterDeadline(t, n, time.Now())
	})

	t.Run("dial", func(t *testing.T) {
		n := testNode(t, "a")
		n.timeout = handshakeTimeout
		n.lastMSA = time.Now()

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		n.port = ln.Addr().(*net.TCPAddr).Port

		accepted := make(chan net.Conn, 1)
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				accepted <- nil
				return
			}
			accepted <- conn

			enc, dec := gob.NewEncoder(conn), gob.NewDecoder(conn)
			for _, v := range []any{"b", false, "test"} {
				if enc.Encode(v) != nil {
					return
				}
			}
			for _, v := range []any{new(string), new(string)} {
				if dec.Decode(v) != nil {
					return
				}
			}
			ackAll(enc, dec)
		}()
		t.Cleanup(func() {
			ln.Close()
			if conn := <-accepted; conn != nil {
				conn.Close()
			}
		})

		var dialErr error
		polltest.Within(t, "the handshake", func() { dialErr = n.Dial("127.0.0.1") })
		if dialErr != nil {
			t.Fatalf("dial: %v", dialErr)
		}
		sendAfterDeadline(t, n, time.Now())
	})
}
