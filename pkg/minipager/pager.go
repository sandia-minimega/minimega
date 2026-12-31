// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package minipager

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"golang.org/x/term"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

type Pager interface {
	Page(output string)
}

var DefaultPager Pager = &defaultPager{}

type defaultPager struct{}

func (_ defaultPager) Page(output string) {
	if output == "" {
		return
	}

	_, rows, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil {
		log.Error("unable to determine terminal size: %v", err)
		fmt.Println(output)
		return
	}

	lines := strings.Count(output, "\n")

	if lines < 2*rows {
		fmt.Println(output)
		return
	}

	fmt.Printf("-- sending %v lines to $PAGER --\n", lines)

	runPager(output)
}

// runPager pipes output through $PAGER (which may include arguments). It
// prints output itself only if the pager never started, to not show it twice.
func runPager(output string) {
	pager := os.Getenv("PAGER")
	if pager == "" {
		pager = "less"
	}

	cmd := exec.Command("sh", "-c", pager)
	cmd.Stdin = strings.NewReader(output)
	cmd.Stdout = os.Stdout

	if err := cmd.Run(); err != nil {
		log.Error("problem paging: %s", err)

		if pagerDidNotRun(pager, err) {
			fmt.Println(output)
		}
	}
}

// pagerDidNotRun reports whether err from running sh -c with pager means that
// the pager never started.
func pagerDidNotRun(pager string, err error) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return true
	}

	switch exitErr.ExitCode() {
	case 126, 127:
		return true
	case 2:
		// a shell syntax error, or the pager's own status: sh -n only parses
		return exec.Command("sh", "-n", "-c", pager).Run() != nil
	}

	return false
}

// IsTerminal reports whether stdout is a terminal.
func IsTerminal() bool {
	return term.IsTerminal(int(os.Stdout.Fd()))
}
