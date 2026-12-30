// Copyright 2016-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import "sync"

type Counter struct {
	vals chan int
	skip chan int
	done chan bool
	stop sync.Once
}

// NewCounter creates a channel of IDs and a goroutine to populate the channel
// with a counter. This is useful for assigning UIDs to fields since the
// goroutine will (almost) never repeat the same value (unless we hit IntMax).
func NewCounter() *Counter {
	res := Counter{
		vals: make(chan int),
		skip: make(chan int),
		done: make(chan bool),
	}

	go func() {
		defer close(res.vals)

		for i := 0; ; {
			select {
			case res.vals <- i:
				i++
			case n := <-res.skip:
				i = max(i, n)
			case <-res.done:
				return
			}
		}
	}()

	return &res
}

// Next gets the next value from the counter. Calling Next after Stop will
// cause this to return the zero value.
func (c *Counter) Next() int {
	return <-c.vals
}

// SkipTo advances the counter so that the next value is at least n. It does
// nothing after Stop.
func (c *Counter) SkipTo(n int) {
	select {
	case c.skip <- n:
	case <-c.done:
	}
}

// Stop terminates a counter. It is safe to call more than once.
func (c *Counter) Stop() {
	c.stop.Do(func() { close(c.done) })
}
