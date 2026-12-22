// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minicli

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// A row that is shorter than the header made .filter and .columns panic.
func TestShortRow(t *testing.T) {
	isolate(t, canned("short", func() []Responses {
		return []Responses{{{Host: "h1", Header: []string{"id", "name"}, Tabular: [][]string{{"1", "a"}, {"2"}}}}}
	}))

	for _, line := range []string{".filter name=a short", ".columns name short"} {
		want := []string{"Error (local): tabular width mismatch, host: h1, row: 1"}

		var got []string
		for _, r := range runLine(t, line) {
			got = append(got, r.Error())
		}

		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("%s: errors (-want +got):\n%s", line, diff)
		}
	}

	var got []string
	for _, r := range runLine(t, ".columns id short") {
		got = append(got, r.String())
	}

	if diff := cmp.Diff([]string{"host | id\nh1   | 1\nh1   | 2"}, got); diff != "" {
		t.Errorf("a column that each row has (-want +got):\n%s", diff)
	}
}

// .columns wrote the header of the next batch into a batch that the reader already had.
func TestColumnsKeepsSentHeader(t *testing.T) {
	isolate(t, canned("two", func() []Responses {
		return []Responses{
			{{Host: "h1", Header: []string{"name"}, Tabular: [][]string{{"a"}}}},
			{{Host: "h2", Header: []string{"names"}, Tabular: [][]string{{"b"}}}},
		}
	}))

	// runLine reads both batches before the first one is rendered
	var got []string
	for _, r := range runLine(t, ".columns na two") {
		got = append(got, r.String())
	}

	if diff := cmp.Diff([]string{"host | name\nh1   | a", "host | names\nh2   | b"}, got); diff != "" {
		t.Errorf("batches (-want +got):\n%s", diff)
	}
}

// A builtin held the lock of the flags or the aliases until the caller read its response.
func TestNoLockWhileSending(t *testing.T) {
	for _, tc := range []struct {
		line string
		lock *sync.Mutex
		done func() bool
	}{
		{".csv true", &flagsLock, func() bool { return defaultFlags.Mode == csvMode }},
		{".headers false", &flagsLock, func() bool { return !defaultFlags.Headers }},
		{".alias a=b", &aliasesLock, func() bool { return aliases["a"] == "b" }},
		{".unalias old", &aliasesLock, func() bool { return len(aliases) == 0 }},
	} {
		t.Run(tc.line, func(t *testing.T) {
			isolate(t)

			if strings.HasPrefix(tc.line, ".unalias") {
				aliases["old"] = "x"
			}

			out, err := ProcessString(tc.line, false)
			if err != nil {
				t.Fatal(err)
			}

			defer func() {
				for range out {
				}
			}()

			polltest.Until(t, fmt.Sprintf("%q is applied and its lock is free", tc.line), func() bool {
				if !tc.lock.TryLock() {
					return false
				}
				defer tc.lock.Unlock()

				return tc.done()
			})
		})
	}
}
