package minilog

import (
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"log/slog"
)

// plainRig has one plain text sink at DEBUG and no repeat suppression.
func plainRig(t *testing.T) *lockedBuffer {
	buf := new(lockedBuffer)
	addTestSink(t, "plain", newTextSink("", &plainPrinter{w: buf}, DEBUG, false), DEBUG)
	SetDedup(0)
	t.Cleanup(func() { SetDedup(DedupFlag) })
	return buf
}

// Debug("%s-%s") formats, Debugln("a", "b") uses Sprint: pin both for all
// package funcs and Logger methods.
func TestFormatVersusLn(t *testing.T) {
	buf := plainRig(t)
	l := With("k", "v")
	type fn struct {
		name string
		f    func(string, string)
		ln   bool
	}
	f := func(g func(string, ...interface{})) func(string, string) {
		return func(a, b string) { g("%s-%s", a, b) }
	}
	fln := func(g func(...interface{})) func(string, string) {
		return func(a, b string) { g(a, b) }
	}
	cases := []fn{
		{"Debug", f(Debug), false}, {"Info", f(Info), false}, {"Warn", f(Warn), false}, {"Error", f(Error), false},
		{"Debugln", fln(Debugln), true}, {"Infoln", fln(Infoln), true}, {"Warnln", fln(Warnln), true}, {"Errorln", fln(Errorln), true},
		{"L.Debug", f(l.Debug), false}, {"L.Info", f(l.Info), false}, {"L.Warn", f(l.Warn), false}, {"L.Error", f(l.Error), false},
		{"L.Debugln", fln(l.Debugln), true}, {"L.Infoln", fln(l.Infoln), true}, {"L.Warnln", fln(l.Warnln), true}, {"L.Errorln", fln(l.Errorln), true},
	}
	fatal := func(g func(string, ...interface{})) func(string, string) {
		return func(a, b string) { fatalNoExit(func() { g("%s-%s", a, b) }) }
	}
	fatalln := func(g func(...interface{})) func(string, string) {
		return func(a, b string) { fatalNoExit(func() { g(a, b) }) }
	}
	cases = append(cases,
		fn{"Fatal", fatal(Fatal), false}, fn{"Fatalln", fatalln(Fatalln), true},
		fn{"L.Fatal", fatal(l.Fatal), false}, fn{"L.Fatalln", fatalln(l.Fatalln), true})
	for _, c := range cases {
		buf.reset()
		c.f("a", "b")
		want := "a-b"
		if c.ln {
			want = "ab"
		}
		if !strings.Contains(buf.String(), ": "+want) {
			t.Errorf("%s: got %q, want msg %q", c.name, buf.String(), want)
		}
	}
}

// Every Fatal func exits with 1, after it logged.
func TestFatalExitCodes(t *testing.T) {
	buf := plainRig(t)
	l := With("k", "v")
	for name, f := range map[string]func(){
		"Fatal":      func() { Fatal("x") },
		"Fatalln":    func() { Fatalln("x") },
		"L.Fatal":    func() { l.Fatal("x") },
		"L.Fatalln":  func() { l.Fatalln("x") },
		"Fatal(nil)": func() { (*Logger)(nil).Fatal("x") },
	} {
		buf.reset()
		var codes []int
		old := exit
		exit = func(c int) { codes = append(codes, c) }
		f()
		exit = old
		if len(codes) != 1 || codes[0] != 1 || !strings.HasPrefix(buf.String(), "FATAL ") {
			t.Errorf("%s: codes %v, output %q", name, codes, buf.String())
		}
	}

	// LogAll with FATAL exits too
	// (the hook runs for the line and again at EOF, so wait for both)
	done := make(chan int, 4)
	old := exit
	exit = func(c int) { done <- c }
	t.Cleanup(func() { exit = old })
	LogAll(strings.NewReader("bye\n"), FATAL, "shim")
	for i := 0; i < 2; i++ {
		select {
		case c := <-done:
			if c != 1 {
				t.Errorf("LogAll exit code %d", c)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("LogAll FATAL did not exit")
		}
	}
}

func TestWithEdgeCases(t *testing.T) {
	buf := plainRig(t)

	// a nil Logger acts as the root
	(*Logger)(nil).With("a", "b").Info("x")
	(*Logger)(nil).Info("y")
	// slog.Attr first, then pairs
	With(slog.String("p", "1"), "q", 2, slog.Int("r", 3)).Info("z")
	// a repeated key replaces
	With("a", 1).With("a", 2).Info("w")
	// component is inherited by With
	With("component", "c1").With("x", 1).Info("v")

	want := []string{"x a=b", "y", "z p=1 q=2 r=3", "w a=2", "v x=1"}
	for i, l := range lines(buf) {
		if !strings.HasSuffix(l, ": "+want[i]) {
			t.Errorf("line %d = %q, want suffix %q", i, l, want[i])
		}
	}
	if got := With("component", "c1").With("x", 1); got.component != "c1" {
		t.Errorf("component lost: %q", got.component)
	}
}

func TestLevelAPI(t *testing.T) {
	if err := SetLevel("nope", DEBUG); err == nil {
		t.Error("SetLevel of unknown sink must fail")
	}
	if l, err := GetLevel("nope"); err == nil || l != -1 {
		t.Errorf("GetLevel unknown: %v %v", l, err)
	}
	if _, err := Filters("nope"); err == nil {
		t.Error("Filters of unknown sink")
	}
	if AddFilter("nope", "x") == nil || DelFilter("nope", "x") == nil {
		t.Error("filter calls on unknown sink must fail")
	}

	AddLogger("lv", new(lockedBuffer), INFO, false)
	t.Cleanup(func() { DelLogger("lv") })
	if l, err := GetLevel("lv"); err != nil || l != INFO {
		t.Errorf("GetLevel %v %v", l, err)
	}
	if err := SetLevel("lv", WARN); err != nil {
		t.Error(err)
	}
	if l, _ := GetLevel("lv"); l != WARN {
		t.Errorf("level %v", l)
	}

	// filters: add, no duplicates, delete the right one, error for a missing one
	for _, f := range []string{"a", "b", "a", "c"} {
		AddFilter("lv", f)
	}
	if got, _ := Filters("lv"); strings.Join(got, ",") != "a,b,c" {
		t.Errorf("filters %v", got)
	}
	if err := DelFilter("lv", "b"); err != nil {
		t.Error(err)
	}
	if got, _ := Filters("lv"); strings.Join(got, ",") != "a,c" {
		t.Errorf("filters %v", got)
	}
	if DelFilter("lv", "zzz") == nil {
		t.Error("deleting a missing filter must fail")
	}
	// the copy is not shared
	got, _ := Filters("lv")
	got[0] = "changed"
	if again, _ := Filters("lv"); again[0] != "a" {
		t.Error("Filters returned shared state")
	}
	if none, _ := Filters("plain-none"); none != nil {
		t.Error("unknown")
	}
	AddLogger("lv-empty", new(lockedBuffer), INFO, false)
	t.Cleanup(func() { DelLogger("lv-empty") })
	if f, err := Filters("lv-empty"); err != nil || f == nil || len(f) != 0 {
		t.Errorf("empty filters: %#v %v", f, err)
	}
}

func TestWillLog(t *testing.T) {
	// no sink wants DEBUG: only our sinks matter, so isolate
	for _, n := range Loggers() {
		s := removeSink(n)
		t.Cleanup(func() { putSink(s) })
	}
	t.Cleanup(func() { ClearComponentLevel("") })

	if WillLog(FATAL) {
		t.Error("no sinks")
	}
	AddLogger("wl", new(lockedBuffer), WARN, false)
	t.Cleanup(func() { DelLogger("wl") })
	for lvl, want := range map[Level]bool{DEBUG: false, INFO: false, WARN: true, ERROR: true} {
		if WillLog(lvl) != want {
			t.Errorf("WillLog(%v) = %v", lvl, !want)
		}
	}
	// an override below the sink level counts, one above does not
	SetComponentLevel("x", DEBUG)
	if !WillLog(DEBUG) {
		t.Error("override must count")
	}
	SetComponentLevel("x", FATAL)
	if WillLog(DEBUG) {
		t.Error("a raising override must not count")
	}
}

// A disabled call allocates nothing and does not enter repeat tracking.
func TestDisabledCallIsCheap(t *testing.T) {
	for _, n := range Loggers() {
		s := removeSink(n)
		t.Cleanup(func() { putSink(s) })
	}
	AddLogger("cheap", new(lockedBuffer), ERROR, false)
	t.Cleanup(func() { DelLogger("cheap") })
	useFakeClock(t)
	SetDedup(5 * time.Second)

	calls := 0
	old := callerPC
	callerPC = func(skip int) uintptr { calls++; return old(skip + 1) }
	t.Cleanup(func() { callerPC = old })

	Debug("x")
	With("a", "b").Debugln("x")
	if calls != 0 {
		t.Errorf("disabled calls looked up the caller %d times", calls)
	}
	Error("x")
	if calls != 1 {
		t.Errorf("enabled call looked up the caller %d times", calls)
	}
	// a record that reaches dispatch but no sink wants is dropped there
	size := func() int {
		dd.mu.Lock()
		defer dd.mu.Unlock()
		return len(dd.m)
	}
	before := size()
	dispatch(&rec{level: INFO, msg: "m", pc: old(0)})
	dispatch(&rec{level: INFO, msg: "m", pc: old(0)})
	if size() != before {
		t.Errorf("record no sink wants entered dedup")
	}
}

func TestInit(t *testing.T) {
	for _, n := range Loggers() {
		s := removeSink(n)
		t.Cleanup(func() { putSink(s) })
	}
	oldF, oldJ, oldO, oldC, oldV, oldL, oldD := FileFlag, JSONFlag, OTLPFlag, ComponentFlag, VerboseFlag, LevelFlag, DedupFlag
	t.Cleanup(func() {
		FileFlag, JSONFlag, OTLPFlag, ComponentFlag, VerboseFlag, LevelFlag, DedupFlag = oldF, oldJ, oldO, oldC, oldV, oldL, oldD
		for _, n := range []string{"file", "stderr"} {
			DelLogger(n)
		}
		DelJSON()
		DelOTLP()
		ClearComponentLevel("")
		SetDedup(oldD)
	})

	dir := t.TempDir()
	FileFlag, JSONFlag, OTLPFlag = dir+"/a/f.log", dir+"/b/j.json", dir+"/c/o.json"
	ComponentFlag, VerboseFlag, LevelFlag, DedupFlag = "ron=debug", false, WARN, 7*time.Second
	Init()

	if l, err := GetLevel("file"); err != nil || l != WARN {
		t.Errorf("file sink %v %v", l, err)
	}
	if _, err := GetLevel("stderr"); err == nil {
		t.Error("stderr sink with -v=false")
	}
	if JSONPath() != JSONFlag || OTLPPath() != OTLPFlag {
		t.Errorf("paths %q %q", JSONPath(), OTLPPath())
	}
	if l, _ := GetLevel("json"); l != WARN {
		t.Errorf("json level %v", l)
	}
	if ComponentLevels()["ron"] != DEBUG {
		t.Errorf("components %v", ComponentLevels())
	}
	if Dedup() != 7*time.Second {
		t.Errorf("dedup %v", Dedup())
	}
	Error("init test")
	if b := readFile(t, FileFlag); !strings.Contains(b, "init test") || strings.Contains(b, "\x1b") {
		t.Errorf("file: %q", b)
	}
	if !strings.Contains(readFile(t, JSONFlag), `"msg":"init test"`) || !strings.Contains(readFile(t, OTLPFlag), `"stringValue":"init test"`) {
		t.Error("json or otlp file")
	}

	// with the flags empty, no file sinks come up
	DelLogger("file")
	DelJSON()
	DelOTLP()
	FileFlag, JSONFlag, OTLPFlag, ComponentFlag = "", "", "", ""
	Init()
	if len(Loggers()) != 0 || JSONPath() != "" || OTLPPath() != "" {
		t.Errorf("sinks: %v", Loggers())
	}

	// failures exit with 1
	type exited struct{}
	exit1 := func(set func()) (code int) {
		old := exit
		exit = func(c int) { code = c; panic(exited{}) }
		defer func() {
			exit = old
			if r := recover(); r != nil {
				if _, ok := r.(exited); !ok {
					panic(r)
				}
			}
		}()
		set()
		Init()
		return -1
	}
	blocker := dir + "/blocker"
	os.WriteFile(blocker, nil, 0644)
	for name, set := range map[string]func(){
		"file":      func() { FileFlag = blocker + "/x" },
		"json":      func() { JSONFlag = blocker + "/x" },
		"otlp":      func() { OTLPFlag = blocker + "/x" },
		"component": func() { ComponentFlag = "bad" },
	} {
		FileFlag, JSONFlag, OTLPFlag, ComponentFlag = "", "", "", ""
		if code := exit1(set); code != 1 {
			t.Errorf("%s: exit code %d", name, code)
		}
	}
}

func TestInitFlagsExist(t *testing.T) {
	for _, n := range []string{"level", "v", "verbose", "logfile", "logjson", "logotlp", "logdedup", "logcomponent"} {
		if flag.Lookup(n) == nil {
			t.Errorf("flag -%s missing", n)
		}
	}
	if f := flag.Lookup("logdedup"); f.DefValue != "0s" {
		t.Errorf("logdedup default %q", f.DefValue)
	}
}

func TestDedupBoundaries(t *testing.T) {
	c := useFakeClock(t)
	buf := new(lockedBuffer)
	addTestSink(t, "ddb", newTextSink("", &plainPrinter{w: buf}, DEBUG, false), DEBUG)

	// a 1ns window still collapses
	SetDedup(time.Nanosecond)
	f := func() { Error("tiny") }
	f()
	f()
	if len(lines(buf)) != 1 {
		t.Errorf("1ns window: %q", lines(buf))
	}
	// a pending summary survives SetDedup(1ns) and goes out with SetDedup(0)
	SetDedup(time.Nanosecond)
	if len(lines(buf)) != 1 {
		t.Errorf("SetDedup(1ns) flushed: %q", lines(buf))
	}
	SetDedup(0)
	if got := lines(buf); len(got) != 2 || !strings.Contains(got[1], "repeated 1 more") {
		t.Errorf("after SetDedup(0): %q", got)
	}
	// window 0 keeps no state
	for i := 0; i < 3; i++ {
		Error("plain")
	}
	dd.mu.Lock()
	n := len(dd.m)
	dd.mu.Unlock()
	if n != 0 {
		t.Errorf("window 0 tracked %d entries", n)
	}

	// a 256 byte message is kept whole, 257 is cut
	SetDedup(5 * time.Second)
	for _, size := range []int{256, 257} {
		buf.reset()
		big := func() { Error("%s", strings.Repeat("x", size)) }
		big()
		big()
		c.advance(6 * time.Second)
		ls := lines(buf)
		sum := ls[len(ls)-1]
		if got := strings.Count(sum, "x"); got != min(size, 256) {
			t.Errorf("size %d: summary keeps %d bytes", size, got)
		}
	}
}

// suppress must not collapse by attrs it does not see: different field values differ.
func TestDedupKeyNeedsFieldsValues(t *testing.T) {
	a := (&rec{level: ERROR, msg: "m", attrs: []slog.Attr{slog.String("vm", "a")}}).ddKey()
	b := (&rec{level: ERROR, msg: "m", attrs: []slog.Attr{slog.String("vm", "b")}}).ddKey()
	c := (&rec{level: ERROR, msg: "m"}).ddKey()
	if a == b || a == c || b == c {
		t.Error("keys must differ")
	}
}

func TestJSONRepeatedKey(t *testing.T) {
	c := useFakeClock(t)
	buf := jsonSink(t, "jr")
	SetDedup(5 * time.Second)
	f := func() { Error("again") }
	f()
	f()
	c.advance(6 * time.Second)
	m := decodeLines(t, buf.String())
	if len(m) != 2 {
		t.Fatalf("%v", m)
	}
	if _, ok := m[0]["repeated"]; ok {
		t.Error("first line must have no repeated key")
	}
	if m[1]["repeated"] != float64(1) {
		t.Errorf("summary: %v", m[1])
	}
	if !strings.Contains(m[1]["msg"].(string), "again (repeated 1 more times") {
		t.Errorf("summary msg %v", m[1]["msg"])
	}
}

func TestOTLPValueKinds(t *testing.T) {
	buf := new(lockedBuffer)
	addTestSink(t, "ov", newOTLPSink(buf, otlpResource{}), DEBUG)
	SetDedup(0)
	t.Cleanup(func() { SetDedup(DedupFlag) })

	With("small", uint64(5), "edge", uint64(math.MaxInt64), "big", uint64(math.MaxInt64)+1,
		"nan", math.NaN(), "inf", math.Inf(1), "ninf", math.Inf(-1), "f", 1.5, "err", fmt.Errorf("boom")).Info("v")
	_, rec := decodeOTLP(t, buf.String())
	at := otlpAttrs(rec)
	if at["minimega.small"]["intValue"] != "5" {
		t.Errorf("small %v", at["minimega.small"])
	}
	if at["minimega.edge"]["intValue"] != "9223372036854775807" {
		t.Errorf("edge %v", at["minimega.edge"])
	}
	if at["minimega.big"]["stringValue"] != "9223372036854775808" {
		t.Errorf("big %v", at["minimega.big"])
	}
	for _, k := range []string{"nan", "inf", "ninf"} {
		if _, ok := at["minimega."+k]["stringValue"]; !ok {
			t.Errorf("%s must be a string: %v", k, at["minimega."+k])
		}
	}
	if at["minimega.f"]["doubleValue"] != 1.5 || at["minimega.err"]["stringValue"] != "boom" {
		t.Errorf("f/err %v %v", at["minimega.f"], at["minimega.err"])
	}
}

func TestOTLPRepeatedAndResource(t *testing.T) {
	c := useFakeClock(t)
	p := t.TempDir() + "/o.jsonl"
	if err := AddOTLP(p); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { DelOTLP() })
	SetDedup(5 * time.Second)
	f := func() { Error("again") }
	f()
	f()
	c.advance(6 * time.Second)

	ls := strings.Split(strings.TrimSpace(readFile(t, p)), "\n")
	if len(ls) != 2 {
		t.Fatalf("lines %d", len(ls))
	}
	d, first := decodeOTLP(t, ls[0])
	_, sum := decodeOTLP(t, ls[1])
	if _, ok := otlpAttrs(first)["minimega.log.repeated"]; ok {
		t.Error("first line has repeated")
	}
	if otlpAttrs(sum)["minimega.log.repeated"]["intValue"] != "1" {
		t.Errorf("summary %v", otlpAttrs(sum))
	}

	res := map[string]string{}
	for _, a := range d.ResourceLogs[0].Resource.Attributes {
		res[a.Key], _ = a.Value["stringValue"].(string)
	}
	host, _ := os.Hostname()
	if res["host.name"] != host || res["process.executable.name"] != filepath.Base(os.Args[0]) || res["service.name"] != "minimega" {
		t.Errorf("resource %v", res)
	}
	if !uuidRE.MatchString(res["service.instance.id"]) {
		t.Errorf("instance id %q", res["service.instance.id"])
	}
	if newInstanceID() == newInstanceID() {
		t.Error("instance ids repeat")
	}
	if instanceID() != instanceID() {
		t.Error("instance id changes in one process")
	}
}

var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestFileSinkReplaceClosesOld(t *testing.T) {
	if err := DelJSON(); err != nil {
		t.Errorf("DelJSON with no sink: %v", err)
	}
	p := t.TempDir() + "/j.json"
	if err := AddJSON(p); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { DelJSON() })
	old := getSink("json").closer.(*os.File)
	if err := AddJSON(p); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Write([]byte("x")); err == nil {
		t.Error("the replaced file must be closed")
	}
	cur := getSink("json").closer.(*os.File)
	if err := DelJSON(); err != nil {
		t.Error(err)
	}
	if _, err := cur.Write([]byte("x")); err == nil {
		t.Error("DelJSON must close the file")
	}
	if _, err := os.Stat(p); err != nil {
		t.Error(err)
	}
}

func TestSinkOrderKeptOnReplace(t *testing.T) {
	for _, n := range Loggers() {
		s := removeSink(n)
		t.Cleanup(func() { putSink(s) })
	}
	for _, n := range []string{"a", "b", "c"} {
		AddLogger(n, new(lockedBuffer), INFO, false)
		t.Cleanup(func() { DelLogger(n) })
	}
	AddLogger("b", new(lockedBuffer), DEBUG, false)
	if got := strings.Join(Loggers(), ","); got != "a,b,c" {
		t.Errorf("order %s", got)
	}
}

func TestForwardedParseEdges(t *testing.T) {
	buf := jsonSink(t, "fe")
	old := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = old })

	// exactly four fields, no message
	Forwarded(INFO, "n", "2026/12/05 07:20:39 INFO kvm.go:12:")
	// source token shapes
	Forwarded(INFO, "n", "2026/12/05 07:20:39 INFO :12: a")
	Forwarded(INFO, "n", "2026/12/05 07:20:39 INFO a:5: b")
	Forwarded(INFO, "n", "2026/12/05 07:20:39 INFO a:x: c")
	Forwarded(INFO, "n", "2026/12/05 07:20:39 INFO")

	m := decodeLines(t, buf.String())
	if m[0]["src"] != "kvm.go:12" || m[0]["msg"] != "" {
		t.Errorf("four fields: %v", m[0])
	}
	if _, ok := m[1]["src"]; ok || m[1]["msg"] != ":12: a" {
		t.Errorf(":12: %v", m[1])
	}
	if m[2]["src"] != "a:5" || m[2]["msg"] != "b" {
		t.Errorf("a:5: %v", m[2])
	}
	if m[3]["msg"] != "a:x: c" {
		t.Errorf("a:x: %v", m[3])
	}
	if m[4]["msg"] != "2026/12/05 07:20:39 INFO" {
		t.Errorf("short: %v", m[4])
	}
}

func TestSeenComponentsAllListed(t *testing.T) {
	pcCache.Store(uintptr(1), &pcData{comp: "zz-a"})
	pcCache.Store(uintptr(2), &pcData{comp: "zz-b"})
	pcCache.Store(uintptr(3), &pcData{comp: "zz-a"})
	t.Cleanup(func() {
		for _, k := range []uintptr{1, 2, 3} {
			pcCache.Delete(k)
		}
	})
	got := strings.Join(SeenComponents(), " ")
	if !strings.Contains(got, "zz-a zz-b") || strings.Count(got, "zz-a") != 1 {
		t.Errorf("seen: %s", got)
	}
}

func TestClearComponentKeepsOthers(t *testing.T) {
	t.Cleanup(func() { ClearComponentLevel("") })
	SetComponentLevel("a", DEBUG)
	SetComponentLevel("b", WARN)
	SetComponentLevel("c", ERROR)
	ClearComponentLevel("b")
	got := ComponentLevels()
	if len(got) != 2 || got["a"] != DEBUG || got["c"] != ERROR {
		t.Errorf("%v", got)
	}
	ClearComponentLevel("nope")
	if len(ComponentLevels()) != 2 {
		t.Error("clearing a missing name changed state")
	}
}

func TestTextFilterSeesColor(t *testing.T) {
	plain, color := new(lockedBuffer), new(lockedBuffer)
	addTestSink(t, "tfp", newTextSink("", &plainPrinter{w: plain}, DEBUG, false), DEBUG)
	addTestSink(t, "tfc", newTextSink("", &plainPrinter{w: color}, DEBUG, true), DEBUG)
	SetDedup(0)
	t.Cleanup(func() { SetDedup(DedupFlag) })
	// the legacy filter matches the line as written: with color for a color sink
	AddFilter("tfp", colorInfo)
	AddFilter("tfc", colorInfo)
	Info("one")
	if plain.String() == "" {
		t.Error("an ANSI filter must not drop a plain line")
	}
	if color.String() != "" {
		t.Errorf("an ANSI filter must drop a colored line: %q", color.String())
	}
}

func TestLastTwoAndComponentOfPath(t *testing.T) {
	for in, want := range map[string]string{
		"/a/b/c/d.go": "c/d.go", "c/d.go": "c/d.go", "d.go": "d.go", "/d.go": "/d.go", "": "",
	} {
		if got := lastTwo(in); got != want {
			t.Errorf("lastTwo(%q) = %q, want %q", in, got, want)
		}
	}
	if got := deriveComponent("plainname", "x.go"); got != "plainname" {
		t.Errorf("no dot: %q", got)
	}
	if got := deriveComponent("main", "x.go"); got != "x" {
		t.Errorf("main: %q", got)
	}
}

func TestSplitSrc(t *testing.T) {
	if f, l := splitSrc("a/b.go:12"); f != "a/b.go" || l != 12 {
		t.Errorf("%q %d", f, l)
	}
	if f, l := splitSrc(""); f != "" || l != 0 {
		t.Errorf("empty: %q %d", f, l)
	}
	if f, l := splitSrc(":12"); f != "" || l != 12 {
		t.Errorf("leading colon: %q %d", f, l)
	}
	if f, l := splitSrc("x"); f != "" || l != 0 {
		t.Errorf("no colon: %q %d", f, l)
	}
}
