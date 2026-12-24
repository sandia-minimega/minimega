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

// runPager pipes output through $PAGER (which may include arguments) with
// sh -c. Each error is logged. The output is printed again only when the pager
// did not run, see pagerDidNotRun. After a pager that ran and then failed, it
// is not printed, because the pager can have shown it already.
//
// Known limit: a pager that starts and then fails before it writes, for example
// PAGER="cat -Z", shows no output, and runPager does not print the output.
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
// the pager command never started: sh did not start, sh exited with status 126
// (not executable) or 127 (not found), or pager has a shell syntax error. It
// returns false for a pager that started and then failed with another status,
// also when that pager wrote nothing.
func pagerDidNotRun(pager string, err error) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return true
	}

	switch exitErr.ExitCode() {
	case 126, 127:
		return true
	case 2:
		// a syntax error in sh, or the status of the pager: sh -n only parses
		return exec.Command("sh", "-n", "-c", pager).Run() != nil
	}

	return false
}

// IsTerminal reports whether stdout is a terminal.
func IsTerminal() bool {
	return term.IsTerminal(int(os.Stdout.Fd()))
}
