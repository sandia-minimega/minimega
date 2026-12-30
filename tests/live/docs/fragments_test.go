// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build live

package docs

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	"github.com/sandia-minimega/minimega/v2/tests/live/harness"
)

// fragment is one example of a user guide article that launches no VMs. It
// needs an experiment that runs, which is the one of topology.mm.
//
// The test runs the commands one at a time, as a reader types them. With
// "read", "cc responses 1" runs before the first client answers.
type fragment struct {
	// path below doc/content/articles
	path string
	// what the reader has before the example
	before func(t *testing.T)
	// checks of the output of a command that only shows state. The test runs
	// the command again until its output passes.
	show map[string]outputCheck
	// checks of the effect of a command
	then map[string]func(t *testing.T)
}

// outputCheck returns an error for the wrong output of a command.
type outputCheck func(minicli.Responses) error

// text wants s in the output n times.
func text(n int, s string) outputCheck {
	return func(resps minicli.Responses) error {
		if got := strings.Count(harness.Output(resps), s); got != n {
			return fmt.Errorf("the output has %q %d times, want %d", s, got, n)
		}
		return nil
	}
}

// rows wants n rows that have the values of want.
func rows(n int, want harness.Row) outputCheck {
	return func(resps minicli.Responses) error {
		var got int
	next:
		for _, row := range harness.ToRows(resps) {
			for column, value := range want {
				if row[column] != value {
					continue next
				}
			}
			got++
		}
		if got != n {
			return fmt.Errorf("%d rows have %v, want %d", got, want, n)
		}
		return nil
	}
}

// until returns a check that runs cmd again until its output passes.
func until(cmd string, check outputCheck) func(*testing.T) {
	return func(t *testing.T) {
		t.Helper()
		harness.Eventually(t, time.Minute, 250*time.Millisecond, func() error {
			resps, err := harness.Run(cmd)
			if err != nil {
				return err
			}
			if err := check(resps); err != nil {
				return fmt.Errorf("%v: %w\n%v", cmd, err, harness.Output(resps))
			}
			return nil
		})
	}
}

// docsDir returns the directory with the documentation source.
func docsDir(t *testing.T) string {
	t.Helper()

	docs := os.Getenv("LIVE_DOCS_DIR")
	if docs == "" {
		t.Skip("LIVE_DOCS_DIR not set")
	}
	return docs
}

// checkFragments fails when table does not have exactly the examples of the
// folder dir below doc/content/articles.
func checkFragments(t *testing.T, dir string, table []fragment) {
	t.Helper()

	files, err := filepath.Glob(filepath.Join(docsDir(t), "articles", dir, "*.mm"))
	if err != nil {
		t.Fatal(err)
	}
	var want, got []string
	for _, file := range files {
		want = append(want, dir+"/"+filepath.Base(file))
	}
	for _, f := range table {
		got = append(got, f.path)
	}
	slices.Sort(want)
	slices.Sort(got)
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("examples in articles/%v without a test, or tests without an example (-articles +tests):\n%s", dir, diff)
	}
}

// runFragment runs the commands of f in the namespace of topology.mm, and
// reports whether they passed.
func runFragment(t *testing.T, f fragment) bool {
	return t.Run(strings.TrimSuffix(filepath.Base(f.path), ".mm"), func(t *testing.T) {
		data, err := os.ReadFile(filepath.Join(docsDir(t), "articles", f.path))
		if err != nil {
			t.Fatal(err)
		}

		if f.before != nil {
			f.before(t)
		}
		resetCC(t)

		ran := map[string]bool{}
		for _, cmd := range strings.Split(string(data), "\n") {
			cmd = strings.TrimSpace(cmd)
			if cmd == "" || strings.HasPrefix(cmd, "#") {
				continue
			}
			ran[cmd] = true

			if check := f.show[cmd]; check != nil {
				until(cmd, check)(t)
				continue
			}
			harness.MustRun(t, cmd)
			if check := f.then[cmd]; check != nil {
				check(t)
			}
		}

		for _, cmd := range append(harness.Keys(f.show), harness.Keys(f.then)...) {
			if !ran[cmd] {
				t.Errorf("%v does not have the command %q, which this test checks", f.path, cmd)
			}
		}
	})
}

// resetCC waits for the last responses, then clears the cc state so that the
// command IDs start at 1. A late response counts for the new command.
func resetCC(t *testing.T) {
	t.Helper()

	until("cc commands", func(resps minicli.Responses) error {
		for _, row := range harness.ToRows(resps) {
			// minimega sends a new command in the background: issued starts at 0
			if row["issued"] == "0" || row["responses"] != row["issued"] {
				return fmt.Errorf("command %v has %v of %v responses", row["id"], row["responses"], row["issued"])
			}
		}
		return nil
	})(t)

	for _, what := range []string{"filter", "prefix", "commands", "responses"} {
		harness.MustRun(t, "clear cc "+what)
	}
}

// putFile writes a file that all users can run to the files directory.
func putFile(t *testing.T, name, content string) {
	t.Helper()

	path := filepath.Join(harness.MMFiles, name)
	if err := os.WriteFile(path, []byte(content), 0755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(path) })
}

// articleScript returns a step that puts a script of cc.md in the files
// directory. It fails when the article shows a different script.
func articleScript(name, content string) func(*testing.T) {
	return func(t *testing.T) {
		article, err := os.ReadFile(filepath.Join(docsDir(t), "articles", "cc.md"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(article), "```bash\n"+content+"```\n") {
			t.Errorf("cc.md does not show this %v:\n%v", name, content)
		}
		putFile(t, name, content)
	}
}

// prepareGuests gives the guests what the examples of cc.md need. It does not
// wait for each command, because a client sends its responses every 5 s.
func prepareGuests(t *testing.T) {
	t.Helper()

	// scripts in place of programs that the guest image does not have. miniccc
	// also looks for programs in the folder of the files that it received.
	putFile(t, "sshd", "#!/bin/sh\nexec sleep 600\n")
	putFile(t, "cmd.exe", "#!/bin/sh\nwhile read -r line; do printf 'cmd.exe: %s\\n' \"$line\"; done\n")

	for _, cmd := range []string{
		"cc send sshd cmd.exe",
		"cc filter name=server",
		"cc exec ip addr add 10.0.0.10/24 dev eth0",
		"cc filter name=client0",
		`cc exec sh -c "echo client0 > /etc/docs-mount"`,
	} {
		harness.MustRun(t, cmd)
	}
}

// reaches returns a check that a new cc command goes to vm, and to no other
// client.
func reaches(vm string) func(*testing.T) {
	return func(t *testing.T) {
		harness.MustRun(t, "cc exec hostname")

		var id string
		until("cc commands", func(resps minicli.Responses) error {
			all := harness.ToRows(resps)
			last := all[len(all)-1]
			id = last["id"]
			if last["issued"] != "1" || last["responses"] != "1" {
				return fmt.Errorf("command %v went to %v clients, and %v answered, want 1", id, last["issued"], last["responses"])
			}
			return nil
		})(t)

		if code := harness.MustText(t, "cc exitcode "+id+" "+vm); code != "0" {
			t.Errorf("%v has exit code %q for command %v, want 0", vm, code, id)
		}
	}
}

// tunnelsURL is the command of tunnels.mm that uses the tunnel.
const tunnelsURL = ".preprocess false shell curl -s --retry 30 --retry-delay 2 --retry-all-errors http://127.0.0.1:4444/"

// ccFragments are the examples of cc.md. They do not depend on each other.
var ccFragments = []fragment{
	{
		path: "cc/clients.mm",
		show: map[string]outputCheck{
			"cc clients": rows(len(fixture), harness.Row{"os": "linux"}),
		},
	},
	{
		path: "cc/exec.mm",
		show: map[string]outputCheck{
			"cc commands":    rows(1, harness.Row{"id": "1", "command": "[ls /]", "responses": strconv.Itoa(len(fixture))}),
			"cc responses 1": text(len(fixture), "\netc\n"),
		},
	},
	{
		path:   "cc/send.mm",
		before: articleScript("setup.bash", "#!/bin/bash\necho \"hello cc!\"\n"),
		show: map[string]outputCheck{
			"cc commands":    rows(1, harness.Row{"id": "2", "responses": strconv.Itoa(len(fixture))}),
			"cc responses 2": text(len(fixture), "hello cc!\n"),
		},
	},
	{
		path:   "cc/recv.mm",
		before: articleScript("collect.bash", "#!/bin/bash\nip address > /var/log/inventory.out\n"),
		show: map[string]outputCheck{
			"cc responses 3":     text(len(fixture), "/var/log/inventory.out:\n1: lo: <LOOPBACK"),
			"cc responses 3 raw": text(len(fixture), "1: lo: <LOOPBACK"),
			"cc responses all":   text(len(fixture), "/var/log/inventory.out:\n1: lo: <LOOPBACK"),
		},
	},
	{
		path: "cc/prefix.mm",
		show: map[string]outputCheck{
			"cc commands":            rows(2, harness.Row{"prefix": "inventory", "responses": strconv.Itoa(len(fixture))}),
			"cc responses inventory": text(len(fixture), "Linux live-host "),
		},
		then: map[string]func(*testing.T){
			"clear cc prefix": func(t *testing.T) {
				if prefix := harness.MustText(t, "cc prefix"); prefix != "" {
					t.Errorf("cc prefix = %q after the clear", prefix)
				}
			},
		},
	},
	{
		path: "cc/filter.mm",
		// the filter uses the addresses that the clients report
		before: until("cc clients", text(1, "10.0.0.10")),
		show: map[string]outputCheck{
			"cc filter": rows(1, harness.Row{"ip": "10.0.0.0/24"}),
		},
		then: map[string]func(*testing.T){
			"cc filter ip=10.0.0.0/24":       reaches("server"),
			"cc filter name=server os=linux": reaches("server"),
			"clear cc filter":                until("cc filter", rows(0, nil)),
		},
	},
	{
		path: "cc/process.mm",
		show: map[string]outputCheck{
			"cc process list all": rows(len(fixture), harness.Row{"command": "sshd"}),
		},
		then: map[string]func(*testing.T){
			"cc process killall sshd": until("cc process list all", rows(0, harness.Row{"command": "sshd"})),
		},
	},
	{
		path:   "cc/mounts.mm",
		before: beforeMount,
		show: map[string]outputCheck{
			"cc mount": rows(1, harness.Row{"name": "client0", "path": "/tmp/mount"}),
		},
		then: map[string]func(*testing.T){
			"cc mount client0 /tmp/mount": func(t *testing.T) {
				out, err := harness.InContainer(t, "cat", "/tmp/mount/etc/docs-mount")
				if err != nil || out != "client0\n" {
					t.Errorf("the file of client0 below the mount: %v: %q", err, out)
				}
			},
			"clear cc mount client0": func(t *testing.T) {
				until("cc mount", rows(0, nil))(t)
				if out, err := harness.InContainer(t, "ls", "-A", "/tmp/mount"); err != nil || out != "" {
					t.Errorf("the mount point after the unmount: %v: %q, want an empty folder", err, out)
				}
			},
		},
	},
	{
		path: "cc/plumber.mm",
		// the example tells the reader to make the namespace active
		before: func(t *testing.T) {
			if _, err := harness.Raw("namespace " + harness.Namespace); err != nil {
				t.Fatal(err)
			}
		},
		then: map[string]func(*testing.T){
			`pipe shell_in "dir C:\\"`: until("pipe", rows(1, harness.Row{"name": harness.Namespace + "//shell_out", "previous": `cmd.exe: dir C:\`})),
		},
	},
	{
		path: "cc/tunnels.mm",
		before: func(t *testing.T) {
			protonuke := filepath.Join(harness.MMFiles, "protonuke")
			if out, err := harness.InContainer(t, "cp", "/opt/minimega/bin/protonuke", protonuke); err != nil {
				t.Fatalf("copy protonuke: %v: %v", err, out)
			}
			t.Cleanup(func() { os.Remove(protonuke) })
		},
		show: map[string]outputCheck{
			tunnelsURL:                 text(1, "<h1>protonuke</h1>"),
			"cc tunnel list webserver": rows(1, harness.Row{"id": "1", "src port": "4444", "dst": "127.0.0.1", "dst port": "80"}),
		},
		then: map[string]func(*testing.T){
			"cc tunnel close webserver 1": until("cc tunnel list webserver", rows(0, nil)),
		},
	},
}

// beforeMount checks that the kernel can do the mount.
func beforeMount(t *testing.T) {
	if out, err := harness.InContainer(t, "grep", "-w", "9p", "/proc/filesystems"); err != nil {
		t.Fatalf("the kernel of the minimega host has no 9p filesystem, which cc mount needs: load the modules 9p and 9pnet_fd (see setup.sh): %v: %v", err, out)
	}

	t.Cleanup(func() {
		// no error check: a failed example can leave any part of this
		harness.Run("clear cc mount client0")
		harness.InContainer(t, "rmdir", "/tmp/mount")
	})
}

// testCCFragments runs the examples of cc.md.
func testCCFragments(t *testing.T) {
	checkFragments(t, "cc", ccFragments)
	prepareGuests(t)
	for _, f := range ccFragments {
		runFragment(t, f)
	}
}

// Files that the examples of vnc.md name.
var (
	recordingKB = filepath.Join(harness.MMFiles, "recording.kb")
	recordingFB = filepath.Join(harness.MMFiles, "recording.fb")
	loginKB     = filepath.Join(harness.MMFiles, "login.kb")
)

// kbWait is a kb file line that waits for an hour, and then releases a key that
// is not down.
const kbWait = "3600s:KeyEvent,false,Shift_L"

// vncFragments are the examples of vnc.md, in the order of a reader who
// records and plays on the console of desktop, and then plays on kiosk.
var vncFragments = []fragment{
	{
		path: "vnc/vnc3.mm",
		before: func(t *testing.T) {
			// cat writes the lines that the examples type to a file
			harness.MustRun(t, "vnc type desktop cat > /tmp/typed")
			pressReturn(t)
		},
		then: map[string]func(*testing.T){
			"vnc record kb desktop recording.kb": until("vnc", rows(1, harness.Row{"name": "desktop", "type": "record kb", "filename": recordingKB})),
		},
	},
	{
		path: "vnc/vnc11.mm",
		then: map[string]func(*testing.T){
			"vnc type desktop hello":              typed,
			"vnc inject desktop KeyEvent,false,o": pressReturn,
		},
	},
	{
		path: "vnc/vnc13.mm",
		then: map[string]func(*testing.T){
			"vnc type desktop hello world": func(t *testing.T) {
				pressReturn(t)
				wantTyped(t, "hellohello", "hello world")
			},
		},
	},
	{
		path: "vnc/vnc4.mm",
		then: map[string]func(*testing.T){
			"vnc stop kb desktop": wantRecordingKB,
		},
	},
	{
		path: "vnc/vnc5.mm",
		then: map[string]func(*testing.T){
			"vnc play desktop recording.kb": func(t *testing.T) {
				until("vnc", rows(1, harness.Row{"name": "desktop", "type": "playback kb", "filename": recordingKB}))(t)
				wantTyped(t, "hellohello", "hello world", "hellohello", "hello world")
			},
		},
	},
	{
		path: "vnc/vnc6.mm",
		then: map[string]func(*testing.T){
			"vnc stop desktop": until("vnc", rows(0, harness.Row{"name": "desktop"})),
		},
	},
	{
		path: "vnc/vnc12.mm",
		before: func(t *testing.T) {
			var parts []string
			for _, text := range []string{"\ntouch /tmp/", "login\n"} {
				kb, err := harness.KBFile(text, 10*time.Millisecond)
				if err != nil {
					t.Fatal(err)
				}
				parts = append(parts, kb)
			}
			putFile(t, "login.kb", strings.Join(parts, kbWait+"\n"))
		},
		then: map[string]func(*testing.T){
			"vnc inject kiosk LoadFile,login.kb": until("vnc", rows(1, harness.Row{"name": "kiosk", "type": "playback kb", "filename": loginKB})),
		},
	},
	{
		path: "vnc/vnc7.mm",
		then: map[string]func(*testing.T){
			"vnc pause kiosk": until("vnc", rows(1, harness.Row{"name": "kiosk", "time": "PAUSED"})),
		},
	},
	{
		path: "vnc/vnc8.mm",
		then: map[string]func(*testing.T){
			"vnc continue kiosk": func(t *testing.T) {
				until("vnc", rows(1, harness.Row{"name": "kiosk"}))(t)
				until("vnc", rows(0, harness.Row{"name": "kiosk", "time": "PAUSED"}))(t)
			},
		},
	},
	{
		path: "vnc/vnc9.mm",
		show: map[string]outputCheck{
			"vnc getstep kiosk": rows(1, harness.Row{"name": "kiosk", "step": kbWait}),
		},
	},
	{
		path: "vnc/vnc10.mm",
		then: map[string]func(*testing.T){
			// without the step, the playback types the end of the command after an hour
			"vnc step kiosk": func(t *testing.T) {
				harness.CCEventually(t, "kiosk", "test -e /tmp/login", time.Minute)
			},
		},
	},
	{
		path: "vnc/vnc1.mm",
		then: map[string]func(*testing.T){
			"vnc record fb desktop recording.fb": func(t *testing.T) {
				until("vnc", rows(1, harness.Row{"name": "desktop", "type": "record fb", "filename": recordingFB}))(t)
				harness.Eventually(t, time.Minute, 250*time.Millisecond, func() error {
					rec, err := harness.ReadFBRecording(recordingFB)
					if err == nil && rec.Updates < 2 {
						err = fmt.Errorf("the recording has %d complete updates, want 2", rec.Updates)
					}
					return err
				})
			},
		},
	},
	{
		path: "vnc/vnc2.mm",
		then: map[string]func(*testing.T){
			"vnc stop fb desktop": func(t *testing.T) {
				until("vnc", rows(0, harness.Row{"name": "desktop"}))(t)
				rec, err := harness.ReadFBRecording(recordingFB)
				if err != nil || !rec.Closed || rec.Colors < 2 {
					t.Errorf("recording.fb after the stop: %+v, %v, want a complete gzip stream with text", rec, err)
				}
				harness.Keep(t, recordingFB)
			},
		},
	},
}

// typed waits until minimega has typed all of the text for desktop.
var typed = until("vnc", rows(0, harness.Row{"name": "desktop", "type": "playback kb"}))

// pressReturn presses the Return key of desktop after the text that minimega
// types.
func pressReturn(t *testing.T) {
	t.Helper()

	typed(t)
	harness.MustRun(t, "vnc inject desktop KeyEvent,true,Return")
	harness.MustRun(t, "vnc inject desktop KeyEvent,false,Return")
}

// wantTyped waits until the lines are in the file that cat writes on desktop.
func wantTyped(t *testing.T, lines ...string) {
	t.Helper()

	want := strings.Join(lines, "\n") + "\n"
	harness.Eventually(t, time.Minute, 250*time.Millisecond, func() error {
		if got := harness.CCOK(t, "desktop", "cat /tmp/typed"); got != want {
			return fmt.Errorf("the console of desktop got %q, want %q", got, want)
		}
		return nil
	})
}

// wantRecordingKB checks the keys in recording.kb, and adds a wait to its end.
// Then the playback still runs when the next examples look at it and stop it.
func wantRecordingKB(t *testing.T) {
	until("vnc", rows(0, harness.Row{"name": "desktop"}))(t)
	harness.Keep(t, recordingKB)

	data, err := os.ReadFile(recordingKB)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, m := range regexp.MustCompile(`(?m)^\d+:KeyEvent,true,(\w+)$`).FindAllStringSubmatch(string(data), -1) {
		keys = append(keys, m[1])
	}
	want := "h e l l o h e l l o Return h e l l o space w o r l d Return"
	if got := strings.Join(keys, " "); got != want {
		t.Errorf("recording.kb has the keys %q, want %q", got, want)
	}

	if err := os.WriteFile(recordingKB, append(data, kbWait+"\n"...), 0644); err != nil {
		t.Fatal(err)
	}
}

// testVNCFragments runs the examples of vnc.md. Each one continues the work of
// the examples before it, so the first failure ends the phase.
func testVNCFragments(t *testing.T) {
	checkFragments(t, "vnc", vncFragments)
	t.Cleanup(func() {
		if _, err := harness.Run("clear vnc"); err != nil {
			t.Logf("clear vnc: %v", err)
		}
		os.Remove(recordingKB)
		os.Remove(recordingFB)
	})

	for _, f := range vncFragments {
		if !runFragment(t, f) {
			t.Fatalf("%v failed, so the examples after it did not run", f.path)
		}
	}
}
