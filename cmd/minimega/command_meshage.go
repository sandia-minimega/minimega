// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package main

import (
	"fmt"
	"slices"
	"sync"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// SourceMeshage is used to prevent some commands running via meshage such as
// `read` and `mesh send`.
const SourceMeshage = "meshage"

var meshageCommandLock sync.Mutex

func meshageHandler() {
	for m := range meshageCommandChan {
		go func() {
			resp := meshageExec(m.Body.(meshageCommand))
			recipient := []string{m.Source}

			_, err := meshageNode.Set(recipient, resp)
			if err != nil {
				log.Errorln(err)
			}
		}()
	}
}

// meshageExec runs a command received over meshage and returns the response to
// send back to the source. The source always gets a response, even on error,
// because it waits for one from every recipient.
func meshageExec(mCmd meshageCommand) meshageResponse {
	fail := func(format string, args ...interface{}) meshageResponse {
		err := fmt.Sprintf(format, args...)
		log.Errorln(err)

		return meshageResponse{
			Response: minicli.Response{Host: hostname, Error: err},
			TID:      mCmd.TID,
		}
	}

	cmd, err := minicli.Compile(mCmd.Original)
	if err != nil || cmd == nil {
		return fail("invalid command from mesh: `%s`", mCmd.Original)
	}

	// Copy the flags at each level of nested command
	for c, c2 := cmd, &mCmd.Command; c != nil && c2 != nil; {
		// Namespace is used to create one, so validate it here
		if c2.Namespace != "" && checkNamespaceName(c2.Namespace) != nil {
			return fail("invalid namespace from mesh: `%s`", c2.Namespace)
		}

		c.Record = c2.Record
		c.Source = c2.Source
		c.Namespace = c2.Namespace
		c.Preprocess = c2.Preprocess
		c, c2 = c.Subcommand, c2.Subcommand
	}

	resps := []minicli.Responses{}
	for resp := range runCommands(cmd) {
		resps = append(resps, resp)
	}

	if len(resps) == 0 || len(resps[0]) == 0 {
		return fail("no response to command from mesh: `%s`", mCmd.Original)
	}

	resp := *resps[0][0]

	if n := len(slices.Concat(resps...)); n > 1 {
		// Only one response goes back. `file stream` gives one for each part of
		// a file. `read` and `mesh send` do not run across meshage.
		log.Error("unsure how to process multiple responses!!")
		if resp.Error == "" {
			resp.Error = fmt.Sprintf("the mesh sent only the first of %d responses", n)
		}
	}

	if resp.Host == "" {
		// A failed preprocessor gives no host, and the source matches responses by host
		resp.Host = hostname
	}

	return meshageResponse{Response: resp, TID: mCmd.TID}
}
