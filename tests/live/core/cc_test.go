// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build live

package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/tests/live/harness"
)

// --- cc_active ---------------------------------------------------------------

// ccClientUUIDs returns the UUIDs of the clients that "cc clients" lists.
func ccClientUUIDs(t *testing.T) map[string]bool {
	t.Helper()
	uuids := map[string]bool{}
	for _, c := range harness.MustTable(t, "cc clients") {
		uuids[c["uuid"]] = true
	}
	return uuids
}

// ccActiveMismatch lists the VMs whose cc_active disagrees with "cc clients".
// It reads the clients before and after "vm info" and skips a VM whose client
// connected or disconnected between the two reads.
func ccActiveMismatch(t *testing.T) []string {
	t.Helper()
	before := ccClientUUIDs(t)
	vms := harness.VMInfo(t)
	after := ccClientUUIDs(t)

	var bad []string
	for name, r := range vms {
		uuid := r["uuid"]
		if before[uuid] != after[uuid] {
			continue
		}
		if want := strconv.FormatBool(before[uuid]); r["cc_active"] != want {
			bad = append(bad, fmt.Sprintf("%v: cc_active=%v, in cc clients: %v", name, r["cc_active"], want))
		}
	}
	sort.Strings(bad)
	return bad
}

// wantCCActiveMatch fails the test when cc_active and "cc clients" disagree
// for longer than a client needs to connect again.
func wantCCActiveMatch(t *testing.T) {
	t.Helper()
	harness.Eventually(t, 20*time.Second, time.Second, func() error {
		if bad := ccActiveMismatch(t); len(bad) > 0 {
			return fmt.Errorf("vm info and cc clients disagree:\n%v", strings.Join(bad, "\n"))
		}
		return nil
	})
}

// testCCActive checks that cc_active is true for exactly the VMs that have a
// connected miniccc client.
func testCCActive(t *testing.T) {
	wantCCActiveMatch(t)

	vms := harness.VMInfo(t)
	for _, r := range harness.MustTable(t, "vm info summary") {
		if full := vms[r["name"]]["cc_active"]; r["cc_active"] != full {
			t.Errorf("%v: vm info summary cc_active=%v, vm info cc_active=%v", r["name"], r["cc_active"], full)
		}
	}

	active := map[string]bool{}
	for _, r := range toRowsMust(t, ".columns name .filter cc_active=true namespace "+harness.Namespace+" vm info") {
		active[r["name"]] = true
	}
	for _, s := range topology {
		if active[s.Name] != s.CC {
			t.Errorf("%v: in .filter cc_active=true: %v, want %v", s.Name, active[s.Name], s.CC)
		}
	}
}

// waitCCConnect waits for the client of vm in "cc clients". The VM must then
// show cc_active=true at once, not after the next pass of the client reaper.
func waitCCConnect(t *testing.T, vm, uuid string, timeout time.Duration) {
	t.Helper()
	harness.Eventually(t, timeout, 500*time.Millisecond, func() error {
		if !ccClientUUIDs(t)[uuid] {
			return fmt.Errorf("%v is not in cc clients", vm)
		}
		return nil
	})

	active := harness.VMInfo(t)[vm]["cc_active"]
	if active != "true" && ccClientUUIDs(t)[uuid] {
		t.Errorf("%v is in cc clients but has cc_active=%v", vm, active)
	}
}

// waitCCGone waits until vm has cc_active=false and no client in "cc clients".
func waitCCGone(t *testing.T, vm, uuid string, timeout time.Duration) {
	t.Helper()
	start := time.Now()
	harness.Eventually(t, timeout, time.Second, func() error {
		if a := harness.VMInfo(t)[vm]["cc_active"]; a != "false" {
			return fmt.Errorf("%v has cc_active=%v after %v", vm, a, time.Since(start).Round(time.Second))
		}
		if ccClientUUIDs(t)[uuid] {
			return fmt.Errorf("%v is still in cc clients", vm)
		}
		return nil
	})
}

// testCCActiveLifecycle follows cc_active on one VM while its client connects,
// stops checking in (the VM is paused), connects again, and disconnects when
// the VM stops.
func testCCActiveLifecycle(t *testing.T) {
	const vm = "host-cc1"

	// a failed launch must not leave a queued VM or a VM config for later phases
	removeVM(t, vm)
	t.Cleanup(func() {
		logRun(t, "ns flush")
		logRun(t, "clear vm config")
	})

	harness.MustRun(t, "vm config clone host-a4")
	harness.MustRun(t, "vm config append live.role=host live.hostname="+vm)
	harness.MustRun(t, "vm launch kvm "+vm)
	harness.MustRun(t, "vm launch")
	harness.MustRun(t, "clear vm config")

	r := harness.VMInfo(t)[vm]
	uuid := r["uuid"]
	if r["state"] != "BUILDING" || r["cc_active"] != "false" {
		t.Errorf("before vm start: state=%v cc_active=%v, want BUILDING and false", r["state"], r["cc_active"])
	}

	harness.MustRun(t, "vm start "+vm)
	waitCCConnect(t, vm, uuid, 3*time.Minute)
	harness.CCEventually(t, vm, "true", time.Minute)

	// a paused guest sends no heartbeat, so the server drops its client
	harness.MustRun(t, "vm stop "+vm)
	start := time.Now()
	waitCCGone(t, vm, uuid, 2*time.Minute)
	t.Logf("the client of the paused VM expired after %v", time.Since(start).Round(time.Second))
	if s := harness.VMInfo(t)[vm]["state"]; s != "PAUSED" {
		t.Errorf("state = %v, want PAUSED", s)
	}

	harness.MustRun(t, "vm start "+vm)
	waitCCConnect(t, vm, uuid, 2*time.Minute)
	harness.CCEventually(t, vm, "true", time.Minute)

	harness.MustRun(t, "vm kill "+vm)
	harness.Eventually(t, 30*time.Second, time.Second, func() error {
		if s := harness.VMInfo(t)[vm]["state"]; s != "QUIT" {
			return fmt.Errorf("state = %v", s)
		}
		return nil
	})
	waitCCGone(t, vm, uuid, 15*time.Second)
	wantCCActiveMatch(t)

	harness.MustRun(t, "vm flush "+vm)
	if _, ok := harness.VMInfo(t)[vm]; ok {
		t.Errorf("%v still present after vm flush", vm)
	}
}

// --- cc clients, filters, and commands ----------------------------------------

// listFields splits the "[a b c]" form that cc uses for lists.
func listFields(s string) []string {
	return strings.Fields(strings.Trim(strings.TrimSpace(s), "[]"))
}

func hasFold(list []string, want string) bool {
	for _, v := range list {
		if strings.EqualFold(v, want) {
			return true
		}
	}
	return false
}

func sameNames(got, want []string) bool {
	got, want = append([]string(nil), got...), append([]string(nil), want...)
	sort.Strings(got)
	sort.Strings(want)
	return strings.Join(got, ",") == strings.Join(want, ",")
}

// testCCClientInfo checks what each client reports about its guest against
// what minimega knows about the VM.
func testCCClientInfo(t *testing.T) {
	// clients report their addresses with the next heartbeat
	harness.Eventually(t, time.Minute, time.Second, func() error {
		vms := harness.VMInfo(t)
		clients := map[string]harness.Row{}
		for _, c := range harness.MustTable(t, "cc clients") {
			clients[c["uuid"]] = c
		}

		var bad []string
		for _, s := range ccVMs() {
			r := vms[s.Name]
			c, ok := clients[r["uuid"]]
			if !ok {
				bad = append(bad, s.Name+": no client")
				continue
			}
			if c["hostname"] != s.hostname() {
				bad = append(bad, fmt.Sprintf("%v: hostname %q, want %q", s.Name, c["hostname"], s.hostname()))
			}
			for _, ip := range harness.List(r["ip"]) {
				if !hasFold(listFields(c["ip"]), ip) {
					bad = append(bad, fmt.Sprintf("%v: client IPs %v lack %v", s.Name, c["ip"], ip))
				}
			}
			for _, mac := range harness.List(r["mac"]) {
				if !hasFold(listFields(c["mac"]), mac) {
					bad = append(bad, fmt.Sprintf("%v: client MACs %v lack %v", s.Name, c["mac"], mac))
				}
			}
		}
		if len(bad) > 0 {
			return fmt.Errorf("cc clients: %v", strings.Join(bad, "; "))
		}
		return nil
	})
}

// ccCommandRows returns the "cc commands" rows by command ID.
func ccCommandRows(t *testing.T) map[int]harness.Row {
	t.Helper()
	rows := map[int]harness.Row{}
	for _, r := range harness.MustTable(t, "cc commands") {
		id, err := strconv.Atoi(r["id"])
		if err != nil {
			t.Fatalf("cc commands id %q: %v", r["id"], err)
		}
		rows[id] = r
	}
	return rows
}

// wantIssued fails unless cc command id went to exactly want clients. A
// filter that matches too many clients then fails before their responses arrive.
func wantIssued(t *testing.T, id, want int) {
	t.Helper()
	if r := ccCommandRows(t)[id]; r["issued"] != strconv.Itoa(want) {
		t.Errorf("command %d (filter %v) issued %v times, want %d", id, r["filter"], r["issued"], want)
	}
}

// testCCFilters checks which clients each kind of cc filter selects.
func testCCFilters(t *testing.T) {
	var liveHost, lanB, lanD []string
	for _, s := range ccVMs() {
		if s.hostname() == "live-host" {
			liveHost = append(liveHost, s.Name)
		}
		if s.Tags["lan"] == "b" {
			lanB = append(lanB, s.Name)
		}
		for _, ip := range s.IPs {
			if strings.HasPrefix(ip, "10.10.4.") {
				lanD = append(lanD, s.Name)
			}
		}
	}

	cases := []struct {
		filter string
		want   []string
	}{
		{"uuid=" + strings.ToUpper(d5UUID), []string{"host-d5"}},
		{"hostname=host-b3", []string{"host-b3"}},
		{"hostname=live-host", liveHost},
		{"ip=10.10.3.11", []string{"host-c1"}},
		{"ip=10.10.4.0/24", lanD},
		{"mac=00:1f:53:00:02:14", []string{"host-b4"}},
		{"os=linux arch=amd64 lan=b", lanB},
		// a "vm info" column
		{"vcpus=2", []string{"host-b3"}},
		{"tag=lan:e", []string{"host-e1"}},
	}

	// command ID to the number of clients that the filter selects
	counts := map[int]int{}

	_, none := harness.CCRun(t, "hostname=no-such-host", "exec true", 0, time.Minute)
	counts[none] = 0

	for _, c := range cases {
		res, id := harness.CCRun(t, c.filter, "exec true", len(c.want), 2*time.Minute)
		counts[id] = len(c.want)
		if got := harness.Keys(res); !sameNames(got, c.want) {
			t.Errorf("cc filter %v reached %v, want %v", c.filter, got, c.want)
		}
	}

	// the later commands went to every client, so each count is final
	rows := ccCommandRows(t)
	for id, want := range counts {
		r := rows[id]
		if r["responses"] != strconv.Itoa(want) || r["issued"] != strconv.Itoa(want) {
			t.Errorf("command %d (filter %v): %v responses, issued %v times, want %d for both", id, r["filter"], r["responses"], r["issued"], want)
		}
	}
}

// testCCCommands checks the "cc commands" table and the commands that use a
// prefix: cc prefix, cc filter, cc responses, and cc delete.
func testCCCommands(t *testing.T) {
	_, id := harness.CCRun(t, "name=host-b1", "exec echo cc-commands-check", 1, time.Minute)
	_, bg := harness.CCRun(t, "name=host-b1", "background true", 1, time.Minute)
	_, once := harness.CCRun(t, "name=host-b1", "exec-once true", 1, time.Minute)

	rows := ccCommandRows(t)
	r := rows[id]
	if !strings.Contains(r["command"], "echo cc-commands-check") || r["responses"] != "1" || r["issued"] != "1" {
		t.Errorf("cc commands row %d: %v", id, r)
	}
	if r["filter"] != "name=host-b1" {
		t.Errorf("command %d filter = %q, want name=host-b1", id, r["filter"])
	}
	if !strings.HasPrefix(r["prefix"], "live") {
		t.Errorf("command %d prefix = %q, want the prefix that the test set", id, r["prefix"])
	}
	for cid, want := range map[int][2]string{id: {"false", "false"}, bg: {"true", "false"}, once: {"false", "true"}} {
		if got := [2]string{rows[cid]["background"], rows[cid]["once"]}; got != want {
			t.Errorf("command %d: background, once = %v, want %v", cid, got, want)
		}
	}

	// prefix and filter are namespace state that later cc commands use
	const prefix = "live-pfx"
	t.Cleanup(func() {
		logRun(t, "clear cc prefix")
		logRun(t, "clear cc filter")
	})

	harness.MustRun(t, "cc prefix "+prefix)
	if p := strings.TrimSpace(harness.MustText(t, "cc prefix")); p != prefix {
		t.Errorf("cc prefix = %q, want %q", p, prefix)
	}
	harness.MustRun(t, "cc filter name=host-b2 os=linux")
	if f := harness.MustTable(t, "cc filter"); len(f) != 1 || f[0]["os"] != "linux" || !strings.Contains(f[0]["tags"], `"name":"host-b2"`) {
		t.Errorf("cc filter = %v, want os linux and tag name host-b2", f)
	}
	harness.MustRun(t, "cc exec echo pfx-one")
	harness.MustRun(t, "cc exec echo pfx-two")

	harness.MustRun(t, "clear cc prefix")
	if p := strings.TrimSpace(harness.MustText(t, "cc prefix")); p != "" {
		t.Errorf("cc prefix after clear = %q", p)
	}
	harness.MustRun(t, "clear cc filter")
	if _, err := harness.Run("cc filter nokey"); err == nil {
		t.Errorf("cc filter accepted a filter with no value")
	}
	if f := harness.MustTable(t, "cc filter"); len(f) != 0 {
		t.Errorf("cc filter after clear = %v", f)
	}

	var ids []int
	harness.Eventually(t, time.Minute, time.Second, func() error {
		ids = ids[:0]
		for cid, r := range ccCommandRows(t) {
			if r["prefix"] != prefix {
				continue
			}
			if r["responses"] != "1" {
				return fmt.Errorf("command %d has %v responses, want 1 (from host-b2)", cid, r["responses"])
			}
			ids = append(ids, cid)
		}
		if len(ids) != 2 {
			return fmt.Errorf("%d commands with prefix %v, want 2", len(ids), prefix)
		}
		return nil
	})

	out := harness.MustText(t, "cc responses "+prefix)
	if !strings.Contains(out, "pfx-one") || !strings.Contains(out, "pfx-two") || !strings.Contains(out, "/stdout:") {
		t.Errorf("cc responses %v = %q, want both outputs with their file names", prefix, out)
	}
	raw := harness.MustText(t, "cc responses "+prefix+" raw")
	if !strings.Contains(raw, "pfx-one") || !strings.Contains(raw, "pfx-two") || strings.Contains(raw, "stdout:") {
		t.Errorf("cc responses %v raw = %q, want both outputs and no file names", prefix, raw)
	}

	harness.MustRun(t, "cc delete response "+prefix)
	for _, cid := range ids {
		if _, err := harness.Run(fmt.Sprintf("cc responses %d", cid)); err == nil {
			t.Errorf("cc delete response %v left the responses of command %d", prefix, cid)
		}
		dir := filepath.Join(harness.MMFiles, harness.Namespace, "miniccc_responses", strconv.Itoa(cid))
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("cc delete response %v left %v: %v", prefix, dir, err)
		}
	}
	// the responses of other commands stay
	if out := harness.MustText(t, fmt.Sprintf("cc responses %d", id)); !strings.Contains(out, "cc-commands-check") {
		t.Errorf("cc delete response %v removed the responses of command %d: %q", prefix, id, out)
	}

	harness.MustRun(t, "cc delete command "+prefix)
	rows = ccCommandRows(t)
	for cid, r := range rows {
		if r["prefix"] == prefix {
			t.Errorf("cc delete command %v left command %d", prefix, cid)
		}
	}
	if _, ok := rows[id]; !ok {
		t.Errorf("cc delete command %v removed command %d, which has another prefix", prefix, id)
	}
	for _, cmd := range []string{"cc delete command " + prefix, "cc delete response " + prefix, "cc delete command 999999"} {
		if _, err := harness.Run(cmd); err == nil {
			t.Errorf("%v: want an error, there is nothing to delete", cmd)
		}
	}

	harness.MustRun(t, fmt.Sprintf("cc delete command %d", id))
	if _, ok := ccCommandRows(t)[id]; ok {
		t.Errorf("cc delete command %d left the command", id)
	}
}

// testCCExecDetails checks what cc records for a command: both output
// streams, the exit code, a command that does not exist, and a long output.
func testCCExecDetails(t *testing.T) {
	res, id := harness.CCRun(t, "name=host-b2", `exec sh -c "echo out; echo err >&2; exit 4"`, 1, time.Minute)
	if r := res["host-b2"]; r.Stdout != "out\n" || r.Stderr != "err\n" || r.ExitCode != 4 {
		t.Errorf("response = %+v, want stdout out, stderr err, exit code 4", r)
	}

	uuid := harness.VMInfo(t)["host-b2"]["uuid"]
	if code := strings.TrimSpace(harness.MustText(t, fmt.Sprintf("cc exitcode %d %v", id, uuid))); code != "4" {
		t.Errorf("cc exitcode by UUID = %q, want 4", code)
	}
	if _, err := harness.Run(fmt.Sprintf("cc exitcode %d no-such-vm", id)); err == nil {
		t.Errorf("cc exitcode gave no error for an unknown client")
	}

	res, _ = harness.CCRun(t, "name=host-b2", "exec live-no-such-command", 1, time.Minute)
	if r := res["host-b2"]; r.ExitCode != -1 || r.Stderr == "" || r.Stdout != "" {
		t.Errorf("missing command: response = %+v, want exit code -1 and an error on stderr", r)
	}

	// a long output travels in one response
	const size = 300000
	out := harness.CCOK(t, "host-b2", fmt.Sprintf("head -c %d /dev/zero | tr -c x x", size))
	if len(out) != size || strings.Count(out, "x") != size {
		t.Errorf("long output: got %d bytes with %d x, want %d of each", len(out), strings.Count(out, "x"), size)
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// testCCFileTransfer sends and receives files that need several parts
// (ron.PART_SIZE is 100 KiB) and checks their content and permissions.
func testCCFileTransfer(t *testing.T) {
	const vm = "host-c4"
	const size = 350 << 10

	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i*31 + i>>8)
	}
	src, _ := harness.Artifact(t, "big-send.bin")
	if err := os.WriteFile(src, data, 0640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(src, 0640); err != nil {
		t.Fatal(err)
	}

	name := harness.Namespace + "/artifacts/big-send.bin"
	harness.CCRun(t, "name="+vm, "send "+name, 1, 2*time.Minute)
	guest := "/tmp/miniccc/files/" + name
	got := strings.Fields(harness.CCOK(t, vm, fmt.Sprintf("sha256sum < %v && wc -c < %v && stat -c %%a %v && test ! -e %v.partial", guest, guest, guest, guest)))
	if want := []string{sha256Hex(data), "-", strconv.Itoa(size), "640"}; strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("file in the guest: sha256, size, mode = %v, want %v", got, want)
	}

	sum := strings.Fields(harness.CCOK(t, vm, fmt.Sprintf("head -c %d /dev/urandom > /tmp/big-recv.bin && chmod 600 /tmp/big-recv.bin && sha256sum < /tmp/big-recv.bin", size)))
	if len(sum) == 0 {
		t.Fatalf("no sha256sum output from %v", vm)
	}
	_, id := harness.CCRun(t, "name="+vm, "recv /tmp/big-recv.bin", 1, 2*time.Minute)
	uuid := harness.VMInfo(t)[vm]["uuid"]
	path := filepath.Join(harness.MMFiles, harness.Namespace, "miniccc_responses", strconv.Itoa(id), uuid, "tmp", "big-recv.bin")
	harness.Eventually(t, time.Minute, time.Second, func() error {
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if len(b) != size || sha256Hex(b) != sum[0] {
			return fmt.Errorf("received %d bytes with sha256 %v, want %d bytes with %v", len(b), sha256Hex(b), size, sum[0])
		}
		return nil
	})
	if fi, err := os.Stat(path); err != nil {
		t.Errorf("received file: %v", err)
	} else if fi.Mode().Perm() != 0600 {
		t.Errorf("received file mode = %v, want 0600", fi.Mode().Perm())
	}
	if _, err := os.Stat(path + ".partial"); !os.IsNotExist(err) {
		t.Errorf("%v.partial remains after the transfer: %v", path, err)
	}
}

// testCCGuestTags checks a tag that the guest sets with "miniccc -tag": it
// shows in vm tag and vm info, and cc filter can select on it.
func testCCGuestTags(t *testing.T) {
	const vm, key, value = "host-b1", "live-guest-tag", "from-host-b1"

	harness.CCOK(t, vm, fmt.Sprintf("miniccc -tag %v %v", key, value))

	// the tag travels with the next heartbeat of the client
	harness.Eventually(t, time.Minute, time.Second, func() error {
		rows := harness.MustTable(t, fmt.Sprintf("vm tag %v %v", vm, key))
		if len(rows) != 1 || rows[0]["value"] != value {
			return fmt.Errorf("vm tag %v %v = %v, want %v", vm, key, rows, value)
		}
		return nil
	})

	tagsOf := func() map[string]string {
		var tags map[string]string
		if err := json.Unmarshal([]byte(harness.VMInfo(t)[vm]["tags"]), &tags); err != nil {
			t.Fatalf("vm info tags: %v", err)
		}
		return tags
	}
	if tags := tagsOf(); tags[key] != value {
		t.Errorf("vm info tags = %v, want %v=%v", tags, key, value)
	}

	all := map[string]string{}
	for _, r := range harness.MustTable(t, "vm tag "+vm) {
		all[r["tag"]] = r["value"]
	}
	if all[key] != value || all["topology"] != "live" || all["lan"] != "b" {
		t.Errorf("vm tag %v = %v, want the guest tag and the tags from topology.mm", vm, all)
	}

	res, id := harness.CCRun(t, key+"="+value, "exec hostname", 1, time.Minute)
	wantIssued(t, id, 1)
	if got := harness.Keys(res); !sameNames(got, []string{vm}) {
		t.Errorf("cc filter %v=%v reached %v, want %v", key, value, got, vm)
	}

	harness.MustRun(t, fmt.Sprintf("clear vm tag %v %v", vm, key))
	tags := tagsOf()
	if _, ok := tags[key]; ok || tags["lan"] != "b" {
		t.Errorf("tags after clear vm tag %v %v = %v, want only that tag removed", vm, key, tags)
	}
}

// testCCTunnel forwards a port of the minimega host through the client of
// host-c1 to the web server that topology.mm started on that guest.
func testCCTunnel(t *testing.T) {
	const vm, port = "host-c1", "28080"

	list := func() []harness.Row { return harness.MustTable(t, "cc tunnel list "+vm) }
	get := func() (string, error) {
		return harness.InContainer(t, "timeout", "10", "bash", "-c",
			`exec 3<>/dev/tcp/127.0.0.1/`+port+` && printf 'GET / HTTP/1.0\r\n\r\n' >&3 && head -1 <&3`)
	}

	for _, cmd := range []string{"cc tunnel no-such-vm " + port + " 127.0.0.1 80", "cc tunnel " + vm + " notaport 127.0.0.1 80"} {
		if _, err := harness.Run(cmd); err == nil {
			t.Errorf("%v: want an error", cmd)
		}
	}

	harness.MustRun(t, fmt.Sprintf("cc tunnel %v %v 127.0.0.1 80", vm, port))
	t.Cleanup(func() {
		for _, r := range list() {
			logRun(t, fmt.Sprintf("cc tunnel close %v %v", vm, r["id"]))
		}
	})

	rows := list()
	if len(rows) != 1 || rows[0]["vm"] != vm || rows[0]["src port"] != port || rows[0]["dst"] != "127.0.0.1" || rows[0]["dst port"] != "80" {
		t.Fatalf("cc tunnel list %v = %v, want one tunnel from %v to 127.0.0.1:80", vm, rows, port)
	}

	harness.Eventually(t, time.Minute, time.Second, func() error {
		out, err := get()
		if err != nil || !strings.HasPrefix(out, "HTTP/1.") {
			return fmt.Errorf("http through the tunnel: %v: %q", err, out)
		}
		return nil
	})

	harness.MustRun(t, fmt.Sprintf("cc tunnel close %v %v", vm, rows[0]["id"]))
	if rows := list(); len(rows) != 0 {
		t.Errorf("cc tunnel list %v after close = %v", vm, rows)
	}
	if out, err := get(); err == nil {
		t.Errorf("port %v still answers after cc tunnel close: %q", port, out)
	}
}

// testCCAgentRestart kills the miniccc agent in one VM. The supervisor in the
// guest must start the agent again, and minimega must see the restart count.
func testCCAgentRestart(t *testing.T) {
	const vm, prefix = "host-d2", "agent-restart"
	uuid := harness.VMInfo(t)[vm]["uuid"]

	restarts := func() string {
		rows := harness.MustTable(t, fmt.Sprintf("vm tag %v miniccc_restarts", vm))
		if len(rows) != 1 {
			return ""
		}
		return rows[0]["value"]
	}
	waitRestarts := func(want string, timeout time.Duration) {
		harness.Eventually(t, timeout, 2*time.Second, func() error {
			if got := restarts(); got != want {
				return fmt.Errorf("%v: miniccc_restarts = %q, want %q", vm, got, want)
			}
			return nil
		})
	}

	waitRestarts("0", time.Minute)
	supervisor := harness.CCOK(t, vm, "cat /tmp/miniccc/miniccc.pid")

	// exec-once, so the restarted agent does not get the kill again
	harness.MustRun(t, "cc filter name="+vm)
	harness.MustRun(t, "cc prefix "+prefix)
	harness.MustRun(t, `cc exec-once sh -c "kill -9 $(cat /tmp/miniccc/miniccc-agent.pid)"`)
	harness.MustRun(t, "clear cc prefix")
	harness.MustRun(t, "clear cc filter")
	t.Cleanup(func() { harness.Run("cc delete command " + prefix) })

	// Over serial, minimega answers the new agent only after it expires the
	// old client (about 1 minute), and the agent retries its dial every 15 s.
	waitRestarts("1", 3*time.Minute)
	waitCCConnect(t, vm, uuid, time.Minute)

	if got := harness.CCOK(t, vm, "cat /tmp/miniccc/miniccc.pid"); got != supervisor {
		t.Errorf("%v: supervisor PID changed from %q to %q, want the same supervisor", vm, supervisor, got)
	}
}
