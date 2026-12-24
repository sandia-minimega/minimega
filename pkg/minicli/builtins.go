// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minicli

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"unicode"
)

type filter struct {
	// Note that Col may be an incomplete column name for apropos matching
	Col, Val string
	Negate   bool
	Fuzzy    bool
}

var builtinCLIHandlers = []Handler{
	{ // csv
		HelpShort: "enable or disable CSV mode",
		HelpLong: `
Enable or disable CSV mode. Enabling CSV mode disables JSON mode, if enabled.`,
		Patterns: []string{
			".csv [true,false]",
			".csv <true,false> (command)",
		},
		Call: func(c *Command, out chan<- Responses) {
			cliModeHelper(c, out, csvMode)
		},
	},
	{ // json
		HelpShort: "enable or disable JSON mode",
		HelpLong: `
Enable or disable JSON mode. Enabling JSON mode disables CSV mode, if enabled.`,
		Patterns: []string{
			".json [true,false]",
			".json <true,false> (command)",
		},
		Call: func(c *Command, out chan<- Responses) {
			cliModeHelper(c, out, jsonMode)
		},
	},
	{ // headers
		HelpShort: "enable or disable headers for tabular data",
		HelpLong: `
Enable or disable headers for tabular data.`,
		Patterns: []string{
			".headers [true,false]",
			".headers <true,false> (command)",
		},
		Call: func(c *Command, out chan<- Responses) {
			cliFlagHelper(c, out, func(f *Flags) *bool { return &f.Headers })
		},
	},
	{ // annotate
		HelpShort: "enable or disable hostname annotation",
		HelpLong: `
Enable or disable hostname annotation for responses.`,
		Patterns: []string{
			".annotate [true,false]",
			".annotate <true,false> (command)",
		},
		Call: func(c *Command, out chan<- Responses) {
			cliFlagHelper(c, out, func(f *Flags) *bool { return &f.Annotate })
		},
	},
	{ // sort
		HelpShort: "enable or disable sorting of tabular data",
		HelpLong: `
Enable or disable sorting of tabular data based on the value in the first
column. Sorting is based on string comparison.`,
		Patterns: []string{
			".sort [true,false]",
			".sort <true,false> (command)",
		},
		Call: func(c *Command, out chan<- Responses) {
			cliFlagHelper(c, out, func(f *Flags) *bool { return &f.Sort })
		},
	},
	{ // compress
		HelpShort: "enable or disable output compression",
		HelpLong: `
Enable or disable output compression of like output from multiple responses.
For example, if you executed a command using mesh, such as:

	mesh send node[0-9] version

You would expect to get the same minimega version for all 10 nodes. Rather than
print out the same version 10 times, minicli with compression enabled would print:

	node[0-9]: minimega <version>

Assuming that all the minimega instances are running the same version. If one node was running
a different version or has an error, compression is still useful:

	node[0-4,6-9]: minimega <version>
	node5: minimega <version>

Or,

	node[0-3,9]: minimega <version>
	node[4-8]: Error: <error>

Compression is not applied when the output mode is JSON.`,
		Patterns: []string{
			".compress [true,false]",
			".compress <true,false> (command)",
		},
		Call: func(c *Command, out chan<- Responses) {
			cliFlagHelper(c, out, func(f *Flags) *bool { return &f.Compress })
		},
	},
	{ // width
		HelpShort: "set the max column width for tabular data",
		HelpLong: `
Set the max column width, in characters, for pretty-printed tabular data.
Longer values are truncated with "...". Use 0 to show all data. With no
argument, prints the current width. For example, to show all data for one
command:

	.width 0 cc clients

Only applies when output is printed to a terminal; piped output, csv mode, and
JSON mode always include all data.`,
		Patterns: []string{
			".width [width]",
			".width <width> (command)",
		},
		Call: cliWidth,
	},
	{ // filter
		HelpShort: "filter tabular data by column value",
		HelpLong: `
Filters tabular data based on the value in a particular column. For example, to
search for vms in a particular state:

	.filter state=running vm info

Filters can also be inverted:

	.filter state!=running vm info

Filters are case insensitive and may be stacked:

	.filter state=RUNNING .filter vcpus=4 vm info

If the column value is a list or an object (i.e. "[...]", "{...}"), then
.filter implicitly uses substring matching.

Substring matching can be specified explicitly:

	.filter state~run vm info
	.filter state!~run vm info

The first operator ends the column name, so the value can contain "=" and "~":

	.filter filter~os=linux cc commands`,
		Patterns: []string{
			".filter <filter> (command)",
		},
		Call: cliFilter,
	},
	{ // columns
		HelpShort: "show certain columns from tabular data",
		HelpLong: `
Filter tabular data using particular column names. For example, to display
only the vm name and state:

	.columns name,state vm info

Column names are comma-seperated. .columns can be used in conjunction with
.filter to slice a subset of the rows and columns from a command, however,
these commands are not always interchangeable. For example, the following is
acceptable:

	.columns name,state .filter vcpus=4 vm info

While the following is not:

	.filter vcpus=4 .columns name,state vm info

This is because .columns strips all columns except for name and state from the
tabular data.

Note: the annotate flag controls the presence of the host column.`,
		Patterns: []string{
			".columns <columns as csv> (command)",
		},
		Call: cliColumns,
	},
	{ // record
		HelpShort: "enable or disable history recording",
		HelpLong: `
Enable or disable the recording of a given command in the command history.`,
		Patterns: []string{
			".record [true,false]",
			".record <true,false> (command)",
		},
		Call: func(c *Command, out chan<- Responses) {
			if c.Subcommand != nil {
				c.Record = c.BoolArgs["true"]
			} else if !c.BoolArgs["true"] {
				// Don't record `.record false` in history
				c.Record = false
			}
			cliFlagHelper(c, out, func(f *Flags) *bool { return &f.Record })
		},
	},
	{ // preprocess
		HelpShort: "enable or disable preprocessor",
		HelpLong: `
Enable or disable the command preprocessor.`,
		Patterns: []string{
			".preprocess [true,false]",
			".preprocess <true,false> (command)",
		},
		Call: func(c *Command, out chan<- Responses) {
			if c.Subcommand != nil {
				c.Subcommand.SetPreprocess(c.BoolArgs["true"])
			}
			cliFlagHelper(c, out, func(f *Flags) *bool { return &f.Preprocess })
		},
	},
	{ // alias
		HelpShort: "create an alias",
		HelpLong: `
Create a new alias similar to bash aliases. Aliases can be used as a shortcut
to avoid typing out a long command. Only one alias is applied per command and
only to the beginning of a command. For example:

 .alias vmr=.filter state=running vm info

The alias is interpreted as the text up to the first "=". The text after it is
the expansion, and it keeps its quotes and spaces. Quotes around the whole
expansion are removed. If another command comes before .alias, or if .alias is
in a file for the read command, the quotes and spaces can change. Running .alias
without any argument will list the existing aliases.

This alias allows the user to type "vmr" rather than the using a filter to list
the running VMs.

 .unalias removes a previously set alias.

Note: we *strongly* recommend that you avoid aliases, unless you are using the
shell interactively. Aliases save typing which should not be necessary if you
are writing a script.`,
		Patterns: []string{
			".alias",
			".alias <alias>...",
		},
		Call: cliAlias,
	},
	{ // unalias
		HelpShort: "remove an alias",
		HelpLong: `
Removes an alias by name. See .alias for a listing of aliases.`,
		Patterns: []string{
			".unalias <alias>",
		},
		Call: cliUnalias,
	},
	{ // env
		HelpShort: "print or set env variables",
		HelpLong: `
Print or update env variables. To unset an env variables, use:

	.env <name> ""`,
		Patterns: []string{
			".env [name]",
			".env <name> <value>",
		},
		Call: cliEnv,
	},
}

var hostname string

// Match tests is a case-insensitive match for s. If s is a list or an object,
// then enables fuzzy filtering implicitly.
func (f filter) Match(s string) bool {
	s = strings.ToLower(s)

	fuzzy := hasPrefixSuffix(s, "[", "]") || hasPrefixSuffix(s, "{", "}")
	fuzzy = fuzzy || f.Fuzzy

	match := (s == f.Val) || (fuzzy && strings.Contains(s, f.Val))
	return f.Negate != match
}

func init() {
	var err error

	for i := range builtinCLIHandlers {
		MustRegister(&builtinCLIHandlers[i])
	}

	hostname, err = os.Hostname()
	if err != nil {
		hostname = "???"
	}
}

// hasPrefixSuffix wraps strings.HasPrefix and strings.HasSuffix.
func hasPrefixSuffix(s, prefix, suffix string) bool {
	return strings.HasPrefix(s, prefix) && strings.HasSuffix(s, suffix)
}

// parseFilter splits s at its first operator: =, !=, ~, or !~.
func parseFilter(s string) (filter, error) {
	i := strings.IndexAny(s, "=~")
	if i < 0 {
		return filter{}, errors.New("invalid filter, see help")
	}

	col, negate := strings.CutSuffix(s[:i], "!")
	if col == "" {
		return filter{}, errors.New("invalid filter, see help")
	}

	return filter{
		Col:    strings.ToLower(col),
		Val:    strings.ToLower(s[i+1:]),
		Negate: negate,
		Fuzzy:  s[i] == '~',
	}, nil
}

// findColumn returns the index of the header that is column, or that is the
// only one with the prefix column. It ignores letter case.
func findColumn(headers []string, column string) (int, error) {
	lower := strings.ToLower(column)

	foundI := -1
	for i, header := range headers {
		// if it's an exact match, don't check any further for collisions
		if strings.ToLower(header) == lower {
			return i, nil
		}

		if !strings.HasPrefix(strings.ToLower(header), lower) {
			continue
		}

		if foundI >= 0 {
			// collision
			return 0, fmt.Errorf("ambiguous column `%s`", column)
		}

		foundI = i
	}

	if foundI >= 0 {
		return foundI, nil
	}

	// Didn't find the requested column in the headers
	return 0, fmt.Errorf("no such column `%s`", column)
}

// findRespColumn is findColumn for the header of r. It returns an error if a
// row of r is too short to have the column.
func findRespColumn(r *Response, column string) (int, error) {
	i, err := findColumn(r.Header, column)
	if err != nil {
		return 0, err
	}

	for j, row := range r.Tabular {
		if i >= len(row) {
			return 0, fmt.Errorf("tabular width mismatch, host: %s, row: %d", r.Host, j)
		}
	}

	return i, nil
}

// filterResp filters Response r based on the filter f. Returns bool for
// whether to keep the response or not or an error.
func filterResp(f filter, r *Response) (bool, error) {
	// HAX: Special case for when the column name is host which is not part of
	// the actual tabular data.
	if f.Col == "host" {
		return f.Match(r.Host), nil
	}

	// Can't filter if it's a non-tabular response
	if r.Header == nil || r.Tabular == nil {
		return true, nil
	}

	columnI, err := findRespColumn(r, f.Col)
	if err != nil {
		return false, err
	}

	// Found right column, filter tabular rows
	tabular := [][]string{}
	for _, row := range r.Tabular {
		if f.Match(row[columnI]) {
			tabular = append(tabular, row)
		}
	}
	r.Tabular = tabular

	return true, nil
}

func cliFilter(c *Command, out chan<- Responses) {
	f, err := parseFilter(c.StringArgs["filter"])
	if err != nil {
		resp := &Response{
			Host:  hostname,
			Error: err.Error(),
		}
		out <- Responses{resp}
		return
	}

	c.Subcommand.SetRecord(false)

outer:
	for resps := range ProcessCommand(c.Subcommand) {
		newResps := Responses{}

		for _, r := range resps {
			keep, err := filterResp(f, r)

			if err != nil {
				resp := &Response{Host: hostname, Error: err.Error()}
				out <- Responses{resp}
				continue outer
			}

			if keep {
				newResps = append(newResps, r)
			}
		}

		out <- newResps
	}
}

func cliColumns(c *Command, out chan<- Responses) {
	requested := strings.Split(c.StringArgs["columns"], ",")
	columns := requested

	c.Subcommand.SetRecord(false)

outer:
	for resps := range ProcessCommand(c.Subcommand) {
		// The reader can still hold the header of the last batch, so do not write to it
		columns = append([]string(nil), columns...)
		resolved := false // a response of this batch has set columns

		for _, r := range resps {
			if r.Header == nil {
				continue
			}

			if r.Tabular == nil {
				r.Header = columns
				continue
			}

			tabular := make([][]string, len(r.Tabular))
			for i, col := range columns {
				// Prefer the column of the last response, so that a prefix keeps its meaning
				if _, err := findColumn(r.Header, col); err != nil && !resolved {
					col = requested[i]
				}

				foundJ, err := findRespColumn(r, col)

				if err != nil {
					resp := &Response{
						Host:  hostname,
						Error: err.Error(),
					}
					out <- Responses{resp}
					continue outer
				}

				columns[i] = r.Header[foundJ]

				// Rebuild tabular data with specified columns
				for k, row := range r.Tabular {
					tabular[k] = append(tabular[k], row[foundJ])
				}
			}

			r.Tabular = tabular
			r.Header = columns
			resolved = true
		}

		out <- resps
	}
}

func cliModeHelper(c *Command, out chan<- Responses, newMode int) {
	if c.Subcommand == nil {
		resp := &Response{
			Host: hostname,
		}

		flagsLock.Lock()

		if c.BoolArgs["true"] {
			defaultFlags.Mode = newMode
		} else if c.BoolArgs["false"] && defaultFlags.Mode == newMode {
			defaultFlags.Mode = defaultMode
		} else {
			resp.Response = strconv.FormatBool(defaultFlags.Mode == newMode)
		}
		flagsLock.Unlock()

		out <- Responses{resp}
		return
	}

	c.Subcommand.SetRecord(false)

	for r := range ProcessCommand(c.Subcommand) {
		if len(r) > 0 {
			if r[0].Flags == nil {
				r[0].Flags = copyFlags()
			}

			if c.BoolArgs["true"] {
				r[0].Mode = newMode
			} else if c.BoolArgs["false"] && r[0].Mode == newMode {
				r[0].Mode = defaultMode
			}

			out <- r
		}
	}
}

func cliFlagHelper(c *Command, out chan<- Responses, get func(*Flags) *bool) {
	if c.Subcommand == nil {
		resp := &Response{
			Host: hostname,
		}

		flagsLock.Lock()

		if c.BoolArgs["true"] || c.BoolArgs["false"] {
			// Update the flag, can just get value for "true" since the default
			// value is false.
			*get(&defaultFlags) = c.BoolArgs["true"]
		} else {
			resp.Response = strconv.FormatBool(*get(&defaultFlags))
		}
		flagsLock.Unlock()

		out <- Responses{resp}
		return
	}

	c.Subcommand.SetRecord(false)

	for r := range ProcessCommand(c.Subcommand) {
		if len(r) > 0 {
			if r[0].Flags == nil {
				r[0].Flags = copyFlags()
			}

			*get(r[0].Flags) = c.BoolArgs["true"]
		}

		out <- r
	}
}

func cliWidth(c *Command, out chan<- Responses) {
	s, set := c.StringArgs["width"]

	var width int
	if set {
		var err error
		width, err = strconv.Atoi(s)
		if err != nil || width < 0 {
			out <- Responses{&Response{
				Host:  hostname,
				Error: fmt.Sprintf("invalid width `%v`, expected integer >= 0", s),
			}}
			return
		}
	}

	if c.Subcommand == nil {
		resp := &Response{
			Host: hostname,
		}

		flagsLock.Lock()

		if set {
			defaultFlags.Width = width
		} else {
			resp.Response = strconv.Itoa(defaultFlags.Width)
		}
		flagsLock.Unlock()

		out <- Responses{resp}
		return
	}

	c.Subcommand.SetRecord(false)

	for r := range ProcessCommand(c.Subcommand) {
		if len(r) > 0 {
			if r[0].Flags == nil {
				r[0].Flags = copyFlags()
			}

			r[0].Width = width
		}

		out <- r
	}
}

// rawExpansion returns the text of an .alias line after the first "=", with its
// quotes and without a comment. Returns false if the "=" is inside quotes, such
// as in `.alias "x=echo a"`, because that text has only one of the two quotes.
// Also returns false if quotes are around the whole text, as in `.alias x="echo a"`,
// because the text with its quotes is one word and not a command.
func rawExpansion(line string) (string, bool) {
	in, err := lexInput(line)
	if err != nil {
		return "", false
	}

	head, expansion, ok := strings.Cut(line[:in.end], "=")
	if !ok {
		return "", false
	}

	if _, err := lexInput(head); err != nil {
		return "", false
	}

	expansion = strings.TrimRightFunc(expansion, unicode.IsSpace)

	if strings.IndexAny(strings.TrimSpace(expansion), `"'`) == 0 {
		if in, err := lexInput(expansion); err == nil && len(in.items) == 1 {
			return "", false
		}
	}

	return expansion, true
}

func cliAlias(c *Command, out chan<- Responses) {
	alias := strings.Join(c.ListArgs["alias"], " ")
	name, expansion, ok := strings.Cut(alias, "=")

	if raw, isRaw := rawExpansion(c.Original); isRaw {
		expansion = raw
	}

	resp := &Response{Host: hostname}

	aliasesLock.Lock()

	if alias == "" {
		resp.Header = []string{"alias", "expansion"}

		for k, v := range aliases {
			resp.Tabular = append(resp.Tabular, []string{k, v})
		}
	} else if !ok {
		resp.Error = "expected alias of format `alias=expansion`"
	} else {
		aliases[name] = expansion
	}
	aliasesLock.Unlock()

	out <- Responses{resp}
	return
}

func cliUnalias(c *Command, out chan<- Responses) {
	aliasesLock.Lock()
	// don't care if doesn't exist
	delete(aliases, c.StringArgs["alias"])
	aliasesLock.Unlock()

	resp := &Response{Host: hostname}

	out <- Responses{resp}
	return
}

func cliEnv(c *Command, out chan<- Responses) {
	k := c.StringArgs["name"]
	v, ok := c.StringArgs["value"]

	resp := &Response{Host: hostname}

	if v != "" {
		if err := os.Setenv(k, v); err != nil {
			resp.Error = err.Error()
		}
	} else if ok {
		if err := os.Unsetenv(k); err != nil {
			resp.Error = err.Error()
		}
	} else if k != "" {
		resp.Response = os.Getenv(k)
	} else {
		resp.Header = []string{"key", "value"}
		for _, kv := range os.Environ() {
			parts := strings.SplitN(kv, "=", 2)
			resp.Tabular = append(resp.Tabular, parts)
		}

	}

	out <- Responses{resp}
	return
}
