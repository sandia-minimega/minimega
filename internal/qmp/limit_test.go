// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package qmp

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// qmpTLimits sets the limits for the answers until the test ends.
func qmpTLimits(t *testing.T, short, long time.Duration) {
	t.Helper()

	oldShort, oldLong := ReplyLimit, LongReplyLimit
	ReplyLimit, LongReplyLimit = short, long
	t.Cleanup(func() { ReplyLimit, LongReplyLimit = oldShort, oldLong })
}

// qmpTSilent is a peer that answers only what the test sends.
var qmpTSilent = fakeConfig{handle: func(map[string]interface{}) ([]string, bool) { return nil, false }}

// Bug: a QEMU that did not answer blocked the command, and the locks of its caller, for ever.
func TestReplyLimits(t *testing.T) {
	const short, long = "20ms", "30ms"
	qmpTLimits(t, 20*time.Millisecond, 30*time.Millisecond)

	want := map[string]string{
		"Raw": "query-status within " + short, "Status": "query-status within " + short,
		"Start": "cont within " + long, "Stop": "stop within " + long,
		"BlockdevEject": "eject within " + short, "BlockdevChange": "blockdev-change-medium within " + short,
		"Pmemsave": "pmemsave within " + long, "BlockdevSnapshot": "blockdev-snapshot within " + long,
		"Screendump": "screendump within " + short, "SaveDisk": "drive-backup within " + long,
		"MigrateDisk": "migrate within " + long, "QueryMigrate": "query-migrate within " + short,
		"QueryBlock": "query-block within " + short, "QueryBlockJobs": "query-block-jobs within " + long,
	}

	run := func(name, want string, run func(q *Conn) error) {
		t.Run(name, func(t *testing.T) {
			q := newFake(t, qmpTSilent).dial(t)

			var err error
			polltest.Within(t, name, func() { err = run(q) })
			if !errors.Is(err, ErrTimeout) || err.Error() != "QEMU did not answer "+want {
				t.Errorf("%s = %v, want no answer to %s", name, err, want)
			}
		})
	}
	for _, c := range calls {
		w := want[c.name]
		if w == "" {
			w = "human-monitor-command within " + short
		}
		run(c.name, w, c.run)
	}
	for input, want := range map[string]string{
		`{"execute":"system_powerdown"}`: "system_powerdown within " + short,
		`{"execute":"system_reset"}`:     "system_reset within " + short,
		`{"execute":"device_add"}`:       "device_add within " + long,
		`{}`:                             "the command within " + long,
	} {
		run(input, want, func(q *Conn) error { _, err := q.Raw(input); return err })
	}
}

// A memory dump and an HMP command of the user have no limit.
func TestRawWithNoLimit(t *testing.T) {
	for _, name := range []string{"human-monitor-command", "dump-guest-memory", "memsave", "pmemsave"} {
		t.Run(name, func(t *testing.T) {
			qmpTLimits(t, time.Millisecond, time.Millisecond)
			f := newFake(t, qmpTSilent)
			q := f.dial(t)

			time.AfterFunc(30*time.Millisecond, func() { f.send(`{"return":{"done":true}}`) })
			polltest.Within(t, name, func() {
				if got, err := q.Raw(`{"execute":"` + name + `"}`); err != nil || !strings.Contains(got, "done") {
					t.Errorf("Raw() = %q, %v, want the late answer", got, err)
				}
			})
		})
	}
}

// The answer that comes after the limit must not be the answer to the next command.
func TestLateReply(t *testing.T) {
	for _, first := range calls {
		// each other method sends its command as Start does
		if first.name != "Raw" && first.name != "Start" {
			continue
		}
		t.Run(first.name, func(t *testing.T) {
			qmpTLimits(t, 20*time.Millisecond, 20*time.Millisecond)
			n := 0
			f := newFake(t, fakeConfig{handle: func(map[string]interface{}) ([]string, bool) {
				if n++; n == 1 {
					return nil, false
				}
				return []string{`{"return":{"status":"running"}}`}, false
			}})
			q := f.dial(t)

			polltest.Within(t, first.name, func() {
				if err := first.run(q); !errors.Is(err, ErrTimeout) {
					t.Errorf("%s() = %v, want %v", first.name, err, ErrTimeout)
				}
			})
			polltest.Until(t, "the fake has the command", func() bool { return len(f.commands()) == 2 })

			// no command goes out until QEMU has answered
			for _, c := range calls {
				polltest.Within(t, c.name, func() {
					if err := c.run(q); !errors.Is(err, ErrBusy) {
						t.Errorf("%s() before the answer = %v, want %v", c.name, err, ErrBusy)
					}
				})
			}

			f.send(`{"event":"STOP"}`)
			f.send(`{"return":{"late":true}}`)
			polltest.Until(t, "the late answer", func() bool { return len(q.messageSync) == 1 })
			if got := len(f.commands()); got != 2 {
				t.Errorf("the fake received %v commands, want 2", got)
			}

			ReplyLimit = time.Minute
			got, err := q.Status()
			if diff := cmp.Diff(map[string]interface{}{"status": "running"}, got); err != nil || diff != "" {
				t.Errorf("Status() after the late answer: error %v (-want +got):\n%s", err, diff)
			}
		})
	}
}

// The end of QEMU ends the wait, and the next command gives the error of the connection.
func TestReplyPeerCloses(t *testing.T) {
	t.Run("in the wait", func(t *testing.T) {
		qmpTLimits(t, time.Hour, time.Hour)
		q := newFake(t, fakeConfig{handle: func(map[string]interface{}) ([]string, bool) { return nil, true }}).dial(t)
		polltest.Within(t, "Stop", func() {
			if err := q.Stop(); err == nil || err.Error() != "could not stop VM" {
				t.Errorf("Stop() = %v, want could not stop VM", err)
			}
		})
	})
	t.Run("after the limit", func(t *testing.T) {
		qmpTLimits(t, 20*time.Millisecond, 20*time.Millisecond)
		f := newFake(t, qmpTSilent)
		q := f.dial(t)
		polltest.Within(t, "Stop", func() {
			if err := q.Stop(); !errors.Is(err, ErrTimeout) {
				t.Errorf("Stop() = %v, want %v", err, ErrTimeout)
			}
		})
		f.hangup()
		polltest.Until(t, "the connection to end", func() bool { return errors.Is(q.Stop(), syscall.EPIPE) })
	})
}

// Bug: QEMU can answer a command of the last connection on the new one. The handshake
// took that answer as its own, so each command got the answer to the command before it.
func TestDialOldReply(t *testing.T) {
	const event = `{"event":"STOP"}`

	earlier := newFake(t, fakeConfig{})
	earlier.dial(t)
	id := fmt.Sprint(earlier.commands()[0]["id"])

	for _, tc := range []struct{ name, old string }{
		{"success", okReply},
		{"error", errorReply},
		{"of an earlier handshake", fmt.Sprintf(`{"return":{},"id":%q}`, id)},
		{"null", "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := replyWith(`{"return":{"status":"running"}}`)
			cfg.greeting = strings.Join([]string{defaultGreeting, tc.old, event}, "\n")
			q := newFake(t, cfg).dial(t)

			got, err := q.Status()
			if diff := cmp.Diff(map[string]interface{}{"status": "running"}, got); err != nil || diff != "" {
				t.Errorf("Status(): error %v (-want +got):\n%s", err, diff)
			}
			polltest.Within(t, "the event", func() { got = q.Message() })
			if diff := cmp.Diff(decode(t, event), got); diff != "" {
				t.Errorf("Message() (-want +got):\n%s", diff)
			}
		})
	}

	// nothing reads the events before the end of the handshake
	t.Run("many events", func(t *testing.T) {
		f := newFake(t, fakeConfig{greeting: defaultGreeting + strings.Repeat("\n"+event, 1025)})

		var q Conn
		var err error
		polltest.Within(t, "the handshake", func() { q, err = Dial(f.path) })
		if err != nil {
			t.Fatal(err)
		}
		n := len(q.messageAsync)
		f.hangup()
		drain(&q)
		if n != 1024 {
			t.Errorf("%v events, want 1024", n)
		}
	})
}

// qmpTQEMU starts a QEMU that ends with the test. It returns the process and the
// path of the QMP socket.
func qmpTQEMU(t *testing.T) (*exec.Cmd, string) {
	t.Helper()
	testenv.RequireCommands(t, "qemu-system-x86_64")

	path := filepath.Join(t.TempDir(), "qmp")
	cmd := exec.Command("qemu-system-x86_64", "-machine", "none", "-nodefaults", "-display", "none",
		"-accel", "tcg", "-S", "-qmp", "unix:"+path+",server=on,wait=off")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	polltest.UntilWithin(t, "the QMP socket", 30*time.Second, func() bool {
		_, err := os.Stat(path)
		return err == nil
	})

	return cmd, path
}

// A QEMU that does not run for a time answers later, and the next command gets its own answer.
func TestQEMULateReply(t *testing.T) {
	cmd, path := qmpTQEMU(t)
	q, err := Dial(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		drain(&q)
	})

	if err := cmd.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	qmpTLimits(t, 100*time.Millisecond, 100*time.Millisecond)
	if err := q.Start(); !errors.Is(err, ErrTimeout) {
		t.Fatalf("Start() of a stopped QEMU = %v, want %v", err, ErrTimeout)
	}
	if _, err := q.Status(); !errors.Is(err, ErrBusy) {
		t.Fatalf("Status() of a stopped QEMU = %v, want %v", err, ErrBusy)
	}
	if err := cmd.Process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	ReplyLimit = time.Minute
	polltest.UntilWithin(t, "QEMU ran the late command", 30*time.Second, func() bool {
		s, err := q.Status()
		return err == nil && s["running"] == true
	})
}

// QEMU answers a command of the last connection after the greeting of the new one.
func TestQEMUOldReply(t *testing.T) {
	cmd, path := qmpTQEMU(t)
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}

	r, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })

	// the memory does not fit in the FIFO, so the command runs until the test reads it all
	last, err := Dial(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		last.conn.Close()
		drain(&last)
	})
	qmpTLimits(t, time.Minute, 100*time.Millisecond)
	if err := last.Pmemsave(fifo, 4<<20); !errors.Is(err, ErrTimeout) {
		t.Fatalf("Pmemsave() to a FIFO = %v, want %v", err, ErrTimeout)
	}
	polltest.UntilWithin(t, "QEMU runs the command", 30*time.Second, func() bool {
		n, _ := r.Read(make([]byte, 1))
		return n == 1
	})
	last.conn.Close()

	// this proxy lets the command end when QEMU has sent the greeting
	l, err := net.Listen("unix", filepath.Join(t.TempDir(), "proxy"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		client, err := l.Accept()
		if err != nil {
			return
		}
		defer client.Close()
		server, err := net.Dial("unix", path)
		if err != nil {
			return
		}
		defer server.Close()

		answers := bufio.NewReader(server)
		greeting, _ := answers.ReadString('\n')
		io.Copy(io.Discard, r)
		io.WriteString(client, greeting)
		go io.Copy(server, client)
		io.Copy(client, answers)
	}()

	q, err := DialDeadline(l.Addr().String(), time.Now().Add(30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		drain(&q)
	})
	if s, err := q.Status(); err != nil || s["status"] != "prelaunch" {
		t.Errorf("Status() = %v, %v; want the status prelaunch", s, err)
	}
}
