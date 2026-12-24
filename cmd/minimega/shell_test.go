package main

import (
	"sync"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

func resetBackground() {
	backgroundProcessesRWLock.Lock()
	backgroundProcesses = make(map[int]*BackgroundProcess)
	backgroundProcessesRWLock.Unlock()
}

func runBG(t *testing.T, f func(*minicli.Command, chan<- minicli.Responses), c *minicli.Command) minicli.Responses {
	t.Helper()
	ch := make(chan minicli.Responses, 1)
	f(c, ch)
	return <-ch
}

// clear/flush must hold the lock while touching the map.
func TestBackgroundClearRace(t *testing.T) {
	resetBackground()
	defer resetBackground()

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			backgroundProcessesRWLock.Lock()
			backgroundProcesses[i] = &BackgroundProcess{ID: i, TimeEnd: time.Now()}
			backgroundProcessesRWLock.Unlock()
		}
	}()

	for i := 0; i < 200; i++ {
		runBG(t, cliClearBackgroundStatus, nil)
		flushOldBackgroundStatus()
	}
	close(stop)
	wg.Wait()
}
