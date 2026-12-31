// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minicli

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// responseHandlers returns the handlers whose responses the tests filter and render.
func responseHandlers() []*Handler {
	idName := []string{"id", "name"}
	idNameNote := []string{"id", "name", "note"}

	return []*Handler{
		canned("tab", func() []Responses {
			return []Responses{{
				{Host: "h2", Header: idNameNote, Tabular: [][]string{{"10", "b", "x,y"}, {"9", "a", "[u v]"}}},
				{Host: "h1", Header: idNameNote, Tabular: [][]string{{"1", "c", ""}}},
			}}
		}),
		canned("simple", func() []Responses {
			return []Responses{{
				{Host: "h1", Response: "ok"},
				{Host: "h2", Response: "ok"},
				{Host: "h3", Response: "other"},
				{Host: "h4", Error: "bad"},
			}}
		}),
		canned("differ", func() []Responses {
			return []Responses{{
				{Host: "h1", Header: []string{"id"}, Tabular: [][]string{{"1"}}},
				{Host: "h2", Header: []string{"idx"}, Tabular: [][]string{{"2"}}},
			}}
		}),
		canned("half", func() []Responses {
			return []Responses{{
				{Host: "h1", Header: idName, Tabular: [][]string{{"1", "a"}}},
				{Host: "h2", Header: idName},
			}}
		}),
		canned("ok", func() []Responses { return []Responses{{{Host: "h1", Response: "ok"}}} }),
		canned("err", func() []Responses { return []Responses{{{Host: "h1", Error: "boom"}}} }),
		canned("empty", func() []Responses { return []Responses{{}} }),
		canned("none", nil),
	}
}

// batch is what a user sees of one batch: the number of responses, String, and Error.
type batch struct {
	N        int
	Out, Err string
}

func runBatches(tb testing.TB, line string) []batch {
	tb.Helper()

	var res []batch
	for _, r := range runLine(tb, line) {
		res = append(res, batch{len(r), r.String(), r.Error()})
	}

	return res
}

// The header and the rows of the handler tab, as a table with the default flags.
const (
	tabHeader = "host | id | name | note\n"
	tabRow1   = "h1   | 1  | c    | \n"
	tabRow9   = "h2   | 9  | a    | [u v]\n"
	tabRow10  = "h2   | 10 | b    | x,y\n"
)

// tabTable returns rows below the header of tab, trimmed as String does.
func tabTable(rows ...string) string {
	return strings.TrimSpace(tabHeader + strings.Join(rows, ""))
}

func TestFilter(t *testing.T) {
	isolate(t, append(responseHandlers(), canned("one", func() []Responses {
		return []Responses{{{Host: "h1", Header: []string{"tag"}, Tabular: [][]string{{"a=b"}, {"a~b"}, {"a!=b"}, {"x"}}}}}
	}))...)

	invalid := []batch{{1, "", "Error (local): invalid filter, see help"}}
	one := func(tags ...string) []batch {
		return []batch{{1, "host | tag\nh1   | " + strings.Join(tags, "\nh1   | "), ""}}
	}

	for _, tc := range []struct {
		line string
		want []batch
	}{
		{".filter id=1 tab", []batch{{2, tabTable(tabRow1), ""}}},
		{".filter id=10 tab", []batch{{2, tabTable(tabRow10), ""}}},
		{".filter na=A tab", []batch{{2, tabTable(tabRow9), ""}}},
		{".filter name!=a tab", []batch{{2, tabTable(tabRow1, tabRow10), ""}}},
		{".filter note~U tab", []batch{{2, tabTable(tabRow9), ""}}},
		{".filter note=u tab", []batch{{2, tabTable(tabRow9), ""}}},
		{".filter note!~u tab", []batch{{2, tabTable(tabRow1, tabRow10), ""}}},
		{".filter host=h1 tab", []batch{{1, tabTable(tabRow1), ""}}},
		{".filter host!=h1 tab", []batch{{1, tabTable(tabRow9, tabRow10), ""}}},
		{".filter id~1 .filter name=b tab", []batch{{2, tabTable(tabRow10), ""}}},
		{".filter id=77 tab", []batch{{2, "", ""}}},
		{".filter host=nope tab", []batch{{0, "", ""}}},
		{".filter id=1 empty", []batch{{0, "", ""}}},
		{".filter id=1 none", nil},
		{".filter id=1 ok", []batch{{1, "h1: ok", ""}}},
		{".filter id=1 err", []batch{{1, "", "Error (h1): boom"}}},
		{".filter id=1 differ", []batch{{2, "header mismatch, hosts: h1, h2", ""}}},
		{".filter ho=h1 tab", []batch{{1, "", "Error (local): no such column `ho`"}}},
		{".filter n=a tab", []batch{{1, "", "Error (local): ambiguous column `n`"}}},
		{".filter id tab", invalid},
		{".filter =a one", invalid},
		{".filter !=a one", invalid},
		{".filter ~a one", invalid},
		{".filter !~a one", invalid},
		{".filter tag=a=b one", one("a=b")},
		{".filter tag=a~b one", one("a~b")},
		{".filter tag=a!=b one", one("a!=b")},
		{".filter tag~=b one", one("a!=b", "a=b")},
		{".filter tag~a~ one", one("a~b")},
		{".filter tag!=a=b one", one("a!=b", "a~b", "x")},
		{".filter tag!~a!= one", one("a=b", "a~b", "x")},
		{".filter tag= one", []batch{{1, "", ""}}},
		{".filter a=b=c one", []batch{{1, "", "Error (local): no such column `a`"}}},
	} {
		t.Run(tc.line, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, runBatches(t, tc.line)); diff != "" {
				t.Errorf("batches (-want +got):\n%s", diff)
			}
		})
	}

	for _, line := range []string{".filter a=b", ".filter a=b nosuch"} {
		_, err := ProcessString(line, false)
		if want := "invalid command: `" + line + "`"; err == nil || err.Error() != want {
			t.Errorf("ProcessString(%q) = %v, want the error %q", line, err, want)
		}
	}
}

func TestColumns(t *testing.T) {
	// Two batches, and the first one is from two hosts
	isolate(t, append(responseHandlers(), canned("upper", func() []Responses {
		id := func(host string) *Response {
			return &Response{Host: host, Header: []string{"ID", "Name"}, Tabular: [][]string{{host + "-id", "x"}}}
		}

		return []Responses{{id("h1"), id("h2")}, {id("h3")}}
	}), canned("nn", func() []Responses {
		return []Responses{{{Host: "h1", Header: []string{"name", "names"}, Tabular: [][]string{{"a", "b"}}}}}
	}))...)

	upper := []batch{{2, "host | ID\nh1   | h1-id\nh2   | h2-id", ""}, {1, "host | ID\nh3   | h3-id", ""}}

	for _, tc := range []struct {
		line string
		want []batch
	}{
		{".columns name,id tab", []batch{{2, "host | name | id\nh1   | c    | 1\nh2   | a    | 9\nh2   | b    | 10", ""}}},
		{".columns na tab", []batch{{2, "host | name\nh1   | c\nh2   | a\nh2   | b", ""}}},
		{".columns id,id tab", []batch{{2, "host | id | id\nh1   | 1  | 1\nh2   | 9  | 9\nh2   | 10 | 10", ""}}},
		{".columns na half", []batch{{2, "host | name\nh1   | a", ""}}},
		{".columns name .filter id=10 tab", []batch{{2, "host | name\nh2   | b", ""}}},
		{".filter id=10 .columns name tab", []batch{{1, "", "Error (local): no such column `id`"}}},
		// the outer list gives the order
		{".columns id,name .columns name,id tab", []batch{{2, "host | id | name\nh1   | 1  | c\nh2   | 9  | a\nh2   | 10 | b", ""}}},
		{".columns name,id .columns id,name tab", []batch{{2, "host | name | id\nh1   | c    | 1\nh2   | a    | 9\nh2   | b    | 10", ""}}},
		{".columns NAME,Id tab", []batch{{2, "host | name | id\nh1   | c    | 1\nh2   | a    | 9\nh2   | b    | 10", ""}}},
		{".columns NA tab", []batch{{2, "host | name\nh1   | c\nh2   | a\nh2   | b", ""}}},
		{".columns NAME nn", []batch{{1, "host | name\nh1   | a", ""}}},
		{".columns N tab", []batch{{1, "", "Error (local): ambiguous column `N`"}}},
		{".columns Bogus tab", []batch{{1, "", "Error (local): no such column `Bogus`"}}},
		{".columns id upper", upper},
		{".columns ID upper", upper},
		{".columns i upper", upper},
		{".columns bogus tab", []batch{{1, "", "Error (local): no such column `bogus`"}}},
		{".columns n tab", []batch{{1, "", "Error (local): ambiguous column `n`"}}},
		{".columns id ok", []batch{{1, "h1: ok", ""}}},
		{".columns id err", []batch{{1, "", "Error (h1): boom"}}},
		{".columns id empty", []batch{{0, "", ""}}},
		{".columns id none", nil},
	} {
		t.Run(tc.line, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, runBatches(t, tc.line)); diff != "" {
				t.Errorf("batches (-want +got):\n%s", diff)
			}
		})
	}
}

// The effect of .record and .preprocess is not in the output: see TestRecord
// and TestPreprocessor.
func TestFlagBuiltins(t *testing.T) {
	table := tabTable(tabRow1, tabRow9, tabRow10)

	for _, tc := range []struct {
		name       string
		def, other string
		line       string
		defOut     string
		otherOut   string
	}{
		{".csv", "false", "true", "tab", table, "host,id,name,note\nh1,1,c,\nh2,9,a,[u v]\nh2,10,b,\"x,y\""},
		{".json", "false", "true", "ok", "h1: ok", `[{"Host":"h1","Response":"ok","Header":null,"Tabular":null,"Error":"","Data":null}]`},
		{".headers", "true", "false", "tab", table, "h1   | 1  | c  | \nh2   | 9  | a  | [u v]\nh2   | 10 | b  | x,y"},
		{".annotate", "true", "false", "ok", "h1: ok", "ok"},
		{".sort", "true", "false", "tab", table, tabTable(tabRow10, tabRow9, tabRow1)},
		{".compress", "true", "false", "simple", "h3: other\nh[1-2]: ok", "h1: ok\nh2: ok\nh3: other"},
		{".record", "true", "false", "ok", "h1: ok", "h1: ok"},
		{".preprocess", "true", "false", "ok", "h1: ok", "h1: ok"},
		{".width", "50", "4", "tab", table, strings.Replace(table, "[u v]", "[...", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t, responseHandlers()...)

			query := func(want string) {
				t.Helper()

				got := runLine(t, tc.name)
				if diff := cmp.Diff([]Responses{{{Host: "local", Response: want}}}, got); diff != "" {
					t.Errorf("%s (-want +got):\n%s", tc.name, diff)
				}
			}
			set := func(v string) {
				t.Helper()

				got := runLine(t, tc.name+" "+v)
				if diff := cmp.Diff([]Responses{{{Host: "local"}}}, got); diff != "" {
					t.Errorf("%s %s (-want +got):\n%s", tc.name, v, diff)
				}
			}
			render := func(line, want string) {
				t.Helper()

				if got := runLine(t, line)[0].String(); got != want {
					t.Errorf("%s gives\n%s\nwant\n%s", line, got, want)
				}
			}

			query(tc.def)
			render(tc.line, tc.defOut)
			render(tc.name+" "+tc.other+" "+tc.line, tc.otherOut)
			query(tc.def)

			set(tc.other)
			query(tc.other)
			render(tc.line, tc.otherOut)
			render(tc.name+" "+tc.def+" "+tc.line, tc.defOut)
			query(tc.other)

			set(tc.def)
			query(tc.def)
			render(tc.line, tc.defOut)

			if tc.name == ".width" {
				// 0 is a valid width: it turns the limit off
				set("0")
				query("0")

				return
			}

			for _, line := range []string{tc.name + " x", tc.name + " x tab"} {
				if _, err := ProcessString(line, false); err == nil {
					t.Errorf("ProcessString(%q) gives no error", line)
				}
			}
		})
	}
}

// The new default of .record and .preprocess is in the commands that compile after it.
func TestDefaultsOfCompiledCommand(t *testing.T) {
	isolate(t, canned("ok", nil))

	for _, tc := range []struct {
		line               string
		record, preprocess bool
	}{
		{"# no change", true, true},
		{".record false", false, true},
		{".preprocess false", false, false},
		{".record true", true, false},
		{".preprocess true", true, true},
	} {
		runLine(t, tc.line)

		if c := MustCompile("ok"); c.Record != tc.record || c.Preprocess != tc.preprocess {
			t.Errorf("after %q: Record is %v and Preprocess is %v, want %v and %v", tc.line, c.Record, c.Preprocess, tc.record, tc.preprocess)
		}
	}
}

// CSV mode and JSON mode replace each other, and one does not turn off the other.
func TestOutputModes(t *testing.T) {
	isolate(t)

	for _, tc := range []struct{ line, csv, json string }{
		{".csv true", "true", "false"},
		{".json true", "false", "true"},
		{".csv false", "false", "true"},
		{".csv true", "true", "false"},
		{".csv false", "false", "false"},
	} {
		runLine(t, tc.line)

		csv, json := runLine(t, ".csv")[0][0].Response, runLine(t, ".json")[0][0].Response
		if csv != tc.csv || json != tc.json {
			t.Errorf("after %q: .csv is %s and .json is %s, want %s and %s", tc.line, csv, json, tc.csv, tc.json)
		}
	}
}

func TestNestedFlags(t *testing.T) {
	isolate(t, responseHandlers()...)

	invalidWidth := func(v string) []batch {
		return []batch{{1, "", "Error (local): invalid width `" + v + "`, expected integer >= 0"}}
	}

	for _, tc := range []struct {
		line string
		want []batch
	}{
		{".csv true .csv false ok", []batch{{1, "h1: ok", ""}}},
		{".csv false tab", []batch{{2, tabTable(tabRow1, tabRow9, tabRow10), ""}}},
		{".headers false empty", []batch{{0, "", ""}}},
		{".width 4 empty", []batch{{0, "", ""}}},
		{".width -1", invalidWidth("-1")},
		{".width foo tab", invalidWidth("foo")},
	} {
		if diff := cmp.Diff(tc.want, runBatches(t, tc.line)); diff != "" {
			t.Errorf("%s (-want +got):\n%s", tc.line, diff)
		}
	}
}

func TestEnvBuiltin(t *testing.T) {
	const name = "MM_MINICLI_TEST"

	isolate(t)
	t.Setenv(name, "old")

	if got := runLine(t, ".env "+name)[0][0].Response; got != "old" {
		t.Errorf(".env %s = %q, want %q", name, got, "old")
	}

	all := runLine(t, ".env")[0][0]
	if diff := cmp.Diff([]string{"key", "value"}, all.Header); diff != "" {
		t.Errorf(".env header (-want +got):\n%s", diff)
	}

	if !slices.ContainsFunc(all.Tabular, func(row []string) bool { return slices.Equal(row, []string{name, "old"}) }) {
		t.Errorf(".env has no row for %s", name)
	}

	if got := runLine(t, `.env `+name+` "a new"`)[0].Error(); got != "" {
		t.Errorf("setting %s: %s", name, got)
	}

	if got := os.Getenv(name); got != "a new" {
		t.Errorf("%s = %q after the set, want %q", name, got, "a new")
	}

	if got := runLine(t, `.env `+name+` ""`)[0].Error(); got != "" {
		t.Errorf("removing %s: %s", name, got)
	}

	if got, ok := os.LookupEnv(name); ok {
		t.Errorf("%s = %q after the removal", name, got)
	}

	if got := runLine(t, `.env "a=b" c`)[0].Error(); got == "" {
		t.Error("no error for a name with an equals sign")
	}
}

func TestAliasBuiltin(t *testing.T) {
	isolate(t)

	list := func(want ...[]string) {
		t.Helper()

		r := runLine(t, ".alias")[0][0]
		slices.SortFunc(r.Tabular, slices.Compare)

		if diff := cmp.Diff(&Response{Host: "local", Header: []string{"alias", "expansion"}, Tabular: want}, r); diff != "" {
			t.Errorf(".alias (-want +got):\n%s", diff)
		}
	}
	change := func(line, want string) {
		t.Helper()

		if diff := cmp.Diff([]batch{{1, "", want}}, runBatches(t, line)); diff != "" {
			t.Errorf("%s (-want +got):\n%s", line, diff)
		}
	}

	list()
	change(".alias x=tab", "")
	change(".alias y=a=b", "")
	change(".alias foo", "Error (local): expected alias of format `alias=expansion`")
	list([]string{"x", "tab"}, []string{"y", "a=b"})

	for in, want := range map[string]string{
		"x":       "tab",
		"x -a b":  "tab -a b",
		"y x":     "a=b x",
		" \tx b ": "tab b",
		"xy":      "xy",
		" xy ":    " xy ",
		"":        "",
	} {
		if got := ExpandAliases(in); got != want {
			t.Errorf("ExpandAliases(%q) = %q, want %q", in, got, want)
		}
	}

	change(".unalias x", "")
	change(".unalias nosuch", "")
	list([]string{"y", "a=b"})
}

// An alias lost the quotes, so its expansion had other arguments than the text of the user.
func TestAliasKeepsRawText(t *testing.T) {
	for line, want := range map[string]string{
		`.alias x=echo "a  b"`:               `echo "a  b"`,
		`.alias x=echo 'a  b'  c`:            `echo 'a  b'  c`,
		`.alias x=echo "" \\ a=b`:            `echo "" \\ a=b`,
		` .al  x=echo "#a" # c "="`:          `echo "#a"`,
		`.alias x=echo "a  b"#c`:             `echo "a  b"`,
		"\t.alias x=echo é\u00a0\"\u00a0\" ": "echo é\u00a0\"\u00a0\"",
		"\t.alias x=echo \xff \"a  b\" # c":  "echo \xff \"a  b\"",
		`.record false .alias x=echo "a  b"`: `echo "a  b"`,
		`.alias "x"=echo "a  b"`:             `echo "a  b"`,
		`.alias x=.filter "note=u v" tab`:    `.filter "note=u v" tab`,

		// one pair of quotes around the whole alias, as in minimega -e .alias "x=echo a"
		`.alias "x=echo a"`: "echo a",
		`.alias 'x=echo a'`: "echo a",

		// one pair of quotes around the whole expansion, as in bash
		`.alias x="echo a"`:               "echo a",
		`.alias x='echo a' # c`:           "echo a",
		`.alias x="echo \"a  b\""`:        `echo "a  b"`,
		`.record false .alias x="echo a"`: "echo a",
		`.alias x="echo" "a  b"`:          `"echo" "a  b"`,
		".alias x=echo a\t# note":         "echo a",
	} {
		isolate(t, responseHandlers()...)

		if got := runLine(t, line)[0].Error(); got != "" {
			t.Errorf("%s: %s", line, got)
		}

		if got := ExpandAliases("x"); got != want {
			t.Errorf("after %q, x expands to %q, want %q", line, got, want)
		}

		if diff := cmp.Diff([][]string{{"x", want}}, runLine(t, ".alias")[0][0].Tabular); diff != "" {
			t.Errorf("the list after %q (-want +got):\n%s", line, diff)
		}
	}

	isolate(t, responseHandlers()...)
	runLine(t, `.alias x=.filter "note=u v" tab`)

	if diff := cmp.Diff([]batch{{2, tabTable(tabRow9), ""}}, runBatches(t, ExpandAliases(" x "))); diff != "" {
		t.Errorf("batches of the alias (-want +got):\n%s", diff)
	}
}

// An alias expands one time, also when its expansion starts with an alias.
func TestAliasExpandsOnce(t *testing.T) {
	isolate(t)

	runLine(t, ".alias x=y a")
	runLine(t, ".alias y=x b")

	if got, want := ExpandAliases("x c"), "y a c"; got != want {
		t.Errorf("x c expands to %q, want %q", got, want)
	}
}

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

// The name that the first batch resolves is the one that the next batch looks for.
func TestColumnsKeepsResolvedName(t *testing.T) {
	isolate(t, canned("two", func() []Responses {
		return []Responses{
			{{Host: "h1", Header: []string{"name"}, Tabular: [][]string{{"a"}}}},
			{{Host: "h2", Header: []string{"name", "native"}, Tabular: [][]string{{"b", "c"}}}},
		}
	}))

	want := []batch{{1, "host | name\nh1   | a", ""}, {1, "host | name\nh2   | b", ""}}
	if diff := cmp.Diff(want, runBatches(t, ".columns na two")); diff != "" {
		t.Errorf("batches (-want +got):\n%s", diff)
	}
}

// A name that the first batch resolves is not in the next batch, so the text of the user decides.
func TestColumnsResolvesEachBatch(t *testing.T) {
	isolate(t, canned("two", func() []Responses {
		return []Responses{
			{{Host: "h1", Header: []string{"names"}, Tabular: [][]string{{"a"}}}},
			{{Host: "h2", Header: []string{"name"}, Tabular: [][]string{{"b"}}}},
			{{Host: "h3", Header: []string{"id"}, Tabular: [][]string{{"c"}}}},
		}
	}))

	want := []batch{{1, "host | names\nh1   | a", ""}, {1, "host | name\nh2   | b", ""}, {1, "", "Error (local): no such column `na`"}}
	if diff := cmp.Diff(want, runBatches(t, ".columns na two")); diff != "" {
		t.Errorf("batches (-want +got):\n%s", diff)
	}
}

// Hosts of one batch share a header, so a host without the resolved column is an error.
func TestColumnsOneBatch(t *testing.T) {
	isolate(t, canned("mixed", func() []Responses {
		return []Responses{{
			{Host: "h0", Response: "ok"},
			{Host: "h1", Header: []string{"id"}, Tabular: [][]string{{"7"}}},
			{Host: "h2", Header: []string{"ip"}, Tabular: [][]string{{"8"}}},
		}}
	}))

	want := []batch{{1, "", "Error (local): no such column `id`"}}
	if diff := cmp.Diff(want, runBatches(t, ".columns i mixed")); diff != "" {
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

func FuzzParseFilter(f *testing.F) {
	for _, s := range []string{"state=running", "state!=running", "State~Run", "state!~run", "a=b=c", "", "=", "a=b~c", "a~b!=c", "!=a", "é=É"} {
		f.Add(s, "[x running]")
	}

	f.Fuzz(func(t *testing.T, s, cell string) {
		flt, err := parseFilter(s)
		if err != nil {
			return
		}

		op := "="
		if flt.Fuzzy {
			op = "~"
		}
		if flt.Negate {
			op = "!" + op
		}

		if got := flt.Col + op + flt.Val; got != strings.ToLower(s) {
			t.Fatalf("parseFilter(%q) has the parts of %q", s, got)
		}

		inverse := flt
		inverse.Negate = !flt.Negate

		if flt.Col == "" || strings.ContainsAny(flt.Col, "=~") {
			t.Fatalf("parseFilter(%q) has the column %q", s, flt.Col)
		}

		if flt.Match(cell) == inverse.Match(cell) {
			t.Fatalf("%+v and its inverse agree on %q", flt, cell)
		}

		if flt.Match(flt.Val) == flt.Negate {
			t.Fatalf("%+v gives %v for its own value", flt, flt.Negate)
		}
	})
}
