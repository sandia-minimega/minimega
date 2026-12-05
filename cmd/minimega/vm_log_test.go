package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// setErrorf must log once, with the vm and ns fields.
func TestSetErrorfLogsVMFields(t *testing.T) {
	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "log.json")

	if err := log.AddJSON(jsonPath); err != nil {
		t.Fatal(err)
	}
	defer log.DelJSON()

	var out bytes.Buffer
	log.AddLogger("vmlogtest", &out, log.ERROR, false)
	defer log.DelLogger("vmlogtest")

	vm := &BaseVM{ID: 7, Name: "vm0", Namespace: "ns0", instancePath: dir}
	vm.Tags = map[string]string{}
	vm.setErrorf("launch failed: %v", "boom")
	log.Flush()

	data, err := os.ReadFile(jsonPath)
	if err != nil {
		t.Fatal(err)
	}

	var n int
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("bad json line %q: %v", line, err)
		}
		if m["level"] != "ERROR" || m["msg"] != "launch failed: boom" {
			continue
		}
		n++
		if m["vm"] != "vm0" || m["ns"] != "ns0" || m["id"] != float64(7) {
			t.Errorf("want vm=vm0 ns=ns0, got %v", m)
		}
	}
	if n != 1 {
		t.Fatalf("want 1 error line, got %d in %s", n, data)
	}

	// the text log keeps the fields after the message
	if got := out.String(); !strings.Contains(got, "launch failed: boom vm=vm0 ns=ns0 id=7") {
		t.Errorf("text line missing fields: %q", got)
	}
}
