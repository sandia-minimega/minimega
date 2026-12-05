package minilog

import "time"

type stopper interface{ Stop() bool }

// clock is replaced in tests so dedup needs no sleeps.
var clock = struct {
	now       func() time.Time
	afterFunc func(time.Duration, func()) stopper
}{
	now:       time.Now,
	afterFunc: func(d time.Duration, f func()) stopper { return time.AfterFunc(d, f) },
}
