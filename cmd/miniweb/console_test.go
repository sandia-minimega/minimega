// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// TestConsoleAssets tests that every /xterm.js/ asset that the xterm pages
// load exists under web/xterm.js, so a vendored xterm.js upgrade cannot leave a
// page with a broken script or style link.
func TestConsoleAssets(t *testing.T) {
	re := regexp.MustCompile(`(?:src|href)="/xterm\.js/([^"]+)"`)

	for _, page := range []string{"templates/console.tmpl", "terminal.html"} {
		content, err := os.ReadFile(filepath.Join("../../web", page))
		if err != nil {
			t.Fatalf("read %v: %v", page, err)
		}

		assets := re.FindAllStringSubmatch(string(content), -1)
		if len(assets) == 0 {
			t.Fatalf("%v does not reference any /xterm.js/ asset", page)
		}

		for _, m := range assets {
			if _, err := os.Stat(filepath.Join("../../web/xterm.js", m[1])); err != nil {
				t.Errorf("%v references /xterm.js/%v: %v", page, m[1], err)
			}
		}
	}
}
