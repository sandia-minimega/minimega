package ron

import (
	"regexp"
	"strconv"
	"strings"
)

var regex = regexp.MustCompile(`^(v|V)`)

func majorVersion(v string) int {
	parts := versionParts(v)

	if len(parts) < 1 {
		return 0
	}

	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0
	}

	return major
}

func versionParts(v string) []string {
	v = regex.ReplaceAllString(v, "")
	return strings.Split(v, ".")
}
