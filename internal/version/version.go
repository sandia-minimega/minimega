// Package version holds the version, revision, and date of the build.
package version

import "runtime/debug"

var (
	// Version is the release number. scripts/build.bash sets it from the
	// VERSION file with the -X linker flag. It ends in "-dirty" if the checkout
	// had uncommitted changes.
	Version = "unknown"
	// Revision is the commit hash that Go stamps into the program.
	Revision = "unknown"
	// Date is the UTC date of that commit, as YYYY-MM-DD.
	Date = "unknown"
)

// Go stamps no version control data into tests, "go run" programs, or builds
// outside a checkout.
func init() {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return
	}

	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			Revision = s.Value
		case "vcs.time":
			// RFC 3339, so the first ten characters are the date
			if len(s.Value) >= 10 {
				Date = s.Value[:10]
			}
		case "vcs.modified":
			if s.Value == "true" {
				Version += "-dirty"
			}
		}
	}
}
