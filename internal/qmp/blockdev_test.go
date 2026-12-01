// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package qmp

import (
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// exchange is one request that the fake QMP server expects and its reply. An
// empty reply closes the connection.
type exchange struct {
	execute string
	args    map[string]interface{}
	reply   string
}

// fakeScriptQMP accepts one connection, completes the QMP handshake, and answers
// the requests in script. It sends the result on the returned channel.
func fakeScriptQMP(t *testing.T, script []exchange) (string, <-chan error) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "qmp")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })

	done := make(chan error, 1)
	go func() {
		done <- serveScriptQMP(l, script)
	}()

	return path, done
}

func serveScriptQMP(l net.Listener, script []exchange) error {
	conn, err := l.Accept()
	if err != nil {
		return err
	}
	defer conn.Close()

	dec := json.NewDecoder(conn)
	if _, err := fmt.Fprintln(conn, `{"QMP":{"version":{"qemu":{"micro":0,"minor":2,"major":6}},"capabilities":[]}}`); err != nil {
		return err
	}

	script = append([]exchange{{execute: "qmp_capabilities", reply: `{"return":{}}`}}, script...)
	for i, x := range script {
		var req map[string]interface{}
		if err := dec.Decode(&req); err != nil {
			return err
		}
		if req["execute"] != x.execute {
			return fmt.Errorf("got %v, want %v", req["execute"], x.execute)
		}
		if x.args != nil && !reflect.DeepEqual(req["arguments"], x.args) {
			return fmt.Errorf("%v: got arguments %v, want %v", x.execute, req["arguments"], x.args)
		}
		if x.reply == "" {
			return nil
		}
		// after the handshake, an event before the reply must not be taken as
		// the reply
		if i > 0 {
			if _, err := fmt.Fprintln(conn, `{"event":"JOB_STATUS_CHANGE","data":{"id":"x","status":"running"}}`); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintln(conn, x.reply); err != nil {
			return err
		}
	}

	return nil
}

func dialScriptQMP(t *testing.T, script []exchange) (*Conn, <-chan error) {
	t.Helper()

	path, done := fakeScriptQMP(t, script)
	q, err := Dial(path)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { q.conn.Close() })

	return &q, done
}

func TestBlockdevBackupCommands(t *testing.T) {
	ok := `{"return":{}}`
	options := map[string]interface{}{
		"node-name": "mmsave1",
		"driver":    "qcow2",
		"file":      map[string]interface{}{"driver": "file", "filename": "/f/saved/a.hdd"},
	}

	q, done := dialScriptQMP(t, []exchange{
		{"blockdev-add", options, ok},
		{"blockdev-backup", map[string]interface{}{
			"job-id": "mmsave1", "device": "ide0-hd0", "target": "mmsave1",
			"sync": "top", "auto-dismiss": false,
		}, ok},
		{"query-jobs", nil, `{"return":[{"id":"mmsave1","type":"backup","status":"concluded","current-progress":1,"total-progress":1,"error":"No space left on device"}]}`},
		{"job-dismiss", map[string]interface{}{"id": "mmsave1"}, ok},
		{"blockdev-del", map[string]interface{}{"node-name": "mmsave1"}, ok},
	})

	if err := q.BlockdevAdd(options); err != nil {
		t.Errorf("BlockdevAdd: %v", err)
	}
	if err := q.BlockdevBackup("mmsave1", "ide0-hd0", "mmsave1", "top"); err != nil {
		t.Errorf("BlockdevBackup: %v", err)
	}
	jobs, err := q.QueryJobs()
	if err != nil {
		t.Errorf("QueryJobs: %v", err)
	} else if len(jobs) != 1 || jobs[0].(map[string]interface{})["error"] != "No space left on device" {
		t.Errorf("QueryJobs = %v", jobs)
	}
	if err := q.JobDismiss("mmsave1"); err != nil {
		t.Errorf("JobDismiss: %v", err)
	}
	if err := q.BlockdevDel("mmsave1"); err != nil {
		t.Errorf("BlockdevDel: %v", err)
	}

	if err := <-done; err != nil {
		t.Fatalf("fake server: %v", err)
	}
}

func TestExecuteErrors(t *testing.T) {
	tests := []struct {
		name    string
		reply   string
		wantErr string
	}{
		{
			name:    "qmp error",
			reply:   `{"error":{"class":"GenericError","desc":"Node 'mmsave1' is busy: block device is in use by block job: backup"}}`,
			wantErr: "blockdev-del: Node 'mmsave1' is busy",
		},
		{
			name:    "error not a map",
			reply:   `{"error":"boom"}`,
			wantErr: "blockdev-del: boom",
		},
		{
			name:    "no return",
			reply:   `{"id":"x"}`,
			wantErr: "blockdev-del: reply has no return",
		},
		{
			name:    "connection closed",
			wantErr: "blockdev-del: qmp connection closed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q, done := dialScriptQMP(t, []exchange{{"blockdev-del", nil, tt.reply}})

			err := q.BlockdevDel("mmsave1")
			if serr := <-done; serr != nil {
				t.Fatalf("fake server: %v", serr)
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("BlockdevDel error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestQueryJobsClosed(t *testing.T) {
	q, done := dialScriptQMP(t, []exchange{{"query-jobs", nil, ""}})

	if jobs, err := q.QueryJobs(); err == nil {
		t.Errorf("QueryJobs = %v, want an error", jobs)
	}
	if err := <-done; err != nil {
		t.Fatalf("fake server: %v", err)
	}
}

func TestQueryJobsNotAList(t *testing.T) {
	q, done := dialScriptQMP(t, []exchange{{"query-jobs", nil, `{"return":{}}`}})

	if jobs, err := q.QueryJobs(); err == nil || !strings.Contains(err.Error(), "unexpected reply") {
		t.Errorf("QueryJobs = %v, %v, want an unexpected reply error", jobs, err)
	}
	if err := <-done; err != nil {
		t.Fatalf("fake server: %v", err)
	}
}
