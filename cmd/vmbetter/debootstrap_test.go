// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/vmconfig"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// Bug: two spaces, or one at an end of -debootstrap-append, gave debootstrap an
// empty argument, which it takes for the branch.
func TestDebootstrap(t *testing.T) {
	c := vmconfig.Config{Packages: []string{"linux-image-amd64", "vim"}}
	tests := []struct {
		name, extra string
		want        string
	}{
		{"defaults", "", "<--variant=minbase> <--include=linux-image-amd64,vim> <testing> <BUILD> <http://ftp.us.debian.org/debian>"},
		{
			"two more arguments", " --keyring=/k  --components=main,universe ",
			"<--keyring=/k> <--components=main,universe> <--variant=minbase> <--include=linux-image-amd64,vim> <testing> <BUILD> <http://ftp.us.debian.org/debian>",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setFlag(t, f_dstrp_append, tt.extra)
			fakePrograms(t, map[string]string{"debootstrap": `s=; for a; do s="$s <$a>"; done; echo $s`})
			logged := captureLog(t, log.INFO)

			if err := Debootstrap("BUILD", c); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff([]string{"INFO debootstrap: " + tt.want}, logged()); diff != "" {
				t.Errorf("arguments (-want +got):\n%s", diff)
			}
		})
	}
}
