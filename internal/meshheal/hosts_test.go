package meshheal

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func names(l *List) []string {
	var out []string
	for _, h := range l.Snapshot() {
		out = append(out, h.SSHName+":"+h.Source)
	}
	return out
}

func TestExpectAndClear(t *testing.T) {
	var l List
	l.Expect([]string{"a", " b ", "", "a"})
	if got, want := names(&l), []string{"a:expect", "b:expect"}; !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
	l.Clear()
	if len(l.Snapshot()) != 0 {
		t.Fatal("not cleared")
	}
}

func TestRecordDeploy(t *testing.T) {
	var l List
	l.Expect([]string{"a"})
	flags := []string{"-base=/x"}
	l.RecordDeploy([]string{"a", "b", " "}, flags)
	flags[0] = "changed" // the list keeps its own copy
	got := l.Snapshot()
	if len(got) != 2 {
		t.Fatal(got)
	}
	for _, h := range got {
		if h.Source != SourceDeploy || !reflect.DeepEqual(h.Flags, []string{"-base=/x"}) {
			t.Fatal(h)
		}
	}
	// Redeploy: newest flags win.
	l.RecordDeploy([]string{"a"}, []string{"-base=/y"})
	if l.Snapshot()[0].Flags[0] != "-base=/y" {
		t.Fatal("flags not updated")
	}
}

func TestExpectKeepsDeployHost(t *testing.T) {
	var l List
	l.RecordDeploy([]string{"a"}, []string{"-x"})
	l.Expect([]string{"a"})
	h := l.Snapshot()[0]
	if h.Source != SourceDeploy || len(h.Flags) != 1 {
		t.Fatal(h)
	}
}

func TestMapMesh(t *testing.T) {
	cases := []struct {
		ssh, mesh string
		want      string
	}{
		{"n1", "n1", "n1"},
		{"n1.lab.example.com", "n1", "n1"},
		{"n1", "n1.lab.example.com", "n1.lab.example.com"},
		{"N1", "n1", "n1"},
		{"10.0.0.1", "10", ""}, // an IP is not cut at the dot
		{"10.0.0.1", "10.0.0.1", "10.0.0.1"},
		{"n1", "n10", ""},
		{"n1", "m1", ""},
	}
	for _, c := range cases {
		var l List
		l.Expect([]string{c.ssh})
		un := l.MapMesh([]string{"zzz", c.mesh})
		h := l.Snapshot()[0]
		if h.MeshName != c.want {
			t.Errorf("%s vs %s: mesh name %q, want %q", c.ssh, c.mesh, h.MeshName, c.want)
		}
		if (c.want == "") != (len(un) == 1) {
			t.Errorf("%s vs %s: unmapped = %v", c.ssh, c.mesh, un)
		}
	}
}

func TestMapMeshKeepsExisting(t *testing.T) {
	var l List
	l.Expect([]string{"a", "b"})
	l.MapMesh([]string{"a"})
	un := l.MapMesh([]string{"other"})
	hs := l.Snapshot()
	if hs[0].MeshName != "a" || !reflect.DeepEqual(un, []string{"b"}) {
		t.Fatal(hs, un)
	}
}

func TestSetters(t *testing.T) {
	var l List
	l.Expect([]string{"a"})
	ns := []string{"x"}
	if !l.SetPaused("a", true) || !l.SetVMCount("a", 4) || !l.SetNamespaces("a", ns) {
		t.Fatal("setter failed")
	}
	ns[0] = "changed"
	if l.SetPaused("zz", true) || l.SetVMCount("zz", 1) || l.SetNamespaces("zz", nil) {
		t.Fatal("setter on unknown host")
	}
	h := l.Snapshot()[0]
	if !h.Paused || h.VMCount != 4 || h.Namespaces[0] != "x" {
		t.Fatal(h)
	}
	// Snapshot is a copy.
	h.Namespaces[0] = "z"
	if l.Snapshot()[0].Namespaces[0] != "x" {
		t.Fatal("snapshot shares memory")
	}
}

func TestRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "heal.json")
	var l List
	l.RecordDeploy([]string{"a.example"}, []string{"-base=/tmp/minimega", "-recover=false"})
	l.Expect([]string{"b"})
	l.MapMesh([]string{"a"})
	l.SetVMCount("a.example", 2)
	l.SetNamespaces("a.example", []string{"ns1", "ns2"})
	l.SetPaused("b", true)
	hs := l.Snapshot()
	hs[0].RelaunchOptIn = true
	l.hosts = hs

	if err := l.Save(path); err != nil {
		t.Fatal(err)
	}
	var m List
	m.Expect([]string{"stale"})
	if err := m.Load(path); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(l.Snapshot(), m.Snapshot()) {
		t.Fatalf("%+v != %+v", l.Snapshot(), m.Snapshot())
	}
}

func TestLoadMissing(t *testing.T) {
	var l List
	l.Expect([]string{"a"})
	if err := l.Load(filepath.Join(t.TempDir(), "none.json")); err != nil {
		t.Fatal(err)
	}
	if len(l.Snapshot()) != 0 {
		t.Fatal("missing file gave hosts")
	}
}

func TestLoadBad(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.json")
	os.WriteFile(bad, []byte("{nope"), 0o600)
	var l List
	l.Expect([]string{"a"})
	if err := l.Load(bad); err == nil {
		t.Fatal("no error for bad json")
	}
	if len(l.Snapshot()) != 1 {
		t.Fatal("bad file changed the list")
	}
	if err := l.Load(dir); err == nil { // a directory: read error
		t.Fatal("no error for a directory")
	}
}

func TestSaveAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "heal.json")
	var l List
	l.Expect([]string{"a"})
	if err := l.Save(path); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatal(st, err)
	}
	// No temp file is left, and the old file stays whole while a save fails.
	l.Expect([]string{"b"})
	if err := l.Save(path); err != nil {
		t.Fatal(err)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Fatal("temp file left", ents)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), `"b"`) {
		t.Fatal(string(data))
	}

	// Target is a directory: rename fails, temp file is cleaned, nothing else changes.
	bad := filepath.Join(dir, "d")
	os.Mkdir(bad, 0o755)
	os.WriteFile(filepath.Join(bad, "x"), nil, 0o600)
	if err := l.Save(bad); err == nil {
		t.Fatal("save over a directory worked")
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 2 {
		t.Fatal("temp file left after failure", ents)
	}
	// Parent is a file: MkdirAll fails.
	if err := l.Save(filepath.Join(path, "x", "heal.json")); err == nil {
		t.Fatal("save under a file worked")
	}
}

func TestSaveRestoresPerm(t *testing.T) {
	// An old file with a loose mode is replaced by a 0600 one.
	path := filepath.Join(t.TempDir(), "heal.json")
	os.WriteFile(path, []byte("{}"), 0o644)
	var l List
	if err := l.Save(path); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Fatal(st.Mode())
	}
}

func TestListConcurrent(t *testing.T) {
	var l List
	path := filepath.Join(t.TempDir(), "h.json")
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 30; j++ {
				l.Expect([]string{"a", "b"})
				l.MapMesh([]string{"a"})
				l.SetPaused("a", j%2 == 0)
				l.Snapshot()
				l.Save(path)
				l.Load(path)
			}
		}()
	}
	wg.Wait()
}

func TestRejectBadNames(t *testing.T) {
	var l List
	rej := l.Expect([]string{"a", "-oProxyCommand=x", "b c", "ok"})
	if !reflect.DeepEqual(rej, []string{"-oProxyCommand=x", "b c"}) {
		t.Fatal(rej)
	}
	rej = l.RecordDeploy([]string{"-x", "d", "e\tf"}, nil)
	if !reflect.DeepEqual(rej, []string{"-x", "e\tf"}) {
		t.Fatal(rej)
	}
	if got := names(&l); !reflect.DeepEqual(got, []string{"a:expect", "ok:expect", "d:deploy"}) {
		t.Fatal(got)
	}
	for _, s := range []string{"", "-a", "a b", "a\nb"} {
		if ValidName(s) {
			t.Errorf("ValidName(%q)", s)
		}
	}
	if !ValidName("root") || !ValidName("a-b.c") {
		t.Error("good name refused")
	}
}

func TestMapMeshOneHostPerMeshName(t *testing.T) {
	var l List
	l.Expect([]string{"node1.a.com", "node1.b.com", "10.0.0.1", "zz"})
	un := l.MapMesh([]string{"node1.a.com", "10.0.0.2"})
	if !reflect.DeepEqual(un, []string{"node1.b.com", "10.0.0.1", "zz"}) {
		t.Fatal(un)
	}
	hs := l.Snapshot()
	if hs[0].MeshName != "node1.a.com" || hs[0].Reason != "" {
		t.Errorf("%+v", hs[0])
	}
	if hs[1].MeshName != "" || hs[1].Reason != "mesh name node1.a.com is used by node1.a.com" {
		t.Errorf("%+v", hs[1])
	}
	if hs[2].Reason != "ip address, no name to match" {
		t.Errorf("%+v", hs[2])
	}
	if hs[3].Reason != "no mesh node matches" {
		t.Errorf("%+v", hs[3])
	}

	// A mesh name that an earlier mapping holds is not given again, and a
	// later map clears the reason.
	var m List
	m.Expect([]string{"n1.x", "n1.y"})
	m.update("n1.x", func(h *Host) { h.MeshName = "n1.x" })
	m.MapMesh([]string{"n1.x"})
	m.MapMesh([]string{"n1.x", "n1.y"})
	hs = m.Snapshot()
	if hs[1].MeshName != "n1.y" || hs[1].Reason != "" {
		t.Errorf("%+v", hs[1])
	}
}

func TestSaveSerialAndOrdered(t *testing.T) {
	var l List
	l.Expect([]string{"a"})
	path := filepath.Join(t.TempDir(), "h.json")
	if err := l.Save(path); err != nil {
		t.Fatal(err)
	}
	// Save into a path whose directory is gone fails at the dir step.
	if err := l.Save(filepath.Join(path, "x", "h.json")); err == nil {
		t.Fatal("no error")
	}
	l.Expect([]string{"b"})
	if err := l.Save(path); err != nil {
		t.Fatal(err)
	}
	var m List
	if err := m.Load(path); err != nil || len(m.Snapshot()) != 2 {
		t.Fatal(err, m.Snapshot())
	}
}

func TestSaveSyncsFileAndDir(t *testing.T) {
	var synced []string
	old := syncFile
	syncFile = func(f *os.File) error { synced = append(synced, f.Name()); return old(f) }
	defer func() { syncFile = old }()

	dir := t.TempDir()
	var l List
	l.Expect([]string{"a"})
	if err := l.Save(filepath.Join(dir, "h.json")); err != nil {
		t.Fatal(err)
	}
	if len(synced) != 2 || !strings.HasPrefix(synced[0], filepath.Join(dir, "h.json.tmp")) || synced[1] != dir {
		t.Fatal(synced)
	}

	syncFile = func(f *os.File) error { return os.ErrInvalid }
	if err := l.Save(filepath.Join(dir, "h.json")); err == nil {
		t.Fatal("sync error lost")
	}
}
