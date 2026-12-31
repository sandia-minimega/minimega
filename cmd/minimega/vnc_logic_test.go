// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/vnc"
)

// meshTVNC returns a namespace with the KVM VM a, whose VNC server is a fake,
// and the container c. The files folder is empty.
func meshTVNC(t *testing.T, name string) (*Namespace, *fakeRFBServer) {
	t.Helper()

	cliTFiles(t)
	ns := cliTNamespace(t, name)
	ns.Recorder, ns.Player = vnc.NewRecorder(), vnc.NewPlayer(*f_iomBase)
	t.Cleanup(ns.Recorder.Clear)
	t.Cleanup(ns.Player.Clear)

	srv := newFakeRFBServer(t)
	host, port := splitAddr(t, srv.addr)
	ns.VMs = VMs{m: map[int]VM{
		1: &KvmVM{BaseVM: &BaseVM{ID: 1, Name: "a", Type: KVM, Host: host}, VNCPort: port},
		2: nsTVM(2, name, "c"),
	}}

	return ns, srv
}

func TestVNCRecordCommands(t *testing.T) {
	other, _ := meshTVNC(t, "vnc-other")
	ns, _ := meshTVNC(t, "vnc-record")
	fb := filepath.Join(t.TempDir(), "a.fb")

	check := func(when string, want ...[]string) {
		t.Helper()

		var got [][]string
		for _, row := range runCmdOK(t, ns, "vnc")[0].Tabular {
			if d, err := time.ParseDuration(row[2]); err != nil || d < 0 {
				t.Errorf("%s: the time of the recording is %q", when, row[2])
			}
			got = append(got, []string{row[0], row[1], row[3]})
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("%s: recordings (-want +got):\n%s", when, diff)
		}
	}
	fails := func(cmd, want string) {
		t.Helper()

		if got := runCmdErr(t, ns, cmd); got != want {
			t.Errorf("%q: error %q, want %q", cmd, got, want)
		}
	}

	if diff := cmp.Diff([]string{"name", "type", "time", "filename"}, runCmdOK(t, ns, "vnc")[0].Header); diff != "" {
		t.Errorf("header (-want +got):\n%s", diff)
	}

	// a relative path is below the files folder
	runCmdOK(t, ns, "vnc record kb a a.kb")
	runCmdOK(t, ns, "vnc record fb a "+fb)
	kbRow, fbRow := []string{"a", "record kb", filepath.Join(*f_iomBase, "a.kb")}, []string{"a", "record fb", fb}
	check("after the two starts", kbRow, fbRow)

	// the table of a namespace has only its own recordings, also for equal VM names
	checkOther := func(when string, want ...string) {
		t.Helper()

		var got []string
		for _, row := range runCmdOK(t, other, "vnc")[0].Tabular {
			got = append(got, row[3])
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("%s: files in the other namespace (-want +got):\n%s", when, diff)
		}
	}
	checkOther("before its start")
	runCmdOK(t, other, "vnc record kb a other.kb")
	otherFile := filepath.Join(*f_iomBase, "other.kb")
	checkOther("after its start", otherFile)
	check("after a start in the other namespace", kbRow, fbRow)

	fails("vnc record kb a b.kb", "kb recording for a already running")
	fails("vnc record fb a b.fb", "fb recording for a already running")
	fails("vnc record kb zz a.kb", "vm not found: zz")
	runCmdOK(t, ns, "vnc stop fb a")
	fails("vnc record fb a a.kb", "kb recording of a is still writing to "+kbRow[2])
	runCmdOK(t, ns, "vnc record fb a "+fb)

	runCmdOK(t, ns, "vnc stop kb a")
	check("after the stop of kb", fbRow)
	runCmdOK(t, ns, "vnc stop fb a")
	check("after the stop of fb")
	fails("vnc stop kb a", "kb recording a not found")
	fails("vnc stop fb a", "fb recording a not found")

	runCmdOK(t, ns, "vnc record kb a a.kb")
	check("after a new start", kbRow)
	runCmdOK(t, ns, "clear vnc")
	check("after the clear")
	checkOther("after the clear", otherFile)
}

func TestVNCPlayCommands(t *testing.T) {
	ns, srv := meshTVNC(t, "vnc-play")
	const first, second = "3600000000000:KeyEvent,true,a", "3600000000000:KeyEvent,true,b"
	path := cliTWrite(t, *f_iomBase, "f.kb", first+"\n"+second+"\n")

	step := func(want string) {
		t.Helper()

		polltest.Until(t, "the playback is at "+want, func() bool {
			r := runCmdOK(t, ns, "vnc getstep a")[0]
			return cmp.Equal([][]string{{"name", "step"}, {"a", want}}, append([][]string{r.Header}, r.Tabular...))
		})
	}
	typed := func(want string) {
		t.Helper()

		polltest.Until(t, "the server has the keys "+want, func() bool {
			got, _ := srv.typed()
			return got == want
		})
	}
	paused := func() bool {
		t.Helper()

		rows := runCmdOK(t, ns, "vnc")[0].Tabular
		if len(rows) != 1 || rows[0][0] != "a" || rows[0][1] != "playback kb" || rows[0][3] != path {
			t.Fatalf("vnc = %q, want one playback of %v", rows, path)
		}
		return rows[0][2] == "PAUSED"
	}

	// a relative path is below the files folder
	runCmdOK(t, ns, "vnc play a f.kb")
	step(first)
	if got := runCmdErr(t, ns, "vnc play a "+path); got != "kb playback a already playing" {
		t.Errorf("a second play: error %q", got)
	}

	runCmdOK(t, ns, "vnc pause a")
	if !paused() {
		t.Error("the playback runs after vnc pause")
	}
	runCmdOK(t, ns, "vnc continue a")
	if paused() {
		t.Error("the playback is paused after vnc continue")
	}

	runCmdOK(t, ns, "vnc step a")
	step(second)
	typed("a")
	runCmdOK(t, ns, "vnc inject a KeyEvent,true,c")
	typed("ac")

	runCmdOK(t, ns, "vnc stop a")
	for _, cmd := range []string{"stop", "pause", "continue", "step", "getstep"} {
		if got := runCmdErr(t, ns, "vnc "+cmd+" a"); got != "kb playback not found for a" {
			t.Errorf("vnc %s after the stop: error %q, want kb playback not found for a", cmd, got)
		}
	}
	if got := runCmdErr(t, ns, "vnc play c f.kb"); got != "VM state error: c" {
		t.Errorf("vnc play on a container: error %q, want VM state error: c", got)
	}

	runCmdOK(t, ns, "vnc play a "+path)
	step(first)
	runCmdOK(t, ns, "clear vnc")
	if rows := runCmdOK(t, ns, "vnc")[0].Tabular; len(rows) != 0 {
		t.Errorf("vnc after the clear = %q, want no rows", rows)
	}
}
