package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/meshheal"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// fakeHeal is a healer with a fake clock, mesh, dial and relaunch.
type fakeHeal struct {
	*healer
	mu         sync.Mutex
	clock      time.Time
	mesh       []string
	dials      []string
	relaunches []string
	dialErr    error
	kind       meshheal.ResultKind
	relErr     error
	file       string
	logs       *bytes.Buffer
	answers    map[string]map[string]string // query -> host -> response
	sendErr    error
	queries    []string
	nsHave     map[string][]string // mesh name -> namespaces on the head
	nsAdded    map[string][]string
	nsWarn     []string
}

func newFake(t *testing.T) *fakeHeal {
	f := &fakeHeal{healer: newHealer(), clock: time.Unix(1000, 0), kind: meshheal.RelaunchOK, logs: &bytes.Buffer{}}
	f.file = filepath.Join(t.TempDir(), "sub", "heal.json")
	f.now = func() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.clock }
	f.meshNames = func() []string { f.mu.Lock(); defer f.mu.Unlock(); return append([]string(nil), f.mesh...) }
	f.dial = func(h string) error { f.mu.Lock(); defer f.mu.Unlock(); f.dials = append(f.dials, h); return f.dialErr }
	f.relaunch = func(ctx context.Context, h meshheal.Host, user string, sudo bool) (meshheal.ResultKind, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.relaunches = append(f.relaunches, h.SSHName+"/"+user)
		return f.kind, f.relErr
	}
	f.path = func() string { return f.file }
	f.send = func(q string, hosts []string, d time.Duration) (map[string]string, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.queries = append(f.queries, q+" "+strings.Join(hosts, ","))
		if f.sendErr != nil {
			return nil, f.sendErr
		}
		out := map[string]string{}
		for h, r := range f.answers[q] {
			out[h] = r
		}
		return out, nil
	}
	f.nsOf = func(m string) []string { f.mu.Lock(); defer f.mu.Unlock(); return f.nsHave[m] }
	f.nsAdd = func(m string, names []string) []string {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.nsAdded == nil {
			f.nsAdded = map[string][]string{}
		}
		f.nsAdded[m] = names
		return f.nsWarn
	}
	log.AddLogger("healtest", f.logs, log.INFO, false)
	t.Cleanup(func() {
		f.off()
		f.wg.Wait()
		log.DelLogger("healtest")
	})
	return f
}

func (f *fakeHeal) advance(d time.Duration) {
	f.mu.Lock()
	f.clock = f.clock.Add(d)
	f.mu.Unlock()
}

// step moves the clock, ticks and waits for the actions.
func (f *fakeHeal) step(d time.Duration) {
	f.advance(d)
	f.tick()
	f.wg.Wait()
}

func (f *fakeHeal) state(host string) meshheal.State {
	for _, r := range f.m.Status() {
		if r.Host == host {
			return r.State
		}
	}
	return ""
}

func TestHealLoopBringsHostBack(t *testing.T) {
	f := newFake(t)
	f.mesh = []string{"head", "n1"}
	if err := f.expect([]string{"n1"}); err != nil {
		t.Fatal(err)
	}
	f.step(0)
	if f.state("n1") != meshheal.StateOK {
		t.Fatal(f.state("n1"))
	}

	f.mesh = []string{"head"}
	f.step(10 * time.Second)
	f.step(10 * time.Second)
	if len(f.dials) != 0 {
		t.Fatal("dial inside the grace time")
	}
	f.step(30 * time.Second)
	if !reflect.DeepEqual(f.dials, []string{"n1"}) {
		t.Fatalf("dials %v", f.dials)
	}
	if !strings.Contains(f.logs.String(), "heal: dial n1 ok") || !strings.Contains(f.logs.String(), "heal: host n1 missing 40s") {
		t.Error(f.logs.String())
	}

	// the dial did not help: relaunch after the dial wait, then dial again
	f.user, f.sudo = "bob", true
	f.step(15 * time.Second)
	if !reflect.DeepEqual(f.relaunches, []string{"n1/bob"}) {
		t.Fatalf("relaunches %v", f.relaunches)
	}
	f.step(0)
	if len(f.dials) != 2 {
		t.Fatalf("no dial after the relaunch: %v", f.dials)
	}

	f.mesh = []string{"head", "n1"}
	f.step(10 * time.Second)
	if f.state("n1") != meshheal.StateOK || !strings.Contains(f.logs.String(), "heal: n1 back after") {
		t.Error(f.state("n1"), f.logs.String())
	}
}

func TestHealDialErrorAndAlive(t *testing.T) {
	f := newFake(t)
	f.dialErr = errors.New("refused")
	f.kind = meshheal.RelaunchAlive
	f.mesh = []string{"head", "n1"}
	f.expect([]string{"n1"})
	f.step(0)
	f.mesh = []string{"head"}
	f.step(10 * time.Second)
	f.step(30 * time.Second)
	if !strings.Contains(f.logs.String(), "heal: dial n1 err") || strings.Contains(f.logs.String(), "refused") {
		t.Error(f.logs.String())
	}
	f.step(0)
	if f.state("n1") != meshheal.StateUnreachableAlive {
		t.Error(f.state("n1"))
	}
}

func TestHealRelaunchErrorGoesToFailedAndRetry(t *testing.T) {
	f := newFake(t)
	f.kind, f.relErr = meshheal.RelaunchErr, errors.New("ssh down")
	f.mesh = []string{"head", "n1"}
	f.expect([]string{"n1"})
	f.step(0)
	f.mesh = []string{"head"}
	for i := 0; i < 400 && f.state("n1") != meshheal.StateFailed; i++ {
		f.step(20 * time.Second)
	}
	if f.state("n1") != meshheal.StateFailed {
		t.Fatal(f.state("n1"))
	}
	n := len(f.relaunches)
	f.step(time.Hour)
	if len(f.relaunches) != n {
		t.Error("relaunch after failed")
	}
	if !strings.Contains(f.logs.String(), "heal: n1 failed") {
		t.Error(f.logs.String())
	}

	if err := f.retry("n2"); err == nil {
		t.Error("retry of an unknown host")
	}
	if err := f.retry("n1"); err != nil {
		t.Fatal(err)
	}
	if err := f.retry("n1"); err == nil {
		t.Error("second retry works")
	}
	f.step(10 * time.Second)
	if len(f.dials) == 0 || f.state("n1") == meshheal.StateFailed {
		t.Error(f.state("n1"))
	}
}

func TestHealRelaunchHostGone(t *testing.T) {
	f := newFake(t)
	f.mesh = []string{"head", "n1"}
	f.expect([]string{"n1"})
	f.step(0)
	f.mesh = []string{"head"}
	f.step(40 * time.Second)
	f.step(0)
	f.step(15 * time.Second)
	f.list.Clear() // the host leaves the list while the action runs
	f.exec(meshheal.Action{Host: "n1", Kind: meshheal.ActionRelaunch}, "", false)
	if len(f.relaunches) != 0 {
		t.Error(f.relaunches)
	}
}

func TestHealOnOff(t *testing.T) {
	f := newFake(t)
	if err := f.off(); err == nil {
		t.Error("off when off")
	}
	if err := f.start("-bad", false); err == nil {
		t.Error("bad user accepted")
	}
	if err := f.start("alice", true); err != nil {
		t.Fatal(err)
	}
	if f.user != "alice" || !f.sudo {
		t.Error(f.user, f.sudo)
	}
	if err := f.start("", false); err == nil {
		t.Error("second on works")
	}
	if err := f.off(); err != nil {
		t.Fatal(err)
	}
	if err := f.start("", false); err != nil {
		t.Fatal("on after off:", err)
	}
	if f.user != "" || f.sudo {
		t.Error("settings kept", f.user, f.sudo)
	}
}

func TestHealStatusRows(t *testing.T) {
	f := newFake(t)
	f.mesh = []string{"head", "n1"}
	f.expect([]string{"n1", "n2"})
	rows, _ := f.rows()
	if len(rows) != 2 || rows[0].State != "off" || rows[0].Source != meshheal.SourceExpect || rows[1].Host != "n2" {
		t.Fatalf("%+v", rows)
	}
	if err := f.start("", false); err != nil {
		t.Fatal(err)
	}
	f.wg.Wait()
	rows, _ = f.rows()
	if len(rows) != 2 || rows[0].State != meshheal.StateOK || rows[1].State != meshheal.StateUnmapped {
		t.Fatalf("%+v", rows)
	}
}

func TestHealFileLoadSaveAndMap(t *testing.T) {
	f := newFake(t)
	f.mesh = []string{"head", "n1.example"}
	f.recordDeploy([]string{"n1", "-x"}, []string{"-base=/b"})
	if _, err := os.Stat(f.file); err == nil {
		t.Fatal("file written, but heal was never used")
	}
	if got := f.list.Snapshot(); len(got) != 1 || got[0].SSHName != "n1" {
		t.Fatal("deploy not kept in memory", got)
	}
	if rows, _ := f.rows(); len(rows) != 1 { // a later command does not read the file again
		t.Fatal("deploy lost", rows)
	}
	if err := f.start("", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.file); err != nil {
		t.Fatal("file not written by on", err)
	}
	os.Remove(f.file)
	f.recordDeploy([]string{"n1"}, []string{"-base=/b"}) // heal is on
	if _, err := os.Stat(f.file); err != nil {
		t.Fatal("file not written", err)
	}
	f.off()
	os.Remove(f.file)
	f.recordDeploy([]string{"n1"}, []string{"-base=/b"}) // off, no file
	if _, err := os.Stat(f.file); err == nil {
		t.Fatal("file written while off")
	}
	f.expect([]string{"n1"}) // a file now exists
	f.recordDeploy([]string{"n1"}, []string{"-base=/b"})
	data0, _ := os.ReadFile(f.file)
	if !strings.Contains(string(data0), "-base=/b") {
		t.Fatal("deploy not saved to an existing file", string(data0))
	}
	f.step(0) // maps n1 to n1.example and saves
	data, _ := os.ReadFile(f.file)
	if !strings.Contains(string(data), "n1.example") || !strings.Contains(string(data), "-base=/b") {
		t.Error(string(data))
	}
	if st, _ := os.Stat(f.file); st.Mode().Perm() != 0o600 {
		t.Error(st.Mode())
	}

	// a new healer reads the file and stays off
	g := newFake(t)
	g.file = f.file
	rows, _ := g.rows()
	if len(rows) != 1 || rows[0].Host != "n1" || rows[0].State != "off" || rows[0].Source != meshheal.SourceDeploy {
		t.Fatalf("%+v", rows)
	}
	if g.stop != nil {
		t.Error("heal on after load")
	}

	// a missing file gives an empty list
	k := newFake(t)
	if rows, err := k.rows(); len(rows) != 0 || err != nil {
		t.Error("rows from a missing file", rows, err)
	}
}

// A file that cannot be read is an error for every command, and nothing
// overwrites it. When the file is fixed, the next command reads it.
func TestHealBadFileIsNeverOverwritten(t *testing.T) {
	f := newFake(t)
	os.MkdirAll(filepath.Dir(f.file), 0o755)
	bad := []byte("{ edited by hand")
	os.WriteFile(f.file, bad, 0o600)
	f.mesh = []string{"head", "n1"}

	fails := map[string]func() error{
		"rows":   func() error { _, err := f.rows(); return err },
		"start":  func() error { return f.start("", false) },
		"expect": func() error { return f.expect([]string{"n1"}) },
		"clear":  f.clear,
		"pause":  func() error { return f.pause("n1", true) },
		"retry":  func() error { return f.retry("n1") },
	}
	for name, fn := range fails {
		if err := fn(); err == nil || !strings.Contains(err.Error(), "cannot read the heal file") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// deploy launch records nothing and writes nothing
	f.recordDeploy([]string{"n1"}, []string{"-x"})
	if len(f.list.Snapshot()) != 0 {
		t.Error("list changed")
	}
	if got, _ := os.ReadFile(f.file); !bytes.Equal(got, bad) {
		t.Errorf("file changed: %q", got)
	}
	if f.isOn() {
		t.Error("heal on")
	}

	os.WriteFile(f.file, []byte(`{"hosts":[{"ssh_name":"n1","source":"expect"}]}`), 0o600)
	if rows, err := f.rows(); err != nil || len(rows) != 1 {
		t.Error(rows, err)
	}
}

func TestHealSaveError(t *testing.T) {
	f := newFake(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "f"), nil, 0o600)
	f.file = filepath.Join(dir, "f", "heal.json") // parent is a file
	if err := f.expect([]string{"n1"}); err == nil {
		t.Error("save error hidden")
	}
	if err := f.clear(); err == nil {
		t.Error("save error hidden")
	}
}

func TestHealExpectErrors(t *testing.T) {
	f := newFake(t)
	err := f.expect([]string{"ok", "-bad"})
	if err == nil || !strings.Contains(err.Error(), "-bad") {
		t.Error(err)
	}
	if len(f.list.Snapshot()) != 1 {
		t.Error(f.list.Snapshot())
	}
	if err := f.clear(); err != nil || len(f.list.Snapshot()) != 0 {
		t.Error(err)
	}
	data, _ := os.ReadFile(f.file)
	if strings.Contains(string(data), "ok") {
		t.Error("clear not saved")
	}
}

func TestHealRaces(t *testing.T) {
	f := newFake(t)
	f.mesh = []string{"head", "n1"}
	f.expect([]string{"n1"})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				f.rows()
				f.start("", false)
				f.expect([]string{"n2"})
				f.tick()
				f.off()
				f.retry("n1")
				f.advance(time.Second)
			}
		}()
	}
	wg.Wait()
}

func TestCLIMeshHeal(t *testing.T) {
	old := theHealer
	f := newFake(t)
	theHealer = f.healer
	defer func() { theHealer = old }()
	f.mesh = []string{"head", "n1"}

	run := func(cmd, source string) *minicli.Response {
		t.Helper()
		c, err := minicli.Compile(cmd)
		if err != nil {
			t.Fatalf("%q: %v", cmd, err)
		}
		c.Source = source
		resp := &minicli.Response{}
		if err := cliMeshHeal(nil, c, resp); err != nil {
			resp.Error = err.Error()
		}
		return resp
	}

	if r := run("mesh heal expect n[1-2]", ""); r.Error != "" {
		t.Fatal(r.Error)
	}
	if r := run("mesh heal on bob sudo", ""); r.Error != "" || f.user != "bob" || !f.sudo {
		t.Fatal(r.Error, f.user, f.sudo)
	}
	f.wg.Wait()
	r := run("mesh heal status", "")
	if r.Error != "" || len(r.Tabular) != 2 || r.Tabular[0][0] != "n1" || r.Tabular[0][1] != "ok" || len(r.Header) != 7 {
		t.Fatalf("%+v", r)
	}
	rows, ok := r.Data.([]meshheal.Row)
	if !ok || len(rows) != 2 || rows[1].State != meshheal.StateUnmapped {
		t.Fatalf("%#v", r.Data)
	}
	if r := run("mesh heal on", ""); r.Error == "" {
		t.Error("second on")
	}
	if r := run("mesh heal retry n1", ""); r.Error == "" {
		t.Error("retry of a host that is not failed")
	}
	if r := run("mesh heal off", ""); r.Error != "" {
		t.Error(r.Error)
	}
	if r := run("mesh heal status", ""); r.Tabular[0][1] != "off" {
		t.Error(r.Tabular)
	}
	if r := run("mesh heal expect clear", ""); r.Error != "" || len(f.list.Snapshot()) != 0 {
		t.Error(r.Error)
	}
	if r := run("mesh heal expect -x", ""); r.Error == "" {
		t.Error("bad host accepted")
	}
	if r := run("mesh heal expect kn[", ""); r.Error == "" {
		t.Error("bad range accepted")
	}
	// local only
	for _, cmd := range []string{"mesh heal on", "mesh heal off", "mesh heal status", "mesh heal expect clear", "mesh heal retry n1", "mesh heal pause n1", "mesh heal resume n1"} {
		if r := run(cmd, SourceMeshage); !strings.Contains(r.Error, "via meshage") {
			t.Errorf("%q: %q", cmd, r.Error)
		}
	}
	if r := (func() *minicli.Response {
		resp := &minicli.Response{}
		err := cliMeshHeal(nil, &minicli.Command{BoolArgs: map[string]bool{}}, resp)
		resp.Error = err.Error()
		return resp
	})(); r.Error == "" {
		t.Error("no sub command")
	}
}

func TestHealTime(t *testing.T) {
	if healTime(time.Time{}) != "" || healTime(time.Unix(0, 0).UTC()) != "1970-01-01T00:00:00Z" {
		t.Error("healTime")
	}
}

func TestHealRecordDeployHook(t *testing.T) {
	old := theHealer
	f := newFake(t)
	theHealer = f.healer
	defer func() { theHealer = old }()
	healRecordDeploy([]string{"a", "b"}, []string{"-x"})
	if len(f.list.Snapshot()) != 2 {
		t.Error(f.list.Snapshot())
	}
}

func TestCLIMeshHealPauseResume(t *testing.T) {
	old := theHealer
	f := newFake(t)
	theHealer = f.healer
	defer func() { theHealer = old }()
	f.mesh = []string{"head", "n1"}
	f.expect([]string{"n1"})

	run := func(cmd string) error {
		c := minicli.MustCompile(cmd)
		return cliMeshHeal(nil, c, &minicli.Response{})
	}
	if err := run("mesh heal pause n1"); err != nil {
		t.Fatal(err)
	}
	if !f.list.Snapshot()[0].Paused {
		t.Error("not paused")
	}
	data, _ := os.ReadFile(f.file)
	if !strings.Contains(string(data), `"paused": true`) {
		t.Error("pause not saved", string(data))
	}
	if err := run("mesh heal pause n9"); err == nil || !strings.Contains(err.Error(), "n9") {
		t.Error(err)
	}
	if err := run("mesh heal resume n1"); err != nil {
		t.Fatal(err)
	}
	if f.list.Snapshot()[0].Paused {
		t.Error("still paused")
	}
	if err := run("mesh heal resume n9"); err == nil {
		t.Error("unknown host")
	}
}

func TestHealPausedHostIsLeftAlone(t *testing.T) {
	f := newFake(t)
	f.mesh = []string{"head", "n1"}
	f.expect([]string{"n1"})
	f.step(0)
	f.pause("n1", true)
	f.mesh = []string{"head"}
	f.step(time.Minute)
	f.step(time.Minute)
	if len(f.dials) != 0 || len(f.relaunches) != 0 || f.state("n1") != meshheal.StatePaused {
		t.Error(f.dials, f.relaunches, f.state("n1"))
	}
	f.pause("n1", false)
	f.step(time.Minute)
	f.step(time.Minute)
	if len(f.dials) == 0 {
		t.Error("no dial after resume")
	}
}

func TestHealOnRefusesWhenOtherHealerAnswers(t *testing.T) {
	f := newFake(t)
	f.answers = map[string]map[string]string{"mesh healer": {"n2": "off", "n3": "on"}}
	err := f.start("", false)
	if err == nil || !strings.Contains(err.Error(), "n3") {
		t.Fatal(err)
	}
	if f.isOn() {
		t.Error("heal is on")
	}
	if len(f.queries) != 1 || f.queries[0] != "mesh healer all" {
		t.Error(f.queries)
	}

	// nobody runs heal
	f.answers = map[string]map[string]string{"mesh healer": {"n2": "off"}}
	if err := f.start("", false); err != nil {
		t.Fatal(err)
	}
	if !f.isOn() {
		t.Error("heal is off")
	}
}

func TestHealOnWarnsWhenProbeFails(t *testing.T) {
	f := newFake(t)
	f.sendErr = errors.New("no answer in time")
	if err := f.start("", false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.logs.String(), "cannot ask the mesh") {
		t.Error(f.logs.String())
	}
}

func TestHealOnChecksBeforeProbe(t *testing.T) {
	f := newFake(t)
	f.start("", false)
	n := len(f.queries)
	if err := f.start("", false); err == nil || len(f.queries) != n {
		t.Error("second on probes the mesh", err)
	}
	f.off()
	if err := f.start("-bad", false); err == nil || len(f.queries) != n {
		t.Error("bad user probes the mesh", err)
	}
}

func TestHealerQueryReportsState(t *testing.T) {
	old := theHealer
	f := newFake(t)
	theHealer = f.healer
	defer func() { theHealer = old }()

	ask := func() string {
		c := minicli.MustCompile("mesh healer")
		c.Source = SourceMeshage // a query must work from meshage
		ch := make(chan minicli.Responses, 1)
		healQueryHandlers[0].Call(c, ch)
		return (<-ch)[0].Response
	}
	if ask() != "off" {
		t.Error("on before start")
	}
	f.start("", false)
	if ask() != "on" {
		t.Error("off after start")
	}
}

func TestVMCountQuery(t *testing.T) {
	c := minicli.MustCompile("mesh vmcount")
	c.Source = SourceMeshage
	ch := make(chan minicli.Responses, 1)
	healQueryHandlers[1].Call(c, ch)
	r := (<-ch)[0]
	if _, err := strconv.Atoi(r.Response); r.Error != "" || err != nil {
		t.Errorf("%+v", r)
	}
}

func TestCountLiveSkipsQuitVMs(t *testing.T) {
	vms := VMs{m: map[int]VM{
		1: &KvmVM{BaseVM: &BaseVM{ID: 1, State: VM_RUNNING}},
		2: &KvmVM{BaseVM: &BaseVM{ID: 2, State: VM_PAUSED}},
		3: &KvmVM{BaseVM: &BaseVM{ID: 3, State: VM_BUILDING}},
		4: &KvmVM{BaseVM: &BaseVM{ID: 4, State: VM_QUIT}},
		5: &KvmVM{BaseVM: &BaseVM{ID: 5, State: VM_ERROR}},
	}}
	if n := vms.countLive(); n != 3 {
		t.Fatalf("countLive = %d, want 3", n)
	}
}

// rejoinFixture has n1 up with 3 VMs stored, then down, then back.
func rejoinFixture(f *fakeHeal) {
	f.mesh = []string{"head", "n1"}
	f.recordDeploy([]string{"n1"}, nil)
	f.list.SetVMCount("n1", 3)
	f.list.SetNamespaces("n1", []string{"a", "b"})
	f.step(0)
	f.mesh = []string{"head"}
	f.step(10 * time.Second)
	f.step(40 * time.Second)
	f.mesh = []string{"head", "n1"}
}

func TestRejoinedEmptyAndRecovery(t *testing.T) {
	f := newFake(t)
	rejoinFixture(f)
	f.answers = map[string]map[string]string{"mesh vmcount": {"n1": "1"}}
	f.step(10 * time.Second)
	if f.state("n1") != meshheal.StateRejoinedEmpty {
		t.Fatal(f.state("n1"))
	}
	if !strings.Contains(f.logs.String(), "heal: n1 back with 1 of 3 VMs") {
		t.Error(f.logs.String())
	}
	if !reflect.DeepEqual(f.nsAdded["n1"], []string{"a", "b"}) {
		t.Error("namespaces not restored", f.nsAdded)
	}
	if got := f.list.Snapshot()[0].VMCount; got != 3 {
		t.Errorf("stored count lowered to %d", got)
	}

	// the count stays low: warning stays, namespaces restored once
	f.nsAdded = nil
	f.step(10 * time.Second)
	if f.state("n1") != meshheal.StateRejoinedEmpty || f.nsAdded != nil {
		t.Error(f.state("n1"), f.nsAdded)
	}

	// VMs come back
	f.answers["mesh vmcount"]["n1"] = "3"
	f.step(10 * time.Second)
	if f.state("n1") != meshheal.StateOK {
		t.Error(f.state("n1"))
	}
}

func TestRejoinFullCountIsOK(t *testing.T) {
	f := newFake(t)
	f.nsWarn = []string{"namespace \"b\" is gone, host not added"}
	rejoinFixture(f)
	f.answers = map[string]map[string]string{"mesh vmcount": {"n1": "4"}}
	f.step(10 * time.Second)
	if f.state("n1") != meshheal.StateOK {
		t.Fatal(f.state("n1"))
	}
	if got := f.list.Snapshot()[0].VMCount; got != 4 {
		t.Errorf("count %d", got)
	}
	if !strings.Contains(f.logs.String(), "n1: namespace") {
		t.Error("no warning", f.logs.String())
	}
	data, _ := os.ReadFile(f.file)
	if !strings.Contains(string(data), `"vm_count": 4`) {
		t.Error("count not saved")
	}
}

func TestRejoinQueryFailureKeepsTrying(t *testing.T) {
	f := newFake(t)
	rejoinFixture(f)
	f.answers = map[string]map[string]string{"mesh vmcount": {"n1": "x"}} // bad text
	f.step(10 * time.Second)
	if f.state("n1") != meshheal.StateOK || f.nsAdded != nil {
		t.Error(f.state("n1"), f.nsAdded)
	}
	f.answers = map[string]map[string]string{"mesh vmcount": {}} // no answer
	f.step(10 * time.Second)
	f.sendErr = errors.New("timeout")
	f.step(10 * time.Second)
	n := len(f.queries)
	f.sendErr = nil
	f.answers = map[string]map[string]string{"mesh vmcount": {"n1": "0"}}
	f.step(10 * time.Second)
	if len(f.queries) != n+1 || f.state("n1") != meshheal.StateRejoinedEmpty {
		t.Error("still unchecked", len(f.queries), n, f.state("n1"))
	}
}

func TestVMCountRefreshStoresCountsAndNamespaces(t *testing.T) {
	f := newFake(t)
	f.answers = map[string]map[string]string{"mesh vmcount": {"n1": "2", "head": "7"}}
	f.nsHave = map[string][]string{"n1": {"x"}}
	f.mesh = []string{"head", "n1"}
	f.recordDeploy([]string{"n1"}, nil)
	f.step(0) // tick 1 reads all hosts
	f.step(0)
	h := f.list.Snapshot()[0]
	if h.VMCount != 2 || !reflect.DeepEqual(h.Namespaces, []string{"x"}) {
		t.Fatalf("%+v", h)
	}
	if len(f.queries) == 0 || f.queries[0] != "mesh vmcount n1" {
		t.Error(f.queries)
	}

	// between full reads nothing is asked of a host that never left
	n := len(f.queries)
	for i := 0; i < healCountEvery-2; i++ {
		f.step(10 * time.Second)
	}
	if len(f.queries) != n {
		t.Errorf("%d extra queries", len(f.queries)-n)
	}
	f.step(10 * time.Second) // next full read
	if len(f.queries) != n+1 {
		t.Errorf("no full read: %v", f.queries)
	}

	// an operator who removes VMs lowers the base
	f.answers["mesh vmcount"]["n1"] = "1"
	for i := 0; i < healCountEvery; i++ {
		f.step(10 * time.Second)
	}
	if f.list.Snapshot()[0].VMCount != 1 {
		t.Error("count not refreshed")
	}
}

func TestVMCountReadSkipsPausedAndAbsent(t *testing.T) {
	f := newFake(t)
	f.mesh = []string{"head", "n1", "n2"}
	f.recordDeploy([]string{"n1", "n2", "n3"}, nil)
	f.pause("n2", true)
	f.step(0)
	if len(f.queries) != 1 || f.queries[0] != "mesh vmcount n1" {
		t.Error(f.queries)
	}
}

func TestVMCountOneQueryAtATime(t *testing.T) {
	f := newFake(t)
	release := make(chan struct{})
	started := make(chan struct{}, 4)
	f.send = func(q string, hosts []string, d time.Duration) (map[string]string, error) {
		started <- struct{}{}
		<-release
		return nil, errors.New("late")
	}
	f.mesh = []string{"head", "n1"}
	f.recordDeploy([]string{"n1"}, nil)
	f.tick()
	<-started
	f.ticks.Store(healCountEvery * 2) // next tick would read all hosts again
	f.tick()
	select {
	case <-started:
		t.Error("second query while one runs")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	f.wg.Wait()
}

func TestHealNamespaces(t *testing.T) {
	ns := &Namespace{Name: "healns", Hosts: map[string]bool{"m1": true}}
	namespaceLock.Lock()
	namespaces["healns"] = ns
	namespaceLock.Unlock()
	defer func() {
		namespaceLock.Lock()
		delete(namespaces, "healns")
		namespaceLock.Unlock()
	}()

	if got := healNamespacesOf("m1"); !reflect.DeepEqual(got, []string{"healns"}) {
		t.Error(got)
	}
	if got := healNamespacesOf("m2"); len(got) != 0 {
		t.Error(got)
	}
	warns := healNamespacesAdd("m2", []string{"healns", "nope"})
	if !ns.Hosts["m2"] || len(warns) != 1 || !strings.Contains(warns[0], `"nope"`) {
		t.Error(ns.Hosts, warns)
	}
	if warns := healNamespacesAdd("m2", []string{"healns"}); len(warns) != 0 {
		t.Error(warns)
	}
}

func TestHealCollect(t *testing.T) {
	in := make(chan minicli.Responses)
	go func() {
		in <- minicli.Responses{{Host: "a", Response: "1"}, {Host: "b", Error: "boom", Response: "2"}}
		in <- minicli.Responses{{Host: "c", Response: "3"}}
		close(in)
	}()
	got, err := healCollect(in, time.Second)
	if err != nil || !reflect.DeepEqual(got, map[string]string{"a": "1", "c": "3"}) {
		t.Error(got, err)
	}

	// no close in time: an error, and the sender is still read
	slow := make(chan minicli.Responses)
	if _, err := healCollect(slow, 20*time.Millisecond); err == nil {
		t.Fatal("no timeout")
	}
	sent := make(chan struct{})
	go func() { slow <- minicli.Responses{{Host: "a"}}; close(sent) }()
	select {
	case <-sent:
	case <-time.After(time.Second):
		t.Error("late sender blocked")
	}
	close(slow)
}

func TestHealMeshQuerySendsAndCollects(t *testing.T) {
	old := healSend
	defer func() { healSend = old }()

	var gotCmd *minicli.Command
	var gotHosts string
	healSend = func(c *minicli.Command, hosts string) (<-chan minicli.Responses, error) {
		gotCmd, gotHosts = c, hosts
		ch := make(chan minicli.Responses, 1)
		ch <- minicli.Responses{{Host: "n1", Response: "on"}}
		close(ch)
		return ch, nil
	}
	got, err := healMeshQuery("mesh healer", []string{"n1", "n2"}, time.Second)
	if err != nil || got["n1"] != "on" {
		t.Fatal(got, err)
	}
	if gotHosts != "n1,n2" || gotCmd.Source != SourceMeshage || gotCmd.Original != "mesh healer" {
		t.Errorf("%q %+v", gotHosts, gotCmd)
	}

	healSend = func(*minicli.Command, string) (<-chan minicli.Responses, error) {
		return nil, errors.New("no mesh")
	}
	if got, err := healMeshQuery("mesh healer", nil, time.Second); err == nil || got != nil {
		t.Error(got, err)
	}
}

func TestHealCollectLeavesNoGoroutine(t *testing.T) {
	before := runtime.NumGoroutine()
	for i := 0; i < 5; i++ {
		slow := make(chan minicli.Responses)
		healCollect(slow, time.Millisecond)
		slow <- minicli.Responses{{Host: "a"}}
		close(slow)
	}
	for i := 0; i < 100 && runtime.NumGoroutine() > before; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before {
		t.Errorf("%d goroutines left", n-before)
	}
}

func TestVMCountSavesOnlyOnChange(t *testing.T) {
	f := newFake(t)
	f.answers = map[string]map[string]string{"mesh vmcount": {"n1": "2"}}
	f.nsHave = map[string][]string{"n1": {"x"}}
	f.mesh = []string{"head", "n1"}
	f.recordDeploy([]string{"n1"}, nil)
	f.step(0)
	os.Remove(f.file)
	f.readCounts([]string{"n1"})
	if _, err := os.Stat(f.file); err == nil {
		t.Error("file written with no change")
	}

	// a change of namespaces alone is saved
	f.nsHave = map[string][]string{"n1": {"x", "y"}}
	f.readCounts([]string{"n1"})
	data, _ := os.ReadFile(f.file)
	if !strings.Contains(string(data), `"y"`) {
		t.Error("namespace change not saved", string(data))
	}
}

func TestRestoreOneNamespace(t *testing.T) {
	f := newFake(t)
	f.nsAdded = nil
	f.restoreNamespaces(meshheal.Host{SSHName: "n1", MeshName: "m1"})
	if f.nsAdded != nil {
		t.Error("restore without namespaces")
	}
	f.restoreNamespaces(meshheal.Host{SSHName: "n1", MeshName: "m1", Namespaces: []string{"a"}})
	if !reflect.DeepEqual(f.nsAdded["m1"], []string{"a"}) {
		t.Error(f.nsAdded)
	}
}

func relaunchAct() meshheal.Action {
	return meshheal.Action{Host: "n1", MeshName: "n1", Kind: meshheal.ActionRelaunch, Seq: 1}
}

// An action that was planned before a pause, a clear or off does nothing.
func TestHealExecSkipsHostThatIsNoLongerWatched(t *testing.T) {
	f := newFake(t)
	f.expect([]string{"n1"})
	f.pause("n1", true)
	f.exec(relaunchAct(), "", false)
	f.exec(meshheal.Action{Host: "n1", MeshName: "n1", Kind: meshheal.ActionDial, Seq: 1}, "", false)
	if len(f.relaunches) != 0 || len(f.dials) != 0 {
		t.Error("acted on a paused host", f.relaunches, f.dials)
	}

	f.pause("n1", false)
	f.exec(relaunchAct(), "", false)
	if len(f.relaunches) != 1 {
		t.Fatal("did not act on a watched host")
	}

	if err := f.off(); err == nil {
		t.Fatal("off before on worked")
	}
	f.exec(relaunchAct(), "", false) // off ran: halted
	if len(f.relaunches) != 1 {
		t.Error("acted after off")
	}
	if err := f.start("", false); err != nil {
		t.Fatal(err)
	}
	f.wg.Wait()
	f.exec(relaunchAct(), "", false) // on again
	if len(f.relaunches) != 2 {
		t.Error("no action after on")
	}
}

// Pause, clear and off end the relaunch that runs.
func TestHealStopsRunningRelaunch(t *testing.T) {
	for name, stop := range map[string]func(f *fakeHeal){
		"pause": func(f *fakeHeal) { f.pause("n1", true) },
		"clear": func(f *fakeHeal) { f.clear() },
		"off":   func(f *fakeHeal) { f.off() },
		"other host": func(f *fakeHeal) {
			f.expect([]string{"n2"})
			f.pause("n2", true)
		},
	} {
		f := newFake(t)
		f.mesh = []string{"head", "n1"}
		f.expect([]string{"n1"})
		if err := f.start("", false); err != nil {
			t.Fatal(err)
		}
		f.wg.Wait()

		running, cancelled := make(chan struct{}), make(chan bool, 1)
		f.relaunch = func(ctx context.Context, h meshheal.Host, user string, sudo bool) (meshheal.ResultKind, error) {
			close(running)
			select {
			case <-ctx.Done():
				cancelled <- true
			case <-time.After(300 * time.Millisecond):
				cancelled <- false
			}
			return meshheal.RelaunchErr, ctx.Err()
		}
		done := make(chan struct{})
		go func() { f.exec(relaunchAct(), "", false); close(done) }()
		<-running
		stop(f)
		want := name != "other host"
		if got := <-cancelled; got != want {
			t.Errorf("%s: cancelled=%v, want %v", name, got, want)
		}
		<-done
		f.mu.Lock()
		f.mu.Unlock()
		f.healer.mu.Lock()
		left := len(f.cancels)
		f.healer.mu.Unlock()
		if left != 0 {
			t.Errorf("%s: %d cancel funcs left", name, left)
		}
	}
}

// The dial uses the mesh name first. The ssh name is the fallback.
func TestHealDialNames(t *testing.T) {
	f := newFake(t)
	var tried []string
	failFor := map[string]bool{}
	f.dial = func(h string) error {
		tried = append(tried, h)
		if failFor[h] {
			return errors.New("no route")
		}
		return nil
	}
	a := meshheal.Action{Host: "alias", MeshName: "real", Kind: meshheal.ActionDial}

	if err := f.dialHost(a); err != nil || !reflect.DeepEqual(tried, []string{"real"}) {
		t.Error(err, tried)
	}
	tried = nil
	failFor["real"] = true
	if err := f.dialHost(a); err != nil || !reflect.DeepEqual(tried, []string{"real", "alias"}) {
		t.Error(err, tried)
	}
	tried = nil
	failFor["alias"] = true
	if err := f.dialHost(a); err == nil || len(tried) != 2 {
		t.Error(err, tried)
	}
	// one name: one dial
	tried = nil
	a.Host = "real"
	if err := f.dialHost(a); err == nil || !reflect.DeepEqual(tried, []string{"real"}) {
		t.Error(err, tried)
	}
}

// After off, the next on starts with new timers: a host that was missing
// before off does not act at once.
func TestHealOffResetsTheMachine(t *testing.T) {
	f := newFake(t)
	f.mesh = []string{"head", "n1"}
	f.expect([]string{"n1"})
	if err := f.start("", false); err != nil {
		t.Fatal(err)
	}
	f.wg.Wait()
	f.mesh = []string{"head"}
	f.step(10 * time.Second)
	f.step(10 * time.Second)
	before := f.m.Status()[0].MissingSince
	if before.IsZero() {
		t.Fatal("not missing")
	}
	f.off()
	if rows := f.m.Status(); len(rows) != 0 {
		t.Fatal("machine kept", rows)
	}

	f.advance(5 * time.Minute) // the grace time of the old timers is long past
	if err := f.start("", false); err != nil {
		t.Fatal(err)
	}
	f.wg.Wait()
	if len(f.dials) != 0 {
		t.Error("acted at once on an old state", f.dials)
	}
	if got := f.m.Status()[0].MissingSince; !got.After(before) {
		t.Errorf("missing since %v, before %v", got, before)
	}
}

func TestDeployOK(t *testing.T) {
	errs := []error{
		hostError{"h2", errors.New("scp failed")},
		errors.New("no host"),
		hostError{"h2", errors.New("again")},
		fmt.Errorf("wrapped: %w", hostError{"h4", errors.New("x")}),
	}
	got := deployOK([]string{"h1", "h2", "h3", "h4"}, errs)
	if !reflect.DeepEqual(got, []string{"h1", "h3"}) {
		t.Error(got)
	}
	if got := deployOK([]string{"a"}, nil); !reflect.DeepEqual(got, []string{"a"}) {
		t.Error(got)
	}
	if e := (hostError{"h", errors.New("boom")}); e.Error() != "boom" {
		t.Error(e)
	}
}

// deploy launch records the hosts that started and skips the hosts that failed.
func TestDeployRecordsOnlyStartedHosts(t *testing.T) {
	var recorded [][]string
	old, oldRun := theHealer, sshRunner
	f := newFake(t)
	theHealer = f.healer
	sshRunner = func(ctx context.Context, args ...string) (string, error) {
		if args[0] == "scp" && strings.Contains(args[len(args)-1], "bad:") {
			return "no route", errors.New("exit 1")
		}
		return "", nil
	}
	defer func() { theHealer, sshRunner = old, oldRun }()
	f.expect([]string{"seed"}) // the file exists, so deploy writes it

	cmd := minicli.MustCompile("deploy launch h1,bad")
	_ = cmd
	hosts := []string{"h1", "bad"}
	errs := deployCopy(hosts, "", "/tmp/x")
	errs2 := deployRun(hosts, "", "/tmp/x", false)
	healRecordDeploy(deployOK(hosts, append(errs, errs2...)), []string{"-x"})
	for _, h := range f.list.Snapshot() {
		recorded = append(recorded, []string{h.SSHName})
	}
	if !reflect.DeepEqual(recorded, [][]string{{"seed"}, {"h1"}}) {
		t.Error(recorded)
	}
}

// healMeshQuery waits at most d, also when the mesh send blocks.
func TestHealMeshQueryBoundedWhenSendBlocks(t *testing.T) {
	old := healSend
	defer func() { healSend = old }()

	release := make(chan struct{})
	reply := make(chan minicli.Responses)
	healSend = func(*minicli.Command, string) (<-chan minicli.Responses, error) {
		<-release // the lock of meshageSend
		return reply, nil
	}
	start := time.Now()
	got, err := healMeshQuery("mesh healer", nil, 30*time.Millisecond)
	if err == nil || got != nil || time.Since(start) > 2*time.Second {
		t.Fatal(got, err, time.Since(start))
	}

	// the late answer is read and dropped: the sender never blocks
	close(release)
	sent := make(chan struct{})
	go func() { reply <- minicli.Responses{{Host: "a", Response: "x"}}; close(reply); close(sent) }()
	select {
	case <-sent:
	case <-time.After(2 * time.Second):
		t.Error("late sender blocked")
	}

	// a send that fails after the time is dropped too
	healSend = func(*minicli.Command, string) (<-chan minicli.Responses, error) {
		time.Sleep(60 * time.Millisecond)
		return nil, errors.New("late")
	}
	if _, err := healMeshQuery("mesh healer", nil, 10*time.Millisecond); err == nil {
		t.Error("no timeout")
	}

	// the wait for the send counts against d: the collect gets what is left
	healSend = func(*minicli.Command, string) (<-chan minicli.Responses, error) {
		time.Sleep(400 * time.Millisecond)
		return make(chan minicli.Responses), nil // never answers
	}
	start = time.Now()
	if _, err := healMeshQuery("mesh healer", nil, 600*time.Millisecond); err == nil || time.Since(start) > 800*time.Millisecond {
		t.Error(err, time.Since(start))
	}
}
