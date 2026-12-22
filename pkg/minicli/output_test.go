// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minicli

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/pkg/ranges"
)

// sortData is in a random order and the third column is the correct order.
var sortData = [][]string{
	[]string{"b", "b", "2"},
	[]string{"a", "a", "0"},
	[]string{"d", "a", "4"},
	[]string{"a", "b", "1"},
	[]string{"e", "a", "5"},
	[]string{"c", "a", "3"},
}

func TestSort(t *testing.T) {
	data := make([][]string, len(sortData))
	copy(data, sortData)

	sort.Sort(table(data))

	for i := 0; i < len(data); i++ {
		v, _ := strconv.Atoi(data[i][2])
		if i != v {
			t.Errorf("out of order, %v: %v", i, data)
		}
	}
}

func TestSortEqualRows(t *testing.T) {
	data := table{{"b", "1"}, {"a", "2"}, {"b", "1"}, {"a", "2"}}
	sort.Sort(data)

	if diff := cmp.Diff(table{{"a", "2"}, {"a", "2"}, {"b", "1"}, {"b", "1"}}, data); diff != "" {
		t.Errorf("sorted rows (-want +got):\n%s", diff)
	}
}

func TestTruncate(t *testing.T) {
	cases := []struct {
		in    string
		width int
		want  string
	}{
		{"abcdef", 0, "abcdef"},
		{"abcdef", 6, "abcdef"},
		{"abcdef", 10, "abcdef"},
		{"abcdef", 5, "ab..."},
		{"abcdef", 4, "a..."},
		{"abcdef", 3, "abc"},
		{"abcdef", 1, "a"},
		{"ééééé", 4, "é..."},
	}

	for _, c := range cases {
		if got := truncate(c.in, c.width); got != c.want {
			t.Errorf("truncate(%q, %v) = %q, want %q", c.in, c.width, got, c.want)
		}
	}
}

func widthResponses(width int, mode int) Responses {
	return Responses{&Response{
		Host:    "foo",
		Header:  []string{"name", "ip"},
		Tabular: [][]string{{"a", "[10.0.0.1 10.0.0.2 10.0.0.3]"}},
		Flags: &Flags{
			Headers: true,
			Width:   width,
			Mode:    mode,
		},
	}}
}

func TestStringWidth(t *testing.T) {
	want := "name | ip\na    | [10.0.0.1..."
	if got := widthResponses(12, defaultMode).String(); got != want {
		t.Errorf("got:\n%v\nwant:\n%v", got, want)
	}

	want = "name | ip\na    | [10.0.0.1 10.0.0.2 10.0.0.3]"
	if got := widthResponses(0, defaultMode).String(); got != want {
		t.Errorf("got:\n%v\nwant:\n%v", got, want)
	}
}

func TestFullString(t *testing.T) {
	r := widthResponses(12, defaultMode)
	orig := r[0].Flags
	flags := *orig

	want := "name | ip\na    | [10.0.0.1 10.0.0.2 10.0.0.3]"
	if got := r.FullString(); got != want {
		t.Errorf("got:\n%v\nwant:\n%v", got, want)
	}

	if r[0].Flags != orig || *orig != flags {
		t.Error("FullString modified flags")
	}
}

func TestRenderWithoutFlags(t *testing.T) {
	isolate(t)

	r := widthResponses(0, defaultMode)
	r[0].Flags = nil
	first := r[0]
	value := strings.Repeat("x", DefaultWidth+1)
	r[0].Tabular[0][1] = value

	want := "host | name | ip\nfoo  | a    | " + value
	if got := r.FullString(); got != want {
		t.Errorf("FullString = %q, want %q", got, want)
	}
	want = "host | name | ip\nfoo  | a    | " + strings.Repeat("x", DefaultWidth-3) + "..."
	if got := r.String(); got != want {
		t.Errorf("String = %q, want %q", got, want)
	}
	if r[0] != first || r[0].Flags != nil {
		t.Error("rendering modified response")
	}
}

// The width limit applies only to tables, so String and FullString agree in the other modes.
func TestFullStringModes(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode int
		want string
	}{
		{"csv", csvMode, "name,ip\na,[10.0.0.1 10.0.0.2 10.0.0.3]"},
		{"json", jsonMode, `[{"Host":"foo","Response":"","Header":["name","ip"],"Tabular":[["a","[10.0.0.1 10.0.0.2 10.0.0.3]"]],"Error":"","Data":null}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := widthResponses(12, tc.mode)
			if got := r.String(); got != tc.want {
				t.Errorf("String = %q, want %q", got, tc.want)
			}
			if got := r.FullString(); got != tc.want {
				t.Errorf("FullString = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEmptyResponses(t *testing.T) {
	var r Responses
	if r.String() != "" || r.FullString() != "" {
		t.Error("expected empty output for empty responses")
	}
}

func TestRenderConcurrent(t *testing.T) {
	isolate(t)

	for _, defaults := range []bool{false, true} {
		r := widthResponses(12, defaultMode)
		if defaults {
			r[0].Flags = nil
		}
		// Exercise shared responses under the race detector without priming flags.
		var wg sync.WaitGroup
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = r.String()
				_ = r.FullString()
			}()
		}
		wg.Wait()
	}
}

func TestRenderModes(t *testing.T) {
	isolate(t, responseHandlers()...)

	table := tabTable(tabRow1, tabRow9, tabRow10)
	csvRows := "h1,1,c,\nh2,9,a,[u v]\nh2,10,b,\"x,y\""

	for _, tc := range []struct{ line, want, wantErr string }{
		{"tab", table, ""},
		{".compress false tab", table, ""},
		{".headers false tab", "h1   | 1  | c  | \nh2   | 9  | a  | [u v]\nh2   | 10 | b  | x,y", ""},
		{".annotate false tab", "id   | name | note\n1    | c    | \n9    | a    | [u v]\n10   | b    | x,y", ""},
		{".annotate false .headers false .columns name tab", "a\nb\nc", ""},
		{".sort false tab", tabTable(tabRow10, tabRow9, tabRow1), ""},
		{".width 4 tab", strings.Replace(table, "[u v]", "[...", 1), ""},
		{".csv true tab", "host,id,name,note\n" + csvRows, ""},
		{".csv true .headers false tab", csvRows, ""},
		{"simple", "h3: other\nh[1-2]: ok", "Error (h4): bad"},
		{".annotate false simple", "other\nok", "Error (h4): bad"},
		{".compress false simple", "h1: ok\nh2: ok\nh3: other", "Error (h4): bad"},
	} {
		t.Run(tc.line, func(t *testing.T) {
			if diff := cmp.Diff([]string{tc.want, tc.wantErr}, renderLine(t, tc.line)); diff != "" {
				t.Errorf("output and errors (-want +got):\n%s", diff)
			}
		})
	}
}

// renderLine runs line, which must give one batch, and returns its String and its Error.
func renderLine(t *testing.T, line string) []string {
	t.Helper()

	got := runBatches(t, line)
	if len(got) != 1 {
		t.Fatalf("%s gives %d batches, want 1", line, len(got))
	}

	return []string{got[0].Out, got[0].Err}
}

func TestRenderJSON(t *testing.T) {
	isolate(t, responseHandlers()...)

	var got []map[string]any
	if err := json.Unmarshal([]byte(renderLine(t, ".json true tab")[0]), &got); err != nil {
		t.Fatal(err)
	}

	header := []any{"id", "name", "note"}
	want := []map[string]any{
		{
			"Host": "h2", "Response": "", "Header": header, "Error": "", "Data": nil,
			"Tabular": []any{[]any{"10", "b", "x,y"}, []any{"9", "a", "[u v]"}},
		},
		{
			"Host": "h1", "Response": "", "Header": header, "Error": "", "Data": nil,
			"Tabular": []any{[]any{"1", "c", ""}},
		},
	}

	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("JSON of tab (-want +got):\n%s", diff)
	}

	if got := renderLine(t, ".json true simple")[1]; got != "Error (h4): bad" {
		t.Errorf("Error() in JSON mode = %q", got)
	}

	r := Responses{{Data: make(chan int), Flags: &Flags{Mode: jsonMode}}}
	if got, want := r.String(), "json: unsupported type: chan int"; got != want {
		t.Errorf("a response that JSON cannot hold gives %q, want %q", got, want)
	}
}

func TestErrorLines(t *testing.T) {
	r := Responses{{Host: "h1", Error: "one"}, {Host: "h2", Response: "ok"}, {Host: "h3", Error: "two"}, {Host: "h4", Response: "ok"}}

	if got, want := r.Error(), "Error (h1): one\nError (h3): two"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

func TestRenderMismatch(t *testing.T) {
	isolate(t)

	id := []string{"id"}
	row := [][]string{{"1"}}
	table := "host | id\nh1   | 1"

	for _, tc := range []struct {
		name string
		r    Responses
		want string
	}{
		{"table and simple", Responses{{Host: "h1", Header: id, Tabular: row}, {Host: "h2", Response: "ok"}}, "header mismatch, hosts: h1, h2"},
		{"two headers", Responses{{Host: "h1", Header: id, Tabular: row}, {Host: "h2", Header: []string{"idx"}, Tabular: row}}, "header mismatch, hosts: h1, h2"},
		{"table with no header and simple", Responses{{Host: "h1", Tabular: row}, {Host: "h2", Response: "ok"}}, "responses mix simple and tabular data"},
		{"long row", Responses{{Host: "h1", Header: id, Tabular: [][]string{{"1", "2"}}}}, "tabular width mismatch, host: h1, row: 0"},
		{"table and error", Responses{{Host: "h1", Header: id, Tabular: row}, {Host: "h2", Error: "bad"}}, table},
		{"table and no rows", Responses{{Host: "h1", Header: id, Tabular: row}, {Host: "h2", Header: id}}, table},
		{"one error", Responses{{Host: "h1", Error: "bad"}}, ""},
		{"two errors", Responses{{Host: "h1", Error: "bad"}, {Host: "h2", Error: "bad"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.r.String(); got != tc.want {
				t.Errorf("String() = %q, want %q", got, tc.want)
			}
		})
	}
}

// Exact property: encoding/csv reads the CSV output back to the header and the
// rows. The first and the last cell have no space at the edge, because String
// trims its output.
func TestCSVRoundTrip(t *testing.T) {
	cell := rapid.StringOf(rapid.SampledFrom([]rune("ab,\"' |é\n")))

	rapid.Check(t, func(t *rapid.T) {
		want := [][]string{{"first", "middle", "last"}}
		r := &Response{Header: want[0], Flags: &Flags{Headers: true, Mode: csvMode}}

		for i, v := range rapid.SliceOfN(cell, 1, 6).Draw(t, "cells") {
			row := []string{strconv.Itoa(i), v, "end"}
			want = append(want, row)
			r.Tabular = append(r.Tabular, row)
		}

		out := Responses{r}.String()

		got, err := csv.NewReader(strings.NewReader(out)).ReadAll()
		if err != nil {
			t.Fatalf("reading %q: %v", out, err)
		}

		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatalf("rows of %q (-want +got):\n%s", out, diff)
		}
	})
}

// Compressed output kept one text, at random, of the texts from the same hosts.
func TestCompressSameHosts(t *testing.T) {
	flags := &Flags{Annotate: true, Compress: true}

	for _, tc := range []struct {
		name string
		r    Responses
		want string
	}{
		{"one host", Responses{
			{Host: "h1", Response: "z", Flags: flags}, {Host: "h1", Response: "a"}, {Host: "h1", Response: "m"},
		}, "h1: z\nh1: a\nh1: m"},
		{"two hosts", Responses{
			{Host: "h2", Response: "z", Flags: flags}, {Host: "h1", Response: "a"},
			{Host: "h1", Response: "z"}, {Host: "h2", Response: "a"},
			{Host: "h0", Response: "last"},
		}, "h0: last\nh[1-2]: a\nh[1-2]: z"},
		{"two hosts, the other one first", Responses{
			{Host: "h1", Response: "a", Flags: flags}, {Host: "h1", Response: "z"},
			{Host: "h0", Response: "last"},
			{Host: "h2", Response: "z"}, {Host: "h2", Response: "a"},
		}, "h0: last\nh[1-2]: a\nh[1-2]: z"},
		{"no host names", Responses{
			{Host: "h1", Response: "z", Flags: &Flags{Compress: true}}, {Host: "h1", Response: "a"}, {Host: "h2", Error: "bad"},
		}, "z\na"},
	} {
		// The order was random, so look more than one time
		for range 10 {
			if got := tc.r.String(); got != tc.want {
				t.Errorf("%s: String() = %q, want %q", tc.name, got, tc.want)
				break
			}
		}
	}
}

// Exact property: compressed output names each host one time, next to its own text.
func TestCompressNamesEachHost(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		want := map[string]string{}

		var r Responses

		for _, n := range rapid.SliceOfNDistinct(rapid.IntRange(1, 40), 2, 12, rapid.ID).Draw(t, "hosts") {
			host := fmt.Sprintf("kn%d", n)
			want[host] = rapid.SampledFrom([]string{"up", "down", "a: b"}).Draw(t, "text")
			r = append(r, &Response{Host: host, Response: want[host]})
		}

		r[0].Flags = &Flags{Annotate: true, Compress: true}
		out := r.String()
		got := map[string]string{}

		for _, line := range strings.Split(out, "\n") {
			hosts, text, _ := strings.Cut(line, ": ")

			names, err := ranges.SplitList(hosts)
			if err != nil {
				t.Fatalf("SplitList(%q): %v", hosts, err)
			}

			for _, host := range names {
				if _, ok := got[host]; ok {
					t.Fatalf("%s is two times in\n%s", host, out)
				}

				got[host] = text
			}
		}

		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatalf("hosts (-want +got):\n%s\nin\n%s", diff, out)
		}
	})
}
