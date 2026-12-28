// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package iomeshage

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// TestPreallocateFile checks that a signal during the reservation does not fail
// it, and that a file system that cannot reserve space gets a sparse file.
func TestPreallocateFile(t *testing.T) {
	orig := fallocate
	t.Cleanup(func() { fallocate = orig })

	const size = 12345

	for _, tt := range []struct {
		name  string
		errs  []error // results of the calls, in order
		want  error
		calls int
		size  int64
	}{
		{"reserved", []error{nil}, nil, 1, 0},
		{"interrupted", []error{unix.EINTR, unix.EINTR, nil}, nil, 3, 0},
		{"interrupted, then full", []error{unix.EINTR, unix.ENOSPC}, unix.ENOSPC, 2, 0},
		{"not supported", []error{unix.EOPNOTSUPP}, nil, 1, size},
		{"no system call", []error{unix.ENOSYS}, nil, 1, size},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, err := os.Create(filepath.Join(t.TempDir(), "f"))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()

			calls := 0
			fallocate = func(int, uint32, int64, int64) error {
				calls++
				return tt.errs[calls-1]
			}

			if err := preallocateFile(f, size); !errors.Is(err, tt.want) {
				t.Errorf("got %v, want %v", err, tt.want)
			}
			if calls != tt.calls {
				t.Errorf("fallocate ran %v times, want %v", calls, tt.calls)
			}

			// the fake reserves nothing, so only the fallback sets a size
			if fi, err := f.Stat(); err != nil || fi.Size() != tt.size {
				t.Errorf("file info %v, %v; want size %v", fi, err, tt.size)
			}
		})
	}
}
