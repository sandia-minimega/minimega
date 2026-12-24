// Copyright 2017-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"

	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// errNoResponse is the result of a command that minimega did not finish.
var errNoResponse = errors.New("no response from minimega")

// noOp returns a closed channel
func noOp() chan *miniclient.Response {
	out := make(chan *miniclient.Response)
	close(out)
	return out
}

// drain discards the remaining responses so that the goroutine of run can finish
// and close the connection after an early return.
func drain(ch chan *miniclient.Response) {
	go func() {
		for range ch {
		}
	}()
}

// run runs a minimega command on a connection of its own, so that a slow command
// does not block the other requests.
func run(c *Command) chan *miniclient.Response {
	conn, err := miniclient.Dial(*f_base)
	if err != nil {
		log.Error("unable to dial: %v", err)
		return noOp()
	}

	log.Debug("running: %v", c)
	in := conn.Run(c.String())

	out := make(chan *miniclient.Response)
	go func() {
		defer close(out)
		defer conn.Close()

		for resp := range in {
			out <- resp
		}
	}()

	return out
}

// runAll runs a minimega command and returns its responses. It returns
// errNoResponse unless minimega sent the last one.
func runAll(c *Command) ([]*miniclient.Response, error) {
	var res []*miniclient.Response

	done := false
	for resp := range run(c) {
		res = append(res, resp)
		done = !resp.Status && !resp.More
	}

	if !done {
		return res, errNoResponse
	}
	return res, nil
}
