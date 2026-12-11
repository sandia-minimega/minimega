// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package qmp

import (
	"encoding/json"
	"testing"

	"github.com/google/go-cmp/cmp"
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
		{"Start error", start, `{"execute":"cont"}`, errorReply, nil, "could not start VM"},
		{"Stop", stop, `{"execute":"stop"}`, okReply, nil, ""},
		{"Stop error", stop, `{"execute":"stop"}`, errorReply, nil, "could not stop VM"},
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
