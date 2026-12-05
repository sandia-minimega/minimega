package minilog

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"
)

func jsonSink(t *testing.T, name string) *lockedBuffer {
	buf := new(lockedBuffer)
	addTestSink(t, name, newJSONSink(buf), DEBUG)
	return buf
}

func decodeLines(t *testing.T, s string) []map[string]any {
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSuffix(s, "\n"), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("bad JSON line %q: %v", l, err)
		}
		out = append(out, m)
	}
	return out
}

var srcRE = regexp.MustCompile(`^[\w/.-]+\.go:\d+$`)

func TestJSONContract(t *testing.T) {
	buf := jsonSink(t, "jc")
	SetDedup(0)
	t.Cleanup(func() { SetDedup(DedupFlag) })

	Debug("d")
	Info("i")
	Warn("w")
	Error("e")
	fatalNoExit(func() { Fatal("f") })

	lines := decodeLines(t, buf.String())
	if len(lines) != 5 {
		t.Fatalf("got %d lines", len(lines))
	}
	for i, want := range []string{"DEBUG", "INFO", "WARN", "ERROR", "FATAL"} {
		m := lines[i]
		if m["level"] != want {
			t.Errorf("level = %v, want %s", m["level"], want)
		}
		if _, err := time.Parse(time.RFC3339Nano, m["time"].(string)); err != nil {
			t.Errorf("time: %v", err)
		}
		src, ok := m["src"].(string)
		if !ok || !srcRE.MatchString(src) {
			t.Errorf("src = %#v", m["src"])
		}
		if !strings.HasPrefix(src, "minilog/json_test.go:") {
			t.Errorf("src = %q, want last two path elements", src)
		}
		for _, k := range []string{"source", "component", "node", "host", "namespace"} {
			if _, ok := m[k]; ok {
				t.Errorf("unexpected key %q in %v", k, m)
			}
		}
		if m["msg"] == nil {
			t.Error("no msg")
		}
	}
	if strings.Contains(buf.String(), "ERROR+4") {
		t.Error("ERROR+4 in output")
	}
}

func TestJSONFieldsAndComponent(t *testing.T) {
	buf := jsonSink(t, "jf")
	SetDedup(0)
	t.Cleanup(func() { SetDedup(DedupFlag) })

	With("vm", "vm0", "namespace", "n1", "uuid", 7).Info("hi\n\"quoted\" é")
	With("component", "ron").Info("c")
	// reserved keys are renamed
	With("level", "x", "time", "y", "msg", "z", "src", "q", "node", "nn").Info("r")
	// bad arg lists never panic
	With("odd").Info("bad1")
	With(42).Info("bad2")

	m := decodeLines(t, buf.String())
	if m[0]["vm"] != "vm0" || m[0]["ns"] != "n1" || m[0]["uuid"] != float64(7) {
		t.Errorf("fields: %v", m[0])
	}
	if m[0]["msg"] != "hi\n\"quoted\" é" {
		t.Errorf("msg: %q", m[0]["msg"])
	}
	if m[1]["component"] != "ron" {
		t.Errorf("component: %v", m[1])
	}
	for _, k := range []string{"attr.level", "attr.time", "attr.msg", "attr.src", "attr.node"} {
		if _, ok := m[2][k]; !ok {
			t.Errorf("missing %s in %v", k, m[2])
		}
	}
	if m[2]["level"] != "INFO" || m[2]["msg"] != "r" {
		t.Errorf("reserved key leaked: %v", m[2])
	}
	if m[3]["!BADKEY"] != "odd" || m[4]["!BADKEY"] != float64(42) {
		t.Errorf("badkey: %v %v", m[3], m[4])
	}
	if got := bytes.Count([]byte(buf.String()), []byte("\n")); got != 5 {
		t.Errorf("want 5 lines, got %d", got)
	}
}

func TestJSONLogAllHasNoSrc(t *testing.T) {
	buf := jsonSink(t, "jla")
	LogAll(strings.NewReader("hello\n"), INFO, "shim")
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(buf.String(), "\n") {
		if time.Now().After(deadline) {
			t.Fatal("timeout")
		}
		time.Sleep(5 * time.Millisecond)
	}
	m := decodeLines(t, buf.String())[0]
	if _, ok := m["src"]; ok {
		t.Errorf("LogAll record has src: %v", m)
	}
	if m["component"] != "shim" || m["msg"] != "hello" {
		t.Errorf("record: %v", m)
	}
}

func TestFlatJSONHasNoOTelKeys(t *testing.T) {
	buf := jsonSink(t, "jn")
	With("vm", "a").Info("x")
	for k := range decodeLines(t, buf.String())[0] {
		if strings.Contains(k, "minimega.") || k == "severityNumber" || k == "body" || k == "resource" {
			t.Errorf("OTel key %q in flat JSON", k)
		}
	}
}

func TestTextFieldSuffix(t *testing.T) {
	buf := new(lockedBuffer)
	addTestSink(t, "tf", newTextSink("", &plainPrinter{w: buf}, DEBUG, false), DEBUG)
	SetDedup(0)
	t.Cleanup(func() { SetDedup(DedupFlag) })

	With("vm", "v 1", "ns", "default", "component", "ron", "k", `a="b"`, "e", "").Info("msg")
	want := ` msg vm="v 1" ns=default k="a=\"b\"" e=""` + "\n"
	if !strings.HasSuffix(buf.String(), want) {
		t.Errorf("got %q", buf.String())
	}
	// fields keep the level at fields[2] for the mesh sender
	if f := strings.Fields(buf.String()); f[0] != "INFO" {
		t.Errorf("fields: %v", f)
	}
}

// FATAL reaches every sink before exit, and the exit hook runs once.
func TestFatalReachesEverySink(t *testing.T) {
	p := t.TempDir() + "/f.json"
	if err := AddJSON(p); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { DelJSON() })
	ring := NewRing(4)
	AddLogRing("fatal-ring", ring, ERROR)
	t.Cleanup(func() { DelLogger("fatal-ring") })

	var codes []int
	old := exit
	exit = func(c int) { codes = append(codes, c) }
	t.Cleanup(func() { exit = old })

	Fatal("last words %d", 7)

	if len(codes) != 1 || codes[0] != 1 {
		t.Errorf("exit calls: %v", codes)
	}
	if d := ring.Dump(); len(d) != 1 || !strings.Contains(d[0], "FATAL ") || !strings.Contains(d[0], "last words 7") {
		t.Errorf("ring: %q", d)
	}
	m := decodeLines(t, readFile(t, p))
	if len(m) != 1 || m[0]["level"] != "FATAL" || m[0]["msg"] != "last words 7" {
		t.Errorf("json: %v", m)
	}
}

func TestFilterAppliesToJSONSink(t *testing.T) {
	buf := jsonSink(t, "jfl")
	if err := AddFilter("jfl", "dropme"); err != nil {
		t.Fatal(err)
	}
	Error("dropme please")
	Error("keep me")
	m := decodeLines(t, buf.String())
	if len(m) != 1 || m[0]["msg"] != "keep me" {
		t.Errorf("%v", m)
	}
}
