package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// runCLI runs one command line through minicli and returns the response text.
func runCLI(t *testing.T, cmd string) (string, error) {
	t.Helper()

	out, err := minicli.ProcessString(cmd, false)
	if err != nil {
		return "", err
	}

	var text string
	for resps := range out {
		for _, r := range resps {
			if r.Error != "" {
				return "", &cliError{r.Error}
			}
			text += r.Response
		}
	}
	return text, nil
}

type cliError struct{ s string }

func (e *cliError) Error() string { return e.s }

func resetLogState(t *testing.T) {
	old := logLevel
	logLevel = log.DEBUG
	t.Cleanup(func() {
		logLevel = old
		runCLI(t, "clear log json")
		runCLI(t, "clear log otlp")
		runCLI(t, "clear log dedup")
		log.ClearComponentLevel("")
	})
}

func TestCLILogLevelPatterns(t *testing.T) {
	resetLogState(t)

	// the old one-argument form still sets the base level
	if _, err := runCLI(t, "log level info"); err != nil {
		t.Fatal(err)
	}
	if got, _ := runCLI(t, "log level"); got != "info" {
		t.Errorf("log level = %q", got)
	}
	if len(log.ComponentLevels()) != 0 {
		t.Errorf("one-arg form set a component: %v", log.ComponentLevels())
	}
	t.Cleanup(func() { log.SetLevelAll(log.DEBUG); logLevel = log.DEBUG })

	// the two-argument form sets a component and leaves the base alone
	if _, err := runCLI(t, "log level debug ron"); err != nil {
		t.Fatal(err)
	}
	if got := log.ComponentLevels(); got["ron"] != log.DEBUG || len(got) != 1 {
		t.Errorf("components: %v", got)
	}
	if got, _ := runCLI(t, "log level"); got != "info" {
		t.Errorf("base level changed: %q", got)
	}

	if _, err := runCLI(t, "log level loud ron"); err == nil {
		t.Error("bad level must fail")
	}

	got, _ := runCLI(t, "log component")
	if !strings.Contains(got, "levels: ron=debug") || !strings.Contains(got, "seen:") {
		t.Errorf("log component: %q", got)
	}

	if _, err := runCLI(t, "clear log component ron"); err != nil || len(log.ComponentLevels()) != 0 {
		t.Errorf("clear log component ron: %v %v", err, log.ComponentLevels())
	}
	runCLI(t, "log level warn a")
	runCLI(t, "log level warn b")
	runCLI(t, "clear log component")
	if len(log.ComponentLevels()) != 0 {
		t.Error("clear log component must remove all")
	}

	// "clear log level" also clears component levels
	runCLI(t, "log level warn a")
	runCLI(t, "clear log level")
	if len(log.ComponentLevels()) != 0 {
		t.Error("clear log level must clear components")
	}
	// clear of an unrelated part leaves them alone
	runCLI(t, "log level warn a")
	runCLI(t, "clear log filter")
	if len(log.ComponentLevels()) != 1 {
		t.Error("clear log filter must not clear components")
	}
}

func TestCLILogJSONAndOTLP(t *testing.T) {
	resetLogState(t)
	dir := t.TempDir()

	for _, c := range []struct {
		cmd, file string
	}{{"json", "j/out.jsonl"}, {"otlp", "o/out.jsonl"}} {
		p := filepath.Join(dir, c.file)

		if got, _ := runCLI(t, "log "+c.cmd); got != "" {
			t.Errorf("log %s before set = %q", c.cmd, got)
		}
		if _, err := runCLI(t, "log "+c.cmd+" "+p); err != nil {
			t.Fatal(err)
		}
		if got, _ := runCLI(t, "log "+c.cmd); got != p {
			t.Errorf("log %s = %q, want %q", c.cmd, got, p)
		}
		if lvl, err := log.GetLevel(c.cmd); err != nil || lvl != logLevel {
			t.Errorf("sink level %v %v, want %v", lvl, err, logLevel)
		}

		log.Error("cli sink test %s 1", c.cmd)
		// the same path again reopens and appends
		if _, err := runCLI(t, "log "+c.cmd+" "+p); err != nil {
			t.Fatal(err)
		}
		log.Error("cli sink test %s 2", c.cmd)

		if _, err := runCLI(t, "clear log "+c.cmd); err != nil {
			t.Fatal(err)
		}
		if got, _ := runCLI(t, "log "+c.cmd); got != "" {
			t.Errorf("after clear: %q", got)
		}
		log.Error("not written %s", c.cmd)

		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if n := bytes.Count(b, []byte("\n")); n != 2 || strings.Contains(string(b), "not written") {
			t.Errorf("%s file has %d lines: %s", c.cmd, n, b)
		}
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			var m map[string]any
			if err := json.Unmarshal([]byte(l), &m); err != nil {
				t.Errorf("not JSON: %q", l)
			}
		}
	}

	// a path that cannot open is an error and keeps the old state
	if _, err := runCLI(t, "log json /dev/null/x/y"); err == nil {
		t.Error("expected error")
	}
}

func TestCLILogDedup(t *testing.T) {
	resetLogState(t)
	// the flag is off by default: set it so the checks below can tell it apart
	old := log.DedupFlag
	log.DedupFlag = 5 * time.Second
	t.Cleanup(func() { log.DedupFlag = old })
	log.SetDedup(log.DedupFlag)
	flag := log.DedupFlag

	if got, _ := runCLI(t, "log dedup"); got != flag.String() {
		t.Errorf("default = %q, want %v", got, flag)
	}
	runCLI(t, "log dedup 30s")
	if got, _ := runCLI(t, "log dedup"); got != "30s" {
		t.Errorf("got %q", got)
	}
	runCLI(t, "log dedup off")
	if got, _ := runCLI(t, "log dedup"); got != "off" {
		t.Errorf("got %q", got)
	}
	runCLI(t, "log dedup 30s")
	runCLI(t, "log dedup 0")
	if got, _ := runCLI(t, "log dedup"); got != "off" {
		t.Errorf("0 must turn it off: %q", got)
	}
	for _, bad := range []string{"soon", "-5s"} {
		if _, err := runCLI(t, "log dedup "+bad); err == nil {
			t.Errorf("log dedup %s must fail", bad)
		}
	}
	runCLI(t, "log dedup 30s")
	runCLI(t, "clear log dedup")
	if got, _ := runCLI(t, "log dedup"); got != flag.String() {
		t.Errorf("after clear = %q, want %v", got, flag)
	}
}

func TestClearStructuredLogging(t *testing.T) {
	resetLogState(t)
	dir := t.TempDir()
	runCLI(t, "log json "+filepath.Join(dir, "a.json"))
	runCLI(t, "log otlp "+filepath.Join(dir, "a.otlp"))
	runCLI(t, "log dedup 40s")
	runCLI(t, "log level warn x")

	// a clear of something else touches none of it
	if err := clearStructuredLogging(map[string]bool{"file": true}); err != nil {
		t.Fatal(err)
	}
	if log.JSONPath() == "" || log.OTLPPath() == "" || log.Dedup() != 40*time.Second || len(log.ComponentLevels()) != 1 {
		t.Error("clear file touched structured logging")
	}

	// "clear log" with no args clears all of it
	if err := clearStructuredLogging(map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	if log.JSONPath() != "" || log.OTLPPath() != "" || log.Dedup() != log.DedupFlag || len(log.ComponentLevels()) != 0 {
		t.Error("clear all left state behind")
	}
	if _, err := runCLI(t, "clear log"); err != nil {
		t.Error(err)
	}
}

// lineSink collects the text lines of a log sink.
type lineSink struct {
	mu    sync.Mutex
	lines []string
}

func (s *lineSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, string(p))
	return len(p), nil
}

// The mesh sender (meshageLogWriter.log in log.go) takes the level from the
// third word of the text line. Every line minilog writes must keep that,
// including lines with fields, quotes and a message that spans lines.
func TestMeshLogLevelStillParses(t *testing.T) {
	sink := &lineSink{}
	log.AddLogger("meshparse", sink, log.DEBUG, false)
	log.SetDedup(0)
	t.Cleanup(func() { log.DelLogger("meshparse"); log.SetDedup(log.DedupFlag) })

	l := log.With("vm", "vm 1", "ns", `a"b`)
	want := []log.Level{}
	add := func(lvl log.Level, f func()) {
		f()
		want = append(want, lvl)
	}
	add(log.DEBUG, func() { log.Debug("plain") })
	add(log.INFO, func() { log.Info("plain") })
	add(log.WARN, func() { log.Warn("plain") })
	add(log.ERROR, func() { log.Error("plain") })
	add(log.DEBUG, func() { l.Debug("fields") })
	add(log.INFO, func() { l.Info("fields") })
	add(log.WARN, func() { l.Warn("fields") })
	add(log.ERROR, func() { l.Error("fields") })
	add(log.INFO, func() { log.Infoln("two\nlines") })
	add(log.WARN, func() { l.Warnln("quote \" and = sign") })
	add(log.ERROR, func() { log.Error("") })
	add(log.INFO, func() { log.With("component", "x", "k", "").Info("%s", "  spaced  ") })

	if len(sink.lines) != len(want) {
		t.Fatalf("got %d lines, want %d", len(sink.lines), len(want))
	}
	for i, line := range sink.lines {
		// the same two statements as meshageLogWriter.log; golog already added the time
		fields := strings.Fields(line)
		if len(fields) < 3 {
			t.Fatalf("line %d has %d fields: %q", i, len(fields), line)
		}
		got, err := log.ParseLevel(strings.ToLower(fields[2]))
		if err != nil || got != want[i] {
			t.Errorf("line %q: level %v %v, want %v", line, got, err, want[i])
		}
	}
}

// A line that went over the mesh comes out of the JSON file with the origin
// node, and the receiver still logs it at the same level.
func TestForwardedEndToEnd(t *testing.T) {
	resetLogState(t)
	p := filepath.Join(t.TempDir(), "mesh.json")
	if _, err := runCLI(t, "log json "+p); err != nil {
		t.Fatal(err)
	}
	log.SetDedup(0)

	sender := &lineSink{}
	log.AddLogger("meshsender", sender, log.DEBUG, false)
	log.Warn("disk %d%% full", 91)
	log.DelLogger("meshsender")

	// the writer on the origin node gets the line with golog's time
	log.Forwarded(log.WARN, "node7", sender.lines[0])

	b, _ := os.ReadFile(p)
	var forwarded map[string]any
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var m map[string]any
		json.Unmarshal([]byte(l), &m)
		if m["node"] == "node7" {
			forwarded = m
		}
	}
	if forwarded == nil {
		t.Fatalf("no forwarded record in %s", b)
	}
	if forwarded["level"] != "WARN" || forwarded["msg"] != "disk 91% full" {
		t.Errorf("record: %v", forwarded)
	}
	if src, _ := forwarded["src"].(string); !strings.HasPrefix(src, "log_slog_cli_test.go:") {
		t.Errorf("src = %v", forwarded["src"])
	}
}
