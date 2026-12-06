// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// A restarted agent is a new client for minimega, so minimega sends it again
// each command that is not once. A command that stops the agent would stop it
// after each restart. To break the loop, a supervised agent writes the ID and
// a hash of the command to a file while it runs the command. After a restart,
// the agent does not run the command that this file names.
var (
	// trackInflight is true for an agent with a supervisor.
	trackInflight bool

	// skipInflight is the command that stopped the previous agent.
	skipInflight   *inflight
	skipInflightMu sync.Mutex
)

type inflight struct {
	ID   int
	Hash string
}

func inflightPath() string {
	return filepath.Join(*f_path, "miniccc-inflight")
}

// commandHash returns a hash of the fields that define what a command does.
// It leaves out the fields that the server changes between sends.
func commandHash(c *ron.Command) string {
	b, _ := json.Marshal(struct {
		Background            bool
		Command               []string
		FilesSend, FilesRecv  []string
		ConnTest              *ron.ConnTest
		PID                   int
		KillAll               string
		Level                 any
		Stdin, Stdout, Stderr string
		Session               ron.Session
	}{c.Background, c.Command, c.FilesSend, c.FilesRecv, c.ConnTest, c.PID, c.KillAll, c.Level, c.Stdin, c.Stdout, c.Stderr, c.Session})

	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func markInflight(c *ron.Command) {
	b, _ := json.Marshal(inflight{c.ID, commandHash(c)})
	if err := os.WriteFile(inflightPath(), b, 0600); err != nil {
		log.Warn("write %v: %v", inflightPath(), err)
	}
}

// loadInflight reads and deletes the file of the previous agent. restarts is
// the restart count from the supervisor, empty for an agent without one. After
// a restart, the agent skips the command in the file.
func loadInflight(restarts string) {
	b, err := os.ReadFile(inflightPath())
	if err != nil {
		return
	}
	os.Remove(inflightPath())

	var in inflight
	if restarts != "" && restarts != "0" && json.Unmarshal(b, &in) == nil {
		log.Warn("agent stopped while it ran command %v: it does not run again", in.ID)

		skipInflightMu.Lock()
		defer skipInflightMu.Unlock()
		skipInflight = &in
	}
}

// takeSkip reports whether c is the command to skip. It uses the entry up.
func takeSkip(c *ron.Command) bool {
	skipInflightMu.Lock()
	defer skipInflightMu.Unlock()

	if skipInflight == nil || skipInflight.ID != c.ID || skipInflight.Hash != commandHash(c) {
		return false
	}
	skipInflight = nil
	return true
}

// runGuarded runs a command. A supervised agent records the command while it
// runs, and it does not run the command that stopped the previous agent.
func runGuarded(c *ron.Command) {
	if takeSkip(c) {
		appendResponse(&ron.Response{
			ID:             c.ID,
			Stderr:         "miniccc stopped while it ran this command, so it does not run the command again after the restart",
			ExitCode:       -1,
			RecordExitCode: true,
		})
		return
	}

	if trackInflight {
		markInflight(c)
		defer os.Remove(inflightPath())
	}
	processCommand(c)
}
