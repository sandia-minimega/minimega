// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/qmp"
)

// queryBlockReply has the form of a QEMU 10.0 query-block reply for a VM with
// an empty CD-ROM drive and two disks.
const queryBlockReply = `[
 {"device":"ide1-cd0","locked":false,"removable":true,"tray_open":false,"type":"unknown","qdev":"/machine/unattached/device[23]"},
 {"device":"ide0-hd1","locked":false,"removable":false,"type":"unknown","io-status":"ok",
  "inserted":{"file":"/b/13/disk-0.qcow2","node-name":"#block345","ro":false,"drv":"qcow2",
   "backing_file":"../files/base.qcow2","backing_file_depth":1,"encrypted":false,"detect_zeroes":"off",
   "image":{"filename":"/b/13/disk-0.qcow2","format":"qcow2","virtual-size":4194304,"actual-size":1376256,
    "backing-filename":"../files/base.qcow2","full-backing-filename":"/b/13/../files/base.qcow2","backing-filename-format":"qcow2",
    "backing-image":{"filename":"/b/13/../files/base.qcow2","format":"qcow2","virtual-size":4194304,"actual-size":2424832}}}},
 {"device":"virtio0","locked":false,"removable":false,"type":"unknown",
  "inserted":{"file":"/b/13/disk-1.qcow2","node-name":"#block512","ro":false,"drv":"qcow2","backing_file_depth":0,
   "image":{"filename":"/b/13/disk-1.qcow2","format":"qcow2","virtual-size":1073741824,"actual-size":200704}}},
 {"device":"virtio1","locked":false,"removable":false,"type":"unknown",
  "inserted":{"file":"/b/files/shared.img","ro":false,"drv":"raw","backing_file_depth":0,
   "image":{"filename":"/b/files/shared.img","format":"raw","virtual-size":1048576}}}
]`

func TestSaveDevices(t *testing.T) {
	var r []interface{}
	if err := json.Unmarshal([]byte(queryBlockReply), &r); err != nil {
		t.Fatal(err)
	}

	got, err := saveDevices(r, "/b/13")
	if err != nil {
		t.Fatal(err)
	}

	want := []saveDevice{
		{Device: "ide0-hd1", Format: "qcow2", VirtualSize: 4194304, Backing: "/b/13/../files/base.qcow2", BackingFormat: "qcow2"},
		{Device: "virtio0", Format: "qcow2", VirtualSize: 1073741824},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("saveDevices = %+v, want %+v", got, want)
	}
}

func TestSaveDevicesInvalid(t *testing.T) {
	cases := map[string]string{
		"no device name":      `[{"inserted":{"file":"/b/13/d.qcow2","image":{"format":"qcow2","virtual-size":1}}}]`,
		"no image":            `[{"device":"d","inserted":{"file":"/b/13/d.qcow2"}}]`,
		"no format":           `[{"device":"d","inserted":{"file":"/b/13/d.qcow2","image":{"virtual-size":1}}}]`,
		"size not a number":   `[{"device":"d","inserted":{"file":"/b/13/d.qcow2","image":{"format":"qcow2","virtual-size":"1"}}}]`,
		"image not an object": `[{"device":"d","inserted":{"file":"/b/13/d.qcow2","image":[]}}]`,
		"backing no format":   `[{"device":"d","inserted":{"file":"/b/13/d.qcow2","image":{"format":"qcow2","virtual-size":1,"backing-image":{"filename":"/b/x"}}}}]`,
		"backing no name":     `[{"device":"d","inserted":{"file":"/b/13/d.qcow2","image":{"format":"qcow2","virtual-size":1,"backing-image":{"format":"qcow2"}}}}]`,
	}

	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			var r []interface{}
			if err := json.Unmarshal([]byte(reply), &r); err != nil {
				t.Fatal(err)
			}
			if got, err := saveDevices(r, "/b/13"); err == nil {
				t.Errorf("saveDevices = %+v, want an error", got)
			}
		})
	}

	// entries of other types and devices outside the instance directory do not
	// matter
	var r []interface{}
	if err := json.Unmarshal([]byte(`["x", 1, {"device":"d"}, {"device":"d","inserted":"x"},
		{"device":"d","inserted":{"file":"/b/14/d.qcow2"}}]`), &r); err != nil {
		t.Fatal(err)
	}
	if got, err := saveDevices(r, "/b/13"); err != nil || len(got) != 0 {
		t.Errorf("saveDevices = %+v, %v, want no devices", got, err)
	}
}

// fakeJob is one query-jobs reply for the job of the save.
type fakeJob struct {
	status, err string
	// gone leaves the job out of the reply
	gone bool
}

// fakeSaver records the QMP calls of a save and answers them.
type fakeSaver struct {
	calls []string

	// jobs are the query-jobs replies in order; the last one repeats
	jobs []fakeJob

	addErr, delErr, backupErr, queryErr, dismissErr error

	node    string
	options map[string]interface{}
	job     string
	device  string
	sync    string
}

func (f *fakeSaver) BlockdevAdd(options map[string]interface{}) error {
	f.calls = append(f.calls, "blockdev-add")
	f.options = options
	f.node, _ = options["node-name"].(string)
	return f.addErr
}

func (f *fakeSaver) BlockdevDel(node string) error {
	f.calls = append(f.calls, "blockdev-del "+node)
	return f.delErr
}

func (f *fakeSaver) BlockdevBackup(id, device, target, sync string) error {
	f.calls = append(f.calls, "blockdev-backup "+target)
	f.job, f.device, f.sync = id, device, sync
	return f.backupErr
}

func (f *fakeSaver) QueryJobs() ([]interface{}, error) {
	f.calls = append(f.calls, "query-jobs")
	if f.queryErr != nil {
		return nil, f.queryErr
	}

	j := f.jobs[0]
	if len(f.jobs) > 1 {
		f.jobs = f.jobs[1:]
	}

	jobs := []interface{}{
		map[string]interface{}{"id": "other", "type": "commit", "status": "concluded", "error": "other job"},
	}
	if !j.gone {
		job := map[string]interface{}{"id": f.job, "type": "backup", "status": j.status}
		if j.err != "" {
			job["error"] = j.err
		}
		jobs = append(jobs, job)
	}

	return jobs, nil
}

func (f *fakeSaver) JobDismiss(id string) error {
	f.calls = append(f.calls, "job-dismiss "+id)
	return f.dismissErr
}

// fakeTarget makes saveDisk create an empty target file in place of qemu-img.
func fakeTarget(t *testing.T, err error) {
	t.Helper()

	oldCreate, oldPoll := saveTargetCreate, saveJobPoll
	t.Cleanup(func() {
		saveTargetCreate, saveJobPoll = oldCreate, oldPoll
	})

	saveJobPoll = time.Millisecond
	saveTargetCreate = func(_ saveDevice, target string) error {
		if err != nil {
			return err
		}
		return os.WriteFile(target, nil, 0o644)
	}
}

func TestSaveDisk(t *testing.T) {
	top := saveDevice{Device: "ide0-hd1", Format: "qcow2", VirtualSize: 1 << 20, Backing: "/b/13/../files/x.qcow2", BackingFormat: "qcow2"}
	full := saveDevice{Device: "virtio0", Format: "qcow2", VirtualSize: 1 << 20}

	cases := []struct {
		name string
		dev  saveDevice
		f    fakeSaver
		// calls without the node name
		wantCalls []string
		wantErr   string
	}{
		{
			name:      "top",
			dev:       top,
			f:         fakeSaver{jobs: []fakeJob{{status: "created"}, {status: "running"}, {status: "pending"}, {status: "concluded"}}},
			wantCalls: []string{"blockdev-add", "blockdev-backup", "query-jobs", "query-jobs", "query-jobs", "query-jobs", "job-dismiss", "blockdev-del"},
		},
		{
			name:      "full",
			dev:       full,
			f:         fakeSaver{jobs: []fakeJob{{status: "concluded"}}},
			wantCalls: []string{"blockdev-add", "blockdev-backup", "query-jobs", "job-dismiss", "blockdev-del"},
		},
		{
			name:      "job fails",
			dev:       top,
			f:         fakeSaver{jobs: []fakeJob{{status: "running"}, {status: "aborting"}, {status: "concluded", err: "No space left on device"}}},
			wantCalls: []string{"blockdev-add", "blockdev-backup", "query-jobs", "query-jobs", "query-jobs", "job-dismiss", "blockdev-del"},
			wantErr:   "No space left on device",
		},
		{
			name:      "job fails and dismiss fails",
			dev:       top,
			f:         fakeSaver{jobs: []fakeJob{{status: "concluded", err: "Input/output error"}}, dismissErr: errors.New("dismiss")},
			wantCalls: []string{"blockdev-add", "blockdev-backup", "query-jobs", "job-dismiss", "blockdev-del"},
			wantErr:   "Input/output error",
		},
		{
			name:      "QEMU exits",
			dev:       top,
			f:         fakeSaver{queryErr: errors.New("query-jobs: qmp connection closed"), delErr: errors.New("closed")},
			wantCalls: []string{"blockdev-add", "blockdev-backup", "query-jobs", "blockdev-del"},
			wantErr:   "qmp connection closed",
		},
		{
			name:      "job gone",
			dev:       top,
			f:         fakeSaver{jobs: []fakeJob{{status: "running"}, {gone: true}}},
			wantCalls: []string{"blockdev-add", "blockdev-backup", "query-jobs", "query-jobs", "blockdev-del"},
			wantErr:   "not found",
		},
		{
			name:      "dismiss fails",
			dev:       top,
			f:         fakeSaver{jobs: []fakeJob{{status: "concluded"}}, dismissErr: errors.New("job-dismiss: no job")},
			wantCalls: []string{"blockdev-add", "blockdev-backup", "query-jobs", "job-dismiss", "blockdev-del"},
			wantErr:   "job-dismiss: no job",
		},
		{
			name:      "backup fails",
			dev:       top,
			f:         fakeSaver{backupErr: errors.New("blockdev-backup: device not found")},
			wantCalls: []string{"blockdev-add", "blockdev-backup", "blockdev-del"},
			wantErr:   "device not found",
		},
		{
			name:      "add fails",
			dev:       top,
			f:         fakeSaver{addErr: errors.New("blockdev-add: duplicate node")},
			wantCalls: []string{"blockdev-add"},
			wantErr:   "duplicate node",
		},
		{
			name:      "del fails",
			dev:       top,
			f:         fakeSaver{jobs: []fakeJob{{status: "concluded"}}, delErr: errors.New("blockdev-del: node is busy")},
			wantCalls: []string{"blockdev-add", "blockdev-backup", "query-jobs", "job-dismiss", "blockdev-del"},
			wantErr:   "node is busy",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fakeTarget(t, nil)
			target := filepath.Join(t.TempDir(), "c2.hdd")
			f := c.f

			err := saveDisk(&f, c.dev, target)
			if c.wantErr == "" && err != nil {
				t.Fatalf("saveDisk: %v", err)
			}
			if c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Fatalf("saveDisk error = %v, want %q", err, c.wantErr)
			}

			var calls []string
			for _, call := range f.calls {
				if i := strings.IndexByte(call, ' '); i >= 0 {
					if call[i+1:] != f.node {
						t.Errorf("call %q, want node or job %q", call, f.node)
					}
					call = call[:i]
				}
				calls = append(calls, call)
			}
			if !reflect.DeepEqual(calls, c.wantCalls) {
				t.Errorf("calls = %q, want %q", calls, c.wantCalls)
			}

			_, statErr := os.Stat(target)
			if c.wantErr == "" && statErr != nil {
				t.Errorf("target: %v", statErr)
			}
			if c.wantErr != "" && !os.IsNotExist(statErr) {
				t.Errorf("target of a failed save: %v, want removed", statErr)
			}

			wantOptions := map[string]interface{}{
				"node-name":     f.node,
				"driver":        "qcow2",
				"file":          map[string]interface{}{"driver": "file", "filename": target},
				"discard":       "unmap",
				"detect-zeroes": "unmap",
			}
			if !strings.HasPrefix(f.node, "mmsave") || !reflect.DeepEqual(f.options, wantOptions) {
				t.Errorf("blockdev-add options = %v, want %v", f.options, wantOptions)
			}

			if f.job != "" {
				wantSync := "top"
				if c.dev.Backing == "" {
					wantSync = "full"
				}
				if f.job != f.node || f.device != c.dev.Device || f.sync != wantSync {
					t.Errorf("blockdev-backup %v %v %v, want %v %v %v", f.job, f.device, f.sync, f.node, c.dev.Device, wantSync)
				}
			}
		})
	}
}

// TestSaveDiskCreateFails shows that a save that cannot create the target
// does not remove a file of the same name.
func TestSaveDiskCreateFails(t *testing.T) {
	fakeTarget(t, errors.New("qemu-img: Failed to get \"write\" lock"))
	target := filepath.Join(t.TempDir(), "c2.hdd")
	if err := os.WriteFile(target, []byte("in use"), 0o644); err != nil {
		t.Fatal(err)
	}

	var f fakeSaver
	if err := saveDisk(&f, saveDevice{Device: "ide0-hd1", Format: "qcow2"}, target); err == nil || !strings.Contains(err.Error(), "lock") {
		t.Errorf("saveDisk error = %v, want the create error", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %q, want none", f.calls)
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != "in use" {
		t.Errorf("target = %q, %v, want it unchanged", b, err)
	}
}

// TestSaveDiskNames shows that two saves use different node and job names.
func TestSaveDiskNames(t *testing.T) {
	fakeTarget(t, nil)
	dir := t.TempDir()

	var nodes []string
	for i := 0; i < 2; i++ {
		f := fakeSaver{jobs: []fakeJob{{status: "concluded"}}}
		if err := saveDisk(&f, saveDevice{Device: "ide0-hd1", Format: "qcow2"}, filepath.Join(dir, fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
		nodes = append(nodes, f.node)
	}
	if nodes[0] == nodes[1] {
		t.Errorf("node names %q are the same", nodes)
	}
}

// TestSaveDiskQEMU runs the save of a paused QEMU with the drive arguments of
// minimega, then checks the saved disk with qemu-img.
func TestSaveDiskQEMU(t *testing.T) {
	for _, p := range []string{"qemu-system-x86_64", "qemu-img", "qemu-io"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skipf("%v not found", p)
		}
	}

	oldPoll := saveJobPoll
	t.Cleanup(func() { saveJobPoll = oldPoll })
	saveJobPoll = 10 * time.Millisecond

	t.Run("top", func(t *testing.T) {
		base, instance, overlay := saveLayout(t, true)
		q := startSaveQEMU(t, overlay, "")
		saved := filepath.Join(base, "files", "saved", "c2.hdd")
		expected := filepath.Join(base, "expected.raw")
		qemuImg(t, "convert", "-U", "-O", "raw", overlay, expected)

		dev := querySaveDevice(t, q, instance)
		if dev.Backing != instance+"/../files/base.qcow2" || dev.BackingFormat != "qcow2" {
			t.Errorf("device %+v, want the backing file through the instance directory", dev)
		}
		if err := saveDisk(q, dev, saved); err != nil {
			t.Fatal(err)
		}
		checkSaveQEMU(t, q)

		// only the data of the overlay is in the saved disk
		out, err := exec.Command("qemu-img", "map", "--output=json", "-U", saved).Output()
		if err != nil {
			t.Fatal(err)
		}
		var m []struct {
			Start, Length, Depth int64
			Data                 bool
		}
		if err := json.Unmarshal(out, &m); err != nil {
			t.Fatal(err)
		}
		var top [][2]int64
		for _, e := range m {
			if e.Depth == 0 && e.Data {
				top = append(top, [2]int64{e.Start, e.Length})
			}
		}
		if want := [][2]int64{{512 << 10, 1 << 20}}; !reflect.DeepEqual(top, want) {
			t.Errorf("data in the saved disk = %v, want %v", top, want)
		}

		// "vm flush" removes the instance directory
		if err := os.RemoveAll(instance); err != nil {
			t.Fatal(err)
		}
		info, err := diskInfo(saved)
		if err != nil {
			t.Fatal(err)
		}
		if info.BackingFile != "../base.qcow2" {
			t.Errorf("backing file = %q, want %q", info.BackingFile, "../base.qcow2")
		}
		if out, err := exec.Command("qemu-img", "compare", "-U", "-F", "raw", saved, expected).CombinedOutput(); err != nil {
			t.Errorf("saved disk is not the same as the overlay: %v\n%s", err, out)
		}
	})

	t.Run("full", func(t *testing.T) {
		base, instance, overlay := saveLayout(t, false)
		q := startSaveQEMU(t, overlay, "")
		saved := filepath.Join(base, "files", "saved", "c2.hdd")

		dev := querySaveDevice(t, q, instance)
		if dev.Backing != "" {
			t.Errorf("device %+v, want no backing file", dev)
		}
		if err := saveDisk(q, dev, saved); err != nil {
			t.Fatal(err)
		}
		checkSaveQEMU(t, q)

		if out, err := exec.Command("qemu-img", "compare", "-U", saved, overlay).CombinedOutput(); err != nil {
			t.Errorf("saved disk is not the same as the overlay: %v\n%s", err, out)
		}
	})

	t.Run("job fails", func(t *testing.T) {
		base, instance, overlay := saveLayout(t, true)
		qemuImg(t, "resize", overlay, "16M")
		qemuIO(t, overlay, "write -P 0x62 0 8M")
		// QEMU cannot write past 4096 blocks of 512 or 1024 bytes in a file
		q := startSaveQEMU(t, overlay, "trap '' XFSZ; ulimit -f 4096;")
		saved := filepath.Join(base, "files", "saved", "c2.hdd")

		err := saveDisk(q, querySaveDevice(t, q, instance), saved)
		if err == nil || !strings.Contains(err.Error(), "File too large") {
			t.Fatalf("saveDisk error = %v, want File too large", err)
		}
		if _, err := os.Stat(saved); !os.IsNotExist(err) {
			t.Errorf("saved disk of a failed save: %v, want removed", err)
		}
		checkSaveQEMU(t, q)
	})
}

// saveLayout makes "<base>/files/base.qcow2" and the VM overlay
// "<base>/13/disk-0.qcow2" on it with other data. With backing false, the
// overlay has no backing file.
func saveLayout(t *testing.T, backing bool) (string, string, string) {
	t.Helper()
	setDiskFlags(t, false)

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	instance := filepath.Join(base, "13")
	for _, d := range []string{instance, filepath.Join(base, "files", "saved")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	overlay := filepath.Join(instance, "disk-0.qcow2")
	if !backing {
		qemuImg(t, "create", "-f", "qcow2", overlay, "4M")
		qemuIO(t, overlay, "write -P 0x41 0 1M", "write -P 0x43 3M 512k")
		return base, instance, overlay
	}

	data := filepath.Join(base, "files", "base.qcow2")
	qemuImg(t, "create", "-f", "qcow2", data, "4M")
	qemuIO(t, data, "write -P 0x41 0 1M", "write -P 0x42 2M 1M")
	if err := diskSnapshot(data, overlay); err != nil {
		t.Fatal(err)
	}
	// data over the base, then a zero cluster and zero bytes over base data
	qemuIO(t, overlay, "write -P 0x61 512k 1M", "write -z 2M 64k", "write -P 0 2304k 64k")

	return base, instance, overlay
}

// startSaveQEMU starts a paused QEMU with overlay as a minimega disk and
// returns its QMP connection. prefix is shell code to run before QEMU.
func startSaveQEMU(t *testing.T, overlay, prefix string) *qmp.Conn {
	t.Helper()

	sock := filepath.Join(t.TempDir(), "qmp")
	args := []string{
		"-S", "-display", "none", "-machine", "pc", "-accel", "tcg", "-net", "none",
		"-qmp", "unix:" + sock + ",server=on,wait=off",
		"-drive", "media=cdrom",
		"-drive", fmt.Sprintf("file=%v,media=disk,if=%v,cache=%v", overlay, DefaultKVMDiskInterface, DefaultKVMDiskCacheSnapshotTrue),
	}
	cmd := exec.Command("sh", append([]string{"-c", prefix + ` exec qemu-system-x86_64 "$@"`, "qemu"}, args...)...)
	stderr, err := os.Create(sock + ".log")
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
		if t.Failed() {
			out, _ := os.ReadFile(sock + ".log")
			t.Logf("qemu stderr: %s", out)
		}
	})

	for i := 0; ; i++ {
		q, err := qmp.Dial(sock)
		if err == nil {
			return &q
		}
		if i == 100 {
			t.Fatalf("qmp: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func querySaveDevice(t *testing.T, q *qmp.Conn, instance string) saveDevice {
	t.Helper()

	r, err := q.QueryBlock()
	if err != nil {
		t.Fatal(err)
	}
	devs, err := saveDevices(r, instance)
	if err != nil {
		t.Fatal(err)
	}
	if len(devs) != 1 {
		t.Fatalf("saveDevices = %+v, want one device", devs)
	}

	return devs[0]
}

// checkSaveQEMU fails when a save left a job or a block node in QEMU.
func checkSaveQEMU(t *testing.T, q *qmp.Conn) {
	t.Helper()

	if jobs, err := q.QueryJobs(); err != nil || len(jobs) != 0 {
		t.Errorf("jobs after the save = %v, %v, want none", jobs, err)
	}
	out, err := q.Raw(`{"execute":"query-named-block-nodes"}`)
	if err != nil || strings.Contains(out, "mmsave") {
		t.Errorf("block nodes after the save = %v, %v, want no mmsave node", out, err)
	}
}

func qemuIO(t *testing.T, image string, cmds ...string) {
	t.Helper()

	args := []string{}
	for _, c := range cmds {
		args = append(args, "-c", c)
	}
	if out, err := exec.Command("qemu-io", append(args, image)...).CombinedOutput(); err != nil {
		t.Fatalf("qemu-io %v: %v\n%s", cmds, err, out)
	}
}
