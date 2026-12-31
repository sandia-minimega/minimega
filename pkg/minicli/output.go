// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minicli

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"unicode/utf8"

	"github.com/sandia-minimega/minimega/v2/pkg/ranges"
)

const ellipsis = "..."

type table [][]string

func (t table) Len() int {
	return len(t)
}

func (t table) Swap(i, j int) {
	t[i], t[j] = t[j], t[i]
}

func (t table) Less(i, j int) bool {
	for k := 0; k < len(t[i]) && k < len(t[j]); k++ {
		if t[i][k] != t[j][k] {
			// If both convert to ints, compare using int comparison
			v, err := strconv.Atoi(t[i][k])
			v2, err2 := strconv.Atoi(t[j][k])
			if err == nil && err2 == nil {
				return v < v2
			}

			return t[i][k] < t[j][k]
		}
	}

	return true
}

// Return a string representation using the current output mode
func (r Responses) String() string {
	return r.format(false)
}

// FullString returns String without the column width limit.
func (r Responses) FullString() string {
	return r.format(true)
}

func (r Responses) format(full bool) string {
	if len(r) == 0 {
		return ""
	}

	// Apply defaults to a local copy without changing the response.
	if r[0].Flags == nil {
		first := *r[0]
		first.Flags = copyFlags()
		r = append(Responses(nil), r...)
		r[0] = &first
	}

	if r.json() {
		bytes, err := json.Marshal(r)
		if err != nil {
			// TODO: Should this be JSON-formatted too?
			return err.Error()
		}

		return string(bytes)
	}

	header, err := r.getHeader()
	if err != nil {
		return err.Error()
	}

	// TODO: What is Header for simple responses?

	tabular, err := r.validTabular(header)
	if err != nil {
		return err.Error()
	}

	var count int
	for _, x := range r {
		count += len(x.Tabular)
	}

	var buf bytes.Buffer

	if tabular && count > 0 {
		width := r.width()
		if full {
			width = 0
		}
		r.tabularString(&buf, header, width)
	} else if r.compress() && len(r) > 1 {
		r.compressString(&buf)
	} else {
		for _, v := range r {
			if v.Error == "" && v.Response != "" {
				if r.annotate() {
					buf.WriteString(v.Host)
					buf.WriteString(": ")
				}
				buf.WriteString(v.Response)
				buf.WriteString("\n")
			}
		}
	}

	resp := buf.String()
	return strings.TrimSpace(resp)
}

// truncate shortens s to at most w runes, ending with an ellipsis. w <= 0
// disables truncation.
func truncate(s string, w int) string {
	if w <= 0 || utf8.RuneCountInString(s) <= w {
		return s
	}

	runes := []rune(s)
	lenElipsis := len(ellipsis)
	// If the width is so small that we can't even fit ellipsis, just return the first w runes.
	if w <= lenElipsis {
		return string(runes[:w])
	}

	return string(runes[:w-lenElipsis]) + ellipsis
}

// Error returns a string containing all the errors in the responses
func (r Responses) Error() string {
	var buf bytes.Buffer

	// Append errors from hosts
	for i, v := range r {
		if v.Error != "" {
			fmt.Fprintf(&buf, "Error (%s): %s", v.Host, v.Error)

			// add a newline unless this is our last iteration
			if i != len(r)-1 {
				io.WriteString(&buf, "\n")
			}
		}
	}

	return strings.TrimSpace(buf.String())
}

func (r Responses) tabularString(buf io.Writer, header []string, width int) {
	annotate := r.annotate()

	// Add extra header for host if annotate is set
	if annotate {
		header = append([]string{"host"}, header...)
	}

	// Collect all the tabular data, adding extra data column for host, if
	// annotate is set.
	data := [][]string{}
	for _, v := range r {
		for _, row := range v.Tabular {
			if annotate {
				row = append([]string{v.Host}, row...)
			}

			data = append(data, row)
		}
	}

	if r.sort() {
		sort.Sort(table(data))
	}

	if r.csv() {
		r.printCSV(buf, header, data)
	} else {
		r.printTabular(buf, header, data, width)
	}
}

func (r Responses) compressString(buf io.Writer) {
	type group struct {
		hosts []string
		text  string
		label string // hosts as a range
	}

	// Hosts answer in any order, so sort them to give the groups a fixed order
	sorted := append(Responses(nil), r...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Host < sorted[j].Host })

	// Group the hosts that have the same output
	var groups []*group

	byText := map[string]*group{}

	for _, v := range sorted {
		if v.Error != "" || v.Response == "" {
			continue
		}

		g, ok := byText[v.Response]
		if !ok {
			g = &group{text: v.Response}
			byText[v.Response] = g
			groups = append(groups, g)
		}

		g.hosts = append(g.hosts, v.Host)
	}

	// Compress hostnames into ranges
	for _, g := range groups {
		if len(g.hosts) == 1 {
			g.label = g.hosts[0]
		} else {
			g.label = ranges.UnsplitList(g.hosts)
		}
	}

	// Texts from the same hosts stay in the order that the first host gave them
	sort.SliceStable(groups, func(i, j int) bool { return groups[i].label < groups[j].label })

	for _, g := range groups {
		if r.annotate() {
			io.WriteString(buf, g.label+": ")
		}

		io.WriteString(buf, g.text+"\n")
	}
}

func (r Responses) printTabular(buf io.Writer, header []string, data [][]string, width int) {
	w := new(tabwriter.Writer)
	w.Init(buf, 5, 0, 1, ' ', 0)
	defer w.Flush()

	if r.headers() {
		for i, h := range header {
			if i != 0 {
				io.WriteString(w, "\t| ")
			}
			io.WriteString(w, truncate(h, width))
		}
		io.WriteString(w, "\n")
	}

	for _, row := range data {
		for i, v := range row {
			if i != 0 {
				io.WriteString(w, "\t| ")
			}
			io.WriteString(w, truncate(v, width))
		}
		io.WriteString(w, "\n")
	}
}

func (r Responses) printCSV(buf io.Writer, header []string, data [][]string) {
	w := csv.NewWriter(buf)
	defer w.Flush()

	if r.headers() {
		w.Write(header)
	}

	w.WriteAll(data)
}
