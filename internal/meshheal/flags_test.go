package meshheal

import (
	"reflect"
	"slices"
	"testing"
)

func TestRelaunchFlags(t *testing.T) {
	tail := []string{"-recover=true", "-force=false"}
	cases := []struct {
		name             string
		stored, fallback []string
		want             []string
	}{
		{"stored", []string{"-a=1"}, []string{"-b=2"}, []string{"-a=1"}},
		{"fallback", nil, []string{"-b=2"}, []string{"-b=2"}},
		{"empty stored", []string{}, []string{"-b=2"}, []string{"-b=2"}},
		{"both empty", nil, nil, nil},
		{"overrides last", []string{"-recover=false", "-force=true"}, nil, []string{"-recover=false", "-force=true"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			storedCopy := append([]string(nil), c.stored...)
			fbCopy := append([]string(nil), c.fallback...)
			got := RelaunchFlags(c.stored, c.fallback)
			want := append(append([]string(nil), c.want...), tail...)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %v, want %v", got, want)
			}
			if !slices.Equal(c.stored, storedCopy) || !slices.Equal(c.fallback, fbCopy) {
				t.Fatal("input changed")
			}
		})
	}
}

func TestRelaunchFlagsNoAlias(t *testing.T) {
	// Spare capacity in the input must not be written to.
	in := make([]string, 1, 10)
	in[0] = "-a"
	RelaunchFlags(in, nil)
	if in[:2][1] != "" {
		t.Fatal("wrote into input capacity")
	}
}

func TestBaseMismatch(t *testing.T) {
	cases := []struct {
		name             string
		stored, fallback []string
		want             bool
	}{
		{"same", []string{"-base=/a"}, []string{"-base=/a"}, false},
		{"differ", []string{"-base=/a"}, []string{"-base=/b"}, true},
		{"double dash", []string{"--base=/a"}, []string{"-base=/b"}, true},
		{"two tokens", []string{"-base", "/a"}, []string{"-base=/a"}, false},
		{"two tokens differ", []string{"-base", "/a"}, []string{"-base", "/b"}, true},
		{"last wins", []string{"-base=/a", "-base=/b"}, []string{"-base=/b"}, false},
		{"both default", nil, nil, false},
		{"explicit default", []string{"-base=/tmp/minimega"}, nil, false},
		{"stored custom, fallback default", []string{"-base=/a"}, nil, true},
		{"stored default, fallback custom", nil, []string{"-base=/a"}, true},
		{"other flags", []string{"-basex=/a", "-x=base=1", "base=/z"}, nil, false},
		{"dangling", []string{"-base"}, nil, false},
		{"trailing slash", []string{"-base=/a/"}, []string{"-base=/a"}, false},
		{"dot segments", []string{"-base=/a/./b"}, []string{"-base=/a/b"}, false},
		{"default slash", []string{"-base=/tmp/minimega/"}, nil, false},
	}
	for _, c := range cases {
		if got := BaseMismatch(c.stored, c.fallback); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
}

func TestRemoteName(t *testing.T) {
	cases := []struct {
		host string
		n    int
		want string
	}{
		{"n1", 1, "minimega_deploy_n1_1"},
		{"n1.lab.example.com", 2, "minimega_deploy_n1_lab_example_com_2"},
		{"10.0.0.1", 3, "minimega_deploy_10_0_0_1_3"},
		{"a b/c;d", 4, "minimega_deploy_a_b_c_d_4"},
		{"My-Host9", 5, "minimega_deploy_My-Host9_5"},
		{"AZaz09", 6, "minimega_deploy_AZaz09_6"},
		{"", 7, "minimega_deploy__7"},
	}
	for _, c := range cases {
		if got := RemoteName("minimega_deploy", c.host, c.n); got != c.want {
			t.Errorf("%q: got %q, want %q", c.host, got, c.want)
		}
	}
	if RemoteName("p", "h", 1) == RemoteName("p", "h", 2) || RemoteName("p", "h", 1) == RemoteName("p", "g", 1) {
		t.Fatal("names not unique")
	}
}

func TestRelaunchFlagsDropsTerminator(t *testing.T) {
	got := RelaunchFlags([]string{"-a=1", "--", "x", "-b=2"}, nil)
	if want := []string{"-a=1", "-recover=true", "-force=false"}; !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
	got = RelaunchFlags(nil, []string{"--", "-a=1"})
	if want := []string{"-recover=true", "-force=false"}; !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
}

func TestLogName(t *testing.T) {
	if got := LogName("n1.x:22"); got != "heal_n1_x_22.log" {
		t.Fatal(got)
	}
}
