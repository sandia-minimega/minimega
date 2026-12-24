// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// meshTQemuImg puts a fake qemu-img first on PATH. The image with the base name
// k has the backing file backing[k], but no image has one after 5 calls, so that
// a loop ends. calls returns the count of the calls.
func meshTQemuImg(t *testing.T, backing map[string]string) (calls func() int) {
	t.Helper()

	dir := t.TempDir()
	const info = `{"filename": "x", "format": "qcow2", "virtual-size": 1, "actual-size": 1`
	cliTWrite(t, dir, "none", info+"}")
	for name, file := range backing {
		cliTWrite(t, dir, name+".json", fmt.Sprintf(`%s, "backing-filename": %q}`, info, file))
	}
	nsTTool(t, "qemu-img", `cd "`+dir+`" && echo x >> calls
[ "$(wc -l < calls)" -le 5 ] && [ -e "${2##*/}.json" ] && exec cat "${2##*/}.json"
exec cat none`)

	return func() int {
		b, err := os.ReadFile(filepath.Join(dir, "calls"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(b), "\n")
	}
}

// Bug: an image whose backing images are a loop made iomHelper call itself with
// no end.
func TestIOMHelperBackingLoop(t *testing.T) {
	const loop = "the backing images are a loop: a.qcow2"
	for _, tc := range []struct {
		name    string
		backing map[string]string
		want    string
		calls   int
	}{
		{"one image", map[string]string{"a.qcow2": "a.qcow2"}, "failed to fetch backing image a.qcow2: " + loop, 1},
		{"two images", map[string]string{"a.qcow2": "./b.qcow2", "b.qcow2": "a.qcow2"},
			"failed to fetch backing image b.qcow2: failed to fetch backing image a.qcow2: " + loop, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meshTStart(t)
			calls := meshTQemuImg(t, tc.backing)
			for name := range tc.backing {
				cliTWrite(t, *f_iomBase, name, "")
			}

			if got, err := iomHelper("a.qcow2", ""); err == nil || err.Error() != tc.want || got != "" {
				t.Errorf("iomHelper = %q, %v; want the error %q", got, err, tc.want)
			}
			if n := calls(); n != tc.calls {
				t.Errorf("%d calls of qemu-img, want %d", n, tc.calls)
			}
		})
	}
}
