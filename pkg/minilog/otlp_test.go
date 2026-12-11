package minilog

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

type otlpDoc struct {
	ResourceLogs []struct {
		Resource struct {
			Attributes []struct {
				Key   string
				Value map[string]any
			}
		}
		ScopeLogs []struct {
			Scope      struct{ Name string }
			LogRecords []map[string]any
		}
	}
}

func decodeOTLP(t *testing.T, line string) (otlpDoc, map[string]any) {
	var d otlpDoc
	if err := json.Unmarshal([]byte(line), &d); err != nil {
		t.Fatalf("bad OTLP line %q: %v", line, err)
	}
	if len(d.ResourceLogs) != 1 || len(d.ResourceLogs[0].ScopeLogs) != 1 || len(d.ResourceLogs[0].ScopeLogs[0].LogRecords) != 1 {
		t.Fatalf("want one record: %q", line)
	}
	return d, d.ResourceLogs[0].ScopeLogs[0].LogRecords[0]
}

func otlpAttrs(rec map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, a := range rec["attributes"].([]any) {
		m := a.(map[string]any)
		out[m["key"].(string)] = m["value"].(map[string]any)
	}
	return out
}

func TestOTLPStructure(t *testing.T) {
	buf := new(lockedBuffer)
	addTestSink(t, "os", newOTLPSink(buf, otlpResource{host: "h", instance: "i"}), DEBUG)
	SetDedup(0)
	t.Cleanup(func() { SetDedup(DedupFlag) })

	start := time.Now()
	Debug("d")
	Info("multi\nline \"q\" é")
	Warn("w")
	Error("e")
	fatalNoExit(func() { Fatal("f") })

	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != 5 {
		t.Fatalf("lines: %d", len(lines))
	}
	for i, want := range []struct {
		num  float64
		text string
	}{{5, "DEBUG"}, {9, "INFO"}, {13, "WARN"}, {17, "ERROR"}, {21, "FATAL"}} {
		d, rec := decodeOTLP(t, lines[i])
		if rec["severityNumber"] != want.num || rec["severityText"] != want.text {
			t.Errorf("severity %v %v, want %v %s", rec["severityNumber"], rec["severityText"], want.num, want.text)
		}
		ns, err := strconv.ParseInt(rec["timeUnixNano"].(string), 10, 64)
		if err != nil || ns < start.UnixNano() || ns > time.Now().UnixNano() {
			t.Errorf("timeUnixNano %v", rec["timeUnixNano"])
		}
		for _, k := range []string{"traceId", "spanId", "observedTimeUnixNano"} {
			if _, ok := rec[k]; ok {
				t.Errorf("unexpected key %s", k)
			}
		}
		at := otlpAttrs(rec)
		if _, ok := at["code.line.number"]["intValue"].(string); !ok {
			t.Errorf("code.line.number must be a decimal string: %v", at["code.line.number"])
		}
		if at["code.file.path"]["stringValue"] == nil {
			t.Error("no code.file.path")
		}
		if d.ResourceLogs[0].ScopeLogs[0].Scope.Name == "" {
			t.Error("no scope name")
		}
	}
	_, rec := decodeOTLP(t, lines[1])
	if rec["body"].(map[string]any)["stringValue"] != "multi\nline \"q\" é" {
		t.Errorf("body: %v", rec["body"])
	}
	d, _ := decodeOTLP(t, lines[0])
	res := map[string]bool{}
	for _, a := range d.ResourceLogs[0].Resource.Attributes {
		res[a.Key] = true
	}
	for _, k := range []string{"service.name", "service.instance.id", "host.name"} {
		if !res[k] {
			t.Errorf("resource lacks %s", k)
		}
	}
	if res["service.version"] {
		t.Error("service.version must be absent when unset")
	}
}

// Both sinks on: the JSON and the OTLP line of one record agree.
func TestOTLPAndJSONAgree(t *testing.T) {
	jb, ob := jsonSink(t, "ag-j"), new(lockedBuffer)
	addTestSink(t, "ag-o", newOTLPSink(ob, otlpResource{}), DEBUG)
	SetDedup(0)
	t.Cleanup(func() { SetDedup(DedupFlag) })

	With("vm", "v1", "namespace", "n1").Warn("same %d", 1)

	j := decodeLines(t, jb.String())[0]
	_, rec := decodeOTLP(t, ob.String())
	at := otlpAttrs(rec)

	if j["level"] != rec["severityText"] || j["msg"] != rec["body"].(map[string]any)["stringValue"] {
		t.Errorf("level/msg differ: %v / %v", j, rec)
	}
	ts, _ := time.Parse(time.RFC3339Nano, j["time"].(string))
	if strconv.FormatInt(ts.UnixNano(), 10) != rec["timeUnixNano"] {
		t.Errorf("time differs: %v / %v", j["time"], rec["timeUnixNano"])
	}
	path := at["code.file.path"]["stringValue"].(string)
	if !filepath.IsAbs(path) {
		t.Errorf("code.file.path %q is not the full path", path)
	}
	src := path + ":" + at["code.line.number"]["intValue"].(string)
	if !strings.HasSuffix(src, "/"+j["src"].(string)) {
		t.Errorf("src %v != %s", j["src"], src)
	}
	if at["minimega.vm.name"]["stringValue"] != j["vm"] || at["minimega.namespace"]["stringValue"] != j["ns"] {
		t.Errorf("fields differ: %v / %v", at, j)
	}
}

// Each sink keeps its own level, and overrides apply to both.
func TestOTLPLevelPerSink(t *testing.T) {
	jb, ob := jsonSink(t, "lv-j"), new(lockedBuffer)
	addTestSink(t, "lv-o", newOTLPSink(ob, otlpResource{}), INFO)

	Debug("only json")
	if jb.String() == "" || ob.String() != "" {
		t.Errorf("json %q otlp %q", jb.String(), ob.String())
	}

	SetComponentLevel("minilog", DEBUG)
	t.Cleanup(func() { ClearComponentLevel("") })
	Debug("both now")
	if !strings.Contains(ob.String(), "both now") {
		t.Errorf("override did not reach otlp: %q", ob.String())
	}
}

func TestOTLPFileSinks(t *testing.T) {
	dir := t.TempDir()
	p := dir + "/sub/otlp.jsonl"
	if err := AddOTLP(p); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { DelOTLP() })
	if OTLPPath() != p {
		t.Errorf("path %q", OTLPPath())
	}
	SetServiceVersion("9.9")
	t.Cleanup(func() { serviceVersion.Store(nil) })
	Error("to file %d", 1)
	// same path again: reopen, append
	if err := AddOTLP(p); err != nil {
		t.Fatal(err)
	}
	Error("to file %d", 2)
	if err := DelOTLP(); err != nil || OTLPPath() != "" {
		t.Fatalf("DelOTLP: %v %q", err, OTLPPath())
	}
	b := readFile(t, p)
	if strings.Count(b, "\n") != 2 || !strings.Contains(b, `"service.version","value":{"stringValue":"9.9"}`) {
		t.Errorf("file: %q", b)
	}
	// a reopen keeps the same instance id
	re := regexp.MustCompile(`"service.instance.id","value":\{"stringValue":"([^"]+)"`)
	ids := re.FindAllStringSubmatch(b, -1)
	if len(ids) != 2 || ids[0][1] != ids[1][1] {
		t.Errorf("instance ids differ across reopen: %v", ids)
	}
}
