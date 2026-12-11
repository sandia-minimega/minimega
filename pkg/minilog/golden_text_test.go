package minilog

import (
	"bytes"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The golden files were written by the code before the slog backend. They
// pin the text line bytes (stderr, -logfile, ring, mesh) so a change that
// breaks the format fails here. Run with UPDATE_GOLDEN=1 only on old code.

var timePrefix = regexp.MustCompile(`^\d{4}/\d\d/\d\d \d\d:\d\d:\d\d `)

func stripTime(t *testing.T, s string) []string {
	var out []string
	for _, l := range strings.SplitAfter(s, "\n") {
		if l == "" {
			continue
		}
		if !timePrefix.MatchString(l) {
			t.Fatalf("line has no time prefix: %q", l)
		}
		out = append(out, strconv.Quote(timePrefix.ReplaceAllString(l, "")))
	}
	return out
}

func checkGolden(t *testing.T, name string, got []string) {
	path := "testdata/" + name
	body := strings.Join(got, "\n") + "\n"
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.WriteFile(path, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != body {
		t.Fatalf("golden mismatch\nwant:\n%s\ngot:\n%s", want, body)
	}
}

func TestGoldenText(t *testing.T) {
	var got []string
	for _, color := range []bool{false, true} {
		tag := "plain"
		if color {
			tag = "color"
		}
		buf := new(bytes.Buffer)
		AddLogger("golden", buf, DEBUG, color)

		Debug("debug %d %s", 1, tag)
		Info("info %d %s", 2, tag)
		Warn("warn %d %s", 3, tag)
		Error("error %d %s", 4, tag)
		Debugln("debugln", 1, "b", tag)
		Infoln("infoln", 2, 3, tag)
		Warnln("warnln", tag)
		Errorln("errorln", "a", "b", tag)
		Info("100%% sure %s", tag)

		AddFilter("golden", "dropme")
		Info("dropme %s", tag)
		DelFilter("golden", "dropme")

		got = append(got, stripTime(t, buf.String())...)
		DelLogger("golden")
	}

	// LogAll: name form, all non-fatal levels
	for _, lvl := range []Level{DEBUG, INFO, WARN, ERROR} {
		buf := new(lockedBuffer)
		AddLogger("golden", buf, DEBUG, false)
		LogAll(strings.NewReader("out of "+lvl.String()+"\n"), lvl, "shim")

		deadline := time.Now().Add(5 * time.Second)
		for !strings.Contains(buf.String(), "\n") {
			if time.Now().After(deadline) {
				t.Fatal("LogAll timeout")
			}
			time.Sleep(5 * time.Millisecond)
		}
		DelLogger("golden")
		got = append(got, stripTime(t, buf.String())...)
	}

	checkGolden(t, "golden_text.txt", got)
}

func TestGoldenRing(t *testing.T) {
	r := NewRing(4)
	AddLogRing("goldenring", r, DEBUG)
	defer DelLogger("goldenring")

	Info("in ring %d", 1)
	Warnln("in ring", 2)

	d := r.Dump()
	re := regexp.MustCompile(`^\d{4}/\d{1,2}/\d{1,2} \d{1,2}:\d{1,2}:\d{1,2} (INFO golden_text_test\.go:\d+: in ring 1|WARN golden_text_test\.go:\d+: in ring2)\n$`)
	if len(d) != 2 || !re.MatchString(d[0]) || !re.MatchString(d[1]) {
		t.Fatalf("ring lines: %q", d)
	}
}
