// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package ranges

import (
	"fmt"
	"math"
	"math/rand"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func shuffle(vals []string) {
	r := rand.New(rand.NewSource(0))
	for i := len(vals) - 1; i > 0; i-- {
		j := r.Intn(i + 1)
		vals[i], vals[j] = vals[j], vals[i]
	}
}

func TestSplitRangeNoPrefix(t *testing.T) {
	r, _ := NewRange("", 1, 520)

	expected := []string{"1", "2", "3", "100"}
	input := "[1-3,100]"

	res, _ := r.SplitRange(input)

	es := fmt.Sprintf("%v", expected)
	rs := fmt.Sprintf("%v", res)

	if es != rs {
		t.Fatal("SplitRange returned: ", res, ", expected: ", expected)
	}
}

func TestSplitRangePadded(t *testing.T) {
	r, _ := NewRange("kn", 1, 520)

	expected := []string{"kn008", "kn009", "kn010", "kn011", "kn100"}
	input := "kn[008-011,100]"

	res, _ := r.SplitRange(input)

	es := fmt.Sprintf("%v", expected)
	rs := fmt.Sprintf("%v", res)

	if es != rs {
		t.Fatal("SplitRangePadded returned: ", res, ", expected: ", expected)
	}
}

func TestUnsplitRange(t *testing.T) {
	r, _ := NewRange("kn", 1, 520)

	expected := "kn[1-5]"
	input := []string{"kn1", "kn2", "kn3", "kn4", "kn5"}

	res, err := r.UnsplitRange(input)
	if err != nil {
		t.Fatal("UnsplitRange returned error: ", err)
	}
	if expected != res {
		t.Fatal("UnsplitRange returned: ", res)
	}

	expected = "kn[1-5,20]"
	input = []string{"kn1", "kn2", "kn3", "kn4", "kn5", "kn20"}

	res, err = r.UnsplitRange(input)
	if err != nil {
		t.Fatal("UnsplitRange returned error: ", err)
	}
	if expected != res {
		t.Fatal("UnsplitRange returned: ", res)
	}

	expected = "kn[1-5,20,44-45]"
	input = []string{"kn44", "kn45", "kn1", "kn2", "kn3", "kn4", "kn5", "kn20"}

	res, err = r.UnsplitRange(input)
	if err != nil {
		t.Fatal("UnsplitRange returned error: ", err)
	}
	if expected != res {
		t.Fatal("UnsplitRange returned: ", res)
	}
}

func TestSplitList(t *testing.T) {
	tests := []struct {
		input string
		want  []string
	}{
		{"f", []string{"f"}},
		{"0", []string{"0"}},
		{"10", []string{"10"}},
		{"foo", []string{"foo"}},
		{"foo,", []string{"foo"}},
		{"foo,bar", []string{"foo", "bar"}},
		{"foo,bar[0-1]", []string{"foo", "bar0", "bar1"}},
		{"foo,bar[0-1],kn[1,2,3]", []string{"foo", "bar0", "bar1", "kn1", "kn2", "kn3"}},
		{"a,,b", []string{"a", "", "b"}},
		{"h1a,h12", []string{"h1a", "h12"}},
		{"h[10,5]", []string{"h5", "h10"}},
		{"h[10,5-6]", []string{"h5", "h6", "h10"}},
	}

	for _, tt := range tests {
		got, err := SplitList(tt.input)
		if err != nil {
			t.Errorf("SplitList(%q) error = %v, want %q", tt.input, err, tt.want)
			continue
		}
		if diff := cmp.Diff(tt.want, got); diff != "" {
			t.Errorf("SplitList(%q) mismatch (-want +got):\n%s", tt.input, diff)
		}
	}
}

func TestSplitListErrors(t *testing.T) {
	tests := []struct {
		input string
		want  string // part of the error text, so that each row proves its own check
	}{
		{"a[[1]]", "nested '['"},
		{"a1]", "unmatched ']'"},
		{"a[1", "unterminated '['"},
		{"h[1-2-3]", "invalid subrange 1-2-3"},
		{"h[a]", `parsing "a"`},
		{"h[a-2]", `parsing "a"`},
		{"h[1-b]", `parsing "b"`},
		{"h[1]x", "invalid range specification"},
		{"h[]", `parsing ""`},
		{"h[3-1]", "start > end"},
		{"h[3000000000]", "3000000000"},
		{"h[0-1048576]", "too large"},
	}

	for _, tt := range tests {
		if got, err := SplitList(tt.input); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("SplitList(%q) = %q, %v, want an error with %q", tt.input, got, err, tt.want)
		}
	}
}

func TestSplitRangeErrors(t *testing.T) {
	r, _ := NewRange("kn", 1, 520)

	tests := []struct {
		input string
		want  string // part of the error text
	}{
		{"1", "invalid range specification"},
		{"node1", "invalid range specification"},
		{"knx", "invalid range specification"},
		{"kn", "invalid range specification"},
		{"kn0", "value of out range: 0"},
		{"kn521", "value of out range: 521"},
		{"kn-1", "value of out range: -1"},
		{"kn[0]", "out range: 0"},
		{"kn[521]", "out range: 521"},
		{"kn[0-3]", "out range: 0-3"},
	}

	for _, tt := range tests {
		if got, err := r.SplitRange(tt.input); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("SplitRange(%q) = %q, %v, want an error with %q", tt.input, got, err, tt.want)
		}
	}
}

func TestSplitRangeNoBrackets(t *testing.T) {
	r, _ := NewRange("kn", 1, 520)

	for _, name := range []string{"kn1", "kn007", "kn520"} {
		got, err := r.SplitRange(name)
		if err != nil {
			t.Errorf("SplitRange(%q) error = %v, want nil", name, err)
		}
		if diff := cmp.Diff([]string{name}, got); diff != "" {
			t.Errorf("SplitRange(%q) mismatch (-want +got):\n%s", name, diff)
		}
	}
}

func TestUnsplitRangeErrors(t *testing.T) {
	r, _ := NewRange("kn", 1, 520)

	for _, names := range [][]string{{"kn1", "node1"}, {"kn1", "2"}, {"kn1", "knx"}, nil} {
		if got, err := r.UnsplitRange(names); err == nil {
			t.Errorf("UnsplitRange(%q) = %q, nil, want an error", names, got)
		}
	}
}

func TestNewRangeReversed(t *testing.T) {
	if got, err := NewRange("kn", 2, 1); err == nil {
		t.Errorf("NewRange(%q, 2, 1) = %v, nil, want an error", "kn", got)
	}
}

func TestRangeToInts(t *testing.T) {
	r, _ := NewRange("kn", 1, 520)

	tests := []struct {
		names []string
		want  []int
	}{
		{[]string{"kn1", "kn2", "kn20"}, []int{1, 2, 20}},
		{[]string{"kn20", "kn003", "kn1"}, []int{1, 3, 20}},
		{[]string{"kn1", "2"}, []int{}},
		{[]string{"kn1", "knx"}, []int{}},
		{nil, []int{}},
	}

	for _, tt := range tests {
		if diff := cmp.Diff(tt.want, r.RangeToInts(tt.names)); diff != "" {
			t.Errorf("RangeToInts(%q) mismatch (-want +got):\n%s", tt.names, diff)
		}
	}
}

func TestUnsplitList(t *testing.T) {
	hosts := []string{}

	for i := 0; i < 10; i++ {
		hosts = append(hosts, fmt.Sprintf("node%d", i))
		hosts = append(hosts, fmt.Sprintf("n%d", i))
		hosts = append(hosts, fmt.Sprintf("foo%d", i))
	}

	want := "foo[0-9],node[0-9],n[0-9]"
	got := UnsplitList(hosts)

	if want != got {
		t.Errorf("got: `%s`, want `%s`", got, want)
	}
}

func TestUnsplitListSuffix(t *testing.T) {
	hosts := []string{}

	for i := 0; i < 5; i++ {
		hosts = append(hosts, fmt.Sprintf("foo%d.bar1", i))
		hosts = append(hosts, fmt.Sprintf("foo%d.bar2", i))
	}
	for i := 0; i < 2; i++ {
		hosts = append(hosts, fmt.Sprintf("foo%d.bar3", i))
	}
	for i := 0; i < 3; i++ {
		hosts = append(hosts, fmt.Sprintf("foo%d.bar5", i))
	}
	for i := 0; i < 5; i++ {
		hosts = append(hosts, fmt.Sprintf("foo%d.car", i))
	}

	shuffle(hosts)

	want := "foo2.bar[1-2,5],foo[3-4].bar[1-2],foo[0-1].bar[1-3,5],foo[0-4].car"
	got := UnsplitList(hosts)

	if want != got {
		t.Errorf("got: `%v`, want `%v`", got, want)
	}
}

func TestUnsplitListSuffix2(t *testing.T) {
	hosts := []string{
		"foo1.10g",
		"foo2.10g",
		"foo3.100g",
		"foo4.100g",
		"foo5.1000g",
		"foo6.1000g",
	}

	shuffle(hosts)

	want := "foo[5-6].1000g,foo[3-4].100g,foo[1-2].10g"
	got := UnsplitList(hosts)

	if want != got {
		t.Errorf("got: `%v`, want `%v`", got, want)
	}
}

func TestUnsplitListSkip(t *testing.T) {
	hosts := []string{}

	for i := 0; i < 10; i++ {
		if i != 5 {
			hosts = append(hosts, fmt.Sprintf("n%d", i))
		}
		if i != 9 {
			hosts = append(hosts, fmt.Sprintf("node%d", i))
		}
	}

	want := "node[0-8],n[0-4,6-9]"
	got := UnsplitList(hosts)

	if want != got {
		t.Errorf("got: `%s`, want `%s`", got, want)
	}
}

// An out of bounds range must be rejected without first expanding it.
func TestSplitRangeOutOfBoundsNoExpand(t *testing.T) {
	r, _ := NewRange("h", 0, 10)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := r.SplitRange("h[1-5000000]")
	runtime.ReadMemStats(&after)

	if err == nil {
		t.Fatal("expected out of range error")
	}
	if n := after.TotalAlloc - before.TotalAlloc; n > 1<<20 {
		t.Errorf("allocated %d bytes rejecting an out of range subrange", n)
	}

	if _, err := SplitList("h[1-5000000]"); err == nil {
		t.Error("expected SplitList to reject an oversized range")
	}
}

func TestUnsplitListZeroPadding(t *testing.T) {
	var many []string
	for i := 1; i <= 10; i++ {
		many = append(many, fmt.Sprintf("node%02d", i))
	}

	tests := [][]string{
		{"h01", "h02", "h03"},
		{"h01", "h1"},
		{"h08", "h09", "h10", "h11"},
		{"h1", "h2", "h03", "h04", "h12"},
		{"h99999999999999999999", "h0"},
		many,
	}

	for _, in := range tests {
		got := UnsplitList(in)

		// what a user pasting the output back would get
		out, err := SplitList(got)
		if err != nil {
			t.Errorf("%v -> `%s`: %v", in, got, err)
			continue
		}

		a, b := append([]string{}, in...), out
		sort.Strings(a)
		sort.Strings(b)
		if strings.Join(a, ",") != strings.Join(b, ",") {
			t.Errorf("%v -> `%s` -> %v", in, got, out)
		}
	}

	if got, want := UnsplitList(many), "node[01-10]"; got != want {
		t.Errorf("got `%s`, want `%s`", got, want)
	}

	// h1 is not a name of its own here: only h1a is
	if got, want := UnsplitList([]string{"h1a", "h12", "h2a"}), "h12,h[1-2]a"; got != want {
		t.Errorf("got `%s`, want `%s`", got, want)
	}

	// the number 0 has no padding
	if got, want := UnsplitList([]string{"h0", "h9", "h10"}), "h[0,9-10]"; got != want {
		t.Errorf("got `%s`, want `%s`", got, want)
	}
}

func TestUnsplitListOrder(t *testing.T) {
	tests := []struct {
		names []string
		want  string
	}{
		{[]string{"h01", "h1"}, "h1,h01"},
		{
			[]string{"h99999999999999999999", "h99999999999999999998"},
			"h99999999999999999998,h99999999999999999999",
		},
	}

	for _, tt := range tests {
		// the order of a map is random: one call can give the sorted order by chance
		for i := 0; i < 200; i++ {
			if got := UnsplitList(tt.names); got != tt.want {
				t.Errorf("UnsplitList(%q) = %q, want %q", tt.names, got, tt.want)
				break
			}
		}
	}
}

// Many allowed subranges in one request must not add up to an unbounded
// expansion, whether in one bracket group or across several.
func TestSplitAggregateLimit(t *testing.T) {
	old := maxExpand
	maxExpand = 10
	defer func() { maxExpand = old }()

	big := fmt.Sprintf("0-%d", maxExpand-1)

	if _, err := SplitList("h[" + big + "]"); err != nil {
		t.Errorf("single maximal subrange rejected: %v", err)
	}

	r, _ := NewRange("h", 0, math.MaxInt32)
	two := fmt.Sprintf("h[%s,%d-%d]", big, maxExpand, 2*maxExpand-1)
	if _, err := r.SplitRange(two); err == nil {
		t.Error("SplitRange: expected error for aggregate expansion over the limit")
	}

	if _, err := SplitList("a[" + big + "],b[" + big + "]"); err == nil {
		t.Error("SplitList: expected error for aggregate expansion over the limit")
	}

	// a literal name counts toward the cap in either order
	if _, err := SplitList("h[" + big + "],extra"); err == nil {
		t.Error("SplitList: expected error for range then literal over the limit")
	}
	if _, err := SplitList("extra,h[" + big + "]"); err == nil {
		t.Error("SplitList: expected error for literal then range over the limit")
	}
	if _, err := SplitList("a,b,c,d,e,f,g,h,i,j,k"); err == nil {
		t.Error("SplitList: expected error for literals over the limit")
	}

	// single numbers in one bracket group count toward the cap
	maxExpand = 2
	if _, err := r.SplitRange("h[1,2,3]"); err == nil {
		t.Error("SplitRange: expected error for single numbers over the limit")
	}
}
