package meshheal

import (
	"fmt"
	"path/filepath"
	"strings"
)

// defaultBase is the minimega -base default.
const defaultBase = "/tmp/minimega"

// RelaunchFlags returns the flags for a relaunch. It uses stored when it is
// not empty, else fallback, then appends -recover=true and -force=false last
// so they win (Go keeps the last value of a repeated flag). A "--" token and
// everything after it is dropped, because Go would stop parsing flags there.
// The inputs are not changed.
func RelaunchFlags(stored, fallback []string) []string {
	src := fallback
	if len(stored) > 0 {
		src = stored
	}
	out := make([]string, 0, len(src)+2)
	for _, f := range src {
		if f == "--" {
			break
		}
		out = append(out, f)
	}
	return append(out, "-recover=true", "-force=false")
}

// baseOf returns the last -base value in flags, or the default.
func baseOf(flags []string) string {
	base := defaultBase
	for i := 0; i < len(flags); i++ {
		f := strings.TrimLeft(flags[i], "-")
		if f == "base" && strings.HasPrefix(flags[i], "-") && i+1 < len(flags) {
			base = flags[i+1]
			i++
		} else if v, ok := strings.CutPrefix(f, "base="); ok && strings.HasPrefix(flags[i], "-") {
			base = v
		}
	}
	return filepath.Clean(base)
}

// BaseOf returns the -base of flags, or the default when there is none.
func BaseOf(flags []string) string { return baseOf(flags) }

// BaseMismatch reports whether the -base of the stored flags differs from
// the -base of the fallback flags. A missing -base means the default.
func BaseMismatch(stored, fallback []string) bool {
	return baseOf(stored) != baseOf(fallback)
}

// RemoteName returns a unique remote binary name from a prefix, a host and a
// counter. Characters outside letters, digits and "-" in host become "_".
func RemoteName(prefix, host string, counter int) string {
	return fmt.Sprintf("%s_%s_%d", prefix, safeName(host), counter)
}

// LogName returns the heal log file name of a host.
func LogName(host string) string {
	return "heal_" + safeName(host) + ".log"
}

// safeName replaces characters outside letters, digits and "-" with "_".
func safeName(host string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
			return r
		}
		return '_'
	}, host)
}
