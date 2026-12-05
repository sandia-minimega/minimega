package minilog

import (
	"strings"
	"testing"
	"time"
)

func TestForwardedText(t *testing.T) {
	buf := new(lockedBuffer)
	addTestSink(t, "ft", newTextSink("", &plainPrinter{w: buf}, DEBUG, false), DEBUG)

	Forwarded(WARN, "n1", "2026/12/05 07:20:39 WARN kvm.go:12: hi\n")
	want := "WARN forwarded_test.go:"
	if got := buf.String(); !strings.HasPrefix(got, want) || !strings.HasSuffix(got, ": [node: n1] 2026/12/05 07:20:39 WARN kvm.go:12: hi\n\n") {
		t.Errorf("got %q", got)
	}

	// FATAL from another node logs as ERROR
	buf.reset()
	Forwarded(FATAL, "n2", "x")
	if !strings.HasPrefix(buf.String(), "ERROR ") {
		t.Errorf("FATAL: %q", buf.String())
	}
}

// DEBUG and unparsable levels are dropped, as the old receiver did.
func TestForwardedDrops(t *testing.T) {
	text, js := new(lockedBuffer), jsonSink(t, "fd")
	addTestSink(t, "fd2", newTextSink("", &plainPrinter{w: text}, DEBUG, false), DEBUG)
	for _, l := range []Level{DEBUG, -1, 0, 99} {
		Forwarded(l, "n1", "2026/12/05 07:20:39 DEBUG a.go:1: x")
	}
	if text.String() != "" || js.String() != "" {
		t.Errorf("dropped levels logged: %q %q", text.String(), js.String())
	}
}

func TestForwardedJSON(t *testing.T) {
	old := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = old })
	buf := jsonSink(t, "fj")

	Forwarded(INFO, "n1", "2026/12/05 07:20:39 INFO kvm.go:12: vm up vm=a\n")
	Forwarded(FATAL, "n2", "2026/12/05 07:20:40 FATAL main.go:9: gone\n")
	Forwarded(ERROR, "n3", "garbage line")
	Forwarded(WARN, "n4", "2026/12/05 07:20:41 WARN shim: out of x\n")

	m := decodeLines(t, buf.String())
	if m[0]["node"] != "n1" || m[0]["level"] != "INFO" || m[0]["src"] != "kvm.go:12" ||
		m[0]["msg"] != "vm up vm=a" || m[0]["time"] != "2026-12-05T07:20:39Z" {
		t.Errorf("forwarded: %v", m[0])
	}
	if _, ok := m[0]["origin_level"]; ok {
		t.Error("origin_level only for FATAL")
	}
	if m[1]["level"] != "ERROR" || m[1]["origin_level"] != "FATAL" || m[1]["node"] != "n2" {
		t.Errorf("fatal: %v", m[1])
	}
	// no parsable time: now, the given level, the whole line as msg
	if m[2]["msg"] != "garbage line" || m[2]["level"] != "ERROR" || m[2]["node"] != "n3" || m[2]["time"] == nil {
		t.Errorf("garbage: %v", m[2])
	}
	// LogAll style origin line: no src token, text stays in msg, src is absent
	if m[3]["msg"] != "shim: out of x" || m[3]["node"] != "n4" {
		t.Errorf("name form: %v", m[3])
	}
	for _, i := range []int{2, 3} {
		if _, ok := m[i]["src"]; ok {
			t.Errorf("line %d: src must be absent: %v", i, m[i])
		}
	}
}
