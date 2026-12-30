package main

import (
	"io"
	"net"
	"os"
	"time"
)

const (
	// updateWait is how long update waits for the daemon to listen: miniccc
	// can run the update before the daemon is up.
	updateWait  = 10 * time.Second
	updateRetry = 100 * time.Millisecond
)

// updateSleep is time.Sleep; tests replace it.
var updateSleep = time.Sleep

func update(path, file string) error {
	src, err := os.Open(file)
	if err != nil {
		return err
	}
	defer src.Close()

	dst, err := net.Dial("unix", path)
	for waited := time.Duration(0); err != nil && waited < updateWait; waited += updateRetry {
		updateSleep(updateRetry)
		dst, err = net.Dial("unix", path)
	}
	if err != nil {
		return err
	}
	defer dst.Close()

	_, err = io.Copy(dst, src)
	return err
}
