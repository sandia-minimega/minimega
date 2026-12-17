// Package version holds the build version. The defaults below let a clean
// checkout compile (for example for "go mod tidy"). scripts/version.bash
// writes version_generated.go, which sets the real values at start-up.
package version

var (
	Version  = "unknown"
	Revision = "unknown"
	Date     = "unknown"
)
