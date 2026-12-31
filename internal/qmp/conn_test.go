// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package qmp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

const (
	okReply    = `{"return":{}}`
	errorReply = `{"error":{"class":"GenericError","desc":"x"}}`
)

// errText returns the text of err, or "" for nil.
func errText(err error) string {
	if err == nil {
		return ""
	}

	return err.Error()
}

// decode decodes a JSON object for a comparison.
func decode(t *testing.T, s string) map[string]interface{} {
	t.Helper()

	var v map[string]interface{}
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("decode %s: %v", s, err)
	}

	return v
}

// replyWith returns a fakeConfig that answers each command with reply.
func replyWith(reply string) fakeConfig {
	return fakeConfig{handle: func(map[string]interface{}) ([]string, bool) {
		return []string{reply}, false
	}}
}

// lastCommand returns the last value that f received.
func lastCommand(t *testing.T, f *fake) map[string]interface{} {
	t.Helper()

	cmds := f.commands()
	if len(cmds) == 0 {
		t.Fatalf("the fake received no command")
	}

	return cmds[len(cmds)-1]
}

// waitStopped waits until the reader of q has stopped.
func waitStopped(t *testing.T, q *Conn) {
	t.Helper()

	polltest.Within(t, "the reader to stop", func() { drain(q) })
}

func TestDial(t *testing.T) {
	tests := []struct {
		name  string
		cfg   fakeConfig
		check func(t *testing.T, f *fake, err error)
	}{
		{
			name: "greeting is not JSON",
			cfg:  fakeConfig{greeting: "not json"},
			check: func(t *testing.T, f *fake, err error) {
				t.Helper()
				if err == nil {
					t.Errorf("Dial() gave no error")
				}
				if got := f.commands(); len(got) != 0 {
					t.Errorf("the fake received %v, want nothing", got)
				}
			},
		},
		{
			name: "greeting is not an object",
			cfg:  fakeConfig{greeting: "[]"},
			check: func(t *testing.T, _ *fake, err error) {
				t.Helper()
				if err == nil {
					t.Errorf("Dial() gave no error")
				}
			},
		},
		{
			name: "capabilities write fails",
			cfg:  fakeConfig{closeRead: true},
			check: func(t *testing.T, _ *fake, err error) {
				t.Helper()
				if !errors.Is(err, syscall.EPIPE) {
					t.Errorf("Dial() = %v, want EPIPE", err)
				}
			},
		},
		{
			name: "capabilities reply is not JSON",
			cfg:  fakeConfig{capsReply: "}"},
			check: func(t *testing.T, _ *fake, err error) {
				t.Helper()
				if err == nil || err.Error() == "failed success" {
					t.Errorf("Dial() = %v, want a decode error", err)
				}
			},
		},
		{
			name: "capabilities reply has a value",
			cfg:  fakeConfig{capsReply: `{"return":{"x":1}}`},
			check: func(t *testing.T, _ *fake, err error) {
				t.Helper()
				if got := errText(err); got != "failed success" {
					t.Errorf("Dial() = %q, want %q", got, "failed success")
				}
			},
		},
		{
			name: "capabilities reply is not an object",
			cfg:  fakeConfig{capsReply: `{"return":"x"}`},
			check: func(t *testing.T, _ *fake, err error) {
				t.Helper()
				if got := errText(err); got != "failed success" {
					t.Errorf("Dial() = %q, want %q", got, "failed success")
				}
			},
		},
		{
			name: "capabilities refused",
			cfg:  fakeConfig{capsReply: `{"error":{"class":"CommandNotFound","desc":"x"}}`},
			check: func(t *testing.T, _ *fake, err error) {
				t.Helper()
				if got := errText(err); got != "failed success" {
					t.Errorf("Dial() = %q, want %q", got, "failed success")
				}
			},
		},
		// Bug Q2: a null capabilities reply counted as success.
		{
			name: "capabilities reply is null",
			cfg:  fakeConfig{capsReply: "null"},
			check: func(t *testing.T, _ *fake, err error) {
				t.Helper()
				if !errors.Is(err, io.EOF) {
					t.Errorf("Dial() = %v, want %v", err, io.EOF)
				}
			},
		},
	}

	t.Run("good handshake", func(t *testing.T) {
		f := newFake(t, fakeConfig{})
		f.dial(t)

		got := f.commands()
		delete(got[0], "id") // TestDialOldReply covers the id
		want := []map[string]interface{}{{"execute": "qmp_capabilities"}}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("commands (-want +got):\n%s", diff)
		}
	})

	t.Run("no socket", func(t *testing.T) {
		q, err := Dial(filepath.Join(t.TempDir(), "missing"))
		if err == nil {
			drain(&q)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Dial() = %v, want %v", err, fs.ErrNotExist)
		}
	})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t, tt.cfg)

			q, err := Dial(f.path)
			if err == nil {
				f.hangup()
				waitStopped(t, &q)
			}
			tt.check(t, f, err)
		})
	}
}

// Bug: a peer that did not answer blocked the handshake forever.
func TestDialDeadline(t *testing.T) {
	for _, tc := range []struct {
		name     string
		greeting string
	}{
		{"no greeting", ""},
		{"no capabilities reply", defaultGreeting + "\n"},
		{"only an old reply", defaultGreeting + "\n" + okReply + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, err := net.Listen("unix", filepath.Join(t.TempDir(), "qmp"))
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()

			dialed := make(chan error, 1)
			go func() {
				_, err := DialDeadline(l.Addr().String(), time.Now().Add(100*time.Millisecond))
				dialed <- err
			}()

			c, err := l.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if _, err := io.WriteString(c, tc.greeting); err != nil {
				t.Fatal(err)
			}

			polltest.Within(t, "DialDeadline", func() {
				if err := <-dialed; !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Errorf("DialDeadline() = %v, want %v", err, os.ErrDeadlineExceeded)
				}
			})
		})
	}
}

func TestDialDeadlineEndsWithHandshake(t *testing.T) {
	f := newFake(t, fakeConfig{})

	deadline := time.Now().Add(500 * time.Millisecond)
	q, err := DialDeadline(f.path, deadline)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		f.hangup()
		drain(&q)
	})

	polltest.Until(t, "the deadline is over", func() bool { return time.Now().After(deadline) })
	if err := q.Start(); err != nil {
		t.Errorf("Start() after the deadline = %v", err)
	}
}

func TestReaderStopped(t *testing.T) {
	// Bug Q2: a command that got no reply returned nil.
	want := map[string]string{
		"Raw":                 "received nil status",
		"Status":              "received nil status",
		"Start":               "could not start VM",
		"Stop":                "could not stop VM",
		"BlockdevEject":       "eject failed: map[]",
		"BlockdevChange":      "change failed: map[]",
		"Pmemsave":            "pmemsave",
		"BlockdevSnapshot":    "blockdev_snapshot",
		"Screendump":          "screendump",
		"SaveDisk":            "error in qmp SaveDisk",
		"MigrateDisk":         "migrate",
		"QueryMigrate":        "invalid query-migrate response: map[]",
		"QueryBlock":          "received nil status",
		"QueryBlockJobs":      "received nil status",
		"HumanMonitorCommand": "received nil response",
		"DriveAdd":            "received nil response",
		"USBDeviceAdd":        "received nil response",
		"NetDevAdd":           "received nil response",
		"NicAdd":              "received nil response",
		"USBDeviceDel":        "received nil response",
		"DriveDel":            "received nil response",
	}

	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			f := newFake(t, fakeConfig{})
			q := f.dial(t)

			f.send("}")
			waitStopped(t, q)

			if got := errText(c.run(q)); got != want[c.name] {
				t.Errorf("%s() = %q, want %q", c.name, got, want[c.name])
			}
		})
	}

	// Bug Q2: a null reply counted as success.
	t.Run("null reply", func(t *testing.T) {
		f := newFake(t, replyWith("null"))
		q := f.dial(t)

		if got := errText(q.Start()); got != "could not start VM" {
			t.Errorf("Start() = %q, want %q", got, "could not start VM")
		}
	})
}

func TestCommands(t *testing.T) {
	const (
		rawInput   = `{"execute":"query-status"}`
		hmpCommand = `{"execute":"human-monitor-command","arguments":{"command-line":"info status"}}`
	)

	raw := func(q *Conn) (any, error) { return q.Raw(rawInput) }
	status := func(q *Conn) (any, error) { return q.Status() }
	queryBlock := func(q *Conn) (any, error) { return q.QueryBlock() }
	queryBlockJobs := func(q *Conn) (any, error) { return q.QueryBlockJobs() }
	hmp := func(q *Conn) (any, error) { return q.HumanMonitorCommand("info status") }
	noResult := func(fn func(q *Conn) error) func(q *Conn) (any, error) {
		return func(q *Conn) (any, error) { return nil, fn(q) }
	}
	start := noResult((*Conn).Start)
	stop := noResult((*Conn).Stop)
	eject := noResult(func(q *Conn) error { return q.BlockdevEject("ide0-cd0", true) })
	change := noResult(func(q *Conn) error { return q.BlockdevChange("ide0-cd0", "/tmp/a.iso") })
	pmemsave := noResult(func(q *Conn) error { return q.Pmemsave("/tmp/mem", 4096) })
	snapshot := noResult(func(q *Conn) error { return q.BlockdevSnapshot("/tmp/s.img", "drive0") })
	screendump := noResult(func(q *Conn) error { return q.Screendump("/tmp/s.ppm") })
	saveDisk := noResult(func(q *Conn) error { return q.SaveDisk("/tmp/d.img", "drive0") })
	migrateDisk := noResult(func(q *Conn) error { return q.MigrateDisk("/tmp/m") })

	const (
		ejectCmd    = `{"execute":"eject","arguments":{"device":"ide0-cd0","force":true}}`
		changeCmd   = `{"execute":"blockdev-change-medium","arguments":{"device":"ide0-cd0","filename":"/tmp/a.iso"}}`
		pmemsaveCmd = `{"execute":"pmemsave","arguments":{"val":0,"size":4096,"filename":"/tmp/mem"}}`
		snapshotCmd = `{"execute":"blockdev-snapshot","arguments":{"device":"drive0","snapshot-file":"/tmp/s.img","format":"raw"}}`
		dumpCmd     = `{"execute":"screendump","arguments":{"filename":"/tmp/s.ppm"}}`
		saveDiskCmd = `{"execute":"drive-backup","arguments":{"device":"drive0","sync":"top","target":"/tmp/d.img"}}`
		migrateCmd  = `{"execute":"migrate","arguments":{"uri":"exec:cat > /tmp/m"}}`
		errorText   = "map[error:map[class:GenericError desc:x]]"
	)

	tests := []struct {
		name    string
		run     func(q *Conn) (any, error)
		command string
		reply   string
		want    any
		wantErr string
	}{
		{"Raw", raw, rawInput, `{"return":{"status":"running"}}`, `{"return":{"status":"running"}}` + "\n", ""},
		{"Raw null", raw, rawInput, `{"return":null}`, "", "received nil status"},
		{
			"Status", status, `{"execute":"query-status"}`, `{"return":{"status":"running","running":true}}`,
			map[string]interface{}{"status": "running", "running": true}, "",
		},
		{"Status null", status, `{"execute":"query-status"}`, `{"return":null}`, map[string]interface{}(nil), "received nil status"},
		// Bug Q1: a reply of the wrong type panicked.
		{
			"Status wrong type", status, `{"execute":"query-status"}`, `{"return":"running"}`,
			map[string]interface{}(nil), "invalid query-status response: map[return:running]",
		},
		{"Start", start, `{"execute":"cont"}`, okReply, nil, ""},
		// Bug: the errors of Start and Stop did not have the text of QEMU.
		{"Start error", start, `{"execute":"cont"}`, errorReply, nil, "could not start VM: x"},
		{"Start reply has a value", start, `{"execute":"cont"}`, `{"return":{"x":1}}`, nil, "could not start VM"},
		{"Start reply is not an object", start, `{"execute":"cont"}`, `{"return":"x"}`, nil, "could not start VM"},
		{"Stop", stop, `{"execute":"stop"}`, okReply, nil, ""},
		{"Stop error", stop, `{"execute":"stop"}`, errorReply, nil, "could not stop VM: x"},
		{"BlockdevEject", eject, ejectCmd, okReply, nil, ""},
		{"BlockdevEject error", eject, ejectCmd, errorReply, nil, "eject failed: " + errorText},
		{"BlockdevChange", change, changeCmd, okReply, nil, ""},
		{"BlockdevChange error", change, changeCmd, errorReply, nil, "change failed: " + errorText},
		{"Pmemsave", pmemsave, pmemsaveCmd, okReply, nil, ""},
		{"Pmemsave error", pmemsave, pmemsaveCmd, errorReply, nil, "pmemsave"},
		{"BlockdevSnapshot", snapshot, snapshotCmd, okReply, nil, ""},
		{"BlockdevSnapshot error", snapshot, snapshotCmd, errorReply, nil, "blockdev_snapshot"},
		{"Screendump", screendump, dumpCmd, okReply, nil, ""},
		{"Screendump error", screendump, dumpCmd, errorReply, nil, "screendump"},
		{"SaveDisk", saveDisk, saveDiskCmd, okReply, nil, ""},
		{"SaveDisk error", saveDisk, saveDiskCmd, errorReply, nil, "error in qmp SaveDisk"},
		{"MigrateDisk", migrateDisk, migrateCmd, okReply, nil, ""},
		// Bug: the shell that writes the file split the path at a space.
		{
			"MigrateDisk path with a space and quotes",
			noResult(func(q *Conn) error { return q.MigrateDisk(`/tmp/a b/it's.state`) }),
			`{"execute":"migrate","arguments":{"uri":"exec:cat > '/tmp/a b/it'\\''s.state'"}}`, okReply, nil, "",
		},
		{"MigrateDisk error", migrateDisk, migrateCmd, errorReply, nil, "migrate"},
		{
			"QueryMigrate", func(q *Conn) (any, error) { return q.QueryMigrate() }, `{"execute":"query-migrate"}`,
			`{"return":{"status":"active"}}`, map[string]interface{}{"status": "active"}, "",
		},
		{
			"QueryBlock", queryBlock, `{"execute":"query-block"}`, `{"return":[{"device":"drive0"}]}`,
			[]interface{}{map[string]interface{}{"device": "drive0"}}, "",
		},
		{"QueryBlock null", queryBlock, `{"execute":"query-block"}`, `{"return":null}`, []interface{}(nil), "received nil status"},
		// Bug Q1: a reply of the wrong type panicked.
		{
			"QueryBlock wrong type", queryBlock, `{"execute":"query-block"}`, `{"return":{}}`,
			[]interface{}(nil), "invalid query-block response: map[return:map[]]",
		},
		{"QueryBlockJobs", queryBlockJobs, `{"execute":"query-block-jobs"}`, `{"return":[]}`, []interface{}{}, ""},
		{
			"QueryBlockJobs null", queryBlockJobs, `{"execute":"query-block-jobs"}`, `{"return":null}`,
			[]interface{}(nil), "received nil status",
		},
		// Bug Q1: a reply of the wrong type panicked.
		{
			"QueryBlockJobs wrong type", queryBlockJobs, `{"execute":"query-block-jobs"}`, `{"return":"x"}`,
			[]interface{}(nil), "invalid query-block-jobs response: map[return:x]",
		},
		{"HumanMonitorCommand", hmp, hmpCommand, `{"return":"VM status: running\r\n"}`, "VM status: running\r\n", ""},
		{"HumanMonitorCommand null", hmp, hmpCommand, `{"return":null}`, "", "received nil response"},
		// Bug Q1: a reply of the wrong type panicked.
		{
			"HumanMonitorCommand wrong type", hmp, hmpCommand, `{"return":{}}`,
			"", "invalid human-monitor-command response: map[return:map[]]",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t, replyWith(tt.reply))
			q := f.dial(t)

			got, err := tt.run(q)

			if diff := cmp.Diff(decode(t, tt.command), lastCommand(t, f)); diff != "" {
				t.Errorf("command (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("result (-want +got):\n%s", diff)
			}
			if got := errText(err); got != tt.wantErr {
				t.Errorf("error = %q, want %q", got, tt.wantErr)
			}
		})
	}
}

func TestHMPCommands(t *testing.T) {
	tests := []struct {
		name string
		run  func(q *Conn) (string, error)
		want string
	}{
		{
			"DriveAdd", func(q *Conn) (string, error) { return q.DriveAdd("d1", "/tmp/a.img") },
			"drive_add 0 id=d1,if=none,file=/tmp/a.img",
		},
		{
			"USBDeviceAdd", func(q *Conn) (string, error) { return q.USBDeviceAdd("u1", "usb-bus.0", "") },
			"device_add usb-storage,id=u1,drive=u1,bus=usb-bus.0",
		},
		{
			"USBDeviceAdd serial", func(q *Conn) (string, error) { return q.USBDeviceAdd("u1", "usb-bus.0", "S1") },
			"device_add usb-storage,id=u1,drive=u1,bus=usb-bus.0,serial=S1",
		},
		{
			"NetDevAdd", func(q *Conn) (string, error) { return q.NetDevAdd("tap", "n1", "mega_tap1") },
			"netdev_add type=tap,id=n1,ifname=mega_tap1,script=no,downscript=no",
		},
		{
			"NicAdd", func(q *Conn) (string, error) { return q.NicAdd("nic1", "n1", "pci.1", "e1000", "00:11:22:33:44:55") },
			"device_add id=nic1,netdev=n1,bus=pci.1,driver=e1000,mac=00:11:22:33:44:55",
		},
		{"USBDeviceDel", func(q *Conn) (string, error) { return q.USBDeviceDel("u1") }, "device_del u1"},
		{"DriveDel", func(q *Conn) (string, error) { return q.DriveDel("d1") }, "drive_del d1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t, replyWith(`{"return":""}`))
			q := f.dial(t)

			got, err := tt.run(q)
			if got != "" || err != nil {
				t.Errorf("%s = %q, %v; want \"\", nil", tt.name, got, err)
			}

			want := map[string]interface{}{
				"execute":   "human-monitor-command",
				"arguments": map[string]interface{}{"command-line": tt.want},
			}
			if diff := cmp.Diff(want, lastCommand(t, f)); diff != "" {
				t.Errorf("command (-want +got):\n%s", diff)
			}
		})
	}
}

func TestNotReady(t *testing.T) {
	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			if err := c.run(&Conn{}); !errors.Is(err, ERR_READY) {
				t.Errorf("%s() = %v, want %v", c.name, err, ERR_READY)
			}
		})
	}

	t.Run("write", func(t *testing.T) {
		if err := (&Conn{}).write(nil); !errors.Is(err, ERR_READY) {
			t.Errorf("write() = %v, want %v", err, ERR_READY)
		}
	})
}

func TestPeerClosed(t *testing.T) {
	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			f := newFake(t, fakeConfig{})
			q := f.dial(t)

			f.hangup()
			waitStopped(t, q)

			if err := c.run(q); !errors.Is(err, syscall.EPIPE) {
				t.Errorf("%s() = %v, want EPIPE", c.name, err)
			}
		})
	}
}

// Bug: QEMU does not answer null, so the command never ended.
func TestRawRefusesInput(t *testing.T) {
	n := 0
	f := newFake(t, fakeConfig{handle: func(map[string]interface{}) ([]string, bool) {
		n++
		return []string{`{"return":{"status":"running"}}`}, false
	}})
	q := f.dial(t)

	for _, input := range []string{
		"", " ", "not json", "null", "5", "[]", "{", `{"execute":"stop"`, `{"execute":"stop}`, `{'execute':'stop'}`,
		`{"execute":"stop"} {"execute":"cont"}`, `{"execute":"stop"}x`, `{"execute":stop}`, `{\`,
	} {
		var got string
		var err error
		polltest.Within(t, "Raw", func() { got, err = q.Raw(input) })
		if got != "" || !strings.HasPrefix(errText(err), "the QMP command must be one JSON object") {
			t.Errorf("Raw(%q) = %q, %v; want an error about the input", input, got, err)
		}
	}
	if v, err := q.Status(); err != nil || v["status"] != "running" || n != 1 {
		t.Errorf("Status() = %v, %v after %d commands; want its own answer after 1", v, err, n)
	}
}

func TestMessage(t *testing.T) {
	t.Run("event", func(t *testing.T) {
		const event = `{"event":"STOP","timestamp":{"seconds":1,"microseconds":2}}`
		f := newFake(t, fakeConfig{})
		q := f.dial(t)

		f.send(event)

		var got map[string]interface{}
		polltest.Within(t, "the event", func() { got = q.Message() })
		if diff := cmp.Diff(decode(t, event), got); diff != "" {
			t.Errorf("Message() (-want +got):\n%s", diff)
		}
	})

	t.Run("event before the reply", func(t *testing.T) {
		f := newFake(t, fakeConfig{handle: func(cmd map[string]interface{}) ([]string, bool) {
			if cmd["execute"] == "stop" {
				return []string{`{"event":"STOP"}`, okReply}, false
			}
			return []string{okReply}, false
		}})
		q := f.dial(t)

		if err := q.Stop(); err != nil {
			t.Fatalf("Stop() = %v", err)
		}

		var got map[string]interface{}
		polltest.Within(t, "the event", func() { got = q.Message() })
		if diff := cmp.Diff(map[string]interface{}{"event": "STOP"}, got); diff != "" {
			t.Errorf("Message() (-want +got):\n%s", diff)
		}
	})

	t.Run("peer closes", func(t *testing.T) {
		f := newFake(t, fakeConfig{})
		q := f.dial(t)

		f.hangup()

		for i := range 2 {
			var got map[string]interface{}
			polltest.Within(t, "the reader to stop", func() { got = q.Message() })
			if got != nil {
				t.Errorf("Message() call %d = %v, want nil", i+1, got)
			}
		}
	})
}

func TestReaderKeepsOrder(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		kinds := rapid.SliceOfN(rapid.Bool(), 1, 50).Draw(rt, "kinds")

		f := newFake(rt, fakeConfig{})
		q := f.dial(rt)

		var lines []string
		var wantEvents, wantReplies []map[string]interface{}
		for i, event := range kinds {
			if event {
				lines = append(lines, fmt.Sprintf(`{"event":"E%d"}`, i))
				wantEvents = append(wantEvents, map[string]interface{}{"event": fmt.Sprintf("E%d", i)})
			} else {
				lines = append(lines, fmt.Sprintf(`{"return":{"n":%d}}`, i))
				wantReplies = append(wantReplies, map[string]interface{}{
					"return": map[string]interface{}{"n": float64(i)},
				})
			}
		}
		f.send(strings.Join(lines, "\n"))

		var gotReplies, gotEvents []map[string]interface{}
		for range wantReplies {
			gotReplies = append(gotReplies, <-q.messageSync)
		}
		for range wantEvents {
			gotEvents = append(gotEvents, q.Message())
		}

		if diff := cmp.Diff(wantReplies, gotReplies); diff != "" {
			rt.Fatalf("replies (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff(wantEvents, gotEvents); diff != "" {
			rt.Fatalf("events (-want +got):\n%s", diff)
		}
	})
}

func FuzzReply(f *testing.F) {
	for _, seed := range []string{
		`{"return":{}}`,
		`{"return":[]}`,
		`{"return":"x"}`,
		`{"return":null}`,
		`{"return":1}`,
		`{"return":{"status":"running"}}`,
		`{"error":{"class":"GenericError","desc":"x"}}`,
		`{"event":"STOP"}`,
		`{}`,
		`null`,
		`[]`,
		`not json`,
		``,
		strings.Repeat(`{}`, 1100),
	} {
		f.Add([]byte(seed))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		// More than 1024 events before the reply would block the reader.
		if len(data) > 4096 {
			return
		}

		for _, c := range calls {
			fk := newFake(t, fakeConfig{handle: func(map[string]interface{}) ([]string, bool) {
				return []string{string(data)}, true
			}})
			q := fk.dial(t)

			_ = c.run(q)
		}
	})
}
