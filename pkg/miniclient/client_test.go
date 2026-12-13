// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package miniclient

import (
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// fakeServer listens where Dial looks for minimega, reads one Request, and
// hands the connection to reply.
func fakeServer(t *testing.T, reply func(enc *json.Encoder, conn net.Conn)) string {
	t.Helper()

	base := t.TempDir()

	l, err := net.Listen("unix", filepath.Join(base, "minimega"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })

	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		var req Request
		if err := json.NewDecoder(conn).Decode(&req); err != nil {
			return
		}

		reply(json.NewEncoder(conn), conn)
	}()

	return base
}

func runAgainst(t *testing.T, base string) error {
	t.Helper()

	mm, err := Dial(base)
	if err != nil {
		t.Fatal(err)
	}
	defer mm.Close()

	return mm.RunAndPrint("version", false)
}

func TestRunAndPrintSuccess(t *testing.T) {
	base := fakeServer(t, func(enc *json.Encoder, _ net.Conn) {
		enc.Encode(Response{Resp: minicli.Responses{{Host: "h", Response: "ok"}}})
	})

	if err := runAgainst(t, base); err != nil {
		t.Fatalf("got %v, want nil", err)
	}
}

func TestRunAndPrintResponseError(t *testing.T) {
	base := fakeServer(t, func(enc *json.Encoder, _ net.Conn) {
		enc.Encode(Response{Resp: minicli.Responses{{Host: "h", Error: "vm not found: x"}}})
	})

	if err := runAgainst(t, base); err == nil {
		t.Fatal("got nil, want an error for a response that carries one")
	}
}

func TestRunAndPrintLaterResponseError(t *testing.T) {
	base := fakeServer(t, func(enc *json.Encoder, _ net.Conn) {
		enc.Encode(Response{Resp: minicli.Responses{{Host: "h", Error: "first failed"}}, More: true})
		enc.Encode(Response{Resp: minicli.Responses{{Host: "h", Response: "second ok"}}})
	})

	if err := runAgainst(t, base); err == nil {
		t.Fatal("got nil, want the first response's error kept after a later success")
	}
}

func TestRunAndPrintFirstOfTwoErrors(t *testing.T) {
	base := fakeServer(t, func(enc *json.Encoder, _ net.Conn) {
		enc.Encode(Response{Resp: minicli.Responses{{Host: "h", Error: "first failed"}}, More: true})
		enc.Encode(Response{Resp: minicli.Responses{{Host: "h", Error: "second failed"}}})
	})

	if err := runAgainst(t, base); err == nil || !strings.Contains(err.Error(), "first failed") {
		t.Fatalf("got %v, want first failed", err)
	}
}

func TestRunAndPrintClosedWithoutReply(t *testing.T) {
	// a plain "quit" shuts minimega down without replying
	base := fakeServer(t, func(_ *json.Encoder, conn net.Conn) {
		conn.Close()
	})

	if err := runAgainst(t, base); !errors.Is(err, ErrDisconnected) {
		t.Fatalf("got %v, want ErrDisconnected", err)
	}
}

func TestRunAndPrintDisconnect(t *testing.T) {
	base := fakeServer(t, func(enc *json.Encoder, conn net.Conn) {
		enc.Encode(Response{Resp: minicli.Responses{{Host: "h", Response: "part"}}, More: true})
		conn.Close()
	})

	if err := runAgainst(t, base); !errors.Is(err, ErrDisconnected) {
		t.Fatalf("got %v, want ErrDisconnected when the server disconnects mid-reply", err)
	}
}
