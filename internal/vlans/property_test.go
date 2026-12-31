// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package vlans

import (
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"pgregory.net/rapid"
)

// vlansModel is the state that a VLANs must have after a series of calls.
type vlansModel struct {
	aliases map[Alias]int
	black   map[int]bool
	ranges  map[string][2]int
	start   [2]int // the default range after reset

	// held has the release functions of the active holds, stale those of the holds that ended
	held  map[int]func()
	stale []func()
}

func newVLANsModel() *vlansModel {
	return &vlansModel{
		aliases: map[Alias]int{},
		black:   map[int]bool{},
		ranges:  map[string][2]int{"": {VLANStart, VLANEnd}},
		start:   [2]int{VLANStart, VLANEnd},
		held:    map[int]func(){},
	}
}

// exists returns true for a VLAN from 0 to 4095.
func exists(vlan int) bool { return 0 <= vlan && vlan <= 4095 }

func (m *vlansModel) used(vlan int) bool {
	for _, n := range m.aliases {
		if n == vlan {
			return true
		}
	}

	return m.black[vlan]
}

// rangeKey returns the key of the range that the namespace allocates from.
func (m *vlansModel) rangeKey(namespace string) string {
	if _, ok := m.ranges[namespace]; ok {
		return namespace
	}

	return ""
}

// lowestFree returns the lowest free VLAN of a range, or false when no VLAN is free.
func (m *vlansModel) lowestFree(key string) (int, bool) {
	for n := m.ranges[key][0]; n < m.ranges[key][1]; n++ {
		if !m.used(n) && !(key == "" && m.reserved(n)) {
			return n, true
		}
	}

	return 0, false
}

// reserved returns true if the VLAN is in the range of a namespace.
func (m *vlansModel) reserved(vlan int) bool {
	for ns, r := range m.ranges {
		if ns != "" && r[0] <= vlan && vlan < r[1] {
			return true
		}
	}

	return false
}

func (m *vlansModel) endHold(vlan int) {
	if release, ok := m.held[vlan]; ok {
		m.stale = append(m.stale, release)
		delete(m.held, vlan)
	}
}

func (m *vlansModel) delete(namespace, prefix string) {
	maps.DeleteFunc(m.aliases, func(a Alias, _ int) bool {
		return a.Namespace == namespace && strings.HasPrefix(a.Value, prefix)
	})

	if prefix != "" {
		return
	}

	if namespace == "" {
		m.ranges[""] = [2]int{VLANStart, VLANEnd}
	} else {
		delete(m.ranges, namespace)
	}
}

func (m *vlansModel) reset() {
	clear(m.aliases)
	clear(m.black)
	m.ranges = map[string][2]int{"": m.start}
}

// rangeErr returns true if the range is not valid for the namespace.
func (m *vlansModel) rangeErr(namespace string, lo, hi int) bool {
	res := !exists(lo) || !exists(hi-1)

	// the default range needs a VLAN outside of the other ranges
	if namespace == "" {
		for n := lo; n < hi; n++ {
			if !m.reserved(n) {
				return res
			}
		}

		return true
	}

	for ns, r := range m.ranges {
		if ns != namespace && ns != "" {
			res = res || (lo < r[1] && r[0] < hi)
		}
	}

	return res
}

// check compares the public results of v with the model.
func (m *vlansModel) check(t *rapid.T, v *VLANs) {
	ranges := map[string][2]int{}
	for ns, r := range v.GetRanges() {
		ranges[ns] = [2]int{r.Min, r.Max}
	}
	if diff := cmp.Diff(m.ranges, ranges); diff != "" {
		t.Fatalf("GetRanges() mismatch (-want +got):\n%s", diff)
	}

	black := slices.Sorted(slices.Values(v.GetBlacklist()))
	if diff := cmp.Diff(slices.Sorted(maps.Keys(m.black)), black, cmpopts.EquateEmpty()); diff != "" {
		t.Fatalf("GetBlacklist() mismatch (-want +got):\n%s", diff)
	}

	for _, ns := range []string{"", "foo", "bar"} {
		m.checkNamespace(t, v, ns)
	}

	byVLAN := map[int]Alias{}
	for a, vlan := range m.aliases {
		byVLAN[vlan] = a

		if got, err := v.GetVLAN("other", a.String()); err != nil || got != vlan {
			t.Fatalf("GetVLAN(%q, %q) = %v, %v, want %v, nil", "other", a, got, err, vlan)
		}
	}

	for vlan := 98; vlan <= 114; vlan++ {
		want, wantErr := byVLAN[vlan], error(nil)
		short, long := strconv.Itoa(vlan), strconv.Itoa(vlan)

		if m.black[vlan] {
			want = Alias{Value: BlacklistedVLAN}
		} else if want == (Alias{}) {
			wantErr = ErrUnallocated
		} else {
			short = want.Value + " (" + short + ")"
			long = want.String() + " (" + long + ")"
		}

		if got, err := v.GetAlias(vlan); got != want || err != wantErr {
			t.Fatalf("GetAlias(%v) = %v, %v, want %v, %v", vlan, got, err, want, wantErr)
		}
		if got := v.PrintVLAN(want.Namespace, vlan); got != short {
			t.Fatalf("PrintVLAN(%q, %v) = %q, want %q", want.Namespace, vlan, got, short)
		}
		if got := v.PrintVLAN("other", vlan); got != long {
			t.Fatalf("PrintVLAN(%q, %v) = %q, want %q", "other", vlan, got, long)
		}
	}
}

func (m *vlansModel) checkNamespace(t *rapid.T, v *VLANs, namespace string) {
	var wantRows, wantNames []string
	for a, vlan := range m.aliases {
		if namespace == "" {
			wantRows = append(wantRows, a.Namespace+"//"+a.Value+" "+strconv.Itoa(vlan))
		} else if a.Namespace == namespace {
			wantRows = append(wantRows, a.Value+" "+strconv.Itoa(vlan))
		}

		if a.Namespace == namespace {
			wantNames = append(wantNames, a.String())
		}
	}
	slices.Sort(wantRows)
	slices.Sort(wantNames)

	var rows []string
	for _, row := range v.Tabular(namespace) {
		rows = append(rows, strings.Join(row, " "))
	}
	slices.Sort(rows)

	if diff := cmp.Diff(wantRows, rows, cmpopts.EquateEmpty()); diff != "" {
		t.Fatalf("Tabular(%q) mismatch (-want +got):\n%s", namespace, diff)
	}

	names := slices.Sorted(slices.Values(v.GetAliases(namespace + "//")))
	if diff := cmp.Diff(wantNames, names, cmpopts.EquateEmpty()); diff != "" {
		t.Fatalf("GetAliases(%q) mismatch (-want +got):\n%s", namespace+"//", diff)
	}
}

// Any series of calls keeps the aliases, the blacklist, the holds, and the ranges in agreement.
func TestVLANsStateMachine(t *testing.T) {
	// small sets, so that the actions meet
	namespaces := rapid.SampledFrom([]string{"", "foo", "bar"})
	names := rapid.SampledFrom([]string{"a", "ab", "b", "foo//a"})
	vlans := rapid.IntRange(100, 105)
	// mostly the small set, and the limits on both sides
	anyVLAN := rapid.OneOf(vlans, vlans, vlans, rapid.SampledFrom([]int{-1, 0, 4095, 4096}))

	rapid.Check(t, func(t *rapid.T) {
		v := NewVLANs()
		m := newVLANsModel()

		t.Repeat(map[string]func(*rapid.T){
			"allocate": func(t *rapid.T) {
				ns, name := namespaces.Draw(t, "namespace"), names.Draw(t, "name")
				a := ParseAlias(ns, name)

				got, created, err := v.Allocate(ns, name)

				if want, ok := m.aliases[a]; ok {
					if got != want || created || err != nil {
						t.Fatalf("Allocate(%q, %q) = %v, %v, %v, want %v, false, nil", ns, name, got, created, err, want)
					}
					return
				}

				want, ok := m.lowestFree(m.rangeKey(a.Namespace))
				if !ok {
					if !errors.Is(err, ErrOutOfVLANs) {
						t.Fatalf("Allocate(%q, %q) = %v, %v, %v, want the error %q", ns, name, got, created, err, ErrOutOfVLANs)
					}
					return
				}

				if got != want || !created || err != nil {
					t.Fatalf("Allocate(%q, %q) = %v, %v, %v, want the lowest free VLAN %v, true, nil", ns, name, got, created, err, want)
				}

				m.aliases[a] = got
			},
			"add alias": func(t *rapid.T) {
				ns, name, vlan := namespaces.Draw(t, "namespace"), names.Draw(t, "name"), anyVLAN.Draw(t, "vlan")
				a := ParseAlias(ns, name)

				_, known := m.aliases[a]
				wantErr := known || m.used(vlan) || !exists(vlan)

				err := v.AddAlias(ns, name, vlan)
				if (err != nil) != wantErr {
					t.Fatalf("AddAlias(%q, %q, %v) error = %v, want an error: %v", ns, name, vlan, err, wantErr)
				}
				if err == nil {
					m.aliases[a] = vlan
				}
			},
			"blacklist": func(t *rapid.T) {
				vlan := anyVLAN.Draw(t, "vlan")

				if err := v.Blacklist(vlan); (err != nil) != !exists(vlan) {
					t.Fatalf("Blacklist(%v) error = %v, want an error: %v", vlan, err, !exists(vlan))
				}
				if !exists(vlan) {
					return
				}

				maps.DeleteFunc(m.aliases, func(_ Alias, n int) bool { return n == vlan })
				m.black[vlan] = true
			},
			"unblacklist": func(t *rapid.T) {
				vlan := vlans.Draw(t, "vlan")
				wantErr := !m.black[vlan]

				if err := v.Unblacklist(vlan); (err != nil) != wantErr {
					t.Fatalf("Unblacklist(%v) error = %v, want an error: %v", vlan, err, wantErr)
				}

				// after a reset, a held VLAN is not in the blacklist
				if !wantErr {
					delete(m.black, vlan)
					m.endHold(vlan)
				}
			},
			"hold": func(t *rapid.T) {
				vlan := vlans.Draw(t, "vlan")

				_, held := m.held[vlan]
				wantErr := held || !m.black[vlan]

				release, err := v.HoldBlacklisted(vlan)
				if (err != nil) != wantErr {
					t.Fatalf("HoldBlacklisted(%v) error = %v, want an error: %v", vlan, err, wantErr)
				}
				if err == nil {
					m.held[vlan] = release
				}
			},
			"release": func(t *rapid.T) {
				if len(m.held) == 0 {
					t.Skip("no active hold")
				}
				vlan := rapid.SampledFrom(slices.Sorted(maps.Keys(m.held))).Draw(t, "vlan")

				m.held[vlan]()
				m.endHold(vlan)
			},
			"release an old hold": func(t *rapid.T) {
				if len(m.stale) == 0 {
					t.Skip("no old hold")
				}

				m.stale[rapid.IntRange(0, len(m.stale)-1).Draw(t, "hold")]()
			},
			"parse number": func(t *rapid.T) {
				ns, vlan := namespaces.Draw(t, "namespace"), anyVLAN.Draw(t, "vlan")
				s := rapid.SampledFrom([]string{"", "bar//"}).Draw(t, "prefix") + strconv.Itoa(vlan)

				got, err := v.ParseVLAN(ns, s)

				if _, held := m.held[vlan]; held || !exists(vlan) {
					if err == nil {
						t.Fatalf("ParseVLAN(%q, %q) = %v, nil, want an error for a held or invalid VLAN", ns, s, got)
					}
					return
				}

				if err != nil || got != vlan {
					t.Fatalf("ParseVLAN(%q, %q) = %v, %v, want %v, nil", ns, s, got, err, vlan)
				}
				if !m.used(vlan) {
					m.black[vlan] = true
				}
			},
			"parse name": func(t *rapid.T) {
				ns, name := namespaces.Draw(t, "namespace"), names.Draw(t, "name")

				want, ok := m.aliases[ParseAlias(ns, name)]
				var wantErr error
				if !ok {
					wantErr = ErrUnallocated
				}

				if got, err := v.ParseVLAN(ns, name); got != want || err != wantErr {
					t.Fatalf("ParseVLAN(%q, %q) = %v, %v, want %v, %v", ns, name, got, err, want, wantErr)
				}
			},
			"delete": func(t *rapid.T) {
				ns, prefix := namespaces.Draw(t, "namespace"), rapid.SampledFrom([]string{"", "a"}).Draw(t, "prefix")

				v.Delete(ns, prefix)
				m.delete(ns, prefix)
			},
			"set range": func(t *rapid.T) {
				ns, lo := namespaces.Draw(t, "namespace"), anyVLAN.Draw(t, "min")
				hi := lo + rapid.IntRange(1, 4).Draw(t, "size")

				wantErr := m.rangeErr(ns, lo, hi)
				err := v.SetRange(ns, lo, hi)
				if (err != nil) != wantErr {
					t.Fatalf("SetRange(%q, %v, %v) = %v with the ranges %v, want an error: %v", ns, lo, hi, err, m.ranges, wantErr)
				}
				if err == nil {
					m.ranges[ns] = [2]int{lo, hi}
				}
			},
			"set start range": func(t *rapid.T) {
				lo := anyVLAN.Draw(t, "min")
				hi := lo + rapid.IntRange(1, 4).Draw(t, "size")

				wantErr := m.rangeErr("", lo, hi)
				err := v.SetStartRange(lo, hi)
				if (err != nil) != wantErr {
					t.Fatalf("SetStartRange(%v, %v) = %v with the ranges %v, want an error: %v", lo, hi, err, m.ranges, wantErr)
				}
				if err == nil {
					m.start = [2]int{lo, hi}
					m.ranges[""] = m.start
				}
			},
			"reset range": func(t *rapid.T) {
				v.ResetRange()
				m.ranges[""] = m.start
			},
			"reset": func(t *rapid.T) {
				v.Reset()
				m.reset()
			},
			"": func(t *rapid.T) { m.check(t, v) },
		})
	})
}
