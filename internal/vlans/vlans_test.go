// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package vlans

import (
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

func TestAllocateOutOfVLANs(t *testing.T) {
	v := NewVLANs()

	var err error
	for i := 0; i < 4096; i++ {
		_, _, err = v.Allocate("", strconv.Itoa(i))
		if err != nil {
			break
		}
	}

	if err != ErrOutOfVLANs {
		t.Errorf("successfully allocated 4096 aliases...")
	}
}

// A VLAN that is free again is found, also when the search went past it.
func TestAllocateFreedVLAN(t *testing.T) {
	tests := []struct {
		name string
		free func(v *VLANs) error
		want int
	}{
		{"delete with a prefix", func(v *VLANs) error { v.Delete("", "a"); return nil }, 103},
		{"move a range", func(v *VLANs) error { return v.SetRange("foo", 200, 202) }, 101},
		{"move the start of a range", func(v *VLANs) error { return v.SetRange("foo", 102, 103) }, 101},
		{"move the end of a range", func(v *VLANs) error { return v.SetRange("foo", 100, 102) }, 102},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := NewVLANs()
			if err := v.SetRange("", 101, 105); err != nil {
				t.Fatal(err)
			}
			// foo starts below the default range
			if err := v.SetRange("foo", 100, 103); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"a", "b"} {
				if _, _, err := v.Allocate("", name); err != nil {
					t.Fatal(err)
				}
			}
			if got, _, err := v.Allocate("", "c"); err != ErrOutOfVLANs {
				t.Fatalf("Allocate(%q, %q) = %v, %v, want %v", "", "c", got, err, ErrOutOfVLANs)
			}

			if err := tt.free(v); err != nil {
				t.Fatal(err)
			}

			if got, _, err := v.Allocate("", "c"); got != tt.want || err != nil {
				t.Errorf("Allocate(%q, %q) = %v, %v, want %v, nil", "", "c", got, err, tt.want)
			}
		})
	}
}

func TestParallel(t *testing.T) {
	v := NewVLANs()

	var wg sync.WaitGroup

	for i := 0; i < 1000; i++ {
		wg.Add(1)

		go func(i int) {
			defer wg.Done()

			// Append suffix to alias so that no aliases are a prefix of
			// another alias (otherwise Delete may delete them).
			alias := strconv.Itoa(i) + "net"

			vlan, created, err := v.Allocate("", alias)
			if !created {
				t.Errorf("VLAN already existed: %v", i)
				return
			} else if err != nil {
				t.Errorf("unable to allocate VLAN for %v: %v", alias, err)
				return
			}

			// make sure the mapping was set
			if got, _ := v.GetAlias(vlan); got.Value != alias {
				t.Errorf("got wrong alias for vlan: %v != %v", got, alias)
				return
			}
			if got, _ := v.GetVLAN("", alias); got != vlan {
				t.Errorf("got wrong vlan for alias: %v != %v", got, vlan)
				return
			}

			// delete the mapping
			v.Delete("", alias)

			// make sure the mapping is not set
			if got, _ := v.GetAlias(vlan); got.Value == alias {
				t.Errorf("found deleted alias %v by vlan", alias)
				return
			}
			if got, _ := v.GetVLAN("", alias); got == vlan {
				t.Errorf("found deleted alias %v by alias", alias)
				return
			}
		}(i)
	}

	wg.Wait()
}

func TestUnblacklistNotBlacklisted(t *testing.T) {
	v := NewVLANs()

	if err := v.AddAlias("foo", "A", 200); err != nil {
		t.Fatal(err)
	}

	// The alias is literally named BLACKLISTED, it is not a blacklist entry
	if err := v.AddAlias("", BlacklistedVLAN, 300); err != nil {
		t.Fatal(err)
	}

	for _, vlan := range []int{100, 200, 300} {
		if err := v.Unblacklist(vlan); err == nil {
			t.Errorf("unblacklisted VLAN %v that is not blacklisted", vlan)
		}
	}

	if got, err := v.GetVLAN("foo", "A"); err != nil || got != 200 {
		t.Errorf("got VLAN %v, %v for alias, want 200, nil", got, err)
	}
	if got, err := v.GetVLAN("", BlacklistedVLAN); err != nil || got != 300 {
		t.Errorf("got VLAN %v, %v for alias, want 300, nil", got, err)
	}
}

func TestUnblacklistAllocateRange(t *testing.T) {
	v := NewVLANs()

	if err := v.SetRange("foo", 200, 210); err != nil {
		t.Fatal(err)
	}

	v.Blacklist(200)

	if got, _, err := v.Allocate("foo", "A"); err != nil || got != 201 {
		t.Fatalf("got VLAN %v, %v, want 201, nil", got, err)
	}

	// Fill the default range below the range for foo: 101 to 199, then 210
	for i := 0; i < 100; i++ {
		if _, _, err := v.Allocate("", strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}

	if err := v.Unblacklist(200); err != nil {
		t.Fatal(err)
	}

	// The default range must skip the range for foo
	if got, _, err := v.Allocate("", "X"); err != nil || got != 211 {
		t.Errorf("got VLAN %v, %v, want 211, nil", got, err)
	}

	if got, _, err := v.Allocate("foo", "B"); err != nil || got != 200 {
		t.Errorf("got VLAN %v, %v, want 200, nil", got, err)
	}
}

// TestReleaseKeepsNewerHold checks that the release function of an old hold
// does not end a newer hold on the same VLAN.
func TestReleaseKeepsNewerHold(t *testing.T) {
	v := NewVLANs()

	v.Blacklist(101)

	release1, err := v.HoldBlacklisted(101)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Unblacklist(101); err != nil {
		t.Fatal(err)
	}

	v.Blacklist(101)

	release2, err := v.HoldBlacklisted(101)
	if err != nil {
		t.Fatal(err)
	}

	release1()

	if _, err := v.ParseVLAN("", "101"); err == nil {
		t.Error("parsed VLAN after an old release ended the newer hold")
	}

	release2()

	if got, err := v.ParseVLAN("", "101"); err != nil || got != 101 {
		t.Errorf("got VLAN %v, %v, want 101, nil", got, err)
	}
}

// Tabular (the "vlans" command) must be safe while VMs allocate/delete aliases.
func TestTabularConcurrent(t *testing.T) {
	v := NewVLANs()
	for i := 0; i < 50; i++ {
		if _, _, err := v.Allocate("ns", "seed"+strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-done:
				return
			default:
			}
			name := "x" + strconv.Itoa(i%20)
			v.Allocate("ns", name)
			v.Delete("ns", name)
		}
	}()

	for i := 0; i < 2000; i++ {
		v.Tabular("ns")
	}
	close(done)
	wg.Wait()
}

// A call with a VLAN that does not exist gives an error with the limits, and changes nothing.
func TestVLANLimits(t *testing.T) {
	tests := []struct {
		vlan    int
		wantErr bool
	}{
		{math.MinInt, true},
		{-1, true},
		{0, false},
		{4095, false},
		{4096, true},
		{math.MaxInt, true},
	}

	const want = "invalid VLAN (0 <= vlan < 4096)"

	for _, tt := range tests {
		v := NewVLANs()

		calls := []struct {
			name string
			err  error
		}{
			{"AddAlias", v.AddAlias("foo", "a", tt.vlan)},
			{"Blacklist", v.Blacklist(tt.vlan)},
		}
		for _, c := range calls {
			if !tt.wantErr && c.err != nil {
				t.Errorf("%v of VLAN %v = %v, want nil", c.name, tt.vlan, c.err)
			}
			if tt.wantErr && (!errors.Is(c.err, ErrInvalidVLAN) || c.err.Error() != want) {
				t.Errorf("%v of VLAN %v = %v, want %q", c.name, tt.vlan, c.err, want)
			}
		}

		if _, err := v.GetAlias(tt.vlan); (err != nil) != tt.wantErr {
			t.Errorf("GetAlias(%v) error = %v, want an error: %v", tt.vlan, err, tt.wantErr)
		}
	}
}

// The upper end of a range is not part of it.
func TestSetRangeLimits(t *testing.T) {
	tests := []struct {
		min, max int
		wantErr  bool
	}{
		{-1, 200, true},
		{0, 200, false},
		{4095, 4096, false},
		{4095, 4097, true},
		{4096, 4097, true},
		{200, math.MaxInt, true},
	}

	const want = "invalid VLAN range (0 <= min, max <= 4096)"

	for _, tt := range tests {
		v := NewVLANs()

		err := v.SetRange("foo", tt.min, tt.max)
		if !tt.wantErr && err != nil {
			t.Errorf("SetRange(%q, %v, %v) = %v, want nil", "foo", tt.min, tt.max, err)
		}
		if tt.wantErr && (err == nil || err.Error() != want) {
			t.Errorf("SetRange(%q, %v, %v) = %v, want %q", "foo", tt.min, tt.max, err, want)
		}
		if _, ok := v.GetRanges()["foo"]; ok == tt.wantErr {
			t.Errorf("GetRanges() has a range after SetRange(%q, %v, %v): %v, want %v", "foo", tt.min, tt.max, ok, !tt.wantErr)
		}
	}
}

func TestSetRangeWarnsOfUsedVLANs(t *testing.T) {
	v := NewVLANs()
	for _, vlan := range []int{199, 200, 205, 210} {
		if err := v.AddAlias("foo", strconv.Itoa(vlan), vlan); err != nil {
			t.Fatal(err)
		}
	}

	ring := log.NewRing(8)
	log.AddLogRing(t.Name(), ring, log.WARN)
	t.Cleanup(func() { log.DelLogger(t.Name()) })

	if err := v.SetRange("bar", 200, 210); err != nil {
		t.Fatal(err)
	}

	var got []string
	for _, line := range ring.Dump() {
		_, msg, _ := strings.Cut(strings.TrimSpace(line), "detected hole in ")
		got = append(got, msg)
	}
	slices.Sort(got)
	want := []string{"VLAN range 200 -> 210: 200", "VLAN range 200 -> 210: 205"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("warnings (-want +got):\n%s", diff)
	}
}

func TestSetRangeOverlap(t *testing.T) {
	tests := []struct {
		name     string
		min, max int
		wantErr  bool
	}{
		{"ends where foo starts", 200, 300, false},
		{"starts where foo ends", 400, 500, false},
		{"shares the first VLAN of foo", 200, 301, true},
		{"shares the last VLAN of foo", 399, 500, true},
		{"in foo", 310, 320, true},
		{"same as foo", 300, 400, true},
		{"around foo", 200, 500, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := NewVLANs()
			if err := v.SetRange("foo", 300, 400); err != nil {
				t.Fatal(err)
			}

			if err := v.SetRange("bar", tt.min, tt.max); (err != nil) != tt.wantErr {
				t.Errorf("SetRange(%q, %v, %v) = %v, want an error: %v", "bar", tt.min, tt.max, err, tt.wantErr)
			}
		})
	}
}

// Bug: a default range that covers the range of a namespace was refused, but the
// other order worked.
func TestSetDefaultRangeAroundNamespace(t *testing.T) {
	for name, order := range map[string][]string{"default first": {"", "foo"}, "namespace first": {"foo", ""}} {
		t.Run(name, func(t *testing.T) {
			v := NewVLANs()
			for _, ns := range order {
				r := map[string][2]int{"": {199, 212}, "foo": {200, 210}}[ns]
				if err := v.SetRange(ns, r[0], r[1]); err != nil {
					t.Fatalf("SetRange(%q, %v, %v) = %v, want nil", ns, r[0], r[1], err)
				}
			}

			var got []int
			for _, alias := range []string{"bar//a", "foo//a", "bar//b", "bar//c"} {
				vlan, _, err := v.Allocate("", alias)
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, vlan)
			}
			if diff := cmp.Diff([]int{199, 200, 210, 211}, got); diff != "" {
				t.Errorf("VLANs (-want +got):\n%s", diff)
			}
		})
	}
}

// Bug: a default range with no VLAN outside the ranges of the namespaces succeeded,
// and each new alias then failed with "out of VLANs".
func TestSetDefaultRangeInNamespace(t *testing.T) {
	ranges := map[string][2]int{"foo": {200, 300}, "next": {300, 350}, "last": {351, 400}}

	for _, tt := range []struct {
		name     string
		min, max int
		wantErr  string // the namespace in the error
		want     int    // the VLAN of a new alias
	}{
		{"in foo", 210, 220, "foo", VLANStart},
		{"same as foo", 200, 300, "foo", VLANStart},
		{"in foo and next", 210, 340, "next", VLANStart},
		{"same as foo and next", 200, 350, "next", VLANStart},
		{"one VLAN before foo", 199, 300, "", 199},
		{"one VLAN before foo and next", 199, 350, "", 199},
		{"one VLAN after next", 200, 351, "", 350},
		{"one VLAN between next and last", 210, 390, "", 350},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v := NewVLANs()
			for ns, r := range ranges {
				if err := v.SetRange(ns, r[0], r[1]); err != nil {
					t.Fatal(err)
				}
			}

			var got string
			if err := v.SetRange("", tt.min, tt.max); err != nil {
				got = err.Error()
			}
			want := ""
			if tt.wantErr != "" {
				want = "range overlaps with another namespace: " + tt.wantErr
			}
			if got != want {
				t.Errorf("SetRange(%q, %v, %v) error = %q, want %q", "", tt.min, tt.max, got, want)
			}

			if vlan, _, err := v.Allocate("bar", "a"); err != nil || vlan != tt.want {
				t.Errorf("Allocate() = %v, %v, want %v, nil", vlan, err, tt.want)
			}
		})
	}
}

func TestParseVLANLimits(t *testing.T) {
	tests := []struct {
		input   string
		want    int
		wantErr bool
	}{
		{input: "0", want: 0},
		{input: "4095", want: 4095},
		{input: "-1", wantErr: true},
		{input: "4096", wantErr: true},
	}

	for _, tt := range tests {
		got, err := NewVLANs().ParseVLAN("foo", tt.input)

		// a caller allocates a VLAN after ErrUnallocated, so it must not come for a number
		if got != tt.want || (err != nil) != tt.wantErr || err == ErrUnallocated {
			t.Errorf("ParseVLAN(%q, %q) = %v, %v, want %v and an error other than %q: %v", "foo", tt.input, got, err, tt.want, ErrUnallocated, tt.wantErr)
		}
	}
}

// Each package-level function works on Default.
func TestDefault(t *testing.T) {
	old := Default
	t.Cleanup(func() { Default = old })
	Default = NewVLANs()

	if err := SetRange("foo", 200, 210); err != nil {
		t.Fatalf("SetRange() = %v, want nil", err)
	}
	wantRanges := map[string]Range{
		"":    {Min: VLANStart, Max: VLANEnd, Next: VLANStart},
		"foo": {Min: 200, Max: 210, Next: 200},
	}
	if diff := cmp.Diff(wantRanges, GetRanges()); diff != "" {
		t.Errorf("GetRanges() mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(wantRanges, Default.GetRanges()); diff != "" {
		t.Errorf("Default.GetRanges() mismatch (-want +got):\n%s", diff)
	}

	if got, created, err := Allocate("foo", "a"); got != 200 || !created || err != nil {
		t.Errorf("Allocate() = %v, %v, %v, want 200, true, nil", got, created, err)
	}
	if err := AddAlias("bar", "b", 300); err != nil {
		t.Errorf("AddAlias() = %v, want nil", err)
	}
	for _, get := range []func(string, string) (int, error){GetVLAN, Default.GetVLAN, ParseVLAN} {
		if got, err := get("foo", "a"); got != 200 || err != nil {
			t.Errorf("VLAN of foo//a = %v, %v, want 200, nil", got, err)
		}
	}
	for _, get := range []func(int) (Alias, error){GetAlias, Default.GetAlias} {
		if got, err := get(300); got != (Alias{Namespace: "bar", Value: "b"}) || err != nil {
			t.Errorf("alias of VLAN 300 = %v, %v, want bar//b, nil", got, err)
		}
	}
	if diff := cmp.Diff([]string{"bar//b"}, GetAliases("bar//")); diff != "" {
		t.Errorf("GetAliases() mismatch (-want +got):\n%s", diff)
	}
	if got, want := PrintVLAN("foo", 200), "a (200)"; got != want {
		t.Errorf("PrintVLAN() = %q, want %q", got, want)
	}
	if diff := cmp.Diff([][]string{{"a", "200"}}, Tabular("foo")); diff != "" {
		t.Errorf("Tabular() mismatch (-want +got):\n%s", diff)
	}

	Blacklist(400)
	if diff := cmp.Diff([]int{400}, GetBlacklist()); diff != "" {
		t.Errorf("GetBlacklist() mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]int{400}, Default.GetBlacklist()); diff != "" {
		t.Errorf("Default.GetBlacklist() mismatch (-want +got):\n%s", diff)
	}

	Delete("foo", "a")
	if diff := cmp.Diff([][]string{{"bar//b", "300"}}, Default.Tabular("")); diff != "" {
		t.Errorf("Default.Tabular() after Delete() mismatch (-want +got):\n%s", diff)
	}

	if err := SetStartRange(500, 510); err != nil {
		t.Errorf("SetStartRange() = %v, want nil", err)
	}
	if err := SetRange("", 600, 610); err != nil {
		t.Errorf("SetRange() = %v, want nil", err)
	}
	ResetRange()
	if diff := cmp.Diff(Range{Min: 500, Max: 510, Next: 500}, Default.GetRanges()[""]); diff != "" {
		t.Errorf("default range after ResetRange() mismatch (-want +got):\n%s", diff)
	}
	Reset()
	if diff := cmp.Diff(map[string]Range{"": {Min: 500, Max: 510, Next: 500}}, Default.GetRanges()); diff != "" {
		t.Errorf("Default.GetRanges() after Reset() mismatch (-want +got):\n%s", diff)
	}
}

// Bug: Reset ended the hold of a "clear vlans blacklist" that still ran. A new user
// took the VLAN, and the command then removed it from the blacklist.
func TestResetHold(t *testing.T) {
	v := NewVLANs()
	hold := func() func() {
		t.Helper()
		if err := v.Blacklist(101); err != nil {
			t.Fatal(err)
		}
		release, err := v.HoldBlacklisted(101)
		if err != nil {
			t.Fatal(err)
		}
		return release
	}

	release := hold()
	v.Reset()
	if got, err := v.ParseVLAN("x", "101"); err == nil {
		t.Errorf("ParseVLAN() of a held VLAN after Reset() = %v, nil, want an error", got)
	}
	if err := v.Unblacklist(101); err == nil {
		t.Error("Unblacklist() after Reset() = nil, want an error")
	}
	release()

	// the end of the old hold does not end a newer one
	newer := hold()
	release()
	if _, err := v.ParseVLAN("", "101"); err == nil {
		t.Error("an old release ended the newer hold")
	}
	newer()
	if got, err := v.ParseVLAN("", "101"); err != nil || got != 101 {
		t.Errorf("ParseVLAN() = %v, %v, want 101, nil", got, err)
	}
}
