package minilog

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

func here() int {
	_, _, l, _ := runtime.Caller(1)
	return l
}

// TestSrcIsCaller fails when someone adds a wrapper layer between a public
// func and emit: src must be the line of the call.
func TestSrcIsCaller(t *testing.T) {
	buf := new(lockedBuffer)
	addTestSink(t, "srctest", newTextSink("", &plainPrinter{w: buf}, DEBUG, false), DEBUG)
	SetDedup(0)
	t.Cleanup(func() { SetDedup(DedupFlag) })
	l := With("vm", "v")

	cases := []struct {
		name string
		fn   func() int
	}{
		{"Debug", func() int { n := here(); Debug("m"); return n }},
		{"Info", func() int { n := here(); Info("m"); return n }},
		{"Warn", func() int { n := here(); Warn("m"); return n }},
		{"Error", func() int { n := here(); Error("m"); return n }},
		{"Fatal", func() int { n := here(); fatalNoExit(func() { Fatal("m") }); return n }},
		{"Debugln", func() int { n := here(); Debugln("m"); return n }},
		{"Infoln", func() int { n := here(); Infoln("m"); return n }},
		{"Warnln", func() int { n := here(); Warnln("m"); return n }},
		{"Errorln", func() int { n := here(); Errorln("m"); return n }},
		{"Fatalln", func() int { n := here(); fatalNoExit(func() { Fatalln("m") }); return n }},
		{"L.Debug", func() int { n := here(); l.Debug("m"); return n }},
		{"L.Info", func() int { n := here(); l.Info("m"); return n }},
		{"L.Warn", func() int { n := here(); l.Warn("m"); return n }},
		{"L.Error", func() int { n := here(); l.Error("m"); return n }},
		{"L.Fatal", func() int { n := here(); fatalNoExit(func() { l.Fatal("m") }); return n }},
		{"L.Debugln", func() int { n := here(); l.Debugln("m"); return n }},
		{"L.Infoln", func() int { n := here(); l.Infoln("m"); return n }},
		{"L.Warnln", func() int { n := here(); l.Warnln("m"); return n }},
		{"L.Errorln", func() int { n := here(); l.Errorln("m"); return n }},
		{"L.Fatalln", func() int { n := here(); fatalNoExit(func() { l.Fatalln("m") }); return n }},
		{"Forwarded", func() int { n := here(); Forwarded(INFO, "n1", "x"); return n }},
	}
	for _, c := range cases {
		buf.reset()
		want := fmt.Sprintf("src_test.go:%d: ", c.fn())
		if !strings.Contains(buf.String(), want) {
			t.Errorf("%s: want %q in %q", c.name, want, buf.String())
		}
	}
}
