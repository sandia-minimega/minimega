// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build !linux

package miniplumber

import "os"

// checkProtectedFIFO does nothing: only Linux has fs.protected_fifos. It is a
// variable because scripts/deadcode.bash refuses a function that no Windows
// command reaches.
var checkProtectedFIFO = func(fi os.FileInfo, path string) error { return nil }
