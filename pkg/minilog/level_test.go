// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minilog

import (
	"testing"

	"pgregory.net/rapid"
)

func TestParseLevel(t *testing.T) {
	tests := []struct {
		in      string
		want    Level
		wantErr string
	}{
		{in: "debug", want: DEBUG, wantErr: ""},
		{in: "info", want: INFO, wantErr: ""},
		{in: "warn", want: WARN, wantErr: ""},
		{in: "error", want: ERROR, wantErr: ""},
		{in: "fatal", want: FATAL, wantErr: ""},
		{in: "DEBUG", want: -1, wantErr: "invalid log level"},
		{in: "", want: -1, wantErr: "invalid log level"},
		{in: "warning", want: -1, wantErr: "invalid log level"},
		{in: " info", want: -1, wantErr: "invalid log level"},
		{in: "info\n", want: -1, wantErr: "invalid log level"},
		{in: "Level(3)", want: -1, wantErr: "invalid log level"},
	}

	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseLevel(tt.in)
			if got != tt.want {
				t.Errorf("ParseLevel(%q) = %d, want %d", tt.in, got, tt.want)
			}

			if gotErr := errText(err); gotErr != tt.wantErr {
				t.Errorf("ParseLevel(%q) error = %q, want %q", tt.in, gotErr, tt.wantErr)
			}
		})
	}
}

func TestLevelString(t *testing.T) {
	tests := []struct {
		in   Level
		want string
	}{
		{in: DEBUG, want: "debug"},
		{in: INFO, want: "info"},
		{in: WARN, want: "warn"},
		{in: ERROR, want: "error"},
		{in: FATAL, want: "fatal"},
		{in: Level(0), want: "Level(0)"},
		{in: Level(6), want: "Level(6)"},
		{in: Level(-1), want: "Level(-1)"},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			if got := tt.in.String(); got != tt.want {
				t.Errorf("Level(%d).String() = %q, want %q", int(tt.in), got, tt.want)
			}
		})
	}
}

func TestLevelSet(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		wantErr string
		check   bool
		want    Level
	}{
		{name: "valid", in: "warn", wantErr: "", check: true, want: WARN},
		{name: "invalid", in: "loud", wantErr: "invalid log level", check: false, want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var l Level

			if got := errText(l.Set(tt.in)); got != tt.wantErr {
				t.Errorf("Set(%q) error = %q, want %q", tt.in, got, tt.wantErr)
			}

			if tt.check && l != tt.want {
				t.Errorf("after Set(%q), level = %v, want %v", tt.in, l, tt.want)
			}
		})
	}
}

func TestLevelStringParse(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.Int().Draw(t, "n")

		got, err := ParseLevel(Level(n).String())

		if n >= int(DEBUG) && n <= int(FATAL) {
			if err != nil || got != Level(n) {
				t.Fatalf("ParseLevel(%q) = %d, %v; want %d, nil", Level(n).String(), got, err, n)
			}

			return
		}

		if err == nil || got != -1 {
			t.Fatalf("ParseLevel(%q) = %d, %v; want -1 and an error", Level(n).String(), got, err)
		}
	})
}

func FuzzParseLevel(f *testing.F) {
	for _, s := range []string{"debug", "info", "warn", "error", "fatal", "", "DEBUG", "Level(3)", "warn\n", " info"} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		lvl, err := ParseLevel(s)
		if err == nil {
			if lvl < DEBUG || lvl > FATAL {
				t.Fatalf("ParseLevel(%q) = %d, out of range", s, lvl)
			}

			if lvl.String() != s {
				t.Fatalf("ParseLevel(%q).String() = %q", s, lvl.String())
			}

			return
		}

		if lvl != -1 || err.Error() != "invalid log level" {
			t.Fatalf("ParseLevel(%q) = %d, %q; want -1, \"invalid log level\"", s, lvl, err)
		}
	})
}

// errText returns the text of err, or "" when err is nil.
func errText(err error) string {
	if err == nil {
		return ""
	}

	return err.Error()
}
