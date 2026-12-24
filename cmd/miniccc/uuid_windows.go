// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build windows
// +build windows

package main

import (
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

func getUUID() string {
	uuid, err := readWindowsUUID()
	if err != nil {
		if *f_serial == "" {
			log.Fatal("unable to get UUID: %v", err)
		}
		// the host sets the UUID on a serial port, see uuid_linux.go
		log.Warn("unable to get UUID locally; requesting serial-bound identity: %v", err)
		return ""
	}

	log.Debug("got UUID: %v", uuid)

	return uuid
}
