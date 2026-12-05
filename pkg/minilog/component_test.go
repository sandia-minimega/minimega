package minilog

import (
	"strings"
	"testing"
)

func TestDeriveComponent(t *testing.T) {
	for _, c := range []struct{ fn, base, want string }{
		{"github.com/sandia-minimega/minimega/v2/internal/ron.(*Server).heartbeat", "server.go", "ron"},
		{"github.com/sandia-minimega/minimega/v2/internal/bridge.NewBridge", "bridge.go", "bridge"},
		{"github.com/sandia-minimega/minimega/v2/pkg/minilog.TestX", "x_test.go", "minilog"},
		{"main.(*KvmVM).Launch", "kvm.go", "kvm"},
		{"main.init.func1", "capture_namespace.go", "capture_namespace"},
		{"main.main", "main.go", "main"},
	} {
		if got := deriveComponent(c.fn, c.base); got != c.want {
			t.Errorf("%s: got %s want %s", c.fn, got, c.want)
		}
	}
}

func TestComponentOverrides(t *testing.T) {
	buf := new(lockedBuffer)
	addTestSink(t, "co", newTextSink("", &plainPrinter{w: buf}, ERROR, false), ERROR)
	SetDedup(0)
	t.Cleanup(func() { SetDedup(DedupFlag); ClearComponentLevel("") })

	Debug("none")
	if buf.String() != "" {
		t.Fatal("below sink level")
	}

	// the derived component of this file is the package: minilog
	SetComponentLevel("minilog", DEBUG)
	Debug("lowered")
	if !strings.Contains(buf.String(), "lowered") {
		t.Errorf("override must lower: %q", buf.String())
	}
	if !WillLog(DEBUG) {
		t.Error("WillLog must see an override")
	}

	// an override can raise too
	SetComponentLevel("minilog", FATAL)
	buf.reset()
	Error("raised")
	if buf.String() != "" {
		t.Errorf("override must raise: %q", buf.String())
	}

	// an explicit component beats the derived one
	With("component", "other").Error("explicit")
	if !strings.Contains(buf.String(), "explicit") {
		t.Errorf("explicit component must not use the minilog override: %q", buf.String())
	}
	SetComponentLevel("other", FATAL)
	buf.reset()
	With("component", "other").Error("hidden")
	if buf.String() != "" {
		t.Errorf("explicit override: %q", buf.String())
	}

	if got := ComponentLevels(); len(got) != 2 || got["other"] != FATAL {
		t.Errorf("ComponentLevels: %v", got)
	}
	if seen := SeenComponents(); !contains(seen, "minilog") {
		t.Errorf("SeenComponents: %v", seen)
	}

	ClearComponentLevel("other")
	if got := ComponentLevels(); len(got) != 1 {
		t.Errorf("clear one: %v", got)
	}
	ClearComponentLevel("")
	if len(ComponentLevels()) != 0 || overrides.Load() != nil {
		t.Error("clear all")
	}
	buf.reset()
	Debug("none again")
	if buf.String() != "" {
		t.Error("after clear")
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// The mesh sink keeps its INFO floor when an override asks for DEBUG.
func TestComponentMeshFloor(t *testing.T) {
	mesh, other := new(lockedBuffer), new(lockedBuffer)
	addTestSink(t, "meshage", newTextSink("", &plainPrinter{w: mesh}, INFO, false), INFO)
	addTestSink(t, "co2", newTextSink("", &plainPrinter{w: other}, ERROR, false), ERROR)
	t.Cleanup(func() { ClearComponentLevel("") })

	SetComponentLevel("minilog", DEBUG)
	Debug("dbg")
	Info("inf")
	if strings.Contains(mesh.String(), "dbg") || !strings.Contains(mesh.String(), "inf") {
		t.Errorf("mesh: %q", mesh.String())
	}
	if !strings.Contains(other.String(), "dbg") {
		t.Errorf("other: %q", other.String())
	}
}

func TestSetComponentLevels(t *testing.T) {
	t.Cleanup(func() { ClearComponentLevel("") })
	if err := SetComponentLevels("ron=debug, bridge=warn,,"); err != nil {
		t.Fatal(err)
	}
	if got := ComponentLevels(); got["ron"] != DEBUG || got["bridge"] != WARN || len(got) != 2 {
		t.Errorf("%v", got)
	}
	for _, bad := range []string{"ron", "ron=loud", "=debug"} {
		if err := SetComponentLevels(bad); err == nil {
			t.Errorf("%q must fail", bad)
		}
	}
}
