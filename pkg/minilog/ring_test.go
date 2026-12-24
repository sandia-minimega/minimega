// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minilog

import (
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"
)

// ringPrefix is the time prefix of a Ring entry, which is not zero-padded.
var ringPrefix = regexp.MustCompile(`^(\d+)/(\d+)/(\d+) (\d+):(\d+):(\d+) `)

// dumpText returns the entries of r without their time prefix, and reports
// an entry that has no such prefix or whose time is not between from (to the
// second) and now.
func dumpText(tb interface {
	Helper()
	Fatalf(format string, args ...any)
}, r *Ring, from time.Time,
) []string {
	tb.Helper()

	to := time.Now()

	raw := r.Dump()
	if raw == nil {
		tb.Fatalf("Dump() = nil, want a non-nil slice")
	}

	ret := make([]string, 0, len(raw))

	for _, e := range raw {
		m := ringPrefix.FindStringSubmatch(e)
		if m == nil {
			tb.Fatalf("entry %q has no time prefix", e)
		}

		var n [6]int

		for i := range n {
			v, err := strconv.Atoi(m[i+1])
			if err != nil {
				tb.Fatalf("entry %q: %v", e, err)
			}

			n[i] = v
		}

		at := time.Date(n[0], time.Month(n[1]), n[2], n[3], n[4], n[5], 0, time.Local)
		if at.Before(from.Truncate(time.Second)) || at.After(to) {
			tb.Fatalf("entry %q has time %v, want it between %v and %v", e, at, from, to)
		}

		ret = append(ret, e[len(m[0]):])
	}

	return ret
}

func TestRing(t *testing.T) {
	tests := []struct {
		name string
		size int
		msgs []string
		want []string
	}{
		{name: "empty", size: 3, msgs: nil, want: []string{}},
		{name: "zero size keeps one", size: 0, msgs: []string{"a", "b"}, want: []string{"b\n"}},
		{name: "negative size keeps one", size: -5, msgs: []string{"a", "b"}, want: []string{"b\n"}},
		{name: "partly full", size: 3, msgs: []string{"a", "b"}, want: []string{"a\n", "b\n"}},
		{name: "wraps", size: 3, msgs: []string{"a", "b", "c", "d"}, want: []string{"b\n", "c\n", "d\n"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewRing(tt.size)
			from := time.Now()

			for _, m := range tt.msgs {
				r.Println(m)
			}

			if diff := cmp.Diff(tt.want, dumpText(t, r, from)); diff != "" {
				t.Errorf("Dump() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestRingKeepsLastN(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		size := rapid.IntRange(-2, 20).Draw(t, "size")
		msgs := rapid.SliceOfN(rapid.StringMatching("[a-z0-9 ]{0,12}"), 0, 50).Draw(t, "msgs")

		r := NewRing(size)
		from := time.Now()

		for _, m := range msgs {
			r.Println(m)
		}

		keep := min(len(msgs), max(size, 1))
		want := make([]string, 0, keep)

		for _, m := range msgs[len(msgs)-keep:] {
			want = append(want, m+"\n")
		}

		if diff := cmp.Diff(want, dumpText(t, r, from)); diff != "" {
			t.Fatalf("Dump() mismatch (-want +got):\n%s", diff)
		}
	})
}

func TestAddLogRing(t *testing.T) {
	r := NewRing(5)
	from := time.Now()

	AddLogRing("ring", r, INFO)
	t.Cleanup(func() { DelLogger("ring") })

	Debug("hidden")

	if got := dumpText(t, r, from); len(got) != 0 {
		t.Fatalf("after Debug, Dump() = %q, want no entries", got)
	}

	Info("shown %d", 1)

	got := dumpText(t, r, from)
	if len(got) != 1 {
		t.Fatalf("after Info, Dump() = %q, want one entry", got)
	}

	if !regexp.MustCompile(`^INFO ring_test\.go:\d+: shown 1\n$`).MatchString(got[0]) {
		t.Errorf("entry = %q, want INFO ring_test.go:<line>: shown 1", got[0])
	}
}
