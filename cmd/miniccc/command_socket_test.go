// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"encoding/gob"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// localClient sends data to the command socket, closes it, and waits for the
// end of the handler and of its pipes.
func localClient(t *testing.T, data []byte) {
	t.Helper()

	local, conn := net.Pipe()
	polltest.Within(t, "the end of the handler", func() {
		go func() {
			local.Write(data)
			local.Close()
		}()
		commandSocketHandle(conn)
		local.Close()
	})
	polltest.Until(t, "the pipes are closed", func() bool {
		plumberLock.Lock()
		defer plumberLock.Unlock()
		return len(readerCount)+len(writerCount) == 0
	})
}

// gobs returns the values as a local client sends them.
func gobs(values ...any) []byte {
	var b bytes.Buffer
	enc := gob.NewEncoder(&b)
	for _, v := range values {
		enc.Encode(v)
	}
	return b.Bytes()
}

// A local client that leaves early or sends another type has an error in the
// log, sets no tag, and leaves no open pipe.
func TestCommandSocketErrors(t *testing.T) {
	var logs safeBuffer
	log.AddLogger("test-socket", &logs, log.ERROR, false)
	defer log.DelLogger("test-socket")
	setVar(t, &client.Tags, map[string]string{})

	for _, tc := range []struct {
		name      string
		data      []byte
		connected bool
		want      string
	}{
		{"no mode", nil, true, "EOF"},
		{"unknown mode", gobs(7), true, "unknown mode: 7"},
		{"no key", gobs(MODE_TAG), true, "EOF"},
		{"no value", gobs(MODE_TAG, "k"), true, "EOF"},
		{"no pipe", gobs(MODE_PIPE), true, "EOF"},
		{"not connected", gobs(MODE_PIPE, "p"), false, errNotConnected.Error()},
		{"line is a number", gobs(MODE_PIPE, "p", 1), true, "gob: decoding into local type *string, received remote type int"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setEncoder(nil)
			if tc.connected {
				setEncoder(gob.NewEncoder(io.Discard))
			}
			t.Cleanup(func() { setEncoder(nil) })

			before := logs.String()
			localClient(t, tc.data)
			if got := strings.TrimPrefix(logs.String(), before); !strings.Contains(got, tc.want) {
				t.Errorf("log = %q, want %q", got, tc.want)
			}
		})
	}
	if len(client.Tags) != 0 {
		t.Errorf("tags = %v, want none", client.Tags)
	}
}

func FuzzCommandSocket(f *testing.F) {
	f.Add(gobs(MODE_TAG, "k", "v"))
	f.Add(gobs(MODE_PIPE, "p", "line\n"))
	f.Add([]byte("\x07garbage"))
	setEncoder(gob.NewEncoder(io.Discard))
	f.Cleanup(func() { setEncoder(nil) })

	f.Fuzz(func(t *testing.T, data []byte) {
		setVar(t, &client.Tags, map[string]string{})
		localClient(t, data)
		if n := len(client.Tags); n > 1 {
			t.Errorf("one client set %d tags", n)
		}
	})
}
