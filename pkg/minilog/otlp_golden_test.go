package minilog

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// otlpGoldenLines logs a fixed set of records with a fake clock, a fixed
// host and a fixed instance id. The golden file holds the OTLP/JSON lines.
// Edit this file with care: the line numbers are part of the golden.
func otlpGoldenLines(t *testing.T) string {
	c := useFakeClock(t)
	oldLocal := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = oldLocal; serviceVersion.Store(nil) })
	SetServiceVersion("3.4.0")

	buf := new(lockedBuffer)
	addTestSink(t, "og", newOTLPSink(buf, otlpResource{host: "node1", instance: "0b1f0000-0000-4000-8000-000000000001", exe: "minimega"}), DEBUG)
	SetDedup(5 * time.Second)

	Debug("debug %d", 1)
	Info("info")
	Warn("warn")
	Error("error")
	fatalNoExit(func() { Fatal("fatal") })
	With("vm", "vm0", "namespace", "default", "tries", 3, "ok", true, "ratio", 0.5, "uuid", "u1").Info("with fields")
	With("component", "ron").Warn("explicit component")
	Forwarded(INFO, "node2", "2026/12/05 07:20:39 INFO kvm.go:12: forwarded line\n")
	Forwarded(FATAL, "node3", "2026/12/05 07:20:38 FATAL main.go:9: gone\n")
	log(INFO, "shim", "%s", "output line")
	for i := 0; i < 4; i++ {
		Error("repeat")
	}
	c.advance(6 * time.Second)

	// the file path is absolute: make the golden the same on every machine
	_, self, _, _ := runtime.Caller(0)
	return strings.ReplaceAll(buf.String(), filepath.ToSlash(filepath.Dir(self)), "/src/pkg/minilog")
}

func TestOTLPGolden(t *testing.T) {
	got := otlpGoldenLines(t)
	const path = "testdata/golden_otlp.jsonl"
	if os.Getenv("UPDATE_GOLDEN") != "" {
		os.WriteFile(path, []byte(got), 0644)
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != got {
		t.Fatalf("golden mismatch\nwant:\n%s\ngot:\n%s", want, got)
	}
}
