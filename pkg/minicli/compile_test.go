// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minicli

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

func TestCompileAmbiguous(t *testing.T) {
	var hs []*Handler
	for _, p := range []string{"x foo", "x <a>", "y foo", "y fob", "z foo", "z fool", "w <foo,x>", "w food", "v <on,off>", "sa pq ab", "sa pq ac", "sb pr ad", "sb pr ae", "t ab <x>...", "t ac <x>..."} {
		hs = append(hs, canned(p, func() []Responses { return []Responses{{{Response: p}}} }))
	}

	isolate(t, hs...)

	for line, want := range map[string]string{
		"x bar": "x <a>",
		"y foo": "y foo",
		"z foo": "z foo", // the full word wins over the prefix of another word
	} {
		if got := runLine(t, line)[0][0].Response; got != want {
			t.Errorf("%q runs the pattern %q, want %q", line, got, want)
		}
	}

	for line, want := range map[string]string{
		// both patterns match all the words in full
		"x foo": "invalid command: `x foo` is ambiguous: `x <a>`, `x foo`",
		"y fo":  "invalid command: `y fo` is ambiguous: `y fob`, `y foo`",
		"z fo":  "invalid command: `z fo` is ambiguous: `z foo`, `z fool`",
		"w fo":  "invalid command: `w fo` is ambiguous: `w <foo,x>`, `w food`",
		// two choices of one pattern
		"v o": "invalid command: `v o` is ambiguous: `v <on,off>`",
		// each branch is ambiguous below its first word
		"s p a":            "invalid command: `s p a` is ambiguous: `sa pq ab`, `sa pq ac`, `sb pr ad`, `sb pr ae`",
		"t a v":            "invalid command: `t a v` is ambiguous: `t ab <x>...`, `t ac <x>...`",
		".csv true y fo":   "invalid command: `.csv true y fo` is ambiguous: `y fob`, `y foo`",
		".c true y foo":    "invalid command: `.c true y foo` is ambiguous: `.columns <columns as csv> (command)`, `.compress <true,false> (command)`, `.csv <true,false> (command)`",
		".c":               "invalid command: `.c` is ambiguous: `.compress [true,false]`, `.csv [true,false]`",
		".csv true nosuch": "invalid command: `.csv true nosuch`",
		".c true nosuch":   "invalid command: `.c true nosuch`",
		"nosuch":           "invalid command: `nosuch`",
		"x 'foo":           "missing terminal '",
	} {
		if c, err := Compile(line); c != nil || err == nil || err.Error() != want {
			t.Errorf("Compile(%q) = %v, %v, want the error %q", line, c, err, want)
		}

		if _, err := ProcessString(line, false); err == nil || err.Error() != want {
			t.Errorf("ProcessString(%q) = %v, want the error %q", line, err, want)
		}
	}
}

func TestCompileChoicePrefix(t *testing.T) {
	isolate(t)

	for line, want := range map[string]map[string]bool{
		".csv t": {"true": true},
		".csv f": {"false": true},
		".csv":   {},
	} {
		c, err := Compile(line)
		if err != nil {
			t.Fatal(err)
		}

		if diff := cmp.Diff(want, c.BoolArgs); diff != "" {
			t.Errorf("Compile(%q).BoolArgs (-want +got):\n%s", line, diff)
		}
	}
}

// An empty argument matched each literal and each choice as a prefix.
func TestEmptyArgument(t *testing.T) {
	isolate(t,
		canned("lone", nil),
		canned("vm info", nil),
		canned("pick <only,>", nil),
		canned("maybe [only,]", nil),
		canned("exec <command>...", nil),
		canned("name <name>", nil),
		canned("wrap (command)", nil),
	)

	for _, line := range []string{`""`, `''`, `"" info`, `vm ""`, `pick ""`, `maybe ""`, `wrap ""`, `wrap vm ""`} {
		if c, err := Compile(line); c != nil || err == nil || err.Error() != "invalid command: `"+line+"`" {
			t.Errorf("Compile(%q) = %v, %v, want an invalid command", line, c, err)
		}
	}

	for _, line := range []string{`""`, `vm ""`, `pick ""`} {
		if got, want := Help(line), "no help entry for `"+line+"`"; got != want {
			t.Errorf("Help(%q) = %q, want %q", line, got, want)
		}
	}

	if got := MustCompile(`name ""`).StringArgs; !cmp.Equal(got, map[string]string{"name": ""}) {
		t.Errorf("the arguments of an empty name are %q", got)
	}

	if got := MustCompile(`exec "" a ""`).ListArgs; !cmp.Equal(got, map[string][]string{"command": {"", "a", ""}}) {
		t.Errorf("the arguments of a list with empty items are %q", got)
	}

	for line, want := range map[string][]string{
		"vm ":   {"info"},
		`vm ""`: {"info"},
		"pick ": {"only"},

		// the empty word is complete, so no line that starts with it compiles
		`"" in`:      {},
		`"" `:        {},
		`wrap "" in`: {},
		`pick "" `:   {},
		`name "" `:   {},
		`wrap vm ""`: {"info"},
	} {
		if got := Suggest(line); !slices.Equal(got, want) {
			t.Errorf("Suggest(%q) = %q, want %q", line, got, want)
		}
	}

	if got, want := len(Suggest("")), len(builtinCLIHandlers)+7; got != want {
		t.Errorf("Suggest of an empty line gives %d words, want %d", got, want)
	}
}

func TestMustCompilef(t *testing.T) {
	isolate(t, canned("echo <text>", nil))

	if got := MustCompilef("echo %q", "a b").StringArgs["text"]; got != "a b" {
		t.Errorf("the argument is %q, want %q", got, "a b")
	}
}

func TestSuggest(t *testing.T) {
	var asked [][]string

	record := func(raw, key, prefix string) []string {
		asked = append(asked, []string{raw, key, prefix})
		return []string{prefix + "!"}
	}

	isolate(t,
		canned("tab", nil),
		canned("tabs", nil),
		&Handler{Patterns: []string{"leaf <x>"}, Suggest: record},
		&Handler{Patterns: []string{"ls <f>..."}, Suggest: record},
	)

	for _, tc := range []struct {
		line  string
		want  []string
		asked [][]string // the calls of the Suggest callbacks
	}{
		{".c", []string{".columns", ".compress", ".csv"}, nil},
		{".csv ", []string{"false", "true"}, nil},
		{".csv t", []string{"true"}, nil},
		{".csv x", nil, nil},
		{".csv true ta", []string{"tab", "tabs"}, nil},
		{".filter x ta", []string{"tab", "tabs"}, nil},
		{"tab ", nil, nil},
		{"nosuch ", nil, nil},
		{"'", nil, nil},
		{"leaf a", []string{"a!"}, [][]string{{"leaf a", "x", "a"}}},
		{"ls ", []string{"!"}, [][]string{{"ls ", "f", ""}}},
		{"ls a ", nil, nil},
	} {
		asked = nil

		got := Suggest(tc.line)
		slices.Sort(got)

		if !slices.Equal(got, tc.want) {
			t.Errorf("Suggest(%q) = %q, want %q", tc.line, got, tc.want)
		}

		if diff := cmp.Diff(tc.asked, asked); diff != "" {
			t.Errorf("Suggest(%q): calls of the callbacks (-want +got):\n%s", tc.line, diff)
		}
	}
}

// helpList returns the patterns and the help texts in a list from Help, or nil if help is not a list.
func helpList(help string) map[string]string {
	lines := strings.Split(strings.TrimSpace(help), "\n")
	if lines[0] != "Display help on a command. Here is a list of commands:" {
		return nil
	}

	res := map[string]string{}
	for _, line := range lines[1:] {
		pattern, text, _ := strings.Cut(line, ":")
		res[strings.TrimSpace(pattern)] = strings.TrimSpace(text)
	}

	return res
}

func TestHelp(t *testing.T) {
	isolate(t,
		&Handler{Patterns: []string{"leaf <x> end"}, HelpShort: "a leaf", HelpLong: "\nAll about leaves.\n"},
		&Handler{Patterns: []string{"list [a]..."}, HelpShort: "a list"},
		&Handler{Patterns: []string{"one a"}, HelpShort: "one with a", HelpLong: "All about one."},
		&Handler{Patterns: []string{"one b"}, HelpShort: "one with b"},
		&Handler{Patterns: []string{"two a"}, HelpShort: "two with a"},
		&Handler{Patterns: []string{"two b"}, HelpShort: "two with b"},
		&Handler{Patterns: []string{"pick [red,blue]"}, HelpShort: "a pick"},
		&Handler{Patterns: []string{"need <a>..."}, HelpShort: "a need"},
		&Handler{Patterns: []string{"run"}, HelpShort: "a run"},
		&Handler{Patterns: []string{"run <a>..."}, HelpShort: "a run with arguments"},
		&Handler{Patterns: []string{"wrap <x> (command)"}, HelpShort: "a wrap"},
	)

	all := map[string]string{}
	for _, h := range handlers {
		for _, p := range h.Patterns {
			all[p] = h.HelpShort
		}
	}

	if diff := cmp.Diff(all, helpList(Help(""))); diff != "" {
		t.Errorf("Help of an empty line (-want +got):\n%s", diff)
	}

	two := map[string]string{"two a": "two with a", "two b": "two with b"}
	if diff := cmp.Diff(two, helpList(Help("two"))); diff != "" {
		t.Errorf("Help(%q) (-want +got):\n%s", "two", diff)
	}

	// The usage lines of two handlers have no fixed order
	one := strings.Split(Help("one"), "\n")
	if len(one) > 3 {
		slices.Sort(one[1:3])
	}

	if diff := cmp.Diff([]string{"Usage:", "\tone a", "\tone b", "", "All about one."}, one); diff != "" {
		t.Errorf("Help(%q) (-want +got):\n%s", "one", diff)
	}

	for line, want := range map[string]string{
		"leaf":     "Usage:\n\tleaf <x> end\n\nAll about leaves.",
		"leaf v e": "Usage:\n\tleaf <x> end\n\nAll about leaves.",
		"list a":   "Usage:\n\tlist [a]...\n\na list",
		"nosuch":   "no help entry for `nosuch`",

		"pick red":       "Usage:\n\tpick [red,blue]\n\na pick",
		"pick b":         "Usage:\n\tpick [red,blue]\n\na pick",
		"pick green":     "no help entry for `pick green`",
		"pick red x":     "no help entry for `pick red x`",
		"need":           "Usage:\n\tneed <a>...\n\na need",
		"need b c":       "Usage:\n\tneed <a>...\n\na need",
		"run b":          "Usage:\n\trun <a>...\n\na run with arguments",
		"wrap v":         "Usage:\n\twrap <x> (command)\n\na wrap",
		"wrap v two a":   "Usage:\n\twrap <x> (command)\n\na wrap",
		"wrap v wrap v ": "Usage:\n\twrap <x> (command)\n\na wrap",

		"'": "unable to parse `'`: missing terminal '",
	} {
		if got := Help(line); got != want {
			t.Errorf("Help(%q) = %q, want %q", line, got, want)
		}
	}

	for line, want := range map[string]string{
		".csv true":          "Usage:\n\t.csv [true,false]\n\t.csv <true,false> (command)\n",
		".csv true two a":    "Usage:\n\t.csv [true,false]\n\t.csv <true,false> (command)\n",
		".filter x=y two a":  "Usage:\n\t.filter <filter> (command)\n",
		".columns x .csv t ": "Usage:\n\t.columns <columns as csv> (command)\n",
	} {
		if got := Help(line); !strings.HasPrefix(got, want) {
			t.Errorf("Help(%q) = %q, want it to start with %q", line, got, want)
		}
	}
}

func TestValidate(t *testing.T) {
	isolate(t)

	if err := Validate(); err != nil {
		t.Errorf("the builtins are not valid: %v", err)
	}

	for _, tc := range []struct {
		a, b      string
		ambiguous bool
		conflict  bool // Register does not accept the two patterns
	}{
		{"a <x>", "a b", true, false},
		{"a <b,c>", "a c", true, false},
		{"a <x>...", "a b c", true, false},
		{"a (command)", "a b", true, false},
		{"a [b,c]", "a <d,c>", true, false},
		{"a [x]", "a", true, true},
		{"a", "a [x]", true, true},
		{"a [x]", "a [y]...", true, true},
		{"a b", "a c", false, false},
		{"a b", "a b c", false, false},
		{"a [b,c]", "a d", false, false},
		{"a <x> b", "a <y> c", false, false},
	} {
		t.Run(tc.a+" and "+tc.b, func(t *testing.T) {
			a, b := parsedHandler(t, tc.a), parsedHandler(t, tc.b)

			// Validate looks at the patterns in any order, so look at both orders here
			ab, ba := ambiguous(a.PatternItems[0], b.PatternItems[0]), ambiguous(b.PatternItems[0], a.PatternItems[0])
			if ab != tc.ambiguous || ba != tc.ambiguous {
				t.Errorf("ambiguous is %v, and %v in the other order, want %v", ab, ba, tc.ambiguous)
			}

			Reset()
			handlers = []*Handler{a, b}

			err := Validate()
			if !tc.ambiguous && err != nil {
				t.Errorf("Validate: %v", err)
			}

			if tc.ambiguous && (err == nil || !strings.HasPrefix(err.Error(), "ambiguous patterns: ") ||
				!strings.Contains(err.Error(), "`"+tc.a+"`") || !strings.Contains(err.Error(), "`"+tc.b+"`")) {
				t.Errorf("Validate = %v, want an error that names both patterns", err)
			}

			Reset()
			MustRegister(canned(tc.a, nil))

			if err := Register(canned(tc.b, nil)); (err != nil) != tc.conflict {
				t.Errorf("Register = %v, want an error: %v", err, tc.conflict)
			}
		})
	}

	Reset()
	handlers = []*Handler{parsedHandler(t, "a"), parsedHandler(t, "a")}

	if err := Validate(); err == nil || err.Error() != "duplicate pattern: `a`" {
		t.Errorf("Validate with the same pattern two times = %v", err)
	}

	Reset()
	MustRegister(canned("a", nil))

	if err := Register(canned("a", nil)); err == nil {
		t.Error("Register accepts the same pattern two times")
	}
}

// parsedHandler returns a handler with its pattern parsed, without registering it.
func parsedHandler(t *testing.T, pattern string) *Handler {
	t.Helper()

	h := canned(pattern, nil)
	if err := h.parsePatterns(); err != nil {
		t.Fatal(err)
	}

	return h
}

func TestMustRegisterPanics(t *testing.T) {
	isolate(t)

	defer func() {
		if recover() == nil {
			t.Error("no panic for a bad pattern")
		}
	}()

	MustRegister(canned("a <b", nil))
}

// Register panicked on a handler with no patterns, and accepted a pattern that made Compile recurse with no end.
func TestRegisterRejects(t *testing.T) {
	for _, tc := range []struct {
		name     string
		patterns []string
		want     string
	}{
		{"no patterns", nil, "handler has no patterns"},
		{"nested command first", []string{"ok", "(command)"}, "pattern starts with a nested command: `(command)`"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)

			err := Register(&Handler{Patterns: tc.patterns})
			if err == nil || err.Error() != tc.want {
				t.Errorf("Register(%q) = %v, want the error %q", tc.patterns, err, tc.want)
			}
		})
	}
}

// Help("") sorted the shared slice of handlers while other goroutines could read it.
func TestHelpKeepsHandlerOrder(t *testing.T) {
	isolate(t, canned("zz", nil), canned("aa", nil))

	before, err := Doc()
	if err != nil {
		t.Fatal(err)
	}

	Help("")

	after, err := Doc()
	if err != nil {
		t.Fatal(err)
	}

	if before != after {
		t.Errorf("Help changed the order of the handlers from\n%s\nto\n%s", before, after)
	}
}

// The time to compile nested commands with short prefixes grew three times with each level.
func TestNestedCompileEnds(t *testing.T) {
	isolate(t)

	line := strings.Repeat(".c true ", 16) + "nosuch"

	polltest.Within(t, "Compile of 16 nested commands", func() {
		if c, err := Compile(line); err == nil {
			t.Errorf("Compile(%q) = %v, want an error", line, c)
		}
	})
}

// Suggest looked at each nested command two times at each level.
func TestNestedSuggestOnce(t *testing.T) {
	calls := 0

	isolate(t, canned("wrap (command)", nil), &Handler{
		Patterns: []string{"leaf <x>"},
		Suggest: func(_, _, prefix string) []string {
			calls++
			return []string{prefix + "bc"}
		},
	})

	line := strings.Repeat("wrap ", 10) + "leaf a"
	if diff := cmp.Diff([]string{"abc"}, Suggest(line)); diff != "" {
		t.Errorf("Suggest(%q) (-want +got):\n%s", line, diff)
	}

	if calls != 1 {
		t.Errorf("Suggest(%q) called the handler %d times, want 1", line, calls)
	}
}

// genItem is one item of a generated pattern: its text, and what lexPattern must make of it.
type genItem struct {
	text    string
	kind    itemType
	key     string
	options []string // the words that match a literal or a choice
}

// example returns a word that matches the item.
func (i genItem) example() string {
	if i.options != nil {
		return i.options[0]
	}

	return "v"
}

type genPattern struct {
	id    int
	items []genItem
}

func (p genPattern) String() string {
	var words []string
	for _, i := range p.items {
		words = append(words, i.text)
	}

	return strings.Join(words, " ")
}

func (p genPattern) nested() bool {
	return p.items[len(p.items)-1].kind == commandItem
}

// drawPatterns draws 1 to 6 patterns with items of each type. The first words
// are distinct and of equal length, so no line matches two patterns.
func drawPatterns(t *rapid.T) []genPattern {
	word := rapid.StringMatching(`[a-z]{3}`)
	options := rapid.SliceOfNDistinct(word, 2, 3, rapid.ID)

	var res []genPattern

	for id, first := range rapid.SliceOfNDistinct(word, 1, 6, rapid.ID).Draw(t, "first words") {
		p := genPattern{id: id, items: []genItem{{first, literalItem, "", []string{first}}}}

		for i := range rapid.IntRange(0, 3).Draw(t, "middle items") {
			key := fmt.Sprintf("k%d", i)

			switch rapid.IntRange(0, 2).Draw(t, "kind") {
			case 0:
				w := word.Draw(t, "literal")
				p.items = append(p.items, genItem{w, literalItem, "", []string{w}})
			case 1:
				p.items = append(p.items, genItem{"<" + key + " some text>", stringItem, key, nil})
			case 2:
				o := options.Draw(t, "options")
				p.items = append(p.items, genItem{"<" + strings.Join(o, ",") + ">", choiceItem, "", o})
			}
		}

		switch rapid.IntRange(0, 5).Draw(t, "last item") {
		case 0:
			p.items = append(p.items, genItem{"<rest>...", listItem, "rest", nil})
		case 1:
			p.items = append(p.items, genItem{"[rest]...", listItem | optionalItem, "rest", nil})
		case 2:
			p.items = append(p.items, genItem{"[last]", stringItem | optionalItem, "last", nil})
		case 3:
			o := options.Draw(t, "options")
			p.items = append(p.items, genItem{"[" + strings.Join(o, ",") + "]", choiceItem | optionalItem, "", o})
		case 4:
			p.items = append(p.items, genItem{"(command)", commandItem, "command", nil})
		}

		res = append(res, p)
	}

	return res
}

// registerPatterns registers one handler for each pattern, which responds with its id.
func registerPatterns(t *rapid.T, patterns []genPattern) {
	Reset()

	for _, p := range patterns {
		id := strconv.Itoa(p.id)

		if err := Register(canned(p.String(), func() []Responses { return []Responses{{{Response: id}}} })); err != nil {
			t.Fatalf("Register(%q): %v", p, err)
		}
	}
}

// parsed is a compiled command as data: the id of its pattern, and its arguments.
type parsed struct {
	ID      int
	Strings map[string]string
	Bools   map[string]bool
	Lists   map[string][]string
	Sub     *parsed
}

func parsedCommand(c *Command) *parsed {
	if c == nil {
		return nil
	}

	out := make(chan Responses, 1)
	c.Call(c, out)

	id, err := strconv.Atoi((<-out)[0].Response)
	if err != nil {
		panic(err)
	}

	return &parsed{ID: id, Strings: c.StringArgs, Bools: c.BoolArgs, Lists: c.ListArgs, Sub: parsedCommand(c.Subcommand)}
}

// drawLine draws the items of a line that matches p, and the command that they
// must compile to. depth limits the nested commands.
func drawLine(t *rapid.T, patterns []genPattern, p genPattern, depth int) (inputItems, *parsed) {
	line := inputItems{}
	want := &parsed{ID: p.id, Strings: map[string]string{}, Bools: map[string]bool{}, Lists: map[string][]string{}}

	for i, item := range p.items {
		if item.kind&optionalItem != 0 && rapid.Bool().Draw(t, "omit the optional item") {
			break
		}

		switch item.kind &^ optionalItem {
		case literalItem:
			w := item.options[0]
			if i > 0 {
				w = w[:rapid.IntRange(1, len(w)).Draw(t, "prefix length")]
			}

			line = append(line, inputItem{w})
		case stringItem:
			v := argGen.Draw(t, item.key)
			want.Strings[item.key] = v
			line = append(line, inputItem{v})
		case choiceItem:
			w := rapid.SampledFrom(item.options).Draw(t, "choice")
			want.Bools[w] = true
			line = append(line, inputItem{w})
		case listItem:
			vs := rapid.SliceOfN(argGen, 1, 3).Draw(t, "list")
			want.Lists[item.key] = vs

			for _, v := range vs {
				line = append(line, inputItem{v})
			}
		case commandItem:
			subs := patterns
			if depth == 0 {
				subs = slices.DeleteFunc(slices.Clone(patterns), genPattern.nested)
			}

			if len(subs) == 0 {
				t.Skip("no pattern can end the nested commands")
			}

			var sub inputItems
			sub, want.Sub = drawLine(t, patterns, rapid.SampledFrom(subs).Draw(t, "nested pattern"), depth-1)
			line = append(line, sub...)
		}
	}

	return line, want
}

// Exact property: a line that is built from a pattern compiles to that pattern,
// with the same arguments and nested commands, and the Original of a nested
// command compiles to the same command.
func TestCompileFindsPattern(t *testing.T) {
	isolate(t)

	rapid.Check(t, func(t *rapid.T) {
		patterns := drawPatterns(t)
		registerPatterns(t, patterns)

		items, want := drawLine(t, patterns, rapid.SampledFrom(patterns).Draw(t, "pattern"), 2)
		line := items.String()

		c, err := Compile(line)
		if err != nil {
			t.Fatalf("Compile(%q): %v", line, err)
		}

		if diff := cmp.Diff(want, parsedCommand(c)); diff != "" {
			t.Fatalf("Compile(%q) (-want +got):\n%s", line, diff)
		}

		for s, want := c.Subcommand, want.Sub; s != nil; s, want = s.Subcommand, want.Sub {
			again, err := Compile(s.Original)
			if err != nil {
				t.Fatalf("Compile(%q), nested in %q: %v", s.Original, line, err)
			}

			if diff := cmp.Diff(want, parsedCommand(again)); diff != "" {
				t.Fatalf("Compile(%q), nested in %q (-want +got):\n%s", s.Original, line, diff)
			}
		}
	})
}

// Exact property: Suggest completes a part of a literal or a choice to that
// word, and each suggestion starts with the typed part and starts the rest of a
// line that compiles.
func TestSuggestLeadsToCommand(t *testing.T) {
	isolate(t)

	rapid.Check(t, func(t *rapid.T) {
		patterns := slices.DeleteFunc(drawPatterns(t), genPattern.nested)
		if len(patterns) == 0 {
			t.Skip("each pattern has a nested command")
		}

		registerPatterns(t, patterns)

		p := rapid.SampledFrom(patterns).Draw(t, "pattern")
		k := rapid.IntRange(0, len(p.items)-1).Draw(t, "complete words")

		head := ""
		for _, item := range p.items[:k] {
			head += item.example() + " "
		}

		word := ""
		if options := p.items[k].options; options != nil {
			word = rapid.SampledFrom(options).Draw(t, "word")
		}

		typed := word[:rapid.IntRange(0, len(word)).Draw(t, "typed length")]

		got := Suggest(head + typed)
		if word != "" && !slices.Contains(got, word) {
			t.Fatalf("Suggest(%q) = %q, want %q in it", head+typed, got, word)
		}

		compiles := func(suggestion string) bool {
			return slices.ContainsFunc(patterns, func(p genPattern) bool {
				if len(p.items) <= k {
					return false
				}

				line := head + suggestion
				for _, item := range p.items[k+1:] {
					line += " " + item.example()
				}

				_, err := Compile(line)

				return err == nil
			})
		}

		for _, s := range got {
			if !strings.HasPrefix(s, typed) || !compiles(s) {
				t.Fatalf("Suggest(%q) gives %q, which does not lead to a command", head+typed, s)
			}
		}
	})
}

func FuzzCompile(f *testing.F) {
	isolate(f, canned("vm info [terms]...", nil), canned("vm <start,stop> <target>", nil), canned("mesh send <hosts> (command)", nil))

	for _, s := range []string{"vm info", "# c", "", `.filter "a=b c" vm stop ''`, "mesh send all .csv t vm i 'x y' z", `. t . t . t vm`, `""`, ".alias a=b", "vm s \xff"} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, line string) {
		c, err := Compile(line)
		if err != nil && c != nil {
			t.Fatalf("Compile(%q) gives a command and the error %v", line, err)
		}

		if c == nil {
			return
		}

		if c.Original != strings.TrimSpace(line) {
			t.Fatalf("Compile(%q).Original = %q", line, c.Original)
		}

		for s := c.Subcommand; s != nil; s = s.Subcommand {
			again, err := Compile(s.Original)
			if err != nil {
				t.Fatalf("Compile(%q), nested in %q: %v", s.Original, line, err)
			}

			if diff := cmp.Diff(commandArgs(s), commandArgs(again)); diff != "" {
				t.Fatalf("Compile(%q), nested in %q (-want +got):\n%s", s.Original, line, diff)
			}
		}
	})
}

// commandArgs returns the arguments of c and of each nested command.
func commandArgs(c *Command) (res []any) {
	for ; c != nil; c = c.Subcommand {
		res = append(res, c.StringArgs, c.BoolArgs, c.ListArgs)
	}

	return res
}
